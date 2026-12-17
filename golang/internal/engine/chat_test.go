package engine

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"muse2api/internal/cdp"
	"muse2api/internal/config"
)

func TestComputeStreamDelta(t *testing.T) {
	// 1. Simple prefix growth
	d, sent := ComputeStreamDelta("Hello", "Hello world", false)
	if d != " world" || sent != "Hello world" {
		t.Fatalf("prefix growth: d=%q sent=%q", d, sent)
	}

	// 2. New bubble adds separator
	d, sent = ComputeStreamDelta("First bubble", "Second bubble", true)
	if d != "\n\nSecond bubble" || sent != "Second bubble" {
		t.Fatalf("new bubble: d=%q sent=%q", d, sent)
	}

	// 3. Mid-stream DOM re-render with CJK + emoji (rune-safe anchor 20/12)
	oldSent := "你好世界🎉这是一段用来测试中文锚点截断保护的文本，确保不会把多字节字符切碎"
	rerendered := "**你好世界🎉**这是一段用来测试中文锚点截断保护的文本，确保不会把多字节字符切碎，并且新增了后缀！"
	d, sent = ComputeStreamDelta(oldSent, rerendered, false)
	if d != "，并且新增了后缀！" || sent != rerendered {
		t.Fatalf("cjk anchor: d=%q sent=%q", d, sent)
	}

	// 4. Empty cur does not overwrite sent
	d, sent = ComputeStreamDelta("keep", "", false)
	if d != "" || sent != "keep" {
		t.Fatalf("empty cur: d=%q sent=%q", d, sent)
	}

	// 5. Trailing closing delimiter in sent does not eat characters from growing bold span
	d, sent = ComputeStreamDelta("- **Demo di depan Kantor**", "- **Demo di depan Kantor PBB Jakarta ricuh,**", false)
	if d != " PBB Jakarta ricuh,**" || sent != "- **Demo di depan Kantor PBB Jakarta ricuh,**" {
		t.Fatalf("growing bold fallback: d=%q sent=%q", d, sent)
	}
}

func TestChatStreamTurnGrowingBoldMarkdown(t *testing.T) {
	polls := []string{
		`{"cnt":0,"total":0,"txt":"","stop":false}`,
		`{"cnt":1,"total":1,"txt":"- **Demo di depan Kantor**","stop":true}`,
		`{"cnt":1,"total":1,"txt":"- **Demo di depan Kantor PBB Jakarta ricuh,**","stop":true}`,
		`{"cnt":1,"total":1,"txt":"- **Demo di depan Kantor PBB Jakarta ricuh,** 19 polisi terluka.\n- **4**","stop":true}`,
		`{"cnt":1,"total":1,"txt":"- **Demo di depan Kantor PBB Jakarta ricuh,** 19 polisi terluka.\n- **4 provinsi siaga bencana**","stop":true}`,
		`{"cnt":1,"total":1,"txt":"- **Demo di depan Kantor PBB Jakarta ricuh,** 19 polisi terluka.\n- **4 provinsi siaga bencana jelang Nataru:**","stop":true}`,
		`{"cnt":1,"total":1,"txt":"- **Demo di depan Kantor PBB Jakarta ricuh,** 19 polisi terluka.\n- **4 provinsi siaga bencana jelang Nataru:**","stop":false}`,
	}
	var pollCount atomic.Int32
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
			var val any = true
			switch {
			case strings.Contains(expr, "nonEmpty"):
				idx := int(pollCount.Add(1)) - 1
				if idx >= len(polls) {
					idx = len(polls) - 1
				}
				val = polls[idx]
			case strings.Contains(expr, "baseBubbleCount"):
				val = `{"items":[],"pending":false}`
			case strings.Contains(expr, "getBoundingClientRect"):
				val = `{"x":100,"y":200}`
			case strings.Contains(expr, "HTMLTextAreaElement"):
				val = 5
			case strings.Contains(expr, "no-button"):
				val = "clicked"
			}
			resp := map[string]any{
				"id":     req.ID,
				"result": map[string]any{"result": map[string]any{"value": val}},
			}
			b, _ := json.Marshal(resp)
			_ = conn.Write(r.Context(), websocket.MessageText, b)
		}
	}))
	defer srv.Close()

	client, err := cdp.Dial(context.Background(), "ws"+strings.TrimPrefix(srv.URL, "http"), 5*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()

	t.Setenv("MUSE2API_DATA_DIR", t.TempDir())
	eng := New(config.Load())
	sess := eng.NewSession(nil, false)
	sess.Page = client

	var chunks []string
	err = sess.chatStreamTurn(context.Background(), "berita hari ini", 10*time.Second, nil, func(c string) error {
		chunks = append(chunks, c)
		return nil
	})
	if err != nil {
		t.Fatalf("chatStreamTurn: %v", err)
	}
	got := strings.Join(chunks, "")
	want := "- **Demo di depan Kantor PBB Jakarta ricuh,** 19 polisi terluka.\n- **4 provinsi siaga bencana jelang Nataru:**"
	if got != want {
		t.Fatalf("streaming bold mismatch:\ngot:  %q\nwant: %q\nchunks=%v", got, want, chunks)
	}
}

