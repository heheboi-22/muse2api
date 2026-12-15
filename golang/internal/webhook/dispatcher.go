package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	defaultHTTPTimeout    = 10 * time.Second
	maxResponseSnippetLen = 512
)

// Dispatcher sends outbound HTTP POST webhook deliveries.
type Dispatcher struct {
	Client   *http.Client
	Backoffs []time.Duration
}

// NewDispatcher returns a Dispatcher with sensible production defaults.
func NewDispatcher() *Dispatcher {
	return &Dispatcher{
		Client: &http.Client{
			Timeout: defaultHTTPTimeout,
		},
		Backoffs: []time.Duration{
			1 * time.Second,
			3 * time.Second,
			7 * time.Second,
		},
	}
}

// SendOnce performs a single synchronous HTTP POST webhook delivery without retries.
func (d *Dispatcher) SendOnce(ctx context.Context, targetURL, secret string, payload Payload) DeliveryResult {
	targetURL = strings.TrimSpace(targetURL)
	if targetURL == "" {
		return DeliveryResult{OK: false, Error: "webhook url is empty"}
	}
	if payload.Timestamp == 0 {
		payload.Timestamp = time.Now().Unix()
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(payload); err != nil {
		return DeliveryResult{OK: false, Error: fmt.Sprintf("marshal payload: %v", err)}
	}
	body := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(body))
	if err != nil {
		return DeliveryResult{OK: false, Error: fmt.Sprintf("build request: %v", err)}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "muse2api-webhook/1.0")
	req.Header.Set("X-Muse2API-Event", payload.Event)
	if s := strings.TrimSpace(secret); s != "" {
		req.Header.Set("X-Webhook-Secret", s)
	}

	client := d.Client
	if client == nil {
		client = &http.Client{Timeout: defaultHTTPTimeout}
	}

	start := time.Now()
	resp, err := client.Do(req)
	latencyMs := time.Since(start).Milliseconds()
	if err != nil {
		return DeliveryResult{
			OK:        false,
			LatencyMs: latencyMs,
			Error:     err.Error(),
		}
	}
	defer resp.Body.Close()

	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseSnippetLen+1))
	snippet := strings.TrimSpace(string(respBytes))
	if len(snippet) > maxResponseSnippetLen {
		snippet = snippet[:maxResponseSnippetLen] + "..."
	}

	ok := resp.StatusCode >= 200 && resp.StatusCode < 300
	res := DeliveryResult{
		OK:         ok,
		StatusCode: resp.StatusCode,
		LatencyMs:  latencyMs,
		Response:   snippet,
	}
	if !ok {
		res.Error = fmt.Sprintf("HTTP %d", resp.StatusCode)
		if snippet != "" {
			res.Error += ": " + snippet
		}
	}
	return res
}

// SendWithRetry delivers a webhook with up to 3 attempts (exponential backoff) on
// network errors, HTTP 429, or HTTP 5xx. Never retries other 4xx errors.
func (d *Dispatcher) SendWithRetry(ctx context.Context, targetURL, secret string, payload Payload) DeliveryResult {
	backoffs := d.Backoffs
	if len(backoffs) == 0 {
		backoffs = []time.Duration{1 * time.Second, 3 * time.Second}
	}
	maxAttempts := 3
	var last DeliveryResult
	for attempt := 0; attempt < maxAttempts; attempt++ {
		last = d.SendOnce(ctx, targetURL, secret, payload)
		if last.OK {
			return last
		}
		if last.StatusCode >= 400 && last.StatusCode < 500 && last.StatusCode != http.StatusTooManyRequests {
			return last
		}
		if attempt+1 >= maxAttempts {
			break
		}
		delay := backoffs[min(attempt, len(backoffs)-1)]
		if !sleepCtx(ctx, delay) {
			if last.Error == "" {
				last.Error = ctx.Err().Error()
			}
			return last
		}
	}
	return last
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
