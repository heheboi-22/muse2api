package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"muse2api/internal/config"
	"muse2api/internal/store"
	"muse2api/internal/webhook"
)

func TestAdminWebhookEndpoints(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Load()
	cfg.BaseDir = dir
	cfg.SetAPIKey("")
	_ = cfg.EnsureDirs()

	st := store.New(cfg)
	acc := st.AddAccount(map[string]string{"hatch_sess": "abc"}, "akun-utama", nil)
	aid := acc["id"].(string)

	srv := NewServer(cfg, st, nil, nil, dir)

	sampleVal := "whval-123"
	var gotHeader string
	var gotEvent string
	var gotPayload webhook.Payload
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Get("X-Webhook-Secret")
		gotEvent = r.Header.Get("X-Muse2API-Event")
		_ = json.NewDecoder(r.Body).Decode(&gotPayload)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"received":true}`))
	}))
	defer receiver.Close()

	// 1. Save webhook config
	saveBody, _ := json.Marshal(webhookSaveRequest{
		Enabled:         true,
		URL:             receiver.URL,
		Secret:          sampleVal,
		Events:          []string{webhook.EventMessageCreated, webhook.EventApprovalRequested},
		PollIntervalSec: 7,
	})
	req := httptest.NewRequest(http.MethodPost, "/admin/accounts/"+aid+"/webhook", bytes.NewReader(saveBody))
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 saving webhook, got %d: %s", rec.Code, rec.Body.String())
	}

	var pubAcc map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &pubAcc); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	whMap, _ := pubAcc["webhook"].(map[string]any)
	if whMap == nil {
		t.Fatalf("expected webhook field in public account, got %+v", pubAcc)
	}
	if _, leaked := whMap["secret"]; leaked {
		t.Fatalf("secret must be redacted in PublicAccount response: %+v", whMap)
	}
	if hasSec, _ := whMap["has_secret"].(bool); !hasSec {
		t.Fatalf("expected has_secret=true, got %+v", whMap)
	}

	// 2. Test webhook (using saved URL & saved secret by sending empty body)
	testReq := httptest.NewRequest(http.MethodPost, "/admin/accounts/"+aid+"/webhook/test", bytes.NewReader([]byte(`{}`)))
	testRec := httptest.NewRecorder()
	srv.ServeHTTP(testRec, testReq)
	if testRec.Code != http.StatusOK {
		t.Fatalf("expected 200 testing webhook, got %d: %s", testRec.Code, testRec.Body.String())
	}
	var deliv webhook.DeliveryResult
	if err := json.Unmarshal(testRec.Body.Bytes(), &deliv); err != nil {
		t.Fatalf("unmarshal delivery result: %v", err)
	}
	if !deliv.OK || deliv.StatusCode != 200 {
		t.Fatalf("expected test delivery OK, got %+v", deliv)
	}
	if gotHeader != sampleVal || gotEvent != webhook.EventWebhookTest || gotPayload.AccountID != aid {
		t.Fatalf("unexpected received webhook: header=%q event=%q payload=%+v", gotHeader, gotEvent, gotPayload)
	}

	// 3. Check GET /admin/webhooks/status
	stReq := httptest.NewRequest(http.MethodGet, "/admin/webhooks/status", nil)
	stRec := httptest.NewRecorder()
	srv.ServeHTTP(stRec, stReq)
	if stRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on status, got %d: %s", stRec.Code, stRec.Body.String())
	}
	var statusResp struct {
		Webhooks []webhook.WatcherStatus `json:"webhooks"`
	}
	if err := json.Unmarshal(stRec.Body.Bytes(), &statusResp); err != nil {
		t.Fatalf("unmarshal status: %v", err)
	}
	if len(statusResp.Webhooks) != 1 || statusResp.Webhooks[0].AccountID != aid || !statusResp.Webhooks[0].Enabled {
		t.Fatalf("unexpected status response: %+v", statusResp.Webhooks)
	}
}
