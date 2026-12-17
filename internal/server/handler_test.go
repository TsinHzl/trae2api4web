package server

import (
	"encoding/json"
	"errors"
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

// errAfterReader 读到源末尾时返回自定义错误（而非 io.EOF），模拟上游流中断。
type errAfterReader struct {
	r   io.Reader
	err error
}

func (e *errAfterReader) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if err == io.EOF {
		return n, e.err
	}
	return n, err
}

// 模拟 SOLO SSE 响应（glm-5.2 回答"你好"）。
const soloSSE = "event:metadata\ndata:{\"model\":\"\",\"session_id\":\"s1\"}\n\n" +
	"event:output\ndata:{\"response\":\"你好\",\"reasoning_content\":\"想一下\",\"tool_calls\":null}\n\n" +
	"event:token_usage\ndata:{\"prompt_tokens\":5,\"completion_tokens\":2,\"total_tokens\":7}\n\n" +
	"event:done\ndata:{\"finish_reason\":\"stop\"}\n\n"

// newFakeUpstream 返回 ChatStream 走 fake 的 upstream.Client。
func newFakeUpstream(t *testing.T, behavior func(auth string) (status int, body string, isStream bool)) *upstream.Client {
	t.Helper()
	return &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			authz := r.Header.Get("Authorization")
			status, body, isStream := behavior(authz)
			ct := "application/json"
			if isStream {
				ct = "text/event-stream"
			}
			return &http.Response{
				StatusCode: status,
				Header:     http.Header{"Content-Type": []string{ct}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		})},
		AgentHost: "https://fake.example",
		UgHost:    "https://fake.example",
		OAuthHost: "https://fake.example",
		ClientID:  upstream.ClientID,
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func testPoolWith(auths ...*auth.Auth) *pool.Pool {
	p := pool.New("")
	for _, a := range auths {
		p.Add(a)
		p.SetCredits(a.UID, 1000)
	}
	return p
}

func TestChatNonStreamAggregates(t *testing.T) {
	up := newFakeUpstream(t, func(authz string) (int, string, bool) {
		if authz != "Cloud-IDE-JWT at1" {
			t.Errorf("auth=%q", authz)
		}
		return 200, soloSSE, true
	})
	h := NewHandler(Config{
		Pool:     testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}),
		Upstream: up,
	})
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("resp not json: %v body=%s", err, rec.Body)
	}
	if resp["object"] != "chat.completion" {
		t.Errorf("object=%v", resp["object"])
	}
	msg := resp["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
	if msg["content"] != "你好" {
		t.Errorf("content=%q", msg["content"])
	}
	if msg["reasoning_content"] != "想一下" {
		t.Errorf("reasoning=%q", msg["reasoning_content"])
	}
}

func TestChatStreamPassthrough(t *testing.T) {
	up := newFakeUpstream(t, func(authz string) (int, string, bool) {
		return 200, soloSSE, true
	})
	h := NewHandler(Config{
		Pool:     testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}),
		Upstream: up,
	})
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"glm-5.2","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("code=%d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Errorf("ct=%q", ct)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "你好") || !strings.Contains(body, "data: [DONE]") {
		t.Errorf("body=%q", body)
	}
}

func TestChatRotatesOnPlanLimit(t *testing.T) {
	calls := map[string]int{}
	up := newFakeUpstream(t, func(authz string) (int, string, bool) {
		calls[authz]++
		if authz == "Cloud-IDE-JWT at-bad" {
			return 200, "event:error\ndata:{\"code\":1005,\"message\":\"plan limit\",\"extra\":{\"plan\":2}}\n\n", true
		}
		return 200, soloSSE, true
	})
	p := testPoolWith(
		&auth.Auth{UID: "bad", AccessToken: "at-bad", ExpiresAt: 9999999999},
		&auth.Auth{UID: "good", AccessToken: "at-good", ExpiresAt: 9999999999},
	)
	p.SetCredits("bad", 2000)
	p.SetCredits("good", 1000)
	h := NewHandler(Config{Pool: p, Upstream: up})
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"glm-5.2","messages":[]}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	if calls["Cloud-IDE-JWT at-bad"] != 1 || calls["Cloud-IDE-JWT at-good"] != 1 {
		t.Errorf("calls=%v", calls)
	}
}

