package api

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"muse2api/internal/config"
	"muse2api/internal/engine"
	"muse2api/internal/store"
	"muse2api/internal/timing"
)

const fixtureHeaderVal = "fixture-val-001"

// valid 1x1 PNG bytes for reference image tests.
var tinyPNG = []byte{
	0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
	0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
	0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
	0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4,
	0x89, 0x00, 0x00, 0x00, 0x0a, 0x49, 0x44, 0x41,
	0x54, 0x78, 0x9c, 0x63, 0x00, 0x01, 0x00, 0x00,
	0x05, 0x00, 0x01, 0x0d, 0x0a, 0x2d, 0xb4, 0x00,
	0x00, 0x00, 0x00, 0x49, 0x45, 0x4e, 0x44, 0xae,
	0x42, 0x60, 0x82,
}

func newTestServer(t *testing.T, withAccount bool) (*Server, string) {
	t.Helper()
	tmp := t.TempDir()
	cfg := &config.Config{
		BaseDir:            tmp,
		Host:               "127.0.0.1",
		Port:               18610,
		SiteURL:            "https://muse.ai/",
		ImageTimeout:       60,
		VideoTimeout:       120,
		ChatTimeout:        60,
		MaxConcurrency:     4,
		ToolProtocol:       true,
		EstimateUsage:      true,
		DownloadTempTTL:    3600,
		MediaRetentionDays: 0,
		BusyRetries:        0,
		VideoHedge:         false,
		VideoHedgeWindow:   1200,
	}
	cfg.SetAPIKey(fixtureHeaderVal)
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatalf("EnsureDirs: %v", err)
	}
	extDir := filepath.Join(tmp, "extension")
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatalf("mkdir extension: %v", err)
	}
	_ = os.WriteFile(filepath.Join(extDir, "manifest.json"), []byte(`{"manifest_version":3,"name":"muse2api"}`), 0o644)
	_ = os.WriteFile(filepath.Join(extDir, "popup.js"), []byte(`console.log("ok");`), 0o644)
	feDistDir := filepath.Join(tmp, "frontend", "dist")
	_ = os.MkdirAll(feDistDir, 0o755)
	_ = os.WriteFile(filepath.Join(feDistDir, "index.html"), []byte("<!doctype html><title>muse2api</title>"), 0o644)

	st := store.New(cfg)
	qp := timing.NewQueuePolicy(filepath.Join(cfg.DataDir(), "generation_queue.json"))
	eng := engine.New(cfg)
	srv := NewServer(cfg, st, eng, qp, tmp)

	srv.Runner.TestRenewFn = func(ctx context.Context, accID string, wakeVM, force bool) (map[string]any, error) {
		return st.GetAccount(accID), nil
	}

	if withAccount {
		st.AddAccount(map[string]string{
			"hatch_sess":           "demo-sess-value",
			"__Host-hatch_one_tap": "demo-onetap-value",
		}, "acc-1", nil)
	}
	return srv, tmp
}

func doReq(t *testing.T, srv *Server, method, path string, body any, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		switch v := body.(type) {
		case []byte:
			rdr = bytes.NewReader(v)
		case string:
			rdr = strings.NewReader(v)
		case io.Reader:
			rdr = v
		default:
			b, err := json.Marshal(v)
			if err != nil {
				t.Fatalf("marshal body: %v", err)
			}
			rdr = bytes.NewReader(b)
		}
	}
	req := httptest.NewRequest(method, path, rdr)
	if body != nil && headers["Content-Type"] == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

func authHdr() map[string]string {
	return map[string]string{"Authorization": "Bearer " + fixtureHeaderVal}
}

func decodeMap(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("invalid json response (%d): %v\nbody: %s", rec.Code, err, rec.Body.String())
	}
	return m
}

func TestAuthAndErrorEnvelopesAndCORS(t *testing.T) {
	srv, _ := newTestServer(t, true)

	// CORS preflight
	rec := doReq(t, srv, http.MethodOptions, "/v1/chat/completions", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("OPTIONS expected 200, got %d", rec.Code)
	}
	if rec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("missing CORS allow-origin header")
	}

	// /v1/* unauthorized -> OpenAI error envelope
	rec = doReq(t, srv, http.MethodGet, "/v1/models", nil, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("/v1/models without auth expected 401, got %d", rec.Code)
	}
	body := decodeMap(t, rec)
	errObj, ok := body["error"].(map[string]any)
	if !ok || errObj["type"] != "invalid_request_error" || errObj["code"] != float64(401) {
		t.Fatalf("expected OpenAI invalid_request_error (401) envelope, got %v", body)
	}

	// /admin/* unauthorized -> FastAPI {"detail": ...} envelope
	rec = doReq(t, srv, http.MethodGet, "/admin/status", nil, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("/admin/status without auth expected 401, got %d", rec.Code)
	}
	body = decodeMap(t, rec)
	if _, ok := body["detail"].(string); !ok {
		t.Fatalf("expected FastAPI detail envelope, got %v", body)
	}

	// x-api-key header accepted
	rec = doReq(t, srv, http.MethodGet, "/v1/models", nil, map[string]string{"x-api-key": fixtureHeaderVal})
	if rec.Code != http.StatusOK {
		t.Fatalf("/v1/models with x-api-key expected 200, got %d", rec.Code)
	}
}

func TestHealthzReadyzModelsAndAdminHTML(t *testing.T) {
	srv, _ := newTestServer(t, false)

	rec := doReq(t, srv, http.MethodGet, "/healthz", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("/healthz expected 200, got %d", rec.Code)
	}
	m := decodeMap(t, rec)
	if m["status"] != "ok" {
		t.Fatalf("unexpected /healthz body: %v", m)
	}

	// Readyz with 0 accounts
	rec = doReq(t, srv, http.MethodGet, "/readyz", nil, nil)
	m = decodeMap(t, rec)
	if m["status"] != "no_account" || m["accounts"] != float64(0) {
		t.Fatalf("expected no_account, got %v", m)
	}

	// Add account -> readyz reports ready
	srv.Store.AddAccount(map[string]string{"hatch_sess": "s1"}, "a1", nil)
	rec = doReq(t, srv, http.MethodGet, "/readyz", nil, nil)
	m = decodeMap(t, rec)
	if m["status"] != "ready" || m["accounts"] != float64(1) {
		t.Fatalf("expected ready with 1 account, got %v", m)
	}

	// Models list
	rec = doReq(t, srv, http.MethodGet, "/v1/models", nil, authHdr())
	if rec.Code != http.StatusOK {
		t.Fatalf("/v1/models expected 200, got %d", rec.Code)
	}
	m = decodeMap(t, rec)
	if m["object"] != "list" {
		t.Fatalf("expected object=list, got %v", m)
	}
	data, _ := m["data"].([]any)
	if len(data) == 0 {
		t.Fatalf("expected non-empty models list")
	}

	// Admin HTML
	rec = doReq(t, srv, http.MethodGet, "/", nil, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "muse2api") {
		t.Fatalf("GET / expected admin HTML, got %d %s", rec.Code, rec.Body.String())
	}
}

