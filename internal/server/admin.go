// 管理面板（/admin）：管理接口经 withAdminAuth 校验（未登录返回 401）；CLI 操作留待开发。
package server

import (
	_ "embed"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"sync"
	"time"

	"trae2api-web/internal/pool"
	"trae2api-web/internal/upstream"
)

//go:embed admin.html
var adminPageHTML []byte

// adminPage 返回内嵌 HTML 面板（深色简洁风，无外部依赖）。
func (h *Handler) adminPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(adminPageHTML)
}

// adminCredits 查询全部账号的实时额度 + 签到状态（并发拉取上游）。
func (h *Handler) adminCredits(w http.ResponseWriter, r *http.Request) {
	type acct struct {
		UID            string `json:"uid"`
		Nickname       string `json:"nickname"`
		Remain         int64  `json:"remain"`
		Limit          int64  `json:"limit"`
		Used           int64  `json:"used"`
		Packs          int    `json:"packs"`
		CheckedIn      bool   `json:"checked_in"`
		CheckinCredits int64  `json:"checkin_credits"`
		CheckinEnable  bool   `json:"checkin_enable"`
		Cooling        bool   `json:"cooling"`
		Disabled       bool   `json:"disabled"`
		Error          string `json:"error,omitempty"`
	}

	st := h.cfg.Pool.List()
	out := make([]acct, len(st))
	var wg sync.WaitGroup
	for i, s := range st {
		wg.Add(1)
		go func(i int, s pool.Status) {
			defer wg.Done()
			a := h.cfg.Pool.AuthByUID(s.UID)
			if a == nil {
				out[i] = acct{UID: s.UID, Nickname: s.Nickname, Error: "no auth found"}
				return
			}
			var ac acct
			ac.UID = s.UID
			ac.Nickname = s.Nickname
			ac.Cooling = s.Cooling
			ac.Disabled = s.Disabled
			remain, limit, used, packs, err := h.cfg.Upstream.EntUsage(a)
			if err != nil {
				log.Printf("admin credits ent-usage %s: %v", s.UID, err)
				ac.Error = "ent_usage: query failed"
			} else {
				ac.Remain, ac.Limit, ac.Used, ac.Packs = remain, limit, used, packs
			}
			checkedIn, credits, enable, cerr := h.cfg.Upstream.CheckinStatus(a)
			if cerr != nil {
				log.Printf("admin credits checkin %s: %v", s.UID, cerr)
				if ac.Error != "" {
					ac.Error += "; "
				}
				ac.Error += "checkin: query failed"
			} else {
				ac.CheckedIn, ac.CheckinCredits, ac.CheckinEnable = checkedIn, credits, enable
			}
			out[i] = ac
		}(i, s)
	}
	wg.Wait()

	writeJSON(w, http.StatusOK, map[string]any{
		"fetched_at": time.Now().Format("2006-01-02 15:04:05"),
		"accounts":   out,
	})
}

// checkinRetryBackoff 签到重试间隔：9074 是早高峰瞬时限流，等 3 秒再试基本就能过。
// 包级变量便于测试置 0，避免用例拖慢。
var checkinRetryBackoff = 3 * time.Second

