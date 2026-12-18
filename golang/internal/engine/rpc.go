package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"
)

var ValidApprovalDecisions = map[string]bool{
	"allow_once":    true,
	"allow_session": true,
	"allow_always":  true,
	"deny":          true,
	"deny_always":   true,
}

// ValidationError signals an invalid caller argument (maps to HTTP 400).
type ValidationError struct {
	Msg string
}

func (e *ValidationError) Error() string { return e.Msg }

// NormalizeApproval converts a raw HatchRpc approval payload to the exact API schema.
func NormalizeApproval(item map[string]any) map[string]any {
	trace, _ := item["runtime_request_trace"].(map[string]any)
	displayName := strVal(item["display_name"])
	if displayName == "" {
		displayName = strVal(item["connector_name"])
	}
	if displayName == "" {
		displayName = "Muse Action"
	}

	var decOpts []any
	if rawOpts, ok := item["decision_options"].([]any); ok && len(rawOpts) > 0 {
		decOpts = append([]any(nil), rawOpts...)
	} else if rawStrs, ok := item["decision_options"].([]string); ok && len(rawStrs) > 0 {
		for _, s := range rawStrs {
			decOpts = append(decOpts, s)
		}
	} else {
		decOpts = []any{"allow_once", "deny"}
	}

	var threadID any
	if trace != nil && trace["thread_id"] != nil && trace["thread_id"] != "" {
		threadID = trace["thread_id"]
	} else {
		threadID = item["thread_id"]
	}

	return map[string]any{
		"approval_id":           strVal(item["approval_id"]),
		"display_name":          displayName,
		"action_label":          strVal(item["action_label"]),
		"approval_phrase":       strVal(item["approval_phrase"]),
		"rich_explanation":      strVal(item["rich_explanation"]),
		"payload_preview":       strVal(item["payload_preview"]),
		"reason":                strVal(item["reason"]),
		"decision_options":      decOpts,
		"message_revision":      item["message_revision"],
		"thread_id":             threadID,
		"requested_at_ms":       item["requested_at_ms"],
		"request_expires_at_ms": item["request_expires_at_ms"],
		"requester_source":      strVal(item["requester_source"]),
	}
}

func strVal(v any) string {
	s, _ := v.(string)
	return s
}

func parseRPCResponse(raw any) map[string]any {
	switch x := raw.(type) {
	case string:
		var m map[string]any
		if err := json.Unmarshal([]byte(x), &m); err == nil && m != nil {
			return m
		}
		return map[string]any{"ok": false, "error": fmt.Sprintf("invalid rpc response: %q", x)}
	case map[string]any:
		return x
	default:
		return map[string]any{"ok": false, "error": fmt.Sprintf("invalid rpc response: %v", raw)}
	}
}

func (s *WorkerSession) ListPendingApprovalsOnCurrentPage(ctx context.Context, timeout time.Duration) ([]map[string]any, error) {
	if s.Page == nil {
		return nil, &MuseGenerationError{Msg: "页面未就绪"}
	}
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	js := fmt.Sprintf(`(async function(){
		%s
		if (!rpc) {
			return JSON.stringify({ok: false, error: 'HatchRpc context not found in page'});
		}
		try {
			if (!rpc.isReady && typeof rpc.ensureLiveConnection === 'function') {
				await rpc.ensureLiveConnection();
			}
			var res = await rpc.sendRequest('egress.approvals', {});
			var pending = (res && Array.isArray(res.pending)) ? res.pending : [];
			return JSON.stringify({ok: true, emitted_at_ms: (res && res.emitted_at_ms) || null, pending: pending});
		} catch (e) {
			return JSON.stringify({ok: false, error: (e && e.message) ? String(e.message) : String(e)});
		}
	})()`, findHatchRPCJS)

	raw, err := s.Page.JS(ctx, js, true, timeout)
	if err != nil {
		return nil, &MuseGenerationError{Msg: fmt.Sprintf("获取待审批列表失败: %v", err)}
	}
	data := parseRPCResponse(raw)
	if ok, _ := data["ok"].(bool); !ok {
		msg := strVal(data["error"])
		if msg == "" {
			msg = "获取待审批列表失败"
		}
		return nil, &MuseGenerationError{Msg: msg}
	}
	rawPending, _ := data["pending"].([]any)
	out := make([]map[string]any, 0, len(rawPending))
	for _, it := range rawPending {
		if m, ok := it.(map[string]any); ok {
			out = append(out, NormalizeApproval(m))
		}
	}
	return out, nil
}