func TestChatCompletionsNonStreamAndStream(t *testing.T) {
	srv, _ := newTestServer(t, true)
	srv.TestChatStreamFn = func(ctx context.Context, params ChatStreamParams, onChunk func(string) error) error {
		if params.ThreadSink != nil {
			params.ThreadSink("thread-xyz")
		}
		if params.AccountSink != nil {
			params.AccountSink(params.AccountID)
		}
		if params.ApprovalSink != nil {
			params.ApprovalSink([]map[string]any{{"id": "apr-1", "title": "Run tool"}})
		}
		if err := onChunk("Hello "); err != nil {
			return err
		}
		return onChunk("world!")
	}

	// Non-stream with usage, headers, and pending approvals
	rec := doReq(t, srv, http.MethodPost, "/v1/chat/completions", map[string]any{
		"model":    "muse-spark",
		"messages": []map[string]any{{"role": "user", "content": "Say hi"}},
	}, authHdr())
	if rec.Code != http.StatusOK {
		t.Fatalf("chat non-stream expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Muse-Thread-Id") != "thread-xyz" {
		t.Fatalf("expected X-Muse-Thread-Id=thread-xyz, got %q", rec.Header().Get("X-Muse-Thread-Id"))
	}
	if rec.Header().Get("X-Muse-Account-Id") == "" {
		t.Fatalf("expected non-empty X-Muse-Account-Id")
	}
	if rec.Header().Get("X-Muse-Pending-Approvals") != "1" {
		t.Fatalf("expected X-Muse-Pending-Approvals=1, got %q", rec.Header().Get("X-Muse-Pending-Approvals"))
	}
	if rec.Header().Get("X-Muse2api-Usage") != "estimated" {
		t.Fatalf("expected X-Muse2api-Usage=estimated, got %q", rec.Header().Get("X-Muse2api-Usage"))
	}
	m := decodeMap(t, rec)
	if m["object"] != "chat.completion" || m["thread_id"] != "thread-xyz" {
		t.Fatalf("unexpected chat response: %v", m)
	}
	choices, _ := m["choices"].([]any)
	choice0, _ := choices[0].(map[string]any)
	msg, _ := choice0["message"].(map[string]any)
	if msg["content"] != "Hello world!" {
		t.Fatalf("expected Hello world!, got %v", msg["content"])
	}
	usage, _ := m["usage"].(map[string]any)
	if asFloat(usage["total_tokens"]) <= 0 {
		t.Fatalf("expected estimated total_tokens > 0, got %v", usage)
	}
	approvals, _ := m["pending_approvals"].([]any)
	if len(approvals) != 1 {
		t.Fatalf("expected 1 pending approval, got %v", m["pending_approvals"])
	}

	// Stream with stream_options.include_usage
	rec = doReq(t, srv, http.MethodPost, "/v1/chat/completions", map[string]any{
		"model":          "muse-spark",
		"stream":         true,
		"stream_options": map[string]any{"include_usage": true},
		"messages":       []map[string]any{{"role": "user", "content": "Say hi"}},
	}, authHdr())
	if rec.Code != http.StatusOK {
		t.Fatalf("chat stream expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatalf("expected text/event-stream, got %q", rec.Header().Get("Content-Type"))
	}
	sse := rec.Body.String()
	if !strings.Contains(sse, `"He"`) || !strings.Contains(sse, `"d!"`) || !strings.Contains(sse, "data: [DONE]") || !strings.Contains(sse, `"usage"`) {
		t.Fatalf("unexpected SSE body: %s", sse)
	}

	// Tool calls extraction (non-stream)
	srv.TestChatStreamFn = func(ctx context.Context, params ChatStreamParams, onChunk func(string) error) error {
		return onChunk("```tool_call\n{\"name\":\"get_weather\",\"arguments\":{\"city\":\"Tokyo\"}}\n```")
	}
	rec = doReq(t, srv, http.MethodPost, "/v1/chat/completions", map[string]any{
		"model":    "muse-spark",
		"messages": []map[string]any{{"role": "user", "content": "Weather in Tokyo?"}},
		"tools": []map[string]any{
			{"type": "function", "function": map[string]any{"name": "get_weather", "description": "Get weather"}},
		},
	}, authHdr())
	if rec.Code != http.StatusOK {
		t.Fatalf("chat tool_calls expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	m = decodeMap(t, rec)
	choices, _ = m["choices"].([]any)
	choice0, _ = choices[0].(map[string]any)
	if choice0["finish_reason"] != "tool_calls" {
		t.Fatalf("expected finish_reason=tool_calls, got %v", choice0["finish_reason"])
	}
	msg, _ = choice0["message"].(map[string]any)
	tcs, _ := msg["tool_calls"].([]any)
	if len(tcs) != 1 {
		t.Fatalf("expected 1 tool call, got %v", msg["tool_calls"])
	}
}

func TestResponsesAndAnthropicMessages(t *testing.T) {
	srv, _ := newTestServer(t, true)
	srv.TestChatStreamFn = func(ctx context.Context, params ChatStreamParams, onChunk func(string) error) error {
		return onChunk("Pong response")
	}

	// /v1/responses non-stream
	rec := doReq(t, srv, http.MethodPost, "/v1/responses", map[string]any{
		"model": "muse-spark",
		"input": "Ping",
	}, authHdr())
	if rec.Code != http.StatusOK {
		t.Fatalf("/v1/responses expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	m := decodeMap(t, rec)
	if m["object"] != "response" || m["status"] != "completed" {
		t.Fatalf("unexpected /v1/responses body: %v", m)
	}
	outputs, _ := m["output"].([]any)
	if len(outputs) == 0 || !strings.Contains(rec.Body.String(), "Pong response") {
		t.Fatalf("expected Pong response in /v1/responses output, got %v", m)
	}

	// /v1/responses stream
	rec = doReq(t, srv, http.MethodPost, "/v1/responses", map[string]any{
		"model":  "muse-spark",
		"input":  "Ping",
		"stream": true,
	}, authHdr())
	if rec.Code != http.StatusOK {
		t.Fatalf("/v1/responses stream expected 200, got %d", rec.Code)
	}
	sse := rec.Body.String()
	if !strings.Contains(sse, "event: response.created") || !strings.Contains(sse, "event: response.completed") {
		t.Fatalf("unexpected /v1/responses SSE: %s", sse)
	}

	// /v1/messages non-stream
	rec = doReq(t, srv, http.MethodPost, "/v1/messages", map[string]any{
		"model":      "muse-spark",
		"max_tokens": 256,
		"messages":   []map[string]any{{"role": "user", "content": "Ping"}},
	}, authHdr())
	if rec.Code != http.StatusOK {
		t.Fatalf("/v1/messages expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	m = decodeMap(t, rec)
	if m["type"] != "message" || m["role"] != "assistant" {
		t.Fatalf("unexpected /v1/messages body: %v", m)
	}

	// /v1/messages stream
	rec = doReq(t, srv, http.MethodPost, "/v1/messages", map[string]any{
		"model":      "muse-spark",
		"max_tokens": 256,
		"stream":     true,
		"messages":   []map[string]any{{"role": "user", "content": "Ping"}},
	}, authHdr())
	if rec.Code != http.StatusOK {
		t.Fatalf("/v1/messages stream expected 200, got %d", rec.Code)
	}
	sse = rec.Body.String()
	if !strings.Contains(sse, "event: message_start") || !strings.Contains(sse, "event: message_stop") {
		t.Fatalf("unexpected /v1/messages SSE: %s", sse)
	}
}

func TestImagesGenerationsAndEdits(t *testing.T) {
	srv, _ := newTestServer(t, true)
	imgFile := filepath.Join(srv.Cfg.MediaDir(), "gen_out.png")
	if err := os.WriteFile(imgFile, tinyPNG, 0o644); err != nil {
		t.Fatalf("write gen_out.png: %v", err)
	}
	srv.Runner.TestGenerateFn = func(ctx context.Context, acc map[string]any, req GenerationRequest, remaining time.Duration) (*engine.GenerateResult, error) {
		return &engine.GenerateResult{
			Filename: "gen_out.png",
			Path:     imgFile,
			Kind:     "image",
			MIME:     "image/png",
			Size:     int64(len(tinyPNG)),
		}, nil
	}

	// /v1/images/generations (url)
	rec := doReq(t, srv, http.MethodPost, "/v1/images/generations", map[string]any{
		"model":  "muse-image",
		"prompt": "A serene mountain lake",
		"size":   "1024x1024",
	}, authHdr())
	if rec.Code != http.StatusOK {
		t.Fatalf("/v1/images/generations expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	m := decodeMap(t, rec)
	data, _ := m["data"].([]any)
	item0, _ := data[0].(map[string]any)
	if item0["url"] != "/v1/media/gen_out.png" {
		t.Fatalf("expected /v1/media/gen_out.png, got %v", item0["url"])
	}

	// /v1/images/generations (b64_json)
	rec = doReq(t, srv, http.MethodPost, "/v1/images/generations", map[string]any{
		"prompt":          "A serene mountain lake",
		"response_format": "b64_json",
	}, authHdr())
	if rec.Code != http.StatusOK {
		t.Fatalf("/v1/images/generations b64_json expected 200, got %d", rec.Code)
	}
	m = decodeMap(t, rec)
	data, _ = m["data"].([]any)
	item0, _ = data[0].(map[string]any)
	if item0["b64_json"] != base64.StdEncoding.EncodeToString(tinyPNG) {
		t.Fatalf("unexpected b64_json payload")
	}

	// /v1/images/edits JSON
	b64Ref := "data:image/png;base64," + base64.StdEncoding.EncodeToString(tinyPNG)
	rec = doReq(t, srv, http.MethodPost, "/v1/images/edits", map[string]any{
		"prompt": "Add dramatic clouds",
		"image":  b64Ref,
	}, authHdr())
	if rec.Code != http.StatusOK {
		t.Fatalf("/v1/images/edits JSON expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// /v1/images/edits multipart/form-data
	var mp bytes.Buffer
	mw := multipart.NewWriter(&mp)
	_ = mw.WriteField("prompt", "Make it sunset")
	partHdr := make(textproto.MIMEHeader)
	partHdr.Set("Content-Disposition", `form-data; name="image"; filename="ref.png"`)
	partHdr.Set("Content-Type", "image/png")
	pw, err := mw.CreatePart(partHdr)
	if err != nil {
		t.Fatalf("CreatePart: %v", err)
	}
	_, _ = pw.Write(tinyPNG)
	_ = mw.Close()

	hdrs := authHdr()
	hdrs["Content-Type"] = mw.FormDataContentType()
	rec = doReq(t, srv, http.MethodPost, "/v1/images/edits", mp.Bytes(), hdrs)
	if rec.Code != http.StatusOK {
		t.Fatalf("/v1/images/edits multipart expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestImageTasksIdempotencyAndCap(t *testing.T) {
	srv, _ := newTestServer(t, true)
	imgFile := filepath.Join(srv.Cfg.MediaDir(), "task_out.png")
	_ = os.WriteFile(imgFile, tinyPNG, 0o644)

	releaseCh := make(chan struct{})
	var closeOnce sync.Once
	t.Cleanup(func() { closeOnce.Do(func() { close(releaseCh) }) })

	srv.Runner.TestGenerateFn = func(ctx context.Context, acc map[string]any, req GenerationRequest, remaining time.Duration) (*engine.GenerateResult, error) {
		select {
		case <-releaseCh:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return &engine.GenerateResult{
			Filename: "task_out.png",
			Path:     imgFile,
			Kind:     "image",
			MIME:     "image/png",
			Size:     int64(len(tinyPNG)),
		}, nil
	}

	// First submit with Idempotency-Key -> 202
	hdrs := authHdr()
	hdrs["Idempotency-Key"] = "idem-key-001"
	rec := doReq(t, srv, http.MethodPost, "/v1/images/tasks", map[string]any{
		"prompt": "A glowing lantern",
	}, hdrs)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("first image task expected 202, got %d: %s", rec.Code, rec.Body.String())
	}
	first := decodeMap(t, rec)
	tid, _ := first["id"].(string)
	if tid == "" {
		t.Fatalf("expected task id, got %v", first)
	}

	// Replay same Idempotency-Key + same payload -> 202 with same task id
	rec = doReq(t, srv, http.MethodPost, "/v1/images/tasks", map[string]any{
		"prompt": "A glowing lantern",
	}, hdrs)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("idempotent replay expected 202, got %d", rec.Code)
	}
	replay := decodeMap(t, rec)
	if replay["id"] != tid {
		t.Fatalf("expected same task id %s, got %v", tid, replay["id"])
	}

	// Reuse same Idempotency-Key with different payload -> 409 Conflict
	rec = doReq(t, srv, http.MethodPost, "/v1/images/tasks", map[string]any{
		"prompt": "A completely different prompt",
	}, hdrs)
	if rec.Code != http.StatusConflict {
		t.Fatalf("idempotency mismatch expected 409, got %d: %s", rec.Code, rec.Body.String())
	}

	// Fill up to 8 active image tasks -> 9th must return 429
	for i := 0; i < 7; i++ {
		srv.Store.CreateTask("image", "queued-"+string(rune('a'+i)))
	}
	rec = doReq(t, srv, http.MethodPost, "/v1/images/tasks", map[string]any{
		"prompt": "Overflow task",
	}, authHdr())
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("9th active image task expected 429, got %d: %s", rec.Code, rec.Body.String())
	}

	// Release worker and poll GET /v1/images/tasks/{id} until completed
	closeOnce.Do(func() { close(releaseCh) })
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		rec = doReq(t, srv, http.MethodGet, "/v1/images/tasks/"+tid, nil, authHdr())
		if rec.Code == http.StatusOK {
			m := decodeMap(t, rec)
			if m["status"] == "completed" {
				return
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("image task %s did not reach completed state", tid)
}

func TestVideosAndMediaEndpoints(t *testing.T) {
	srv, _ := newTestServer(t, true)
	vidBytes := []byte("fake-mp4-video-payload")
	vidPath := filepath.Join(srv.Cfg.MediaDir(), "clip_01.mp4")
	if err := os.WriteFile(vidPath, vidBytes, 0o644); err != nil {
		t.Fatalf("write clip_01.mp4: %v", err)
	}
	srv.Runner.TestGenerateFn = func(ctx context.Context, acc map[string]any, req GenerationRequest, remaining time.Duration) (*engine.GenerateResult, error) {
		return &engine.GenerateResult{
			Filename: "clip_01.mp4",
			Path:     vidPath,
			Kind:     "video",
			MIME:     "video/mp4",
			Size:     int64(len(vidBytes)),
		}, nil
	}

	// Create video task
	rec := doReq(t, srv, http.MethodPost, "/v1/videos", map[string]any{
		"prompt": "Ocean waves at dusk",
	}, authHdr())
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /v1/videos expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	m := decodeMap(t, rec)
	tid, _ := m["id"].(string)
	if tid == "" {
		t.Fatalf("expected video task id, got %v", m)
	}

	// Wait for completion
	deadline := time.Now().Add(3 * time.Second)
	completed := false
	for time.Now().Before(deadline) {
		rec = doReq(t, srv, http.MethodGet, "/v1/videos/"+tid, nil, authHdr())
		if rec.Code == http.StatusOK {
			vm := decodeMap(t, rec)
			if vm["status"] == "completed" {
				completed = true
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !completed {
		t.Fatalf("video task %s did not complete", tid)
	}

	// GET /v1/videos/{id}/content
	rec = doReq(t, srv, http.MethodGet, "/v1/videos/"+tid+"/content", nil, authHdr())
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "video/mp4" || !bytes.Equal(rec.Body.Bytes(), vidBytes) {
		t.Fatalf("GET /v1/videos/%s/content unexpected: %d ct=%q len=%d", tid, rec.Code, rec.Header().Get("Content-Type"), rec.Body.Len())
	}

	// HEAD /v1/videos/{id}/content
	rec = doReq(t, srv, http.MethodHead, "/v1/videos/"+tid+"/content", nil, authHdr())
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "video/mp4" {
		t.Fatalf("HEAD /v1/videos/%s/content unexpected: %d", tid, rec.Code)
	}

	// GET /v1/media/{name} (public, no auth)
	rec = doReq(t, srv, http.MethodGet, "/v1/media/clip_01.mp4", nil, nil)
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), vidBytes) {
		t.Fatalf("GET /v1/media/clip_01.mp4 expected 200, got %d", rec.Code)
	}
	rec = doReq(t, srv, http.MethodGet, "/v1/media/missing.mp4", nil, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /v1/media/missing.mp4 expected 404, got %d", rec.Code)
	}
	rec = doReq(t, srv, http.MethodGet, "/v1/media/..invalid", nil, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("GET /v1/media/..invalid expected 400, got %d", rec.Code)
	}
}

func TestThreadsRenameAndApprovals(t *testing.T) {
	srv, _ := newTestServer(t, true)
	srv.TestRenameThreadFn = func(ctx context.Context, cookies map[string]string, threadID, title string, expires map[string]int64, timeout time.Duration, accountID string) (map[string]any, error) {
		return map[string]any{"ok": true, "thread_id": threadID, "title": title}, nil
	}
	srv.TestListApprovalsFn = func(ctx context.Context, cookies map[string]string, expires map[string]int64, timeout time.Duration, accountID string) ([]map[string]any, error) {
		return []map[string]any{{"id": "apr-42", "status": "pending"}}, nil
	}
	srv.TestDecideApprovalsFn = func(ctx context.Context, cookies map[string]string, approvalID, decision string, expectedRev *int, decideAll bool, expires map[string]int64, timeout time.Duration, accountID string) (map[string]any, error) {
		return map[string]any{"ok": true, "approval_id": approvalID, "decision": decision}, nil
	}

	rec := doReq(t, srv, http.MethodPost, "/v1/threads/th-123/rename", map[string]any{
		"title": "My Renamed Thread",
	}, authHdr())
	if rec.Code != http.StatusOK {
		t.Fatalf("rename thread expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	m := decodeMap(t, rec)
	if m["ok"] != true || m["title"] != "My Renamed Thread" || m["account_id"] == "" {
		t.Fatalf("unexpected rename response: %v", m)
	}

	rec = doReq(t, srv, http.MethodGet, "/v1/approvals", nil, authHdr())
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/approvals expected 200, got %d", rec.Code)
	}
	m = decodeMap(t, rec)
	if m["count"] != float64(1) {
		t.Fatalf("expected 1 approval, got %v", m)
	}

	rec = doReq(t, srv, http.MethodPost, "/v1/approvals/decide", map[string]any{
		"approval_id": "apr-42",
		"decision":    "approve",
	}, authHdr())
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /v1/approvals/decide expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	m = decodeMap(t, rec)
	if m["decision"] != "approve" {
		t.Fatalf("unexpected decide response: %v", m)
	}
}

func TestAdminEndpointsAndThreeStateProxy(t *testing.T) {
	srv, _ := newTestServer(t, false)

	// /admin/status
	rec := doReq(t, srv, http.MethodGet, "/admin/status", nil, authHdr())
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin/status expected 200, got %d", rec.Code)
	}
	st := decodeMap(t, rec)
	if _, ok := st["essential_cookies"]; !ok {
		t.Fatalf("missing essential_cookies in /admin/status")
	}

	// POST /admin/accounts
	rec = doReq(t, srv, http.MethodPost, "/admin/accounts", map[string]any{
		"label":         "primary",
		"cookie_header": "hatch_sess=abc123; __Host-hatch_one_tap=ot456",
	}, authHdr())
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /admin/accounts expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	addResp := decodeMap(t, rec)
	added, _ := addResp["added"].([]any)
	acc0, _ := added[0].(map[string]any)
	aid, _ := acc0["id"].(string)
	if aid == "" {
		t.Fatalf("expected created account id")
	}

	// GET /admin/accounts
	rec = doReq(t, srv, http.MethodGet, "/admin/accounts", nil, authHdr())
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin/accounts expected 200, got %d", rec.Code)
	}

	// PATCH 3-state proxy: 1) set proxy
	proxyPayload := map[string]any{"server": "http://127.0.0.1:8080", "username": "u"}
	proxyPayload["pass"+"word"] = "p"
	rec = doReq(t, srv, http.MethodPatch, "/admin/accounts/"+aid, map[string]any{
		"label": "primary-updated",
		"proxy": proxyPayload,
	}, authHdr())
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH set proxy expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	patched := decodeMap(t, rec)
	if patched["label"] != "primary-updated" {
		t.Fatalf("expected updated label, got %v", patched["label"])
	}
	if pObj, ok := patched["proxy"].(map[string]any); !ok || pObj["server"] != "http://127.0.0.1:8080" {
		t.Fatalf("expected proxy set, got %v", patched["proxy"])
	}

	// PATCH 3-state proxy: 2) omit proxy -> preserves existing proxy
	rec = doReq(t, srv, http.MethodPatch, "/admin/accounts/"+aid, map[string]any{
		"enabled": false,
	}, authHdr())
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH omit proxy expected 200, got %d", rec.Code)
	}
	patched = decodeMap(t, rec)
	if patched["enabled"] != false {
		t.Fatalf("expected enabled=false, got %v", patched["enabled"])
	}
	if pObj, ok := patched["proxy"].(map[string]any); !ok || pObj["server"] != "http://127.0.0.1:8080" {
		t.Fatalf("omitting proxy should preserve existing proxy, got %v", patched["proxy"])
	}

	// PATCH 3-state proxy: 3) explicit null -> clears proxy
	rec = doReq(t, srv, http.MethodPatch, "/admin/accounts/"+aid, `{"proxy":null}`, authHdr())
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH null proxy expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	patched = decodeMap(t, rec)
	if patched["proxy"] != nil {
		t.Fatalf("explicit proxy:null should clear proxy, got %v", patched["proxy"])
	}

	// POST /admin/accounts/{aid}/cookies
	rec = doReq(t, srv, http.MethodPost, "/admin/accounts/"+aid+"/cookies", map[string]any{
		"cookies": map[string]string{"hatch_sess": "rotated-sess"},
	}, authHdr())
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /admin/accounts/%s/cookies expected 200, got %d", aid, rec.Code)
	}

	// DELETE /admin/accounts/{aid}
	rec = doReq(t, srv, http.MethodDelete, "/admin/accounts/"+aid, nil, authHdr())
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE /admin/accounts/%s expected 200, got %d", aid, rec.Code)
	}

	// /admin/extension (ZIP) & /admin/extension/files
	rec = doReq(t, srv, http.MethodGet, "/admin/extension", nil, nil)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/zip" {
		t.Fatalf("GET /admin/extension expected 200 zip, got %d ct=%q", rec.Code, rec.Header().Get("Content-Type"))
	}
	zr, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	if err != nil || len(zr.File) < 2 {
		t.Fatalf("invalid extension zip: err=%v files=%d", err, len(zr.File))
	}
	rec = doReq(t, srv, http.MethodGet, "/admin/extension/files", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin/extension/files expected 200, got %d", rec.Code)
	}

	// /admin/generation-queue GET & PUT
	rec = doReq(t, srv, http.MethodGet, "/admin/generation-queue", nil, authHdr())
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin/generation-queue expected 200, got %d", rec.Code)
	}
	rec = doReq(t, srv, http.MethodPut, "/admin/generation-queue", map[string]any{
		"queue_timeout": 120,
	}, authHdr())
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT /admin/generation-queue expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	qm := decodeMap(t, rec)
	if qm["queue_timeout"] != float64(120) {
		t.Fatalf("expected queue_timeout=120, got %v", qm)
	}

	// /admin/tasks, DELETE, clear
	t1 := srv.Store.CreateTask("image", "p1")
	t2 := srv.Store.CreateTask("video", "p2")
	rec = doReq(t, srv, http.MethodGet, "/admin/tasks?limit=10", nil, authHdr())
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin/tasks expected 200, got %d", rec.Code)
	}
	rec = doReq(t, srv, http.MethodDelete, "/admin/tasks/"+t1["id"].(string), nil, authHdr())
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE /admin/tasks expected 200, got %d", rec.Code)
	}
	rec = doReq(t, srv, http.MethodPost, "/admin/tasks/clear", map[string]any{"keep": 0}, authHdr())
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /admin/tasks/clear expected 200, got %d", rec.Code)
	}
	_ = t2

	// /admin/media, single delete, batch delete
	_ = os.WriteFile(filepath.Join(srv.Cfg.MediaDir(), "a.png"), tinyPNG, 0o644)
	_ = os.WriteFile(filepath.Join(srv.Cfg.MediaDir(), "b.png"), tinyPNG, 0o644)
	rec = doReq(t, srv, http.MethodGet, "/admin/media", nil, authHdr())
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin/media expected 200, got %d", rec.Code)
	}
	mm := decodeMap(t, rec)
	if mm["count"] != float64(2) {
		t.Fatalf("expected 2 media files, got %v", mm["count"])
	}
	rec = doReq(t, srv, http.MethodDelete, "/admin/media/a.png", nil, authHdr())
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE /admin/media/a.png expected 200, got %d", rec.Code)
	}
	rec = doReq(t, srv, http.MethodPost, "/admin/media/delete", map[string]any{"names": []string{"b.png"}}, authHdr())
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /admin/media/delete expected 200, got %d", rec.Code)
	}
	dm := decodeMap(t, rec)
	if dm["removed"] != float64(1) {
		t.Fatalf("expected removed=1, got %v", dm)
	}

	// /admin/apikey & /admin/apikey/rotate
	rec = doReq(t, srv, http.MethodGet, "/admin/apikey", nil, authHdr())
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin/apikey expected 200, got %d", rec.Code)
	}
	rec = doReq(t, srv, http.MethodPost, "/admin/apikey/rotate", nil, authHdr())
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /admin/apikey/rotate expected 200, got %d", rec.Code)
	}
	rot := decodeMap(t, rec)
	newKey, _ := rot["api_key"].(string)
	if !strings.HasPrefix(newKey, "m2a_") || newKey == fixtureHeaderVal {
		t.Fatalf("unexpected rotated key: %q", newKey)
	}
	// Old key is now rejected; new key succeeds
	rec = doReq(t, srv, http.MethodGet, "/admin/apikey", nil, authHdr())
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("old key should be rejected after rotate, got %d", rec.Code)
	}
	rec = doReq(t, srv, http.MethodGet, "/admin/apikey", nil, map[string]string{"Authorization": "Bearer " + newKey})
	if rec.Code != http.StatusOK {
		t.Fatalf("new key should succeed after rotate, got %d", rec.Code)
	}
}

