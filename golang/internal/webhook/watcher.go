package webhook

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"

	"muse2api/internal/engine"
	"muse2api/internal/store"
)

const (
	maxSeenIDs         = 500
	deliveryQueueSize  = 64
	sessionsPollLimit  = 25
	historyPollLimit   = 5
	suppressTextTTL     = 10 * time.Minute
	suppressApprovalTTL = 10 * time.Minute
)

// Poller abstracts HatchRpc session polling so watchers can be unit-tested without Chromium.
type Poller interface {
	EnsureConnected(ctx context.Context) error
	ListSessions(ctx context.Context, limit int) ([]engine.SessionSummary, error)
	GetChatHistory(ctx context.Context, sessionID string, limit int) ([]engine.ChatHistoryEvent, error)
	ListPendingApprovals(ctx context.Context) ([]map[string]any, error)
	Close()
}

// PollerFactory creates a Poller for a given account ID.
type PollerFactory func(accountID string) Poller

type enginePoller struct {
	accountID string
	store     *store.Store
	engine    *engine.MuseEngine

	mu   sync.Mutex
	sess *engine.WorkerSession
}

func (p *enginePoller) EnsureConnected(ctx context.Context) error {
	if p.engine == nil || p.store == nil {
		return fmt.Errorf("engine or store not initialized")
	}
	acc := p.store.GetAccount(p.accountID)
	if acc == nil {
		return fmt.Errorf("account %s not found", p.accountID)
	}
	cookies := store.ExtractCookies(acc)
	if len(cookies) == 0 {
		return fmt.Errorf("account %s has no cookies", p.accountID)
	}
	expires := store.ExtractCookiesExp(acc)
	proxyCfg := store.ExtractProxy(acc)

	if err := p.engine.Start(ctx); err != nil {
		return err
	}

	p.mu.Lock()
	if p.sess == nil {
		p.sess = p.engine.NewSession(proxyCfg, true)
	}
	sess := p.sess
	p.mu.Unlock()

	if _, err := sess.EnsurePage(ctx, cookies, expires, p.accountID); err != nil {
		return err
	}
	if !sess.WaitWSReady(ctx, 15*time.Second) {
		return fmt.Errorf("muse.ai WebSocket not ready")
	}
	return nil
}

func (p *enginePoller) ListSessions(ctx context.Context, limit int) ([]engine.SessionSummary, error) {
	p.mu.Lock()
	sess := p.sess
	p.mu.Unlock()
	if sess == nil {
		return nil, fmt.Errorf("watcher session not initialized")
	}
	return sess.ListSessionsOnCurrentPage(ctx, limit, 10*time.Second)
}

func (p *enginePoller) GetChatHistory(ctx context.Context, sessionID string, limit int) ([]engine.ChatHistoryEvent, error) {
	p.mu.Lock()
	sess := p.sess
	p.mu.Unlock()
	if sess == nil {
		return nil, fmt.Errorf("watcher session not initialized")
	}
	return sess.GetChatHistoryOnCurrentPage(ctx, sessionID, limit, 10*time.Second)
}

func (p *enginePoller) ListPendingApprovals(ctx context.Context) ([]map[string]any, error) {
	p.mu.Lock()
	sess := p.sess
	p.mu.Unlock()
	if sess == nil {
		return nil, fmt.Errorf("watcher session not initialized")
	}
	return sess.ListPendingApprovalsOnCurrentPage(ctx, 10*time.Second)
}

func (p *enginePoller) Close() {
	p.mu.Lock()
	sess := p.sess
	p.sess = nil
	p.mu.Unlock()
	if sess != nil {
		sess.Close()
	}
}

// seenSet is a bounded FIFO deduplication set.
type seenSet struct {
	limit int
	items map[string]struct{}
	order []string
}

func newSeenSet(limit int) *seenSet {
	if limit <= 0 {
		limit = maxSeenIDs
	}
	return &seenSet{
		limit: limit,
		items: make(map[string]struct{}, limit),
		order: make([]string, 0, limit),
	}
}