// TestChatStreamCooldownOnStreamError 流式请求中上游 event:error（如 5xx/参数错误）
// 应触发 NoteError 冷却（而非仅透传不冷却）。
func TestChatStreamCooldownOnStreamError(t *testing.T) {
	up := newFakeUpstream(t, func(authz string) (int, string, bool) {
		return 200, "event:error\ndata:{\"code\":5001,\"message\":\"upstream broke\"}\n\n", true
	})
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up})
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"glm-5.2","stream":true,"messages":[]}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	// 流内错误不应中断整个请求的 SSE 输出（仍有 event:error + [DONE]）。
	body := rec.Body.String()
	if !strings.Contains(body, "solo error") || !strings.Contains(body, "data: [DONE]") {
		t.Errorf("body=%q want error event + [DONE]", body)
	}
	st, _ := p.Status("u1")
	if st.ErrCount == 0 {
		t.Errorf("stream error should bump errCount: %+v", st)
	}
}

func TestChatAllUnavailableReturns503(t *testing.T) {
	up := newFakeUpstream(t, func(authz string) (int, string, bool) {
		return 429, `rate limited`, false
	})
	h := NewHandler(Config{
		Pool:     testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}),
		Upstream: up,
	})
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"glm-5.2","messages":[]}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 503 {
		t.Errorf("code=%d body=%s", rec.Code, rec.Body)
	}
	var e map[string]any
	json.Unmarshal(rec.Body.Bytes(), &e)
	if e["error"] == nil {
		t.Errorf("want error envelope: %s", rec.Body)
	}
}

func TestChatSessionDeadDisables(t *testing.T) {
	up := newFakeUpstream(t, func(authz string) (int, string, bool) {
		return 401, `{"code":1001,"msg":"login required"}`, false
	})
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up})
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"glm-5.2","messages":[]}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 503 {
		t.Errorf("code=%d", rec.Code)
	}
	st, _ := p.Status("u1")
	if !st.Disabled {
		t.Errorf("account should be disabled: %+v", st)
	}
}

func TestChatUnknownModelPassthrough(t *testing.T) {
	isolateDynamicModelsCache(t)
	dynamicModelsCache.Lock()
	dynamicModelsCache.ids = []upstream.ModelInfo{{ID: "glm-5.2"}}
	dynamicModelsCache.fetched = time.Now()
	dynamicModelsCache.Unlock()

	var gotModel, gotConfig string
	up := &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(r.Body)
			var payload map[string]any
			_ = json.Unmarshal(raw, &payload)
			gotModel, _ = payload["model"].(string)
			gotConfig, _ = payload["config_name"].(string)
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(soloSSE)),
			}, nil
		})},
		AgentHost: "https://fake.example",
		UgHost:    "https://fake.example",
		OAuthHost: "https://fake.example",
		ClientID:  upstream.ClientID,
	}
	h := NewHandler(Config{
		Pool:     testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}),
		Upstream: up,
	})
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"does-not-exist-xyz","messages":[]}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	if gotModel != "does-not-exist-xyz" || gotConfig != "does-not-exist-xyz" {
		t.Errorf("upstream model=%q config_name=%q want does-not-exist-xyz", gotModel, gotConfig)
	}
}

