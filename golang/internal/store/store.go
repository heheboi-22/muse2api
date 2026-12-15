package store

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"muse2api/internal/config"
	"muse2api/internal/proxy"
)

// Store manages accounts.json and tasks.json with atomic writes and lossless extra-field preservation.
type Store struct {
	mu                sync.RWMutex
	cfg               *config.Config
	accounts          []map[string]any
	tasks             map[string]map[string]any
	lastTaskDiskWrite time.Time
	stickyID          string
	stickyCount       int
}

// New loads accounts.json and tasks.json from cfg, cleaning ephemeral auth cookies on load.
func New(cfg *config.Config) *Store {
	s := &Store{
		cfg:      cfg,
		accounts: []map[string]any{},
		tasks:    map[string]map[string]any{},
	}
	if raw, err := os.ReadFile(cfg.AccountsFile()); err == nil {
		var list []map[string]any
		if err := json.Unmarshal(raw, &list); err == nil && list != nil {
			s.accounts = list
		}
	}
	for _, a := range s.accounts {
		ck, ce := CleanAuthCookies(ExtractCookies(a), ExtractCookiesExp(a))
		a["cookies"] = stringMapToAny(ck)
		a["cookies_exp"] = int64MapToAny(ce)
		if ce["hatch_vml"] > 0 || ce["hatch_sess"] > 0 {
			base := int64Field(a, "expiry_anchor")
			if base <= 0 {
				base = int64Field(a, "created_at")
			}
			a["expires_at"] = ptrToAny(AccountExpiry(ce, base))
		}
	}

	if raw, err := os.ReadFile(cfg.TasksFile()); err == nil {
		var m map[string]map[string]any
		if err := json.Unmarshal(raw, &m); err == nil && m != nil {
			s.tasks = m
		}
	}
	return s
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func writeAtomicJSON(path string, v any) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", " ")
	if err := enc.Encode(v); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".store-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(buf.Bytes()); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

func deepCopyMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	raw, err := json.Marshal(m)
	if err != nil {
		cp := make(map[string]any, len(m))
		for k, v := range m {
			cp[k] = v
		}
		return cp
	}
	var cp map[string]any
	if err := json.Unmarshal(raw, &cp); err != nil {
		return nil
	}
	return cp
}

// ExtractCookies extracts the cookies map[string]string from an account map.
func ExtractCookies(acc map[string]any) map[string]string {
	out := make(map[string]string)
	raw, ok := acc["cookies"]
	if !ok || raw == nil {
		return out
	}
	switch m := raw.(type) {
	case map[string]string:
		for k, v := range m {
			if v != "" {
				out[k] = v
			}
		}
	case map[string]any:
		for k, v := range m {
			if s, ok := v.(string); ok && s != "" {
				out[k] = s
			}
		}
	}
	return out
}

// ExtractCookiesExp extracts the cookies_exp map[string]int64 from an account map.
func ExtractCookiesExp(acc map[string]any) map[string]int64 {
	out := make(map[string]int64)
	raw, ok := acc["cookies_exp"]
	if !ok || raw == nil {
		return out
	}
	switch m := raw.(type) {
	case map[string]int64:
		for k, v := range m {
			if v > 0 {
				out[k] = v
			}
		}
	case map[string]any:
		for k, v := range m {
			if n, ok := toInt64(v); ok && n > 0 {
				out[k] = n
			}
		}
	}
	return out
}

// ExtractProxy extracts *proxy.Config from an account map.
func ExtractProxy(acc map[string]any) *proxy.Config {
	raw, ok := acc["proxy"]
	if !ok || raw == nil {
		return nil
	}
	switch p := raw.(type) {
	case *proxy.Config:
		if p == nil || p.Server == "" {
			return nil
		}
		cp := *p
		return &cp
	case proxy.Config:
		if p.Server == "" {
			return nil
		}
		return &p
	default:
		b, err := json.Marshal(raw)
		if err != nil {
			return nil
		}
		var cfg proxy.Config
		if err := json.Unmarshal(b, &cfg); err != nil || cfg.Server == "" {
			return nil
		}
		return &cfg
	}
}

