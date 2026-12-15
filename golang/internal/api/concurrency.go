package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"muse2api/internal/config"
	"muse2api/internal/engine"
	"muse2api/internal/proxy"
	"muse2api/internal/store"
	"muse2api/internal/timing"
)

// MuseCancelledError indicates a parallel hedge branch was cancelled because the other branch won.
type MuseCancelledError struct {
	Msg string
}

func (e *MuseCancelledError) Error() string { return e.Msg }

// ConcurrencyLock is a counting semaphore limiting concurrent generation/chat/RPC slots.
type ConcurrencyLock struct {
	limit       int
	sem         chan struct{}
	mu          sync.Mutex
	activeCount int
}

// NewConcurrencyLock creates a ConcurrencyLock with at least 1 slot.
func NewConcurrencyLock(limit int) *ConcurrencyLock {
	if limit < 1 {
		limit = 1
	}
	return &ConcurrencyLock{
		limit: limit,
		sem:   make(chan struct{}, limit),
	}
}

// Limit returns the maximum concurrency slots.
func (c *ConcurrencyLock) Limit() int { return c.limit }

// Acquire waits for a slot until acquired, ctx cancelled, or timeout <= 0 elapsed.
// If timeout <= 0 and ctx has no deadline, it blocks until a slot is free.
func (c *ConcurrencyLock) Acquire(ctx context.Context, timeout time.Duration) bool {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	select {
	case c.sem <- struct{}{}:
		c.mu.Lock()
		c.activeCount++
		c.mu.Unlock()
		return true
	case <-ctx.Done():
		return false
	}
}

// TryAcquire attempts to acquire a slot without blocking.
func (c *ConcurrencyLock) TryAcquire() bool {
	select {
	case c.sem <- struct{}{}:
		c.mu.Lock()
		c.activeCount++
		c.mu.Unlock()
		return true
	default:
		return false
	}
}

// Release frees one slot.
func (c *ConcurrencyLock) Release() {
	c.mu.Lock()
	if c.activeCount > 0 {
		c.activeCount--
	}
	c.mu.Unlock()
	select {
	case <-c.sem:
	default:
	}
}

// ActiveCount returns the number of currently held slots.
func (c *ConcurrencyLock) ActiveCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.activeCount
}

// Locked reports whether at least one slot is currently held.
func (c *ConcurrencyLock) Locked() bool {
	return c.ActiveCount() > 0
}

// AccountPoolManager coordinates exclusive per-account leases across concurrent workers.
type AccountPoolManager struct {
	store *store.Store
	mu    sync.Mutex
	cond  *sync.Cond
	busy  map[string]struct{}
}

// NewAccountPoolManager initializes an AccountPoolManager backed by store.
func NewAccountPoolManager(s *store.Store) *AccountPoolManager {
	m := &AccountPoolManager{
		store: s,
		busy:  make(map[string]struct{}),
	}
	m.cond = sync.NewCond(&m.mu)
	return m
}

// AcquireOptions configures AccountPoolManager.Acquire.
type AcquireOptions struct {
	AccountID   string
	PreferredID string
	Rotate      bool
	ForceRotate bool
	Timeout     time.Duration // <= 0 means wait indefinitely until ctx cancelled
	RecordUse   bool
}

// Acquire leases an idle account from the pool, waiting up to opts.Timeout.
func (m *AccountPoolManager) Acquire(ctx context.Context, opts AcquireOptions) (map[string]any, error) {
	var deadline time.Time
	hasDeadline := opts.Timeout > 0
	if hasDeadline {
		deadline = time.Now().Add(opts.Timeout)
	}

	// Wake condition waiters periodically or when ctx is cancelled.
	doneCh := make(chan struct{})
	defer close(doneCh)
	go func() {
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-doneCh:
				return
			case <-ctx.Done():
				m.mu.Lock()
				m.cond.Broadcast()
				m.mu.Unlock()
				return
			case <-ticker.C:
				m.mu.Lock()
				m.cond.Broadcast()
				m.mu.Unlock()
			}
		}
	}()

	m.mu.Lock()
	defer m.mu.Unlock()
	for {
		if ctx.Err() != nil {
			return nil, &MuseCancelledError{Msg: "等待空闲账号被取消"}
		}
		if hasDeadline && time.Now().After(deadline) {
			return nil, &engine.MuseGenerationError{Msg: "等待空闲账号超时，当前所有账号均处于繁忙中"}
		}

		if opts.AccountID != "" {
			acc := m.store.GetAccount(opts.AccountID)
			if acc == nil || !accountEnabled(acc) {
				return nil, &engine.MuseAuthError{Msg: fmt.Sprintf("指定账号 %s 不存在或已禁用", opts.AccountID)}
			}
			if _, isBusy := m.busy[opts.AccountID]; !isBusy {
				m.busy[opts.AccountID] = struct{}{}
				return acc, nil
			}
		} else {
			pref := opts.PreferredID
			if _, isBusy := m.busy[pref]; isBusy {
				pref = ""
			}
			acc := m.store.PickAccount(store.PickOptions{
				PreferredID: pref,
				Rotate:      opts.Rotate,
				ForceRotate: opts.ForceRotate,
				ExcludeIDs:  m.busy,
				RecordUse:   opts.RecordUse,
			})
			if acc != nil {
				id, _ := acc["id"].(string)
				m.busy[id] = struct{}{}
				return acc, nil
			}
		}

		if !m.hasLiveAccountLocked() {
			return nil, &engine.MuseAuthError{Msg: "没有可用账号，请先在管理页面导入 cookie"}
		}
		m.cond.Wait()
	}
}

func (m *AccountPoolManager) hasLiveAccountLocked() bool {
	for _, a := range m.store.RawAccounts() {
		if accountEnabled(a) && len(accountCookies(a)) > 0 {
			return true
		}
	}
	return false
}

