package api

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"muse2api/internal/engine"
	"muse2api/internal/store"
)

func chatChunk(cid string, created int64, model string, delta map[string]any, finish any) map[string]any {
	return map[string]any{
		"id":      cid,
		"object":  "chat.completion.chunk",
		"created": created,
		"model":   model,
		"choices": []map[string]any{
			{
				"index":         0,
				"delta":         delta,
				"finish_reason": finish,
			},
		},
	}
}

func wantUsage(streamOptions any) bool {
	if m, ok := streamOptions.(map[string]any); ok {
		b, _ := m["include_usage"].(bool)
		return b
	}
	return false
}

func toolCallDeltas(calls []map[string]any) [][]map[string]any {
	head := make([]map[string]any, 0, len(calls))
	body := make([]map[string]any, 0, len(calls))
	for i, c := range calls {
		fn, _ := c["function"].(map[string]any)
		head = append(head, map[string]any{
			"index": i,
			"id":    c["id"],
			"type":  "function",
			"function": map[string]any{
				"name":      fn["name"],
				"arguments": "",
			},
		})
		body = append(body, map[string]any{
			"index": i,
			"function": map[string]any{
				"arguments": fn["arguments"],
			},
		})
	}
	return [][]map[string]any{head, body}
}

func shouldSkipMessageWebhook(r *http.Request, req *ChatRequest) bool {
	if req != nil && req.SkipWebhook {
		return true
	}
	if r == nil {
		return false
	}
	v := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Skip-Message-Webhook")))
	return v == "true" || v == "1" || v == "yes"
}

