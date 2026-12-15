package api

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"muse2api/internal/engine"
	"muse2api/internal/proxy"
	"muse2api/internal/store"
	"muse2api/internal/thumbnails"
	"muse2api/internal/timing"
	"muse2api/internal/webhook"
)

const proxyTestReceiptTTL = 300 * time.Second

var (
	sha40Re      = regexp.MustCompile(`^[0-9a-f]{40}$`)
	maskTokenRe  = regexp.MustCompile(`x-access-token:[^@\s]+@`)
	trackedPaths = []string{
		"app.py", "engine.py", "store.py", "cdp.py", "config.py", "proxy.py",
		"generation_timing.py", "thumbnails.py", "GENERATION_QUEUE.md", "VERSION_REPORTING.md",
		"admin.html", "README.md", "version.json", "requirements.txt",
		"Dockerfile", "docker-compose.yml", ".env.example", ".gitignore",
		"LICENSE", "extension", "deploy", "tools", "web",
	}
)

func (s *Server) handleAdminStatus(w http.ResponseWriter, r *http.Request) {
	base := s.publicBase()
	baseURL := ""
	if base != "" {
		baseURL = base + "/v1"
	}
	mediaCount := 0
	if entries, err := os.ReadDir(s.Cfg.MediaDir()); err == nil {
		mediaCount = len(entries)
	}
	running := s.Engine != nil && s.Engine.IsBrowserRunning()
	var qSettings any = map[string]any{"queue_timeout": timing.DefaultQueueTimeout}
	if s.Runner.QueuePolicy != nil {
		qSettings = s.Runner.QueuePolicy.Settings()
	}
	WriteJSON(w, http.StatusOK, map[string]any{
		"accounts":          s.Store.ListAccounts(),
		"stats":             s.Store.Stats(),
		"generation_queue":  qSettings,
		"tasks":             s.Store.ListTasks(20),
		"media_count":       mediaCount,
		"browser_running":   running,
		"essential_cookies": store.EssentialCookies,
		"base_url":          baseURL,
		"config": map[string]any{
			"site":          s.Cfg.SiteURL,
			"cdp_port":      s.Cfg.CDPPort,
			"image_timeout": s.Cfg.ImageTimeout,
			"video_timeout": s.Cfg.VideoTimeout,
			"host":          s.Cfg.Host,
			"port":          s.Cfg.Port,
			"public_base":   base,
		},
	})
}

func (s *Server) handleGetGenerationQueue(w http.ResponseWriter, r *http.Request) {
	if s.Runner.QueuePolicy == nil {
		WriteJSON(w, http.StatusOK, timing.QueueSettings{QueueTimeout: timing.DefaultQueueTimeout})
		return
	}
	WriteJSON(w, http.StatusOK, s.Runner.QueuePolicy.Settings())
}

func (s *Server) handleSaveGenerationQueue(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		WriteError(w, r, http.StatusUnprocessableEntity, "读取请求失败", nil)
		return
	}
	qs, err := timing.ParseQueueSettings(raw)
	if err != nil {
		WriteError(w, r, http.StatusUnprocessableEntity, err.Error(), nil)
		return
	}
	if s.Runner.QueuePolicy != nil {
		if err := s.Runner.QueuePolicy.Save(qs); err != nil {
			WriteError(w, r, http.StatusInternalServerError, err.Error(), nil)
			return
		}
		WriteJSON(w, http.StatusOK, s.Runner.QueuePolicy.Settings())
		return
	}
	WriteJSON(w, http.StatusOK, qs)
}

func (s *Server) handleListAccounts(w http.ResponseWriter, r *http.Request) {
	WriteJSON(w, http.StatusOK, map[string]any{
		"accounts": s.Store.ListAccounts(),
		"stats":    s.Store.Stats(),
	})
}

func (s *Server) handleAddAccount(w http.ResponseWriter, r *http.Request) {
	var req AccountRequest
	if err := decodeJSON(r, &req); err != nil {
		writeHTTPError(w, r, err)
		return
	}
	var proxyCfg *proxy.Config
	if req.Proxy != nil {
		var err error
		proxyCfg, err = req.Proxy.ToConfig(nil)
		if err != nil {
			writeHTTPError(w, r, err)
			return
		}
	}

	var added []map[string]any
	var seen []map[string]string

	if req.Batch != nil && *req.Batch != "" {
		for _, entry := range ParseBatch(*req.Batch) {
			acc := s.Store.AddAccount(entry.Cookies, entry.Label, nil)
			seen = append(seen, entry.Cookies)
			added = append(added, map[string]any{
				"id":           acc["id"],
				"label":        acc["label"],
				"cookie_count": len(entry.Cookies),
				"expires_at":   acc["expires_at"],
			})
		}
	}

	cookies := make(map[string]string, len(req.Cookies))
	for k, v := range req.Cookies {
		cookies[k] = v
	}
	if req.CookieHeader != nil && *req.CookieHeader != "" {
		for k, v := range ParseCookieText(*req.CookieHeader) {
			cookies[k] = v
		}
	}
	if len(cookies) > 0 {
		acc := s.Store.AddAccount(cookies, req.Label, req.Expires)
		seen = append(seen, cookies)
		added = append(added, map[string]any{
			"id":           acc["id"],
			"label":        acc["label"],
			"cookie_count": len(cookies),
			"expires_at":   acc["expires_at"],
		})
	}

	if len(added) == 0 {
		WriteError(w, r, http.StatusBadRequest, "未解析到任何 cookie，请检查格式", nil)
		return
	}

	if proxyCfg != nil {
		pm := proxyConfigToMap(proxyCfg)
		for _, item := range added {
			if aid, _ := item["id"].(string); aid != "" {
				s.Store.UpdateAccount(aid, map[string]any{"proxy": pm})
			}
		}
	}

	missing := []string{}
	for _, ess := range store.EssentialCookies {
		found := false
		for _, ck := range seen {
			if _, ok := ck[ess]; ok {
				found = true
				break
			}
		}
		if !found {
			missing = append(missing, ess)
		}
	}
	warning := ""
	if len(missing) > 0 {
		warning = fmt.Sprintf("缺少核心 cookie：%s，该账号可能无法生成", strings.Join(missing, ", "))
	}
	WriteJSON(w, http.StatusOK, map[string]any{
		"added":             added,
		"count":             len(added),
		"essential_missing": missing,
		"warning":           warning,
	})
}

