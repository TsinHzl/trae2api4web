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
	"trae2api-web/internal/upstream"
)

// SOLO 工具调用 SSE：arguments 分两段输出，验证分片累积。
const soloToolSSE = "event:output\ndata:{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"get_weather\",\"arguments\":\"{\\\"city\\\":\"}}]}\n\n" +
	"event:output\ndata:{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"\\\"SF\\\"}\"}}]}\n\n" +
	"event:token_usage\ndata:{\"prompt_tokens\":8,\"completion_tokens\":4,\"total_tokens\":12}\n\n" +
	"event:done\ndata:{\"finish_reason\":\"tool_calls\"}\n\n"

func newAnthropicHandler(t *testing.T, behavior func(auth string) (int, string, bool)) *Handler {
	t.Helper()
	return NewHandler(Config{
		Pool:     testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}),
		Upstream: newFakeUpstream(t, behavior),
	})
}

func anthropicBody(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("resp not json: %v body=%s", err, rec.Body)
	}
	return resp
}

func TestAnthropicMessagesNonStream(t *testing.T) {
	h := newAnthropicHandler(t, func(string) (int, string, bool) { return 200, soloSSE, true })
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/messages",
		strings.NewReader(`{"model":"glm-5.2","max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`)))
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	resp := anthropicBody(t, rec)
	if resp["type"] != "message" || resp["role"] != "assistant" {
		t.Errorf("resp=%v", resp)
	}
	blocks, ok := resp["content"].([]any)
	if !ok {
		t.Fatalf("content not array: %T (%v)", resp["content"], resp["content"])
	}
	if len(blocks) != 2 {
		t.Fatalf("blocks=%v", blocks)
	}
	b0, ok := blocks[0].(map[string]any)
	if !ok {
		t.Fatalf("content[0] not object: %T (%v)", blocks[0], blocks[0])
	}
	if b0["type"] != "thinking" || b0["thinking"] != "想一下" {
		t.Errorf("thinking block=%v", b0)
	}
	b1, ok := blocks[1].(map[string]any)
	if !ok {
		t.Fatalf("content[1] not object: %T (%v)", blocks[1], blocks[1])
	}
	if b1["type"] != "text" || b1["text"] != "你好" {
		t.Errorf("text block=%v", b1)
	}
	if resp["stop_reason"] != "end_turn" {
		t.Errorf("stop_reason=%v", resp["stop_reason"])
	}
	usage, ok := resp["usage"].(map[string]any)
	if !ok {
		t.Fatalf("usage not object: %T (%v)", resp["usage"], resp["usage"])
	}
	if usage["input_tokens"] != float64(5) || usage["output_tokens"] != float64(2) {
		t.Errorf("usage=%v", usage)
	}
}

func TestAnthropicMessagesStream(t *testing.T) {
	h := newAnthropicHandler(t, func(string) (int, string, bool) { return 200, soloSSE, true })
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/messages",
		strings.NewReader(`{"model":"glm-5.2","stream":true,"messages":[{"role":"user","content":"hi"}]}`)))
	if rec.Code != 200 {
		t.Fatalf("code=%d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Errorf("ct=%q", ct)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"event: message_start", "event: content_block_start", "thinking_delta",
		"signature_delta", "text_delta", "event: content_block_stop",
		"event: message_delta", `"stop_reason":"end_turn"`, "event: message_stop",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in body=%s", want, body)
		}
	}
}

func TestAnthropicMessagesToolUse(t *testing.T) {
	h := newAnthropicHandler(t, func(string) (int, string, bool) { return 200, soloToolSSE, true })
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/messages",
		strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"weather?"}],"tools":[{"name":"get_weather","input_schema":{"type":"object"}}]}`)))
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	resp := anthropicBody(t, rec)
	if resp["stop_reason"] != "tool_use" {
		t.Errorf("stop_reason=%v", resp["stop_reason"])
	}
	rawBlocks, ok := resp["content"].([]any)
	if !ok {
		t.Fatalf("content not array: %T (%v)", resp["content"], resp["content"])
	}
	found := false
	for _, raw := range rawBlocks {
		b, ok := raw.(map[string]any)
		if !ok {
			t.Errorf("content block not object: %T (%v)", raw, raw)
			continue
		}
		if b["type"] != "tool_use" {
			continue
		}
		found = true
		if b["id"] != "call_1" || b["name"] != "get_weather" {
			t.Errorf("tool block=%v", b)
		}
		input, ok := b["input"].(map[string]any)
		if !ok {
			t.Errorf("tool input not object: %T (%v)", b["input"], b["input"])
			continue
		}
		if input["city"] != "SF" {
			t.Errorf("input=%v", input)
		}
	}
	if !found {
		t.Errorf("tool_use block missing: %v", resp["content"])
	}
}

func TestAnthropicRecordsUsage(t *testing.T) {
	h := newAnthropicHandler(t, func(string) (int, string, bool) { return 200, soloSSE, true })
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/messages",
		strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`)))
	if rec.Code != 200 {
		t.Fatalf("code=%d", rec.Code)
	}
	recs := h.UsageStore().Recent(1)
	if len(recs) != 1 {
		t.Fatalf("records=%d want 1", len(recs))
	}
	r := recs[0]
	if r.Protocol != "anthropic" || r.Model != "glm-5.2" || r.Status != 200 {
		t.Errorf("rec=%+v", r)
	}
	if r.Stream || r.InputTokens != 5 || r.OutputTokens != 2 || r.Error != "" {
		t.Errorf("rec=%+v", r)
	}
}

