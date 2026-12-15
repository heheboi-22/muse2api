package api

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"muse2api/internal/engine"
	"muse2api/internal/thumbnails"
)

// ProbeAccountSync verifies the upstream session through an account's saved route,
// optionally refreshing quota if checkQuota is true and a concurrency slot is immediately free.
func (s *Server) ProbeAccountSync(ctx context.Context, aid string, checkQuota bool) map[string]any {
	var result map[string]any
	err := s.Runner.AccountOperation(aid, func(acc map[string]any, sess *engine.WorkerSession) error {
		label, _ := acc["label"].(string)
		if label == "" {
			label = aid
		}
		cookies := accountCookies(acc)
		if len(cookies) == 0 {
			result = map[string]any{
				"ok":    false,
				"id":    aid,
				"label": label,
				"error": "账号无有效 cookie",
			}
			return nil
		}
		if s.Engine == nil {
			result = map[string]any{
				"ok":    false,
				"id":    aid,
				"label": label,
				"error": "引擎未初始化",
			}
			return nil
		}

		res, rerr := s.Engine.RenewSessionHTTP(ctx, cookies, accountCookiesExp(acc), true, accountProxyConfig(acc), true)
		if rerr != nil {
			return rerr
		}

		s.Store.UpdateAccount(aid, map[string]any{
			"cookies":     res.Cookies,
			"cookies_exp": res.CookiesExp,
			"ok":          res.OK,
			"synced_at":   time.Now().Unix(),
		})

		vmState := res.VMState
		if vmState == "" {
			vmState = "RUNNING"
		}
		otNote := ""
		if res.OneTapRenewed {
			otNote = "免密续签30天 · "
		}
		okTrue := true
		s.Store.TouchKeepalive(aid, &okTrue, fmt.Sprintf("会话有效 · %s自动保活 (VM: %s)", otNote, vmState))

		quota := acc["quota"]
		if checkQuota && s.Runner.GenLock.TryAcquire() {
			func() {
				defer s.Runner.GenLock.Release()
				if err := s.Engine.Start(ctx); err != nil {
					log.Printf("读取账号 %s 额度失败: %v", aid, err)
					return
				}
				q, qerr := sess.Quota(ctx, res.Cookies, res.CookiesExp, aid)
				if qerr != nil {
					log.Printf("读取账号 %s 额度失败: %v", aid, qerr)
					return
				}
				if found, _ := q["found"].(bool); !found {
					log.Printf("读取账号 %s 额度失败: 额度面板未读到有效数据；旧缓存未覆盖", aid)
					return
				}
				q["checked_at"] = time.Now().Unix()
				s.Store.UpdateAccount(aid, map[string]any{"quota": q})
				quota = q
			}()
		}

		updated := s.Store.GetAccount(aid)
		updatedExp := accountCookiesExp(updated)
		var sessExp, onetapExp any
		if v, ok := updatedExp["hatch_sess"]; ok {
			sessExp = v
		}
		if v, ok := updatedExp["__Host-hatch_one_tap"]; ok {
			onetapExp = v
		}
		var vmID any
		if res.VMID != "" {
			vmID = res.VMID
		}
		var expiresAt any
		if updated != nil {
			expiresAt = updated["expires_at"]
		}

		result = map[string]any{
			"ok":                true,
			"id":                aid,
			"label":             label,
			"vm_id":             vmID,
			"vm_state":          vmState,
			"wake_ok":           res.WakeOK,
			"one_tap_renewed":   res.OneTapRenewed,
			"expires_at":        expiresAt,
			"sess_expires_at":   sessExp,
			"onetap_expires_at": onetapExp,
			"quota":             quota,
		}
		return nil
	})
	if err != nil {
		var he *HTTPError
		if errors.As(err, &he) {
			return map[string]any{
				"ok":    false,
				"id":    aid,
				"busy":  he.Status == http.StatusConflict,
				"error": he.Detail,
			}
		}
		var authErr *engine.MuseAuthError
		if errors.As(err, &authErr) {
			okFalse := false
			s.Store.TouchKeepalive(aid, &okFalse, "保活认证失败: "+truncStr(authErr.Error(), 200))
			return map[string]any{
				"ok":    false,
				"id":    aid,
				"error": authErr.Error(),
			}
		}
		var unavail *engine.MuseSessionUnavailable
		if errors.As(err, &unavail) {
			s.Runner.PersistSessionCookies(aid, unavail.Cookies, unavail.CookiesExp)
			s.Store.TouchKeepalive(aid, nil, "保活未确认（保留账号状态）: "+truncStr(unavail.Error(), 200))
			return map[string]any{
				"ok":              false,
				"id":              aid,
				"error":           unavail.Error(),
				"cookies_rotated": unavail.Rotated,
			}
		}
		s.Store.TouchKeepalive(aid, nil, "保活未确认（保留账号状态）: "+truncStr(err.Error(), 200))
		return map[string]any{
			"ok":    false,
			"id":    aid,
			"error": err.Error(),
		}
	}
	return result
}

