package engine

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"muse2api/internal/cdp"
	"muse2api/internal/config"
	"muse2api/internal/proxy"
	"muse2api/internal/store"
)

var (
	proxyFailRe = regexp.MustCompile(`(?i)err_(?:proxy|tunnel)|proxy authentication|代理认证失败`)
	loginFailRe = regexp.MustCompile(`(?i)log in|sign in|create an account|登录|use another account`)
)

// MuseEngine manages the shared headless Chromium browser process and creates isolated WorkerSessions.
type MuseEngine struct {
	cfg *config.Config

	startMu sync.Mutex
	cmd     *exec.Cmd
	procDone chan struct{}
	logFile *os.File
	browser *cdp.Client

	ctxMu          sync.Mutex
	activeContexts map[string]struct{}
	proxyRelays    map[*proxy.HTTPProxyRelay]struct{}
	downloadDirs   map[string]struct{}

	renewMu       sync.Mutex
	lastHTTPRenew map[string]time.Time

	// Optional callbacks wired by api server
	ProxyResolver func(accountID string) *proxy.Config
	CookieSink    func(accountID string, cookies map[string]string, expires map[string]int64)

	// Overridable base URL for muse.ai HTTP endpoints (defaults to "https://muse.ai")
	MuseBaseURL string
}

// WorkerSession holds per-lease browser state (replaces Python threading.local).
type WorkerSession struct {
	engine        *MuseEngine
	Page          *cdp.Client
	AccountID     string
	ContextID     string
	ProxyRelay    *proxy.HTTPProxyRelay
	ProxyConfig   *proxy.Config
	ProxySnapshot *proxy.Config
	HasSnapshot   bool
	DownloadDir   string
}

func New(cfg *config.Config) *MuseEngine {
	_ = os.MkdirAll(cfg.ProfileDir(), 0o755)
	return &MuseEngine{
		cfg:            cfg,
		activeContexts: make(map[string]struct{}),
		proxyRelays:    make(map[*proxy.HTTPProxyRelay]struct{}),
		downloadDirs:   make(map[string]struct{}),
		lastHTTPRenew:  make(map[string]time.Time),
		MuseBaseURL:    "https://muse.ai",
	}
}

func (e *MuseEngine) NewSession(proxySnapshot *proxy.Config, hasSnapshot bool) *WorkerSession {
	var snap *proxy.Config
	if proxySnapshot != nil {
		cp := *proxySnapshot
		snap = &cp
	}
	return &WorkerSession{
		engine:        e,
		ProxySnapshot: snap,
		HasSnapshot:   hasSnapshot,
	}
}

func (e *MuseEngine) baseURL() string {
	if e != nil && e.MuseBaseURL != "" {
		return strings.TrimRight(e.MuseBaseURL, "/")
	}
	return "https://muse.ai"
}

func (e *MuseEngine) debugURL() string {
	return fmt.Sprintf("http://127.0.0.1:%d/json/version", e.cfg.CDPPort)
}

// IsBrowserRunning returns true when the Chromium process and browser CDP client are alive.
func (e *MuseEngine) IsBrowserRunning() bool {
	e.startMu.Lock()
	defer e.startMu.Unlock()
	if e.browser == nil {
		return false
	}
	if e.cmd != nil && e.procDone != nil {
		select {
		case <-e.procDone:
			return false
		default:
		}
	}
	return true
}