func TestChatStreamTurnMockCDP(t *testing.T) {
	var pollCount atomic.Int32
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
			var val any = true
			switch {
			case strings.Contains(expr, "nonEmpty"):
				n := pollCount.Add(1)
				switch {
				case n == 1:
					val = `{"cnt":0,"total":0,"txt":"","stop":false}`
				case n == 2:
					val = `{"cnt":1,"total":1,"txt":"Hello","stop":true}`
				case n == 3:
					val = `{"cnt":1,"total":1,"txt":"Hello Go!","stop":true}`
				default:
					val = `{"cnt":1,"total":1,"txt":"Hello Go!","stop":false}`
				}
			case strings.Contains(expr, "baseBubbleCount"):
				val = `{"items":[],"pending":false}`
			case strings.Contains(expr, "getBoundingClientRect"):
				val = `{"x":100,"y":200}`
			case strings.Contains(expr, "HTMLTextAreaElement"):
				val = 5
			case strings.Contains(expr, "no-button"):
				val = "clicked"
			}
			resp := map[string]any{
				"id": req.ID,
				"result": map[string]any{
					"result": map[string]any{"value": val},
				},
			}
			b, _ := json.Marshal(resp)
			_ = conn.Write(r.Context(), websocket.MessageText, b)
		}
	}))
	defer srv.Close()

	client, err := cdp.Dial(context.Background(), "ws"+strings.TrimPrefix(srv.URL, "http"), 5*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()

	t.Setenv("MUSE2API_DATA_DIR", t.TempDir())
	eng := New(config.Load())
	sess := eng.NewSession(nil, false)
	sess.Page = client

	var chunks []string
	err = sess.chatStreamTurn(context.Background(), "hi", 10*time.Second, nil, func(c string) error {
		chunks = append(chunks, c)
		return nil
	})
	if err != nil {
		t.Fatalf("chatStreamTurn: %v", err)
	}
	full := strings.Join(chunks, "")
	if full != "Hello Go!" {
		t.Fatalf("got %q want %q (chunks=%v)", full, "Hello Go!", chunks)
	}
}

func TestMaterializeChatImageBase64Whitespace(t *testing.T) {
	t.Setenv("MUSE2API_DATA_DIR", t.TempDir())
	eng := New(config.Load())
	sess := eng.NewSession(nil, false)

	// >= 256-byte PNG payload with embedded spaces/newlines in base64 (matches Python base64.b64decode)
	raw := append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 300)...)
	enc := base64.StdEncoding.EncodeToString(raw)
	wrapped := enc[:40] + "\n " + enc[40:80] + "\r\n\t" + enc[80:]
	urlPath := sess.materializeChatImage(context.Background(), chatImageItem{
		Src: "data:image/png;base64," + wrapped,
	})
	if !strings.HasPrefix(urlPath, "/v1/media/") || !strings.HasSuffix(urlPath, ".png") {
		t.Fatalf("expected saved /v1/media/*.png URL for whitespace-wrapped base64, got %q", urlPath)
	}
}