func (s *seenSet) Has(id string) bool {
	if id == "" {
		return false
	}
	_, ok := s.items[id]
	return ok
}

func (s *seenSet) Add(id string) {
	if id == "" {
		return
	}
	if _, ok := s.items[id]; ok {
		return
	}
	if len(s.order) >= s.limit {
		oldest := s.order[0]
		s.order = s.order[1:]
		delete(s.items, oldest)
	}
	s.items[id] = struct{}{}
	s.order = append(s.order, id)
}

// suppressTracker prevents double-delivering replies that originated from /v1/chat/completions.
type suppressedText struct {
	hash      string
	norm      string
	expiresAt time.Time
}

type suppressTracker struct {
	mu           sync.Mutex
	activeTurns  map[string]int              // "accountID|threadID" -> in-flight count
	recentTexts  map[string][]suppressedText // "accountID|threadID" -> recently emitted API replies
	skipNext     map[string][]time.Time      // "accountID|threadID" -> one-shot message.created skip tokens
	seenApproval map[string]time.Time        // "accountID|approvalID" -> expiry
}

func newSuppressTracker() *suppressTracker {
	return &suppressTracker{
		activeTurns:  make(map[string]int),
		recentTexts:  make(map[string][]suppressedText),
		skipNext:     make(map[string][]time.Time),
		seenApproval: make(map[string]time.Time),
	}
}

func threadKey(accountID, threadID string) string {
	return strings.TrimSpace(accountID) + "|" + strings.TrimSpace(threadID)
}

func normalizeCompareText(s string) string {
	return strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
}

func textHash(norm string) string {
	sum := sha256.Sum256([]byte(norm))
	return hex.EncodeToString(sum[:12])
}

func (t *suppressTracker) MarkStart(accountID, threadID string) {
	if strings.TrimSpace(accountID) == "" || strings.TrimSpace(threadID) == "" {
		return
	}
	k := threadKey(accountID, threadID)
	t.mu.Lock()
	t.activeTurns[k]++
	t.mu.Unlock()
}

func (t *suppressTracker) MarkEnd(accountID, threadID, text string) {
	t.markEnd(accountID, threadID, text, false)
}

func (t *suppressTracker) MarkEndSkip(accountID, threadID, text string) {
	t.markEnd(accountID, threadID, text, true)
}

func (t *suppressTracker) markEnd(accountID, threadID, text string, addSkipToken bool) {
	if strings.TrimSpace(accountID) == "" || strings.TrimSpace(threadID) == "" {
		return
	}
	k := threadKey(accountID, threadID)
	now := time.Now()
	norm := normalizeCompareText(text)
	t.mu.Lock()
	if c := t.activeTurns[k]; c <= 1 {
		delete(t.activeTurns, k)
	} else {
		t.activeTurns[k] = c - 1
	}
	if norm != "" {
		kept := pruneSuppressedTexts(t.recentTexts[k], now)
		kept = append(kept, suppressedText{
			hash:      textHash(norm),
			norm:      norm,
			expiresAt: now.Add(suppressTextTTL),
		})
		if len(kept) > 10 {
			kept = kept[len(kept)-10:]
		}
		t.recentTexts[k] = kept
	}
	if addSkipToken {
		tokens := pruneSkipTokens(t.skipNext[k], now)
		tokens = append(tokens, now.Add(suppressTextTTL))
		if len(tokens) > 10 {
			tokens = tokens[len(tokens)-10:]
		}
		t.skipNext[k] = tokens
	}
	t.mu.Unlock()
}

func (t *suppressTracker) ConsumeSkipNext(accountID, threadID string) bool {
	if strings.TrimSpace(accountID) == "" || strings.TrimSpace(threadID) == "" {
		return false
	}
	k := threadKey(accountID, threadID)
	now := time.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	tokens := pruneSkipTokens(t.skipNext[k], now)
	if len(tokens) == 0 {
		delete(t.skipNext, k)
		return false
	}
	tokens = tokens[1:]
	if len(tokens) == 0 {
		delete(t.skipNext, k)
	} else {
		t.skipNext[k] = tokens
	}
	return true
}