func (s *WorkerSession) DecideApprovalOnCurrentPage(ctx context.Context, approvalID, decision string, expectedMessageRevision *int, timeout time.Duration) (map[string]any, error) {
	aid := strings.TrimSpace(approvalID)
	dec := strings.TrimSpace(decision)
	if dec == "" {
		dec = "allow_once"
	}
	if aid == "" {
		return nil, &ValidationError{Msg: "approval_id 不能为空"}
	}
	if !ValidApprovalDecisions[dec] {
		return nil, &ValidationError{Msg: fmt.Sprintf("不支持的 decision: %s", dec)}
	}
	if s.Page == nil {
		return nil, &MuseGenerationError{Msg: "页面未就绪"}
	}
	if timeout <= 0 {
		timeout = 15 * time.Second
	}

	payload := map[string]any{
		"approval_id": aid,
		"decision":    dec,
	}
	if expectedMessageRevision != nil {
		payload["expected_message_revision"] = *expectedMessageRevision
	}
	payloadJSON, _ := json.Marshal(payload)

	js := fmt.Sprintf(`(async function(){
		var payload = %s;
		%s
		if (!rpc) {
			return JSON.stringify({ok: false, error: 'HatchRpc context not found in page'});
		}
		try {
			if (!rpc.isReady && typeof rpc.ensureLiveConnection === 'function') {
				await rpc.ensureLiveConnection();
			}
			var res = await rpc.sendRequest('egress.approval.decide', payload);
			if (!res || typeof res.approval !== 'object' || res.approval === null) {
				return JSON.stringify({ok: false, error: 'egress.approval.decide returned empty approval', raw: res || null});
			}
			return JSON.stringify({ok: true, approval: res.approval});
		} catch (e) {
			return JSON.stringify({ok: false, error: (e && e.message) ? String(e.message) : String(e)});
		}
	})()`, string(payloadJSON), findHatchRPCJS)

	raw, err := s.Page.JS(ctx, js, true, timeout)
	if err != nil {
		return nil, &MuseGenerationError{Msg: fmt.Sprintf("审批操作失败 (%s): %v", aid, err)}
	}
	data := parseRPCResponse(raw)
	if ok, _ := data["ok"].(bool); !ok {
		msg := strVal(data["error"])
		if msg == "" {
			msg = fmt.Sprintf("审批操作失败 (%s)", aid)
		}
		return nil, &MuseGenerationError{Msg: msg}
	}
	var normApp any = data["approval"]
	if m, ok := data["approval"].(map[string]any); ok {
		normApp = NormalizeApproval(m)
	}
	return map[string]any{
		"ok":          true,
		"approval_id": aid,
		"decision":    dec,
		"approval":    normApp,
	}, nil
}

func normalizeRPCTimeout(timeout time.Duration) time.Duration {
	if timeout <= 0 {
		return 30 * time.Second
	}
	if timeout < 10*time.Second {
		return 10 * time.Second
	}
	return timeout
}

func (s *WorkerSession) ListApprovals(ctx context.Context, cookies map[string]string, expires map[string]int64, timeout time.Duration, accountID string) ([]map[string]any, error) {
	timeout = normalizeRPCTimeout(timeout)
	if _, err := s.EnsurePage(ctx, cookies, expires, accountID); err != nil {
		return nil, err
	}
	wsTimeout := 15 * time.Second
	if timeout < wsTimeout {
		wsTimeout = timeout
	}
	if !s.WaitWSReady(ctx, wsTimeout) {
		return nil, &MuseGenerationError{Msg: "muse.ai WebSocket 未就绪，无法获取待审批列表"}
	}
	return s.ListPendingApprovalsOnCurrentPage(ctx, timeout)
}

