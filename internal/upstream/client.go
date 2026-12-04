// client.go SOLO 上游客户端：llm_utils_chat / get_detail_param / ExchangeToken /
// checkin_credits / ide_user_ent_usage + 错误分类。
package upstream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"trae2api-web/internal/auth"
)

// ErrKind 错误分类，pool 据此决定冷却时长（SPEC §4.3）。
type ErrKind int

const (
	ErrNone        ErrKind = iota // 成功
	ErrPlanLimit                  // 1005 + plan → 权益不足（硬冷却 12h）
	ErrSoftRate                   // 429 → 短冷却 60s
	ErrSessionDead                // 401 + Cloud-IDE-JWT 失效 → 禁用
	ErrNotFound                   // 404 → 短冷却 60s 不累计 errCount
	ErrServer                     // 5xx
	ErrClient                     // 其他 4xx
)

func (k ErrKind) String() string {
	switch k {
	case ErrPlanLimit:
		return "plan_limit"
	case ErrSoftRate:
		return "soft_rate"
	case ErrSessionDead:
		return "session_dead"
	case ErrNotFound:
		return "not_found"
	case ErrServer:
		return "server"
	case ErrClient:
		return "client"
	default:
		return "none"
	}
}

// Error 带分类的上游错误。
type Error struct {
	Kind   ErrKind
	Status int
	Msg    string
}

func (e *Error) Error() string {
	return fmt.Sprintf("upstream %s (http %d): %s", e.Kind, e.Status, e.Msg)
}

var sessionDeadMarkers = []string{"login", "token 失效", "token invalid", "session", "unauthorized", "401"}

// Classify 按 HTTP 状态码 + body 判定错误类别（SPEC §4.3）。
func Classify(status int, body string) ErrKind {
	lower := strings.ToLower(body)
	// 1005 plan 权益不足
	if strings.Contains(body, `"code":1005`) || (strings.Contains(body, "1005") && strings.Contains(lower, "plan")) {
		return ErrPlanLimit
	}
	// session 失效
	if status == http.StatusUnauthorized {
		for _, m := range sessionDeadMarkers {
			if strings.Contains(lower, strings.ToLower(m)) {
				return ErrSessionDead
			}
		}
		return ErrSessionDead
	}
	if status == http.StatusTooManyRequests {
		return ErrSoftRate
	}
	if status == http.StatusNotFound {
		return ErrNotFound
	}
	if status >= 500 {
		return ErrServer
	}
	if status >= 400 {
		return ErrClient
	}
	return ErrNone
}

// Client SOLO 上游 HTTP 客户端。Host 字段可覆盖便于测试。
type Client struct {
	// HTTP 用于短 JSON 请求（ExchangeToken/模型/签到/积分），有总超时兜底。
	HTTP *http.Client
	// StreamHTTP 用于 SSE 流式对话：不设总超时，避免长流被截断；
	// 通过 Transport.ResponseHeaderTimeout 兜底「上游一直不返回首字节」的悬挂。
	// 与 HTTP 共享同一 Transport（连接池复用）。nil 时 ChatStream 回退 HTTP。
	StreamHTTP *http.Client

	AgentHost string // https://trae-api-cn.mchost.guru
	UgHost    string // https://api.trae.cn
	OAuthHost string // https://api.trae.com.cn
	ClientID  string // en1oxy7wnw8j9n
}

// New 生产默认值。配置连接池减少 TLS 握手。
func New() *Client {
	tr := &http.Transport{
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   20,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: 120 * time.Second, // 首字节兜底（长推理预留），不限制整流时长
	}
	return &Client{
		HTTP:       &http.Client{Timeout: 120 * time.Second, Transport: tr},
		StreamHTTP: &http.Client{Transport: tr}, // 无总超时
		AgentHost:  AgentHost,
		UgHost:     UgHost,
		OAuthHost:  OAuthHost,
		ClientID:   ClientID,
	}
}

func (c *Client) agentBase() string { return c.AgentHost }
func (c *Client) ugBase() string    { return c.UgHost }
func (c *Client) oauthBase() string { return c.OAuthHost }

// doJSON 发请求并解 JSON；HTTP 非 2xx 时返回带 body 片段的 *Error。
func (c *Client) doJSON(req *http.Request) (json.RawMessage, error) {
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 400 {
		kind := Classify(resp.StatusCode, string(raw))
		return nil, &Error{Kind: kind, Status: resp.StatusCode, Msg: truncate(string(raw), 200)}
	}
	return raw, nil
}

