package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"trae2api-web/internal/auth"
	"trae2api-web/internal/pool"
	"trae2api-web/internal/upstream"
)

const checkinEntBody = `{"user_entitlement_pack_list":[{"entitlement_base_info":{"quota":{"credits_limit":1000}},"usage":{"credits_amount":100}}]}`

// checkinFake 按 URL 路径分派签到相关接口；statusBodies/statusCodes 按调用顺序消费，用尽后重复最后一条。
type checkinFake struct {
	statusBodies []string
	statusCodes  []int // 0 表示 200
	statusCalls  int
	claimStatus  int
	claimBody    string
	claimBodies  []string // 按调用顺序消费（重试测试用），优先于 claimBody
	claimCalls   int
	entStatus    int
	entBody      string
}

// nextClaim 按序取 claim 响应体，用尽后重复最后一条（同 status 的语义）。
func (f *checkinFake) nextClaim() string {
	if len(f.claimBodies) == 0 {
		if f.claimBody != "" {
			return f.claimBody
		}
		return `{"code":0,"message":"success"}`
	}
	i := f.claimCalls - 1
	if i < 0 {
		i = 0
	}
	if i >= len(f.claimBodies) {
		i = len(f.claimBodies) - 1
	}
	return f.claimBodies[i]
}

func (f *checkinFake) nextStatus() (int, string) {
	if len(f.statusBodies) == 0 {
		return http.StatusOK, `{}`
	}
	i := f.statusCalls
	if i >= len(f.statusBodies) {
		i = len(f.statusBodies) - 1
	} else {
		f.statusCalls++
	}
	code := http.StatusOK
	if i < len(f.statusCodes) && f.statusCodes[i] != 0 {
		code = f.statusCodes[i]
	}
	return code, f.statusBodies[i]
}

func newCheckinUpstream(f *checkinFake) *upstream.Client {
	return &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			status, body := http.StatusOK, ""
			switch {
			case strings.HasSuffix(r.URL.Path, "/checkin_credits/status"):
				status, body = f.nextStatus()
			case strings.HasSuffix(r.URL.Path, "/checkin_credits/claim"):
				f.claimCalls++
				// 未显式设置时返回成功业务码，模拟正常的 HTTP 200 签到。
				if f.claimStatus != 0 {
					status = f.claimStatus
				}
				body = f.nextClaim()
			case strings.HasSuffix(r.URL.Path, "/ide_user_ent_usage"):
				if f.entStatus != 0 {
					status = f.entStatus
				}
				body = checkinEntBody
				if f.entBody != "" {
					body = f.entBody
				}
			}
			return &http.Response{
				StatusCode: status,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		})},
		AgentHost: "https://fake.example",
		UgHost:    "https://fake.example",
		OAuthHost: "https://fake.example",
		ClientID:  upstream.ClientID,
	}
}

func newCheckinHandler(f *checkinFake) *Handler {
	h, _ := newCheckinHandlerWithPool(f)
	return h
}

func newCheckinHandlerWithPool(f *checkinFake) (*Handler, *pool.Pool) {
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	return newAdminTestHandler(Config{Pool: p, Upstream: newCheckinUpstream(f)}), p
}

func postCheckin(h *Handler) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, withTestSession(httptest.NewRequest("POST", "/admin/api/accounts/u1/checkin", nil)))
	return rec
}

