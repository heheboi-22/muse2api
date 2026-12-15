package engine

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"muse2api/internal/proxy"
	"muse2api/internal/store"
)

const chromeUA = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/135.0.0.0 Safari/537.36"

// OneTapResult holds the outcome of a native One-Tap silent login renewal.
type OneTapResult struct {
	OK            bool
	OneTapRenewed bool
	Cookies       map[string]string
	CookiesExp    map[string]int64
	DisplayLabel  string
}

// SessionRenewResult holds the outcome of RenewSessionHTTP.
type SessionRenewResult struct {
	OK            bool
	Status        string
	VMID          string
	VMState       string
	WakeOK        bool
	WakeRequested bool
	OneTapRenewed bool
	Cookies       map[string]string
	CookiesExp    map[string]int64
}

func newUUIDv4() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func formatCookieHeader(cookies map[string]string, excludeEphemeral bool) string {
	parts := make([]string, 0, len(cookies))
	for k, v := range cookies {
		if v == "" {
			continue
		}
		if excludeEphemeral && store.IsEphemeralAuthCookie(k) {
			continue
		}
		parts = append(parts, k+"="+v)
	}
	return strings.Join(parts, "; ")
}

// HarvestResponseCookies parses Set-Cookie headers in exact response order.
// Mirrors engine.py _harvest_response_cookies() 1:1.
func HarvestResponseCookies(resp *http.Response, curCookies map[string]string, curExp map[string]int64, ignoreDeletions bool) bool {
	if resp == nil {
		return false
	}
	rotated := false
	nowTS := time.Now().Unix()

	for _, rawHeader := range resp.Header.Values("Set-Cookie") {
		segs := strings.Split(rawHeader, ";")
		if len(segs) == 0 {
			continue
		}
		nv := strings.TrimSpace(segs[0])
		name, val, ok := strings.Cut(nv, "=")
		if !ok {
			continue
		}
		name = strings.TrimSpace(name)
		val = strings.Trim(strings.TrimSpace(val), `"`)
		if name == "" {
			continue
		}

		var maxAgeStr, expiresStr string
		for _, attr := range segs[1:] {
			ak, av, hasEq := strings.Cut(strings.TrimSpace(attr), "=")
			if !hasEq {
				continue
			}
			switch strings.ToLower(strings.TrimSpace(ak)) {
			case "max-age":
				maxAgeStr = strings.TrimSpace(av)
			case "expires":
				expiresStr = strings.TrimSpace(av)
			}
		}

		isDelete := val == "" || maxAgeStr == "0"
		if !isDelete && maxAgeStr != "" {
			if n, err := strconv.ParseInt(maxAgeStr, 10, 64); err == nil && n <= 0 {
				isDelete = true
			}
		}
		if isDelete {
			if !ignoreDeletions {
				delete(curCookies, name)
				delete(curExp, name)
			}
			continue
		}

		if curCookies[name] != val && !store.IsEphemeralAuthCookie(name) {
			rotated = true
		}
		curCookies[name] = val

		var expTS int64
		if maxAgeStr != "" {
			if n, err := strconv.ParseInt(maxAgeStr, 10, 64); err == nil && n > 0 {
				expTS = nowTS + n
			}
		}
		if expTS == 0 && expiresStr != "" {
			if t, err := http.ParseTime(expiresStr); err == nil {
				expTS = t.Unix()
			} else if t, err := time.Parse(time.RFC1123, expiresStr); err == nil {
				expTS = t.Unix()
			} else if t, err := time.Parse("Mon, 02-Jan-2006 15:04:05 GMT", expiresStr); err == nil {
				expTS = t.Unix()
			}
		}
		if expTS > 0 {
			curExp[name] = expTS
		}
	}
	return rotated
}