func (s *WorkerSession) DecideApprovals(ctx context.Context, cookies map[string]string, approvalID, decision string, expectedMessageRevision *int, decideAll bool, expires map[string]int64, timeout time.Duration, accountID string) (map[string]any, error) {
	dec := strings.TrimSpace(decision)
	if dec == "" {
		dec = "allow_once"
	}
	if !ValidApprovalDecisions[dec] {
		return nil, &ValidationError{Msg: fmt.Sprintf("不支持的 decision: %s", dec)}
	}
	aid := strings.TrimSpace(approvalID)
	if !decideAll && aid == "" {
		return nil, &ValidationError{Msg: "必须提供 approval_id 或设置 all=true"}
	}
	timeout = normalizeRPCTimeout(timeout)
	if _, err := s.EnsurePage(ctx, cookies, expires, accountID); err != nil {
		return nil, err
	}
	wsTimeout := 15 * time.Second
	if timeout < wsTimeout {
		wsTimeout = timeout
	}
	if !s.WaitWSReady(ctx, wsTimeout) {
		return nil, &MuseGenerationError{Msg: "muse.ai WebSocket 未就绪，无法执行审批操作"}
	}

	if decideAll {
		pending, err := s.ListPendingApprovalsOnCurrentPage(ctx, wsTimeout)
		if err != nil {
			return nil, err
		}
		decided := make([]map[string]any, 0)
		errs := make([]map[string]any, 0)
		for _, item := range pending {
			itemID := strVal(item["approval_id"])
			if itemID == "" {
				continue
			}
			var revPtr *int
			if v, ok := anyToInt(item["message_revision"]); ok {
				revPtr = &v
			}
			_, err := s.DecideApprovalOnCurrentPage(ctx, itemID, dec, revPtr, wsTimeout)
			if err != nil {
				errs = append(errs, map[string]any{
					"approval_id":  itemID,
					"display_name": strVal(item["display_name"]),
					"error":        err.Error(),
				})
				continue
			}
			decided = append(decided, map[string]any{
				"approval_id":      itemID,
				"display_name":     strVal(item["display_name"]),
				"rich_explanation": strVal(item["rich_explanation"]),
				"decision":         dec,
			})
		}
		return map[string]any{
			"ok":       len(errs) == 0,
			"decision": dec,
			"count":    len(decided),
			"decided":  decided,
			"errors":   errs,
		}, nil
	}

	rev := expectedMessageRevision
	var matched map[string]any
	if rev == nil {
		if pending, err := s.ListPendingApprovalsOnCurrentPage(ctx, minDuration(10*time.Second, timeout)); err == nil {
			for _, item := range pending {
				if strVal(item["approval_id"]) == aid {
					matched = item
					if v, ok := anyToInt(item["message_revision"]); ok {
						rev = &v
					}
					break
				}
			}
		}
	}
	res, err := s.DecideApprovalOnCurrentPage(ctx, aid, dec, rev, timeout)
	if err != nil {
		return nil, err
	}
	resApp, _ := res["approval"].(map[string]any)
	dispName := strVal(matched["display_name"])
	if dispName == "" {
		dispName = strVal(resApp["display_name"])
	}
	richExp := strVal(matched["rich_explanation"])
	if richExp == "" {
		richExp = strVal(resApp["rich_explanation"])
	}
	return map[string]any{
		"ok":       true,
		"decision": dec,
		"count":    1,
		"decided": []map[string]any{{
			"approval_id":      aid,
			"display_name":     dispName,
			"rich_explanation": richExp,
			"decision":         dec,
		}},
		"errors":   []map[string]any{},
		"approval": res["approval"],
	}, nil
}