func TestAnthropicStreamRecordsUsage(t *testing.T) {
	h := newAnthropicHandler(t, func(string) (int, string, bool) { return 200, soloSSE, true })
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/messages",
		strings.NewReader(`{"model":"glm-5.2","stream":true,"messages":[{"role":"user","content":"hi"}]}`)))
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
}

func TestAnthropicCountTokens(t *testing.T) {
	h := newAnthropicHandler(t, func(string) (int, string, bool) { return 200, soloSSE, true })
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/messages/count_tokens",
		strings.NewReader(`{"model":"glm-5.2","system":"你是助手","messages":[{"role":"user","content":"你好世界"}]}`)))
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	resp := anthropicBody(t, rec)
	if v, ok := resp["input_tokens"].(float64); !ok || v < 1 {
		t.Errorf("input_tokens=%v", resp["input_tokens"])
	}
}

func TestAnthropicClaudeModelFallback(t *testing.T) {
	var gotModel string
	up := &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(r.Body)
			var payload map[string]any
			_ = json.Unmarshal(raw, &payload)
			gotModel, _ = payload["model"].(string)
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
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/messages",
		strings.NewReader(`{"model":"claude-sonnet-4-5-20250929[1m]","messages":[{"role":"user","content":"hi"}]}`)))
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	if gotModel != "glm-5.2" {
		t.Errorf("upstream model=%q want glm-5.2", gotModel)
	}
}

func TestAnthropicNumericSuffixAlias(t *testing.T) {
	isolateDynamicModelsCache(t)
	dynamicModelsCache.Lock()
	dynamicModelsCache.ids = []upstream.ModelInfo{{ID: "deepseek-v4.1-flash"}, {ID: "glm-5.2"}}
	dynamicModelsCache.fetched = time.Now()
	dynamicModelsCache.Unlock()

	var gotModel string
	up := &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(r.Body)
			var payload map[string]any
			_ = json.Unmarshal(raw, &payload)
			gotModel, _ = payload["model"].(string)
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
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/messages",
		strings.NewReader(`{"model":"deepseek-v4.1-flash-1214","stream":true,"messages":[{"role":"user","content":"hi"}]}`)))
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	if gotModel != "deepseek-v4.1-flash" {
		t.Errorf("upstream model=%q want deepseek-v4.1-flash", gotModel)
	}
}

func TestAnthropicUnknownModel400(t *testing.T) {
	h := newAnthropicHandler(t, func(string) (int, string, bool) { return 200, soloSSE, true })
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/messages",
		strings.NewReader(`{"model":"does-not-exist-xyz","messages":[{"role":"user","content":"hi"}]}`)))
	if rec.Code != 400 {
		t.Errorf("code=%d body=%s", rec.Code, rec.Body)
	}
}

