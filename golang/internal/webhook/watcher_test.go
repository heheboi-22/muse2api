package webhook

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"muse2api/internal/config"
	"muse2api/internal/engine"
	"muse2api/internal/store"
)

type fakePoller struct {
	mu        sync.Mutex
	sessions  []engine.SessionSummary
	history   map[string][]engine.ChatHistoryEvent
	approvals []map[string]any
	closed    atomic.Bool
}

func (f *fakePoller) EnsureConnected(ctx context.Context) error { return nil }

func (f *fakePoller) ListSessions(ctx context.Context, limit int) ([]engine.SessionSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]engine.SessionSummary, len(f.sessions))
	copy(out, f.sessions)
	return out, nil
}

func (f *fakePoller) GetChatHistory(ctx context.Context, sessionID string, limit int) ([]engine.ChatHistoryEvent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	evs := f.history[sessionID]
	out := make([]engine.ChatHistoryEvent, len(evs))
	copy(out, evs)
	return out, nil
}

func (f *fakePoller) ListPendingApprovals(ctx context.Context) ([]map[string]any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]map[string]any, len(f.approvals))
	copy(out, f.approvals)
	return out, nil
}

func (f *fakePoller) Close() {
	f.closed.Store(true)
}

func TestValidateAndNormalize(t *testing.T) {
	// Enabled without URL must fail.
	if _, err := ValidateAndNormalize(Config{Enabled: true, URL: ""}, "", false); err == nil {
		t.Fatal("expected error when enabled with empty URL")
	}
	// Invalid scheme must fail.
	if _, err := ValidateAndNormalize(Config{Enabled: true, URL: "ftp://example.com/hook"}, "", false); err == nil {
		t.Fatal("expected error for ftp:// URL")
	}
	// Preserve existing secret when secret omitted & clearSecret=false; clamp poll interval.
	cfg, err := ValidateAndNormalize(Config{
		Enabled:         true,
		URL:             "https://example.com/webhook/muse",
		Secret:          "",
		PollIntervalSec: 1,
	}, "existing-sec", false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Secret != "existing-sec" {
		t.Fatalf("expected secret preserved, got %q", cfg.Secret)
	}
	if cfg.PollIntervalSec != MinPollIntervalSec {
		t.Fatalf("expected poll interval clamped to %d, got %d", MinPollIntervalSec, cfg.PollIntervalSec)
	}
	if !cfg.HasEvent(EventMessageCreated) || !cfg.HasEvent(EventApprovalRequested) {
		t.Fatalf("expected default events, got %v", cfg.Events)
	}

	// Clear secret explicitly.
	cfg2, err := ValidateAndNormalize(Config{
		Enabled:         false,
		URL:             "https://example.com/webhook/muse",
		PollIntervalSec: 999,
	}, "existing-sec", true)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg2.Secret != "" {
		t.Fatalf("expected secret cleared, got %q", cfg2.Secret)
	}
	if cfg2.PollIntervalSec != MaxPollIntervalSec {
		t.Fatalf("expected poll interval clamped to %d, got %d", MaxPollIntervalSec, cfg2.PollIntervalSec)
	}
}

func TestDispatcherRetryAndHeaders(t *testing.T) {
	var attempts atomic.Int32
	var gotSecret string
	var gotEvent string
	var gotPayload Payload

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		gotSecret = r.Header.Get("X-Webhook-Secret")
		gotEvent = r.Header.Get("X-Muse2API-Event")
		_ = json.NewDecoder(r.Body).Decode(&gotPayload)
		if n < 3 {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("upstream down"))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	d := &Dispatcher{
		Client:   srv.Client(),
		Backoffs: []time.Duration{5 * time.Millisecond, 5 * time.Millisecond},
	}
	res := d.SendWithRetry(context.Background(), srv.URL, "top-secret-123", Payload{
		Event:        EventMessageCreated,
		AccountID:    "acc1",
		AccountLabel: "main",
		ThreadID:     "t1",
		Content:      "Halo bro",
	})
	if !res.OK || res.StatusCode != 200 {
		t.Fatalf("expected success on 3rd attempt, got %+v", res)
	}
	if attempts.Load() != 3 {
		t.Fatalf("expected 3 attempts, got %d", attempts.Load())
	}
	if gotSecret != "top-secret-123" || gotEvent != EventMessageCreated || gotPayload.Content != "Halo bro" {
		t.Fatalf("unexpected headers/payload: secret=%q event=%q payload=%+v", gotSecret, gotEvent, gotPayload)
	}

	// 4xx must NOT retry.
	attempts.Store(0)
	srv400 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("bad secret"))
	}))
	defer srv400.Close()

	res401 := d.SendWithRetry(context.Background(), srv400.URL, "wrong", Payload{Event: EventWebhookTest})
	if res401.OK || res401.StatusCode != 401 {
		t.Fatalf("expected 401 failure, got %+v", res401)
	}
	if attempts.Load() != 1 {
		t.Fatalf("expected 1 attempt for 401 (no retry), got %d", attempts.Load())
	}
}