func newNoRedirectClient(p *proxy.Config, timeout time.Duration) (*http.Client, func(), error) {
	tr, err := proxy.NewHTTPTransport(p)
	if err != nil {
		return nil, func() {}, err
	}
	client := &http.Client{
		Transport: tr,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	cleanup := func() {
		tr.CloseIdleConnections()
	}
	return client, cleanup, nil
}

// RenewOneTapHTTP performs Layer-1 native One-Tap silent renewal.
func (e *MuseEngine) RenewOneTapHTTP(ctx context.Context, cookies map[string]string, expires map[string]int64, p *proxy.Config) (*OneTapResult, error) {
	client, cleanup, err := newNoRedirectClient(p, 20*time.Second)
	if err != nil {
		if p != nil {
			return nil, &MuseProxyError{Msg: fmt.Sprintf("账号代理配置无效: %v", err)}
		}
		return nil, &MuseGenerationError{Msg: err.Error()}
	}
	defer cleanup()
	return e.renewOneTapWithClient(ctx, client, cookies, expires, p)
}

func (e *MuseEngine) renewOneTapWithClient(ctx context.Context, client *http.Client, cookies map[string]string, expires map[string]int64, p *proxy.Config) (*OneTapResult, error) {
	baseCookies, baseExp := store.CleanAuthCookies(cookies, expires)
	if baseCookies[store.OneTapCookie] == "" {
		return nil, &MuseAuthError{Msg: "账号缺少 __Host-hatch_one_tap 免密凭据，无法自动免密续签"}
	}

	flowJar := make(map[string]string, len(baseCookies))
	flowExp := make(map[string]int64, len(baseExp))
	for k, v := range baseCookies {
		if k == "hatch_sess" || k == "hatch_vml" {
			continue
		}
		flowJar[k] = v
		if exp, ok := baseExp[k]; ok {
			flowExp[k] = exp
		}
	}

	baseURL := e.baseURL()
	postNative := func(endpoint string, payload map[string]any, csrfToken string, timeout time.Duration) (*http.Response, []byte, error) {
		bodyBytes, _ := json.Marshal(payload)
		reqCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, baseURL+"/api/auth/native/"+endpoint, bytes.NewReader(bodyBytes))
		if err != nil {
			return nil, nil, err
		}
		req.Header.Set("User-Agent", chromeUA)
		req.Header.Set("Accept", "*/*")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "https://muse.ai")
		req.Header.Set("Referer", "https://muse.ai/login")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.Header.Set("Sec-Fetch-Mode", "cors")
		req.Header.Set("Sec-Fetch-Dest", "empty")
		if csrfToken != "" {
			req.Header.Set("X-Hatch-CSRF-Token", csrfToken)
		}
		if ck := formatCookieHeader(flowJar, false); ck != "" {
			req.Header.Set("Cookie", ck)
		}
		resp, err := client.Do(req)
		if err != nil {
			if p != nil {
				return nil, nil, &MuseProxyError{Msg: fmt.Sprintf("账号代理请求 One-Tap /%s 失败；未回退直连", endpoint)}
			}
			return nil, nil, &MuseGenerationError{Msg: fmt.Sprintf("One-Tap /%s 网络请求失败", endpoint)}
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		if p != nil && resp.StatusCode == http.StatusProxyAuthRequired {
			return nil, nil, &MuseProxyError{Msg: "账号代理认证失败 (HTTP 407)，One-Tap 免密续签中止"}
		}
		HarvestResponseCookies(resp, flowJar, flowExp, false)
		return resp, data, nil
	}

	rRestart, bRestart, err := postNative("restart", map[string]any{}, "", 15*time.Second)
	if err != nil {
		return nil, err
	}
	if rRestart.StatusCode != http.StatusOK && rRestart.StatusCode != http.StatusCreated {
		return nil, &MuseGenerationError{Msg: fmt.Sprintf("One-Tap /restart 返回 HTTP %d", rRestart.StatusCode)}
	}
	var jRestart map[string]any
	if err := json.Unmarshal(bRestart, &jRestart); err != nil {
		return nil, &MuseGenerationError{Msg: "One-Tap /restart 返回非 JSON"}
	}
	csrf, _ := jRestart["csrf_token"].(string)
	if csrf == "" {
		return nil, &MuseGenerationError{Msg: "One-Tap /restart 未返回有效 csrf_token"}
	}

	savedList, _ := jRestart["saved_accounts"].([]any)
	if len(savedList) == 0 {
		rSaved, bSaved, err := postNative("saved-accounts", map[string]any{}, csrf, 15*time.Second)
		if err != nil {
			return nil, err
		}
		if rSaved.StatusCode != http.StatusOK {
			return nil, &MuseGenerationError{Msg: fmt.Sprintf("One-Tap /saved-accounts 返回 HTTP %d", rSaved.StatusCode)}
		}
		var jSaved map[string]any
		if err := json.Unmarshal(bSaved, &jSaved); err != nil {
			return nil, &MuseGenerationError{Msg: "One-Tap /saved-accounts 返回非 JSON"}
		}
		savedList, _ = jSaved["saved_accounts"].([]any)
	}

	var candidate map[string]any
	for _, item := range savedList {
		m, _ := item.(map[string]any)
		if m == nil {
			continue
		}
		sid, _ := m["saved_account_id"].(string)
		if sid == "" {
			continue
		}
		if avail, ok := m["one_tap_available"].(bool); ok && !avail {
			continue
		}
		candidate = m
		break
	}
	if candidate == nil {
		return nil, &MuseAuthError{Msg: "One-Tap 免密卡片不可用或已失效，请在官网重新登录一次"}
	}

	sid, _ := candidate["saved_account_id"].(string)
	rLogin, bLogin, err := postNative("one-tap-login", map[string]any{
		"saved_account_id":             sid,
		"security_key_related_origins": false,
	}, csrf, 20*time.Second)
	if err != nil {
		return nil, err
	}
	if rLogin.StatusCode != 200 && rLogin.StatusCode != 201 && rLogin.StatusCode != 302 && rLogin.StatusCode != 303 {
		return nil, &MuseAuthError{Msg: fmt.Sprintf("One-Tap 免密续签被拒 (HTTP %d)", rLogin.StatusCode)}
	}
	if rLogin.StatusCode == 200 || rLogin.StatusCode == 201 {
		var jLogin map[string]any
		if json.Unmarshal(bLogin, &jLogin) == nil && jLogin != nil {
			if jLogin["one_tap"] == "unavailable" {
				reason, _ := jLogin["reason"].(string)
				if reason == "" {
					reason = "unavailable"
				}
				return nil, &MuseAuthError{Msg: fmt.Sprintf("One-Tap 免密续签不可用 (%s)", reason)}
			}
			if jLogin["registration_state"] == "two_factor_required" {
				return nil, &MuseAuthError{Msg: "One-Tap 免密续签需二次验证 (2FA)"}
			}
			if react, ok := jLogin["reactivation_required"].(bool); ok && react {
				return nil, &MuseAuthError{Msg: "账号需在官网确认重新激活 (reactivation_required)"}
			}
		}
	}

	if flowJar["hatch_sess"] == "" {
		return nil, &MuseAuthError{Msg: "One-Tap 免密续签未下发新 hatch_sess"}
	}

	mergedCookies := make(map[string]string, len(baseCookies)+len(flowJar))
	for k, v := range baseCookies {
		if !store.IsEphemeralAuthCookie(k) {
			mergedCookies[k] = v
		}
	}
	for k, v := range flowJar {
		if v != "" && !store.IsEphemeralAuthCookie(k) {
			mergedCookies[k] = v
		}
	}
	mergedExp := make(map[string]int64, len(baseExp)+len(flowExp))
	for k, v := range baseExp {
		if !store.IsEphemeralAuthCookie(k) {
			mergedExp[k] = v
		}
	}
	for k, v := range flowExp {
		if !store.IsEphemeralAuthCookie(k) {
			mergedExp[k] = v
		}
	}
	mergedCookies, mergedExp = store.CleanAuthCookies(mergedCookies, mergedExp)
	label, _ := candidate["display_label"].(string)
	return &OneTapResult{
		OK:            true,
		OneTapRenewed: true,
		Cookies:       mergedCookies,
		CookiesExp:    mergedExp,
		DisplayLabel:  label,
	}, nil
}