func TestAnthropicAllUnavailable(t *testing.T) {
	h := newAnthropicHandler(t, func(string) (int, string, bool) { return 429, "rate limited", false })
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/messages",
		strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`)))
	if rec.Code != 503 {
		t.Errorf("code=%d body=%s", rec.Code, rec.Body)
	}
	resp := anthropicBody(t, rec)
	errObj, _ := resp["error"].(map[string]any)
	if resp["type"] != "error" || errObj["type"] != "api_error" {
		t.Errorf("resp=%v", resp)
	}
}

func TestAnthropicInvalidRequests(t *testing.T) {
	h := newAnthropicHandler(t, func(string) (int, string, bool) { return 200, soloSSE, true })
	cases := []struct {
		name string
		body string
	}{
		{"invalid system", `{"model":"glm-5.2","system":{"bad":true},"messages":[{"role":"user","content":"hi"}]}`},
		{"empty messages", `{"model":"glm-5.2","messages":[]}`},
		{"only system", `{"model":"glm-5.2","system":"sys","messages":[]}`},
		{"only assistant", `{"model":"glm-5.2","messages":[{"role":"assistant","content":"hi"}]}`},
		{"unsupported role", `{"model":"glm-5.2","messages":[{"role":"tool","content":"hi"}]}`},
		{"tool_use missing id", `{"model":"glm-5.2","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"tool_use","name":"f","input":{}}]}]}`},
		{"tool_use missing name", `{"model":"glm-5.2","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"tool_use","id":"call_1","input":{}}]}]}`},
		{"tool_result missing id", `{"model":"glm-5.2","messages":[{"role":"user","content":[{"type":"tool_result","content":"ok"}]}]}`},
		{"invalid tool_choice", `{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}],"tool_choice":{"type":"bogus"}}`},
		{"tool_choice tool missing name", `{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}],"tool_choice":{"type":"tool"}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/messages", strings.NewReader(tc.body)))
			if rec.Code != 400 {
				t.Fatalf("code=%d want 400 body=%s", rec.Code, rec.Body)
			}
			if !strings.Contains(rec.Body.String(), `"type":"error"`) {
				t.Errorf("want anthropic error envelope: %s", rec.Body)
			}
		})
	}
}

func TestAnthropicInlineSystemFolded(t *testing.T) {
	cases := []struct {
		name     string
		raw      string
		wantErr  bool
		wantMsgs []string
		wantSys  []string
	}{
		{
			name:     "folded with top system",
			raw:      `{"model":"glm-5.2","system":"top","messages":[{"role":"user","content":"hi"},{"role":"system","content":[{"type":"text","text":"mid"}]},{"role":"user","content":"again"}]}`,
			wantMsgs: []string{"system", "user", "user"},
			wantSys:  []string{"top", "mid"},
		},
		{
			name:     "multiple inline ordered",
			raw:      `{"model":"glm-5.2","messages":[{"role":"user","content":"hi"},{"role":"system","content":"one"},{"role":"system","content":"two"}]}`,
			wantMsgs: []string{"system", "user"},
			wantSys:  []string{"one", "two"},
		},
		{
			name:     "null and empty inline skipped",
			raw:      `{"model":"glm-5.2","messages":[{"role":"system","content":null},{"role":"user","content":"hi"},{"role":"system","content":""}]}`,
			wantMsgs: []string{"user"},
		},
		{
			name:    "system only rejected",
			raw:     `{"model":"glm-5.2","messages":[{"role":"system","content":"only"}]}`,
			wantErr: true,
		},
		{
			name:    "invalid inline content rejected",
			raw:     `{"model":"glm-5.2","messages":[{"role":"user","content":"hi"},{"role":"system","content":{"type":"text"}}]}`,
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var req anthropicRequest
			if err := json.Unmarshal([]byte(tc.raw), &req); err != nil {
				t.Fatal(err)
			}
			body, err := anthropicToOpenAI(&req, "glm-5.2")
			if tc.wantErr {
				if err == nil {
					t.Fatalf("want error, got body=%s", body)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var out struct {
				Messages []struct {
					Role    string `json:"role"`
					Content any    `json:"content"`
				} `json:"messages"`
			}
			if err := json.Unmarshal(body, &out); err != nil {
				t.Fatal(err)
			}
			roles := make([]string, 0, len(out.Messages))
			for _, m := range out.Messages {
				roles = append(roles, m.Role)
			}
			if strings.Join(roles, ",") != strings.Join(tc.wantMsgs, ",") {
				t.Fatalf("roles=%v want %v: %s", roles, tc.wantMsgs, body)
			}
			if len(tc.wantSys) == 0 {
				return
			}
			sys, ok := out.Messages[0].Content.(string)
			if !ok {
				t.Fatalf("system content not string: %T", out.Messages[0].Content)
			}
			if want := strings.Join(tc.wantSys, "\n\n"); sys != want {
				t.Fatalf("system=%q want %q", sys, want)
			}
		})
	}
}

func TestAnthropicInvalidUpstreamToolArgs(t *testing.T) {
	bad := "event:output\ndata:{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"function\":{\"name\":\"f\",\"arguments\":\"{bad\"}}]}\n\n" +
		"event:done\ndata:{\"finish_reason\":\"tool_calls\"}\n\n"
	h := newAnthropicHandler(t, func(string) (int, string, bool) { return 200, bad, true })
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/messages",
		strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`)))
	if rec.Code != 502 {
		t.Fatalf("code=%d want 502 body=%s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), "{bad") {
		t.Errorf("must not leak upstream tool args: %s", rec.Body)
	}
}

func TestAnthropicStreamErrorReturnsBadGateway(t *testing.T) {
	in := "event:error\ndata:{\"code\":1005,\"message\":\"plan limit\"}\n\n"
	h := newAnthropicHandler(t, func(string) (int, string, bool) { return 200, in, true })
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/messages",
		strings.NewReader(`{"model":"glm-5.2","stream":true,"messages":[{"role":"user","content":"hi"}]}`)))
	if rec.Code != 502 {
		t.Fatalf("code=%d want 502 body=%s", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), `"type":"error"`) {
		t.Errorf("want anthropic error envelope: %s", rec.Body)
	}
	if strings.Contains(rec.Body.String(), "plan limit") {
		t.Errorf("must not leak upstream error message: %s", rec.Body)
	}
}

func TestAPIHello(t *testing.T) {
	h := NewHandler(Config{Pool: testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at", ExpiresAt: 9999999999}), Upstream: upstream.New()})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/hello", nil))
	if rec.Code != 200 {
		t.Fatalf("code=%d", rec.Code)
	}
	resp := anthropicBody(t, rec)
	if resp["status"] != "ok" {
		t.Errorf("resp=%v", resp)
	}
	if n, _ := resp["models"].(float64); n <= 0 {
		t.Errorf("models=%v", resp["models"])
	}
}