// Release frees an account lease and notifies waiting callers.
func (m *AccountPoolManager) Release(accountID string) {
	if accountID == "" {
		return
	}
	m.mu.Lock()
	delete(m.busy, accountID)
	m.cond.Broadcast()
	m.mu.Unlock()
}

// IsBusy reports whether accountID is currently leased.
func (m *AccountPoolManager) IsBusy(accountID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.busy[accountID]
	return ok
}

// IdleAccountCount returns the number of enabled accounts with cookies not currently leased.
func (m *AccountPoolManager) IdleAccountCount() int {
	m.mu.Lock()
	busySnap := make(map[string]struct{}, len(m.busy))
	for k := range m.busy {
		busySnap[k] = struct{}{}
	}
	m.mu.Unlock()

	count := 0
	for _, a := range m.store.RawAccounts() {
		id, _ := a["id"].(string)
		if _, isBusy := busySnap[id]; isBusy {
			continue
		}
		if accountEnabled(a) && len(accountCookies(a)) > 0 {
			count++
		}
	}
	return count
}

// AcquireMaintenance atomically checks existence and leases an account for admin operations (404/409).
func (m *AccountPoolManager) AcquireMaintenance(aid string) (map[string]any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	acc := m.store.GetAccount(aid)
	if acc == nil {
		return nil, NewHTTPError(http.StatusNotFound, "账号不存在")
	}
	if _, isBusy := m.busy[aid]; isBusy {
		return nil, NewHTTPError(http.StatusConflict, "账号正在执行任务或检测，请稍后再试")
	}
	m.busy[aid] = struct{}{}
	return acc, nil
}

// WithLock executes fn while holding the pool mutex (matching Python's `with ACCOUNT_POOL.cond:`),
// passing an isBusy checker that inspects the busy set without re-locking.
func (m *AccountPoolManager) WithLock(fn func(isBusy func(string) bool) error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return fn(func(aid string) bool {
		_, ok := m.busy[aid]
		return ok
	})
}

// ThreadAccountCache is a bounded LRU map mapping thread_id -> account_id (max 2000 entries).
type ThreadAccountCache struct {
	mu      sync.Mutex
	maxSize int
	order   []string
	values  map[string]string
}

func NewThreadAccountCache(maxSize int) *ThreadAccountCache {
	if maxSize <= 0 {
		maxSize = 2000
	}
	return &ThreadAccountCache{
		maxSize: maxSize,
		values:  make(map[string]string),
	}
}

func (c *ThreadAccountCache) Remember(threadID, accountID string) {
	tid := strings.TrimSpace(threadID)
	aid := strings.TrimSpace(accountID)
	if tid == "" || tid == "new" || aid == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.values[tid]; exists {
		for i, k := range c.order {
			if k == tid {
				c.order = append(c.order[:i], c.order[i+1:]...)
				break
			}
		}
	}
	c.order = append(c.order, tid)
	c.values[tid] = aid
	for len(c.order) > c.maxSize {
		oldest := c.order[0]
		c.order = c.order[1:]
		delete(c.values, oldest)
	}
}

func (c *ThreadAccountCache) Get(threadID string) string {
	tid := strings.TrimSpace(threadID)
	if tid == "" || tid == "new" {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.values[tid]
}

// OverloadTracker tracks recent Muse 503 media outages to trigger parallel video hedging.
type OverloadTracker struct {
	mu           sync.Mutex
	lastOverload time.Time
	window       time.Duration
}

func NewOverloadTracker(window time.Duration) *OverloadTracker {
	if window < 0 {
		window = 0
	}
	return &OverloadTracker{window: window}
}

func (o *OverloadTracker) NoteOverload() {
	o.mu.Lock()
	o.lastOverload = time.Now()
	o.mu.Unlock()
}

func (o *OverloadTracker) OverloadRecent() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.lastOverload.IsZero() {
		return false
	}
	return time.Since(o.lastOverload) <= o.window
}

// SeedFromTasks restores recent outage state from persisted tasks after restart.
func (o *OverloadTracker) SeedFromTasks(tasks []map[string]any, nowUnix float64) bool {
	if nowUnix <= 0 {
		nowUnix = float64(time.Now().UnixNano()) / 1e9
	}
	var newest float64
	for _, task := range tasks {
		errStr, _ := task["error"].(string)
		lastErr, _ := task["last_error"].(string)
		text := errStr + " " + lastErr
		if !strings.Contains(text, "媒体服务暂时不可用") {
			continue
		}
		if upd := asFloat(task["updated_at"]); upd > newest {
			newest = upd
		}
	}
	age := nowUnix - newest
	if newest > 0 && age >= 0 && age <= o.window.Seconds() {
		ts := time.Now().Add(-time.Duration(age * float64(time.Second)))
		o.mu.Lock()
		if o.lastOverload.IsZero() || ts.After(o.lastOverload) {
			o.lastOverload = ts
		}
		o.mu.Unlock()
		return true
	}
	return false
}

// GenerationCallbacks holds optional progress/lifecycle hooks for RunGeneration.
type GenerationCallbacks struct {
	OnProgress func(int)
	OnAcquired func()
	OnAccount  func(accountID string, attempt int)
	OnQueue    func(queuedSeconds float64)
	OnError    func(errMsg string)
}

// GenerationRequest describes a single image or video generation invocation.
type GenerationRequest struct {
	Prompt          string
	Kind            string // "image" | "video"
	Timeout         time.Duration
	AccountID       string
	ReferenceImage  string
	ReferenceImages []string
	Callbacks       GenerationCallbacks
}