// RunKeepaliveAll refreshes enabled accounts (or all accounts when configured),
// probing accounts that are due or when force is true.
func (s *Server) RunKeepaliveAll(ctx context.Context, force bool) map[string]any {
	s.keepaliveRunMu.Lock()
	defer s.keepaliveRunMu.Unlock()

	now := time.Now().Unix()
	nowCopy := now
	s.keepaliveMu.Lock()
	s.keepaliveState.Running = true
	s.keepaliveState.LastRun = &nowCopy
	s.keepaliveMu.Unlock()

	defer func() {
		s.keepaliveMu.Lock()
		s.keepaliveState.Running = false
		s.keepaliveMu.Unlock()
	}()

	results := []map[string]any{}
	skipped := []map[string]any{}

	includeDisabled := s.Cfg.KeepaliveDisabledAccounts
	accounts := s.Store.ListAccounts()
	for _, a := range accounts {
		if ctx.Err() != nil {
			break
		}
		if !includeDisabled && !accountEnabled(a) {
			continue
		}
		aid, _ := a["id"].(string)
		label, _ := a["label"].(string)
		if label == "" {
			label = aid
		}
		expAt := int64(asFloat(a["expires_at"]))
		lastKA := int64(asFloat(a["last_keepalive"]))
		oneTapDue, _ := a["one_tap_due"].(bool)
		okVal, okIsBool := a["ok"].(bool)
		okIsTrue := okIsBool && okVal

		needsRun := force ||
			lastKA == 0 ||
			oneTapDue ||
			((now-lastKA) > 6*3600 && (expAt == 0 || expAt-now < 36*3600 || !okIsTrue))
		if !needsRun {
			skipped = append(skipped, map[string]any{
				"id":     aid,
				"label":  label,
				"reason": "会话充足且近期已保活",
			})
			continue
		}

		log.Printf("【自动保活】正在为账号 %s (%s) 执行静默续期与 VM 唤醒...", label, aid)
		res := s.ProbeAccountSync(ctx, aid, false)
		results = append(results, res)
		log.Printf("【自动保活】账号 %s 执行结果: ok=%v expires_at=%v", label, res["ok"], res["expires_at"])

		t := time.NewTimer(500 * time.Millisecond)
		select {
		case <-ctx.Done():
			t.Stop()
		case <-t.C:
		}
	}

	summary := map[string]any{
		"checked_at":      now,
		"refreshed_count": len(results),
		"refreshed":       results,
		"skipped_count":   len(skipped),
		"skipped":         skipped,
	}
	next := now + 900
	s.keepaliveMu.Lock()
	s.keepaliveState.LastResult = summary
	s.keepaliveState.NextRun = &next
	s.keepaliveMu.Unlock()
	return summary
}

// WarmupBrowserSync silently starts Chromium and warms up the first available account's session.
func (s *Server) WarmupBrowserSync(ctx context.Context) {
	if s.Engine == nil || ctx.Err() != nil {
		return
	}
	if !s.Runner.GenLock.TryAcquire() {
		return
	}
	defer s.Runner.GenLock.Release()

	acc, err := s.Runner.Pool.Acquire(ctx, AcquireOptions{
		Rotate:    false,
		Timeout:   100 * time.Millisecond,
		RecordUse: false,
	})
	if err != nil || acc == nil {
		return
	}
	aid, _ := acc["id"].(string)
	defer s.Runner.Pool.Release(aid)

	label, _ := acc["label"].(string)
	log.Printf("【浏览器预热】正在后台预热账号 %s (%s) 的热备标签页...", label, aid)

	proxySnap := accountProxyConfig(acc)
	sess := s.Engine.NewSession(proxySnap, true)
	defer sess.Close()

	refreshed, rerr := s.Runner.RenewAndPersist(ctx, aid, true, false, proxySnap)
	if rerr != nil || refreshed == nil {
		refreshed = acc
	}
	if err := s.Engine.Start(ctx); err != nil {
		log.Printf("【浏览器预热】预热异常: %v", err)
		return
	}
	if _, err := sess.EnsurePage(ctx, accountCookies(refreshed), accountCookiesExp(refreshed), aid); err != nil {
		log.Printf("【浏览器预热】预热异常: %v", err)
		return
	}
	log.Printf("【浏览器预热】账号 %s (%s) 热备标签页与 WebSocket 已就绪", label, aid)
}