// RenewSessionHTTP performs dual-layer silent session renewal (One-Tap + /api/session + /api/hatch/vm/wake).
func (e *MuseEngine) RenewSessionHTTP(ctx context.Context, cookies map[string]string, expires map[string]int64, wakeVM bool, p *proxy.Config, allowOneTap bool) (*SessionRenewResult, error) {
	// Per-request timeouts are enforced via context.WithTimeout on each call (up to 20s for one-tap-login),
	// so keep client.Timeout = 0 to avoid truncating longer per-step timeouts.
	client, cleanup, err := newNoRedirectClient(p, 0)
	if err != nil {
		if p != nil {
			return nil, &MuseProxyError{Msg: fmt.Sprintf("账号代理配置无效: %v", err)}
		}
		return nil, &MuseGenerationError{Msg: err.Error()}
	}
	defer cleanup()

	curCookies, curExp := store.CleanAuthCookies(cookies, expires)
	oneTapRenewed := false
	oneTapPruned := false
	oneTapAttempted := false

	if allowOneTap && store.NeedsOneTapRenewal(curCookies, curExp, 0) {
		oneTapAttempted = true
		otRes, err := e.renewOneTapWithClient(ctx, client, curCookies, curExp, p)
		if err == nil {
			curCookies = otRes.Cookies
			curExp = otRes.CookiesExp
			oneTapRenewed = true
			log.Printf("【One-Tap 免密续签】已自动续签 30 天 hatch_sess 与 90 天 one_tap (%s)", otRes.DisplayLabel)
		} else if IsProxyError(err) {
			return nil, err
		} else if IsAuthError(err) {
			delete(curCookies, store.OneTapCookie)
			delete(curExp, store.OneTapCookie)
			oneTapPruned = true
			if curCookies["hatch_sess"] == "" {
				return nil, err
			}
			log.Printf("【One-Tap 预续签】免密令牌已失效并自动剔除，继续使用现有 hatch_sess: %v", err)
		} else {
			if curCookies["hatch_sess"] == "" {
				return nil, err
			}
			log.Printf("【One-Tap 预续签】免密刷新未成功，继续使用现有 hatch_sess 检测: %v", err)
		}
	}

	baseURL := e.baseURL()
	fetchSession := func() (*http.Response, []byte, error) {
		reqCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, baseURL+"/api/session", nil)
		if err != nil {
			return nil, nil, err
		}
		req.Header.Set("User-Agent", chromeUA)
		req.Header.Set("Origin", "https://muse.ai")
		req.Header.Set("Referer", "https://muse.ai/thread/new")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.Header.Set("Sec-Fetch-Mode", "cors")
		req.Header.Set("Sec-Fetch-Dest", "empty")
		req.Header.Set("Cookie", formatCookieHeader(curCookies, true))
		resp, err := client.Do(req)
		if err != nil {
			if p != nil {
				return nil, nil, &MuseProxyError{Msg: "账号代理请求失败；请检查代理连接或认证，未回退直连"}
			}
			return nil, nil, &MuseGenerationError{Msg: "/api/session 网络请求失败；请检查服务器网络/代理后重试"}
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		return resp, data, nil
	}

	resp, body, err := fetchSession()
	if err != nil {
		return nil, err
	}
	if p != nil && resp.StatusCode == http.StatusProxyAuthRequired {
		return nil, &MuseProxyError{Msg: "账号代理认证失败 (HTTP 407)，请检查代理用户名和密码"}
	}

	// Reactive 401 One-Tap recovery
	if resp.StatusCode == http.StatusUnauthorized && allowOneTap && !oneTapAttempted && curCookies[store.OneTapCookie] != "" {
		oneTapAttempted = true
		otRes, otErr := e.renewOneTapWithClient(ctx, client, curCookies, curExp, p)
		if otErr == nil {
			curCookies = otRes.Cookies
			curExp = otRes.CookiesExp
			oneTapRenewed = true
			log.Printf("【One-Tap 401 自愈】账号 hatch_sess 已过期，免密自动重登成功 (%s)", otRes.DisplayLabel)
			resp, body, err = fetchSession()
			if err != nil {
				return nil, err
			}
			if p != nil && resp.StatusCode == http.StatusProxyAuthRequired {
				return nil, &MuseProxyError{Msg: "账号代理认证失败 (HTTP 407)，请检查代理用户名和密码"}
			}
		} else if IsProxyError(otErr) {
			return nil, otErr
		} else {
			log.Printf("【One-Tap 401 自愈】免密重登未通过: %v", otErr)
		}
	}

	if resp.StatusCode == http.StatusUnauthorized {
		return nil, &MuseAuthError{Msg: "会话认证失败 (/api/session HTTP 401)，请在官网确认登录后重新导入 cookie"}
	}
	if resp.StatusCode != http.StatusOK {
		hint := "上游请求未成功，请稍后重试并检查服务器网络"
		if resp.StatusCode == http.StatusForbidden {
			hint = "访问被拒绝，请检查服务器出口/地区/访问限制；不能据此判定 Cookie 失效"
		}
		return nil, &MuseGenerationError{Msg: fmt.Sprintf("/api/session HTTP %d：%s", resp.StatusCode, hint)}
	}

	var sj map[string]any
	if err := json.Unmarshal(body, &sj); err != nil {
		return nil, &MuseGenerationError{Msg: "/api/session HTTP 200 返回非 JSON；会话状态未确认"}
	}
	if sj == nil {
		return nil, &MuseGenerationError{Msg: "/api/session HTTP 200 未返回 assigned 会话；请在官网检查账号/工作区状态"}
	}

	rotated := HarvestResponseCookies(resp, curCookies, curExp, true) || oneTapRenewed || oneTapPruned
	curCookies, curExp = store.CleanAuthCookies(curCookies, curExp)

	rawStatus := sj["status"]
	statusStr, _ := rawStatus.(string)
	if statusStr != "assigned" {
		statusDisplay := "None"
		if rawStatus != nil {
			statusDisplay = fmt.Sprint(rawStatus)
		}
		return nil, &MuseSessionUnavailable{
			Msg:        fmt.Sprintf("/api/session HTTP 200 未返回 assigned 会话（status=%s）；工作区暂未分配，已保留 muse.ai 轮换下发的新 cookie", statusDisplay),
			Cookies:    curCookies,
			CookiesExp: curExp,
			Rotated:    rotated,
		}
	}

	vmID, _ := sj["vm_id"].(string)
	vmState, _ := sj["vm_state"].(string)
	wakeOK := false
	wakeRequested := false

	if wakeVM && vmID != "" && vmState != "DISABLED" {
		wakePayload, _ := json.Marshal(map[string]any{
			"vm_id":              vmID,
			"retry_count":        0,
			"connect_attempt_id": newUUIDv4(),
		})
		wakeCtx, cancelWake := context.WithTimeout(ctx, 8*time.Second)
		wReq, _ := http.NewRequestWithContext(wakeCtx, http.MethodPost, baseURL+"/api/hatch/vm/wake", bytes.NewReader(wakePayload))
		wReq.Header.Set("User-Agent", chromeUA)
		wReq.Header.Set("Content-Type", "application/json")
		wReq.Header.Set("Origin", "https://muse.ai")
		wReq.Header.Set("Referer", "https://muse.ai/thread/new")
		wReq.Header.Set("Sec-Fetch-Site", "same-origin")
		wReq.Header.Set("Sec-Fetch-Mode", "cors")
		wReq.Header.Set("Sec-Fetch-Dest", "empty")
		wReq.Header.Set("Cookie", formatCookieHeader(curCookies, true))
		rw, wErr := client.Do(wReq)
		if wErr != nil {
			cancelWake()
			if p != nil && !errors.Is(wErr, context.Canceled) {
				return nil, &MuseProxyError{Msg: "经账号代理唤醒或确认 VM 失败；未回退直连"}
			}
		} else {
			_, _ = io.Copy(io.Discard, io.LimitReader(rw.Body, 1<<20))
			_ = rw.Body.Close()
			cancelWake()
			if p != nil && rw.StatusCode == http.StatusProxyAuthRequired {
				return nil, &MuseProxyError{Msg: "账号代理认证失败 (HTTP 407)，未完成 VM 唤醒"}
			}
			wakeRequested = rw.StatusCode == http.StatusOK
			HarvestResponseCookies(rw, curCookies, curExp, true)

			if wakeRequested {
				vResp, vBody, vErr := fetchSession()
				if vErr != nil {
					if IsProxyError(vErr) {
						return nil, vErr
					}
				} else {
					if p != nil && vResp.StatusCode == http.StatusProxyAuthRequired {
						return nil, &MuseProxyError{Msg: "账号代理认证失败 (HTTP 407)，未完成 VM 状态确认"}
					}
					HarvestResponseCookies(vResp, curCookies, curExp, true)
					if vResp.StatusCode == http.StatusOK {
						var vs map[string]any
						if json.Unmarshal(vBody, &vs) == nil && vs != nil && vs["status"] == "assigned" {
							if s2, ok := vs["vm_state"].(string); ok && s2 != "" {
								vmState = s2
							}
							wakeOK = vmState == "RUNNING"
						}
					}
				}
			}
		}
	}

	curCookies, curExp = store.CleanAuthCookies(curCookies, curExp)
	return &SessionRenewResult{
		OK:            statusStr == "assigned",
		Status:        statusStr,
		VMID:          vmID,
		VMState:       vmState,
		WakeOK:        wakeOK,
		WakeRequested: wakeRequested,
		OneTapRenewed: oneTapRenewed,
		Cookies:       curCookies,
		CookiesExp:    curExp,
	}, nil
}