// Runner orchestrates concurrency slots, account leases, retries, hedging, and cookie sync.
type Runner struct {
	Cfg         *config.Config
	Store       *store.Store
	Engine      *engine.MuseEngine
	GenLock     *ConcurrencyLock
	Pool        *AccountPoolManager
	QueuePolicy *timing.QueuePolicy
	Threads     *ThreadAccountCache
	Overload    *OverloadTracker

	BusyRetries            int
	BusyRetryDelay         time.Duration
	BusyRetryMinRemaining  time.Duration
	VideoHedge             bool
	VideoHedgeWindow       time.Duration
	VideoHedgeLeaseTimeout time.Duration

	lastRenewMu    sync.Mutex
	lastHTTPRenew  map[string]float64

	// Optional test hooks (nil in production).
	TestGenerateFn func(ctx context.Context, acc map[string]any, req GenerationRequest, remaining time.Duration) (*engine.GenerateResult, error)
	TestRenewFn    func(ctx context.Context, accID string, wakeVM, force bool) (map[string]any, error)
}

// NewRunner wires a production Runner with config-backed retry and hedge settings.
func NewRunner(cfg *config.Config, st *store.Store, eng *engine.MuseEngine, qp *timing.QueuePolicy) *Runner {
	busyRetries := 3
	busyDelay := 20 * time.Second
	busyMinRem := 180 * time.Second
	videoHedge := true
	hedgeWindow := 1200 * time.Second
	hedgeLease := 5 * time.Second
	maxConc := 8
	if cfg != nil {
		busyRetries = cfg.BusyRetries
		if busyRetries < 0 {
			busyRetries = 0
		}
		busyDelay = time.Duration(cfg.BusyRetryDelay * float64(time.Second))
		if busyDelay < 0 {
			busyDelay = 0
		}
		busyMinRem = time.Duration(cfg.BusyRetryMinRemaining * float64(time.Second))
		if busyMinRem < 0 {
			busyMinRem = 0
		}
		videoHedge = cfg.VideoHedge
		hedgeWindow = time.Duration(cfg.VideoHedgeWindow * float64(time.Second))
		if hedgeWindow < 0 {
			hedgeWindow = 0
		}
		hedgeLease = time.Duration(cfg.VideoHedgeLeaseTimeout * float64(time.Second))
		if hedgeLease < 100*time.Millisecond {
			hedgeLease = 100 * time.Millisecond
		}
		if cfg.MaxConcurrency > 0 {
			maxConc = cfg.MaxConcurrency
		}
	}

	r := &Runner{
		Cfg:                    cfg,
		Store:                  st,
		Engine:                 eng,
		GenLock:                NewConcurrencyLock(maxConc),
		Pool:                   NewAccountPoolManager(st),
		QueuePolicy:            qp,
		Threads:                NewThreadAccountCache(2000),
		Overload:               NewOverloadTracker(hedgeWindow),
		BusyRetries:            busyRetries,
		BusyRetryDelay:         busyDelay,
		BusyRetryMinRemaining:  busyMinRem,
		VideoHedge:             videoHedge,
		VideoHedgeWindow:       hedgeWindow,
		VideoHedgeLeaseTimeout: hedgeLease,
		lastHTTPRenew:          make(map[string]float64),
	}

	if eng != nil {
		eng.ProxyResolver = func(aid string) *proxy.Config {
			acc := st.GetAccount(aid)
			if acc == nil {
				return nil
			}
			return accountProxyConfig(acc)
		}
		eng.CookieSink = r.PersistSessionCookies
	}
	return r
}

// PersistSessionCookies merges rotated cookies into storage without confirming the session.
func (r *Runner) PersistSessionCookies(accID string, cookies map[string]string, cookiesExp map[string]int64) {
	acc := r.Store.GetAccount(accID)
	if acc == nil || len(cookies) == 0 {
		return
	}
	curCk := accountCookies(acc)
	curExp := accountCookiesExp(acc)
	mergedRaw := make(map[string]string, len(curCk)+len(cookies))
	for k, v := range curCk {
		mergedRaw[k] = v
	}
	for k, v := range cookies {
		if v != "" {
			mergedRaw[k] = v
		}
	}
	expsRaw := make(map[string]int64, len(curExp)+len(cookiesExp))
	for k, v := range curExp {
		expsRaw[k] = v
	}
	for k, v := range cookiesExp {
		if v > 0 {
			expsRaw[k] = v
		}
	}
	merged, exps := store.CleanAuthCookies(mergedRaw, expsRaw)
	if mapsEqualStr(merged, curCk) && mapsEqualInt64(exps, curExp) {
		return
	}
	r.Store.UpdateAccount(accID, map[string]any{
		"cookies":     merged,
		"cookies_exp": exps,
	})
}