func (s *WorkerSession) RenameThreadOnCurrentPage(ctx context.Context, threadID, title string, timeout time.Duration) (map[string]any, error) {
	tid := strings.TrimSpace(threadID)
	newTitle := strings.TrimSpace(title)
	if tid == "" || tid == "new" {
		return nil, &ValidationError{Msg: "thread_id 不能为空"}
	}
	if newTitle == "" {
		return nil, &ValidationError{Msg: "title 不能为空"}
	}
	if s.Page == nil {
		return nil, &MuseGenerationError{Msg: "页面未就绪"}
	}
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	tidJSON, _ := json.Marshal(tid)
	titleJSON, _ := json.Marshal(newTitle)

	js := fmt.Sprintf(`(async function(){
		var tid = %s;
		var newTitle = %s;
		%s
		if (!rpc) {
			return JSON.stringify({ok: false, error: 'HatchRpc context not found in page'});
		}
		try {
			if (!rpc.isReady && typeof rpc.ensureLiveConnection === 'function') {
				await rpc.ensureLiveConnection();
			}
			var res = await rpc.sendRequest('session.rename', {session_id: tid, title: newTitle});
			if (!res || res.updated !== true) {
				return JSON.stringify({ok: false, error: 'session.rename did not confirm updated=true', raw: res || null});
			}
			return JSON.stringify({ok: true, thread_id: tid, title: res.title || newTitle, updated: true});
		} catch (e) {
			return JSON.stringify({ok: false, error: (e && e.message) ? String(e.message) : String(e)});
		}
	})()`, string(tidJSON), string(titleJSON), findHatchRPCJS)

	raw, err := s.Page.JS(ctx, js, true, timeout)
	if err != nil {
		return nil, &MuseGenerationError{Msg: fmt.Sprintf("重命名会话失败: %v", err)}
	}
	data := parseRPCResponse(raw)
	if ok, _ := data["ok"].(bool); !ok {
		msg := strVal(data["error"])
		if msg == "" {
			msg = "重命名会话失败"
		}
		return nil, &MuseGenerationError{Msg: msg}
	}
	resTitle := strVal(data["title"])
	if resTitle == "" {
		resTitle = newTitle
	}
	updated := true
	if u, ok := data["updated"].(bool); ok {
		updated = u
	}
	return map[string]any{
		"ok":        true,
		"thread_id": tid,
		"title":     resTitle,
		"updated":   updated,
	}, nil
}

func (s *WorkerSession) RenameThread(ctx context.Context, cookies map[string]string, threadID, title string, expires map[string]int64, timeout time.Duration, accountID string) (map[string]any, error) {
	tid := strings.TrimSpace(threadID)
	newTitle := strings.TrimSpace(title)
	if tid == "" || tid == "new" {
		return nil, &ValidationError{Msg: "thread_id 不能为空"}
	}
	if newTitle == "" {
		return nil, &ValidationError{Msg: "title 不能为空"}
	}
	timeout = normalizeRPCTimeout(timeout)
	if _, err := s.EnsurePage(ctx, cookies, expires, accountID); err != nil {
		return nil, err
	}
	if !s.WaitWSReady(ctx, minDuration(15*time.Second, timeout)) {
		return nil, &MuseGenerationError{Msg: "muse.ai WebSocket 未就绪，无法重命名会话"}
	}
	return s.RenameThreadOnCurrentPage(ctx, tid, newTitle, timeout)
}

func anyToInt(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case float64:
		return int(x), true
	default:
		return 0, false
	}
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

// SessionSummary represents a Muse.ai thread entry returned by HatchRpc sessions.list.
type SessionSummary struct {
	SessionID   string `json:"session_id"`
	Title       string `json:"title"`
	Status      string `json:"status"`
	Snippet     string `json:"snippet"`
	UnreadCount int    `json:"unread_count"`
	UpdatedAtMs int64  `json:"updated_at_ms"`
	CreatedAtMs int64  `json:"created_at_ms"`
	Archived    bool   `json:"archived"`
}

// ChatWidget represents an interactive Hatch widget attached to a Muse.ai chat message
// (referenced inside display_text via [[hatch_widget:<widget_id>]]).
type ChatWidget struct {
	WidgetID     string   `json:"widget_id"`
	Kind         string   `json:"kind"`
	Options      []string `json:"options,omitempty"`
	ButtonStyle  string   `json:"button_style,omitempty"`
	DisplayText  string   `json:"display_text,omitempty"`
	FallbackText string   `json:"fallback_text,omitempty"`
}

// ChatHistoryEvent represents a message entry returned by HatchRpc chat.history.
type ChatHistoryEvent struct {
	EventName            string       `json:"event_name"`
	MessageID            string       `json:"message_id"`
	DisplayText          string       `json:"display_text"`
	DisplayTextReady     bool         `json:"display_text_ready"`
	DisplayTextUpdatedMs int64        `json:"display_text_updated_at_ms"`
	ChatID               string       `json:"chat_id"`
	OriginatingChannel   string       `json:"originating_channel"`
	Widgets              []ChatWidget `json:"widgets,omitempty"`
}

