package cdp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"
)

const MaxMessageBytes = 256 << 20 // 256 MiB for large base64 video extraction

// CDPError represents a protocol-level error returned by Chrome DevTools Protocol.
type CDPError struct {
	Method string
	Detail any
}

func (e *CDPError) Error() string {
	return fmt.Sprintf("%s: %v", e.Method, e.Detail)
}

// Client is a minimal, thread-safe custom CDP WebSocket client (1:1 port of cdp.py).
// A dedicated background reader goroutine owns conn.Read using a lifetime context so
// per-call Send timeouts and Pump duration expiries never cancel conn.Read or close
// the underlying WebSocket connection (unlike passing a short-lived context directly
// to coder/websocket's Conn.Read).
type Client struct {
	conn           *websocket.Conn
	defaultTimeout time.Duration

	readCtx    context.Context
	readCancel context.CancelFunc
	done       chan struct{}
	readErrMu  sync.Mutex
	readErr    error

	writeMu sync.Mutex
	mu      sync.Mutex
	nextID  int64
	closed  bool
	pending map[int64]chan map[string]any
	events  chan map[string]any
}

// Dial connects to a Chrome DevTools WebSocket endpoint with a 256 MiB read limit.
func Dial(ctx context.Context, wsURL string, defaultTimeout time.Duration) (*Client, error) {
	if defaultTimeout <= 0 {
		defaultTimeout = 90 * time.Second
	}
	dialCtx, cancel := context.WithTimeout(ctx, defaultTimeout)
	defer cancel()

	conn, _, err := websocket.Dial(dialCtx, wsURL, nil)
	if err != nil {
		return nil, err
	}
	conn.SetReadLimit(MaxMessageBytes)

	readCtx, readCancel := context.WithCancel(context.Background())
	c := &Client{
		conn:           conn,
		defaultTimeout: defaultTimeout,
		readCtx:        readCtx,
		readCancel:     readCancel,
		done:           make(chan struct{}),
		pending:        make(map[int64]chan map[string]any),
		events:         make(chan map[string]any, 256),
	}
	go c.readLoop()
	return c, nil
}

func (c *Client) readLoop() {
	defer close(c.done)
	for {
		_, data, err := c.conn.Read(c.readCtx)
		if err != nil {
			c.readErrMu.Lock()
			c.readErr = err
			c.readErrMu.Unlock()
			return
		}
		var msg map[string]any
		if err := json.Unmarshal(data, &msg); err != nil {
			continue
		}
		if rawID, hasID := msg["id"]; hasID && rawID != nil {
			var gotID int64
			switch v := rawID.(type) {
			case float64:
				gotID = int64(v)
			case int64:
				gotID = v
			default:
				continue
			}
			c.mu.Lock()
			ch, ok := c.pending[gotID]
			if ok {
				delete(c.pending, gotID)
			}
			c.mu.Unlock()
			if ok {
				ch <- msg
			}
			continue
		}
		if _, hasMethod := msg["method"]; hasMethod {
			select {
			case c.events <- msg:
			default:
				// Drop oldest queued event to keep recent events fresh without blocking reads.
				select {
				case <-c.events:
				default:
				}
				select {
				case c.events <- msg:
				default:
				}
			}
		}
	}
}

func (c *Client) lastReadErr() error {
	c.readErrMu.Lock()
	defer c.readErrMu.Unlock()
	if c.readErr != nil {
		return c.readErr
	}
	return errors.New("CDP client closed")
}