func TestMapModelPassthrough(t *testing.T) {
	isolateDynamicModelsCache(t)
	dynamicModelsCache.Lock()
	dynamicModelsCache.ids = []upstream.ModelInfo{{ID: "deepseek-v4.1-flash"}, {ID: "glm-5.2"}}
	dynamicModelsCache.fetched = time.Now()
	dynamicModelsCache.Unlock()

	h := NewHandler(Config{Pool: testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at", ExpiresAt: 9999999999}), Upstream: upstream.New()})
	cases := []struct {
		in   string
		want string
	}{
		// 已知 config_name：直接转发
		{"glm-5.2", "glm-5.2"},
		{"deepseek-v4.1-flash", "deepseek-v4.1-flash"},
		// 内部名后缀：映射回 config_name
		{"glm-5.2__dev", "glm-5.2"},
		// 未列入模型表的版本后缀：原样透传，不别名到基础模型
		{"deepseek-v4.1-flash-1214", "deepseek-v4.1-flash-1214"},
		{"deepseek-v4.1-flash-1214__dev", "deepseek-v4.1-flash-1214"},
		// 完全未知：原样透传
		{"does-not-exist-xyz", "does-not-exist-xyz"},
	}
	for _, c := range cases {
		got, err := h.mapModel(c.in)
		if err != nil || got != c.want {
			t.Errorf("mapModel(%q)=%q err=%v want %q", c.in, got, err, c.want)
		}
	}
}

func TestModelsEndpoint(t *testing.T) {
	h := NewHandler(Config{Pool: testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at", ExpiresAt: 9999999999}), Upstream: upstream.New()})
	req := httptest.NewRequest("GET", "/v1/models", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("code=%d", rec.Code)
	}
	var resp map[string]any
	json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp["object"] != "list" {
		t.Errorf("object=%v", resp["object"])
	}
	data := resp["data"].([]any)
	if len(data) != 32 {
		t.Errorf("models count=%d want 32", len(data))
	}
	found := false
	for _, m := range data {
		if m.(map[string]any)["id"] == "glm-5.2" {
			found = true
		}
	}
	if !found {
		t.Error("glm-5.2 missing")
	}
}

func TestRequestBodyTooLarge(t *testing.T) {
	h := NewHandler(Config{Pool: testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at", ExpiresAt: 9999999999}), Upstream: upstream.New()})
	big := strings.Repeat("a", maxBodyBytes+1)
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(big))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("code=%d body=%s", rec.Code, rec.Body)
	}
	var e map[string]any
	json.Unmarshal(rec.Body.Bytes(), &e)
	if e["error"] == nil {
		t.Errorf("want error envelope: %s", rec.Body)
	}
}

func TestStatusEndpoint(t *testing.T) {
	p := testPoolWith(&auth.Auth{UID: "u1", Nickname: "nick", AccessToken: "at", ExpiresAt: 9999999999})
	p.SetCredits("u1", 42)
	h := NewHandler(Config{Pool: p, Upstream: upstream.New()})
	req := httptest.NewRequest("GET", "/status", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("code=%d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"uid":"u1"`) || !strings.Contains(body, `"credits":42`) {
		t.Errorf("body=%s", body)
	}
	if strings.Contains(body, "AccessToken") || strings.Contains(body, `"at"`) {
		t.Error("token leaked in status output")
	}
}

func TestHealthz(t *testing.T) {
	h := NewHandler(Config{Pool: pool.New(""), Upstream: upstream.New()})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/healthz", nil))
	if rec.Code != 200 {
		t.Errorf("code=%d", rec.Code)
	}
}

// isolateDynamicModelsCache 备份并清空包级动态模型缓存，测试结束后还原，
// 避免用例之间通过真实上游拉取结果互相影响（go test -shuffle 下也稳定）。
func isolateDynamicModelsCache(t *testing.T) {
	t.Helper()
	dynamicModelsCache.Lock()
	prevIDs, prevFetched, prevFail := dynamicModelsCache.ids, dynamicModelsCache.fetched, dynamicModelsCache.lastFail
	dynamicModelsCache.ids = nil
	dynamicModelsCache.fetched = time.Time{}
	dynamicModelsCache.lastFail = time.Time{}
	dynamicModelsCache.Unlock()
	t.Cleanup(func() {
		dynamicModelsCache.Lock()
		dynamicModelsCache.ids = prevIDs
		dynamicModelsCache.fetched = prevFetched
		dynamicModelsCache.lastFail = prevFail
		dynamicModelsCache.Unlock()
	})
}

func TestChatRecordsUsage(t *testing.T) {
	up := newFakeUpstream(t, func(string) (int, string, bool) { return 200, soloSSE, true })
	h := NewHandler(Config{
		Pool:     testPoolWith(&auth.Auth{UID: "u1", Nickname: "nick", AccessToken: "at1", ExpiresAt: 9999999999}),
		Upstream: up,
	})
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"glm-5.2","messages":[]}`))
	req.Header.Set("User-Agent", "test-agent/1.0")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("code=%d", rec.Code)
	}
	recs := h.UsageStore().Recent(1)
	if len(recs) != 1 {
		t.Fatalf("records=%d want 1", len(recs))
	}
	r := recs[0]
	if r.Protocol != "openai" || r.Model != "glm-5.2" || r.AccountUID != "u1" || r.AccountName != "nick" {
		t.Errorf("rec=%+v", r)
	}
	if r.Status != 200 || r.Stream || r.InputTokens != 5 || r.OutputTokens != 2 || r.Error != "" {
		t.Errorf("rec=%+v", r)
	}
	if r.UserAgent != "test-agent/1.0" {
		t.Errorf("ua=%q", r.UserAgent)
	}
}

func TestChatStreamRecordsUsage(t *testing.T) {
	up := newFakeUpstream(t, func(string) (int, string, bool) { return 200, soloSSE, true })
	h := NewHandler(Config{
		Pool:     testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}),
		Upstream: up,
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","stream":true,"messages":[]}`)))
	if rec.Code != 200 {
		t.Fatalf("code=%d", rec.Code)
	}
	recs := h.UsageStore().Recent(1)
	if len(recs) != 1 {
		t.Fatalf("records=%d want 1", len(recs))
	}
	r := recs[0]
	if !r.Stream || r.Status != 200 || r.InputTokens != 5 || r.OutputTokens != 2 || r.Error != "" {
		t.Errorf("rec=%+v", r)
	}
	// 用微秒字段判定：亚毫秒请求的 DurationMs 会截断为 0。
	// firstTokenUs 必须真正被 OnFirstToken 写入，否则删除接线后用例仍会通过。
	if r.durationUs <= 0 || r.firstTokenUs <= 0 || r.firstTokenUs > r.durationUs {
		t.Errorf("durations invalid: %+v", r)
	}
}

// TestChatStreamInterruptedRecordsFailure 上游流中断应记录为 502 + 错误标签（口径与 Anthropic 一致）。
func TestChatStreamInterruptedRecordsFailure(t *testing.T) {
	in := "event:output\ndata:{\"response\":\"你\"}\n\n"
	up := &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(&errAfterReader{r: strings.NewReader(in), err: errors.New("connection reset")}),
			}, nil
		})},
		AgentHost: "https://fake.example",
		UgHost:    "https://fake.example",
		OAuthHost: "https://fake.example",
		ClientID:  upstream.ClientID,
	}
	h := NewHandler(Config{
		Pool:     testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}),
		Upstream: up,
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","stream":true,"messages":[]}`)))
	recs := h.UsageStore().Recent(1)
	if len(recs) != 1 {
		t.Fatalf("records=%d want 1", len(recs))
	}
	r := recs[0]
	if r.Status != http.StatusBadGateway || r.Error != "stream interrupted" {
		t.Errorf("rec=%+v", r)
	}
}