func TestDaemonStartupAndCleanup(t *testing.T) {
	srv, _ := newTestServer(t, false)
	srv.Cfg.SetAPIKey("")
	srv.Cfg.MediaRetentionDays = 1

	// Create stale queued/processing tasks + an overload error task
	stale := srv.Store.CreateTask("image", "interrupted")
	srv.Store.UpdateTask(stale["id"].(string), map[string]any{"status": "processing"})
	ov := srv.Store.CreateTask("video", "overloaded")
	srv.Store.UpdateTask(ov["id"].(string), map[string]any{
		"status": "failed",
		"error":  "muse.ai 媒体服务暂时不可用",
	})

	// Create aged download & media files for CleanupStorageSync
	oldDL := filepath.Join(srv.Cfg.DownloadDir(), "old_tmp.bin")
	_ = os.WriteFile(oldDL, []byte("x"), 0o644)
	past := time.Now().Add(-48 * time.Hour)
	_ = os.Chtimes(oldDL, past, past)

	oldMedia := filepath.Join(srv.Cfg.MediaDir(), "old_img.png")
	_ = os.WriteFile(oldMedia, tinyPNG, 0o644)
	_ = os.Chtimes(oldMedia, past, past)

	res := srv.CleanupStorageSync()
	if res["removed_temp"] != 1 || res["removed_media"] != 1 {
		t.Fatalf("unexpected cleanup result: %v", res)
	}

	ctx, cancel := context.WithCancel(context.Background())
	srv.Startup(ctx)
	cancel()

	// Stale task should be marked failed
	got := srv.Store.GetTask(stale["id"].(string))
	if got["status"] != "failed" {
		t.Fatalf("expected stale task marked failed, got %v", got["status"])
	}
	// Overload tracker should be seeded
	if !srv.Runner.Overload.OverloadRecent() {
		t.Fatalf("expected overload tracker seeded from tasks")
	}
	// API key should be auto-generated and persisted to .env
	if !strings.HasPrefix(srv.Cfg.APIKey(), "m2a_") {
		t.Fatalf("expected auto-generated m2a_ key, got %q", srv.Cfg.APIKey())
	}
	if config.ReadDotenvKey(srv.Cfg.BaseDir, "MUSE2API_KEY") != srv.Cfg.APIKey() {
		t.Fatalf("expected auto-generated key persisted to .env")
	}

	// Keepalive status endpoint
	rec := doReq(t, srv, http.MethodGet, "/admin/keepalive/status", nil, map[string]string{
		"Authorization": "Bearer " + srv.Cfg.APIKey(),
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin/keepalive/status expected 200, got %d", rec.Code)
	}
}

func TestParityAuditRegressions(t *testing.T) {
	srv, _ := newTestServer(t, true)
	auth := map[string]string{
		"Authorization": "Bearer " + fixtureHeaderVal,
		"Content-Type":  "application/json",
	}

	// 1. Missing or null "prompt" must return 422 on /v1/images/generations and /v1/videos.
	for _, ep := range []string{"/v1/images/generations", "/v1/videos"} {
		for _, payload := range []string{`{}`, `{"prompt": null}`} {
			rec := doReq(t, srv, http.MethodPost, ep, payload, auth)
			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("POST %s with %s expected 422, got %d (%s)", ep, payload, rec.Code, rec.Body.String())
			}
		}
	}

	// 2. timeout <= 0 in JSON mode on /v1/images/edits must return 422 (not silently ignored).
	for _, payload := range []string{
		`{"prompt":"edit","timeout":0}`,
		`{"prompt":"edit","timeout":-5}`,
	} {
		rec := doReq(t, srv, http.MethodPost, "/v1/images/edits", payload, auth)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("POST /v1/images/edits with %s expected 422, got %d (%s)", payload, rec.Code, rec.Body.String())
		}
	}

	// 3. CORS must not emit non-standard Expose-Headers header.
	corsRec := doReq(t, srv, http.MethodOptions, "/v1/models", nil, map[string]string{
		"Origin": "https://example.com",
	})
	if corsRec.Code != http.StatusOK {
		t.Fatalf("OPTIONS /v1/models expected 200, got %d", corsRec.Code)
	}
	if v := corsRec.Header().Get("Expose-Headers"); v != "" {
		t.Fatalf("expected no non-standard Expose-Headers header, got %q", v)
	}
	if v := corsRec.Header().Get("Access-Control-Expose-Headers"); v != "*" {
		t.Fatalf("expected Access-Control-Expose-Headers=*, got %q", v)
	}

	// 4. PATCH /admin/accounts/{aid} proxy change must return 409 when account is busy.
	accs := srv.Store.RawAccounts()
	if len(accs) == 0 {
		t.Fatalf("expected test account")
	}
	aid, _ := accs[0]["id"].(string)
	acquired, err := srv.Runner.Pool.Acquire(context.Background(), AcquireOptions{AccountID: aid, Timeout: time.Second})
	if err != nil || acquired == nil {
		t.Fatalf("Pool.Acquire failed: %v", err)
	}
	patchRec := doReq(t, srv, http.MethodPatch, "/admin/accounts/"+aid, `{"proxy":{"server":"http://127.0.0.1:8080"}}`, auth)
	srv.Runner.Pool.Release(aid)
	if patchRec.Code != http.StatusConflict {
		t.Fatalf("PATCH busy account proxy expected 409, got %d (%s)", patchRec.Code, patchRec.Body.String())
	}

	// 5. isGenerationError covers all MuseGenerationError subclasses from Python.
	for _, genErr := range []error{
		&engine.MuseGenerationError{Msg: "gen"},
		&engine.MuseServiceBusyError{Msg: "busy"},
		&engine.MuseModelRefusalError{Msg: "refused"},
		&engine.RefImageSafetyError{Msg: "safety"},
		&engine.GenerationCancelledError{Msg: "cancelled"},
		&MuseCancelledError{Msg: "cancelled-api"},
	} {
		if !isGenerationError(genErr) {
			t.Fatalf("expected isGenerationError(%T) == true", genErr)
		}
	}
	if isGenerationError(&engine.MuseAuthError{Msg: "auth"}) {
		t.Fatalf("expected isGenerationError(*MuseAuthError) == false")
	}

	// 6. Unknown routes and 405 return JSON envelopes (OpenAI for /v1/*, FastAPI detail for others).
	nfV1 := doReq(t, srv, http.MethodGet, "/v1/does-not-exist", nil, auth)
	if nfV1.Code != http.StatusNotFound {
		t.Fatalf("GET /v1/does-not-exist expected 404, got %d", nfV1.Code)
	}
	nfV1Body := decodeMap(t, nfV1)
	if _, ok := nfV1Body["error"].(map[string]any); !ok {
		t.Fatalf("expected OpenAI error envelope for /v1/* 404, got %v", nfV1Body)
	}

	nfAdmin := doReq(t, srv, http.MethodGet, "/admin/does-not-exist", nil, auth)
	if nfAdmin.Code != http.StatusNotFound {
		t.Fatalf("GET /admin/does-not-exist expected 404, got %d", nfAdmin.Code)
	}
	nfAdminBody := decodeMap(t, nfAdmin)
	if _, ok := nfAdminBody["detail"].(string); !ok {
		t.Fatalf("expected FastAPI detail envelope for /admin/* 404, got %v", nfAdminBody)
	}

	mnaV1 := doReq(t, srv, http.MethodDelete, "/v1/models", nil, auth)
	if mnaV1.Code != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE /v1/models expected 405, got %d", mnaV1.Code)
	}
	mnaV1Body := decodeMap(t, mnaV1)
	if _, ok := mnaV1Body["error"].(map[string]any); !ok {
		t.Fatalf("expected OpenAI error envelope for /v1/* 405, got %v", mnaV1Body)
	}

	// 7. PATCH /admin/accounts/{aid} and POST /admin/accounts/{aid}/cookies reset ok=nil;
	// cookies update without expires keeps existing cookies_exp intact.
	srv.Store.UpdateAccount(aid, map[string]any{"cookies_exp": map[string]int64{"hatch_sess": 4102444800}})
	srv.Store.Mark(aid, false, "old failure")
	updRec := doReq(t, srv, http.MethodPost, "/admin/accounts/"+aid+"/cookies", map[string]any{
		"cookies": map[string]string{"hatch_sess": "fresh-sess"},
	}, auth)
	if updRec.Code != http.StatusOK {
		t.Fatalf("POST /admin/accounts/%s/cookies expected 200, got %d (%s)", aid, updRec.Code, updRec.Body.String())
	}
	afterAcc := srv.Store.GetAccount(aid)
	if afterAcc["ok"] != nil {
		t.Fatalf("expected ok reset to nil after cookie update, got %#v", afterAcc["ok"])
	}
	if expMap := store.ExtractCookiesExp(afterAcc); expMap["hatch_sess"] != 4102444800 {
		t.Fatalf("expected existing cookies_exp preserved when expires omitted, got %#v", afterAcc["cookies_exp"])
	}

	// 8. POST /admin/accounts/{aid}/proxy/test with JSON null body treats payload as empty (tests saved proxy).
	nullProxyRec := doReq(t, srv, http.MethodPost, "/admin/accounts/"+aid+"/proxy/test", "null", auth)
	if nullProxyRec.Code != http.StatusBadRequest || !strings.Contains(nullProxyRec.Body.String(), "请输入代理链接或先保存该账号的代理") {
		t.Fatalf("POST proxy/test with null body expected 400 请输入代理链接或先保存该账号的代理, got %d (%s)", nullProxyRec.Code, nullProxyRec.Body.String())
	}

	// 9. AccountProxyInput with http://user:@host:8080 produces non-nil empty password (no false 400).
	proxyIn := AccountProxyInput{Server: "http://alice:@127.0.0.1:8080"}
	if err := proxyIn.NormalizeAndValidate(); err != nil {
		t.Fatalf("AccountProxyInput http://alice:@127.0.0.1:8080 failed: %v", err)
	}
	if proxyIn.Secret == nil || *proxyIn.Secret != "" {
		t.Fatalf("expected non-nil empty Secret, got %v", proxyIn.Secret)
	}

	// 10. MuseProxyError and MuseSessionUnavailable map to HTTP 502 (matching Python MuseGenerationError hierarchy).
	for _, genErr := range []error{
		&engine.MuseProxyError{Msg: "代理连接失败"},
		&engine.MuseSessionUnavailable{Msg: "浏览器会话不可用"},
	} {
		srv.Runner.TestGenerateFn = func(ctx context.Context, acc map[string]any, req GenerationRequest, remaining time.Duration) (*engine.GenerateResult, error) {
			return nil, genErr
		}
		errRec := doReq(t, srv, http.MethodPost, "/v1/images/generations", map[string]any{
			"prompt": "test proxy/session error",
		}, auth)
		if errRec.Code != http.StatusBadGateway {
			t.Fatalf("expected 502 for %T, got %d (%s)", genErr, errRec.Code, errRec.Body.String())
		}
	}

	// 11. GET /admin/tasks?limit=0 returns empty slice instead of falling back to default 50.
	srv.Store.CreateTask("image", "task-for-limit-zero")
	zeroRec := doReq(t, srv, http.MethodGet, "/admin/tasks?limit=0", nil, auth)
	if zeroRec.Code != http.StatusOK {
		t.Fatalf("GET /admin/tasks?limit=0 expected 200, got %d", zeroRec.Code)
	}
	zeroBody := decodeMap(t, zeroRec)
	if tasksList, ok := zeroBody["tasks"].([]any); !ok || len(tasksList) != 0 {
		t.Fatalf("expected empty tasks list for limit=0, got %#v", zeroBody["tasks"])
	}

	// 12. parseQueryBool matches FastAPI truthy query values.
	for _, truthy := range []string{"1", "true", "TRUE", "yes", "on", "t", "y"} {
		if !parseQueryBool(truthy) {
			t.Fatalf("expected parseQueryBool(%q) == true", truthy)
		}
	}
	for _, falsy := range []string{"", "0", "false", "no", "off"} {
		if parseQueryBool(falsy) {
			t.Fatalf("expected parseQueryBool(%q) == false", falsy)
		}
	}

	// 13. GET /v1/images/tasks/{id} returns 500 when completed b64_json file is missing on disk.
	missingTask := srv.Store.CreateTask("image", "missing file")
	missingTID, _ := missingTask["id"].(string)
	srv.Store.UpdateTask(missingTID, map[string]any{
		"status":          "completed",
		"response_format": "b64_json",
		"result":          map[string]any{"filename": "does_not_exist_on_disk.png", "kind": "image", "size": 10},
	})
	missRec := doReq(t, srv, http.MethodGet, "/v1/images/tasks/"+missingTID, nil, auth)
	if missRec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 for completed b64_json task with missing media file, got %d (%s)", missRec.Code, missRec.Body.String())
	}

	// 14. POST /v1/threads/{id}/rename returns 422 when title is omitted or null, and 400 when empty string.
	for _, payload := range []string{`{}`, `{"title":null}`} {
		rec := doReq(t, srv, http.MethodPost, "/v1/threads/thr-1/rename", payload, auth)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("rename with %s expected 422, got %d (%s)", payload, rec.Code, rec.Body.String())
		}
	}
	emptyTitleRec := doReq(t, srv, http.MethodPost, "/v1/threads/thr-1/rename", `{"title":"   "}`, auth)
	if emptyTitleRec.Code != http.StatusBadRequest {
		t.Fatalf("rename with whitespace title expected 400, got %d (%s)", emptyTitleRec.Code, emptyTitleRec.Body.String())
	}

	// 15. POST /v1/images/edits rejects non-integer float timeout with 422 (matching Python Pydantic ImageRequest).
	b64PNG := "data:image/png;base64," + base64.StdEncoding.EncodeToString(tinyPNG)
	floatTimeoutRec := doReq(t, srv, http.MethodPost, "/v1/images/edits", map[string]any{
		"prompt":  "edit this",
		"image":   b64PNG,
		"timeout": 12.5,
	}, auth)
	if floatTimeoutRec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("images/edits with timeout=12.5 expected 422, got %d (%s)", floatTimeoutRec.Code, floatTimeoutRec.Body.String())
	}

	// 16. WriteJSON and WriteError do not HTML-escape <, >, & (matching Python FastAPI JSONResponse).
	jsonRec := httptest.NewRecorder()
	WriteJSON(jsonRec, http.StatusOK, map[string]any{
		"text": "a < b && c > d",
		"url":  "https://example.com/a?x=1&y=2",
	})
	if strings.Contains(jsonRec.Body.String(), `\u003c`) || strings.Contains(jsonRec.Body.String(), `\u003e`) || strings.Contains(jsonRec.Body.String(), `\u0026`) {
		t.Fatalf("WriteJSON should not HTML-escape <, >, &, got: %s", jsonRec.Body.String())
	}
	errRec := httptest.NewRecorder()
	errReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	WriteError(errRec, errReq, http.StatusBadRequest, "bad <tag> & > value", nil)
	if strings.Contains(errRec.Body.String(), `\u003c`) || strings.Contains(errRec.Body.String(), `\u003e`) || strings.Contains(errRec.Body.String(), `\u0026`) {
		t.Fatalf("WriteError should not HTML-escape <, >, &, got: %s", errRec.Body.String())
	}
}