func stringMapToAny(m map[string]string) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func int64MapToAny(m map[string]int64) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func ptrToAny(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

func int64Field(m map[string]any, key string) int64 {
	if v, ok := m[key]; ok {
		if n, ok := toInt64(v); ok {
			return n
		}
	}
	return 0
}

func float64Field(m map[string]any, key string) float64 {
	v, ok := m[key]
	if !ok || v == nil {
		return 0
	}
	switch x := v.(type) {
	case float64:
		return x
	case float32:
		return float64(x)
	case int:
		return float64(x)
	case int64:
		return float64(x)
	default:
		return 0
	}
}

func boolDefaultTrue(m map[string]any, key string) bool {
	v, ok := m[key]
	if !ok || v == nil {
		return true
	}
	b, ok := v.(bool)
	if !ok {
		return true
	}
	return b
}

func strField(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}

// PublicAccount strips cookies and redacts proxy credentials.
func PublicAccount(acc map[string]any) map[string]any {
	cp := deepCopyMap(acc)
	if cp == nil {
		return nil
	}
	ck := ExtractCookies(acc)
	delete(cp, "cookies")
	pubProxy := proxy.Public(ExtractProxy(acc))
	if pubProxy == nil {
		cp["proxy"] = nil
	} else {
		cp["proxy"] = pubProxy
	}
	if rawWh, ok := cp["webhook"].(map[string]any); ok && rawWh != nil {
		sec, _ := rawWh["secret"].(string)
		delete(rawWh, "secret")
		rawWh["has_secret"] = strings.TrimSpace(sec) != ""
		cp["webhook"] = rawWh
	}
	cp["cookie_count"] = len(ck)
	return cp
}

// ---------- Accounts ----------

func (s *Store) AddAccount(cookies map[string]string, label string, cookiesExp map[string]int64) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()

	aid := randomHex(6)
	ck, exp := CleanAuthCookies(cookies, cookiesExp)
	now := time.Now().Unix()
	if label == "" {
		label = aid
	}
	acc := map[string]any{
		"id":             aid,
		"label":          label,
		"cookies":        stringMapToAny(ck),
		"cookies_exp":    int64MapToAny(exp),
		"expires_at":     ptrToAny(AccountExpiry(exp, now)),
		"expiry_anchor":  nil,
		"enabled":        true,
		"created_at":     now,
		"last_used":      nil,
		"last_keepalive": nil,
		"use_count":      0,
		"ok":             nil,
		"note":           "",
		"synced_at":      nil,
	}
	s.accounts = append(s.accounts, acc)
	_ = writeAtomicJSON(s.cfg.AccountsFile(), s.accounts)
	return deepCopyMap(acc)
}

func (s *Store) ListAccounts() []map[string]any {
	s.mu.RLock()
	defer s.mu.RUnlock()

	now := time.Now().Unix()
	out := make([]map[string]any, 0, len(s.accounts))
	for _, a := range s.accounts {
		item := PublicAccount(a)
		ck := ExtractCookies(a)
		ce := ExtractCookiesExp(a)
		if ce["hatch_vml"] > 0 || ce["hatch_sess"] > 0 {
			base := int64Field(a, "expiry_anchor")
			if base <= 0 {
				base = int64Field(a, "created_at")
			}
			item["expires_at"] = ptrToAny(AccountExpiry(ce, base))
		}
		if v := ce["hatch_vml"]; v > 0 {
			item["vml_expires_at"] = v
		} else {
			item["vml_expires_at"] = nil
		}
		if v := ce["hatch_sess"]; v > 0 {
			item["sess_expires_at"] = v
		} else {
			item["sess_expires_at"] = nil
		}
		if v := ce[OneTapCookie]; v > 0 {
			item["onetap_expires_at"] = v
		} else {
			item["onetap_expires_at"] = nil
		}
		if v := ce[DeviceCookie]; v > 0 {
			item["device_expires_at"] = v
		} else {
			item["device_expires_at"] = nil
		}
		otExp := ce[OneTapCookie]
		item["one_tap_ready"] = ck[OneTapCookie] != "" && (otExp <= 0 || otExp > now)
		item["one_tap_due"] = NeedsOneTapRenewal(ck, ce, now)
		item["cookie_count"] = len(ck)
		essOK := true
		for _, n := range EssentialCookies {
			if ck[n] == "" {
				essOK = false
				break
			}
		}
		item["essential_ok"] = essOK
		item["expires_estimated"] = ce["hatch_vml"] <= 0
		out = append(out, item)
	}
	return out
}