// RenewAndPersist performs dual-layer HTTP renewal (One-Tap + /api/session) and saves to store.
func (r *Runner) RenewAndPersist(ctx context.Context, accID string, wakeVM, force bool, proxySnap *proxy.Config) (map[string]any, error) {
	if r.TestRenewFn != nil {
		return r.TestRenewFn(ctx, accID, wakeVM, force)
	}
	acc := r.Store.GetAccount(accID)
	if acc == nil || len(accountCookies(acc)) == 0 {
		return acc, nil
	}
	now := float64(time.Now().Unix())
	r.lastRenewMu.Lock()
	lastHTTP := r.lastHTTPRenew[accID]
	r.lastRenewMu.Unlock()

	lastSync := maxFloat(asFloat(acc["synced_at"]), asFloat(acc["last_keepalive"]), lastHTTP)
	okBool, _ := acc["ok"].(bool)
	if !force && okBool && (now-lastSync) < 600 && !store.NeedsOneTapRenewal(accountCookies(acc), accountCookiesExp(acc), int64(now)) {
		r.lastRenewMu.Lock()
		r.lastHTTPRenew[accID] = lastSync
		r.lastRenewMu.Unlock()
		return acc, nil
	}

	p := proxySnap
	if p == nil {
		p = accountProxyConfig(acc)
	}
	res, err := r.Engine.RenewSessionHTTP(ctx, accountCookies(acc), accountCookiesExp(acc), wakeVM, p, true)
	if err != nil {
		var authErr *engine.MuseAuthError
		if errors.As(err, &authErr) {
			r.Store.Mark(accID, false, authErr.Error())
			return nil, authErr
		}
		var proxyErr *engine.MuseProxyError
		if errors.As(err, &proxyErr) {
			return nil, proxyErr
		}
		var unavail *engine.MuseSessionUnavailable
		if errors.As(err, &unavail) {
			r.PersistSessionCookies(accID, unavail.Cookies, unavail.CookiesExp)
			r.lastRenewMu.Lock()
			r.lastHTTPRenew[accID] = now
			r.lastRenewMu.Unlock()
			rotNote := ""
			if unavail.Rotated {
				rotNote = "（已保存轮换后的 cookie）"
			}
			log.Printf("[WARN] muse2api: HTTP 预续签账号 %s 未分配工作区%s: %v", accID, rotNote, unavail)
			return r.Store.GetAccount(accID), nil
		}
		log.Printf("[WARN] muse2api: HTTP 预续签账号 %s 异常: %v", accID, err)
		return r.Store.GetAccount(accID), nil
	}

	r.lastRenewMu.Lock()
	r.lastHTTPRenew[accID] = now
	r.lastRenewMu.Unlock()

	if len(res.Cookies) > 0 {
		newOK := acc["ok"]
		if res.OK {
			newOK = true
		}
		r.Store.UpdateAccount(accID, map[string]any{
			"cookies":     res.Cookies,
			"cookies_exp": res.CookiesExp,
			"ok":          newOK,
			"synced_at":   int64(now),
		})
		otTag := ""
		if res.OneTapRenewed {
			otTag = " · 免密续签30天"
		}
		vmState := res.VMState
		if vmState == "" {
			vmState = "RUNNING"
		}
		okTrue := true
		r.Store.TouchKeepalive(accID, &okTrue, fmt.Sprintf("会话正常%s (VM: %s)", otTag, vmState))
	}
	return r.Store.GetAccount(accID), nil
}

var coreAuthKeys = map[string]bool{
	"hatch_sess":               true,
	"hatch_vml":                true,
	"__Host-hatch_one_tap":     true,
	"hatch_native_auth_device": true,
	"hatch_gw":                 true,
}

// SyncCookies reads live browser cookies and merges them back into the store, preserving core auth expiries.
func (r *Runner) SyncCookies(ctx context.Context, sess *engine.WorkerSession, accID string) map[string]any {
	if sess == nil || accID == "" {
		return map[string]any{"synced": 0}
	}
	live := sess.ReadCookies(ctx)
	if len(live) == 0 {
		return map[string]any{"synced": 0}
	}
	acc := r.Store.GetAccount(accID)
	if acc == nil {
		return map[string]any{"synced": 0}
	}
	cur := accountCookies(acc)
	newVals := make(map[string]string, len(live))
	for k, v := range live {
		if _, ephem := store.EphemeralAuthCookies[k]; v.Value != "" && !ephem {
			newVals[k] = v.Value
		}
	}
	exps := accountCookiesExp(acc)
	for k, v := range live {
		if _, ephem := store.EphemeralAuthCookies[k]; ephem || v.Expires <= 0 {
			continue
		}
		if coreAuthKeys[k] {
			if _, hasExp := exps[k]; hasExp && cur[k] == v.Value {
				continue
			}
		}
		exps[k] = v.Expires
	}
	changed := 0
	mergedRaw := make(map[string]string, len(cur)+len(newVals))
	for k, v := range cur {
		mergedRaw[k] = v
	}
	for k, v := range newVals {
		if cur[k] != v {
			changed++
		}
		mergedRaw[k] = v
	}
	mergedCk, mergedExp := store.CleanAuthCookies(mergedRaw, exps)
	r.Store.UpdateAccount(accID, map[string]any{
		"cookies":     mergedCk,
		"cookies_exp": mergedExp,
		"synced_at":   time.Now().Unix(),
	})
	updated := r.Store.GetAccount(accID)
	var expAt any
	if updated != nil {
		expAt = updated["expires_at"]
	}
	return map[string]any{
		"synced":     len(newVals),
		"changed":    changed,
		"expires_at": expAt,
	}
}

// AccountOperation runs fn while holding an exclusive maintenance lease and isolated WorkerSession.
func (r *Runner) AccountOperation(aid string, fn func(acc map[string]any, sess *engine.WorkerSession) error) error {
	acc, err := r.Pool.AcquireMaintenance(aid)
	if err != nil {
		return err
	}
	var sess *engine.WorkerSession
	if r.Engine != nil {
		p := accountProxyConfig(acc)
		sess = r.Engine.NewSession(p, true)
	}
	defer func() {
		if sess != nil {
			sess.Close()
		}
		r.Pool.Release(aid)
	}()
	return fn(acc, sess)
}

// RunGeneration acquires concurrency slot(s), optionally hedges video on recent overload, and runs generation.
func (r *Runner) RunGeneration(ctx context.Context, req GenerationRequest) (*engine.GenerateResult, string, error) {
	hasAny := false
	for _, a := range r.Store.RawAccounts() {
		if accountEnabled(a) && len(accountCookies(a)) > 0 {
			hasAny = true
			break
		}
	}
	if !hasAny {
		return nil, "", &engine.MuseGenerationError{Msg: "没有可用的生成账号，请检查账号池"}
	}

	queueTimeout := 0.0
	if r.QueuePolicy != nil {
		queueTimeout = float64(r.QueuePolicy.Settings().QueueTimeout)
	}
	qtDur := time.Duration(queueTimeout * float64(time.Second))

	t0 := time.Now()
	acquired := r.GenLock.Acquire(ctx, qtDur)
	queued := time.Since(t0).Seconds()
	if req.Callbacks.OnQueue != nil {
		req.Callbacks.OnQueue(queued)
	}
	if !acquired {
		return nil, "", &engine.MuseGenerationError{Msg: "排队时限已到，尚未开始生成；请稍后重试或调整独立排队时限"}
	}

	if req.Kind == "video" && req.AccountID == "" && r.VideoHedge && r.Overload.OverloadRecent() &&
		r.Pool.IdleAccountCount() >= 2 && r.GenLock.TryAcquire() {
		return r.runGenerationHedged(ctx, req, queued, queueTimeout)
	}

	defer r.GenLock.Release()
	return r.runGenerationLocked(ctx, req, queued, queueTimeout)
}