func pruneSkipTokens(in []time.Time, now time.Time) []time.Time {
	if len(in) == 0 {
		return nil
	}
	out := in[:0]
	for _, exp := range in {
		if now.Before(exp) {
			out = append(out, exp)
		}
	}
	return out
}

func (t *suppressTracker) IsActive(accountID, threadID string) bool {
	if strings.TrimSpace(accountID) == "" || strings.TrimSpace(threadID) == "" {
		return false
	}
	k := threadKey(accountID, threadID)
	t.mu.Lock()
	active := t.activeTurns[k] > 0
	t.mu.Unlock()
	return active
}

func (t *suppressTracker) ShouldSuppressMessage(accountID, threadID, text string) bool {
	if strings.TrimSpace(accountID) == "" || strings.TrimSpace(threadID) == "" {
		return false
	}
	norm := normalizeCompareText(text)
	if norm == "" {
		return false
	}
	h := textHash(norm)
	k := threadKey(accountID, threadID)
	now := time.Now()

	t.mu.Lock()
	defer t.mu.Unlock()
	entries := pruneSuppressedTexts(t.recentTexts[k], now)
	if len(entries) == 0 {
		delete(t.recentTexts, k)
		return false
	}
	for i, e := range entries {
		matched := e.hash == h ||
			(len(e.norm) >= 24 && len(norm) >= 24 && (strings.HasPrefix(norm, e.norm) || strings.HasPrefix(e.norm, norm)))
		if matched {
			// Consume matched entry so a later identical message isn't stuck suppressed.
			entries = append(entries[:i], entries[i+1:]...)
			if len(entries) == 0 {
				delete(t.recentTexts, k)
			} else {
				t.recentTexts[k] = entries
			}
			return true
		}
	}
	t.recentTexts[k] = entries
	return false
}

func (t *suppressTracker) MarkApprovalSeen(accountID, approvalID string) {
	if strings.TrimSpace(accountID) == "" || strings.TrimSpace(approvalID) == "" {
		return
	}
	k := threadKey(accountID, approvalID)
	now := time.Now()
	t.mu.Lock()
	for ek, exp := range t.seenApproval {
		if now.After(exp) {
			delete(t.seenApproval, ek)
		}
	}
	t.seenApproval[k] = now.Add(suppressApprovalTTL)
	t.mu.Unlock()
}

func (t *suppressTracker) IsApprovalSeen(accountID, approvalID string) bool {
	if strings.TrimSpace(accountID) == "" || strings.TrimSpace(approvalID) == "" {
		return false
	}
	k := threadKey(accountID, approvalID)
	now := time.Now()
	t.mu.Lock()
	exp, ok := t.seenApproval[k]
	if ok && now.After(exp) {
		delete(t.seenApproval, k)
		ok = false
	}
	t.mu.Unlock()
	return ok
}

func pruneSuppressedTexts(in []suppressedText, now time.Time) []suppressedText {
	if len(in) == 0 {
		return nil
	}
	out := in[:0]
	for _, e := range in {
		if now.Before(e.expiresAt) {
			out = append(out, e)
		}
	}
	return out
}

// Manager coordinates one background watcher goroutine per webhook-enabled account.
type Manager struct {
	store      *store.Store
	engine     *engine.MuseEngine
	dispatcher *Dispatcher
	factory    PollerFactory
	suppress   *suppressTracker

	mu       sync.Mutex
	rootCtx  context.Context
	started  bool
	watchers map[string]*accountWatcher
}

// NewManager builds a webhook Manager backed by Store and MuseEngine.
func NewManager(st *store.Store, eng *engine.MuseEngine, disp *Dispatcher) *Manager {
	if disp == nil {
		disp = NewDispatcher()
	}
	m := &Manager{
		store:      st,
		engine:     eng,
		dispatcher: disp,
		suppress:   newSuppressTracker(),
		watchers:   make(map[string]*accountWatcher),
	}
	m.factory = func(accountID string) Poller {
		return &enginePoller{
			accountID: accountID,
			store:     st,
			engine:    eng,
		}
	}
	return m
}

