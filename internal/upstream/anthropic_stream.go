// anthropic_stream.go SOLO SSE → Anthropic Messages SSE。
package upstream

import (
	"bufio"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// FakeSignature 生成 Anthropic thinking 块所需的伪签名（长度 ≥100）。
func FakeSignature() string {
	buf := make([]byte, 120)
	if _, err := rand.Read(buf); err != nil {
		return strings.Repeat("A", 160)
	}
	return base64.StdEncoding.EncodeToString(buf)
}

// NewMessageID 生成 Anthropic message id。
func NewMessageID() string {
	buf := make([]byte, 12)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("msg_%d", time.Now().UnixNano())
	}
	return "msg_" + hex.EncodeToString(buf)
}

// AnthropicStopReason 将 SOLO/OpenAI finish_reason 映射为 Anthropic stop_reason。
func AnthropicStopReason(finish string, hasTool bool) string {
	if hasTool {
		return "tool_use"
	}
	switch finish {
	case "length":
		return "max_tokens"
	case "tool_calls":
		return "tool_use"
	default:
		return "end_turn"
	}
}

// sseWriteTimeout 单次 SSE 写超时，也决定 ping goroutine 的最长退出等待。
const sseWriteTimeout = 3 * time.Second

// anthropicSSEWriter 串行写入 Anthropic SSE 事件并 flush。
type anthropicSSEWriter struct {
	mu sync.Mutex
	w  http.ResponseWriter
	fl http.Flusher
	rc *http.ResponseController
}

func (s *anthropicSSEWriter) write(event string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rc != nil {
		// 写超时避免慢客户端永久阻塞；httptest.ResponseRecorder 不支持时忽略。
		_ = s.rc.SetWriteDeadline(time.Now().Add(sseWriteTimeout))
		// 写完立即清除，避免同连接后续请求继承过期 deadline。
		defer func() { _ = s.rc.SetWriteDeadline(time.Time{}) }()
	}
	if _, err := io.WriteString(s.w, "event: "+event+"\ndata: "+string(raw)+"\n\n"); err != nil {
		return err
	}
	if s.fl != nil {
		s.fl.Flush()
	}
	return nil
}

// ping 每 25s 发送保活事件，stop 关闭或写失败时退出。
func (s *anthropicSSEWriter) ping(stop <-chan struct{}) {
	t := time.NewTicker(25 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			if err := s.write("ping", map[string]any{"type": "ping"}); err != nil {
				return
			}
		case <-stop:
			return
		}
	}
}

// anthropicToolAcc 累积单个 tool_use 的名称与参数分片。
type anthropicToolAcc struct {
	id   string
	name string
	args strings.Builder
}

// anthropicStreamState 维护 Anthropic SSE 的块索引与工具累积状态。
type anthropicStreamState struct {
	out       *anthropicSSEWriter
	nextIndex int
	openType  string
	hasBlock  bool
	tools     map[int]*anthropicToolAcc
	order     []int
	usage     map[string]any
	finish    string
}

// startBlock 关闭已打开块并开启新块。
func (st *anthropicStreamState) startBlock(typ string) error {
	if err := st.closeBlock(); err != nil {
		return err
	}
	if err := st.out.write("content_block_start", map[string]any{
		"type":          "content_block_start",
		"index":         st.nextIndex,
		"content_block": map[string]any{"type": typ, typ: ""},
	}); err != nil {
		return err
	}
	st.openType = typ
	st.hasBlock = true
	st.nextIndex++
	return nil
}

// closeBlock 关闭当前块；thinking 块先补 signature_delta。
func (st *anthropicStreamState) closeBlock() error {
	if st.openType == "" {
		return nil
	}
	if st.openType == "thinking" {
		if err := st.out.write("content_block_delta", map[string]any{
			"type":  "content_block_delta",
			"index": st.nextIndex - 1,
			"delta": map[string]any{"type": "signature_delta", "signature": FakeSignature()},
		}); err != nil {
			return err
		}
	}
	if err := st.out.write("content_block_stop", map[string]any{
		"type":  "content_block_stop",
		"index": st.nextIndex - 1,
	}); err != nil {
		return err
	}
	st.openType = ""
	return nil
}

// delta 向当前块追加增量。
func (st *anthropicStreamState) delta(typ, field, text string) error {
	if text == "" {
		return nil
	}
	return st.out.write("content_block_delta", map[string]any{
		"type":  "content_block_delta",
		"index": st.nextIndex - 1,
		"delta": map[string]any{"type": typ, field: text},
	})
}

// preparedTool 已完成参数校验、待输出的工具块。
type preparedTool struct {
	id   string
	name string
	args string
}