func (s *Server) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	var req ChatRequest
	if err := decodeJSON(r, &req); err != nil {
		writeHTTPError(w, r, err)
		return
	}
	req.ApplyDefaults()
	skipMsgWebhook := shouldSkipMessageWebhook(r, &req)

	prompt := BuildChatPrompt(req.Messages)
	if prompt == "" && req.Prompt != nil {
		prompt = strings.TrimSpace(*req.Prompt)
	}
	if prompt == "" {
		WriteError(w, r, http.StatusBadRequest, "messages 为空", nil)
		return
	}

	toolNote := ""
	if s.Cfg.ToolProtocol {
		toolNote = BuildToolsPrompt(req.Tools)
	}
	if toolNote != "" {
		prompt = prompt + "\n\n" + toolNote
	}

	refs := ChatImages(req.Messages)
	images, err := s.prepareReferenceImages(r.Context(), refs)
	if err != nil {
		writeHTTPError(w, r, err)
		return
	}

	model := ResolveModel(req.Model, "muse-spark")
	timeoutSec := s.Cfg.ChatTimeout
	if req.Timeout != nil && *req.Timeout > 0 {
		timeoutSec = *req.Timeout
	}
	timeout := time.Duration(timeoutSec) * time.Second

	reqThreadID := ""
	if req.ThreadID != nil {
		reqThreadID = strings.TrimSpace(*req.ThreadID)
	}
	reqAccountID := ""
	if req.AccountID != nil {
		reqAccountID = strings.TrimSpace(*req.AccountID)
	}
	reqThreadTitle := ""
	if req.ThreadTitle != nil {
		reqThreadTitle = strings.TrimSpace(*req.ThreadTitle)
	}

	preferredAccID := reqAccountID
	if preferredAccID == "" {
		preferredAccID = s.Runner.Threads.Get(reqThreadID)
	}
	acc := s.Store.PickAccount(store.PickOptions{
		PreferredID: preferredAccID,
		Rotate:      preferredAccID == "",
		RecordUse:   true,
	})
	if acc == nil {
		WriteError(w, r, http.StatusBadRequest, "没有可用账号，请先在管理页面导入 cookie", nil)
		return
	}

	cid := "chatcmpl-" + randomHex(12)
	created := time.Now().Unix()
	accID, _ := acc["id"].(string)
	cookies := accountCookies(acc)
	expires := accountCookiesExp(acc)

	if req.Stream {
		setSSEHeaders(w, "text/event-stream")
		s.applyUsageHeaders(w, nil)
		flusher, _ := w.(http.Flusher)
		w.WriteHeader(http.StatusOK)

		writeSSEData(w, flusher, chatChunk(cid, created, model, map[string]any{"role": "assistant"}, nil))

		var rawOut strings.Builder
		streamAcc := accID
		streamThread := reqThreadID
		markedStart := false
		markedAcc := accID
		markedThread := reqThreadID
		if s.Webhooks != nil && reqThreadID != "" {
			s.Webhooks.MarkAPITurnStart(markedAcc, markedThread)
			markedStart = true
		}

		var buf strings.Builder
		mode := "" // "" | "text" | "maybe_tool"

		streamErr := s.safeChatStream(r.Context(), ChatStreamParams{
			Cookies:         cookies,
			Expires:         expires,
			Prompt:          prompt,
			Timeout:         timeout,
			AccountID:       accID,
			ReferenceImages: images,
			ThreadID:        reqThreadID,
			ThreadTitle:     reqThreadTitle,
			AccountSink: func(aid string) {
				if aid != "" {
					streamAcc = aid
				}
			},
			ThreadSink: func(tid string) {
				s.Runner.Threads.Remember(tid, streamAcc)
				if tid != "" {
					streamThread = tid
					if s.Webhooks != nil && !markedStart {
						markedStart = true
						markedAcc = streamAcc
						markedThread = tid
						s.Webhooks.MarkAPITurnStart(markedAcc, markedThread)
					}
				}
			},
		}, func(chunk string) error {
			rawOut.WriteString(chunk)
			if toolNote == "" {
				paceText(r.Context(), chunk, 2, 12*time.Millisecond, func(piece string) {
					writeSSEData(w, flusher, chatChunk(cid, created, model, map[string]any{"content": piece}, nil))
				})
				return nil
			}
			if mode == "text" {
				paceText(r.Context(), chunk, 2, 12*time.Millisecond, func(piece string) {
					writeSSEData(w, flusher, chatChunk(cid, created, model, map[string]any{"content": piece}, nil))
				})
				return nil
			}
			buf.WriteString(chunk)
			if mode == "" {
				head := strings.TrimLeft(buf.String(), " \t\r\n")
				if len([]rune(head)) >= 2 {
					if strings.HasPrefix(head, "{") || strings.HasPrefix(head, "[") || strings.HasPrefix(head, "```") {
						mode = "maybe_tool"
					} else {
						mode = "text"
						paceText(r.Context(), buf.String(), 2, 12*time.Millisecond, func(piece string) {
							writeSSEData(w, flusher, chatChunk(cid, created, model, map[string]any{"content": piece}, nil))
						})
						buf.Reset()
					}
				}
			}
			return nil
		})

		if s.Webhooks != nil {
			finalAcc := streamAcc
			if finalAcc == "" {
				finalAcc = accID
			}
			finalTID := streamThread
			if finalTID == "" {
				finalTID = reqThreadID
			}
			if markedStart && (markedAcc != finalAcc || markedThread != finalTID) {
				s.Webhooks.MarkAPITurnEnd(markedAcc, markedThread, "")
			}
			if finalTID != "" {
				if skipMsgWebhook {
					s.Webhooks.MarkAPITurnEndSkip(finalAcc, finalTID, rawOut.String())
				} else {
					s.Webhooks.MarkAPITurnEnd(finalAcc, finalTID, rawOut.String())
				}
			}
		}

		if streamErr != nil {
			var authErr *engine.MuseAuthError
			if errors.As(streamErr, &authErr) {
				s.Store.Mark(accID, false, authErr.Error())
				writeSSEData(w, flusher, map[string]any{"error": map[string]any{"message": authErr.Error(), "type": "auth_error", "code": 401}})
			} else if isGenerationError(streamErr) {
				s.Store.Mark(accID, true, "助手超时: "+truncStr(streamErr.Error(), 60))
				writeSSEData(w, flusher, map[string]any{"error": map[string]any{"message": streamErr.Error(), "type": "server_error", "code": 502}})
			} else {
				writeSSEData(w, flusher, map[string]any{"error": map[string]any{"message": fmt.Sprintf("内部错误: %v", streamErr), "type": "server_error", "code": 500}})
			}
			return
		}

		if toolNote == "" || mode == "text" {
			writeSSEData(w, flusher, chatChunk(cid, created, model, map[string]any{}, "stop"))
		} else {
			calls, rest := ParseToolCalls(buf.String())
			if len(calls) > 0 {
				if rest != "" {
					paceText(r.Context(), rest, 2, 12*time.Millisecond, func(piece string) {
						writeSSEData(w, flusher, chatChunk(cid, created, model, map[string]any{"content": piece}, nil))
					})
				}
				for _, piece := range toolCallDeltas(calls) {
					writeSSEData(w, flusher, chatChunk(cid, created, model, map[string]any{"tool_calls": piece}, nil))
				}
				writeSSEData(w, flusher, chatChunk(cid, created, model, map[string]any{}, "tool_calls"))
			} else {
				if buf.Len() > 0 {
					paceText(r.Context(), buf.String(), 2, 12*time.Millisecond, func(piece string) {
						writeSSEData(w, flusher, chatChunk(cid, created, model, map[string]any{"content": piece}, nil))
					})
				}
				writeSSEData(w, flusher, chatChunk(cid, created, model, map[string]any{}, "stop"))
			}
		}

		if wantUsage(req.StreamOptions) {
			writeSSEData(w, flusher, map[string]any{
				"id":      cid,
				"object":  "chat.completion.chunk",
				"created": created,
				"model":   model,
				"choices": []any{},
				"usage":   s.chatUsage(prompt, rawOut.String()),
			})
		}
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
		s.Store.Mark(accID, true, "")
		return
	}

	// Non-stream
	var activeThread string
	activeAccount := accID
	var pendingApprovals []map[string]any
	var out strings.Builder

	markedStart := false
	markedAcc := accID
	markedThread := reqThreadID
	if s.Webhooks != nil && reqThreadID != "" {
		s.Webhooks.MarkAPITurnStart(markedAcc, markedThread)
		markedStart = true
	}

	err = s.safeChatStream(r.Context(), ChatStreamParams{
		Cookies:         cookies,
		Expires:         expires,
		Prompt:          prompt,
		Timeout:         timeout,
		AccountID:       accID,
		ReferenceImages: images,
		ThreadID:        reqThreadID,
		ThreadTitle:     reqThreadTitle,
		ThreadSink: func(tid string) {
			if tid != "" {
				activeThread = tid
				if s.Webhooks != nil && !markedStart {
					markedStart = true
					markedAcc = activeAccount
					markedThread = tid
					s.Webhooks.MarkAPITurnStart(markedAcc, markedThread)
				}
			}
		},
		AccountSink: func(aid string) {
			if aid != "" {
				activeAccount = aid
			}
		},
		ApprovalSink: func(items []map[string]any) {
			if len(items) > 0 {
				pendingApprovals = append([]map[string]any(nil), items...)
			}
		},
	}, func(chunk string) error {
		out.WriteString(chunk)
		return nil
	})
	if s.Webhooks != nil {
		finalTID := activeThread
		if finalTID == "" {
			finalTID = reqThreadID
		}
		finalAcc := activeAccount
		if finalAcc == "" {
			finalAcc = accID
		}
		if markedStart && (markedAcc != finalAcc || markedThread != finalTID) {
			s.Webhooks.MarkAPITurnEnd(markedAcc, markedThread, "")
		}
		if finalTID != "" {
			if skipMsgWebhook {
				s.Webhooks.MarkAPITurnEndSkip(finalAcc, finalTID, out.String())
			} else {
				s.Webhooks.MarkAPITurnEnd(finalAcc, finalTID, out.String())
			}
		}
		for _, app := range pendingApprovals {
			if aid, _ := app["approval_id"].(string); aid != "" {
				s.Webhooks.MarkApprovalSeen(finalAcc, aid)
			}
		}
	}
	if err != nil {
		writeHTTPError(w, r, err)
		return
	}

	text := out.String()
	if len(pendingApprovals) > 0 && strings.TrimSpace(text) == "" {
		text = "Menunggu approval user di Muse."
	}

	activeTID := activeThread
	if activeTID == "" {
		activeTID = reqThreadID
	}
	usedAccID := activeAccount
	if usedAccID == "" {
		usedAccID = accID
	}
	s.Runner.Threads.Remember(activeTID, usedAccID)
	usage := s.chatUsage(prompt, text)

	extraHdrs := map[string]string{}
	if activeTID != "" {
		extraHdrs["X-Muse-Thread-Id"] = activeTID
	}
	if usedAccID != "" {
		extraHdrs["X-Muse-Account-Id"] = usedAccID
	}
	if len(pendingApprovals) > 0 {
		extraHdrs["X-Muse-Pending-Approvals"] = strconv.Itoa(len(pendingApprovals))
	}
	s.applyUsageHeaders(w, extraHdrs)

	if toolNote != "" {
		calls, rest := ParseToolCalls(text)
		if len(calls) > 0 {
			var contentVal any
			if rest != "" {
				contentVal = rest
			}
			res := map[string]any{
				"id":      cid,
				"object":  "chat.completion",
				"created": created,
				"model":   model,
				"choices": []map[string]any{
					{
						"index":         0,
						"finish_reason": "tool_calls",
						"message": map[string]any{
							"role":       "assistant",
							"content":    contentVal,
							"tool_calls": calls,
						},
					},
				},
				"usage": usage,
			}
			if activeTID != "" {
				res["thread_id"] = activeTID
			}
			if usedAccID != "" {
				res["account_id"] = usedAccID
			}
			if len(pendingApprovals) > 0 {
				res["pending_approvals"] = pendingApprovals
				res["pending_approval"] = pendingApprovals[0]
			}
			WriteJSON(w, http.StatusOK, res)
			return
		}
	}

	res := map[string]any{
		"id":      cid,
		"object":  "chat.completion",
		"created": created,
		"model":   model,
		"choices": []map[string]any{
			{
				"index":         0,
				"finish_reason": "stop",
				"message": map[string]any{
					"role":    "assistant",
					"content": text,
				},
			},
		},
		"usage": usage,
	}
	if activeTID != "" {
		res["thread_id"] = activeTID
	}
	if usedAccID != "" {
		res["account_id"] = usedAccID
	}
	if len(pendingApprovals) > 0 {
		res["pending_approvals"] = pendingApprovals
		res["pending_approval"] = pendingApprovals[0]
	}
	WriteJSON(w, http.StatusOK, res)
}