func proxyTestIdentity(p *proxy.Config, cookies map[string]string) string {
	pm := map[string]any{}
	if p != nil && p.Server != "" {
		pm = proxyConfigToMap(p)
	}
	if cookies == nil {
		cookies = map[string]string{}
	}
	b, _ := json.Marshal(map[string]any{
		"proxy":   pm,
		"cookies": cookies,
	})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func proxyConfigToMap(p *proxy.Config) map[string]any {
	if p == nil || p.Server == "" {
		return map[string]any{}
	}
	b, _ := json.Marshal(p)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	return m
}

func proxyConfigsEqual(a, b *proxy.Config) bool {
	if (a == nil || a.Server == "") && (b == nil || b.Server == "") {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.Server == b.Server && a.Username == b.Username && a.Password == b.Password
}

func (s *Server) handlePatchAccount(w http.ResponseWriter, r *http.Request) {
	aid := chi.URLParam(r, "aid")
	var req AccountPatch
	if err := decodeJSON(r, &req); err != nil {
		writeHTTPError(w, r, err)
		return
	}

	var acc map[string]any
	err := s.Runner.Pool.WithLock(func(isBusy func(string) bool) error {
		existing := s.Store.GetAccount(aid)
		if existing == nil {
			return NewHTTPError(http.StatusNotFound, "账号不存在")
		}

		changes := map[string]any{}
		nullKeys := map[string]bool{}
		if req.Label.Set && req.Label.Valid {
			changes["label"] = req.Label.Value
		}
		if req.Enabled.Set && req.Enabled.Valid {
			changes["enabled"] = req.Enabled.Value
		}

		if req.Proxy.Set {
			if isBusy(aid) {
				return NewHTTPError(http.StatusConflict, "账号正在执行任务或检测，请稍后再修改代理")
			}
			prevProxy := accountProxyConfig(existing)
			var nextProxy *proxy.Config
			if req.Proxy.Valid {
				var err error
				nextProxy, err = req.Proxy.Value.ToConfig(prevProxy)
				if err != nil {
					return err
				}
			}
			if !proxyConfigsEqual(nextProxy, prevProxy) {
				changes["proxy"] = proxyConfigToMap(nextProxy)
				changes["synced_at"] = 0
				changes["last_keepalive"] = 0
				changes["checked_at"] = 0
				changes["proxy_status"] = map[string]any{}
				nullKeys["ok"] = true
				changes["note"] = "代理已修改，请重新测试"

				s.proxyReceiptMu.Lock()
				receipt, ok := s.proxyReceipts[aid]
				delete(s.proxyReceipts, aid)
				s.proxyReceiptMu.Unlock()

				if nextProxy != nil && ok && time.Since(receipt.At) <= proxyTestReceiptTTL &&
					receipt.Identity == proxyTestIdentity(nextProxy, accountCookies(existing)) {
					cp := make(map[string]any, len(receipt.Result))
					for k, v := range receipt.Result {
						cp[k] = v
					}
					changes["proxy_status"] = cp
					changes["note"] = "代理配置已保存，账号浏览器状态待测试"
				}
				s.Runner.lastRenewMu.Lock()
				delete(s.Runner.lastHTTPRenew, aid)
				s.Runner.lastRenewMu.Unlock()
			} else {
				s.proxyReceiptMu.Lock()
				delete(s.proxyReceipts, aid)
				s.proxyReceiptMu.Unlock()
			}
		}

		acc = s.Store.UpdateAccountWithNulls(aid, changes, nullKeys)
		return nil
	})
	if err != nil {
		writeHTTPError(w, r, err)
		return
	}
	if s.Webhooks != nil {
		s.Webhooks.Reconcile()
	}
	WriteJSON(w, http.StatusOK, store.PublicAccount(acc))
}

func (s *Server) handleTestAccountProxy(w http.ResponseWriter, r *http.Request) {
	aid := chi.URLParam(r, "aid")
	var req *ProxyTestRequest
	if r.Body != nil {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
			var parsed ProxyTestRequest
			if err := json.Unmarshal(trimmed, &parsed); err != nil {
				WriteError(w, r, http.StatusUnprocessableEntity, "请求参数校验失败："+err.Error(), nil)
				return
			}
			req = &parsed
		}
	}

	var result map[string]any
	err := s.Runner.AccountOperation(aid, func(acc map[string]any, _ *engine.WorkerSession) error {
		var p *proxy.Config
		if req != nil {
			var perr error
			p, perr = req.Proxy.ToConfig(accountProxyConfig(acc))
			if perr != nil {
				return perr
			}
		} else {
			p = accountProxyConfig(acc)
		}
		if p == nil || p.Server == "" {
			return NewHTTPError(http.StatusBadRequest, "请输入代理链接或先保存该账号的代理")
		}
		identity := proxyTestIdentity(p, accountCookies(acc))
		res := map[string]any{
			"ok":               false,
			"proxy_configured": true,
			"proxy_reachable":  false,
			"exit_ip":          nil,
			"session_ok":       nil,
			"workspace_status": nil,
		}

		if err := s.runProxyTestCheck(r.Context(), aid, acc, p, res); err != nil {
			res["message"] = err.Error()
		}

		recorded := make(map[string]any, len(res)+1)
		for k, v := range res {
			recorded[k] = v
		}
		recorded["checked_at"] = time.Now().Unix()

		testedSaved := false
		current := s.Store.GetAccount(aid)
		if current != nil && identity == proxyTestIdentity(p, accountCookies(current)) {
			s.proxyReceiptMu.Lock()
			s.proxyReceipts[aid] = proxyTestReceipt{
				Identity: identity,
				At:       time.Now(),
				Result:   recorded,
			}
			s.proxyReceiptMu.Unlock()
			testedSaved = proxyConfigsEqual(p, accountProxyConfig(current))
			if testedSaved {
				s.Store.UpdateAccount(aid, map[string]any{"proxy_status": recorded})
			}
		}
		res["tested_saved_proxy"] = testedSaved
		result = res
		return nil
	})
	if err != nil {
		writeHTTPError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, result)
}

func (s *Server) runProxyTestCheck(ctx context.Context, aid string, acc map[string]any, p *proxy.Config, res map[string]any) error {
	tr, err := proxy.NewHTTPTransport(p)
	if err != nil {
		return errors.New("代理出口检测失败，请检查代理地址、认证和网络")
	}
	client := &http.Client{
		Transport: tr,
		Timeout:   15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.ipify.org?format=json", nil)
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("代理出口检测失败，请检查代理地址、认证和网络")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New("代理出口检测未成功，请检查代理连接或认证")
	}
	var ipBody struct {
		IP string `json:"ip"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&ipBody); err != nil {
		return errors.New("代理出口检测失败，请检查代理地址、认证和网络")
	}
	parsedIP := net.ParseIP(strings.TrimSpace(ipBody.IP))
	if parsedIP == nil {
		return errors.New("代理出口检测失败，请检查代理地址、认证和网络")
	}
	res["exit_ip"] = parsedIP.String()
	res["proxy_reachable"] = true

	checked, err := s.Engine.RenewSessionHTTP(ctx, accountCookies(acc), accountCookiesExp(acc), false, p, true)
	if err != nil {
		var authErr *engine.MuseAuthError
		if errors.As(err, &authErr) {
			res["session_ok"] = false
			res["message"] = "代理可连接，但 Muse 会话认证失败，请重新导入 Cookie"
			return nil
		}
		var proxyErr *engine.MuseProxyError
		if errors.As(err, &proxyErr) {
			res["message"] = proxyErr.Error()
			return nil
		}
		var unavail *engine.MuseSessionUnavailable
		if errors.As(err, &unavail) {
			s.Runner.PersistSessionCookies(aid, unavail.Cookies, unavail.CookiesExp)
			res["session_ok"] = false
			res["message"] = unavail.Error()
			return nil
		}
		res["session_ok"] = false
		res["message"] = err.Error()
		return nil
	}
	res["ok"] = true
	res["session_ok"] = true
	res["workspace_status"] = checked.Status
	res["message"] = "代理出口与 Muse 会话检查通过；生成能力请使用账号测试和实际任务验证"
	return nil
}

func (s *Server) handleDeleteAccount(w http.ResponseWriter, r *http.Request) {
	aid := chi.URLParam(r, "aid")
	if !s.Store.DeleteAccount(aid) {
		WriteError(w, r, http.StatusNotFound, "账号不存在", nil)
		return
	}
	s.proxyReceiptMu.Lock()
	delete(s.proxyReceipts, aid)
	s.proxyReceiptMu.Unlock()
	if s.Webhooks != nil {
		s.Webhooks.Reconcile()
	}
	WriteJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": aid})
}

type webhookSaveRequest struct {
	Enabled         bool     `json:"enabled"`
	URL             string   `json:"url"`
	Secret          string   `json:"secret"`
	ClearSecret     bool     `json:"clear_secret"`
	Events          []string `json:"events"`
	PollIntervalSec int      `json:"poll_interval_sec"`
}

func (s *Server) handleSaveAccountWebhook(w http.ResponseWriter, r *http.Request) {
	aid := chi.URLParam(r, "aid")
	existing := s.Store.GetAccount(aid)
	if existing == nil {
		WriteError(w, r, http.StatusNotFound, "账号不存在", nil)
		return
	}

	var req webhookSaveRequest
	if err := decodeJSON(r, &req); err != nil {
		writeHTTPError(w, r, err)
		return
	}

	prevCfg := webhook.ParseConfig(existing["webhook"])
	nextCfg, err := webhook.ValidateAndNormalize(webhook.Config{
		Enabled:         req.Enabled,
		URL:             req.URL,
		Secret:          req.Secret,
		Events:          req.Events,
		PollIntervalSec: req.PollIntervalSec,
	}, prevCfg.Secret, req.ClearSecret)
	if err != nil {
		WriteError(w, r, http.StatusBadRequest, err.Error(), nil)
		return
	}

	updated := s.Store.UpdateAccount(aid, map[string]any{
		"webhook": nextCfg.ToMap(),
	})
	if s.Webhooks != nil {
		s.Webhooks.Reconcile()
	}
	WriteJSON(w, http.StatusOK, store.PublicAccount(updated))
}

type webhookTestRequest struct {
	URL         string `json:"url"`
	Secret      string `json:"secret"`
	ClearSecret bool   `json:"clear_secret"`
}

func (s *Server) handleTestAccountWebhook(w http.ResponseWriter, r *http.Request) {
	aid := chi.URLParam(r, "aid")
	acc := s.Store.GetAccount(aid)
	if acc == nil {
		WriteError(w, r, http.StatusNotFound, "账号不存在", nil)
		return
	}

	var req webhookTestRequest
	if r.Body != nil {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
			if err := json.Unmarshal(trimmed, &req); err != nil {
				WriteError(w, r, http.StatusUnprocessableEntity, "请求参数校验失败："+err.Error(), nil)
				return
			}
		}
	}

	saved := webhook.ParseConfig(acc["webhook"])
	targetURL := strings.TrimSpace(req.URL)
	if targetURL == "" {
		targetURL = saved.URL
	}
	if targetURL == "" {
		WriteError(w, r, http.StatusBadRequest, "请先填写 Webhook URL", nil)
		return
	}
	if _, err := webhook.ValidateAndNormalize(webhook.Config{Enabled: true, URL: targetURL}, "", false); err != nil {
		WriteError(w, r, http.StatusBadRequest, err.Error(), nil)
		return
	}

	secret := strings.TrimSpace(req.Secret)
	if req.ClearSecret {
		secret = ""
	} else if secret == "" {
		secret = saved.Secret
	}

	label, _ := acc["label"].(string)
	if label == "" {
		label = aid
	}

	var disp *webhook.Dispatcher
	if s.Webhooks != nil {
		disp = s.Webhooks.Dispatcher()
	} else {
		disp = webhook.NewDispatcher()
	}

	res := disp.SendOnce(r.Context(), targetURL, secret, webhook.Payload{
		Event:        webhook.EventWebhookTest,
		AccountID:    aid,
		AccountLabel: label,
		Role:         "system",
		Content:      "Test webhook from Muse2API (" + label + ")",
		Timestamp:    time.Now().Unix(),
	})
	WriteJSON(w, http.StatusOK, res)
}

func (s *Server) handleWebhooksStatus(w http.ResponseWriter, r *http.Request) {
	var list []webhook.WatcherStatus
	if s.Webhooks != nil {
		list = s.Webhooks.Statuses()
	}
	if list == nil {
		list = []webhook.WatcherStatus{}
	}
	WriteJSON(w, http.StatusOK, map[string]any{
		"webhooks": list,
	})
}

func (s *Server) handleTestAccount(w http.ResponseWriter, r *http.Request) {
	aid := chi.URLParam(r, "aid")
	acc := s.Store.GetAccount(aid)
	if acc == nil {
		WriteError(w, r, http.StatusNotFound, "账号不存在", nil)
		return
	}
	if len(accountCookies(acc)) == 0 {
		WriteError(w, r, http.StatusBadRequest, "该账号没有 cookie", nil)
		return
	}

	if !s.Runner.GenLock.Acquire(r.Context(), 0) {
		WriteError(w, r, http.StatusServiceUnavailable, "等待测试并发槽位超时", nil)
		return
	}
	defer s.Runner.GenLock.Release()

	var res map[string]any
	err := s.Runner.AccountOperation(aid, func(selected map[string]any, sess *engine.WorkerSession) error {
		if err := s.Engine.Start(r.Context()); err != nil {
			s.Store.TouchKeepalive(aid, nil, "测试未确认（保留账号状态）: "+truncStr(err.Error(), 200))
			res = map[string]any{"ok": false, "message": truncStr(err.Error(), 200)}
			return nil
		}
		if _, err := sess.Refresh(r.Context(), accountCookies(selected), accountCookiesExp(selected), aid); err != nil {
			var authErr *engine.MuseAuthError
			if errors.As(err, &authErr) {
				s.Store.Mark(aid, false, truncStr(authErr.Error(), 200))
				res = map[string]any{"ok": false, "message": truncStr(authErr.Error(), 200)}
				return nil
			}
			s.Store.TouchKeepalive(aid, nil, "测试未确认（保留账号状态）: "+truncStr(err.Error(), 200))
			res = map[string]any{"ok": false, "message": truncStr(err.Error(), 200)}
			return nil
		}
		synced := s.Runner.SyncCookies(r.Context(), sess, aid)
		var quota any
		var quotaError any
		q, qerr := sess.Quota(r.Context(), accountCookies(selected), accountCookiesExp(selected), aid)
		if qerr != nil {
			quotaError = fmt.Sprintf("%T；额度缓存未更新", qerr)
		} else if found, _ := q["found"].(bool); found {
			q["checked_at"] = time.Now().Unix()
			s.Store.UpdateAccount(aid, map[string]any{"quota": q})
			quota = q
		} else {
			quotaError = "额度面板未读到有效数据；旧缓存未覆盖"
		}
		note := "会话有效"
		if quotaError != nil {
			note += "；额度读取失败"
		}
		s.Store.Mark(aid, true, note)
		res = map[string]any{
			"ok":          true,
			"message":     "会话有效，可正常生成",
			"synced":      synced,
			"quota":       quota,
			"quota_error": quotaError,
		}
		return nil
	})
	if err != nil {
		writeHTTPError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, res)
}

func (s *Server) handleUpdateAccountCookies(w http.ResponseWriter, r *http.Request) {
	aid := chi.URLParam(r, "aid")
	var payload struct {
		Cookies      map[string]string `json:"cookies"`
		CookieHeader string            `json:"cookie_header"`
		Expires      map[string]any    `json:"expires"`
	}
	if err := decodeJSON(r, &payload); err != nil {
		writeHTTPError(w, r, err)
		return
	}
	cookies := make(map[string]string, len(payload.Cookies))
	for k, v := range payload.Cookies {
		cookies[k] = v
	}
	if payload.CookieHeader != "" {
		for k, v := range ParseCookieText(payload.CookieHeader) {
			cookies[k] = v
		}
	}
	if len(cookies) == 0 {
		WriteError(w, r, http.StatusBadRequest, "未解析到 cookie", nil)
		return
	}
	exp := map[string]int64{}
	for k, v := range payload.Expires {
		if n := int64(asFloat(v)); n > 0 {
			exp[k] = n
		}
	}
	changes := map[string]any{
		"cookies":       cookies,
		"note":          "已更新 cookie",
		"expiry_anchor": time.Now().Unix(),
	}
	nullKeys := map[string]bool{"ok": true}
	if len(exp) > 0 {
		changes["cookies_exp"] = exp
	}
	acc := s.Store.UpdateAccountWithNulls(aid, changes, nullKeys)
	if acc == nil {
		WriteError(w, r, http.StatusNotFound, "账号不存在", nil)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"id":           aid,
		"cookie_count": len(cookies),
		"expires_at":   acc["expires_at"],
	})
}

func (s *Server) handleRelogin(w http.ResponseWriter, r *http.Request) {
	acc := s.Store.PickAccount(store.PickOptions{Rotate: true, RecordUse: true})
	if acc == nil {
		WriteError(w, r, http.StatusBadRequest, "没有可用账号", nil)
		return
	}
	aid, _ := acc["id"].(string)
	if !s.Runner.GenLock.Acquire(r.Context(), 0) {
		WriteError(w, r, http.StatusServiceUnavailable, "等待并发槽位超时", nil)
		return
	}
	defer s.Runner.GenLock.Release()

	err := s.Runner.AccountOperation(aid, func(selected map[string]any, sess *engine.WorkerSession) error {
		if err := s.Engine.Start(r.Context()); err != nil {
			return err
		}
		_, err := sess.Refresh(r.Context(), accountCookies(selected), accountCookiesExp(selected), aid)
		return err
	})
	if err != nil {
		var he *HTTPError
		if errors.As(err, &he) {
			writeHTTPError(w, r, he)
			return
		}
		WriteJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "account": aid})
}

func (s *Server) queryQuotaForAccount(w http.ResponseWriter, r *http.Request, aid string) {
	acc := s.Store.GetAccount(aid)
	if acc == nil {
		WriteError(w, r, http.StatusNotFound, "账号不存在", nil)
		return
	}
	if len(accountCookies(acc)) == 0 {
		WriteError(w, r, http.StatusBadRequest, "该账号没有 cookie", nil)
		return
	}
	if !s.Runner.GenLock.Acquire(r.Context(), 0) {
		WriteError(w, r, http.StatusServiceUnavailable, "等待并发槽位超时", nil)
		return
	}
	defer s.Runner.GenLock.Release()

	var quota map[string]any
	err := s.Runner.AccountOperation(aid, func(selected map[string]any, sess *engine.WorkerSession) error {
		if err := s.Engine.Start(r.Context()); err != nil {
			return err
		}
		q, err := sess.Quota(r.Context(), accountCookies(selected), accountCookiesExp(selected), aid)
		if err != nil {
			return err
		}
		if found, _ := q["found"].(bool); !found {
			return &engine.MuseGenerationError{Msg: "额度面板未读到有效数据；旧缓存未覆盖"}
		}
		q["checked_at"] = time.Now().Unix()
		s.Store.UpdateAccount(aid, map[string]any{"quota": q})
		quota = q
		return nil
	})
	if err != nil {
		var he *HTTPError
		if errors.As(err, &he) {
			writeHTTPError(w, r, he)
			return
		}
		var authErr *engine.MuseAuthError
		if errors.As(err, &authErr) {
			s.Store.Mark(aid, false, truncStr(authErr.Error(), 200))
			WriteError(w, r, http.StatusUnauthorized, authErr.Error(), nil)
			return
		}
		if isGenerationError(err) {
			WriteError(w, r, http.StatusBadGateway, err.Error(), nil)
			return
		}
		WriteError(w, r, http.StatusBadGateway, "额度查询失败: "+err.Error(), nil)
		return
	}
	WriteJSON(w, http.StatusOK, quota)
}

func (s *Server) handleQueryAccountQuota(w http.ResponseWriter, r *http.Request) {
	s.queryQuotaForAccount(w, r, chi.URLParam(r, "aid"))
}

func (s *Server) handleQueryAnyQuota(w http.ResponseWriter, r *http.Request) {
	acc := s.Store.PickAccount(store.PickOptions{Rotate: true, RecordUse: true})
	if acc == nil {
		WriteError(w, r, http.StatusBadRequest, "没有可用账号", nil)
		return
	}
	aid, _ := acc["id"].(string)
	s.queryQuotaForAccount(w, r, aid)
}

func (s *Server) handleGetAPIKey(w http.ResponseWriter, r *http.Request) {
	base := s.publicBase()
	baseURL, modelsURL := "", ""
	mediaTpl := "/v1/media/{name}"
	if base != "" {
		baseURL = base + "/v1"
		modelsURL = base + "/v1/models"
		mediaTpl = base + "/v1/media/{name}"
	}
	WriteJSON(w, http.StatusOK, map[string]any{
		"api_key":    s.Cfg.APIKey(),
		"base_url":   baseURL,
		"models_url": modelsURL,
		"media_url":  mediaTpl,
	})
}

func (s *Server) handleRotateAPIKey(w http.ResponseWriter, r *http.Request) {
	newKey := "m2a_" + randomHex(24)
	oldKey := s.Cfg.APIKey()
	s.Cfg.SetAPIKey(newKey)
	_ = s.Cfg.PersistEnv("MUSE2API_KEY", newKey)
	WriteJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"api_key":  newKey,
		"previous": oldKey,
		"message":  "已生成新 Key 并立即生效；旧 Key 已失效，请更新下游项目",
	})
}

func (s *Server) handleCookieHelper(w http.ResponseWriter, r *http.Request) {
	download := 0
	if r.URL.Query().Has("download") {
		n, err := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("download")))
		if err != nil {
			WriteError(w, r, http.StatusUnprocessableEntity, "请求参数校验失败：download must be an integer", nil)
			return
		}
		download = n
	}
	p := filepath.Join(s.BaseDir, "tools", "get_muse_cookie.py")
	fi, err := os.Stat(p)
	if err != nil || fi.IsDir() {
		WriteError(w, r, http.StatusNotFound, "助手脚本缺失", nil)
		return
	}
	w.Header().Set("Content-Type", "text/x-python")
	if download != 0 {
		w.Header().Set("Content-Disposition", `attachment; filename="get_muse_cookie.py"`)
	}
	http.ServeFile(w, r, p)
}

func (s *Server) handleExtensionZip(w http.ResponseWriter, r *http.Request) {
	src := filepath.Join(s.BaseDir, "extension")
	fi, err := os.Stat(src)
	if err != nil || !fi.IsDir() {
		WriteError(w, r, http.StatusNotFound, "扩展目录缺失", nil)
		return
	}
	var relFiles []string
	_ = filepath.WalkDir(src, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(src, path)
		if err == nil {
			relFiles = append(relFiles, filepath.ToSlash(rel))
		}
		return nil
	})
	sort.Strings(relFiles)

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, rel := range relFiles {
		full := filepath.Join(src, filepath.FromSlash(rel))
		data, err := os.ReadFile(full)
		if err != nil {
			continue
		}
		fw, err := zw.Create("muse2api-extension/" + rel)
		if err != nil {
			continue
		}
		_, _ = fw.Write(data)
	}
	_ = zw.Close()

	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="muse2api-extension.zip"`)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

func (s *Server) handleExtensionFiles(w http.ResponseWriter, r *http.Request) {
	src := filepath.Join(s.BaseDir, "extension")
	fi, err := os.Stat(src)
	if err != nil || !fi.IsDir() {
		WriteError(w, r, http.StatusNotFound, "扩展目录缺失", nil)
		return
	}
	files := []string{}
	_ = filepath.WalkDir(src, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return nil
		}
		if rel, err := filepath.Rel(src, path); err == nil {
			files = append(files, filepath.ToSlash(rel))
		}
		return nil
	})
	sort.Strings(files)
	WriteJSON(w, http.StatusOK, map[string]any{"files": files})
}