// adminCheckin POST /admin/api/accounts/{uid}/checkin：手动签到。
// CheckinClaimWithRetry 解析业务码并对 9074 瞬时限流自动退避重试；
// 即使业务码为 0 也复查签到状态，未生效按限流处理。
func (h *Handler) adminCheckin(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	a := h.cfg.Pool.AuthByUID(uid)
	if a == nil {
		writeOpenAIError(w, http.StatusNotFound, "not_found", "no auth for uid")
		return
	}
	checkedIn, _, enable, err := h.cfg.Upstream.CheckinStatus(a)
	if err != nil {
		log.Printf("admin checkin status %s: %v", uid, err)
		writeOpenAIError(w, http.StatusBadGateway, "checkin_status_failed", "upstream checkin status query failed")
		return
	}
	result := "ok"
	switch {
	case checkedIn:
		result = "already_checked_in"
	case !enable:
		result = "disabled"
	default:
		if err := h.cfg.Upstream.CheckinClaimWithRetry(r.Context(), a, checkinRetryBackoff, 3); err != nil {
			status, code, msg := http.StatusBadGateway, "checkin_failed", "upstream checkin failed"
			var be *upstream.CheckinClaimBusinessError
			var ue *upstream.Error
			switch {
			case errors.As(err, &be) && be.Code == 9074:
				status, code = http.StatusTooManyRequests, "checkin_rate_limited"
				msg = fmt.Sprintf("upstream busy (code %d: %s)", be.Code, be.Message)
			case errors.As(err, &be):
				status, code = http.StatusBadGateway, "checkin_failed"
				msg = fmt.Sprintf("upstream rejected checkin (code %d: %s)", be.Code, be.Message)
			case errors.As(err, &ue) && ue.Kind == upstream.ErrSoftRate:
				status, code, msg = http.StatusTooManyRequests, "checkin_rate_limited", "upstream busy, please retry later"
			}
			log.Printf("admin checkin claim %s: %v", uid, err)
			writeOpenAIError(w, status, code, msg)
			return
		}
		// claim 返回 200 不代表成功：复查状态，避免把 9074 限流误报为签到成功。
		ok, _, _, cerr := h.cfg.Upstream.CheckinStatus(a)
		if cerr != nil {
			log.Printf("admin checkin recheck %s: %v", uid, cerr)
			writeOpenAIError(w, http.StatusBadGateway, "checkin_status_failed", "upstream checkin status query failed")
			return
		}
		if !ok {
			writeOpenAIError(w, http.StatusTooManyRequests, "checkin_rate_limited", "checkin not applied (upstream busy or rate limited)")
			return
		}
	}

	// 签到可能增加额度，刷新后尝试解冻。
	resp := map[string]any{"uid": uid, "result": result, "checked_in": result != "disabled"}
	if remain, limit, used, packs, uerr := h.cfg.Upstream.EntUsage(a); uerr == nil {
		h.cfg.Pool.ReenableIfCredits(uid, remain)
		resp["remain"], resp["limit"], resp["used"], resp["packs"] = remain, limit, used, packs
	} else {
		log.Printf("admin checkin ent-usage %s: %v", uid, uerr)
		resp["credits_error"] = "usage query failed"
	}
	writeJSON(w, http.StatusOK, resp)
}

// adminClaimBenefits POST /admin/api/accounts/{uid}/benefits/claim：一键领取权益/活动包。
// ClaimActivities 已把「现在领不到」（9069/9090/9070）过滤为非错误，这里只需透传
// notes 与错误；errors.Join 聚合下可能部分成功部分失败，失败响应也带 notes。
// claimed=false + 完整 notes 是正常结果（没有可领项），不是失败。
func (h *Handler) adminClaimBenefits(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	a := h.cfg.Pool.AuthByUID(uid)
	if a == nil {
		writeOpenAIError(w, http.StatusNotFound, "not_found", "no auth for uid")
		return
	}
	notes, claimed, err := h.cfg.Upstream.ClaimActivities(a)
	if notes == nil {
		notes = []string{} // 空清单也回 []，前端据此区分「没有活动」与「请求失败」
	}
	if err != nil {
		log.Printf("admin claim benefits %s: %v", uid, err)
		// 不泄露上游原文给前端，只给 code 级摘要；附带已成功部分的 notes，
		// 避免 errors.Join 聚合下「部分成功被整体 502 掩盖」诱导反复重试。
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"error": map[string]any{
				"code": "claim_failed", "message": "benefit claim partially failed, see server log", "type": "api_error",
			},
			"notes": notes,
		})
		return
	}
	resp := map[string]any{"uid": uid, "claimed": claimed, "notes": notes}
	if remain, limit, used, packs, uerr := h.cfg.Upstream.EntUsage(a); uerr == nil {
		h.cfg.Pool.ReenableIfCredits(uid, remain)
		resp["remain"], resp["limit"], resp["used"], resp["packs"] = remain, limit, used, packs
	} else {
		log.Printf("admin claim ent-usage %s: %v", uid, uerr)
		resp["credits_error"] = "usage query failed"
	}
	writeJSON(w, http.StatusOK, resp)
}