// CleanupStorageSync removes expired temporary download entries and optionally aged media files.
func (s *Server) CleanupStorageSync() map[string]int {
	now := time.Now()
	removedTemp := 0
	removedMedia := 0

	dlTTL := time.Duration(s.Cfg.DownloadTempTTL) * time.Second
	if dlTTL <= 0 {
		dlTTL = 7200 * time.Second
	}
	dlDir := s.Cfg.DownloadDir()
	if entries, err := os.ReadDir(dlDir); err == nil {
		for _, ent := range entries {
			p := filepath.Join(dlDir, ent.Name())
			info, err := os.Stat(p)
			if err != nil {
				continue
			}
			if now.Sub(info.ModTime()) > dlTTL {
				if err := os.RemoveAll(p); err == nil {
					removedTemp++
				}
			}
		}
	}

	retentionDays := s.Cfg.MediaRetentionDays
	if retentionDays > 0 {
		cutoff := now.Add(-time.Duration(retentionDays) * 24 * time.Hour)
		mediaDir := s.Cfg.MediaDir()
		if entries, err := os.ReadDir(mediaDir); err == nil {
			for _, ent := range entries {
				if ent.IsDir() {
					continue
				}
				name := ent.Name()
				p := filepath.Join(mediaDir, name)
				info, err := os.Stat(p)
				if err != nil || info.IsDir() {
					continue
				}
				if info.ModTime().Before(cutoff) {
					if err := os.Remove(p); err == nil {
						thumbnails.ClearThumbnail(s.Cfg.ThumbnailsDir(), name)
						removedMedia++
					}
				}
			}
		}
	}

	if removedTemp > 0 || removedMedia > 0 {
		log.Printf("【存储回收】已清理临时下载目录 %d 项，超期媒体 %d 项", removedTemp, removedMedia)
	}
	return map[string]int{
		"removed_temp":  removedTemp,
		"removed_media": removedMedia,
	}
}

// Startup performs one-time startup recovery and launches the background keepalive/cleanup loop.
// The background goroutine stops cleanly when ctx is cancelled.
func (s *Server) Startup(ctx context.Context) {
	for _, task := range s.Store.AllTasks() {
		kind, _ := task["kind"].(string)
		status, _ := task["status"].(string)
		tid, _ := task["id"].(string)
		if (kind == "image" || kind == "video") && (status == "queued" || status == "processing") && tid != "" {
			s.Store.UpdateTask(tid, map[string]any{
				"status": "failed",
				"error":  "服务重启中断了任务，请重新提交",
			})
		}
	}

	if s.Runner.Overload.SeedFromTasks(s.Store.ListTasks(200), 0) {
		log.Printf("【并行生成】最近的任务遇到过 muse.ai 过载，视频将先按并行模式生成")
	}

	if s.Cfg.APIKey() == "" {
		newKey := "m2a_" + randomHex(24)
		s.Cfg.SetAPIKey(newKey)
		_ = s.Cfg.PersistEnv("MUSE2API_KEY", newKey)
		log.Printf("🔑 未检测到 MUSE2API_KEY，已自动生成初始密钥: %s", newKey)
	}

	if s.Webhooks != nil {
		s.Webhooks.Start(ctx)
	}

	go s.keepaliveLoop(ctx)
}

func (s *Server) keepaliveLoop(ctx context.Context) {
	log.Printf("【自动保活守护进程】已启动，检测周期: 15 分钟（已启用 One-Tap 30d/90d 自动免密续签）")

	if !sleepWithContext(ctx, 1*time.Second) {
		return
	}
	s.CleanupStorageSync()
	if ctx.Err() != nil {
		return
	}
	_ = s.CheckUpdateSync(ctx, true)
	if ctx.Err() != nil {
		return
	}
	s.WarmupBrowserSync(ctx)

	tick := 0
	for {
		if ctx.Err() != nil {
			return
		}
		tick++
		if tick%4 == 0 {
			s.CleanupStorageSync()
		}
		if ctx.Err() != nil {
			return
		}
		_ = s.CheckUpdateSync(ctx, true)
		if ctx.Err() != nil {
			return
		}
		_ = s.RunKeepaliveAll(ctx, false)
		if !sleepWithContext(ctx, 900*time.Second) {
			return
		}
	}
}

func sleepWithContext(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
