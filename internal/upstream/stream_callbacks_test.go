package upstream

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestStreamWithCallbacksObservers 确定性断言：OnFirstToken 恰好触发一次、OnUsage 收到 token 用量。
func TestStreamWithCallbacksObservers(t *testing.T) {
	in := "event:output\ndata:{\"response\":\"你好\"}\n\n" +
		"event:output\ndata:{\"response\":\"世界\"}\n\n" +
		"event:token_usage\ndata:{\"prompt_tokens\":5,\"completion_tokens\":2}\n\n" +
		"event:done\ndata:{\"finish_reason\":\"stop\"}\n\n"
	rec := httptest.NewRecorder()
	var firstCalls, gotIn, gotOut int
	if err := StreamWithCallbacks(rec, strings.NewReader(in), StreamCallbacks{
		OnFirstToken: func() { firstCalls++ },
		OnUsage:      func(i, o int) { gotIn, gotOut = i, o },
	}); err != nil {
		t.Fatalf("err=%v", err)
	}
	if firstCalls != 1 {
		t.Errorf("OnFirstToken calls=%d want 1", firstCalls)
	}
	if gotIn != 5 || gotOut != 2 {
		t.Errorf("usage=%d/%d want 5/2", gotIn, gotOut)
	}
}

// TestStreamWithCallbacksFirstTokenOnReasoningOnly 仅含 reasoning 的首个增量也应触发 OnFirstToken。
func TestStreamWithCallbacksFirstTokenOnReasoningOnly(t *testing.T) {
	in := "event:output\ndata:{\"reasoning_content\":\"想\"}\n\n" +
		"event:done\ndata:{\"finish_reason\":\"stop\"}\n\n"
	rec := httptest.NewRecorder()
	var firstCalls int
	if err := StreamWithCallbacks(rec, strings.NewReader(in), StreamCallbacks{
		OnFirstToken: func() { firstCalls++ },
	}); err != nil {
		t.Fatalf("err=%v", err)
	}
	if firstCalls != 1 {
		t.Errorf("OnFirstToken calls=%d want 1", firstCalls)
	}
}

// TestStreamAnthropicObservedCallbacks Anthropic 转换路径的回调同样只触发一次且用量准确。
func TestStreamAnthropicObservedCallbacks(t *testing.T) {
	in := "event:output\ndata:{\"response\":\"你好\"}\n\n" +
		"event:token_usage\ndata:{\"prompt_tokens\":5,\"completion_tokens\":2}\n\n" +
		"event:done\ndata:{\"finish_reason\":\"stop\"}\n\n"
	rec := httptest.NewRecorder()
	var firstCalls, gotIn, gotOut int
	if err := StreamAnthropicObserved(rec, strings.NewReader(in), "glm-5.2", AnthropicCallbacks{
		OnFirstToken: func() { firstCalls++ },
		OnUsage:      func(i, o int) { gotIn, gotOut = i, o },
	}); err != nil {
		t.Fatalf("err=%v", err)
	}
	if firstCalls != 1 {
		t.Errorf("OnFirstToken calls=%d want 1", firstCalls)
	}
	if gotIn != 5 || gotOut != 2 {
		t.Errorf("usage=%d/%d want 5/2", gotIn, gotOut)
	}
}

// TestUsageTokenCountsAcceptsNumberTypes 数值形态与键名别名都应被识别，避免静默归零。
func TestUsageTokenCountsAcceptsNumberTypes(t *testing.T) {
	cases := []struct {
		name string
		u    map[string]any
		want [2]int
	}{
		{"float64", map[string]any{"prompt_tokens": float64(5), "completion_tokens": float64(2)}, [2]int{5, 2}},
		{"json.Number", map[string]any{"prompt_tokens": json.Number("7"), "completion_tokens": json.Number("3")}, [2]int{7, 3}},
		{"json.Number-decimal", map[string]any{"prompt_tokens": json.Number("5.0"), "completion_tokens": json.Number("5e2")}, [2]int{5, 500}},
		{"int", map[string]any{"prompt_tokens": 9, "completion_tokens": 4}, [2]int{9, 4}},
		{"int64", map[string]any{"prompt_tokens": int64(12), "completion_tokens": int64(8)}, [2]int{12, 8}},
		{"aliases", map[string]any{"input_tokens": float64(11), "output_tokens": float64(6)}, [2]int{11, 6}},
		{"missing", map[string]any{}, [2]int{0, 0}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in, out := usageTokenCounts(tc.u)
			if in != tc.want[0] || out != tc.want[1] {
				t.Errorf("got=%d/%d want=%d/%d", in, out, tc.want[0], tc.want[1])
			}
		})
	}
}