// RawAccounts returns a deep copy of all stored accounts (including cookies and proxy).
func (s *Store) RawAccounts() []map[string]any {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]map[string]any, len(s.accounts))
	for i, a := range s.accounts {
		out[i] = deepCopyMap(a)
	}
	return out
}

func (s *Store) GetAccount(aid string) map[string]any {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, a := range s.accounts {
		if strField(a, "id") == aid {
			return deepCopyMap(a)
		}
	}
	return nil
}

func (s *Store) DeleteAccount(aid string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := len(s.accounts)
	kept := make([]map[string]any, 0, n)
	for _, a := range s.accounts {
		if strField(a, "id") != aid {
			kept = append(kept, a)
		}
	}
	s.accounts = kept
	_ = writeAtomicJSON(s.cfg.AccountsFile(), s.accounts)
	return len(s.accounts) != n
}

// PickOptions configures PickAccount selection.
type PickOptions struct {
	PreferredID string
	Rotate      bool
	ForceRotate bool
	ExcludeID   string
	ExcludeIDs  map[string]struct{} // non-nil enforces strict exclusion (returns nil if all live are excluded)
	RecordUse   bool
}

// PickAccount mirrors store.py pick_account() 1:1.
func (s *Store) PickAccount(opts PickOptions) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()

	live := make([]map[string]any, 0, len(s.accounts))
	for _, a := range s.accounts {
		if boolDefaultTrue(a, "enabled") && len(ExtractCookies(a)) > 0 {
			live = append(live, a)
		}
	}
	if len(live) == 0 {
		return nil
	}

	blocked := make(map[string]struct{})
	for id := range opts.ExcludeIDs {
		blocked[id] = struct{}{}
	}
	if opts.ExcludeID != "" {
		blocked[opts.ExcludeID] = struct{}{}
	}
	if len(blocked) > 0 {
		available := make([]map[string]any, 0, len(live))
		for _, a := range live {
			if _, isBlocked := blocked[strField(a, "id")]; !isBlocked {
				available = append(available, a)
			}
		}
		if len(available) > 0 {
			live = available
		} else if opts.ExcludeIDs != nil {
			return nil
		} else if len(live) > 1 {
			filtered := make([]map[string]any, 0, len(live))
			for _, a := range live {
				if strField(a, "id") != opts.ExcludeID {
					filtered = append(filtered, a)
				}
			}
			if len(filtered) > 0 {
				live = filtered
			}
		}
	}

	if opts.PreferredID != "" && !opts.Rotate && !opts.ForceRotate {
		for _, a := range live {
			if strField(a, "id") == opts.PreferredID && !isExplicitFalse(a["ok"]) {
				s.stickyID = opts.PreferredID
				s.stickyCount = 1
				if opts.RecordUse {
					a["last_used"] = float64(time.Now().UnixNano()) / 1e9
					a["use_count"] = int64Field(a, "use_count") + 1
					_ = writeAtomicJSON(s.cfg.AccountsFile(), s.accounts)
				}
				return deepCopyMap(a)
			}
		}
	}

	healthy := make([]map[string]any, 0, len(live))
	for _, a := range live {
		if !isExplicitFalse(a["ok"]) {
			healthy = append(healthy, a)
		}
	}
	candidates := healthy
	if len(candidates) == 0 {
		candidates = live
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		luI, luJ := float64Field(candidates[i], "last_used"), float64Field(candidates[j], "last_used")
		if luI != luJ {
			return luI < luJ
		}
		return int64Field(candidates[i], "use_count") < int64Field(candidates[j], "use_count")
	})

	acc := candidates[0]
	s.stickyID = strField(acc, "id")
	s.stickyCount = 1
	if opts.RecordUse {
		acc["last_used"] = float64(time.Now().UnixNano()) / 1e9
		acc["use_count"] = int64Field(acc, "use_count") + 1
		_ = writeAtomicJSON(s.cfg.AccountsFile(), s.accounts)
	}
	return deepCopyMap(acc)
}

func isExplicitFalse(v any) bool {
	b, ok := v.(bool)
	return ok && !b
}