func TestChatStreamTurnContinuedThreadNoConcat(t *testing.T) {
	polls := []string{
		`{"cnt":1,"total":1,"txt":"Balasan lama sebelumnya.","stop":false}`,
		`{"cnt":1,"total":1,"txt":"Balasan lama sebelumnya. (hydrated)","stop":false}`,
		`{"cnt":1,"total":1,"txt":"Balasan lama sebelumnya. (hydrated)","stop":true}`,
		`{"cnt":2,"total":2,"txt":"Balasan baru","stop":true}`,
		`{"cnt":2,"total":2,"txt":"Balasan baru yang bersih!","stop":true}`,
		`{"cnt":2,"total":2,"txt":"Balasan baru yang bersih!","stop":false}`,
	}
	var pollCount atomic.Int32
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
			var val any = true
			switch {
			case strings.Contains(expr, "nonEmpty"):
				idx := int(pollCount.Add(1)) - 1
				if idx >= len(polls) {
					idx = len(polls) - 1
				}
				val = polls[idx]
			case strings.Contains(expr, "baseBubbleCount"):
				val = `{"items":[],"pending":false}`
			case strings.Contains(expr, "getBoundingClientRect"):
				val = `{"x":100,"y":200}`
			case strings.Contains(expr, "HTMLTextAreaElement"):
				val = 5
			case strings.Contains(expr, "no-button"):
				val = "clicked"
			}
			resp := map[string]any{
				"id":     req.ID,
				"result": map[string]any{"result": map[string]any{"value": val}},
			}
			b, _ := json.Marshal(resp)
			_ = conn.Write(r.Context(), websocket.MessageText, b)
		}
	}))
	defer srv.Close()

	client, err := cdp.Dial(context.Background(), "ws"+strings.TrimPrefix(srv.URL, "http"), 5*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()

	t.Setenv("MUSE2API_DATA_DIR", t.TempDir())
	eng := New(config.Load())
	sess := eng.NewSession(nil, false)
	sess.Page = client

	var chunks []string
	err = sess.chatStreamTurn(context.Background(), "lanjutkan", 10*time.Second, nil, func(c string) error {
		chunks = append(chunks, c)
		return nil
	})
	if err != nil {
		t.Fatalf("chatStreamTurn: %v", err)
	}
	got := strings.Join(chunks, "")
	want := "Balasan baru yang bersih!"
	if got != want {
		t.Fatalf("continued thread concat bug:\ngot:  %q\nwant: %q\nchunks=%v", got, want, chunks)
	}
}

func TestChatStreamTurnIgnoresOldBubbleBeforeLastUserAndRotatedImageTID(t *testing.T) {
	polls := []string{
		`{"cnt":2,"total":2,"txt":"Ini promptnya, tinggal copy:\n\n~~~text\nisi panjang","stop":false,"after_user":true}`,
		// After user sends a new prompt, old bubble reflows while still before last user bubble (after_user=false)
		`{"cnt":2,"total":2,"txt":"Ini promptnya, tinggal copy:\n\ntext","stop":true,"after_user":false}`,
		// New assistant bubble finally mounts after last user bubble (after_user=true)
		`{"cnt":2,"total":2,"txt":"Siap, framework itu kupakai buat audisi ulang edisi Natal.","stop":true,"after_user":true}`,
		`{"cnt":2,"total":2,"txt":"Siap, framework itu kupakai buat audisi ulang edisi Natal.","stop":false,"after_user":true}`,
	}
	var pollCount atomic.Int32
	var imgCallCount atomic.Int32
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
			var val any = true
			switch {
			case strings.Contains(expr, "nonEmpty"):
				idx := int(pollCount.Add(1)) - 1
				if idx >= len(polls) {
					idx = len(polls) - 1
				}
				val = polls[idx]
			case strings.Contains(expr, "baseBubbleCount"):
				n := imgCallCount.Add(1)
				if n == 1 {
					// Initial snapshot (-1) sees old attachment with old signed src
					val = `{"items":[{"src":"blob:https://muse.ai/old-1","alt":"old","w":512,"h":512,"att_tid":"hatch-chat-attachment-presentation-old1"}],"pending":false}`
				} else {
					// Post-turn poll sees same attachment tid with rotated blob src
					val = `{"items":[{"src":"blob:https://muse.ai/rotated-2","alt":"old","w":512,"h":512,"att_tid":"hatch-chat-attachment-presentation-old1"}],"pending":false}`
				}
			case strings.Contains(expr, "getBoundingClientRect"):
				val = `{"x":100,"y":200}`
			case strings.Contains(expr, "HTMLTextAreaElement"):
				val = 5
			case strings.Contains(expr, "no-button"):
				val = "clicked"
			}
			resp := map[string]any{
				"id":     req.ID,
				"result": map[string]any{"result": map[string]any{"value": val}},
			}
			b, _ := json.Marshal(resp)
			_ = conn.Write(r.Context(), websocket.MessageText, b)
		}
	}))
	defer srv.Close()

	client, err := cdp.Dial(context.Background(), "ws"+strings.TrimPrefix(srv.URL, "http"), 5*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()

	t.Setenv("MUSE2API_DATA_DIR", t.TempDir())
	eng := New(config.Load())
	sess := eng.NewSession(nil, false)
	sess.Page = client

	var chunks []string
	err = sess.chatStreamTurn(context.Background(), "audisi ulang", 10*time.Second, nil, func(c string) error {
		chunks = append(chunks, c)
		return nil
	})
	if err != nil {
		t.Fatalf("chatStreamTurn: %v", err)
	}
	got := strings.Join(chunks, "")
	want := "Siap, framework itu kupakai buat audisi ulang edisi Natal."
	if got != want {
		t.Fatalf("expected clean new reply without old bubble splice or rotated image:\ngot:  %q\nwant: %q\nchunks=%v", got, want, chunks)
	}
}