func (s *Server) handleAdminTasks(w http.ResponseWriter, r *http.Request) {
	limit := 50
	if r.URL.Query().Has("limit") {
		n, err := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("limit")))
		if err != nil {
			WriteError(w, r, http.StatusUnprocessableEntity, "请求参数校验失败：limit must be an integer", nil)
			return
		}
		if n >= 0 {
			limit = n
		}
	}
	WriteJSON(w, http.StatusOK, map[string]any{"tasks": s.Store.ListTasks(limit)})
}

func (s *Server) handleDeleteTask(w http.ResponseWriter, r *http.Request) {
	tid := chi.URLParam(r, "tid")
	if !s.Store.DeleteTask(tid) {
		WriteError(w, r, http.StatusNotFound, "任务不存在", nil)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{"deleted": true})
}

func (s *Server) handleClearTasks(w http.ResponseWriter, r *http.Request) {
	var payload struct {
		Keep int `json:"keep"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&payload)
	}
	WriteJSON(w, http.StatusOK, map[string]any{"removed": s.Store.ClearTasks(payload.Keep)})
}

func (s *Server) handleAdminMedia(w http.ResponseWriter, r *http.Request) {
	dir := s.Cfg.MediaDir()
	items := []map[string]any{}
	if entries, err := os.ReadDir(dir); err == nil {
		for _, ent := range entries {
			if ent.IsDir() {
				continue
			}
			name := ent.Name()
			info, err := ent.Info()
			if err != nil {
				continue
			}
			ext := strings.ToLower(filepath.Ext(name))
			_, isVideo := thumbnails.VideoFormats[ext]
			kind := "image"
			if isVideo {
				kind = "video"
			}
			item := map[string]any{
				"name":  name,
				"url":   s.mediaURL(name),
				"bytes": info.Size(),
				"mtime": info.ModTime().Unix(),
				"kind":  kind,
			}
			if isVideo {
				item["thumbnail_url"] = fmt.Sprintf("/v1/media/%s/thumbnail?v=%s", url.PathEscape(name), thumbnails.SourceVersion(info))
			}
			items = append(items, item)
		}
	}
	sort.Slice(items, func(i, j int) bool {
		return asFloat(items[i]["mtime"]) > asFloat(items[j]["mtime"])
	})
	WriteJSON(w, http.StatusOK, map[string]any{"media": items, "count": len(items)})
}

func (s *Server) handleDeleteMediaBatch(w http.ResponseWriter, r *http.Request) {
	var payload map[string]any
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&payload)
	}
	var names []any
	if rawNames, exists := payload["names"]; exists {
		switch v := rawNames.(type) {
		case string:
			names = []any{v}
		case []any:
			names = v
		default:
			WriteError(w, r, http.StatusBadRequest, "names 必须是文件名数组", nil)
			return
		}
	}
	dir := s.Cfg.MediaDir()
	removed := 0
	errs := []string{}
	for _, rawName := range names {
		name, ok := rawName.(string)
		if !ok || strings.Contains(name, "/") || strings.Contains(name, "\\") || strings.Contains(name, "..") {
			errs = append(errs, fmt.Sprintf("非法文件名: %v", rawName))
			continue
		}
		p := filepath.Join(dir, name)
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			if err := os.Remove(p); err != nil {
				errs = append(errs, fmt.Sprintf("%s: %v", name, err))
			} else {
				thumbnails.ClearThumbnail(s.Cfg.ThumbnailsDir(), name)
				removed++
			}
		}
	}
	WriteJSON(w, http.StatusOK, map[string]any{"removed": removed, "errors": errs})
}

func (s *Server) handleDeleteSingleMedia(w http.ResponseWriter, r *http.Request) {
	name, err := decodeURLParam(r, "name")
	if err != nil || strings.Contains(name, "/") || strings.Contains(name, "\\") || strings.Contains(name, "..") {
		WriteError(w, r, http.StatusBadRequest, "非法文件名", nil)
		return
	}
	p := filepath.Join(s.Cfg.MediaDir(), name)
	fi, err := os.Stat(p)
	if err != nil || fi.IsDir() {
		WriteError(w, r, http.StatusNotFound, "文件不存在", nil)
		return
	}
	if err := os.Remove(p); err != nil {
		WriteError(w, r, http.StatusInternalServerError, fmt.Sprintf("删除失败: %v", err), nil)
		return
	}
	thumbnails.ClearThumbnail(s.Cfg.ThumbnailsDir(), name)
	WriteJSON(w, http.StatusOK, map[string]any{"status": "ok", "deleted": name})
}

// ---- Keepalive handlers (core loops live in daemon.go) ----

func (s *Server) handleTriggerKeepaliveAll(w http.ResponseWriter, r *http.Request) {
	force := true
	switch strings.ToLower(strings.TrimSpace(r.URL.Query().Get("force"))) {
	case "false", "0", "no", "off", "f", "n":
		force = false
	}
	s.keepaliveMu.Lock()
	running := s.keepaliveState.Running
	s.keepaliveMu.Unlock()
	if running {
		WriteJSON(w, http.StatusOK, map[string]any{"status": "busy", "message": "保活任务正在执行中，请稍候"})
		return
	}
	WriteJSON(w, http.StatusOK, s.RunKeepaliveAll(r.Context(), force))
}

func (s *Server) handleTriggerKeepaliveSingle(w http.ResponseWriter, r *http.Request) {
	aid := chi.URLParam(r, "aid")
	WriteJSON(w, http.StatusOK, s.ProbeAccountSync(r.Context(), aid, false))
}

func (s *Server) handleKeepaliveStatus(w http.ResponseWriter, r *http.Request) {
	s.keepaliveMu.Lock()
	st := s.keepaliveState
	s.keepaliveMu.Unlock()
	WriteJSON(w, http.StatusOK, st)
}

// ---- Update / Repo handlers ----

func (s *Server) readEnvKey(key string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	data, err := os.ReadFile(filepath.Join(s.Cfg.BaseDir, ".env"))
	if err != nil {
		return ""
	}
	prefix := key + "="
	for _, ln := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(ln)
		if strings.HasPrefix(trimmed, prefix) {
			return strings.TrimSpace(strings.TrimPrefix(trimmed, prefix))
		}
	}
	return ""
}

func (s *Server) readLocalVersion() map[string]any {
	data, err := os.ReadFile(filepath.Join(s.BaseDir, "version.json"))
	if err == nil {
		var obj map[string]any
		if json.Unmarshal(data, &obj) == nil && obj != nil {
			return obj
		}
	}
	return map[string]any{"version": "1.5.0", "highlights": []any{}}
}

func (s *Server) installedSHAFile() string {
	return filepath.Join(s.Cfg.DataDir(), ".installed_sha")
}

func (s *Server) runGit(ctx context.Context, timeout time.Duration, args ...string) (string, string, error) {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	fullArgs := append([]string{"-c", "safe.directory=" + s.BaseDir}, args...)
	cmd := exec.CommandContext(cctx, "git", fullArgs...)
	cmd.Dir = s.BaseDir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

func (s *Server) ensureGitRepo(ctx context.Context, token string) {
	gitDir := filepath.Join(s.BaseDir, ".git")
	remoteURL := s.repoURL + ".git"
	if token != "" {
		remoteURL = fmt.Sprintf("https://x-access-token:%s@github.com/%s.git", token, s.repoSlug)
	}
	if fi, err := os.Stat(gitDir); err != nil || !fi.IsDir() {
		_, _, _ = s.runGit(ctx, 30*time.Second, "init", "-b", "main")
		_, _, _ = s.runGit(ctx, 30*time.Second, "remote", "add", "origin", remoteURL)
	} else {
		_, _, _ = s.runGit(ctx, 30*time.Second, "remote", "set-url", "origin", remoteURL)
	}
	_, _, _ = s.runGit(ctx, 15*time.Second, "config", "user.name", "czg86389-hub")
	_, _, _ = s.runGit(ctx, 15*time.Second, "config", "user.email", "czg86389-hub@users.noreply.github.com")
}

// CheckUpdateSync queries local version/SHA and remote GitHub commits/version.json.
func (s *Server) CheckUpdateSync(ctx context.Context, force bool) map[string]any {
	s.updateMu.Lock()
	if !force && s.updateCache.Data != nil && time.Since(s.updateCache.TS) < 90*time.Second {
		cached := s.updateCache.Data
		s.updateMu.Unlock()
		return cached
	}
	s.updateMu.Unlock()

	local := s.readLocalVersion()
	localVersion := "unknown"
	if v, ok := local["version"].(string); ok && v != "" {
		localVersion = v
	}
	localSHA := ""
	if s.Cfg != nil {
		localSHA = strings.TrimSpace(s.Cfg.BuildSHA)
	}
	if localSHA == "" {
		localSHA = strings.TrimSpace(os.Getenv("MUSE2API_BUILD_SHA"))
	}
	_, gitErr := os.Stat(filepath.Join(s.BaseDir, ".git"))
	hasGit := gitErr == nil
	if localSHA == "" && hasGit {
		if out, _, err := s.runGit(ctx, 15*time.Second, "rev-parse", "HEAD"); err == nil {
			localSHA = strings.TrimSpace(out)
		}
	}
	if localSHA == "" {
		if b, err := os.ReadFile(s.installedSHAFile()); err == nil {
			localSHA = strings.TrimSpace(string(b))
		}
	}
	if len(localSHA) > 7 {
		localSHA = localSHA[:7]
	}

	localDirty := false
	if hasGit {
		args := append([]string{"status", "--porcelain", "--"}, trackedPaths...)
		if out, _, err := s.runGit(ctx, 15*time.Second, args...); err == nil && strings.TrimSpace(out) != "" {
			localDirty = true
		}
	}

	var remoteVersion, remoteSHA, remoteCommit, remoteMsg, remoteTime string
	commits := []map[string]any{}
	highlights := []any{}
	highlightsEN := []any{}
	errs := []string{}

	client := &http.Client{Timeout: 6 * time.Second}
	token := s.readEnvKey("GITHUB_TOKEN")

	reqCommits, _ := http.NewRequestWithContext(ctx, http.MethodGet,
		fmt.Sprintf("https://api.github.com/repos/%s/commits?sha=%s&per_page=5", s.repoSlug, url.QueryEscape(s.repoRef)), nil)
	reqCommits.Header.Set("Accept", "application/vnd.github+json")
	reqCommits.Header.Set("User-Agent", "muse2api-updater")
	if token != "" {
		reqCommits.Header.Set("Authorization", "Bearer "+token)
	}
	if resp, err := client.Do(reqCommits); err == nil && resp.StatusCode == http.StatusOK {
		var rawCommits []map[string]any
		if json.NewDecoder(resp.Body).Decode(&rawCommits) == nil {
			if len(rawCommits) > 0 {
				remoteCommit, _ = rawCommits[0]["sha"].(string)
				for _, c := range rawCommits {
					sha, _ := c["sha"].(string)
					shortSHA := sha
					if len(shortSHA) > 7 {
						shortSHA = shortSHA[:7]
					}
					info, _ := c["commit"].(map[string]any)
					msg, _ := info["message"].(string)
					msg = strings.SplitN(msg, "\n", 2)[0]
					committer, _ := info["committer"].(map[string]any)
					dt, _ := committer["date"].(string)
					htmlURL, _ := c["html_url"].(string)
					if htmlURL == "" {
						htmlURL = s.repoURL
					}
					commits = append(commits, map[string]any{
						"sha":     shortSHA,
						"message": msg,
						"date":    dt,
						"url":     htmlURL,
					})
				}
				if len(commits) > 0 {
					remoteSHA, _ = commits[0]["sha"].(string)
					remoteMsg, _ = commits[0]["message"].(string)
					remoteTime, _ = commits[0]["date"].(string)
				}
			}
		} else {
			errs = append(errs, "远端提交读取失败")
		}
		_ = resp.Body.Close()
	} else {
		if resp != nil {
			_ = resp.Body.Close()
		}
		errs = append(errs, "远端提交读取失败")
	}

	refForVer := remoteCommit
	if refForVer == "" {
		refForVer = s.repoRef
	}
	reqVer, _ := http.NewRequestWithContext(ctx, http.MethodGet,
		fmt.Sprintf("https://raw.githubusercontent.com/%s/%s/version.json", s.repoSlug, url.PathEscape(refForVer)), nil)
	if resp, err := client.Do(reqVer); err == nil && resp.StatusCode == http.StatusOK {
		var remote map[string]any
		if json.NewDecoder(resp.Body).Decode(&remote) == nil {
			remoteVersion, _ = remote["version"].(string)
			if hl, ok := remote["highlights"].([]any); ok {
				highlights = hl
			}
			if hlEn, ok := remote["highlights_en"].([]any); ok {
				highlightsEN = hlEn
			}
		} else {
			errs = append(errs, "远端版本文件读取失败")
		}
		_ = resp.Body.Close()
	} else {
		if resp != nil {
			_ = resp.Body.Close()
		}
		errs = append(errs, "远端版本文件读取失败")
	}

	verified := localSHA != "" && remoteSHA != "" && remoteVersion != ""
	hasUpdate := (localSHA != "" && remoteSHA != "" && localSHA != remoteSHA) ||
		(remoteVersion != "" && localVersion != remoteVersion)
	var upToDate any
	if verified {
		upToDate = !hasUpdate && !localDirty
	}

	data := map[string]any{
		"repo_url":           s.repoURL,
		"repo_ref":           s.repoRef,
		"has_git":            hasGit,
		"local_version":      localVersion,
		"local_sha":          localSHA,
		"remote_version":     remoteVersion,
		"remote_sha":         remoteSHA,
		"remote_commit":      remoteCommit,
		"remote_msg":         remoteMsg,
		"remote_time":        remoteTime,
		"has_update":         hasUpdate,
		"up_to_date":         upToDate,
		"local_dirty":        localDirty,
		"check_error":        strings.Join(errs, "; "),
		"managed_deployment": s.managedDeployment,
		"highlights":         highlights,
		"highlights_en":      highlightsEN,
		"recent_commits":     commits,
		"checked_at":         time.Now().Unix(),
	}

	s.updateMu.Lock()
	s.updateCache = updateCacheEntry{TS: time.Now(), Data: data}
	s.updateMu.Unlock()
	return data
}

func parseQueryBool(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on", "t", "y":
		return true
	default:
		return false
	}
}

func (s *Server) handleCheckUpdate(w http.ResponseWriter, r *http.Request) {
	force := parseQueryBool(r.URL.Query().Get("force"))
	WriteJSON(w, http.StatusOK, s.CheckUpdateSync(r.Context(), force))
}

func (s *Server) handleUpgradeNow(w http.ResponseWriter, r *http.Request) {
	var payload struct {
		Restart *bool `json:"restart"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&payload)
	}
	if s.managedDeployment {
		WriteError(w, r, http.StatusConflict, "此实例通过镜像部署，请从配置的仓库分支构建并更新容器", nil)
		return
	}
	if s.Runner.GenLock.Locked() {
		WriteError(w, r, http.StatusConflict, "仍有任务排队或运行，请等待任务完成后更新", nil)
		return
	}
	for _, t := range s.Store.AllTasks() {
		if t["status"] == "queued" || t["status"] == "processing" {
			WriteError(w, r, http.StatusConflict, "仍有任务排队或运行，请等待任务完成后更新", nil)
			return
		}
	}

	chk := s.CheckUpdateSync(r.Context(), true)
	target, _ := chk["remote_commit"].(string)
	if !sha40Re.MatchString(target) {
		WriteError(w, r, http.StatusBadGateway, "无法确认远端目标提交，未执行更新", nil)
		return
	}

	upgradedVia := ""
	s.ensureGitRepo(r.Context(), s.readEnvKey("GITHUB_TOKEN"))
	gitOK := true
	for _, cmd := range [][]string{
		{"fetch", "origin", s.repoRef},
		{"checkout", "-f", target, "--", "."},
		{"reset", "--mixed", target},
	} {
		if _, _, err := s.runGit(r.Context(), 45*time.Second, cmd...); err != nil {
			gitOK = false
			break
		}
	}
	if gitOK {
		upgradedVia = "git"
	} else {
		client := &http.Client{Timeout: 60 * time.Second}
		dlReq, err := http.NewRequestWithContext(r.Context(), http.MethodGet, fmt.Sprintf("https://codeload.github.com/%s/tar.gz/%s", s.repoSlug, target), nil)
		var resp *http.Response
		if err == nil {
			resp, err = client.Do(dlReq)
		}
		if err != nil || resp.StatusCode != http.StatusOK {
			code := 0
			if resp != nil {
				code = resp.StatusCode
				_ = resp.Body.Close()
			}
			WriteError(w, r, http.StatusBadGateway, fmt.Sprintf("下载更新包失败 (HTTP %d)", code), nil)
			return
		}
		gz, err := gzip.NewReader(resp.Body)
		if err != nil {
			_ = resp.Body.Close()
			WriteError(w, r, http.StatusBadGateway, "解压更新包失败", nil)
			return
		}
		tr := tar.NewReader(gz)
		for {
			hdr, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				break
			}
			parts := strings.SplitN(hdr.Name, "/", 2)
			if len(parts) < 2 || parts[1] == "" {
				continue
			}
			rel := filepath.ToSlash(parts[1])
			if strings.HasPrefix(rel, "/") || strings.Contains("/"+rel+"/", "/../") ||
				rel == ".env" || strings.HasPrefix(rel, "data/") || strings.HasPrefix(rel, ".git/") {
				continue
			}
			dst := filepath.Join(s.BaseDir, filepath.FromSlash(rel))
			if hdr.Typeflag == tar.TypeDir {
				_ = os.MkdirAll(dst, 0o755)
			} else if hdr.Typeflag == tar.TypeReg || hdr.Typeflag == tar.TypeRegA {
				_ = os.MkdirAll(filepath.Dir(dst), 0o755)
				if f, err := os.Create(dst); err == nil {
					_, _ = io.Copy(f, tr)
					_ = f.Close()
				}
			}
		}
		_ = gz.Close()
		_ = resp.Body.Close()
		upgradedVia = "tarball"
	}

	_ = os.WriteFile(s.installedSHAFile(), []byte(target), 0o644)
	s.updateMu.Lock()
	s.updateCache.TS = time.Time{}
	s.updateMu.Unlock()

	status := s.CheckUpdateSync(r.Context(), true)
	status["local_sha"] = target[:7]
	remSHA, _ := status["remote_sha"].(string)
	hasUpd := remSHA != "" && remSHA != target[:7]
	status["has_update"] = hasUpd
	if remSHA != "" {
		status["up_to_date"] = !hasUpd
	} else {
		status["up_to_date"] = nil
	}

	restart := true
	if payload.Restart != nil {
		restart = *payload.Restart
	}
	if restart {
		go func() {
			time.Sleep(500 * time.Millisecond)
			if s.Engine != nil {
				s.Engine.Stop()
			}
			os.Exit(0)
		}()
	}

	WriteJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"via":           upgradedVia,
		"installed_sha": target,
		"message":       fmt.Sprintf("已安装版本 %v (%s)", s.readLocalVersion()["version"], target[:7]),
		"status":        status,
	})
}

