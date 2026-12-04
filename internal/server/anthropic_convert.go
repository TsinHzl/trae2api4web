package server

import (
	"encoding/json"
	"fmt"
	"log"
	"strings"

	"trae2api-web/internal/upstream"
)

// anthropicRequest Anthropic Messages API 请求体。
type anthropicRequest struct {
	Model         string             `json:"model"`
	System        json.RawMessage    `json:"system,omitempty"`
	Messages      []anthropicMessage `json:"messages"`
	MaxTokens     int                `json:"max_tokens,omitempty"`
	Temperature   *float64           `json:"temperature,omitempty"`
	TopP          *float64           `json:"top_p,omitempty"`
	StopSequences []string           `json:"stop_sequences,omitempty"`
	Stream        bool               `json:"stream,omitempty"`
	Tools         []anthropicTool    `json:"tools,omitempty"`
	ToolChoice    json.RawMessage    `json:"tool_choice,omitempty"`
	Thinking      *anthropicThinking `json:"thinking,omitempty"`
}

type anthropicMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type anthropicContentBlock struct {
	Type      string                `json:"type"`
	Text      string                `json:"text,omitempty"`
	Thinking  string                `json:"thinking,omitempty"`
	ID        string                `json:"id,omitempty"`
	Name      string                `json:"name,omitempty"`
	Input     json.RawMessage       `json:"input,omitempty"`
	ToolUseID string                `json:"tool_use_id,omitempty"`
	Content   json.RawMessage       `json:"content,omitempty"`
	IsError   bool                  `json:"is_error,omitempty"`
	Source    *anthropicImageSource `json:"source,omitempty"`
}

type anthropicImageSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type,omitempty"`
	Data      string `json:"data,omitempty"`
	URL       string `json:"url,omitempty"`
}

type anthropicTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema,omitempty"`
}

type anthropicThinking struct {
	Type         string `json:"type"`
	BudgetTokens int    `json:"budget_tokens,omitempty"`
}

// decodeBlocks 将 string 或 content block 数组统一为 block 列表。
func decodeBlocks(raw json.RawMessage) ([]anthropicContentBlock, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil, nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, err
		}
		return []anthropicContentBlock{{Type: "text", Text: s}}, nil
	}
	var blocks []anthropicContentBlock
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return nil, err
	}
	return blocks, nil
}