func hedgeError(errs []error) error {
	var real []error
	for _, e := range errs {
		var ce *MuseCancelledError
		if !errors.As(e, &ce) {
			real = append(real, e)
		}
	}
	if len(real) == 0 {
		real = errs
	}
	for _, e := range real {
		var ref *engine.MuseModelRefusalError
		if errors.As(e, &ref) {
			return e
		}
	}
	for _, e := range real {
		var busy *engine.MuseServiceBusyError
		if errors.As(e, &busy) {
			return e
		}
	}
	return real[0]
}

func (r *Runner) runGenerationHedged(ctx context.Context, req GenerationRequest, queued, queueTimeout float64) (*engine.GenerateResult, string, error) {
	type branchResult struct {
		idx   int
		res   *engine.GenerateResult
		accID string
		err   error
	}

	results := make(chan branchResult, 2)
	ctxs := make([]context.Context, 2)
	cancels := make([]context.CancelFunc, 2)
	for i := 0; i < 2; i++ {
		ctxs[i], cancels[i] = context.WithCancel(ctx)
	}
	defer func() {
		cancels[0]()
		cancels[1]()
	}()

	var onceMu sync.Mutex
	acquiredSent := false
	bestProgress := 0

	acquiredOnce := func() {
		onceMu.Lock()
		if acquiredSent {
			onceMu.Unlock()
			return
		}
		acquiredSent = true
		onceMu.Unlock()
		if req.Callbacks.OnAcquired != nil {
			req.Callbacks.OnAcquired()
		}
	}
	progressMax := func(v int) {
		onceMu.Lock()
		if v <= bestProgress {
			onceMu.Unlock()
			return
		}
		bestProgress = v
		onceMu.Unlock()
		if req.Callbacks.OnProgress != nil {
			req.Callbacks.OnProgress(v)
		}
	}

	log.Printf("[WARN] muse2api: 【并行生成】muse.ai 近 %.0f 分钟内出现过载，本次视频同时在 2 个账号上生成，先出片者为准", r.VideoHedgeWindow.Minutes())

	for i := 0; i < 2; i++ {
		idx := i
		go func() {
			defer r.GenLock.Release()
			bReq := req
			bReq.AccountID = ""
			bReq.Callbacks = GenerationCallbacks{
				OnProgress: progressMax,
				OnAcquired: acquiredOnce,
				OnAccount:  req.Callbacks.OnAccount,
				OnError:    req.Callbacks.OnError,
			}
			bQueued := 0.0
			bQT := r.VideoHedgeLeaseTimeout.Seconds()
			if idx == 0 {
				bReq.Callbacks.OnQueue = req.Callbacks.OnQueue
				bQueued = queued
				bQT = queueTimeout
			}
			res, accID, err := r.runGenerationLocked(ctxs[idx], bReq, bQueued, bQT)
			results <- branchResult{idx: idx, res: res, accID: accID, err: err}
		}()
	}

	var errs []error
	for i := 0; i < 2; i++ {
		br := <-results
		if br.err == nil {
			cancels[1-br.idx]()
			log.Printf("[INFO] muse2api: 【并行生成】第 %d 路先出片（账号 %s），已取消另一路", br.idx+1, br.accID)
			return br.res, br.accID, nil
		}
		errs = append(errs, br.err)
	}
	return nil, "", hedgeError(errs)
}