func (s *Server) handleRepoPush(w http.ResponseWriter, r *http.Request) {
	var payload struct {
		Message     string `json:"message"`
		GitHubToken string `json:"github_token"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&payload)
	}
	msg := strings.TrimSpace(payload.Message)
	if msg == "" {
		msg = fmt.Sprintf("chore: sync update (%s)", time.Now().Format("2006-01-02 15:04:05"))
	}
	newToken := strings.TrimSpace(payload.GitHubToken)
	if newToken != "" {
		_ = s.Cfg.PersistEnv("GITHUB_TOKEN", newToken)
		_ = os.Setenv("GITHUB_TOKEN", newToken)
	}
	token := newToken
	if token == "" {
		token = s.readEnvKey("GITHUB_TOKEN")
	}

	s.ensureGitRepo(r.Context(), token)
	existing := []string{}
	for _, p := range trackedPaths {
		if _, err := os.Stat(filepath.Join(s.BaseDir, p)); err == nil {
			existing = append(existing, p)
		}
	}
	if len(existing) > 0 {
		addArgs := append([]string{"add", "--"}, existing...)
		_, _, _ = s.runGit(r.Context(), 30*time.Second, addArgs...)
	}
	stArgs := append([]string{"status", "--porcelain", "--"}, existing...)
	stOut, _, _ := s.runGit(r.Context(), 30*time.Second, stArgs...)
	committed := false
	if strings.TrimSpace(stOut) != "" {
		cOut, cErr, err := s.runGit(r.Context(), 30*time.Second, "commit", "-m", msg)
		if err != nil {
			raw := strings.TrimSpace(cErr)
			if raw == "" {
				raw = strings.TrimSpace(cOut)
			}
			masked := maskTokenRe.ReplaceAllString(raw, "x-access-token:***@")
			WriteError(w, r, http.StatusInternalServerError, "Git commit 失败: "+truncStr(masked, 300), nil)
			return
		}
		committed = true
	}
	pOut, pErr, err := s.runGit(r.Context(), 60*time.Second, "push", "origin", "HEAD:main")
	if err != nil {
		raw := strings.TrimSpace(pErr)
		if raw == "" {
			raw = strings.TrimSpace(pOut)
		}
		masked := maskTokenRe.ReplaceAllString(raw, "x-access-token:***@")
		WriteError(w, r, http.StatusInternalServerError, "Git push 失败: "+truncStr(masked, 300), nil)
		return
	}

	s.updateMu.Lock()
	s.updateCache.TS = time.Time{}
	s.updateMu.Unlock()
	status := s.CheckUpdateSync(r.Context(), true)
	WriteJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"committed": committed,
		"message":   "已成功提交并推送到 GitHub 仓库",
		"status":    status,
	})
}