var (
	hatchWidgetTokenRe  = regexp.MustCompile(`\[\[hatch_widget:([^\]\s]+)\]\]`)
	multiBlankLineRe    = regexp.MustCompile(`\n{3,}`)
)

// ResolveHatchWidgets replaces [[hatch_widget:<id>]] tokens in text using the matching
// widget's fallback_text (or formatted options / display_text) and strips any unresolved
// tokens so raw internal widget markers never leak to downstream consumers.
func ResolveHatchWidgets(text string, widgets []ChatWidget) string {
	if !strings.Contains(text, "[[hatch_widget:") {
		return text
	}
	byID := make(map[string]ChatWidget, len(widgets))
	for _, w := range widgets {
		id := strings.TrimSpace(w.WidgetID)
		if id != "" {
			byID[id] = w
		}
	}
	resolved := hatchWidgetTokenRe.ReplaceAllStringFunc(text, func(match string) string {
		sub := hatchWidgetTokenRe.FindStringSubmatch(match)
		if len(sub) < 2 {
			return ""
		}
		w, ok := byID[strings.TrimSpace(sub[1])]
		if !ok {
			return ""
		}
		if fb := strings.TrimSpace(w.FallbackText); fb != "" {
			return fb
		}
		if len(w.Options) > 0 {
			lines := make([]string, 0, len(w.Options))
			for _, opt := range w.Options {
				opt = strings.TrimSpace(opt)
				if opt != "" {
					lines = append(lines, "- "+opt)
				}
			}
			if len(lines) > 0 {
				return strings.Join(lines, "\n")
			}
		}
		return strings.TrimSpace(w.DisplayText)
	})
	resolved = multiBlankLineRe.ReplaceAllString(resolved, "\n\n")
	return strings.TrimSpace(resolved)
}

// ListSessionsOnCurrentPage queries HatchRpc sessions.list on the already-open page.
func (s *WorkerSession) ListSessionsOnCurrentPage(ctx context.Context, limit int, timeout time.Duration) ([]SessionSummary, error) {
	if s.Page == nil {
		return nil, &MuseGenerationError{Msg: "页面未就绪"}
	}
	if limit <= 0 {
		limit = 25
	}
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	js := fmt.Sprintf(`(async function(){
		%s
		if (!rpc) {
			return JSON.stringify({ok: false, error: 'HatchRpc context not found in page'});
		}
		try {
			if (!rpc.isReady && typeof rpc.ensureLiveConnection === 'function') {
				await rpc.ensureLiveConnection();
			}
			var res = await rpc.sendRequest('sessions.list', {limit: %d});
			var raw = (res && Array.isArray(res.sessions)) ? res.sessions : [];
			var out = raw.map(function(it){
				return {
					session_id: String((it && it.session_id) || ''),
					title: String((it && it.title) || ''),
					status: String((it && it.status) || ''),
					snippet: String((it && it.snippet) || ''),
					unread_count: Number((it && it.unread_count) || 0),
					updated_at_ms: Number((it && it.updated_at_ms) || 0),
					created_at_ms: Number((it && it.created_at_ms) || 0),
					archived: Boolean(it && it.archived)
				};
			});
			return JSON.stringify({ok: true, sessions: out});
		} catch (e) {
			return JSON.stringify({ok: false, error: (e && e.message) ? String(e.message) : String(e)});
		}
	})()`, findHatchRPCJS, limit)

	raw, err := s.Page.JS(ctx, js, true, timeout)
	if err != nil {
		return nil, &MuseGenerationError{Msg: fmt.Sprintf("获取会话列表失败: %v", err)}
	}
	rawStr, _ := raw.(string)
	if rawStr == "" {
		return nil, &MuseGenerationError{Msg: "获取会话列表返回空结果"}
	}
	var resp struct {
		OK       bool             `json:"ok"`
		Error    string           `json:"error"`
		Sessions []SessionSummary `json:"sessions"`
	}
	if err := json.Unmarshal([]byte(rawStr), &resp); err != nil {
		return nil, &MuseGenerationError{Msg: fmt.Sprintf("解析会话列表失败: %v", err)}
	}
	if !resp.OK {
		msg := resp.Error
		if msg == "" {
			msg = "获取会话列表失败"
		}
		return nil, &MuseGenerationError{Msg: msg}
	}
	return resp.Sessions, nil
}