func isExplicitTrue(v any) bool {
	b, ok := v.(bool)
	return ok && b
}

func truncateRunes(s string, maxLen int) string {
	r := []rune(s)
	if len(r) <= maxLen {
		return s
	}
	return string(r[:maxLen])
}

func (s *Store) TouchKeepalive(aid string, okVal *bool, note string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	nowTS := time.Now().Unix()
	for _, a := range s.accounts {
		if strField(a, "id") == aid {
			if okVal != nil {
				a["ok"] = *okVal
				if *okVal {
					a["last_keepalive"] = nowTS
					ce := ExtractCookiesExp(a)
					base := int64Field(a, "expiry_anchor")
					if base <= 0 {
						base = int64Field(a, "created_at")
					}
					a["expires_at"] = ptrToAny(AccountExpiry(ce, base))
				}
			}
			if note != "" {
				a["note"] = truncateRunes(note, 300)
			}
			a["checked_at"] = nowTS
		}
	}
	_ = writeAtomicJSON(s.cfg.AccountsFile(), s.accounts)
}

func (s *Store) Mark(aid string, ok bool, note string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	nowTS := time.Now().Unix()
	for _, a := range s.accounts {
		if strField(a, "id") == aid {
			a["ok"] = ok
			a["note"] = truncateRunes(note, 300)
			a["checked_at"] = nowTS
		}
	}
	_ = writeAtomicJSON(s.cfg.AccountsFile(), s.accounts)
}

// UpdateAccount updates fields on an account; nil values are skipped EXCEPT for "ok".
func (s *Store) UpdateAccount(aid string, kw map[string]any) map[string]any {
	return s.UpdateAccountWithNulls(aid, kw, nil)
}

// UpdateAccountWithNulls updates fields on an account, allowing explicit nil assignment for keys in nullKeys.
func (s *Store) UpdateAccountWithNulls(aid string, kw map[string]any, nullKeys map[string]bool) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, a := range s.accounts {
		if strField(a, "id") != aid {
			continue
		}
		updates := make(map[string]any, len(kw))
		for k, v := range kw {
			updates[k] = v
		}
		if rawCK, hasCK := updates["cookies"]; hasCK && rawCK != nil {
			tmp := map[string]any{"cookies": rawCK}
			ck, _ := CleanAuthCookies(ExtractCookies(tmp), nil)
			updates["cookies"] = stringMapToAny(ck)
		}
		hasExp := false
		if rawCE, ok := updates["cookies_exp"]; ok && rawCE != nil {
			tmp := map[string]any{"cookies_exp": rawCE}
			_, ce := CleanAuthCookies(nil, ExtractCookiesExp(tmp))
			updates["cookies_exp"] = int64MapToAny(ce)
			hasExp = true
		}

		for k, v := range updates {
			if v != nil || k == "ok" || (nullKeys != nil && nullKeys[k]) {
				a[k] = v
			}
		}
		for k, isNull := range nullKeys {
			if isNull {
				if _, inUpdates := updates[k]; !inUpdates {
					a[k] = nil
				}
			}
		}

		if hasExp {
			ce := ExtractCookiesExp(a)
			if ce["hatch_vml"] > 0 {
				a["expiry_anchor"] = nil
			} else if int64Field(a, "expiry_anchor") <= 0 {
				a["expiry_anchor"] = time.Now().Unix()
			}
			base := int64Field(a, "expiry_anchor")
			if base <= 0 {
				base = int64Field(a, "created_at")
			}
			a["expires_at"] = ptrToAny(AccountExpiry(ce, base))
		}
		_ = writeAtomicJSON(s.cfg.AccountsFile(), s.accounts)
		return deepCopyMap(a)
	}
	return nil
}

func (s *Store) Stats() map[string]int {
	s.mu.RLock()
	defer s.mu.RUnlock()

	now := time.Now().Unix()
	total := len(s.accounts)
	enabled, bad, healthy, expiring, expired := 0, 0, 0, 0, 0
	for _, a := range s.accounts {
		if !boolDefaultTrue(a, "enabled") {
			continue
		}
		enabled++
		if isExplicitFalse(a["ok"]) {
			bad++
		} else if isExplicitTrue(a["ok"]) {
			healthy++
		}
		exp := int64Field(a, "expires_at")
		if exp > 0 {
			if exp-now < 3*86400 {
				expiring++
			}
			if exp <= now {
				expired++
			}
		}
	}
	return map[string]int{
		"total":    total,
		"enabled":  enabled,
		"disabled": total - enabled,
		"healthy":  healthy,
		"error":    bad,
		"expiring": expiring,
		"expired":  expired,
	}
}