// SetPollerFactory overrides how account pollers are created (used in unit tests).
func (m *Manager) SetPollerFactory(fn PollerFactory) {
	m.mu.Lock()
	m.factory = fn
	m.mu.Unlock()
}

// Dispatcher returns the underlying HTTP Dispatcher (used by /webhook/test).
func (m *Manager) Dispatcher() *Dispatcher {
	return m.dispatcher
}

// Start activates webhook reconciliation under ctx and stops all watchers when ctx is cancelled.
func (m *Manager) Start(ctx context.Context) {
	m.mu.Lock()
	m.rootCtx = ctx
	m.started = true
	m.mu.Unlock()

	m.Reconcile()

	go func() {
		<-ctx.Done()
		m.Close()
	}()
}

// Reconcile syncs running watchers against the current accounts in Store.
func (m *Manager) Reconcile() {
	m.mu.Lock()
	if !m.started || m.rootCtx == nil || m.rootCtx.Err() != nil {
		m.mu.Unlock()
		return
	}
	rootCtx := m.rootCtx
	factory := m.factory
	m.mu.Unlock()

	if m.store == nil {
		return
	}

	desired := make(map[string]struct {
		label string
		cfg   Config
	})
	for _, pub := range m.store.ListAccounts() {
		aid, _ := pub["id"].(string)
		if aid == "" {
			continue
		}
		acc := m.store.GetAccount(aid)
		if acc == nil {
			continue
		}
		enabled, hasEnabled := acc["enabled"].(bool)
		if hasEnabled && !enabled {
			continue
		}
		cfg := ParseConfig(acc["webhook"])
		if !cfg.Enabled || cfg.URL == "" {
			continue
		}
		label, _ := acc["label"].(string)
		if label == "" {
			label = aid
		}
		desired[aid] = struct {
			label string
			cfg   Config
		}{label: label, cfg: cfg}
	}

	var toStop []*accountWatcher

	m.mu.Lock()
	// Stop watchers for removed/disabled/changed accounts.
	for aid, w := range m.watchers {
		want, ok := desired[aid]
		if !ok {
			toStop = append(toStop, w)
			delete(m.watchers, aid)
			continue
		}
		if !w.cfg.Equal(want.cfg) || w.accountLabel != want.label {
			toStop = append(toStop, w)
			delete(m.watchers, aid)
		}
	}
	// Start watchers for newly enabled or changed accounts.
	for aid, want := range desired {
		if _, exists := m.watchers[aid]; exists {
			continue
		}
		w := newAccountWatcher(rootCtx, aid, want.label, want.cfg, factory(aid), m.dispatcher, m.suppress)
		m.watchers[aid] = w
		w.start()
	}
	m.mu.Unlock()

	for _, w := range toStop {
		w.stop()
	}
}

// Close stops all active watchers and waits for their sessions to close cleanly.
func (m *Manager) Close() {
	m.mu.Lock()
	m.started = false
	list := make([]*accountWatcher, 0, len(m.watchers))
	for aid, w := range m.watchers {
		list = append(list, w)
		delete(m.watchers, aid)
	}
	m.mu.Unlock()

	for _, w := range list {
		w.stop()
	}
}

// MarkAPITurnStart notifies the manager that /v1/chat/completions is running on (accountID, threadID).
func (m *Manager) MarkAPITurnStart(accountID, threadID string) {
	m.suppress.MarkStart(accountID, threadID)
}

// MarkAPITurnEnd records the completed API turn's emitted text so the watcher won't duplicate it.
func (m *Manager) MarkAPITurnEnd(accountID, threadID, assistantText string) {
	m.suppress.MarkEnd(accountID, threadID, assistantText)
}