// GetChatHistoryOnCurrentPage queries HatchRpc chat.history for a specific session on the already-open page.
func (s *WorkerSession) GetChatHistoryOnCurrentPage(ctx context.Context, sessionID string, limit int, timeout time.Duration) ([]ChatHistoryEvent, error) {
	tid := strings.TrimSpace(sessionID)
	if tid == "" {
		return nil, &ValidationError{Msg: "session_id 不能为空"}
	}
	if s.Page == nil {
		return nil, &MuseGenerationError{Msg: "页面未就绪"}
	}
	if limit <= 0 {
		limit = 5
	}
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	tidJSON, _ := json.Marshal(tid)
	js := fmt.Sprintf(`(async function(){
		var tid = %s;
		%s
		if (!rpc) {
			return JSON.stringify({ok: false, error: 'HatchRpc context not found in page'});
		}
		try {
			if (!rpc.isReady && typeof rpc.ensureLiveConnection === 'function') {
				await rpc.ensureLiveConnection();
			}
			var res = await rpc.sendRequest('chat.history', {session_id: tid, limit: %d});
			var raw = (res && Array.isArray(res.chat_events)) ? res.chat_events : [];
			var out = raw.map(function(ev){
				var cc = (ev && ev.chat_context && typeof ev.chat_context === 'object') ? ev.chat_context : {};
				var rawWidgets = (ev && ev.payload && Array.isArray(ev.payload.widgets))
					? ev.payload.widgets
					: ((ev && Array.isArray(ev.widgets)) ? ev.widgets : []);
				var widgets = rawWidgets.map(function(w){
					var wd = (w && w.data && typeof w.data === 'object') ? w.data : {};
					var rawOpts = Array.isArray(wd.options) ? wd.options : [];
					var opts = rawOpts.map(function(o){
						if (typeof o === 'string') return o;
						if (o && typeof o === 'object') return String(o.label || o.text || o.title || o.value || '');
						return '';
					}).filter(Boolean);
					return {
						widget_id: String((w && w.widget_id) || ''),
						kind: String((w && w.kind) || ''),
						options: opts,
						button_style: String(wd.button_style || ''),
						display_text: String((w && w.display_text) || ''),
						fallback_text: String((w && w.fallback_text) || '')
					};
				}).filter(function(w){ return w.widget_id || w.options.length > 0 || w.fallback_text || w.display_text; });
				return {
					event_name: String((ev && ev.event_name) || ''),
					message_id: String((ev && ev.message_id) || ''),
					display_text: String((ev && ev.display_text) || ''),
					display_text_ready: Boolean(ev && ev.display_text_ready),
					display_text_updated_at_ms: Number((ev && ev.display_text_updated_at_ms) || 0),
					chat_id: String(cc.chat_id || tid),
					originating_channel: String(cc.originating_channel || ''),
					widgets: widgets
				};
			});
			return JSON.stringify({ok: true, chat_events: out});
		} catch (e) {
			return JSON.stringify({ok: false, error: (e && e.message) ? String(e.message) : String(e)});
		}
	})()`, string(tidJSON), findHatchRPCJS, limit)

	raw, err := s.Page.JS(ctx, js, true, timeout)
	if err != nil {
		return nil, &MuseGenerationError{Msg: fmt.Sprintf("获取会话历史失败 (%s): %v", tid, err)}
	}
	rawStr, _ := raw.(string)
	if rawStr == "" {
		return nil, &MuseGenerationError{Msg: fmt.Sprintf("获取会话历史返回空结果 (%s)", tid)}
	}
	var resp struct {
		OK         bool               `json:"ok"`
		Error      string             `json:"error"`
		ChatEvents []ChatHistoryEvent `json:"chat_events"`
	}
	if err := json.Unmarshal([]byte(rawStr), &resp); err != nil {
		return nil, &MuseGenerationError{Msg: fmt.Sprintf("解析会话历史失败 (%s): %v", tid, err)}
	}
	if !resp.OK {
		msg := resp.Error
		if msg == "" {
			msg = fmt.Sprintf("获取会话历史失败 (%s)", tid)
		}
		return nil, &MuseGenerationError{Msg: msg}
	}
	return resp.ChatEvents, nil
}

