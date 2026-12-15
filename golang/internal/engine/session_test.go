package engine

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"muse2api/internal/config"
	"muse2api/internal/store"
)

func TestRenewSessionHTTPAssignedAndWake(t *testing.T) {
	var sessionCalls atomic.Int32
	var woke atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/session":
			n := sessionCalls.Add(1)
			w.Header().Add("Set-Cookie", "hatch_vml=; Max-Age=0; Path=/")
			w.Header().Add("Set-Cookie", "hatch_vml=vml_new_2; Max-Age=172800; Path=/")
			state := "STOPPED"
			if n >= 2 && woke.Load() {
				state = "RUNNING"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":   "assigned",
				"vm_id":    "vm-123",
				"vm_state": state,
			})
		case "/api/hatch/vm/wake":
			woke.Store(true)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cfg := config.Load()
	eng := New(cfg)
	eng.MuseBaseURL = srv.URL

	res, err := eng.RenewSessionHTTP(context.Background(), map[string]string{"hatch_sess": "sess1"}, nil, true, nil, true)
	if err != nil {
		t.Fatalf("RenewSessionHTTP failed: %v", err)
	}
	if !res.OK || !res.WakeRequested || !res.WakeOK || res.VMState != "RUNNING" {
		t.Fatalf("unexpected wake result: %+v", res)
	}
	if res.Cookies["hatch_vml"] != "vml_new_2" {
		t.Fatalf("expected rotated hatch_vml, got %+v", res.Cookies)
	}
}

func TestRenewSessionHTTPUnassignedPreservesRotatedCookies(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Set-Cookie", "hatch_sess=sess_rotated; Max-Age=2592000; Path=/")
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "unassigned"})
	}))
	defer srv.Close()

	eng := New(config.Load())
	eng.MuseBaseURL = srv.URL

	_, err := eng.RenewSessionHTTP(context.Background(), map[string]string{"hatch_sess": "sess_old"}, nil, false, nil, false)
	var unavail *MuseSessionUnavailable
	if !errors.As(err, &unavail) {
		t.Fatalf("expected MuseSessionUnavailable, got %v", err)
	}
	if !unavail.Rotated || unavail.Cookies["hatch_sess"] != "sess_rotated" {
		t.Fatalf("expected rotated cookies preserved, got %+v", unavail)
	}
}

func TestRenewSessionHTTP401OneTapRecovery(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/session":
			if strings.Contains(r.Header.Get("Cookie"), "hatch_sess=fresh_sess") {
				_ = json.NewEncoder(w).Encode(map[string]any{"status": "assigned", "vm_state": "RUNNING"})
				return
			}
			w.WriteHeader(http.StatusUnauthorized)
		case "/api/auth/native/restart":
			w.Header().Add("Set-Cookie", "hatch_native_auth_csrf=ephemeral_csrf; Max-Age=600")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"csrf_token": "csrf-xyz",
				"saved_accounts": []map[string]any{
					{"saved_account_id": "sa_1", "one_tap_available": true, "display_label": "user@test"},
				},
			})
		case "/api/auth/native/one-tap-login":
			if r.Header.Get("X-Hatch-CSRF-Token") != "csrf-xyz" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			w.Header().Add("Set-Cookie", "hatch_sess=fresh_sess; Max-Age=2592000")
			w.Header().Add("Set-Cookie", store.OneTapCookie+"=fresh_ot; Max-Age=7776000")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	eng := New(config.Load())
	eng.MuseBaseURL = srv.URL

	res, err := eng.RenewSessionHTTP(
		context.Background(),
		map[string]string{"hatch_sess": "expired_sess", store.OneTapCookie: "old_ot"},
		nil, false, nil, true,
	)
	if err != nil {
		t.Fatalf("expected 401 One-Tap recovery to succeed, got %v", err)
	}
	if !res.OneTapRenewed || res.Cookies["hatch_sess"] != "fresh_sess" {
		t.Fatalf("unexpected One-Tap recovery result: %+v", res)
	}
	if _, hasEph := res.Cookies["hatch_native_auth_csrf"]; hasEph {
		t.Fatalf("ephemeral auth cookie leaked into result")
	}
}

func TestRenewSessionHTTPNullStatusFormatsNone(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"status": nil})
	}))
	defer srv.Close()

	eng := New(config.Load())
	eng.MuseBaseURL = srv.URL

	_, err := eng.RenewSessionHTTP(context.Background(), map[string]string{"hatch_sess": "sess_old"}, nil, false, nil, false)
	if err == nil {
		t.Fatal("expected error for null status")
	}
	if !strings.Contains(err.Error(), "status=None") {
		t.Fatalf("expected error to contain 'status=None', got %q", err.Error())
	}
}

func TestRenewSessionHTTPWakeBodyDrainedBeforeCancel(t *testing.T) {
	var sessionCalls atomic.Int32
	var wakeBodyWritten atomic.Bool
	var wakeCtxCancelled atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/session":
			n := sessionCalls.Add(1)
			state := "STOPPED"
			if n >= 2 && wakeBodyWritten.Load() {
				state = "RUNNING"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":   "assigned",
				"vm_id":    "vm-stream",
				"vm_state": state,
			})
		case "/api/hatch/vm/wake":
			w.WriteHeader(http.StatusOK)
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			// Delay body write slightly so premature client context cancellation aborts the stream.
			select {
			case <-r.Context().Done():
				wakeCtxCancelled.Store(true)
				return
			case <-time.After(30 * time.Millisecond):
			}
			if _, err := w.Write([]byte(`{"ok":true,"woken":true}`)); err == nil {
				wakeBodyWritten.Store(true)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	eng := New(config.Load())
	eng.MuseBaseURL = srv.URL

	res, err := eng.RenewSessionHTTP(context.Background(), map[string]string{"hatch_sess": "sess1"}, nil, true, nil, true)
	if err != nil {
		t.Fatalf("RenewSessionHTTP failed: %v", err)
	}
	if wakeCtxCancelled.Load() {
		t.Fatal("wake request context was cancelled before response body was drained")
	}
	if !wakeBodyWritten.Load() || !res.WakeRequested || !res.WakeOK {
		t.Fatalf("expected wake body drained cleanly and WakeOK=true, got bodyWritten=%v res=%+v", wakeBodyWritten.Load(), res)
	}
}

func TestHarvestResponseCookiesMaxAgeFallbackToExpires(t *testing.T) {
	curCookies := map[string]string{}
	curExp := map[string]int64{}
	resp := &http.Response{
		Header: http.Header{
			"Set-Cookie": []string{
				"hatch_sess=abc123; Max-Age=notanumber; Expires=Wed, 21 Oct 2037 07:28:00 GMT; Path=/",
			},
		},
	}
	rotated := HarvestResponseCookies(resp, curCookies, curExp, false)
	if !rotated {
		t.Fatal("expected rotated=true for new hatch_sess")
	}
	if curCookies["hatch_sess"] != "abc123" {
		t.Fatalf("unexpected cookie value: %q", curCookies["hatch_sess"])
	}
	wantTS := time.Date(2037, time.October, 21, 7, 28, 0, 0, time.UTC).Unix()
	if curExp["hatch_sess"] != wantTS {
		t.Fatalf("expected fallback to Expires timestamp %d, got %d", wantTS, curExp["hatch_sess"])
	}
}
