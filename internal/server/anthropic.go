package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"

	"trae2api-web/internal/pool"
	"trae2api-web/internal/upstream"
)

// writeAnthropicError 输出 Anthropic 错误信封。
func writeAnthropicError(w http.ResponseWriter, status int, typ, msg string) {
	writeJSON(w, status, map[string]any{
		"type":  "error",
		"error": map[string]any{"type": typ, "message": msg},
	})
}

// apiHello 供 Claude Code 启动探测。
func (h *Handler) apiHello(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "ok",
		"models": len(h.modelList()),
	})
}

// readAnthropicBody 读取并限制请求体大小。
func (h *Handler) readAnthropicBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "read body: "+err.Error())
		return nil, false
	}
	if len(body) > maxBodyBytes {
		writeAnthropicError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request body exceeds 8MB limit")
		return nil, false
	}
	return body, true
}

// mapAnthropicModel 将 Anthropic 模型名映射为 TRAE config_name。
// 已知 TRAE 模型（含「-数字」版本后缀别名）直接使用；
// Claude 内置模型名回退默认模型，保证 Claude Code 开箱可用；
// 其他未知模型名返回错误，避免静默换成默认模型。
func (h *Handler) mapAnthropicModel(model string) (string, error) {
	model = strings.TrimSpace(model)
	if model == "" || model == "auto" {
		return h.cfg.DefaultModel, nil
	}
	// 剥离 Claude Code 附加的 [1m] 与 -thinking 后缀。
	if i := strings.Index(model, "["); i > 0 {
		model = model[:i]
	}
	model = strings.TrimSuffix(model, "-thinking")
	if config, err := h.mapModel(model); err == nil {
		return config, nil
	}
	if strings.HasPrefix(strings.ToLower(model), "claude-") {
		return h.cfg.DefaultModel, nil
	}
	return "", fmt.Errorf("unknown model %q", model)
}