// Start launches headless Chromium (or reuses an existing CDP instance) and connects the browser CDP client.
func (e *MuseEngine) Start(ctx context.Context) error {
	e.startMu.Lock()
	defer e.startMu.Unlock()

	if e.browser != nil {
		alive := true
		if e.cmd != nil && e.procDone != nil {
			select {
			case <-e.procDone:
				alive = false
			default:
			}
		}
		if alive {
			return nil
		}
	}

	// Attempt to reuse an already running healthy CDP browser if we don't own a subprocess
	if e.cmd == nil {
		if v, err := cdp.HTTPJSON(ctx, e.debugURL(), 1*time.Second); err == nil {
			if wsURL, _ := v["webSocketDebuggerUrl"].(string); wsURL != "" {
				if br, err := cdp.Dial(ctx, wsURL, 180*time.Second); err == nil {
					e.browser = br
					return nil
				}
			}
		}
	}

	// Clean stale Chromium profile locks
	for _, lockName := range []string{"SingletonLock", "SingletonSocket", "SingletonCookie"} {
		lp := filepath.Join(e.cfg.ProfileDir(), lockName)
		_ = os.Remove(lp)
	}

	if e.cmd != nil || e.logFile != nil {
		e.reapProcLocked(10*time.Second, 5*time.Second)
	}

	_ = os.MkdirAll(e.cfg.DataDir(), 0o755)
	_ = os.MkdirAll(e.cfg.ProfileDir(), 0o755)
	logFile, err := os.OpenFile(filepath.Join(e.cfg.DataDir(), "chromium.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return &MuseGenerationError{Msg: fmt.Sprintf("无法打开 chromium.log: %v", err)}
	}
	e.logFile = logFile

	args := []string{
		"--headless=new",
		"--no-sandbox",
		"--disable-gpu",
		"--disable-dev-shm-usage",
		"--disable-background-networking",
		"--no-first-run",
		"--no-default-browser-check",
		"--autoplay-policy=no-user-gesture-required",
		"--window-size=1440,2400",
		fmt.Sprintf("--remote-debugging-port=%d", e.cfg.CDPPort),
		"--remote-allow-origins=*",
		fmt.Sprintf("--user-data-dir=%s", e.cfg.ProfileDir()),
		"about:blank",
	}

	cmd := exec.Command(e.cfg.Chromium, args...)
	env := os.Environ()
	hasHome := false
	pathIdx := -1
	for i, kv := range env {
		if strings.HasPrefix(kv, "HOME=") {
			hasHome = true
		} else if strings.HasPrefix(kv, "PATH=") {
			pathIdx = i
		}
	}
	if !hasHome && e.cfg.HomeDir != "" {
		env = append(env, "HOME="+e.cfg.HomeDir)
	}
	if e.cfg.ExtraPath != "" {
		if pathIdx >= 0 {
			env[pathIdx] = "PATH=" + e.cfg.ExtraPath + string(os.PathListSeparator) + strings.TrimPrefix(env[pathIdx], "PATH=")
		} else {
			env = append(env, "PATH="+e.cfg.ExtraPath)
		}
	}
	cmd.Env = env
	if st, err := os.Stat(e.cfg.HomeDir); err == nil && st.IsDir() {
		cmd.Dir = e.cfg.HomeDir
	}
	cmd.Stdout = logFile
	cmd.Stderr = logFile

	if err := cmd.Start(); err != nil {
		e.reapProcLocked(10*time.Second, 5*time.Second)
		return &MuseGenerationError{Msg: fmt.Sprintf("Chromium 启动失败: %v", err)}
	}
	done := make(chan struct{})
	e.cmd = cmd
	e.procDone = done
	go func() {
		_ = cmd.Wait()
		close(done)
	}()

	var lastErr error
	for i := 0; i < 90; i++ {
		if ctx.Err() != nil {
			e.reapProcLocked(10*time.Second, 5*time.Second)
			return ctx.Err()
		}
		v, err := cdp.HTTPJSON(ctx, e.debugURL(), 2*time.Second)
		if err == nil {
			if wsURL, _ := v["webSocketDebuggerUrl"].(string); wsURL != "" {
				br, derr := cdp.Dial(ctx, wsURL, 180*time.Second)
				if derr == nil {
					e.browser = br
					return nil
				}
				lastErr = derr
			}
		} else {
			lastErr = err
		}
		select {
		case <-done:
			e.reapProcLocked(10*time.Second, 5*time.Second)
			return &MuseGenerationError{Msg: fmt.Sprintf("Chromium 提前退出: %v", lastErr)}
		case <-time.After(1 * time.Second):
		case <-ctx.Done():
			e.reapProcLocked(10*time.Second, 5*time.Second)
			return ctx.Err()
		}
	}
	e.reapProcLocked(10*time.Second, 5*time.Second)
	return &MuseGenerationError{Msg: fmt.Sprintf("Chromium 启动失败: %v", lastErr)}
}

func (e *MuseEngine) reapProcLocked(termTimeout, killTimeout time.Duration) {
	cmd := e.cmd
	done := e.procDone
	e.cmd = nil
	e.procDone = nil
	if cmd != nil && cmd.Process != nil && done != nil {
		select {
		case <-done:
		default:
			_ = cmd.Process.Signal(syscall.SIGTERM)
			select {
			case <-done:
			case <-time.After(termTimeout):
				_ = cmd.Process.Kill()
				select {
				case <-done:
				case <-time.After(killTimeout):
				}
			}
		}
	}
	if e.logFile != nil {
		_ = e.logFile.Close()
		e.logFile = nil
	}
}

// Stop disposes all browser contexts, closes CDP, reaps Chromium, closes relays, and removes temp download dirs.
func (e *MuseEngine) Stop() {
	e.startMu.Lock()
	defer e.startMu.Unlock()

	if e.browser != nil {
		e.ctxMu.Lock()
		ctxs := make([]string, 0, len(e.activeContexts))
		for id := range e.activeContexts {
			ctxs = append(ctxs, id)
		}
		e.activeContexts = make(map[string]struct{})
		e.ctxMu.Unlock()

		for _, id := range ctxs {
			_, _ = e.browser.Send(context.Background(), "Target.disposeBrowserContext", map[string]any{"browserContextId": id}, 5*time.Second)
		}
		_ = e.browser.Close()
		e.browser = nil
	}
	e.reapProcLocked(10*time.Second, 5*time.Second)

	e.ctxMu.Lock()
	relays := make([]*proxy.HTTPProxyRelay, 0, len(e.proxyRelays))
	for r := range e.proxyRelays {
		relays = append(relays, r)
	}
	e.proxyRelays = make(map[*proxy.HTTPProxyRelay]struct{})
	dirs := make([]string, 0, len(e.downloadDirs))
	for d := range e.downloadDirs {
		dirs = append(dirs, d)
	}
	e.downloadDirs = make(map[string]struct{})
	e.ctxMu.Unlock()

	for _, r := range relays {
		r.Close()
	}
	for _, d := range dirs {
		_ = os.RemoveAll(d)
	}
}

func (e *MuseEngine) reportRotatedCookies(accountID string, cookies map[string]string, expires map[string]int64) {
	if e.CookieSink == nil || accountID == "" || len(cookies) == 0 {
		return
	}
	ckCopy := make(map[string]string, len(cookies))
	for k, v := range cookies {
		ckCopy[k] = v
	}
	expCopy := make(map[string]int64, len(expires))
	for k, v := range expires {
		expCopy[k] = v
	}
	e.CookieSink(accountID, ckCopy, expCopy)
}

// ---------- WorkerSession lifecycle ----------

func (s *WorkerSession) newDownloadDir() (string, error) {
	if err := os.MkdirAll(s.engine.cfg.DownloadDir(), 0o755); err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp(s.engine.cfg.DownloadDir(), "context-*")
	if err != nil {
		return "", err
	}
	s.DownloadDir = dir
	s.engine.ctxMu.Lock()
	s.engine.downloadDirs[dir] = struct{}{}
	s.engine.ctxMu.Unlock()
	return dir, nil
}

func (s *WorkerSession) ActiveDownloadDir() string {
	if s.DownloadDir != "" {
		return s.DownloadDir
	}
	return s.engine.cfg.DownloadDir()
}

// Close tears down this session's page, BrowserContext, proxy relay, and temp download directory.
func (s *WorkerSession) Close() {
	if s == nil {
		return
	}
	if s.Page != nil {
		_ = s.Page.Close()
		s.Page = nil
	}
	if s.ContextID != "" && s.engine.browser != nil {
		_, _ = s.engine.browser.Send(context.Background(), "Target.disposeBrowserContext",
			map[string]any{"browserContextId": s.ContextID}, 5*time.Second)
		s.engine.ctxMu.Lock()
		delete(s.engine.activeContexts, s.ContextID)
		s.engine.ctxMu.Unlock()
		s.ContextID = ""
	}
	s.AccountID = ""
	if s.ProxyRelay != nil {
		s.ProxyRelay.Close()
		s.engine.ctxMu.Lock()
		delete(s.engine.proxyRelays, s.ProxyRelay)
		s.engine.ctxMu.Unlock()
		s.ProxyRelay = nil
	}
	s.ProxyConfig = nil
	if s.DownloadDir != "" {
		_ = os.RemoveAll(s.DownloadDir)
		s.engine.ctxMu.Lock()
		delete(s.engine.downloadDirs, s.DownloadDir)
		s.engine.ctxMu.Unlock()
		s.DownloadDir = ""
	}
}

func (s *WorkerSession) openPage(ctx context.Context, p *proxy.Config) (*cdp.Client, error) {
	if s.engine.browser == nil {
		msg := "浏览器未连接，无法创建独立账号会话；未回退共享标签页"
		if p != nil {
			return nil, &MuseProxyError{Msg: msg}
		}
		return nil, &MuseGenerationError{Msg: msg}
	}

	fail := func() error {
		s.Close()
		msg := "无法创建该账号的独立浏览器会话；未回退共享标签页或直连"
		if p != nil {
			return &MuseProxyError{Msg: msg}
		}
		return &MuseGenerationError{Msg: msg}
	}

	var ctxParams map[string]any
	if p != nil {
		relay, err := proxy.NewHTTPProxyRelay(*p)
		if err != nil {
			return nil, fail()
		}
		s.ProxyRelay = relay
		s.engine.ctxMu.Lock()
		s.engine.proxyRelays[relay] = struct{}{}
		s.engine.ctxMu.Unlock()
		ctxParams = map[string]any{
			"proxyServer":     relay.URL,
			"proxyBypassList": "<-loopback>",
		}
	}

	res, err := s.engine.browser.Send(ctx, "Target.createBrowserContext", ctxParams, 30*time.Second)
	if err != nil {
		return nil, fail()
	}
	resMap, _ := res["result"].(map[string]any)
	ctxID, _ := resMap["browserContextId"].(string)
	if ctxID == "" {
		return nil, fail()
	}
	s.ContextID = ctxID
	s.engine.ctxMu.Lock()
	s.engine.activeContexts[ctxID] = struct{}{}
	s.engine.ctxMu.Unlock()

	tRes, err := s.engine.browser.Send(ctx, "Target.createTarget", map[string]any{
		"url":              "about:blank",
		"browserContextId": ctxID,
	}, 30*time.Second)
	if err != nil {
		return nil, fail()
	}
	tResMap, _ := tRes["result"].(map[string]any)
	targetID, _ := tResMap["targetId"].(string)
	if targetID == "" {
		return nil, fail()
	}

	wsURL := fmt.Sprintf("ws://127.0.0.1:%d/devtools/page/%s", s.engine.cfg.CDPPort, targetID)
	page, err := cdp.Dial(ctx, wsURL, 180*time.Second)
	if err != nil {
		return nil, fail()
	}
	s.Page = page

	dlDir, err := s.newDownloadDir()
	if err != nil {
		return nil, fail()
	}
	if _, err := page.Send(ctx, "Network.enable", nil, 20*time.Second); err != nil {
		return nil, fail()
	}
	if _, err := page.Send(ctx, "Page.enable", nil, 20*time.Second); err != nil {
		return nil, fail()
	}
	if _, err := page.Send(ctx, "Runtime.enable", nil, 20*time.Second); err != nil {
		return nil, fail()
	}
	if _, err := page.Send(ctx, "Browser.setDownloadBehavior", map[string]any{
		"behavior":         "allow",
		"downloadPath":     dlDir,
		"browserContextId": ctxID,
	}, 20*time.Second); err != nil {
		return nil, fail()
	}
	return page, nil
}

// ApplyCookies clears browser cookies and injects account cookies matching engine.py _apply_cookies() 1:1.
func (s *WorkerSession) ApplyCookies(ctx context.Context, cookies map[string]string, expires map[string]int64) {
	if s.Page == nil {
		return
	}
	_, _ = s.Page.Send(ctx, "Network.clearBrowserCookies", nil, 15*time.Second)
	now := float64(time.Now().Unix())
	for name, value := range cookies {
		if value == "" || store.IsEphemeralAuthCookie(name) {
			continue
		}
		var expVal *float64
		if expires != nil {
			if raw := expires[name]; raw > 0 {
				v := float64(raw)
				if v <= now+300 {
					v = now + 300
				}
				expVal = &v
			}
		}
		if strings.HasPrefix(name, "__Host-") {
			params := map[string]any{
				"name":     name,
				"value":    value,
				"url":      "https://muse.ai/",
				"path":     "/",
				"secure":   true,
				"httpOnly": true,
				"sameSite": "Strict",
			}
			if expVal != nil {
				params["expires"] = *expVal
			}
			_, _ = s.Page.Send(ctx, "Network.setCookie", params, 15*time.Second)
			continue
		}
		for _, dom := range []string{".muse.ai", "muse.ai"} {
			params := map[string]any{
				"name":   name,
				"value":  value,
				"domain": dom,
				"path":   "/",
				"secure": true,
			}
			if expVal != nil {
				params["expires"] = *expVal
			}
			_, _ = s.Page.Send(ctx, "Network.setCookie", params, 15*time.Second)
		}
	}
}

// CookieReadback holds one cookie read back from Chromium via Network.getCookies.
type CookieReadback struct {
	Value   string
	Expires int64
}

// ReadCookies reads cookies (including httpOnly) back from the current page.
func (s *WorkerSession) ReadCookies(ctx context.Context) map[string]CookieReadback {
	out := make(map[string]CookieReadback)
	if s.Page == nil {
		return out
	}
	msg, err := s.Page.Send(ctx, "Network.getCookies", map[string]any{"urls": []string{s.engine.cfg.SiteURL}}, 20*time.Second)
	if err != nil {
		return out
	}
	resMap, _ := msg["result"].(map[string]any)
	rawList, _ := resMap["cookies"].([]any)
	for _, item := range rawList {
		cm, _ := item.(map[string]any)
		if cm == nil {
			continue
		}
		name, _ := cm["name"].(string)
		if name == "" {
			continue
		}
		val, _ := cm["value"].(string)
		exp := int64(-1)
		if f, ok := cm["expires"].(float64); ok {
			exp = int64(f)
		}
		out[name] = CookieReadback{Value: val, Expires: exp}
	}
	return out
}

// WaitWSReady waits until muse.ai finishes React hydration and is no longer Connecting...
func (s *WorkerSession) WaitWSReady(ctx context.Context, timeout time.Duration) bool {
	if s.Page == nil {
		return false
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return false
		}
		st, err := s.Page.JS(ctx, jsWaitWSReady, false, 10*time.Second)
		if err == nil && st == "ready" {
			return true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return false
}

// EnsurePage guarantees an isolated, hydrated muse.ai page for the account.
func (s *WorkerSession) EnsurePage(ctx context.Context, cookies map[string]string, expires map[string]int64, accountID string) (*cdp.Client, error) {
	if err := s.engine.Start(ctx); err != nil {
		return nil, err
	}

	var p *proxy.Config
	if s.HasSnapshot {
		if s.ProxySnapshot != nil {
			cp := *s.ProxySnapshot
			p = &cp
		}
	} else if s.engine.ProxyResolver != nil && accountID != "" {
		if resolved := s.engine.ProxyResolver(accountID); resolved != nil {
			cp := *resolved
			p = &cp
		}
	}

	if s.Page != nil && proxy.Equal(s.ProxyConfig, p) && (accountID == "" || s.AccountID == accountID) {
		hasTA, err := s.Page.JS(ctx, "!!document.querySelector('textarea')", false, 8*time.Second)
		if err == nil && hasTA == true && s.WaitWSReady(ctx, 8*time.Second) {
			return s.Page, nil
		}
	}

	s.Close()

	// HTTP pre-renewal throttled to once per 10 minutes per account
	shouldRenew := true
	now := time.Now()
	if accountID != "" {
		s.engine.renewMu.Lock()
		if last, ok := s.engine.lastHTTPRenew[accountID]; ok && now.Sub(last) <= 600*time.Second {
			shouldRenew = false
		}
		s.engine.renewMu.Unlock()
	}

	if shouldRenew {
		renewed, err := s.engine.RenewSessionHTTP(ctx, cookies, expires, true, p, true)
		if err == nil {
			if len(renewed.Cookies) > 0 {
				cookies = renewed.Cookies
			}
			if len(renewed.CookiesExp) > 0 {
				expires = renewed.CookiesExp
			}
			if accountID != "" {
				s.engine.renewMu.Lock()
				s.engine.lastHTTPRenew[accountID] = now
				s.engine.renewMu.Unlock()
			}
		} else {
			if IsAuthError(err) || IsProxyError(err) {
				return nil, err
			}
			var unavail *MuseSessionUnavailable
			if errors.As(err, &unavail) {
				if len(unavail.Cookies) > 0 {
					cookies = unavail.Cookies
					if len(unavail.CookiesExp) > 0 {
						expires = unavail.CookiesExp
					}
					if unavail.Rotated {
						s.engine.reportRotatedCookies(accountID, cookies, expires)
					}
				}
				if accountID != "" {
					s.engine.renewMu.Lock()
					s.engine.lastHTTPRenew[accountID] = now
					s.engine.renewMu.Unlock()
				}
				log.Printf("预续签 /api/session 未分配工作区: %v", err)
			} else {
				log.Printf("预续签 /api/session 失败（继续尝试浏览器加载）: %v", err)
			}
		}
	}

	page, err := s.openPage(ctx, p)
	if err != nil {
		return nil, err
	}
	s.ProxyConfig = p
	s.ApplyCookies(ctx, cookies, expires)
	_, _ = page.Send(ctx, "Page.navigate", map[string]any{"url": s.engine.baseURL() + "/thread/new"}, 30*time.Second)

	loginWait := time.Duration(s.engine.cfg.LoginWait) * time.Second
	if loginWait <= 0 {
		loginWait = 60 * time.Second
	}
	if loginWait > 20*time.Second {
		firstWait := loginWait / 2
		if firstWait > 45*time.Second {
			firstWait = 45 * time.Second
		}
		if s.WaitWSReady(ctx, firstWait) {
			s.AccountID = accountID
			return page, nil
		}
		earlyBody := s.readBodySnippet(ctx)
		fastFail := (p != nil && proxyFailRe.MatchString(earlyBody)) || loginFailRe.MatchString(earlyBody)
		if !fastFail {
			restWait := loginWait - firstWait
			if restWait < 15*time.Second {
				restWait = 15 * time.Second
			}
			log.Printf("muse.ai 首轮导航 %.0fs 未就绪，正在重发 Page.navigate（剩余预算 %.0fs）...",
				firstWait.Seconds(), restWait.Seconds())
			_, _ = page.Send(ctx, "Page.navigate", map[string]any{"url": s.engine.baseURL() + "/thread/new"}, 30*time.Second)
			if s.WaitWSReady(ctx, restWait) {
				s.AccountID = accountID
				return page, nil
			}
		}
	} else if s.WaitWSReady(ctx, loginWait) {
		s.AccountID = accountID
		return page, nil
	}

	body := s.readBodySnippet(ctx)
	s.Close()
	if p != nil && proxyFailRe.MatchString(body) {
		return nil, &MuseProxyError{Msg: "账号代理浏览器连接失败，请检查节点或认证；未回退直连"}
	}
	if strings.Contains(body, "connecting...") {
		return nil, &MuseGenerationError{Msg: "页面网关连接超时 (Connecting...)，正在自动切换账号"}
	}
	if loginFailRe.MatchString(body) {
		return nil, &MuseAuthError{Msg: "会话已被 muse.ai 登出（可能被其它登录挤掉或触发风控），请用浏览器扩展重新导入 cookie"}
	}
	return nil, &MuseGenerationError{Msg: "muse.ai 页面加载超时（未出现聊天输入框），请检查服务器网络后重试；未确认会话失效"}
}

func (s *WorkerSession) readBodySnippet(ctx context.Context) string {
	if s.Page == nil {
		return ""
	}
	v, err := s.Page.JS(ctx, "document.body ? document.body.innerText.slice(0,1200) : ''", false, 8*time.Second)
	if err != nil {
		return ""
	}
	str, _ := v.(string)
	return strings.ToLower(str)
}

// Refresh forces a fresh page for the account.
func (s *WorkerSession) Refresh(ctx context.Context, cookies map[string]string, expires map[string]int64, accountID string) (*cdp.Client, error) {
	s.Close()
	return s.EnsurePage(ctx, cookies, expires, accountID)
}

const jsWaitWSReady = `(function(){
    if (document.readyState !== 'complete') return 'loading';
    if (!document.querySelector('textarea')) return 'no-ta';
    var h = document.querySelector('[data-hatch-shell-hydration-state]');
    if (h && h.getAttribute('data-hatch-shell-hydration-state') !== 'hydrated') return 'hydrating';
    var b = document.body ? (document.body.innerText || '') : '';
    if (b.indexOf('Connecting...') !== -1) return 'connecting';
    if (document.querySelector('textarea').disabled) return 'input-disabled';
    return 'ready';
})()`