func TestChatFailureRecordsUsage(t *testing.T) {
	up := newFakeUpstream(t, func(string) (int, string, bool) { return 429, "rate limited", false })
	h := NewHandler(Config{
		Pool:     testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}),
		Upstream: up,
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","messages":[]}`)))
	if rec.Code != 503 {
		t.Fatalf("code=%d", rec.Code)
	}
	recs := h.UsageStore().Recent(1)
	if len(recs) != 1 {
		t.Fatalf("records=%d want 1", len(recs))
	}
	r := recs[0]
	if r.Status != 503 || r.Error == "" || r.AccountUID != "u1" {
		t.Errorf("rec=%+v", r)
	}
}

func TestAdminUsageEndpoint(t *testing.T) {
	up := newFakeUpstream(t, func(string) (int, string, bool) { return 200, soloSSE, true })
	h := newAdminTestHandler(Config{
		Pool:     testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}),
		Upstream: up,
	})
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","messages":[]}`)))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, withTestSession(httptest.NewRequest("GET", "/admin/api/usage", nil)))
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	var resp struct {
		Capacity int `json:"capacity"`
		Summary  struct {
			Total       int64 `json:"total"`
			InputTokens int64 `json:"input_tokens"`
		} `json:"summary"`
		Records []UsageRecord `json:"records"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("resp not json: %v", err)
	}
	if resp.Capacity != usageRingCapacity || resp.Summary.Total != 1 || len(resp.Records) != 1 {
		t.Fatalf("resp=%+v", resp)
	}
	if resp.Summary.InputTokens != 5 || resp.Records[0].Model != "glm-5.2" {
		t.Errorf("resp=%+v", resp)
	}
}

// TestAdminUsageLimitQuery limit 参数：非法值回落默认 200，超过容量时截断。
func TestAdminUsageLimitQuery(t *testing.T) {
	h := newAdminTestHandler(Config{Pool: pool.New(""), Upstream: upstream.New()})
	for i := 0; i < 250; i++ {
		h.UsageStore().Add(UsageRecord{Status: 200, InputTokens: i})
	}
	cases := []struct {
		query string
		want  int
	}{
		{"", 200},
		{"?limit=1", 1},
		{"?limit=0", 200},
		{"?limit=-5", 200},
		{"?limit=abc", 200},
		{"?limit=999999", 250},
	}
	for _, c := range cases {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, withTestSession(httptest.NewRequest("GET", "/admin/api/usage"+c.query, nil)))
		if rec.Code != http.StatusOK {
			t.Errorf("%q: code=%d body=%s", c.query, rec.Code, rec.Body)
			continue
		}
		var resp struct {
			Records []UsageRecord `json:"records"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Errorf("%q: resp not json: %v", c.query, err)
			continue
		}
		if len(resp.Records) != c.want {
			t.Errorf("%q: records=%d want %d", c.query, len(resp.Records), c.want)
		}
	}
}