// ---------- Tasks ----------

func (s *Store) CreateTask(kind, prompt string) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()

	tid := "task_" + randomHex(10)
	now := time.Now().Unix()
	t := map[string]any{
		"id":         tid,
		"object":     "task",
		"kind":       kind,
		"prompt":     prompt,
		"status":     "queued",
		"created_at": now,
		"updated_at": now,
		"result":     nil,
		"error":      nil,
	}
	s.tasks[tid] = t
	_ = writeAtomicJSON(s.cfg.TasksFile(), s.tasks)
	s.lastTaskDiskWrite = time.Now()
	return deepCopyMap(t)
}

func (s *Store) UpdateTask(tid string, kw map[string]any) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()

	t, ok := s.tasks[tid]
	if !ok {
		return nil
	}
	oldProgress := float64Field(t, "progress")
	for k, v := range kw {
		t[k] = v
	}
	t["updated_at"] = time.Now().Unix()

	progressOnly := len(kw) > 0
	for k := range kw {
		if k != "progress" && k != "queue_elapsed" {
			progressOnly = false
			break
		}
	}
	now := time.Now()
	newProgress := float64Field(t, "progress")
	shouldFlush := !progressOnly ||
		math.Abs(newProgress-oldProgress) >= 10 ||
		now.Sub(s.lastTaskDiskWrite) >= 3*time.Second
	if shouldFlush {
		_ = writeAtomicJSON(s.cfg.TasksFile(), s.tasks)
		s.lastTaskDiskWrite = now
	}
	return deepCopyMap(t)
}

func (s *Store) GetTask(tid string) map[string]any {
	s.mu.RLock()
	defer s.mu.RUnlock()
	t, ok := s.tasks[tid]
	if !ok {
		return nil
	}
	return deepCopyMap(t)
}

func (s *Store) ListTasks(limit int) []map[string]any {
	s.mu.RLock()
	defer s.mu.RUnlock()

	items := make([]map[string]any, 0, len(s.tasks))
	for _, t := range s.tasks {
		items = append(items, t)
	}
	sort.SliceStable(items, func(i, j int) bool {
		return int64Field(items[i], "created_at") > int64Field(items[j], "created_at")
	})
	if limit == 0 {
		return []map[string]any{}
	}
	if limit > 0 && len(items) > limit {
		items = items[:limit]
	}
	out := make([]map[string]any, len(items))
	for i, t := range items {
		out[i] = deepCopyMap(t)
	}
	return out
}

func (s *Store) AllTasks() []map[string]any {
	return s.ListTasks(-1)
}

func (s *Store) DeleteTask(tid string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.tasks[tid]; !ok {
		return false
	}
	delete(s.tasks, tid)
	_ = writeAtomicJSON(s.cfg.TasksFile(), s.tasks)
	return true
}

func (s *Store) ClearTasks(keep int) int {
	s.mu.Lock()
	defer s.mu.Unlock()

	if keep < 0 {
		keep = 0
	}
	items := make([]map[string]any, 0, len(s.tasks))
	for _, t := range s.tasks {
		items = append(items, t)
	}
	sort.SliceStable(items, func(i, j int) bool {
		return int64Field(items[i], "created_at") > int64Field(items[j], "created_at")
	})
	keepIDs := make(map[string]struct{}, keep)
	for i := 0; i < len(items) && i < keep; i++ {
		keepIDs[strField(items[i], "id")] = struct{}{}
	}
	removed := len(s.tasks) - len(keepIDs)
	next := make(map[string]map[string]any, len(keepIDs))
	for k, v := range s.tasks {
		if _, ok := keepIDs[k]; ok {
			next[k] = v
		}
	}
	s.tasks = next
	_ = writeAtomicJSON(s.cfg.TasksFile(), s.tasks)
	if removed < 0 {
		return 0
	}
	return removed
}