// blocksText 提取 system 或内容块中的纯文本。
func blocksText(raw json.RawMessage) (string, error) {
	blocks, err := decodeBlocks(raw)
	if err != nil {
		return "", fmt.Errorf("invalid content blocks: %w", err)
	}
	parts := make([]string, 0, len(blocks))
	for _, b := range blocks {
		if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n\n"), nil
}

// anthropicToOpenAI 将 Anthropic Messages 请求转换为 OpenAI Chat Completions 请求。
//
// messages 中 role:"system" 的提示（Claude Code 的 hook/MCP 状态/token 预算等）
// 会按出现顺序归并到顶部 system 消息，仅保证全局 system 语义，不保留原始轮次位置。
func anthropicToOpenAI(req *anthropicRequest, configName string) ([]byte, error) {
	sys, err := blocksText(req.System)
	if err != nil {
		return nil, fmt.Errorf("invalid system: %w", err)
	}
	// Claude Code 会在 messages 中插入 role:"system" 的提示（hook/MCP 状态/token 预算），
	// 按出现顺序归并到顶部 system 消息，避免上游拒绝或上下文丢失。
	var inlineSys []string
	for _, m := range req.Messages {
		if m.Role != "system" {
			continue
		}
		text, err := blocksText(m.Content)
		if err != nil {
			return nil, fmt.Errorf("invalid system content: %w", err)
		}
		if text != "" {
			inlineSys = append(inlineSys, text)
		}
	}
	if len(inlineSys) > 0 {
		// 仅记录数量用于审计，不记录提示内容。
		log.Printf("anthropic: folded %d inline system message(s)", len(inlineSys))
		if sys != "" {
			sys += "\n\n"
		}
		sys += strings.Join(inlineSys, "\n\n")
	}
	messages := make([]any, 0, len(req.Messages)+1)
	if sys != "" {
		messages = append(messages, map[string]any{"role": "system", "content": sys})
	}
	for _, m := range req.Messages {
		if m.Role == "system" {
			continue
		}
		blocks, err := decodeBlocks(m.Content)
		if err != nil {
			return nil, fmt.Errorf("invalid %s content", m.Role)
		}
		switch m.Role {
		case "assistant":
			msg, err := assistantMessage(blocks)
			if err != nil {
				return nil, err
			}
			if msg != nil {
				messages = append(messages, msg)
			}
		case "user":
			toolMsgs, userMsg, err := userMessages(blocks)
			if err != nil {
				return nil, err
			}
			messages = append(messages, toolMsgs...)
			if userMsg != nil {
				messages = append(messages, userMsg)
			}
		default:
			return nil, fmt.Errorf("unsupported message role %q", m.Role)
		}
	}
	if len(messages) == 0 {
		return nil, fmt.Errorf("messages is required")
	}
	// OpenAI 无 assistant prefill 能力，丢弃末尾 assistant 消息。
	if last, ok := messages[len(messages)-1].(map[string]any); ok && last["role"] == "assistant" {
		messages = messages[:len(messages)-1]
	}
	if !hasUserOrTool(messages) {
		return nil, fmt.Errorf("messages must contain at least one user or tool message")
	}

	obj := map[string]any{
		"model":    configName,
		"messages": messages,
		"stream":   req.Stream,
	}
	if req.MaxTokens > 0 {
		obj["max_tokens"] = req.MaxTokens
	}
	if req.Temperature != nil {
		obj["temperature"] = *req.Temperature
	}
	if req.TopP != nil {
		obj["top_p"] = *req.TopP
	}
	if len(req.StopSequences) > 0 {
		obj["stop"] = req.StopSequences
	}
	if len(req.Tools) > 0 {
		tools := make([]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			schema := t.InputSchema
			if len(schema) == 0 {
				schema = json.RawMessage(`{"type":"object"}`)
			}
			tools = append(tools, map[string]any{
				"type": "function",
				"function": map[string]any{
					"name":        t.Name,
					"description": t.Description,
					"parameters":  schema,
				},
			})
		}
		obj["tools"] = tools
	}
	rawChoice := strings.TrimSpace(string(req.ToolChoice))
	if rawChoice != "" && rawChoice != "null" {
		tc, err := anthropicToolChoice(json.RawMessage(rawChoice))
		if err != nil {
			return nil, err
		}
		if tc != nil {
			obj["tool_choice"] = tc
		}
	}
	return json.Marshal(obj)
}

// hasUserOrTool 判断消息列表中是否至少存在一条 user 或 tool 消息。
func hasUserOrTool(messages []any) bool {
	for _, m := range messages {
		msg, ok := m.(map[string]any)
		if !ok {
			continue
		}
		if role, _ := msg["role"].(string); role == "user" || role == "tool" {
			return true
		}
	}
	return false
}

// assistantMessage 将 assistant 内容块转为 OpenAI assistant 消息。
func assistantMessage(blocks []anthropicContentBlock) (map[string]any, error) {
	var text []string
	var calls []any
	for _, b := range blocks {
		switch b.Type {
		case "text":
			if b.Text != "" {
				text = append(text, b.Text)
			}
		case "tool_use":
			if b.ID == "" || b.Name == "" {
				return nil, fmt.Errorf("tool_use requires non-empty id and name")
			}
			args := "{}"
			if len(b.Input) > 0 && string(b.Input) != "null" {
				args = string(b.Input)
			}
			calls = append(calls, map[string]any{
				"id":   b.ID,
				"type": "function",
				"function": map[string]any{
					"name":      b.Name,
					"arguments": args,
				},
			})
		}
	}
	if len(text) == 0 && len(calls) == 0 {
		return nil, nil
	}
	msg := map[string]any{"role": "assistant"}
	if len(text) > 0 {
		msg["content"] = strings.Join(text, "\n")
	}
	if len(calls) > 0 {
		msg["tool_calls"] = calls
	}
	return msg, nil
}

// userMessages 将 user 内容块转为若干 tool 消息和一条 user 消息。
func userMessages(blocks []anthropicContentBlock) ([]any, map[string]any, error) {
	var tools []any
	var parts []any
	for _, b := range blocks {
		switch b.Type {
		case "text":
			if b.Text != "" {
				parts = append(parts, map[string]any{"type": "text", "text": b.Text})
			}
		case "image":
			if b.Source == nil {
				continue
			}
			url := b.Source.URL
			if b.Source.Type == "base64" && b.Source.Data != "" {
				url = "data:" + b.Source.MediaType + ";base64," + b.Source.Data
			}
			if url != "" {
				parts = append(parts, map[string]any{
					"type":      "image_url",
					"image_url": map[string]any{"url": url},
				})
			}
		case "tool_result":
			if b.ToolUseID == "" {
				return nil, nil, fmt.Errorf("tool_result requires non-empty tool_use_id")
			}
			tools = append(tools, map[string]any{
				"role":         "tool",
				"tool_call_id": b.ToolUseID,
				"content":      toolResultText(b.Content),
			})
		}
	}
	var user map[string]any
	if len(parts) > 0 {
		user = map[string]any{"role": "user", "content": parts}
	}
	return tools, user, nil
}

// toolResultText 将 tool_result.content 的字符串/数组形式压平为文本。
func toolResultText(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			return s
		}
	}
	var blocks []anthropicContentBlock
	if json.Unmarshal(raw, &blocks) == nil {
		parts := make([]string, 0, len(blocks))
		for _, b := range blocks {
			if b.Type == "text" {
				parts = append(parts, b.Text)
			}
		}
		return strings.Join(parts, "\n")
	}
	return string(raw)
}