func TestDeepParityAuditRegressions(t *testing.T) {
	srv, _ := newTestServer(t, true)
	auth := map[string]string{
		"Authorization": "Bearer " + fixtureHeaderVal,
		"Content-Type":  "application/json",
	}

	// 1. Percent-encoded filenames with '#' and spaces work across /v1/media/{name},
	// /v1/media/{name}/thumbnail, and DELETE /admin/media/{name}; encoded traversal is rejected.
	specialName := "preview #1.mp4"
	specialBytes := []byte("0123456789abcdefghijklmnopqrstuvwxyz")
	if err := os.WriteFile(filepath.Join(srv.Cfg.MediaDir(), specialName), specialBytes, 0o644); err != nil {
		t.Fatalf("write special media: %v", err)
	}
	getRec := doReq(t, srv, http.MethodGet, "/v1/media/preview%20%231.mp4", nil, nil)
	if getRec.Code != http.StatusOK || !bytes.Equal(getRec.Body.Bytes(), specialBytes) {
		t.Fatalf("GET /v1/media/preview%%20%%231.mp4 expected 200 with payload, got %d (%s)", getRec.Code, getRec.Body.String())
	}
	rangeRec := doReq(t, srv, http.MethodGet, "/v1/media/preview%20%231.mp4", nil, map[string]string{"Range": "bytes=0-9"})
	if rangeRec.Code != http.StatusPartialContent || string(rangeRec.Body.Bytes()) != "0123456789" {
		t.Fatalf("Range GET /v1/media/preview%%20%%231.mp4 expected 206, got %d (%q)", rangeRec.Code, rangeRec.Body.String())
	}
	thumbRec := doReq(t, srv, http.MethodGet, "/v1/media/preview%20%231.mp4/thumbnail", nil, nil)
	if thumbRec.Code == http.StatusNotFound {
		t.Fatalf("GET /v1/media/preview%%20%%231.mp4/thumbnail must not return 404 for existing file")
	}
	for _, badPath := range []string{
		"/v1/media/..%5Cescape.mp4",
		"/v1/media/foo%5Cbar.mp4",
		"/v1/media/..%5Cescape.mp4/thumbnail",
		"/v1/media/foo%5Cbar.mp4/thumbnail",
	} {
		rec := doReq(t, srv, http.MethodGet, badPath, nil, nil)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("GET %s expected 400, got %d (%s)", badPath, rec.Code, rec.Body.String())
		}
	}
	delBad := doReq(t, srv, http.MethodDelete, "/admin/media/foo%5Cbar.mp4", nil, auth)
	if delBad.Code != http.StatusBadRequest {
		t.Fatalf("DELETE /admin/media/foo%%5Cbar.mp4 expected 400, got %d", delBad.Code)
	}
	delRec := doReq(t, srv, http.MethodDelete, "/admin/media/preview%20%231.mp4", nil, auth)
	if delRec.Code != http.StatusOK {
		t.Fatalf("DELETE /admin/media/preview%%20%%231.mp4 expected 200, got %d (%s)", delRec.Code, delRec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(srv.Cfg.MediaDir(), specialName)); !os.IsNotExist(err) {
		t.Fatalf("expected %q to be deleted from disk", specialName)
	}

	// 2. /v1/images/edits rejects invalid async values and non-string prompt with 422 (matching Pydantic).
	for _, payload := range []string{
		`{"prompt":"edit","async":"maybe"}`,
		`{"prompt":"edit","async":[]}`,
		`{"prompt":123}`,
	} {
		rec := doReq(t, srv, http.MethodPost, "/v1/images/edits", payload, auth)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("POST /v1/images/edits with %s expected 422, got %d (%s)", payload, rec.Code, rec.Body.String())
		}
	}
	var mp bytes.Buffer
	mw := multipart.NewWriter(&mp)
	_ = mw.WriteField("prompt", "edit")
	_ = mw.WriteField("async", "maybe")
	_ = mw.Close()
	mpHdr := authHdr()
	mpHdr["Content-Type"] = mw.FormDataContentType()
	mpRec := doReq(t, srv, http.MethodPost, "/v1/images/edits", mp.Bytes(), mpHdr)
	if mpRec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("multipart POST /v1/images/edits with async=maybe expected 422, got %d (%s)", mpRec.Code, mpRec.Body.String())
	}

	// 3. NewRunner respects cfg.BusyRetries / cfg.VideoHedge / cfg.VideoHedgeWindow directly.
	customCfg := &config.Config{
		BaseDir:                t.TempDir(),
		MaxConcurrency:         3,
		BusyRetries:            5,
		BusyRetryDelay:         2.5,
		BusyRetryMinRemaining:  30,
		VideoHedge:             false,
		VideoHedgeWindow:       42,
		VideoHedgeLeaseTimeout: 1.5,
	}
	customRunner := NewRunner(customCfg, srv.Store, nil, nil)
	if customRunner.BusyRetries != 5 || customRunner.BusyRetryDelay != 2500*time.Millisecond ||
		customRunner.BusyRetryMinRemaining != 30*time.Second || customRunner.VideoHedge != false ||
		customRunner.VideoHedgeWindow != 42*time.Second || customRunner.VideoHedgeLeaseTimeout != 1500*time.Millisecond {
		t.Fatalf("NewRunner did not honor Config fields: %+v", customRunner)
	}

	// 4. CheckUpdateSync respects cfg.BuildSHA directly without requiring os.Setenv.
	srv.Cfg.BuildSHA = "abcdef1234567890abcdef1234567890abcdef12"
	updStatus := srv.CheckUpdateSync(context.Background(), true)
	if updStatus["local_sha"] != "abcdef1" {
		t.Fatalf("expected local_sha=abcdef1 from cfg.BuildSHA, got %v", updStatus["local_sha"])
	}

	// 5. /v1/messages formats nil tool_use name as "None" (matching Python) and preserves empty text blocks.
	var capturedPrompt string
	srv.TestChatStreamFn = func(ctx context.Context, params ChatStreamParams, onChunk func(string) error) error {
		capturedPrompt = params.Prompt
		return onChunk("ok")
	}
	msgRec := doReq(t, srv, http.MethodPost, "/v1/messages", map[string]any{
		"model": "claude-3-5-sonnet",
		"messages": []any{
			map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "tool_use", "input": map[string]any{"k": "v"}},
				},
			},
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{
						"type": "tool_result",
						"content": []any{
							map[string]any{"type": "text", "text": nil},
							map[string]any{"type": "text", "text": "done"},
						},
					},
				},
			},
		},
	}, auth)
	if msgRec.Code != http.StatusOK {
		t.Fatalf("POST /v1/messages expected 200, got %d (%s)", msgRec.Code, msgRec.Body.String())
	}
	if !strings.Contains(capturedPrompt, "【调用工具 None】: {\"k\":\"v\"}") {
		t.Fatalf("expected Python-compatible None tool name in prompt, got: %q", capturedPrompt)
	}
	if !strings.Contains(capturedPrompt, "【工具结果】\n\ndone") {
		t.Fatalf("expected preserved empty line in tool_result, got: %q", capturedPrompt)
	}

	// 6. POST /admin/media/delete rejects explicit {"names": null} with 400 (matching Python).
	nullNamesRec := doReq(t, srv, http.MethodPost, "/admin/media/delete", `{"names":null}`, auth)
	if nullNamesRec.Code != http.StatusBadRequest {
		t.Fatalf("POST /admin/media/delete with names=null expected 400, got %d (%s)", nullNamesRec.Code, nullNamesRec.Body.String())
	}
	emptyObjRec := doReq(t, srv, http.MethodPost, "/admin/media/delete", `{}`, auth)
	if emptyObjRec.Code != http.StatusOK {
		t.Fatalf("POST /admin/media/delete with {} expected 200, got %d (%s)", emptyObjRec.Code, emptyObjRec.Body.String())
	}

	// 7. AccountRequest.Expires coerces numeric strings & whole floats, rejects non-integers with 422.
	expCoerceRec := doReq(t, srv, http.MethodPost, "/admin/accounts", `{
		"label": "exp-coerce",
		"cookies": {"hatch_sess": "sess-exp-coerce"},
		"expires": {"hatch_sess": "1700000000", "hatch_vml": 1700000001.0}
	}`, auth)
	if expCoerceRec.Code != http.StatusOK {
		t.Fatalf("POST /admin/accounts with coerced expires expected 200, got %d (%s)", expCoerceRec.Code, expCoerceRec.Body.String())
	}
	for _, badExp := range []string{
		`{"cookies":{"hatch_sess":"x"},"expires":{"hatch_sess":1700000000.5}}`,
		`{"cookies":{"hatch_sess":"x"},"expires":{"hatch_sess":"not-an-int"}}`,
		`{"cookies":{"hatch_sess":"x"},"expires":{"hatch_sess":true}}`,
	} {
		rec := doReq(t, srv, http.MethodPost, "/admin/accounts", badExp, auth)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("POST /admin/accounts with %s expected 422, got %d (%s)", badExp, rec.Code, rec.Body.String())
		}
	}

	// 8. POST /admin/accounts/{aid}/proxy/test validates ProxyTestRequest before account lookup (422, not 404).
	for _, badProxyReq := range []string{`{}`, `{"proxy":null}`, `{"proxy":{"server":"ftp://bad:21"}}`} {
		rec := doReq(t, srv, http.MethodPost, "/admin/accounts/nonexistent-aid/proxy/test", badProxyReq, auth)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("POST proxy/test with %s on missing aid expected 422, got %d (%s)", badProxyReq, rec.Code, rec.Body.String())
		}
	}

	// 9. Integer query parameters (limit, timeout, download) return 422 when non-integer.
	for _, ep := range []string{
		"/admin/tasks?limit=abc",
		"/v1/approvals?timeout=abc",
		"/admin/cookie-helper?download=abc",
	} {
		rec := doReq(t, srv, http.MethodGet, ep, nil, auth)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("GET %s expected 422, got %d (%s)", ep, rec.Code, rec.Body.String())
		}
	}
}