// emitTools 在文本结束后一次性输出累积的 tool_use 块。
// 所有参数在任何 content_block_start 之前完成校验，避免产生无终止信号的半截流。
func (st *anthropicStreamState) emitTools() error {
	sort.Ints(st.order)
	prepared := make([]preparedTool, 0, len(st.order))
	for _, idx := range st.order {
		tc := st.tools[idx]
		if tc == nil {
			continue
		}
		id := tc.id
		if id == "" {
			id = fmt.Sprintf("toolu_%d", idx)
		}
		name := tc.name
		if name == "" {
			name = "tool"
		}
		args := tc.args.String()
		if args != "" && args != "null" {
			var obj map[string]any
			if err := json.Unmarshal([]byte(args), &obj); err != nil {
				return fmt.Errorf("tool %q returned invalid JSON arguments: %w", name, err)
			}
			if obj == nil {
				return fmt.Errorf("tool %q arguments must be a JSON object", name)
			}
		} else {
			args = ""
		}
		prepared = append(prepared, preparedTool{id: id, name: name, args: args})
	}
	for _, p := range prepared {
		if err := st.out.write("content_block_start", map[string]any{
			"type":  "content_block_start",
			"index": st.nextIndex,
			"content_block": map[string]any{
				"type": "tool_use", "id": p.id, "name": p.name, "input": map[string]any{},
			},
		}); err != nil {
			return err
		}
		if p.args != "" {
			if err := st.out.write("content_block_delta", map[string]any{
				"type":  "content_block_delta",
				"index": st.nextIndex,
				"delta": map[string]any{"type": "input_json_delta", "partial_json": p.args},
			}); err != nil {
				return err
			}
		}
		if err := st.out.write("content_block_stop", map[string]any{
			"type": "content_block_stop", "index": st.nextIndex,
		}); err != nil {
			return err
		}
		st.nextIndex++
	}
	return nil
}

// failStream 在流已提交后输出 error 事件，避免客户端收到无终止信号的半截流。
func (st *anthropicStreamState) failStream(msg string) {
	_ = st.closeBlock()
	_ = st.out.write("error", map[string]any{
		"type":  "error",
		"error": map[string]any{"type": "api_error", "message": msg},
	})
}

// mergeAnthropicToolCalls 累积 SOLO/OpenAI tool_call 分片。
func mergeAnthropicToolCalls(st *anthropicStreamState, raw json.RawMessage) {
	if len(raw) == 0 || string(raw) == "null" {
		return
	}
	var arr []map[string]any
	if err := json.Unmarshal(raw, &arr); err != nil {
		var one map[string]any
		if json.Unmarshal(raw, &one) != nil {
			return
		}
		arr = []map[string]any{one}
	}
	for _, call := range arr {
		idx := -1
		if v, ok := call["index"].(float64); ok {
			idx = int(v)
		}
		if idx < 0 {
			idx = len(st.order)
		}
		acc := st.tools[idx]
		if acc == nil {
			acc = &anthropicToolAcc{}
			st.tools[idx] = acc
			st.order = append(st.order, idx)
		}
		if v, ok := call["id"].(string); ok && v != "" {
			acc.id = v
		}
		fc, _ := call["function"].(map[string]any)
		if fc == nil {
			fc, _ = call["function_call"].(map[string]any)
		}
		if fc == nil {
			continue
		}
		if v, ok := fc["name"].(string); ok && v != "" {
			acc.name = v
		}
		if v, ok := fc["arguments"].(string); ok && v != "" {
			acc.args.WriteString(v)
		} else if v, ok := fc["partial_arguments"].(string); ok && v != "" {
			acc.args.WriteString(v)
		}
	}
}

// anthropicUsage 将 SOLO token_usage 转为 Anthropic usage。
func anthropicUsage(u map[string]any) map[string]any {
	in, out := usageTokenCounts(u)
	return map[string]any{
		"input_tokens":                in,
		"output_tokens":               out,
		"cache_creation_input_tokens": 0,
		"cache_read_input_tokens":     0,
	}
}

// maxSSELineBytes 单条 SSE 行上限，防止异常上游造成无界内存分配。
const maxSSELineBytes = 4 << 20

