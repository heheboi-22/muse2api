package engine

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"muse2api/internal/cdp"
	"muse2api/internal/config"
)

func TestNormalizeApproval(t *testing.T) {
	norm := NormalizeApproval(map[string]any{
		"approval_id":    "apr_1",
		"connector_name": "GitHub",
		"action_label":   "Push",
		"runtime_request_trace": map[string]any{
			"thread_id": "thr_99",
		},
		"message_revision": 4,
	})
	if norm["approval_id"] != "apr_1" || norm["display_name"] != "GitHub" || norm["thread_id"] != "thr_99" {
		t.Fatalf("unexpected normalized approval: %#v", norm)
	}
	opts, ok := norm["decision_options"].([]any)
	if !ok || len(opts) != 2 {
		t.Fatalf("expected default decision_options, got %#v", norm["decision_options"])
	}
}

func TestResolveHatchWidgets(t *testing.T) {
	widgets := []ChatWidget{
		{
			WidgetID:     "widget-699c33fb-d578-4337-83e1-03cfb873796d",
			Kind:         "option",
			Options:      []string{"Terapkan perbaikan", "Jangan ubah jadwalnya"},
			FallbackText: "- Terapkan perbaikan\n- Jangan ubah jadwalnya",
		},
		{
			WidgetID: "widget-opts-only",
			Kind:     "option",
			Options:  []string{"Opsi A", "Opsi B"},
		},
	}

	got := ResolveHatchWidgets("Kuterapkan?\n\n[[hatch_widget:widget-699c33fb-d578-4337-83e1-03cfb873796d]]", widgets)
	want := "Kuterapkan?\n\n- Terapkan perbaikan\n- Jangan ubah jadwalnya"
	if got != want {
		t.Fatalf("ResolveHatchWidgets mismatch:\ngot:  %q\nwant: %q", got, want)
	}

	gotOpts := ResolveHatchWidgets("Pilih:\n\n[[hatch_widget:widget-opts-only]]", widgets)
	wantOpts := "Pilih:\n\n- Opsi A\n- Opsi B"
	if gotOpts != wantOpts {
		t.Fatalf("ResolveHatchWidgets options fallback mismatch:\ngot:  %q\nwant: %q", gotOpts, wantOpts)
	}

	gotUnknown := ResolveHatchWidgets("Halo\n\n[[hatch_widget:widget-unknown]]", widgets)
	if gotUnknown != "Halo" {
		t.Fatalf("expected unknown widget token stripped, got %q", gotUnknown)
	}

	plain := "Pesan biasa tanpa widget"
	if ResolveHatchWidgets(plain, nil) != plain {
		t.Fatalf("expected plain text unchanged")
	}
}

func TestRPCMockCDP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		for {
			_, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var req struct {
				ID     int64          `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if json.Unmarshal(data, &req) != nil {
				return
			}
			expr, _ := req.Params["expression"].(string)
			var val string
			switch {
			case strings.Contains(expr, "egress.approvals"):
				val = `{"ok":true,"pending":[{"approval_id":"a1","display_name":"Slack","message_revision":2,"runtime_request_trace":{"thread_id":"t1"}}]}`
			case strings.Contains(expr, "egress.approval.decide"):
				val = `{"ok":true,"approval":{"approval_id":"a1","display_name":"Slack"}}`
			case strings.Contains(expr, "session.rename"):
				val = `{"ok":true,"thread_id":"t1","title":"New Title","updated":true}`
			default:
				val = `{"ok":false,"error":"unexpected"}`
			}
			resp := map[string]any{
				"id": req.ID,
				"result": map[string]any{
					"result": map[string]any{"type": "string", "value": val},
				},
			}
			b, _ := json.Marshal(resp)
			_ = conn.Write(r.Context(), websocket.MessageText, b)
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	client, err := cdp.Dial(context.Background(), wsURL, 5*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()

	t.Setenv("MUSE2API_DATA_DIR", t.TempDir())
	cfg := config.Load()
	eng := New(cfg)
	sess := eng.NewSession(nil, false)
	sess.Page = client

	pending, err := sess.ListPendingApprovalsOnCurrentPage(context.Background(), 5*time.Second)
	if err != nil || len(pending) != 1 || pending[0]["approval_id"] != "a1" {
		t.Fatalf("ListPendingApprovals failed: %v %#v", err, pending)
	}

	rev := 2
	decided, err := sess.DecideApprovalOnCurrentPage(context.Background(), "a1", "allow_once", &rev, 5*time.Second)
	if err != nil || decided["ok"] != true {
		t.Fatalf("DecideApproval failed: %v %#v", err, decided)
	}

	renamed, err := sess.RenameThreadOnCurrentPage(context.Background(), "t1", "New Title", 5*time.Second)
	if err != nil || renamed["updated"] != true || renamed["title"] != "New Title" {
		t.Fatalf("RenameThread failed: %v %#v", err, renamed)
	}

	// Validation error check
	_, err = sess.DecideApprovalOnCurrentPage(context.Background(), "a1", "invalid_dec", nil, 5*time.Second)
	var valErr *ValidationError
	if !errors.As(err, &valErr) {
		t.Fatalf("expected ValidationError, got %v", err)
	}
}

func TestNormalizeRPCTimeout(t *testing.T) {
	cases := []struct {
		in   time.Duration
		want time.Duration
	}{
		{0, 30 * time.Second},
		{-5 * time.Second, 30 * time.Second},
		{5 * time.Second, 10 * time.Second},
		{10 * time.Second, 10 * time.Second},
		{15 * time.Second, 15 * time.Second},
	}
	for _, tc := range cases {
		if got := normalizeRPCTimeout(tc.in); got != tc.want {
			t.Errorf("normalizeRPCTimeout(%v) = %v, want %v", tc.in, got, tc.want)
		}
	}
}
