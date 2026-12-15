package store

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"muse2api/internal/config"
)

func TestCleanAuthCookiesAndOneTapLogic(t *testing.T) {
	ck, ce := CleanAuthCookies(
		map[string]string{
			"hatch_sess":             "abc",
			"hatch_native_auth_csrf": "ephemeral",
			"empty":                  "",
		},
		map[string]int64{
			"hatch_sess":             1800000000,
			"hatch_native_auth_csrf": 1800000000,
			"bad_zero":               0,
			"bad_neg":                -5,
		},
	)
	if len(ck) != 1 || ck["hatch_sess"] != "abc" {
		t.Fatalf("unexpected cleaned cookies: %+v", ck)
	}
	if len(ce) != 1 || ce["hatch_sess"] != 1800000000 {
		t.Fatalf("unexpected cleaned exp: %+v", ce)
	}

	now := int64(1700000000)
	// Expired one_tap must return false
	if NeedsOneTapRenewal(
		map[string]string{OneTapCookie: "ot", "hatch_sess": "s"},
		map[string]int64{OneTapCookie: now - 10, "hatch_sess": now + 100},
		now,
	) {
		t.Fatalf("expected expired one_tap to return false")
	}
	// Expiring hatch_sess (<15d) must trigger renewal
	if !NeedsOneTapRenewal(
		map[string]string{OneTapCookie: "ot", "hatch_sess": "s"},
		map[string]int64{OneTapCookie: now + 60*86400, "hatch_sess": now + 5*86400},
		now,
	) {
		t.Fatalf("expected expiring hatch_sess to trigger one_tap renewal")
	}
	// Healthy cookies must return false
	if NeedsOneTapRenewal(
		map[string]string{OneTapCookie: "ot", "hatch_sess": "s", DeviceCookie: "d"},
		map[string]int64{OneTapCookie: now + 60*86400, "hatch_sess": now + 25*86400, DeviceCookie: now + 25*86400},
		now,
	) {
		t.Fatalf("expected healthy cookies to not need renewal")
	}

	// AccountExpiry: min(hatch_vml, hatch_sess)
	exp := AccountExpiry(map[string]int64{"hatch_vml": now + 5000, "hatch_sess": now + 3000}, now)
	if exp == nil || *exp != now+3000 {
		t.Fatalf("expected min(vml, sess), got %v", exp)
	}
}

func TestLosslessRoundTripAndPickAccount(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MUSE2API_HOME", dir)
	cfg := config.Load()
	_ = cfg.EnsureDirs()

	// Seed accounts.json with unknown extra field "legacy_custom"
	seed := `[{"id":"acc1","label":"One","cookies":{"hatch_sess":"s1"},"cookies_exp":{"hatch_vml":1900000000},"enabled":true,"created_at":1700000000,"legacy_custom":{"nested":42}}]`
	if err := os.WriteFile(cfg.AccountsFile(), []byte(seed), 0o644); err != nil {
		t.Fatal(err)
	}

	st := New(cfg)
	acc2 := st.AddAccount(map[string]string{"hatch_sess": "s2"}, "Two", nil)
	id2 := acc2["id"].(string)

	// Verify legacy_custom survived disk write
	raw, err := os.ReadFile(cfg.AccountsFile())
	if err != nil {
		t.Fatal(err)
	}
	var parsed []map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatal(err)
	}
	if len(parsed) != 2 {
		t.Fatalf("expected 2 accounts, got %d", len(parsed))
	}
	if _, ok := parsed[0]["legacy_custom"]; !ok {
		t.Fatalf("legacy_custom field was lost on round-trip")
	}

	// PickAccount with exclude_ids must avoid busy accounts and return nil if all excluded
	p1 := st.PickAccount(PickOptions{ExcludeIDs: map[string]struct{}{"acc1": {}}, RecordUse: true})
	if p1 == nil || p1["id"] != id2 {
		t.Fatalf("expected %s, got %+v", id2, p1)
	}
	pNone := st.PickAccount(PickOptions{ExcludeIDs: map[string]struct{}{"acc1": {}, id2: {}}, RecordUse: false})
	if pNone != nil {
		t.Fatalf("expected nil when all accounts excluded, got %+v", pNone)
	}
}

func TestTaskThrottling(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MUSE2API_HOME", dir)
	cfg := config.Load()
	_ = cfg.EnsureDirs()

	st := New(cfg)
	task := st.CreateTask("video", "test prompt")
	tid := task["id"].(string)

	// Small progress delta (<10) immediately after create should not rewrite disk
	infoBefore, err := os.Stat(cfg.TasksFile())
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(15 * time.Millisecond)
	st.UpdateTask(tid, map[string]any{"progress": 5})
	infoAfterSmall, _ := os.Stat(cfg.TasksFile())
	if !infoAfterSmall.ModTime().Equal(infoBefore.ModTime()) {
		t.Fatalf("expected small progress update to be throttled")
	}

	// Large progress delta (>=10) must flush
	time.Sleep(15 * time.Millisecond)
	st.UpdateTask(tid, map[string]any{"progress": 25})
	raw, _ := os.ReadFile(cfg.TasksFile())
	var m map[string]map[string]any
	_ = json.Unmarshal(raw, &m)
	if m[tid]["progress"] != float64(25) {
		t.Fatalf("expected progress 25 flushed to disk, got %v", m[tid]["progress"])
	}

	// Also verify fixture data/accounts.example.json loads cleanly if present
	examplePath := filepath.Join("..", "..", "..", "data", "accounts.example.json")
	if data, err := os.ReadFile(examplePath); err == nil {
		var list []map[string]any
		if err := json.Unmarshal(data, &list); err != nil {
			t.Fatalf("failed to parse accounts.example.json: %v", err)
		}
	}
}

func TestUpdateAccountWithNullsResetsOkAndDoesNotMutateCallerMap(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MUSE2API_HOME", dir)
	cfg := config.Load()
	_ = cfg.EnsureDirs()

	st := New(cfg)
	acc := st.AddAccount(map[string]string{"hatch_sess": "s1"}, "acc-null", map[string]int64{"hatch_sess": 9999999999})
	aid := acc["id"].(string)
	st.Mark(aid, false, "expired")
	if got := st.GetAccount(aid)["ok"]; got != false {
		t.Fatalf("expected ok=false before reset, got %#v", got)
	}

	changes := map[string]any{
		"cookies": map[string]string{"hatch_sess": "s2"},
		"note":    "refreshed",
	}
	updated := st.UpdateAccountWithNulls(aid, changes, map[string]bool{"ok": true})
	if updated == nil {
		t.Fatalf("expected updated account, got nil")
	}
	if updated["ok"] != nil {
		t.Fatalf("expected ok reset to nil, got %#v", updated["ok"])
	}
	if _, mutated := changes["ok"]; mutated {
		t.Fatalf("UpdateAccountWithNulls must not mutate caller changes map")
	}
	// Existing cookies_exp must remain intact when not included in changes/nullKeys
	if expMap := ExtractCookiesExp(updated); expMap["hatch_sess"] != 9999999999 {
		t.Fatalf("expected existing cookies_exp preserved, got %#v", updated["cookies_exp"])
	}
}