// anthropicMessages 处理 POST /v1/messages。
func (h *Handler) anthropicMessages(w http.ResponseWriter, r *http.Request) {
	body, ok := h.readAnthropicBody(w, r)
	if !ok {
		return
	}
	var req anthropicRequest
	if err := json.Unmarshal(body, &req); err != nil {
		log.Printf("anthropic: invalid request body: %v", err)
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "invalid JSON body")
		return
	}
	configName, err := h.mapAnthropicModel(req.Model)
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	openAIBody, err := anthropicToOpenAI(&req, configName)
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}

	// 用量日志：进入账号轮转后开始记录（请求校验失败不计入）。
	tr := h.newUsage("anthropic", configName, req.Stream, r.Header.Get("User-Agent"))
	tr.setEffort(effortFromBody(body))

	tried := map[string]bool{}
	var lastErr error
	for i := 0; i < h.cfg.MaxRotate; i++ {
		acct := h.cfg.Pool.PickExcluding(tried)
		if acct == nil {
			break
		}
		tried[acct.UID] = true
		tr.setAccount(acct.UID, acct.Nickname)

		refreshed, err := h.cfg.Upstream.RefreshTokenIfNeeded(acct, h.cfg.RefreshSkew)
		if err != nil {
			lastErr = err
			var ue *upstream.Error
			if errors.As(err, &ue) && ue.Kind == upstream.ErrSessionDead {
				h.cfg.Pool.Disable(acct.UID, "refresh session dead")
			} else {
				h.cfg.Pool.Cooldown(acct.UID, pool.CoolErr, h.cfg.ErrCooldown, "refresh: "+err.Error())
			}
			continue
		}
		if refreshed {
			_ = acct.SaveAtomic()
		}

		rc, status, respBody, terr := h.cfg.Upstream.ChatStream(acct, openAIBody)
		if terr != nil {
			lastErr = terr
			h.cfg.Pool.NoteError(acct.UID, h.cfg.ErrThreshold, h.cfg.ErrCooldown)
			continue
		}
		if status >= 400 {
			kind := upstream.Classify(status, string(respBody))
			lastErr = &upstream.Error{Kind: kind, Status: status, Msg: string(respBody)}
			switch kind {
			case upstream.ErrPlanLimit:
				h.cfg.Pool.Cooldown(acct.UID, pool.CoolPlan, h.cfg.PlanCooldown, "plan 权益不足")
			case upstream.ErrSoftRate, upstream.ErrNotFound:
				h.cfg.Pool.Cooldown(acct.UID, pool.CoolSoft, h.cfg.SoftCooldown, "upstream rate/404")
			case upstream.ErrSessionDead:
				h.cfg.Pool.Disable(acct.UID, "session dead")
			default:
				h.cfg.Pool.NoteError(acct.UID, h.cfg.ErrThreshold, h.cfg.ErrCooldown)
			}
			continue
		}
		if req.Stream {
			tw := &headerTracker{ResponseWriter: w}
			serr := upstream.StreamAnthropicObserved(tw, rc, req.Model, upstream.AnthropicCallbacks{
				OnError:      func(se *upstream.SOLOStreamError) { h.handleStreamError(acct.UID, se) },
				OnFirstToken: tr.markFirstToken,
				OnUsage:      tr.setUsage,
			})
			rc.Close()
			if serr != nil {
				var se *upstream.SOLOStreamError
				isSolo := errors.As(serr, &se)
				if !tw.wrote && isSolo {
					// 响应尚未提交：保留错误并轮转下一个账号。
					lastErr = serr
					continue
				}
				if isSolo {
					log.Printf("anthropic: stream failed uid=%s code=%d", acct.UID, se.Code)
				} else {
					log.Printf("anthropic: stream failed uid=%s type=%T", acct.UID, serr)
				}
				if !tw.wrote {
					tr.setError("upstream stream failed")
					tr.done(http.StatusBadGateway)
					writeAnthropicError(w, http.StatusBadGateway, "api_error", "upstream stream failed")
					return
				}
				// 响应已提交（无法改写 HTTP 状态码）：流内已输出 error 事件，
				// 记录侧按 502 计，与 OpenAI 路径口径一致。
				tr.setError("upstream stream error")
				tr.done(http.StatusBadGateway)
				return
			}
			h.cfg.Pool.NoteSuccess(acct.UID)
			tr.done(http.StatusOK)
			return
		}
		resp, err := upstream.Aggregate(rc)
		rc.Close()
		if err != nil {
			var se *upstream.SOLOStreamError
			if errors.As(err, &se) {
				lastErr = err
				h.handleStreamError(acct.UID, se)
				continue
			}
			tr.setError("upstream parse failed")
			tr.done(http.StatusBadGateway)
			writeAnthropicError(w, http.StatusBadGateway, "api_error", err.Error())
			return
		}
		message, err := openAIToAnthropicMessage(resp, req.Model)
		if err != nil {
			tr.setError("invalid upstream response")
			tr.done(http.StatusBadGateway)
			writeAnthropicError(w, http.StatusBadGateway, "api_error", "invalid upstream response")
			return
		}
		h.cfg.Pool.NoteSuccess(acct.UID)
		tr.setUsageFromResponse(resp)
		tr.done(http.StatusOK)
		writeJSON(w, http.StatusOK, message)
		return
	}
	if lastErr != nil {
		var se *upstream.SOLOStreamError
		if errors.As(lastErr, &se) {
			// 上游业务错误且响应未提交：按网关错误返回，便于客户端区分重试策略。
			log.Printf("anthropic: stream failed code=%d", se.Code)
			tr.setError("upstream stream failed")
			tr.done(http.StatusBadGateway)
			writeAnthropicError(w, http.StatusBadGateway, "api_error", "upstream stream failed")
			return
		}
		var ue *upstream.Error
		if errors.As(lastErr, &ue) {
			// 仅记录分类与状态码，不记录上游响应体。
			log.Printf("anthropic: all accounts unavailable: kind=%s status=%d", ue.Kind, ue.Status)
		} else {
			log.Printf("anthropic: all accounts unavailable: %T", lastErr)
		}
	}
	tr.setError("no healthy account")
	tr.done(http.StatusServiceUnavailable)
	writeAnthropicError(w, http.StatusServiceUnavailable, "api_error", "all accounts unavailable (cooling/disabled)")
}

// headerTracker 记录响应是否已提交，供流式分支决定能否改写状态码。
type headerTracker struct {
	http.ResponseWriter
	wrote bool
}

func (t *headerTracker) WriteHeader(status int) {
	t.wrote = true
	t.ResponseWriter.WriteHeader(status)
}

func (t *headerTracker) Write(p []byte) (int, error) {
	t.wrote = true
	return t.ResponseWriter.Write(p)
}

// Unwrap 让 http.ResponseController 能访问底层 ResponseWriter 的可选接口。
func (t *headerTracker) Unwrap() http.ResponseWriter {
	return t.ResponseWriter
}

func (t *headerTracker) Flush() {
	if fl, ok := t.ResponseWriter.(http.Flusher); ok {
		fl.Flush()
	}
}

// anthropicCountTokens 处理 POST /v1/messages/count_tokens。
func (h *Handler) anthropicCountTokens(w http.ResponseWriter, r *http.Request) {
	body, ok := h.readAnthropicBody(w, r)
	if !ok {
		return
	}
	var req anthropicRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "invalid JSON: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"input_tokens": estimateInputTokens(&req),
	})
}
