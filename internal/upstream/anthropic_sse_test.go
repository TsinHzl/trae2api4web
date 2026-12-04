package upstream

import (
	"encoding/base64"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAnthropicStopReasonMapping(t *testing.T) {
	cases := []struct {
		finish  string
		hasTool bool
		want    string
	}{
		{"stop", false, "end_turn"},
		{"length", false, "max_tokens"},
		{"tool_calls", false, "tool_use"},
		{"stop", true, "tool_use"},
	}
	for _, c := range cases {
		if got := AnthropicStopReason(c.finish, c.hasTool); got != c.want {
			t.Errorf("finish=%q hasTool=%v got=%q want=%q", c.finish, c.hasTool, got, c.want)
		}
	}
}

func TestFakeSignatureLength(t *testing.T) {
	got := FakeSignature()
	if len(got) < 100 {
		t.Errorf("signature len=%d want >=100", len(got))
	}
	if _, err := base64.StdEncoding.DecodeString(got); err != nil {
		t.Errorf("signature is not valid base64: %v", err)
	}
}

func TestStreamAnthropicTextAndThinking(t *testing.T) {
	in := "event:output\ndata:{\"response\":\"\",\"reasoning_content\":\"想\"}\n\n" +
		"event:output\ndata:{\"response\":\"你好\",\"reasoning_content\":\"\"}\n\n" +
		"event:token_usage\ndata:{\"prompt_tokens\":5,\"completion_tokens\":2}\n\n" +
		"event:done\ndata:{\"finish_reason\":\"stop\"}\n\n"
	rec := httptest.NewRecorder()
	var gotErr *SOLOStreamError
	if err := StreamAnthropic(rec, strings.NewReader(in), "glm-5.2", func(e *SOLOStreamError) { gotErr = e }); err != nil {
		t.Fatalf("err=%v", err)
	}
	if gotErr != nil {
		t.Errorf("unexpected err=%v", gotErr)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"event: message_start", `"type":"thinking"`, `"thinking":"想"`,
		`"type":"signature_delta"`, `"text":"你好"`, `"type":"text_delta"`,
		`"stop_reason":"end_turn"`, `"input_tokens":5`, `"output_tokens":2`, "event: message_stop",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in body=%s", want, body)
		}
	}
}

func TestStreamAnthropicToolUseSplits(t *testing.T) {
	in := "event:output\ndata:{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"get_weather\",\"arguments\":\"{\\\"city\\\":\"}}]}\n\n" +
		"event:output\ndata:{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"\\\"SF\\\"}\"}}]}\n\n" +
		"event:done\ndata:{\"finish_reason\":\"tool_calls\"}\n\n"
	rec := httptest.NewRecorder()
	if err := StreamAnthropic(rec, strings.NewReader(in), "glm-5.2", nil); err != nil {
		t.Fatalf("err=%v", err)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`"type":"tool_use"`, `"name":"get_weather"`,
		`"partial_json":"{\"city\":\"SF\"}"`, `"stop_reason":"tool_use"`, "event: content_block_stop",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in body=%s", want, body)
		}
	}
}

func TestStreamAnthropicErrorEvent(t *testing.T) {
	in := "event:error\ndata:{\"code\":1005,\"message\":\"plan limit\"}\n\n"
	rec := httptest.NewRecorder()
	var got *SOLOStreamError
	err := StreamAnthropic(rec, strings.NewReader(in), "glm-5.2", func(e *SOLOStreamError) { got = e })
	var se *SOLOStreamError
	if !errors.As(err, &se) || se.Code != 1005 {
		t.Fatalf("err=%v want SOLOStreamError 1005", err)
	}
	if got == nil || got.Code != 1005 {
		t.Errorf("onErr=%v", got)
	}
	body := rec.Body.String()
	if strings.Contains(body, "event: message_start") || strings.Contains(body, "event: message_stop") {
		t.Errorf("should not start or finish message after immediate error: %s", body)
	}
}

func TestStreamAnthropicErrorAfterOutput(t *testing.T) {
	in := "event:output\ndata:{\"response\":\"hi\"}\n\n" +
		"event:error\ndata:{\"code\":1005,\"message\":\"plan limit\"}\n\n"
	rec := httptest.NewRecorder()
	err := StreamAnthropic(rec, strings.NewReader(in), "glm-5.2", nil)
	var se *SOLOStreamError
	if !errors.As(err, &se) || se.Code != 1005 {
		t.Fatalf("err=%v want SOLOStreamError 1005", err)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "event: message_start") || !strings.Contains(body, `"type":"error"`) {
		t.Errorf("want message_start and error event: %s", body)
	}
	if strings.Contains(body, "event: message_stop") {
		t.Errorf("should not emit message_stop after error: %s", body)
	}
}

func TestStreamAnthropicInvalidToolJSON(t *testing.T) {
	in := "event:output\ndata:{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"function\":{\"name\":\"f\",\"arguments\":\"{bad\"}}]}\n\n" +
		"event:done\ndata:{\"finish_reason\":\"tool_calls\"}\n\n"
	rec := httptest.NewRecorder()
	if err := StreamAnthropic(rec, strings.NewReader(in), "glm-5.2", nil); err == nil {
		t.Fatalf("want error for invalid tool json, body=%s", rec.Body)
	}
}
