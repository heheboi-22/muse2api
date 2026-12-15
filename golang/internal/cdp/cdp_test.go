package cdp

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
)

func TestCDPClientSendJSEventsAndErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		ctx := r.Context()
		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var req map[string]any
			_ = json.Unmarshal(data, &req)
			id := req["id"]
			method, _ := req["method"].(string)

			// Emit an interleaved CDP event before answering
			_ = conn.Write(ctx, websocket.MessageText, []byte(`{"method":"Network.requestWillBeSent","params":{}}`))

			switch method {
			case "Runtime.evaluate":
				params, _ := req["params"].(map[string]any)
				expr, _ := params["expression"].(string)
				if expr == "big" {
					bigStr := strings.Repeat("A", 2<<20) // 2 MiB payload
					resp, _ := json.Marshal(map[string]any{
						"id": id,
						"result": map[string]any{
							"result": map[string]any{"type": "string", "value": bigStr},
						},
					})
					_ = conn.Write(ctx, websocket.MessageText, resp)
				} else if expr == "obj" {
					resp, _ := json.Marshal(map[string]any{
						"id": id,
						"result": map[string]any{
							"result": map[string]any{"type": "object", "objectId": "obj-42"},
						},
					})
					_ = conn.Write(ctx, websocket.MessageText, resp)
				} else {
					resp, _ := json.Marshal(map[string]any{
						"id": id,
						"result": map[string]any{
							"result": map[string]any{"type": "string", "value": "hello"},
						},
					})
					_ = conn.Write(ctx, websocket.MessageText, resp)
				}
			case "Fail.me":
				resp, _ := json.Marshal(map[string]any{
					"id":    id,
					"error": map[string]any{"code": -32000, "message": "boom"},
				})
				_ = conn.Write(ctx, websocket.MessageText, resp)
			case "Slow.me":
				time.Sleep(300 * time.Millisecond)
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx := context.Background()
	client, err := Dial(ctx, wsURL, 5*time.Second)
	if err != nil {
		t.Fatalf("Dial failed: %v", err)
	}
	defer client.Close()

	val, err := client.JS(ctx, "1+1", false, 2*time.Second)
	if err != nil || val != "hello" {
		t.Fatalf("expected hello, got %v (%v)", val, err)
	}

	oid, err := client.EvalObjectID(ctx, "obj", 2*time.Second)
	if err != nil || oid != "obj-42" {
		t.Fatalf("expected obj-42, got %q (%v)", oid, err)
	}

	bigVal, err := client.JS(ctx, "big", false, 5*time.Second)
	if err != nil || len(bigVal.(string)) != 2<<20 {
		t.Fatalf("expected 2MiB string, got err=%v", err)
	}

	_, err = client.Send(ctx, "Fail.me", nil, 2*time.Second)
	var cdpErr *CDPError
	if !errors.As(err, &cdpErr) {
		t.Fatalf("expected CDPError, got %v", err)
	}

	_, err = client.Send(ctx, "Slow.me", nil, 80*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "超时") {
		t.Fatalf("expected timeout error, got %v", err)
	}

	// Regression: connection must remain alive after Send timeout and Pump expiry.
	// Wait for Slow.me's goroutine on server to finish, then Pump and call JS again.
	client.Pump(ctx, 80*time.Millisecond, nil)
	valAfter, err := client.JS(ctx, "1+1", false, 2*time.Second)
	if err != nil || valAfter != "hello" {
		t.Fatalf("expected connection alive after Send timeout & Pump, got %v (%v)", valAfter, err)
	}
}