// Send issues a single CDP method call and blocks until the matching response id arrives.
func (c *Client) Send(ctx context.Context, method string, params map[string]any, timeout time.Duration) (map[string]any, error) {
	if timeout <= 0 {
		timeout = c.defaultTimeout
	}

	c.mu.Lock()
	if c.closed || c.conn == nil {
		c.mu.Unlock()
		return nil, errors.New("CDP client closed")
	}
	c.nextID++
	mid := c.nextID
	respCh := make(chan map[string]any, 1)
	c.pending[mid] = respCh
	c.mu.Unlock()

	cleanupPending := func() {
		c.mu.Lock()
		delete(c.pending, mid)
		c.mu.Unlock()
	}

	if params == nil {
		params = map[string]any{}
	}
	reqBytes, err := json.Marshal(map[string]any{
		"id":     mid,
		"method": method,
		"params": params,
	})
	if err != nil {
		cleanupPending()
		return nil, err
	}

	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	c.writeMu.Lock()
	writeErr := c.conn.Write(callCtx, websocket.MessageText, reqBytes)
	c.writeMu.Unlock()
	if writeErr != nil {
		cleanupPending()
		if errors.Is(writeErr, context.DeadlineExceeded) || errors.Is(callCtx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("CDP %s 超时", method)
		}
		return nil, writeErr
	}

	select {
	case msg := <-respCh:
		if errObj, hasErr := msg["error"]; hasErr && errObj != nil {
			return nil, &CDPError{Method: method, Detail: errObj}
		}
		return msg, nil
	case <-callCtx.Done():
		cleanupPending()
		if errors.Is(callCtx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("CDP %s 超时", method)
		}
		return nil, callCtx.Err()
	case <-c.done:
		cleanupPending()
		return nil, c.lastReadErr()
	}
}

// JS evaluates a JavaScript expression via Runtime.evaluate with returnByValue=true.
func (c *Client) JS(ctx context.Context, expr string, awaitPromise bool, timeout time.Duration) (any, error) {
	r, err := c.Send(ctx, "Runtime.evaluate", map[string]any{
		"expression":    expr,
		"returnByValue": true,
		"awaitPromise":  awaitPromise,
	}, timeout)
	if err != nil {
		return nil, err
	}
	resOuter, _ := r["result"].(map[string]any)
	if resOuter != nil {
		if inner, ok := resOuter["result"].(map[string]any); ok {
			if val, hasVal := inner["value"]; hasVal {
				return val, nil
			}
		}
		return resOuter, nil
	}
	return nil, nil
}

// EvalObjectID evaluates a JS expression with returnByValue=false and returns result.result.objectId.
func (c *Client) EvalObjectID(ctx context.Context, expr string, timeout time.Duration) (string, error) {
	r, err := c.Send(ctx, "Runtime.evaluate", map[string]any{
		"expression":    expr,
		"returnByValue": false,
		"awaitPromise":  false,
	}, timeout)
	if err != nil {
		return "", err
	}
	resOuter, _ := r["result"].(map[string]any)
	if resOuter == nil {
		return "", nil
	}
	inner, _ := resOuter["result"].(map[string]any)
	if inner == nil {
		return "", nil
	}
	oid, _ := inner["objectId"].(string)
	return oid, nil
}

// Pump reads CDP events for up to duration d, forwarding event frames to onEvent
// without closing the WebSocket when the duration elapses.
func (c *Client) Pump(ctx context.Context, d time.Duration, onEvent func(map[string]any)) {
	c.mu.Lock()
	closed := c.closed || c.conn == nil
	c.mu.Unlock()
	if closed {
		return
	}

	timer := time.NewTimer(d)
	defer timer.Stop()

	for {
		select {
		case ev := <-c.events:
			if onEvent != nil {
				onEvent(ev)
			}
		case <-timer.C:
			return
		case <-ctx.Done():
			return
		case <-c.done:
			return
		}
	}
}

// Close closes the underlying WebSocket connection and stops the background reader.
func (c *Client) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	conn := c.conn
	c.mu.Unlock()

	if c.readCancel != nil {
		c.readCancel()
	}
	if conn != nil {
		return conn.Close(websocket.StatusNormalClosure, "")
	}
	return nil
}

// HTTPJSON performs a simple HTTP GET and decodes JSON into a map.
func HTTPJSON(ctx context.Context, targetURL string, timeout time.Duration) (map[string]any, error) {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, err
	}
	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}