// RefreshToken 通过 ExchangeToken 强制刷新 access token（refreshToken 轮换）。
// 成功时更新 a 的字段；调用方负责 SaveAtomic。全程持 a 写锁。
func (c *Client) RefreshToken(a *auth.Auth) error {
	a.Lock()
	defer a.Unlock()
	return c.refreshLocked(a)
}

// RefreshTokenIfNeeded 仅当 token 在 skew 内即将过期（或已过期）时才刷新，
// 返回是否真正刷新。持锁内重查，避免并发请求对同一账号重复 ExchangeToken 轮换。
// 调用方仅在 returned 为 true 时需要 SaveAtomic。
func (c *Client) RefreshTokenIfNeeded(a *auth.Auth, skew time.Duration) (bool, error) {
	a.Lock()
	defer a.Unlock()
	if !a.NeedsRefreshLocked(skew) {
		return false, nil
	}
	if err := c.refreshLocked(a); err != nil {
		return false, err
	}
	return true, nil
}

// refreshLocked 是 RefreshToken 的持锁内部实现；调用方必须已持有 a 写锁。
// 任何失败路径都不改写 a 字段，保证旧 refreshToken 可重试。
func (c *Client) refreshLocked(a *auth.Auth) error {
	if strings.TrimSpace(a.RefreshToken) == "" {
		return fmt.Errorf("no refreshToken")
	}
	host := a.ApiHost
	if host == "" {
		host = c.oauthBase()
	}
	body := map[string]any{
		"ClientID":     c.ClientID,
		"RefreshToken": a.RefreshToken, // 已持 a 写锁，直接读
		"ClientSecret": "-",
		"UserID":       "",
	}
	raw, _ := json.Marshal(body)
	req, err := http.NewRequest(http.MethodPost, host+EpExchange, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	OAuthHeaders(req)
	data, err := c.doJSON(req)
	if err != nil {
		return err
	}
	var resp struct {
		Result struct {
			Token               string `json:"Token"`
			TokenExpireAt       int64  `json:"TokenExpireAt"`
			TokenExpireDuration int64  `json:"TokenExpireDuration"`
			RefreshToken        string `json:"RefreshToken"`
			RefreshExpireAt     int64  `json:"RefreshExpireAt"`
		} `json:"Result"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return fmt.Errorf("exchange parse: %w", err)
	}
	if resp.Result.Token == "" {
		return fmt.Errorf("refresh_failed: no token in response — re-login required")
	}
	a.AccessToken = resp.Result.Token
	if resp.Result.RefreshToken != "" {
		a.RefreshToken = resp.Result.RefreshToken
	}
	// 过期时间：优先 TokenExpireAt（上游返回毫秒，需归一化为 Unix 秒）
	if resp.Result.TokenExpireAt > 0 {
		a.ExpiresAt = normalizeExpiresAt(resp.Result.TokenExpireAt)
	} else if resp.Result.TokenExpireDuration > 0 {
		a.ExpiresAt = time.Now().Add(time.Duration(resp.Result.TokenExpireDuration) * time.Second).Unix()
	}
	return nil
}

// normalizeExpiresAt 把 ExchangeToken 的 TokenExpireAt 归一化为 Unix 秒。
// 上游返回毫秒（如 1786847930141），auth 文件用秒（1786847930）。
// 毫秒时间戳 ~1.7e12，秒时间戳 ~1.7e9，用 1e12 区分。
func normalizeExpiresAt(v int64) int64 {
	if v > 1e12 {
		return v / 1000
	}
	return v
}

// ChatStream 发 llm_utils_chat 请求并返回原始 SSE body 流（调用方负责 Close）。
// 非 2xx 时 rc 为 nil、body 为上游响应体（供调用方 Classify）、err 为 nil；
// 只有传输层失败才返回 err。
func (c *Client) ChatStream(a *auth.Auth, body []byte) (rc io.ReadCloser, status int, respBody []byte, err error) {
	req, err := http.NewRequest(http.MethodPost, c.agentBase()+EpChat, bytes.NewReader(PrepareBody(body)))
	if err != nil {
		return nil, 0, nil, err
	}
	SOLOHeaders(req, a, true)
	// 用专用流客户端（无总超时），避免长 SSE 流被 HTTP.Timeout 截断。
	hc := c.HTTP
	if c.StreamHTTP != nil {
		hc = c.StreamHTTP
	}
	resp, err := hc.Do(req)
	if err != nil {
		log.Printf("chat_stream uid=%s: transport error: %v", a.UID, err)
		return nil, 0, nil, err
	}
	if resp.StatusCode >= 400 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		kind := Classify(resp.StatusCode, string(raw))
		log.Printf("chat_stream uid=%s: upstream %d %s body=%s",
			a.UID, resp.StatusCode, kind, truncate(string(raw), 200))
		return nil, resp.StatusCode, raw, nil
	}
	return resp.Body, resp.StatusCode, nil, nil
}

// ModelInfo 动态模型信息。
type ModelInfo struct {
	ID            string
	Name          string
	ContextWindow int64 // = maxInputTokens
	MaxTokens     int64 // = maxOutputTokens
}

// FetchModels 拉 SOLO 模型表（get_detail_param，32 配置）。
func (c *Client) FetchModels(a *auth.Auth) ([]ModelInfo, error) {
	body := map[string]any{
		"function":            Function,
		"config_names":        nil,
		"need_prompt":         false,
		"current_config_info": nil,
		"poly_prompt":         true,
		"mode_type":           nil,
		"agent_type":          nil,
	}
	raw, _ := json.Marshal(body)
	req, err := http.NewRequest(http.MethodPost, c.agentBase()+EpModels, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	SOLOHeaders(req, a, false)
	data, err := c.doJSON(req)
	if err != nil {
		return nil, err
	}
	var resp struct {
		ConfigInfoList []struct {
			ConfigName    string `json:"config_name"`
			DisplayConfig struct {
				DisplayName string `json:"display_name"`
			} `json:"display_config"`
			ModelDetailList []struct {
				ModelName string `json:"model_name"`
			} `json:"model_detail_list"`
		} `json:"config_info_list"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("models parse: %w", err)
	}
	out := make([]ModelInfo, 0, len(resp.ConfigInfoList))
	for _, cfg := range resp.ConfigInfoList {
		if cfg.ConfigName == "" {
			continue
		}
		out = append(out, ModelInfo{
			ID:   cfg.ConfigName,
			Name: cfg.DisplayConfig.DisplayName,
		})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("models api returned empty list")
	}
	return out, nil
}

// CheckinStatus 查询签到状态。
func (c *Client) CheckinStatus(a *auth.Auth) (checkedIn bool, credits int64, enable bool, err error) {
	req, err := http.NewRequest(http.MethodPost, c.ugBase()+EpCheckinStatus, bytes.NewReader([]byte("{}")))
	if err != nil {
		return false, 0, false, err
	}
	UgHeaders(req, a)
	data, err := c.doJSON(req)
	if err != nil {
		return false, 0, false, err
	}
	var resp struct {
		CheckedIn bool  `json:"checked_in"`
		Credits   int64 `json:"credits"`
		Enable    bool  `json:"enable"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return false, 0, false, fmt.Errorf("checkin status parse: %w", err)
	}
	return resp.CheckedIn, resp.Credits, resp.Enable, nil
}

// CheckinClaimBusinessError 表示签到接口 HTTP 200 但业务码非 0（如 9074 上游限流）。
type CheckinClaimBusinessError struct {
	Code    int
	Message string
}

func (e *CheckinClaimBusinessError) Error() string {
	return fmt.Sprintf("checkin claim business error: code=%d message=%s", e.Code, e.Message)
}

// Unwrap 让 errors.As/Is 可按 ErrSoftRate 分类处理。
func (e *CheckinClaimBusinessError) Unwrap() error {
	kind := ErrClient
	if e.Code == 9074 { // 上游限流：可短冷却后重试
		kind = ErrSoftRate
	}
	return &Error{Kind: kind, Status: http.StatusOK, Msg: e.Message}
}

// CheckinClaim 执行签到。
func (c *Client) CheckinClaim(a *auth.Auth) error {
	req, err := http.NewRequest(http.MethodPost, c.ugBase()+EpCheckinClaim, bytes.NewReader([]byte("{}")))
	if err != nil {
		return err
	}
	UgHeaders(req, a)
	// 实测设备号会被上游风控拉黑（未签到状态下恒 9074「人数过多」，
	// 换新号立刻 code=0）。签到固定改用全新随机设备号；不落盘，
	// a.DeviceID 对话等其余链路语义不变。
	req.Header.Set("X-Device-Id", auth.NewDeviceID())
	data, err := c.doJSON(req)
	if err != nil {
		return err
	}
	// 上游用 HTTP 200 + 业务码表达失败（9074 = 当前参与用户太多）；
	// 不解析就会被误判为签到成功。空响应体保持旧的「成功」语义。
	if len(bytes.TrimSpace(data)) > 0 {
		var resp struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		}
		if err := json.Unmarshal(data, &resp); err != nil {
			return fmt.Errorf("checkin claim parse: %w", err)
		}
		if resp.Code != 0 {
			return &CheckinClaimBusinessError{Code: resp.Code, Message: resp.Message}
		}
	}
	return nil
}

// CheckinClaimWithRetry 带退避的签到：9074/软限流是高峰期瞬时限流（实测同
// token 换个时刻立刻通过），间隔 backoff 重试，共 attempts 次。
// 非限流错误重试无意义，立即返回。退避期间 ctx 取消则立即停止，
// 不再发后续请求白耗上游配额。
func (c *Client) CheckinClaimWithRetry(ctx context.Context, a *auth.Auth, backoff time.Duration, attempts int) error {
	var err error
	for i := 0; i < attempts; i++ {
		if i > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(backoff):
			}
		}
		err = c.CheckinClaim(a)
		if err == nil {
			return nil
		}
		var be *CheckinClaimBusinessError
		var ue *Error
		if !((errors.As(err, &be) && be.Code == 9074) ||
			(errors.As(err, &ue) && ue.Kind == ErrSoftRate)) {
			return err
		}
	}
	return err
}

// activityTypeFission 裂变奖励的 activity_type：必须带 activity_id 走
// fission/grant 单独领（实测传 activity_type 一律 4001）。
const activityTypeFission = 103

// activityTypeCheckin 签到活动的 activity_type。它归签到链路（checkin_credits/claim）
// 管，activity/action 对它恒回 9090 —— 混进来只会让面板多一条假失败。
const activityTypeCheckin = 104

// activityIDCodeFissionPrefix 邀请裂变活动的 id 前缀。上游按 id 分端点：
// code_fission_* 走 code_fission/grant，work_fission_* 走 work_fission/grant；
// 打错端点恒回 9090（2026-11-03 真号对照：同一 id 换端点 9090 → 9070）。
const activityIDCodeFissionPrefix = "code_fission"

// fissionGrantPath 按 activity_id 选裂变领取端点。
func fissionGrantPath(id string) string {
	if strings.HasPrefix(id, activityIDCodeFissionPrefix) {
		return EpCodeFissionGrant
	}
	return EpFissionGrant
}

// grantPending 上游「现在领不到」的业务码：不是失败，下一轮自然会再试。
// 9069/9090 活动暂不可用（两条链路各一个）/ 9070 暂无领取权限。
func grantPending(code int) bool { return code == 9069 || code == 9090 || code == 9070 }

// boolish 兼容上游把布尔下发成 "true"/"false" 字符串的形态。
// 纯 bool 会让整条响应 Unmarshal 失败，把「已领取」误报成解析错误。
type boolish bool

// UnmarshalJSON 接受 true/false、"true"/"false"（大小写与空白不敏感）与数字 0/1；
// 其余形态按 false 处理，不中断整条响应的解析。
func (b *boolish) UnmarshalJSON(raw []byte) error {
	s := strings.Trim(strings.TrimSpace(string(raw)), `"`)
	switch strings.ToLower(s) {
	case "true", "1":
		*b = true
	default:
		*b = false
	}
	return nil
}

// workExtra 领取结论只在这一个对象里（activity/action 的响应）。
// granted=true = 这个号已经领到（agent 侧），或本次刚领到；prize_text 是上游给的
// 中文结果（券名），不是我们编的。
type workExtra struct {
	Eligible  boolish `json:"eligible"`   // 是否在活动资格名单内
	Grantable boolish `json:"grantable"`  // 是否可领（false+granted=已领过）
	Granted   boolish `json:"granted"`    // 已领取
	AutoGrant boolish `json:"auto_grant"` // 服务端自动发放类活动
	PrizeText string  `json:"prize_text"`
}

// activityRow 活动清单里的一条（含上游给出的资格/领取状态）。
type activityRow struct {
	ID      string    `json:"activity_id"`
	Type    int       `json:"activity_type"`
	Enabled bool      `json:"Enabled"`
	Start   int64     `json:"start_time_ms"`
	End     int64     `json:"end_time_ms"`
	Extra   workExtra `json:"work_extra"`
}

// ugPost 打一条 ug 接口并解出业务码与 work_extra。
// REST 层永远回 200，结论只能看 code（同签到：不能只看 HTTP 状态判成败）。
func (c *Client) ugPost(a *auth.Auth, path, body string) (code int, msg string, we workExtra, err error) {
	req, err := http.NewRequest(http.MethodPost, c.ugBase()+path, strings.NewReader(body))
	if err != nil {
		return 0, "", we, err
	}
	UgHeaders(req, a)
	data, err := c.doJSON(req)
	if err != nil {
		return 0, "", we, err
	}
	var r struct {
		Code      int       `json:"code"`
		Message   string    `json:"message"`
		Msg       string    `json:"msg"`
		WorkExtra workExtra `json:"work_extra"`
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return 0, "", we, fmt.Errorf("%s parse: %w", path, err)
	}
	return r.Code, firstNonEmpty(r.Message, r.Msg), r.WorkExtra, nil
}

func firstNonEmpty(s1, s2 string) string {
	if s1 != "" {
		return s1
	}
	return s2
}

// ClaimActivities 一键领取权益/活动包，返回每条有结论的 note（前端直接展示）。
//
// 三条链路（2026-10-25 / 2026-11-03 本仓库真号实测）：
//   - activity_type==103 的裂变奖励必须带 activity_id 单独领（传 activity_type 一律 4001），
//     且端点按 id 前缀分叉：code_fission_* 只认 code_fission/grant、
//     work_fission_* 只认 work_fission/grant，打错端点恒回 9090；
//   - 其余活动走 activity/action：它是唯一会回 work_extra（granted/grantable/prize_text）
//     的接口；上游对部分活动（student_auth_reward 实测）只回 `{}`，没有到账结论，
//     此时必须以「领取后复查 granted」为准，不能凭空判定成功或失败；
//   - grant_work_benefit 是兜底总入口（服务端按账号可领清单自行发放），覆盖 action
//     不认的那几类（新人/发消息/学生认证/桌面下载）。该入口可能被上游整体关闭，
//     对全部参数恒回 9069，属正常响应，如实展示即可。
//
// 签到活动（activity_type==104）不在本函数范围：它归 checkin_credits/claim 管，
// action 对它恒回 9090，混进来只会多一条假失败。
//
// notes 只写「哪条、什么结论」，不写积分数字——响应体里没有可信的到账额度。
// 每条活动都进 notes（含「暂不可用」），claimed 只在确实领到时为 true：
// 只回一句笼统提示时，用户分不清是没得领、被上游拒还是已经领过。
func (c *Client) ClaimActivities(a *auth.Auth) ([]string, bool, error) {
	var notes []string
	var errs []error
	var accepted []string // action 受理但响应体无结论，待复查
	claimed := false

	acts, err := c.activityList(a)
	if err != nil {
		errs = append(errs, fmt.Errorf("activity list: %w", err))
	}
	// 领取前快照：复查时用它判断 granted 是否真的翻转，而不是相信空 body。
	before := map[string]bool{}
	for _, x := range acts {
		before[x.ID] = bool(x.Extra.Granted)
	}
	now := time.Now().UnixMilli()
	for _, x := range acts {
		if !x.Enabled || (x.Start != 0 && now < x.Start) || (x.End != 0 && now > x.End) {
			continue
		}
		// 已领过的直接给结论，不再打上游白耗一次写请求。
		if before[x.ID] {
			notes = append(notes, x.ID+"：此前已领取")
			continue
		}
		if x.Type == activityTypeCheckin {
			continue // 签到链路另管
		}
		if x.Type == activityTypeFission {
			fbody, merr := json.Marshal(map[string]any{"activity_id": x.ID, "req_source": 1})
			if merr != nil {
				errs = append(errs, fmt.Errorf("%s: %w", x.ID, merr))
				continue
			}
			gcode, gmsg, _, gerr := c.ugPost(a, fissionGrantPath(x.ID), string(fbody))
			switch {
			case gerr != nil:
				errs = append(errs, fmt.Errorf("%s: %w", x.ID, gerr))
				notes = append(notes, x.ID+"：领取失败（网络或解析错误）")
			case gcode == 0:
				notes = append(notes, x.ID+"：已领取")
				claimed = true
			case grantPending(gcode):
				notes = append(notes, claimNote(x.ID, gcode, false))
			default:
				errs = append(errs, fmt.Errorf("%s: code=%d %s", x.ID, gcode, gmsg))
				notes = append(notes, claimNote(x.ID, gcode, true))
			}
			continue
		}
		abody, merr := json.Marshal(map[string]any{"activity_id": x.ID, "req_source": 1})
		if merr != nil {
			errs = append(errs, fmt.Errorf("%s: %w", x.ID, merr))
			continue
		}
		acode, amsg, we, aerr := c.ugPost(a, EpActivityAction, string(abody))
		switch {
		case aerr != nil:
			errs = append(errs, fmt.Errorf("%s: %w", x.ID, aerr))
			notes = append(notes, x.ID+"：领取失败（网络或解析错误）")
		case acode == 0 && bool(we.Granted):
			notes = append(notes, x.ID+"：已领取"+prizeSuffix(we.PrizeText))
			claimed = true
		case acode == 0:
			// 受理但响应体无语义（student_auth_reward 实测回 {}）：单看它无法判定
			// 到账与否，交给下面的复查。
			accepted = append(accepted, x.ID)
		case grantPending(acode):
			notes = append(notes, claimNote(x.ID, acode, false))
		default:
			errs = append(errs, fmt.Errorf("%s: code=%d %s", x.ID, acode, amsg))
			notes = append(notes, claimNote(x.ID, acode, true))
		}
	}
	// 兜底总入口：action 不认的那几类活动靠它。
	// device_id 来自导入凭证（边界外数据），走 Marshal 防注入。
	bbody, merr := json.Marshal(map[string]any{"trae_client": "Lite", "device_id": a.DeviceID})
	if merr != nil {
		errs = append(errs, fmt.Errorf("权益领取: %w", merr))
		notes = append(notes, "权益包：领取失败（请求构造错误）")
	} else {
		bcode, bmsg, _, berr := c.ugPost(a, EpGrantBenefit, string(bbody))
		switch {
		case berr != nil:
			errs = append(errs, fmt.Errorf("权益领取: %w", berr))
			notes = append(notes, "权益包：领取失败（网络或解析错误）")
		case bcode == 0:
			notes = append(notes, "权益包：已领取")
			claimed = true
		case grantPending(bcode):
			notes = append(notes, claimNote("权益包", bcode, false))
		default:
			errs = append(errs, fmt.Errorf("权益领取: code=%d %s", bcode, bmsg))
			notes = append(notes, claimNote("权益包", bcode, true))
		}
	}
	// 复查：上游用 HTTP 200 + 空 body 受理活动（student_auth_reward 实测），
	// 到账与否只能看 granted 是否翻转。只在真有活动被受理时才复查，省一次请求。
	if len(accepted) > 0 {
		if afterActs, aerr := c.activityList(a); aerr != nil {
			// 复查失败不等于领取失败：上游已受理，只是确认不了到账。
			// 仍要逐条给出结论，不能静默漏掉这些活动。
			for _, id := range accepted {
				notes = append(notes, id+"：已受理，复查失败（无法确认到账）")
			}
			errs = append(errs, fmt.Errorf("activity recheck: %w", aerr))
		} else {
			after := map[string]workExtra{}
			for _, x := range afterActs {
				after[x.ID] = x.Extra
			}
			for _, id := range accepted {
				if bool(after[id].Granted) {
					notes = append(notes, id+"：已领取"+prizeSuffix(after[id].PrizeText))
					claimed = true
				} else {
					notes = append(notes, id+"：上游未发放（活动可能已结束或账号无资格）")
				}
			}
		}
	}
	if len(errs) > 0 {
		return notes, claimed, errors.Join(errs...)
	}
	return notes, claimed, nil
}

// claimNote 把上游业务码翻成用户能看懂的一行结论：区分「暂不可用」与「领取失败」，
// 否则面板只有一句笼统提示，用户分不清是没得领还是被上游拒。
// 只带 code 不带上游原文——上游 message 可能夹带内部信息，原文只进服务端日志。
func claimNote(id string, code int, failed bool) string {
	reason := "暂不可用"
	if failed {
		reason = "领取失败"
	}
	return fmt.Sprintf("%s：%s（code %d）", id, reason, code)
}

// activityList 拉活动清单（含有效期与 Enabled）。
func (c *Client) activityList(a *auth.Auth) ([]activityRow, error) {
	req, err := http.NewRequest(http.MethodPost, c.ugBase()+EpActivityInfo, strings.NewReader(`{"req_source":1}`))
	if err != nil {
		return nil, err
	}
	UgHeaders(req, a)
	data, err := c.doJSON(req)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Code       int           `json:"code"`
		Message    string        `json:"message"`
		Msg        string        `json:"msg"`
		Activities []activityRow `json:"commercial_activities"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("activity info parse: %w", err)
	}
	// 与 ugPost 同约定：REST 层恒 200，结论看 code。业务码非 0 时若当成
	// 「清单为空」，复查阶段就会把已受理的活动误判成「上游未发放」——
	// 那是错误结论，必须作为错误上抛（复查侧会落到「复查失败」分支）。
	if resp.Code != 0 {
		return nil, fmt.Errorf("activity info: code=%d %s", resp.Code, firstNonEmpty(resp.Message, resp.Msg))
	}
	return resp.Activities, nil
}

func prizeSuffix(p string) string {
	if p == "" {
		return ""
	}
	return "（" + p + "）"
}

// UserEntUsage 聚合积分（ide_user_ent_usage 的 credits_limit 求和）。
func (c *Client) UserEntUsage(a *auth.Auth) (remain int64, err error) {
	remain, _, _, _, err = c.EntUsage(a)
	return remain, err
}

// EntUsage 查询账号额度明细（积分总量/已用/剩余/权益包数）。
// remain = limit - used，usage.credits_amount 是已用积分（实测）。
func (c *Client) EntUsage(a *auth.Auth) (remain, limit, used int64, packs int, err error) {
	req, err := http.NewRequest(http.MethodPost, c.ugBase()+EpEntUsage, bytes.NewReader([]byte("{}")))
	if err != nil {
		return 0, 0, 0, 0, err
	}
	UgHeaders(req, a)
	data, err := c.doJSON(req)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	var resp struct {
		UserEntitlementPackList []struct {
			EntitlementBaseInfo struct {
				Quota struct {
					CreditsLimit int64 `json:"credits_limit"`
				} `json:"quota"`
			} `json:"entitlement_base_info"`
			Usage struct {
				CreditsAmount float64 `json:"credits_amount"`
			} `json:"usage"`
		} `json:"user_entitlement_pack_list"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return 0, 0, 0, 0, fmt.Errorf("ent usage parse: %w", err)
	}
	for _, p := range resp.UserEntitlementPackList {
		l := p.EntitlementBaseInfo.Quota.CreditsLimit
		if l <= 0 {
			continue
		}
		u := int64(p.Usage.CreditsAmount)
		limit += l
		used += u
		remain += l - u
		packs++
	}
	return remain, limit, used, packs, nil
}

// GetUserInfo 查询账号信息（登录用）。
func (c *Client) GetUserInfo(a *auth.Auth) (uid, nickname, enterpriseID string, err error) {
	host := a.ApiHost
	if host == "" {
		host = c.oauthBase()
	}
	body := map[string]any{"ReqSource": "IDE", "IDEVersion": IdeVersion}
	raw, _ := json.Marshal(body)
	req, err := http.NewRequest(http.MethodPost, host+EpUserInfo, bytes.NewReader(raw))
	if err != nil {
		return "", "", "", err
	}
	OAuthHeaders(req)
	req.Header.Set("X-Cloudide-Token", a.JWT()) // 读锁快照
	data, err := c.doJSON(req)
	if err != nil {
		return "", "", "", err
	}
	var resp struct {
		Result struct {
			UserID       string `json:"UserID"`
			ScreenName   string `json:"ScreenName"`
			EnterpriseID string `json:"EnterpriseID"`
		} `json:"Result"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return "", "", "", fmt.Errorf("userinfo parse: %w", err)
	}
	return resp.Result.UserID, resp.Result.ScreenName, resp.Result.EnterpriseID, nil
}

func truncate(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return s[:n]
	}
	return s
}