// TestAdminUsageDaysQuery days 参数：1/7/30 触发按范围过滤并返回 days 字段；
// 缺省或非法回落全量且响应不含 days 字段。
func TestAdminUsageDaysQuery(t *testing.T) {
	h := newAdminTestHandler(Config{Pool: pool.New(""), Upstream: upstream.New()})
	now := time.Now()
	todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	// 三条记录：昨天、今天、7 天前之前。
	h.UsageStore().Add(UsageRecord{Time: now.AddDate(0, 0, -1), Model: "yesterday", Status: 200})
	h.UsageStore().Add(UsageRecord{Time: now, Model: "today", Status: 200})
	h.UsageStore().Add(UsageRecord{Time: now.AddDate(0, 0, -8), Model: "w8", Status: 200})

	// days 缺省与非法 → 全量（3 条），不含 days 字段。
	for _, q := range []string{"", "?days=abc", "?days=0", "?days=2"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, withTestSession(httptest.NewRequest("GET", "/admin/api/usage"+q, nil)))
		if rec.Code != http.StatusOK {
			t.Fatalf("%q: code=%d body=%s", q, rec.Code, rec.Body)
		}
		var resp struct {
			Days    *int          `json:"days"`
			Summary UsageSummary  `json:"summary"`
			Records []UsageRecord `json:"records"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("%q: not json: %v", q, err)
		}
		if resp.Days != nil {
			t.Errorf("%q: days=%v want absent", q, *resp.Days)
		}
		if resp.Summary.Total != 3 || len(resp.Records) != 3 {
			t.Errorf("%q: total=%d records=%d want 3/3", q, resp.Summary.Total, len(resp.Records))
		}
	}

	// days=1（今日）：since=当天 00:00，today 与 w8(-8天) 在当天零点之前的不计入，仅 today。
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, withTestSession(httptest.NewRequest("GET", "/admin/api/usage?days=1", nil)))
	var r1 struct {
		Days    int           `json:"days"`
		Summary UsageSummary  `json:"summary"`
		Records []UsageRecord `json:"records"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &r1); err != nil {
		t.Fatal(err)
	}
	if r1.Days != 1 || r1.Summary.Total != 1 {
		t.Fatalf("days=1: %+v", r1)
	}
	// since 语义断言：days=1 的 since 应为今天 00:00，today(now>=00:00) 计入，yesterday 不计入。
	if len(r1.Records) != 1 || r1.Records[0].Model != "today" {
		t.Errorf("days=1 records=%+v", r1.Records)
	}
	if !now.After(todayStart) {
		t.Fatalf("test precondition: now=%v todayStart=%v", now, todayStart)
	}

	// days=7（近 7 天，含今天与昨天，排除 -8 天）。
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, withTestSession(httptest.NewRequest("GET", "/admin/api/usage?days=7", nil)))
	var r7 struct {
		Days    int          `json:"days"`
		Summary UsageSummary `json:"summary"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &r7); err != nil {
		t.Fatal(err)
	}
	if r7.Days != 7 || r7.Summary.Total != 2 {
		t.Errorf("days=7: %+v", r7)
	}

	// days=30：-8 天内全部 3 条都在窗口内。
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, withTestSession(httptest.NewRequest("GET", "/admin/api/usage?days=30", nil)))
	var r30 struct {
		Days    int          `json:"days"`
		Summary UsageSummary `json:"summary"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &r30); err != nil {
		t.Fatal(err)
	}
	if r30.Days != 30 || r30.Summary.Total != 3 {
		t.Errorf("days=30: %+v", r30)
	}
}