// MarkAPITurnEndSkip records the completed API turn's emitted text and adds a one-shot
// skip token so the next message.created event on (accountID, threadID) is suppressed
// even if DOM formatting differs from chat.history.
func (m *Manager) MarkAPITurnEndSkip(accountID, threadID, assistantText string) {
	m.suppress.MarkEndSkip(accountID, threadID, assistantText)
}

// MarkApprovalSeen suppresses duplicate webhook delivery for an approval already returned inline via API.
func (m *Manager) MarkApprovalSeen(accountID, approvalID string) {
	m.suppress.MarkApprovalSeen(accountID, approvalID)
}

// Statuses returns the current webhook runtime status for every account in Store.
func (m *Manager) Statuses() []WatcherStatus {
	m.mu.Lock()
	runningMap := make(map[string]*accountWatcher, len(m.watchers))
	for k, v := range m.watchers {
		runningMap[k] = v
	}
	m.mu.Unlock()

	var out []WatcherStatus
	if m.store != nil {
		for _, pub := range m.store.ListAccounts() {
			aid, _ := pub["id"].(string)
			if aid == "" {
				continue
			}
			label, _ := pub["label"].(string)
			if label == "" {
				label = aid
			}
			cfg := ParseConfig(pub["webhook"])
			if w, ok := runningMap[aid]; ok {
				out = append(out, w.status())
			} else {
				out = append(out, WatcherStatus{
					AccountID:    aid,
					AccountLabel: label,
					Enabled:      cfg.Enabled,
					URL:          cfg.URL,
					Running:      false,
				})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].AccountID < out[j].AccountID
	})
	return out
}

// accountWatcher owns the poll loop and delivery queue for a single Muse.ai account.
type accountWatcher struct {
	accountID    string
	accountLabel string
	cfg          Config
	poller       Poller
	dispatcher   *Dispatcher
	suppress     *suppressTracker

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	deliverCh chan Payload

	initialized      bool
	baselineStartMs  int64
	sessionUpdatedAt map[string]int64
	seenMessages     *seenSet
	seenApprovals    *seenSet

	statusMu       sync.Mutex
	running        bool
	connected      bool
	lastPollAt     int64
	lastEventAt    int64
	lastError      string
	deliveredCount int64
	failedCount    int64
}

func newAccountWatcher(
	parentCtx context.Context,
	accountID, accountLabel string,
	cfg Config,
	poller Poller,
	dispatcher *Dispatcher,
	suppress *suppressTracker,
) *accountWatcher {
	ctx, cancel := context.WithCancel(parentCtx)
	return &accountWatcher{
		accountID:        accountID,
		accountLabel:     accountLabel,
		cfg:              cfg,
		poller:           poller,
		dispatcher:       dispatcher,
		suppress:         suppress,
		ctx:              ctx,
		cancel:           cancel,
		deliverCh:        make(chan Payload, deliveryQueueSize),
		baselineStartMs:  time.Now().UnixMilli(),
		sessionUpdatedAt: make(map[string]int64),
		seenMessages:     newSeenSet(maxSeenIDs),
		seenApprovals:    newSeenSet(maxSeenIDs),
	}
}

func (w *accountWatcher) start() {
	w.statusMu.Lock()
	w.running = true
	w.statusMu.Unlock()

	w.wg.Add(2)
	go w.deliverLoop()
	go w.pollLoop()
	log.Printf("【Webhook】已启动账号 %s (%s) 监听器 (interval=%ds, events=%v)", w.accountLabel, w.accountID, w.cfg.PollIntervalSec, w.cfg.Events)
}

func (w *accountWatcher) stop() {
	w.cancel()
	w.wg.Wait()
	if w.poller != nil {
		w.poller.Close()
	}
	w.statusMu.Lock()
	w.running = false
	w.connected = false
	w.statusMu.Unlock()
	log.Printf("【Webhook】已停止账号 %s (%s) 监听器", w.accountLabel, w.accountID)
}