func (r *Runner) runGenerationLocked(ctx context.Context, req GenerationRequest, queued, queueTimeout float64) (*engine.GenerateResult, string, error) {
	var deadline time.Time
	hasDeadline := false

	lease := func(opts AcquireOptions) (map[string]any, error) {
		if queueTimeout > 0 {
			rem := queueTimeout - queued
			if rem < 0.001 {
				rem = 0.001
			}
			opts.Timeout = time.Duration(rem * float64(time.Second))
		} else {
			opts.Timeout = 0
		}
		t0 := time.Now()
		acc, err := r.Pool.Acquire(ctx, opts)
		waited := time.Since(t0)
		queued += waited.Seconds()
		if hasDeadline {
			deadline = deadline.Add(waited)
		}
		if req.Callbacks.OnQueue != nil {
			req.Callbacks.OnQueue(queued)
		}
		return acc, err
	}

	curAcc, err := lease(AcquireOptions{
		AccountID: req.AccountID,
		Rotate:    true,
		RecordUse: true,
	})
	if err != nil {
		return nil, "", err
	}

	timeout := req.Timeout
	if timeout < time.Second {
		timeout = time.Second
	}
	deadline = time.Now().Add(timeout)
	hasDeadline = true

	var curSess *engine.WorkerSession
	closeSess := func() {
		if curSess != nil {
			curSess.Close()
			curSess = nil
		}
	}
	defer func() {
		if curAcc != nil {
			if id, _ := curAcc["id"].(string); id != "" {
				r.Pool.Release(id)
			}
		}
		closeSess()
	}()

	if req.Callbacks.OnAcquired != nil {
		req.Callbacks.OnAcquired()
	}

	attemptLimit := 2
	busyUsed := 0
	attempt := -1
	var lastErr error
	var firstBusy error

	for {
		attempt++
		var busyErr *engine.MuseServiceBusyError
		isBusy := errors.As(lastErr, &busyErr)
		if isBusy && firstBusy == nil {
			firstBusy = lastErr
		}
		if isBusy && busyUsed < r.BusyRetries {
			busyUsed++
			attemptLimit++
		}
		if attempt >= attemptLimit {
			break
		}
		if ctx.Err() != nil {
			return nil, "", &MuseCancelledError{Msg: "另一路并行生成已先出片，本路已取消"}
		}
		var refusalErr *engine.MuseModelRefusalError
		if errors.As(lastErr, &refusalErr) || !time.Now().Before(deadline) {
			if lastErr != nil {
				break
			}
			return nil, "", &engine.MuseGenerationError{Msg: "生成时限已到（不含排队时间），已停止等待"}
		}
		if isBusy {
			if time.Until(deadline) < r.BusyRetryDelay+r.BusyRetryMinRemaining {
				break
			}
			log.Printf("[WARN] muse2api: Muse 媒体服务暂时不可用，%.0f 秒后第 %d 次重试", r.BusyRetryDelay.Seconds(), attempt+1)
			timer := time.NewTimer(r.BusyRetryDelay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, "", &MuseCancelledError{Msg: "另一路并行生成已先出片，本路已取消"}
			case <-timer.C:
			}
		}
		if attempt > 0 {
			oldID, _ := curAcc["id"].(string)
			closeSess()
			if oldID != "" {
				r.Pool.Release(oldID)
			}
			curAcc = nil
			alt, lerr := lease(AcquireOptions{Rotate: true, ForceRotate: true, RecordUse: true})
			if lerr != nil {
				if ctx.Err() != nil || errors.Is(lerr, context.Canceled) {
					return nil, "", &MuseCancelledError{Msg: "另一路并行生成已先出片，本路已取消"}
				}
				var cErr *MuseCancelledError
				if errors.As(lerr, &cErr) {
					return nil, "", cErr
				}
				return nil, "", lastErr
			}
			curAcc = alt
			newID, _ := alt["id"].(string)
			if newID == "" || (oldID != "" && newID == oldID && !isBusy) {
				break
			}
		}

		accID, _ := curAcc["id"].(string)
		if req.Callbacks.OnAccount != nil {
			req.Callbacks.OnAccount(accID, attempt+1)
		}

		res, gerr := r.executeGenerationAttempt(ctx, curAcc, &curSess, req, deadline, attempt > 0)
		if gerr == nil {
			r.Store.Mark(accID, true, "")
			r.SyncCookies(ctx, curSess, accID)
			return res, accID, nil
		}

		if ctx.Err() != nil {
			return nil, "", &MuseCancelledError{Msg: "另一路并行生成已先出片，本路已取消"}
		}
		var bErr *engine.MuseServiceBusyError
		if errors.As(gerr, &bErr) {
			r.Overload.NoteOverload()
		}
		lastErr = r.recordGenerationFailure(ctx, accID, curSess, &curSess, gerr)
		if req.Callbacks.OnError != nil {
			req.Callbacks.OnError(lastErr.Error())
		}
	}

	if firstBusy != nil {
		var bErr *engine.MuseServiceBusyError
		var rErr *engine.MuseModelRefusalError
		var aErr *engine.MuseAuthError
		if !errors.As(lastErr, &bErr) && !errors.As(lastErr, &rErr) && !errors.As(lastErr, &aErr) {
			return nil, "", firstBusy
		}
	}
	return nil, "", lastErr
}

func (r *Runner) executeGenerationAttempt(
	ctx context.Context,
	curAcc map[string]any,
	sessPtr **engine.WorkerSession,
	req GenerationRequest,
	deadline time.Time,
	forceRenew bool,
) (*engine.GenerateResult, error) {
	accID, _ := curAcc["id"].(string)
	p := accountProxyConfig(curAcc)
	refreshed, err := r.RenewAndPersist(ctx, accID, true, forceRenew, p)
	if err != nil {
		return nil, err
	}
	if refreshed != nil {
		curAcc = refreshed
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return nil, &engine.MuseGenerationError{Msg: "生成准备超时（不含排队时间），尚未发送本次提示词"}
	}
	if r.TestGenerateFn != nil {
		return r.TestGenerateFn(ctx, curAcc, req, remaining)
	}
	if err := r.Engine.Start(ctx); err != nil {
		return nil, err
	}
	if *sessPtr == nil {
		*sessPtr = r.Engine.NewSession(p, true)
	}
	refs := append([]string(nil), req.ReferenceImages...)
	if len(refs) == 0 && req.ReferenceImage != "" {
		refs = []string{req.ReferenceImage}
	}
	return (*sessPtr).Generate(ctx, engine.GenerateOptions{
		Cookies:         accountCookies(curAcc),
		Expires:         accountCookiesExp(curAcc),
		Prompt:          req.Prompt,
		Expect:          req.Kind,
		Timeout:         remaining,
		AccountID:       accID,
		OnProgress:      req.Callbacks.OnProgress,
		ReferenceImages: refs,
	})
}

func (r *Runner) recordGenerationFailure(ctx context.Context, accID string, sess *engine.WorkerSession, sessPtr **engine.WorkerSession, err error) error {
	closeSess := func() {
		if *sessPtr != nil {
			(*sessPtr).Close()
			*sessPtr = nil
		}
	}
	var authErr *engine.MuseAuthError
	if errors.As(err, &authErr) {
		r.Store.Mark(accID, false, authErr.Error())
		closeSess()
		return authErr
	}
	var proxyErr *engine.MuseProxyError
	if errors.As(err, &proxyErr) {
		r.Store.TouchKeepalive(accID, nil, "代理异常: "+truncStr(proxyErr.Error(), 160))
		closeSess()
		return proxyErr
	}
	var genErr *engine.MuseGenerationError
	var refusalErr *engine.MuseModelRefusalError
	var busyErr *engine.MuseServiceBusyError
	var safetyErr *engine.RefImageSafetyError
	var sessionErr *engine.MuseSessionUnavailable
	if errors.As(err, &genErr) || errors.As(err, &refusalErr) || errors.As(err, &busyErr) ||
		errors.As(err, &safetyErr) || errors.As(err, &sessionErr) {
		r.Store.Mark(accID, true, "任务异常: "+truncStr(err.Error(), 200))
		if sess != nil {
			sess.ResetThread(ctx, false, "")
		}
		return err
	}
	closeSess()
	return &engine.MuseGenerationError{Msg: fmt.Sprintf("生成失败: %v", err)}
}