// TestParseUsageDays parseUsageDays 各分支语义的单测。
func TestParseUsageDays(t *testing.T) {
	req := func(days string) *http.Request {
		q := ""
		if days != "" {
			q = "?days=" + days
		}
		return httptest.NewRequest("GET", "/admin/api/usage"+q, nil)
	}
	// 缺省 → 全量。
	if _, n, ok := parseUsageDays(req("")); ok || n != 0 {
		t.Fatalf("absent: ok=%v n=%d", ok, n)
	}
	// 非 1/7/30 → 全量。
	for _, d := range []string{"0", "2", "-1", "abc", "7.0"} {
		if _, n, ok := parseUsageDays(req(d)); ok || n != 0 {
			t.Fatalf("%q: ok=%v n=%d", d, ok, n)
		}
	}
	// days=1 → today 00:00，n=1。
	since, n, ok := parseUsageDays(req("1"))
	if !ok || n != 1 {
		t.Fatalf("days=1: ok=%v n=%d", ok, n)
	}
	now := time.Now()
	if since.Hour() != 0 || since.Minute() != 0 || since.Second() != 0 {
		t.Errorf("days=1 since=%v not midnight", since)
	}
	if since.After(now) {
		t.Errorf("days=1 since=%v after now=%v", since, now)
	}
	// days=7 → 滑动窗口 now - 7*24h。
	since7, n, ok := parseUsageDays(req("7"))
	if !ok || n != 7 {
		t.Fatalf("days=7: ok=%v n=%d", ok, n)
	}
	if diff := now.Sub(since7); diff < 6*24*time.Hour || diff > 8*24*time.Hour {
		t.Errorf("days=7 diff=%v want ~7d", diff)
	}
}

func TestAdminModelsEndpoint(t *testing.T) {
	isolateDynamicModelsCache(t)
	h := newAdminTestHandler(Config{Pool: pool.New(""), Upstream: upstream.New()})
	req := withTestSession(httptest.NewRequest("GET", "/admin/api/models", nil))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	var resp struct {
		Source string `json:"source"`
		Count  int    `json:"count"`
		Models []struct {
			ID string `json:"id"`
		} `json:"models"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("resp not json: %v", err)
	}
	if resp.Source != "static" && resp.Source != "dynamic" {
		t.Errorf("source=%q", resp.Source)
	}
	if resp.Count == 0 || len(resp.Models) != resp.Count {
		t.Errorf("count=%d models=%d", resp.Count, len(resp.Models))
	}
	found := false
	for _, m := range resp.Models {
		if m.ID == "glm-5.2" {
			found = true
		}
	}
	if !found {
		t.Error("glm-5.2 missing")
	}
}

func TestAdminModelsDynamic(t *testing.T) {
	isolateDynamicModelsCache(t)
	// 取 30 分钟前：仍在 1h 缓存有效期内，且与请求时间可区分，能验证 fetched_at 来自缓存。
	fetched := time.Now().Add(-30 * time.Minute)
	dynamicModelsCache.Lock()
	dynamicModelsCache.ids = []upstream.ModelInfo{
		{ID: "glm-5.2", Name: "GLM 5.2", ContextWindow: 200000, MaxTokens: 8192},
		{ID: "no-ctx", Name: "No Context", ContextWindow: 0, MaxTokens: 4096},
	}
	dynamicModelsCache.fetched = fetched
	dynamicModelsCache.Unlock()

	h := newAdminTestHandler(Config{Pool: pool.New(""), Upstream: upstream.New()})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, withTestSession(httptest.NewRequest("GET", "/admin/api/models", nil)))
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	var resp struct {
		Source    string `json:"source"`
		FetchedAt string `json:"fetched_at"`
		Count     int    `json:"count"`
		Models    []struct {
			ID            string `json:"id"`
			DisplayName   string `json:"display_name"`
			ContextLength int64  `json:"context_length"`
			MaxTokens     int64  `json:"max_tokens"`
		} `json:"models"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("resp not json: %v", err)
	}
	if resp.Source != "dynamic" {
		t.Errorf("source=%q want dynamic", resp.Source)
	}
	if want := fetched.Format("2006-01-02 15:04:05"); resp.FetchedAt != want {
		t.Errorf("fetched_at=%q want %q", resp.FetchedAt, want)
	}
	if resp.Count != 2 || len(resp.Models) != 2 {
		t.Fatalf("count=%d models=%d", resp.Count, len(resp.Models))
	}
	if resp.Models[0].DisplayName != "GLM 5.2" || resp.Models[0].MaxTokens != 8192 {
		t.Errorf("model[0]=%+v", resp.Models[0])
	}
	if resp.Models[1].ContextLength != 131072 {
		t.Errorf("zero context_length should default to 131072, got %d", resp.Models[1].ContextLength)
	}
}