func responsesMessages(req *ResponsesRequest) []ChatMessage {
	var msgs []ChatMessage
	if req.Instructions != nil && *req.Instructions != "" {
		msgs = append(msgs, ChatMessage{Role: "system", Content: *req.Instructions})
	}
	switch inp := req.Input.(type) {
	case string:
		msgs = append(msgs, ChatMessage{Role: "user", Content: inp})
	case []any:
		for _, item := range inp {
			if s, ok := item.(string); ok {
				msgs = append(msgs, ChatMessage{Role: "user", Content: s})
				continue
			}
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			itype, _ := m["type"].(string)
			if role, ok := m["role"].(string); ok && role != "" {
				msgs = append(msgs, ChatMessage{Role: role, Content: m["content"]})
			} else if itype == "input_text" {
				msgs = append(msgs, ChatMessage{Role: "user", Content: m["text"]})
			} else if itype == "input_image" {
				msgs = append(msgs, ChatMessage{Role: "user", Content: []any{m}})
			} else if itype == "function_call_output" {
				out := ""
				if v := m["output"]; v != nil {
					out = fmt.Sprint(v)
				}
				msgs = append(msgs, ChatMessage{Role: "user", Content: "【工具执行结果】\n" + out})
			} else if itype == "function_call" {
				name := ""
				if v := m["name"]; v != nil {
					name = fmt.Sprint(v)
				}
				msgs = append(msgs, ChatMessage{Role: "assistant", Content: "【请求调用工具】" + name})
			}
		}
	}
	return msgs
}