// ChatStreamParams configures SafeChatStream.
type ChatStreamParams struct {
	Cookies         map[string]string
	Expires         map[string]int64
	Prompt          string
	Timeout         time.Duration
	AccountID       string
	ReferenceImages []string
	ThreadID        string
	ThreadTitle     string
	ThreadSink      func(string)
	AccountSink     func(string)
	ApprovalSink    func([]map[string]any)
}

// SafeChatStream acquires a generation slot + account lease, supports 1 auto-rotation retry before first chunk.
func (r *Runner) SafeChatStream(ctx context.Context, params ChatStreamParams, onChunk func(string) error) error {
	if !r.GenLock.Acquire(ctx, params.Timeout) {
		return &engine.MuseGenerationError{Msg: "等待对话并发槽位超时"}
	}
	defer r.GenLock.Release()

	curID := params.AccountID
	curCookies := params.Cookies
	curExp := params.Expires
	var leasedID string
	var sess *engine.WorkerSession
	closeSess := func() {
		if sess != nil {
			sess.Close()
			sess = nil
		}
	}
	defer func() {
		if leasedID != "" {
			r.Pool.Release(leasedID)
		}
		closeSess()
	}()

	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if attempt > 0 {
			closeSess()
			if leasedID != "" {
				r.Pool.Release(leasedID)
				leasedID = ""
			}
			alt, err := r.Pool.Acquire(ctx, AcquireOptions{
				Rotate:      true,
				ForceRotate: true,
				Timeout:     params.Timeout,
				RecordUse:   true,
			})
			if err != nil || alt == nil {
				break
			}
			altID, _ := alt["id"].(string)
			if altID == curID {
				leasedID = altID
				break
			}
			curID = altID
			leasedID = curID
			curCookies = accountCookies(alt)
			curExp = accountCookiesExp(alt)
			log.Printf("[INFO] muse2api: 【对话自动切号】切换到备用账号 %v (%s) 重试...", alt["label"], curID)
		} else if curID != "" {
			if _, err := r.Pool.Acquire(ctx, AcquireOptions{AccountID: curID, Timeout: params.Timeout}); err != nil {
				return err
			}
			leasedID = curID
		}

		yielded := false
		var p *proxy.Config
		if curID != "" {
			if acc := r.Store.GetAccount(curID); acc != nil {
				p = accountProxyConfig(acc)
			}
			refreshed, err := r.RenewAndPersist(ctx, curID, true, attempt > 0, p)
			if err != nil {
				lastErr = err
				continue
			}
			if refreshed != nil {
				curCookies = accountCookies(refreshed)
				curExp = accountCookiesExp(refreshed)
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if params.AccountSink != nil && curID != "" {
			params.AccountSink(curID)
		}
		if err := r.Engine.Start(ctx); err != nil {
			lastErr = err
			continue
		}
		sess = r.Engine.NewSession(p, true)
		err := sess.ChatStream(ctx, engine.ChatStreamOptions{
			Cookies:         curCookies,
			Expires:         curExp,
			Prompt:          params.Prompt,
			Timeout:         params.Timeout,
			AccountID:       curID,
			ReferenceImages: params.ReferenceImages,
			ThreadID:        params.ThreadID,
			ThreadTitle:     params.ThreadTitle,
			ThreadSink:      params.ThreadSink,
			ApprovalSink:    params.ApprovalSink,
		}, func(chunk string) error {
			yielded = true
			return onChunk(chunk)
		})
		if err == nil {
			if curID != "" {
				r.Store.Mark(curID, true, "")
				r.SyncCookies(ctx, sess, curID)
			}
			return nil
		}
		lastErr = err
		var authErr *engine.MuseAuthError
		if errors.As(err, &authErr) {
			if curID != "" {
				r.Store.Mark(curID, false, authErr.Error())
			}
			closeSess()
			if yielded {
				break
			}
			continue
		}
		sess.ResetThread(ctx, false, "")
		if yielded {
			break
		}
	}
	return lastErr
}

// SafeRenameThread acquires slot + account lease and calls HatchRpc session.rename.
func (r *Runner) SafeRenameThread(ctx context.Context, cookies map[string]string, threadID, title string, expires map[string]int64, timeout time.Duration, accountID string) (map[string]any, error) {
	if !r.GenLock.Acquire(ctx, timeout) {
		return nil, &engine.MuseGenerationError{Msg: "等待重命名并发槽位超时"}
	}
	defer r.GenLock.Release()

	var p *proxy.Config
	curCk, curExp := cookies, expires
	if accountID != "" {
		if _, err := r.Pool.Acquire(ctx, AcquireOptions{AccountID: accountID, Timeout: timeout}); err != nil {
			return nil, err
		}
		defer r.Pool.Release(accountID)
		if acc := r.Store.GetAccount(accountID); acc != nil {
			p = accountProxyConfig(acc)
		}
		refreshed, err := r.RenewAndPersist(ctx, accountID, true, false, p)
		if err != nil {
			return nil, err
		}
		if refreshed != nil {
			curCk = accountCookies(refreshed)
			curExp = accountCookiesExp(refreshed)
		}
	}
	if err := r.Engine.Start(ctx); err != nil {
		return nil, err
	}
	sess := r.Engine.NewSession(p, true)
	defer sess.Close()
	res, err := sess.RenameThread(ctx, curCk, threadID, title, curExp, timeout, accountID)
	if err != nil {
		var authErr *engine.MuseAuthError
		if errors.As(err, &authErr) && accountID != "" {
			r.Store.Mark(accountID, false, "rename auth error")
		}
		return nil, err
	}
	if accountID != "" {
		r.Store.Mark(accountID, true, "")
		r.SyncCookies(ctx, sess, accountID)
	}
	return res, nil
}

// SafeListApprovals acquires slot + account lease and calls HatchRpc session.listPendingApprovals.
func (r *Runner) SafeListApprovals(ctx context.Context, cookies map[string]string, expires map[string]int64, timeout time.Duration, accountID string) ([]map[string]any, error) {
	if !r.GenLock.Acquire(ctx, timeout) {
		return nil, &engine.MuseGenerationError{Msg: "等待审批列表并发槽位超时"}
	}
	defer r.GenLock.Release()

	var p *proxy.Config
	curCk, curExp := cookies, expires
	if accountID != "" {
		if _, err := r.Pool.Acquire(ctx, AcquireOptions{AccountID: accountID, Timeout: timeout}); err != nil {
			return nil, err
		}
		defer r.Pool.Release(accountID)
		if acc := r.Store.GetAccount(accountID); acc != nil {
			p = accountProxyConfig(acc)
		}
		refreshed, err := r.RenewAndPersist(ctx, accountID, true, false, p)
		if err != nil {
			return nil, err
		}
		if refreshed != nil {
			curCk = accountCookies(refreshed)
			curExp = accountCookiesExp(refreshed)
		}
	}
	if err := r.Engine.Start(ctx); err != nil {
		return nil, err
	}
	sess := r.Engine.NewSession(p, true)
	defer sess.Close()
	res, err := sess.ListApprovals(ctx, curCk, curExp, timeout, accountID)
	if err != nil {
		var authErr *engine.MuseAuthError
		if errors.As(err, &authErr) && accountID != "" {
			r.Store.Mark(accountID, false, "approvals auth error")
		}
		return nil, err
	}
	if accountID != "" {
		r.Store.Mark(accountID, true, "")
		r.SyncCookies(ctx, sess, accountID)
	}
	return res, nil
}

// SafeDecideApprovals acquires slot + account lease and calls HatchRpc session.decideApproval.
func (r *Runner) SafeDecideApprovals(ctx context.Context, cookies map[string]string, approvalID, decision string, expectedRev *int, decideAll bool, expires map[string]int64, timeout time.Duration, accountID string) (map[string]any, error) {
	if !r.GenLock.Acquire(ctx, timeout) {
		return nil, &engine.MuseGenerationError{Msg: "等待审批操作并发槽位超时"}
	}
	defer r.GenLock.Release()

	var p *proxy.Config
	curCk, curExp := cookies, expires
	if accountID != "" {
		if _, err := r.Pool.Acquire(ctx, AcquireOptions{AccountID: accountID, Timeout: timeout}); err != nil {
			return nil, err
		}
		defer r.Pool.Release(accountID)
		if acc := r.Store.GetAccount(accountID); acc != nil {
			p = accountProxyConfig(acc)
		}
		refreshed, err := r.RenewAndPersist(ctx, accountID, true, false, p)
		if err != nil {
			return nil, err
		}
		if refreshed != nil {
			curCk = accountCookies(refreshed)
			curExp = accountCookiesExp(refreshed)
		}
	}
	if err := r.Engine.Start(ctx); err != nil {
		return nil, err
	}
	sess := r.Engine.NewSession(p, true)
	defer sess.Close()
	res, err := sess.DecideApprovals(ctx, curCk, approvalID, decision, expectedRev, decideAll, curExp, timeout, accountID)
	if err != nil {
		var authErr *engine.MuseAuthError
		if errors.As(err, &authErr) && accountID != "" {
			r.Store.Mark(accountID, false, "approvals decide auth error")
		}
		return nil, err
	}
	if accountID != "" {
		r.Store.Mark(accountID, true, "")
		r.SyncCookies(ctx, sess, accountID)
	}
	return res, nil
}

// ---- helpers ----

func accountEnabled(acc map[string]any) bool {
	if v, ok := acc["enabled"].(bool); ok {
		return v
	}
	return true
}

func accountCookies(acc map[string]any) map[string]string {
	out := map[string]string{}
	switch v := acc["cookies"].(type) {
	case map[string]string:
		for k, val := range v {
			out[k] = val
		}
	case map[string]any:
		for k, val := range v {
			if s, ok := val.(string); ok {
				out[k] = s
			}
		}
	}
	return out
}

func accountCookiesExp(acc map[string]any) map[string]int64 {
	out := map[string]int64{}
	switch v := acc["cookies_exp"].(type) {
	case map[string]int64:
		for k, val := range v {
			out[k] = val
		}
	case map[string]any:
		for k, val := range v {
			if n := int64(asFloat(val)); n > 0 {
				out[k] = n
			}
		}
	}
	return out
}

func accountProxyConfig(acc map[string]any) *proxy.Config {
	raw, ok := acc["proxy"]
	if !ok || raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case *proxy.Config:
		if v == nil || v.Server == "" {
			return nil
		}
		cp := *v
		return &cp
	case map[string]any:
		b, err := json.Marshal(v)
		if err != nil {
			return nil
		}
		var cfg proxy.Config
		if err := json.Unmarshal(b, &cfg); err != nil || cfg.Server == "" {
			return nil
		}
		return &cfg
	}
	return nil
}

func asFloat(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case float32:
		return float64(n)
	case int:
		return float64(n)
	case int64:
		return float64(n)
	case string:
		f, _ := strconv.ParseFloat(n, 64)
		return f
	}
	return 0
}

func maxFloat(vals ...float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	m := vals[0]
	for _, v := range vals[1:] {
		if v > m {
			m = v
		}
	}
	return m
}

func mapsEqualStr(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func mapsEqualInt64(a, b map[string]int64) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func truncStr(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes])
}