// readLimitedLine 读取一行并限制最大长度，超限返回错误。
func readLimitedLine(br *bufio.Reader, limit int) (string, error) {
	var buf []byte
	for {
		chunk, err := br.ReadSlice('\n')
		buf = append(buf, chunk...)
		if len(buf) > limit {
			return "", fmt.Errorf("sse line exceeds %d bytes", limit)
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil {
			return string(buf), err
		}
		return string(buf), nil
	}
}

// AnthropicCallbacks StreamAnthropic 的可选回调（字段为 nil 时安全跳过）。
type AnthropicCallbacks struct {
	OnError func(*SOLOStreamError) // 上游 event:error
	// OnFirstToken 首个内容增量写出并 flush 后触发（仅一次）。
	// 注意：该时机含写出到客户端的耗时，语义为「客户端首字节延迟」，而非「上游首 token 到达」。
	OnFirstToken func()
	OnUsage      func(inputTokens, outputTokens int) // token_usage 事件
}

// StreamAnthropic 将 SOLO SSE 转换为 Anthropic Messages SSE。
// message_start 延迟到首个有效上游事件，确保上游立即报错时 handler 仍可返回非 200。
func StreamAnthropic(w http.ResponseWriter, r io.Reader, model string, onErr func(*SOLOStreamError)) error {
	return StreamAnthropicObserved(w, r, model, AnthropicCallbacks{OnError: onErr})
}

// StreamAnthropicObserved 同 StreamAnthropic，额外回调首 token 与用量，供用量日志采集。
func StreamAnthropicObserved(w http.ResponseWriter, r io.Reader, model string, cb AnthropicCallbacks) error {
	onErr := cb.OnError
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	fl, _ := w.(http.Flusher)
	out := &anthropicSSEWriter{w: w, fl: fl, rc: http.NewResponseController(w)}

	st := &anthropicStreamState{out: out, tools: map[int]*anthropicToolAcc{}}
	stop := make(chan struct{})
	var done chan struct{}
	startStream := func() error {
		if done != nil {
			return nil
		}
		if err := out.write("message_start", map[string]any{
			"type": "message_start",
			"message": map[string]any{
				"id": NewMessageID(), "type": "message", "role": "assistant", "model": model,
				"content": []any{}, "stop_reason": nil, "stop_sequence": nil,
				"usage": map[string]any{
					"input_tokens": 0, "output_tokens": 1,
					"cache_creation_input_tokens": 0, "cache_read_input_tokens": 0,
				},
			},
		}); err != nil {
			return err
		}
		done = make(chan struct{})
		go func() {
			defer close(done)
			out.ping(stop)
		}()
		return nil
	}
	defer func() {
		close(stop)
		if done != nil {
			// 单次写受 sseWriteTimeout 约束，等待必然有界。
			<-done
		}
	}()

	br := bufio.NewReaderSize(r, 64*1024)
	ss := &sseState{}
	sawFirst := false
	for {
		line, err := readLimitedLine(br, maxSSELineBytes)
		if line != "" {
			if ev := scanLine(ss, strings.TrimRight(line, "\r\n")); ev != nil {
				switch ev.Event {
				case "output":
					if err := startStream(); err != nil {
						return err
					}
					if ev.Reasoning != "" {
						if st.openType != "thinking" {
							if err := st.startBlock("thinking"); err != nil {
								return err
							}
						}
						if err := st.delta("thinking_delta", "thinking", ev.Reasoning); err != nil {
							return err
						}
					}
					if ev.Response != "" {
						if st.openType != "text" {
							if err := st.startBlock("text"); err != nil {
								return err
							}
						}
						if err := st.delta("text_delta", "text", ev.Response); err != nil {
							return err
						}
					}
					if !sawFirst && cb.OnFirstToken != nil && (ev.Reasoning != "" || ev.Response != "") {
						sawFirst = true
						cb.OnFirstToken()
					}
					if len(ev.ToolCalls) > 0 && string(ev.ToolCalls) != "null" {
						if err := st.closeBlock(); err != nil {
							return err
						}
						mergeAnthropicToolCalls(st, ev.ToolCalls)
					}
				case "token_usage":
					if err := startStream(); err != nil {
						return err
					}
					st.usage = ev.Usage
					if cb.OnUsage != nil {
						in, out := usageTokenCounts(ev.Usage)
						cb.OnUsage(in, out)
					}
				case "done":
					if err := startStream(); err != nil {
						return err
					}
					if ev.FinishReason != "" {
						st.finish = ev.FinishReason
					}
				case "error":
					se := &SOLOStreamError{Code: ev.ErrorCode, Msg: ev.ErrorMessage}
					if onErr != nil {
						onErr(se)
					}
					// 尚未写出 message_start 时直接返回，由 handler 输出 502。
					if done == nil {
						return se
					}
					st.failStream("upstream stream error")
					return se
				}
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
	}
	if err := startStream(); err != nil {
		return err
	}
	if err := st.closeBlock(); err != nil {
		return err
	}
	if err := st.emitTools(); err != nil {
		st.failStream("upstream returned invalid tool arguments")
		return err
	}
	if !st.hasBlock && len(st.order) == 0 {
		if err := st.startBlock("text"); err != nil {
			return err
		}
		if err := st.closeBlock(); err != nil {
			return err
		}
	}
	if err := out.write("message_delta", map[string]any{
		"type": "message_delta",
		"delta": map[string]any{
			"stop_reason":   AnthropicStopReason(st.finish, len(st.order) > 0),
			"stop_sequence": nil,
		},
		"usage": anthropicUsage(st.usage),
	}); err != nil {
		return err
	}
	return out.write("message_stop", map[string]any{"type": "message_stop"})
}