// adminModels GET /admin/api/models：当前账号池可用的模型清单（只读）。
// 优先动态拉取上游模型表；无可用账号或拉取失败时回退静态表，并标注 source。
func (h *Handler) adminModels(w http.ResponseWriter, r *http.Request) {
	type model struct {
		ID            string `json:"id"`
		DisplayName   string `json:"display_name,omitempty"`
		ContextLength int64  `json:"context_length"`
		MaxTokens     int64  `json:"max_tokens"`
	}
	const defaultContextLength = int64(131072)

	source := "dynamic"
	fetchedAt := time.Now()
	infos := h.fetchDynamicModels()
	out := make([]model, 0, len(infos))
	if len(infos) > 0 {
		// 动态数据有 1h 缓存，展示缓存时间而非请求时间，避免把旧数据标成刚更新。
		dynamicModelsCache.RLock()
		if !dynamicModelsCache.fetched.IsZero() {
			fetchedAt = dynamicModelsCache.fetched
		}
		dynamicModelsCache.RUnlock()
		for _, mi := range infos {
			ctx := mi.ContextWindow
			if ctx == 0 {
				ctx = defaultContextLength
			}
			out = append(out, model{
				ID:            mi.ID,
				DisplayName:   mi.Name,
				ContextLength: ctx,
				MaxTokens:     mi.MaxTokens,
			})
		}
	} else {
		source = "static"
		for _, m := range staticModels {
			id, ok := m["id"].(string)
			if !ok || id == "" {
				continue
			}
			ctx := defaultContextLength
			if v, ok := m["context_length"].(int); ok && v > 0 {
				ctx = int64(v)
			}
			out = append(out, model{ID: id, ContextLength: ctx})
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"fetched_at": fetchedAt.Format("2006-01-02 15:04:05"),
		"source":     source,
		"count":      len(out),
		"models":     out,
	})
}

// adminUsage GET /admin/api/usage：最近请求用量 + 汇总（持久化保留最近 20000 条，不含正文与密钥）。
// limit 默认 200，上限为 ring buffer 容量。
// 可选查询参数 days=1|7|30：按日期窗口过滤汇总与记录。
//   days=1 取服务器本地时区当天 00:00:00 为 since；days=7|30 取 now - days*24h 的滑动窗口。
//   记录计入条件：!rec.Time.Before(since)。缺省或非法 days 为全量模式，响应不包含 days 字段。
// 与 adminCredits / adminModels 一样经 withAdminAuth 校验（见 handler.go 路由）。
func (h *Handler) adminUsage(w http.ResponseWriter, r *http.Request) {
	limit := 200
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	if limit > usageRingCapacity {
		limit = usageRingCapacity
	}
	resp := map[string]any{
		"fetched_at": time.Now().Format("2006-01-02 15:04:05"),
		"capacity":   usageRingCapacity,
	}
	if since, days, ok := parseUsageDays(r); ok {
		resp["days"] = days
		resp["summary"] = h.usage.SummarySince(since)
		resp["records"] = h.usage.RecentSince(since, limit)
	} else {
		resp["summary"] = h.usage.Summary()
		resp["records"] = h.usage.Recent(limit)
	}
	writeJSON(w, http.StatusOK, resp)
}

// parseUsageDays 解析 days 查询参数。返回 (since, days, true) 表示命中按范围过滤；
// 缺省或非法时返回 (time.Time{}, 0, false) 走全量路径。
func parseUsageDays(r *http.Request) (time.Time, int, bool) {
	v := r.URL.Query().Get("days")
	if v == "" {
		return time.Time{}, 0, false
	}
	n, err := strconv.Atoi(v)
	if err != nil || (n != 1 && n != 7 && n != 30) {
		return time.Time{}, 0, false
	}
	now := time.Now()
	if n == 1 {
		y, mo, d := now.Date()
		start := time.Date(y, mo, d, 0, 0, 0, 0, now.Location())
		return start, 1, true
	}
	return now.Add(time.Duration(-n) * 24 * time.Hour), n, true
}