// anthropicToolChoice 将 Anthropic tool_choice 映射为 OpenAI 形式。
func anthropicToolChoice(raw json.RawMessage) (any, error) {
	var tc struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &tc); err != nil {
		return nil, fmt.Errorf("invalid tool_choice")
	}
	if tc.Type == "" {
		// 兼容显式 null / {} 等“未设置”形式。
		return nil, nil
	}
	switch tc.Type {
	case "auto":
		return "auto", nil
	case "any":
		return "required", nil
	case "none":
		return "none", nil
	case "tool":
		if tc.Name == "" {
			return nil, fmt.Errorf("tool_choice type tool requires name")
		}
		return map[string]any{
			"type":     "function",
			"function": map[string]any{"name": tc.Name},
		}, nil
	}
	return nil, fmt.Errorf("unsupported tool_choice type %q", tc.Type)
}

// openAIToAnthropicMessage 将 Aggregate 产出的 OpenAI completion 转为 Anthropic message。
func openAIToAnthropicMessage(resp map[string]any, model string) (map[string]any, error) {
	blocks := make([]any, 0, 4)
	finish := "stop"
	msg := map[string]any{}
	if choices, ok := resp["choices"].([]any); ok && len(choices) > 0 {
		if choice, ok := choices[0].(map[string]any); ok {
			msg, _ = choice["message"].(map[string]any)
			if fr, _ := choice["finish_reason"].(string); fr != "" {
				finish = fr
			}
		}
	}
	if msg == nil {
		msg = map[string]any{}
	}
	if reasoning, _ := msg["reasoning_content"].(string); reasoning != "" {
		blocks = append(blocks, map[string]any{
			"type":      "thinking",
			"thinking":  reasoning,
			"signature": upstream.FakeSignature(),
		})
	}
	if content, _ := msg["content"].(string); content != "" {
		blocks = append(blocks, map[string]any{"type": "text", "text": content})
	}
	hasTool := false
	var calls []any
	switch v := msg["tool_calls"].(type) {
	case []any:
		calls = v
	case []map[string]any:
		for _, call := range v {
			calls = append(calls, call)
		}
	}
	for _, ci := range calls {
		call, _ := ci.(map[string]any)
		if call == nil {
			continue
		}
		hasTool = true
		id, _ := call["id"].(string)
		fn, _ := call["function"].(map[string]any)
		name, _ := fn["name"].(string)
		args, _ := fn["arguments"].(string)
		input := map[string]any{}
		if args != "" && args != "null" {
			var parsed any
			if err := json.Unmarshal([]byte(args), &parsed); err != nil {
				return nil, fmt.Errorf("invalid tool arguments for %q", name)
			}
			obj, ok := parsed.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("tool arguments for %q must be a JSON object", name)
			}
			input = obj
		}
		blocks = append(blocks, map[string]any{
			"type": "tool_use", "id": id, "name": name, "input": input,
		})
	}
	if len(blocks) == 0 {
		blocks = append(blocks, map[string]any{"type": "text", "text": ""})
	}
	usage := map[string]any{"input_tokens": 0, "output_tokens": 0}
	if u, ok := resp["usage"].(map[string]any); ok {
		if v, ok := u["prompt_tokens"].(float64); ok {
			usage["input_tokens"] = int(v)
		}
		if v, ok := u["completion_tokens"].(float64); ok {
			usage["output_tokens"] = int(v)
		}
	}
	return map[string]any{
		"id":            upstream.NewMessageID(),
		"type":          "message",
		"role":          "assistant",
		"model":         model,
		"content":       blocks,
		"stop_reason":   upstream.AnthropicStopReason(finish, hasTool),
		"stop_sequence": nil,
		"usage":         usage,
	}, nil
}

// estimateInputTokens 按 CJK 1.5 字符/token、其他 4 字符/token 估算输入 token。
func estimateInputTokens(req *anthropicRequest) int {
	var sb strings.Builder
	system, _ := blocksText(req.System) // 估算场景忽略 system 解析错误。
	sb.WriteString(system)
	for _, m := range req.Messages {
		blocks, _ := decodeBlocks(m.Content)
		for _, b := range blocks {
			sb.WriteString(b.Text)
			sb.WriteString(b.Thinking)
			if b.Type == "tool_result" {
				sb.WriteString(toolResultText(b.Content))
			}
			if b.Type == "tool_use" {
				sb.Write(b.Input)
			}
		}
	}
	for _, t := range req.Tools {
		sb.WriteString(t.Name)
		sb.WriteString(t.Description)
		sb.Write(t.InputSchema)
	}
	if sb.Len() == 0 {
		return 1
	}
	tokens := 0.0
	for _, r := range sb.String() {
		if r > 127 {
			tokens += 1.0 / 1.5
		} else {
			tokens += 0.25
		}
	}
	n := int(tokens + 0.999)
	if n < 1 {
		n = 1
	}
	return n
}