func TestAdminCheckinSuccess(t *testing.T) {
	f := &checkinFake{
		statusBodies: []string{
			`{"checked_in":false,"credits":100,"enable":true}`,
			`{"checked_in":true,"credits":100,"enable":true}`,
		},
		claimBody: `{"code":0,"message":"success"}`,
	}
	rec := postCheckin(newCheckinHandler(f))
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	var resp struct {
		Result string `json:"result"`
		Remain int64  `json:"remain"`
		Limit  int64  `json:"limit"`
		Used   int64  `json:"used"`
		Packs  int    `json:"packs"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Result != "ok" || resp.Remain != 900 || resp.Limit != 1000 || resp.Used != 100 || resp.Packs != 1 {
		t.Errorf("resp=%+v", resp)
	}
	if f.claimCalls != 1 {
		t.Errorf("claimCalls=%d want 1", f.claimCalls)
	}
}

func TestAdminCheckinAlready(t *testing.T) {
	f := &checkinFake{statusBodies: []string{`{"checked_in":true,"enable":true}`}}
	rec := postCheckin(newCheckinHandler(f))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"result":"already_checked_in"`) {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	if f.claimCalls != 0 {
		t.Errorf("claimCalls=%d want 0", f.claimCalls)
	}
}

func TestAdminCheckinDisabled(t *testing.T) {
	f := &checkinFake{statusBodies: []string{`{"checked_in":false,"enable":false}`}}
	rec := postCheckin(newCheckinHandler(f))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"result":"disabled"`) {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	if f.claimCalls != 0 {
		t.Errorf("claimCalls=%d want 0", f.claimCalls)
	}
}

// TestAdminCheckinBusinessErrorIsRateLimited HTTP 200 + 9074 不得被误报为成功。
// 9074 现在会自动重试 3 次（见 TestAdminCheckinRetryExhausted），这里只钉 429 映射。
func TestAdminCheckinBusinessErrorIsRateLimited(t *testing.T) {
	old := checkinRetryBackoff
	checkinRetryBackoff = 0
	defer func() { checkinRetryBackoff = old }()
	f := &checkinFake{
		statusBodies: []string{`{"checked_in":false,"enable":true}`},
		claimBody:    `{"code":9074,"message":"当前使用人数太多"}`,
	}
	rec := postCheckin(newCheckinHandler(f))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("code=%d want 429 body=%s", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), "checkin_rate_limited") {
		t.Errorf("body=%s", rec.Body)
	}
	if !strings.Contains(rec.Body.String(), "9074") {
		t.Errorf("body should carry upstream business code: %s", rec.Body)
	}
	if f.claimCalls != 3 {
		t.Errorf("claimCalls=%d want 3", f.claimCalls)
	}
}

// TestAdminCheckinNonRateLimitBusinessError 非 9074 业务码不可重试，应返回 502 checkin_failed。
func TestAdminCheckinNonRateLimitBusinessError(t *testing.T) {
	f := &checkinFake{
		statusBodies: []string{`{"checked_in":false,"enable":true}`},
		claimBody:    `{"code":1005,"message":"权益不足"}`,
	}
	rec := postCheckin(newCheckinHandler(f))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("code=%d want 502 body=%s", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), "checkin_failed") {
		t.Errorf("body=%s", rec.Body)
	}
	if !strings.Contains(rec.Body.String(), "1005") {
		t.Errorf("body should carry upstream business code: %s", rec.Body)
	}
	if f.claimCalls != 1 {
		t.Errorf("claimCalls=%d want 1", f.claimCalls)
	}
}

// TestAdminCheckinRetriesRateLimit 9074 瞬时限流应自动重试，第二次成功则整体成功
// （实测早高峰一次即中、隔几秒再试就过，重试让用户无感）。
func TestAdminCheckinRetriesRateLimit(t *testing.T) {
	old := checkinRetryBackoff
	checkinRetryBackoff = 0
	defer func() { checkinRetryBackoff = old }()
	f := &checkinFake{
		statusBodies: []string{
			`{"checked_in":false,"credits":100,"enable":true}`,
			`{"checked_in":true,"credits":100,"enable":true}`,
		},
		claimBodies: []string{
			`{"code":9074,"message":"当前参与用户太多"}`,
			`{"code":0,"message":"success"}`,
		},
	}
	rec := postCheckin(newCheckinHandler(f))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"result":"ok"`) {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	if f.claimCalls != 2 {
		t.Errorf("claimCalls=%d want 2", f.claimCalls)
	}
}

// TestAdminCheckinRetryExhausted 重试耗尽仍 9074 → 429，错误信息带上游业务码。
func TestAdminCheckinRetryExhausted(t *testing.T) {
	old := checkinRetryBackoff
	checkinRetryBackoff = 0
	defer func() { checkinRetryBackoff = old }()
	f := &checkinFake{
		statusBodies: []string{`{"checked_in":false,"credits":100,"enable":true}`},
		claimBodies:  []string{`{"code":9074,"message":"当前参与用户太多"}`},
	}
	rec := postCheckin(newCheckinHandler(f))
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "9074") {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	if f.claimCalls != 3 {
		t.Errorf("claimCalls=%d want 3（重试耗尽）", f.claimCalls)
	}
}

// TestAdminCheckinClaimNotApplied 业务码为 0 但复查仍显示未签到，必须返回 429 而不是假成功。
func TestAdminCheckinClaimNotApplied(t *testing.T) {
	f := &checkinFake{
		statusBodies: []string{
			`{"checked_in":false,"enable":true}`,
			`{"checked_in":false,"enable":true}`,
		},
		claimBody: `{"code":0,"message":"success"}`,
	}
	rec := postCheckin(newCheckinHandler(f))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("code=%d want 429 body=%s", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), "checkin_rate_limited") {
		t.Errorf("body=%s", rec.Body)
	}
	if f.claimCalls != 1 {
		t.Errorf("claimCalls=%d want 1", f.claimCalls)
	}
}