func TestWatcherBaselineDedupSuppressionAndApprovals(t *testing.T) {
	var recMu sync.Mutex
	var received []Payload
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p Payload
		if err := json.NewDecoder(r.Body).Decode(&p); err == nil {
			recMu.Lock()
			received = append(received, p)
			recMu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	nowMs := time.Now().UnixMilli()
	fp := &fakePoller{
		sessions: []engine.SessionSummary{
			{SessionID: "t1", Title: "Group A", Status: "completed", UpdatedAtMs: nowMs - 60_000},
		},
		history: map[string][]engine.ChatHistoryEvent{
			"t1": {
				{
					EventName:            "message.assistant",
					MessageID:            "msg-old",
					DisplayText:          "Old historical message",
					DisplayTextReady:     true,
					DisplayTextUpdatedMs: nowMs - 60_000,
					ChatID:               "t1",
				},
			},
		},
		approvals: []map[string]any{
			{"approval_id": "app-old", "thread_id": "t1", "display_name": "Old Approval"},
		},
	}

	disp := &Dispatcher{Client: srv.Client(), Backoffs: []time.Duration{5 * time.Millisecond}}
	sup := newSuppressTracker()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	w := newAccountWatcher(ctx, "acc1", "akukatiga", Config{
		Enabled:         true,
		URL:             srv.URL,
		Secret:          "sec",
		Events:          DefaultEvents,
		PollIntervalSec: 5,
	}, fp, disp, sup)
	w.wg.Add(1)
	go w.deliverLoop()
	defer func() {
		cancel()
		w.wg.Wait()
	}()

	// 1. Baseline poll must NOT emit historical messages or approvals.
	if err := w.pollOnce(ctx); err != nil {
		t.Fatalf("baseline poll failed: %v", err)
	}
	time.Sleep(40 * time.Millisecond)
	recMu.Lock()
	if len(received) != 0 {
		t.Fatalf("expected 0 events after baseline, got %d: %+v", len(received), received)
	}
	recMu.Unlock()

	// 2. API-originated reply on t1 must be suppressed.
	sup.MarkStart("acc1", "t1")
	fp.mu.Lock()
	fp.sessions[0].UpdatedAtMs = time.Now().UnixMilli() + 1000
	fp.history["t1"] = append(fp.history["t1"], engine.ChatHistoryEvent{
		EventName:            "message.assistant",
		MessageID:            "msg-api-1",
		DisplayText:          "Jawaban dari API chat completions",
		DisplayTextReady:     true,
		DisplayTextUpdatedMs: time.Now().UnixMilli() + 1000,
		ChatID:               "t1",
	})
	fp.mu.Unlock()

	// While in-flight, poll should defer.
	if err := w.pollOnce(ctx); err != nil {
		t.Fatalf("in-flight poll failed: %v", err)
	}
	sup.MarkEnd("acc1", "t1", "Jawaban dari API chat completions")
	// Now poll again: API reply should be suppressed.
	if err := w.pollOnce(ctx); err != nil {
		t.Fatalf("post-API poll failed: %v", err)
	}
	time.Sleep(40 * time.Millisecond)
	recMu.Lock()
	if len(received) != 0 {
		t.Fatalf("expected API reply to be suppressed, got %+v", received)
	}
	recMu.Unlock()

	// 3. Proactive/web reply on t1 + new approval must fire ONCE each.
	fp.mu.Lock()
	fp.sessions[0].UpdatedAtMs = time.Now().UnixMilli() + 5000
	fp.history["t1"] = append(fp.history["t1"], engine.ChatHistoryEvent{
		EventName:            "message.assistant",
		MessageID:            "msg-proactive-1",
		DisplayText:          "Halo bro, reminder rapat jam 3 sore!",
		DisplayTextReady:     true,
		DisplayTextUpdatedMs: time.Now().UnixMilli() + 5000,
		ChatID:               "t1",
	})
	fp.approvals = append(fp.approvals, map[string]any{
		"approval_id":  "app-new-1",
		"thread_id":    "t1",
		"display_name": "Gmail Send",
	})
	fp.mu.Unlock()

	if err := w.pollOnce(ctx); err != nil {
		t.Fatalf("proactive poll failed: %v", err)
	}
	// Poll again with same state: must NOT duplicate.
	if err := w.pollOnce(ctx); err != nil {
		t.Fatalf("second poll failed: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		recMu.Lock()
		n := len(received)
		recMu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	recMu.Lock()
	defer recMu.Unlock()
	if len(received) != 2 {
		t.Fatalf("expected 2 events (message.created + approval.requested), got %d: %+v", len(received), received)
	}
	if received[0].Event != EventMessageCreated || received[0].MessageID != "msg-proactive-1" || received[0].ThreadID != "t1" {
		t.Fatalf("unexpected first event: %+v", received[0])
	}
	if received[1].Event != EventApprovalRequested || received[1].Approval["approval_id"] != "app-new-1" {
		t.Fatalf("unexpected second event: %+v", received[1])
	}
}

func TestManagerReconcileLifecycle(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Load()
	cfg.BaseDir = dir
	_ = cfg.EnsureDirs()
	st := store.New(cfg)

	acc := st.AddAccount(map[string]string{"hatch_sess": "tok123"}, "tester", nil)
	aid := acc["id"].(string)

	mgr := NewManager(st, nil, NewDispatcher())
	var created []*fakePoller
	var mu sync.Mutex
	mgr.SetPollerFactory(func(accountID string) Poller {
		fp := &fakePoller{}
		mu.Lock()
		created = append(created, fp)
		mu.Unlock()
		return fp
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mgr.Start(ctx)

	// Initially disabled -> 0 watchers.
	if stList := mgr.Statuses(); len(stList) != 1 || stList[0].Running {
		t.Fatalf("expected 1 non-running account status, got %+v", stList)
	}

	// Enable webhook -> watcher starts.
	whCfg := Config{Enabled: true, URL: "http://127.0.0.1:9/hook", Events: DefaultEvents, PollIntervalSec: 5}
	st.UpdateAccount(aid, map[string]any{"webhook": whCfg.ToMap()})
	mgr.Reconcile()

	stList := mgr.Statuses()
	if len(stList) != 1 || !stList[0].Running {
		t.Fatalf("expected running watcher after enabling, got %+v", stList)
	}

	// Disable webhook -> watcher stops and poller closes.
	whCfg.Enabled = false
	st.UpdateAccount(aid, map[string]any{"webhook": whCfg.ToMap()})
	mgr.Reconcile()

	stList = mgr.Statuses()
	if len(stList) != 1 || stList[0].Running {
		t.Fatalf("expected stopped watcher after disabling, got %+v", stList)
	}
	mu.Lock()
	if len(created) != 1 || !created[0].closed.Load() {
		t.Fatalf("expected poller to be closed after disable")
	}
	mu.Unlock()
}

func TestSuppressTrackerSkipNext(t *testing.T) {
	tr := newSuppressTracker()
	tr.MarkStart("acc1", "t1")
	tr.MarkEndSkip("acc1", "t1", "DOM formatted text")

	// Even if chat.history display_text differs completely from DOM text, the one-shot skip token suppresses it.
	if tr.ShouldSuppressMessage("acc1", "t1", "completely different history markdown") {
		t.Fatalf("expected text check alone to miss")
	}
	if !tr.ConsumeSkipNext("acc1", "t1") {
		t.Fatalf("expected first ConsumeSkipNext to return true")
	}
	// A subsequent proactive message on the same thread must NOT be suppressed.
	if tr.ConsumeSkipNext("acc1", "t1") {
		t.Fatalf("expected second ConsumeSkipNext to return false")
	}
}

func TestWatcherResolvesHatchWidgets(t *testing.T) {
	nowMs := time.Now().UnixMilli()
	var gotMu sync.Mutex
	var got Payload
	gotCh := make(chan struct{}, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p Payload
		if err := json.NewDecoder(r.Body).Decode(&p); err == nil {
			gotMu.Lock()
			got = p
			gotMu.Unlock()
			select {
			case gotCh <- struct{}{}:
			default:
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	fp := &fakePoller{
		sessions: []engine.SessionSummary{
			{SessionID: "t1", Title: "Test", Status: "completed", UpdatedAtMs: nowMs + 10_000},
		},
		history: map[string][]engine.ChatHistoryEvent{
			"t1": {
				{
					EventName:            "message.assistant",
					MessageID:            "m-widget-1",
					DisplayText:          "Kuterapkan?\n\n[[hatch_widget:widget-abc]]",
					DisplayTextReady:     true,
					DisplayTextUpdatedMs: nowMs + 10_000,
					ChatID:               "t1",
					Widgets: []engine.ChatWidget{
						{
							WidgetID:     "widget-abc",
							Kind:         "option",
							Options:      []string{"Ya, terapkan", "Jangan ubah"},
							FallbackText: "- Ya, terapkan\n- Jangan ubah",
						},
					},
				},
			},
		},
	}

	cfg := Config{Enabled: true, URL: srv.URL, Events: []string{EventMessageCreated}, PollIntervalSec: 3}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	disp := NewDispatcher()
	w := newAccountWatcher(ctx, "acc1", "label1", cfg, fp, disp, nil)
	w.baselineStartMs = nowMs
	w.sessionUpdatedAt["t1"] = nowMs - 1000
	w.wg.Add(1)
	go w.deliverLoop()
	defer func() {
		cancel()
		w.wg.Wait()
	}()

	if err := w.pollMessages(ctx); err != nil {
		t.Fatalf("pollMessages: %v", err)
	}
	select {
	case <-gotCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for webhook delivery")
	}

	gotMu.Lock()
	defer gotMu.Unlock()
	if got.Content != "Kuterapkan?\n\n- Ya, terapkan\n- Jangan ubah" {
		t.Fatalf("unexpected resolved content: %q", got.Content)
	}
	if len(got.Widgets) != 1 || len(got.Widgets[0].Options) != 2 || got.Widgets[0].Options[0] != "Ya, terapkan" {
		t.Fatalf("unexpected widgets payload: %+v", got.Widgets)
	}
}