func (w *accountWatcher) status() WatcherStatus {
	w.statusMu.Lock()
	defer w.statusMu.Unlock()
	return WatcherStatus{
		AccountID:      w.accountID,
		AccountLabel:   w.accountLabel,
		Enabled:        w.cfg.Enabled,
		URL:            w.cfg.URL,
		Running:        w.running,
		Connected:      w.connected,
		LastPollAt:     w.lastPollAt,
		LastEventAt:    w.lastEventAt,
		LastError:      w.lastError,
		DeliveredCount: w.deliveredCount,
		FailedCount:    w.failedCount,
	}
}

func (w *accountWatcher) deliverLoop() {
	defer w.wg.Done()
	for {
		select {
		case <-w.ctx.Done():
			return
		case payload := <-w.deliverCh:
			res := w.dispatcher.SendWithRetry(w.ctx, w.cfg.URL, w.cfg.Secret, payload)
			now := time.Now().Unix()
			w.statusMu.Lock()
			if res.OK {
				w.deliveredCount++
				w.lastEventAt = now
				w.lastError = ""
			} else {
				w.failedCount++
				w.lastError = "webhook delivery failed: " + res.Error
			}
			w.statusMu.Unlock()
			if !res.OK {
				log.Printf("【Webhook】账号 %s (%s) 推送 %s 失败: %s", w.accountLabel, w.accountID, payload.Event, res.Error)
			}
		}
	}
}

func (w *accountWatcher) enqueue(p Payload) {
	select {
	case w.deliverCh <- p:
	default:
		w.statusMu.Lock()
		w.failedCount++
		w.lastError = "webhook delivery queue full"
		w.statusMu.Unlock()
		log.Printf("【Webhook】账号 %s (%s) 推送队列已满，丢弃事件 %s", w.accountLabel, w.accountID, p.Event)
	}
}

func (w *accountWatcher) pollLoop() {
	defer w.wg.Done()
	interval := time.Duration(clampPollInterval(w.cfg.PollIntervalSec)) * time.Second
	for {
		if w.ctx.Err() != nil {
			return
		}
		if err := w.pollOnce(w.ctx); err != nil {
			if w.ctx.Err() != nil {
				return
			}
			w.statusMu.Lock()
			w.connected = false
			w.lastError = err.Error()
			w.statusMu.Unlock()
		}
		if !sleepCtx(w.ctx, interval) {
			return
		}
	}
}