func (s *Server) handleResponses(w http.ResponseWriter, r *http.Request) {
	var req ResponsesRequest
	if err := decodeJSON(r, &req); err != nil {
		writeHTTPError(w, r, err)
		return
	}
	req.ApplyDefaults()

	msgs := responsesMessages(&req)
	prompt := BuildChatPrompt(msgs)
	if prompt == "" {
		WriteError(w, r, http.StatusBadRequest, "input 为空", nil)
		return
	}

	refs := ChatImages(msgs)
	images, err := s.prepareReferenceImages(r.Context(), refs)
	if err != nil {
		writeHTTPError(w, r, err)
		return
	}

	model := ResolveModel(req.Model, "muse-spark")
	timeoutSec := s.Cfg.ChatTimeout
	if req.Timeout != nil && *req.Timeout > 0 {
		timeoutSec = *req.Timeout
	}
	timeout := time.Duration(timeoutSec) * time.Second

	acc := s.Store.PickAccount(store.PickOptions{Rotate: true, RecordUse: true})
	if acc == nil {
		WriteError(w, r, http.StatusBadRequest, "没有可用账号，请先在管理页面导入 cookie", nil)
		return
	}

	rid := "resp_" + randomHex(12)
	mid := "msg_" + randomHex(12)
	created := time.Now().Unix()
	accID, _ := acc["id"].(string)
	cookies := accountCookies(acc)
	expires := accountCookiesExp(acc)

	envelope := func(status, text string) map[string]any {
		done := status == "completed"
		u := map[string]int{"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0}
		if done {
			u = s.chatUsage(prompt, text)
		}
		itemStatus := "in_progress"
		if done {
			itemStatus = "completed"
		}
		content := []any{}
		if text != "" {
			content = []any{map[string]any{"type": "output_text", "text": text, "annotations": []any{}}}
		}
		return map[string]any{
			"id":         rid,
			"object":     "response",
			"created_at": created,
			"status":     status,
			"model":      model,
			"output": []map[string]any{
				{
					"type":    "message",
					"id":      mid,
					"role":    "assistant",
					"status":  itemStatus,
					"content": content,
				},
			},
			"usage": map[string]int{
				"input_tokens":  u["prompt_tokens"],
				"output_tokens": u["completion_tokens"],
				"total_tokens":  u["total_tokens"],
			},
		}
	}

	if req.Stream {
		setSSEHeaders(w, "text/event-stream")
		s.applyUsageHeaders(w, nil)
		flusher, _ := w.(http.Flusher)
		w.WriteHeader(http.StatusOK)

		writeSSEEvent(w, flusher, "response.created", map[string]any{
			"type":     "response.created",
			"response": envelope("in_progress", ""),
		})
		writeSSEEvent(w, flusher, "response.output_item.added", map[string]any{
			"type":         "response.output_item.added",
			"output_index": 0,
			"item": map[string]any{
				"id":      mid,
				"type":    "message",
				"role":    "assistant",
				"status":  "in_progress",
				"content": []any{},
			},
		})
		writeSSEEvent(w, flusher, "response.content_part.added", map[string]any{
			"type":          "response.content_part.added",
			"item_id":       mid,
			"output_index":  0,
			"content_index": 0,
			"part": map[string]any{
				"type":        "output_text",
				"text":        "",
				"annotations": []any{},
			},
		})

		var full strings.Builder
		err := s.safeChatStream(r.Context(), ChatStreamParams{
			Cookies:         cookies,
			Expires:         expires,
			Prompt:          prompt,
			Timeout:         timeout,
			AccountID:       accID,
			ReferenceImages: images,
		}, func(chunk string) error {
			full.WriteString(chunk)
			writeSSEEvent(w, flusher, "response.output_text.delta", map[string]any{
				"type":          "response.output_text.delta",
				"item_id":       mid,
				"output_index":  0,
				"content_index": 0,
				"delta":         chunk,
			})
			return nil
		})
		if err != nil {
			logWarn("responses 流式失败: %v", err)
			writeSSEEvent(w, flusher, "response.failed", map[string]any{
				"type":     "response.failed",
				"response": envelope("failed", ""),
			})
			return
		}

		fullText := full.String()
		writeSSEEvent(w, flusher, "response.output_text.done", map[string]any{
			"type":          "response.output_text.done",
			"item_id":       mid,
			"output_index":  0,
			"content_index": 0,
			"text":          fullText,
		})
		writeSSEEvent(w, flusher, "response.output_item.done", map[string]any{
			"type":         "response.output_item.done",
			"output_index": 0,
			"item": map[string]any{
				"id":     mid,
				"type":   "message",
				"role":   "assistant",
				"status": "completed",
				"content": []map[string]any{
					{"type": "output_text", "text": fullText, "annotations": []any{}},
				},
			},
		})
		writeSSEEvent(w, flusher, "response.completed", map[string]any{
			"type":     "response.completed",
			"response": envelope("completed", fullText),
		})
		return
	}

	var out strings.Builder
	err = s.safeChatStream(r.Context(), ChatStreamParams{
		Cookies:         cookies,
		Expires:         expires,
		Prompt:          prompt,
		Timeout:         timeout,
		AccountID:       accID,
		ReferenceImages: images,
	}, func(chunk string) error {
		out.WriteString(chunk)
		return nil
	})
	if err != nil {
		writeHTTPError(w, r, err)
		return
	}
	s.applyUsageHeaders(w, nil)
	WriteJSON(w, http.StatusOK, envelope("completed", out.String()))
}

// AnthropicMessagesRequest mirrors Python app.py AnthropicMessagesRequest.
type AnthropicMessagesRequest struct {
	Model       string           `json:"model"`
	Messages    []map[string]any `json:"messages"`
	System      any              `json:"system"`
	MaxTokens   *int             `json:"max_tokens"`
	Stream      bool             `json:"stream"`
	Temperature *float64         `json:"temperature"`
	Tools       []map[string]any `json:"tools"`
}

func (s *Server) handleAnthropicMessages(w http.ResponseWriter, r *http.Request) {
	var req AnthropicMessagesRequest
	if err := decodeJSON(r, &req); err != nil {
		writeHTTPError(w, r, err)
		return
	}
	if req.Model == "" {
		req.Model = "claude-3-5-sonnet-20241022"
	}

	systemText := ""
	switch sv := req.System.(type) {
	case string:
		systemText = strings.TrimSpace(sv)
	case []any:
		var parts []string
		for _, item := range sv {
			if m, ok := item.(map[string]any); ok {
				if t := m["text"]; t != nil && fmt.Sprint(t) != "" {
					parts = append(parts, fmt.Sprint(t))
				}
			} else if str, ok := item.(string); ok {
				parts = append(parts, str)
			}
		}
		systemText = strings.TrimSpace(strings.Join(parts, "\n"))
	}

	type anthTurn struct {
		role string
		text string
	}
	var turns []anthTurn
	for _, m := range req.Messages {
		role, _ := m["role"].(string)
		role = strings.ToLower(strings.TrimSpace(role))
		text := ""
		switch cv := m["content"].(type) {
		case string:
			text = cv
		case []any:
			var blocks []string
			for _, blk := range cv {
				if bm, ok := blk.(map[string]any); ok {
					bt, _ := bm["type"].(string)
					switch bt {
					case "text":
						if t := bm["text"]; t != nil {
							blocks = append(blocks, fmt.Sprint(t))
						} else {
							blocks = append(blocks, "")
						}
					case "tool_result":
						sub := bm["content"]
						if arr, ok := sub.([]any); ok {
							var subs []string
							for _, x := range arr {
								if xm, ok := x.(map[string]any); ok {
									if t := xm["text"]; t != nil {
										subs = append(subs, fmt.Sprint(t))
									} else {
										subs = append(subs, "")
									}
								}
							}
							blocks = append(blocks, "【工具结果】\n"+strings.Join(subs, "\n"))
						} else {
							sVal := ""
							if sub != nil {
								sVal = fmt.Sprint(sub)
							}
							blocks = append(blocks, "【工具结果】\n"+sVal)
						}
					case "tool_use":
						inp := bm["input"]
						if inp == nil {
							inp = map[string]any{}
						}
						b, _ := marshalJSONNoEscape(inp)
						nameStr := "None"
						if n := bm["name"]; n != nil {
							nameStr = fmt.Sprint(n)
						}
						blocks = append(blocks, fmt.Sprintf("【调用工具 %s】: %s", nameStr, string(b)))
					}
				} else if str, ok := blk.(string); ok {
					blocks = append(blocks, str)
				}
			}
			text = strings.Join(blocks, "\n")
		}
		if strings.TrimSpace(text) != "" {
			turns = append(turns, anthTurn{role: role, text: strings.TrimSpace(text)})
		}
	}

	var fullParts []string
	if systemText != "" {
		fullParts = append(fullParts, "【系统设定】\n"+systemText+"\n")
	}
	for _, t := range turns {
		rName := "Assistant"
		if t.role == "user" {
			rName = "User"
		}
		fullParts = append(fullParts, rName+": "+t.text)
	}
	prompt := strings.Join(fullParts, "\n\n")
	if len(turns) == 0 || prompt == "" {
		WriteError(w, r, http.StatusBadRequest, "messages 为空", nil)
		return
	}

	model := ResolveModel(req.Model, "muse-spark")
	acc := s.Store.PickAccount(store.PickOptions{Rotate: true, RecordUse: true})
	if acc == nil {
		WriteError(w, r, http.StatusBadRequest, "没有可用账号，请先在管理页面导入 cookie", nil)
		return
	}

	msgID := "msg_" + randomHex(12)
	accID, _ := acc["id"].(string)
	cookies := accountCookies(acc)
	expires := accountCookiesExp(acc)
	timeout := time.Duration(s.Cfg.ChatTimeout) * time.Second

	if req.Stream {
		setSSEHeaders(w, "text/event-stream; charset=utf-8")
		s.applyUsageHeaders(w, nil)
		flusher, _ := w.(http.Flusher)
		w.WriteHeader(http.StatusOK)

		startUsage := s.chatUsage(prompt, "")
		writeSSEEvent(w, flusher, "message_start", map[string]any{
			"type": "message_start",
			"message": map[string]any{
				"id":            msgID,
				"type":          "message",
				"role":          "assistant",
				"content":       []any{},
				"model":         model,
				"stop_reason":   nil,
				"stop_sequence": nil,
				"usage": map[string]int{
					"input_tokens":  startUsage["prompt_tokens"],
					"output_tokens": 0,
				},
			},
		})
		writeSSEEvent(w, flusher, "content_block_start", map[string]any{
			"type":          "content_block_start",
			"index":         0,
			"content_block": map[string]any{"type": "text", "text": ""},
		})

		var rawOut strings.Builder
		err := s.safeChatStream(r.Context(), ChatStreamParams{
			Cookies:   cookies,
			Expires:   expires,
			Prompt:    prompt,
			Timeout:   timeout,
			AccountID: accID,
		}, func(chunk string) error {
			rawOut.WriteString(chunk)
			paceText(r.Context(), chunk, 2, 12*time.Millisecond, func(piece string) {
				writeSSEEvent(w, flusher, "content_block_delta", map[string]any{
					"type":  "content_block_delta",
					"index": 0,
					"delta": map[string]any{"type": "text_delta", "text": piece},
				})
			})
			return nil
		})
		if err != nil {
			var authErr *engine.MuseAuthError
			if errors.As(err, &authErr) {
				writeSSEEvent(w, flusher, "error", map[string]any{"type": "error", "error": map[string]any{"type": "authentication_error", "message": authErr.Error()}})
			} else {
				logWarn("anthropic messages 流式失败: %v", err)
				writeSSEEvent(w, flusher, "error", map[string]any{"type": "error", "error": map[string]any{"type": "api_error", "message": err.Error()}})
			}
			return
		}

		writeSSEEvent(w, flusher, "content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
		finalUsage := s.chatUsage(prompt, rawOut.String())
		writeSSEEvent(w, flusher, "message_delta", map[string]any{
			"type":  "message_delta",
			"delta": map[string]any{"stop_reason": "end_turn", "stop_sequence": nil},
			"usage": map[string]int{"output_tokens": finalUsage["completion_tokens"]},
		})
		writeSSEEvent(w, flusher, "message_stop", map[string]any{"type": "message_stop"})
		return
	}

	var out strings.Builder
	err := s.safeChatStream(r.Context(), ChatStreamParams{
		Cookies:   cookies,
		Expires:   expires,
		Prompt:    prompt,
		Timeout:   timeout,
		AccountID: accID,
	}, func(chunk string) error {
		out.WriteString(chunk)
		return nil
	})
	if err != nil {
		writeHTTPError(w, r, err)
		return
	}

	text := out.String()
	usage := s.chatUsage(prompt, text)
	s.applyUsageHeaders(w, nil)
	WriteJSON(w, http.StatusOK, map[string]any{
		"id":            msgID,
		"type":          "message",
		"role":          "assistant",
		"model":         model,
		"content":       []map[string]any{{"type": "text", "text": text}},
		"stop_reason":   "end_turn",
		"stop_sequence": nil,
		"usage": map[string]int{
			"input_tokens":  usage["prompt_tokens"],
			"output_tokens": usage["completion_tokens"],
		},
	})
}