func TestAdminCheckinClaimHTTP429(t *testing.T) {
	f := &checkinFake{
		statusBodies: []string{`{"checked_in":false,"enable":true}`},
		claimStatus:  http.StatusTooManyRequests,
		claimBody:    `{"message":"too many requests"}`,
	}
	rec := postCheckin(newCheckinHandler(f))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("code=%d want 429 body=%s", rec.Code, rec.Body)
	}
}

func TestAdminCheckinNoAuth(t *testing.T) {
	h := newAdminTestHandler(Config{Pool: pool.New(""), Upstream: upstream.New()})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/admin/api/accounts/u1/checkin", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("code=%d want 401 body=%s", rec.Code, rec.Body)
	}
}

func TestAdminCheckinStatusError(t *testing.T) {
	f := &checkinFake{
		statusBodies: []string{`{"message":"boom"}`},
		statusCodes:  []int{http.StatusInternalServerError},
	}
	rec := postCheckin(newCheckinHandler(f))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("code=%d want 502 body=%s", rec.Code, rec.Body)
	}
	if f.claimCalls != 0 {
		t.Errorf("claimCalls=%d want 0", f.claimCalls)
	}
	if strings.Contains(rec.Body.String(), "boom") {
		t.Errorf("upstream detail leaked: %s", rec.Body)
	}
}

func TestAdminCheckinRecheckError(t *testing.T) {
	f := &checkinFake{
		statusBodies: []string{
			`{"checked_in":false,"enable":true}`,
			`{"message":"boom"}`,
		},
		statusCodes: []int{http.StatusOK, http.StatusInternalServerError},
	}
	rec := postCheckin(newCheckinHandler(f))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("code=%d want 502 body=%s", rec.Code, rec.Body)
	}
	if f.claimCalls != 1 {
		t.Errorf("claimCalls=%d want 1", f.claimCalls)
	}
}

func TestAdminCheckinEntUsageError(t *testing.T) {
	f := &checkinFake{
		statusBodies: []string{
			`{"checked_in":false,"enable":true}`,
			`{"checked_in":true,"enable":true}`,
		},
		entStatus: http.StatusInternalServerError,
		entBody:   `{"message":"boom"}`,
	}
	rec := postCheckin(newCheckinHandler(f))
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d want 200 body=%s", rec.Code, rec.Body)
	}
	body := rec.Body.String()
	if strings.Contains(body, `"remain"`) {
		t.Errorf("unexpected remain: %s", body)
	}
	if !strings.Contains(body, `"credits_error"`) {
		t.Errorf("missing credits_error: %s", body)
	}
}

func TestAdminCheckinReenablesCredits(t *testing.T) {
	f := &checkinFake{
		statusBodies: []string{
			`{"checked_in":false,"enable":true}`,
			`{"checked_in":true,"enable":true}`,
		},
	}
	h, p := newCheckinHandlerWithPool(f)
	p.Cooldown("u1", pool.CoolSoft, time.Hour, "test")
	rec := postCheckin(h)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	st, ok := p.Status("u1")
	if !ok {
		t.Fatal("missing status")
	}
	if st.Cooling {
		t.Errorf("still cooling: %+v", st)
	}
	if st.Credits != 900 {
		t.Errorf("credits=%d want 900", st.Credits)
	}
}