// pollOnce executes a single baseline or incremental poll cycle.
func (w *accountWatcher) pollOnce(ctx context.Context) error {
	if w.poller == nil {
		return fmt.Errorf("poller not configured")
	}
	if err := w.poller.EnsureConnected(ctx); err != nil {
		return err
	}

	w.statusMu.Lock()
	w.connected = true
	w.lastPollAt = time.Now().Unix()
	w.statusMu.Unlock()

	if !w.initialized {
		return w.initBaseline(ctx)
	}

	var firstErr error
	if w.cfg.HasEvent(EventMessageCreated) {
		if err := w.pollMessages(ctx); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if w.cfg.HasEvent(EventApprovalRequested) {
		if err := w.pollApprovals(ctx); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if firstErr == nil {
		w.statusMu.Lock()
		if strings.HasPrefix(w.lastError, "poll:") {
			w.lastError = ""
		}
		w.statusMu.Unlock()
	} else {
		w.statusMu.Lock()
		w.lastError = "poll: " + firstErr.Error()
		w.statusMu.Unlock()
	}
	return firstErr
}

func (w *accountWatcher) initBaseline(ctx context.Context) error {
	w.baselineStartMs = time.Now().UnixMilli()
	if w.cfg.HasEvent(EventMessageCreated) {
		sessions, err := w.poller.ListSessions(ctx, sessionsPollLimit)
		if err != nil {
			return err
		}
		for _, s := range sessions {
			if s.SessionID != "" {
				w.sessionUpdatedAt[s.SessionID] = s.UpdatedAtMs
			}
		}
	}
	if w.cfg.HasEvent(EventApprovalRequested) {
		approvals, err := w.poller.ListPendingApprovals(ctx)
		if err != nil {
			return err
		}
		for _, app := range approvals {
			if aid, _ := app["approval_id"].(string); aid != "" {
				w.seenApprovals.Add(aid)
			}
		}
	}
	w.initialized = true
	return nil
}

func (w *accountWatcher) pollMessages(ctx context.Context) error {
	sessions, err := w.poller.ListSessions(ctx, sessionsPollLimit)
	if err != nil {
		return err
	}
	for _, s := range sessions {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if s.SessionID == "" || s.Archived {
			continue
		}
		prevMs, known := w.sessionUpdatedAt[s.SessionID]
		if known && s.UpdatedAtMs <= prevMs {
			continue
		}
		// Skip brand-new-to-map old sessions whose updated_at predates watcher startup.
		if !known && s.UpdatedAtMs > 0 && s.UpdatedAtMs < w.baselineStartMs-10_000 {
			w.sessionUpdatedAt[s.SessionID] = s.UpdatedAtMs
			continue
		}
		// Wait until assistant finishes generating before reading chat.history.
		statusLower := strings.ToLower(strings.TrimSpace(s.Status))
		if statusLower != "" && statusLower != "completed" && statusLower != "idle" {
			continue
		}
		// If an API turn is currently in-flight on this thread, defer until it completes.
		if w.suppress != nil && w.suppress.IsActive(w.accountID, s.SessionID) {
			continue
		}

		events, err := w.poller.GetChatHistory(ctx, s.SessionID, historyPollLimit)
		if err != nil {
			return err
		}
		for _, ev := range events {
			if ev.EventName != "message.assistant" {
				continue
			}
			if !ev.DisplayTextReady || strings.TrimSpace(ev.DisplayText) == "" {
				continue
			}
			if ev.MessageID == "" || w.seenMessages.Has(ev.MessageID) {
				continue
			}
			if ev.DisplayTextUpdatedMs > 0 && ev.DisplayTextUpdatedMs < w.baselineStartMs-5_000 {
				w.seenMessages.Add(ev.MessageID)
				continue
			}
			w.seenMessages.Add(ev.MessageID)
			resolvedContent := engine.ResolveHatchWidgets(ev.DisplayText, ev.Widgets)
			if w.suppress != nil {
				if w.suppress.ShouldSuppressMessage(w.accountID, s.SessionID, ev.DisplayText) ||
					(resolvedContent != ev.DisplayText && w.suppress.ShouldSuppressMessage(w.accountID, s.SessionID, resolvedContent)) {
					w.suppress.ConsumeSkipNext(w.accountID, s.SessionID)
					continue
				}
				if w.suppress.ConsumeSkipNext(w.accountID, s.SessionID) {
					continue
				}
			}
			tid := ev.ChatID
			if tid == "" {
				tid = s.SessionID
			}
			w.enqueue(Payload{
				Event:        EventMessageCreated,
				AccountID:    w.accountID,
				AccountLabel: w.accountLabel,
				ThreadID:     tid,
				ThreadTitle:  s.Title,
				MessageID:    ev.MessageID,
				Role:         "assistant",
				Content:      resolvedContent,
				Widgets:      ev.Widgets,
				Timestamp:    time.Now().Unix(),
			})
		}
		w.sessionUpdatedAt[s.SessionID] = s.UpdatedAtMs
	}
	return nil
}

func (w *accountWatcher) pollApprovals(ctx context.Context) error {
	approvals, err := w.poller.ListPendingApprovals(ctx)
	if err != nil {
		return err
	}
	for _, app := range approvals {
		aid, _ := app["approval_id"].(string)
		if aid == "" || w.seenApprovals.Has(aid) {
			continue
		}
		w.seenApprovals.Add(aid)
		if w.suppress != nil && w.suppress.IsApprovalSeen(w.accountID, aid) {
			continue
		}
		tid, _ := app["thread_id"].(string)
		w.enqueue(Payload{
			Event:        EventApprovalRequested,
			AccountID:    w.accountID,
			AccountLabel: w.accountLabel,
			ThreadID:     tid,
			Approval:     app,
			Timestamp:    time.Now().Unix(),
		})
	}
	return nil
}
