package webhook

import (
	"fmt"
	"net/url"
	"slices"
	"strings"

	"muse2api/internal/engine"
)

const (
	EventMessageCreated    = "message.created"
	EventApprovalRequested = "approval.requested"
	EventWebhookTest       = "webhook.test"

	DefaultPollIntervalSec = 5
	MinPollIntervalSec     = 3
	MaxPollIntervalSec     = 60
)

var DefaultEvents = []string{EventMessageCreated, EventApprovalRequested}

var validEvents = map[string]bool{
	EventMessageCreated:    true,
	EventApprovalRequested: true,
}

// Config is the per-account outbound webhook configuration stored under accounts.json["webhook"].
type Config struct {
	Enabled         bool     `json:"enabled"`
	URL             string   `json:"url"`
	Secret          string   `json:"secret,omitempty"`
	Events          []string `json:"events"`
	PollIntervalSec int      `json:"poll_interval_sec"`
}

// HasEvent reports whether the given event type is subscribed.
func (c Config) HasEvent(ev string) bool {
	if len(c.Events) == 0 {
		return validEvents[ev]
	}
	return slices.Contains(c.Events, ev)
}

// Equal reports whether two webhook configs are functionally identical.
func (c Config) Equal(other Config) bool {
	if c.Enabled != other.Enabled || c.URL != other.URL || c.Secret != other.Secret || c.PollIntervalSec != other.PollIntervalSec {
		return false
	}
	return slices.Equal(c.Events, other.Events)
}

// ToMap converts Config into a JSON-friendly map for Store.UpdateAccount.
func (c Config) ToMap() map[string]any {
	events := make([]any, 0, len(c.Events))
	for _, ev := range c.Events {
		events = append(events, ev)
	}
	return map[string]any{
		"enabled":           c.Enabled,
		"url":               c.URL,
		"secret":            c.Secret,
		"events":            events,
		"poll_interval_sec": c.PollIntervalSec,
	}
}

// ParseConfig extracts a normalized Config from an account's raw "webhook" field.
func ParseConfig(raw any) Config {
	cfg := Config{
		Events:          append([]string(nil), DefaultEvents...),
		PollIntervalSec: DefaultPollIntervalSec,
	}
	m, ok := raw.(map[string]any)
	if !ok || m == nil {
		return cfg
	}
	if b, ok := m["enabled"].(bool); ok {
		cfg.Enabled = b
	}
	if u, ok := m["url"].(string); ok {
		cfg.URL = strings.TrimSpace(u)
	}
	if s, ok := m["secret"].(string); ok {
		cfg.Secret = strings.TrimSpace(s)
	}
	switch v := m["poll_interval_sec"].(type) {
	case int:
		cfg.PollIntervalSec = v
	case int64:
		cfg.PollIntervalSec = int(v)
	case float64:
		cfg.PollIntervalSec = int(v)
	}
	cfg.PollIntervalSec = clampPollInterval(cfg.PollIntervalSec)

	var evs []string
	switch rawEv := m["events"].(type) {
	case []any:
		for _, it := range rawEv {
			if s, ok := it.(string); ok {
				s = strings.TrimSpace(s)
				if validEvents[s] && !slices.Contains(evs, s) {
					evs = append(evs, s)
				}
			}
		}
	case []string:
		for _, s := range rawEv {
			s = strings.TrimSpace(s)
			if validEvents[s] && !slices.Contains(evs, s) {
				evs = append(evs, s)
			}
		}
	}
	if len(evs) > 0 {
		cfg.Events = evs
	}
	return cfg
}

// ValidateAndNormalize validates user-supplied webhook settings, preserving existingSecret
// when cfg.Secret is empty and clearSecret is false.
func ValidateAndNormalize(cfg Config, existingSecret string, clearSecret bool) (Config, error) {
	out := Config{
		Enabled:         cfg.Enabled,
		URL:             strings.TrimSpace(cfg.URL),
		PollIntervalSec: clampPollInterval(cfg.PollIntervalSec),
	}
	if clearSecret {
		out.Secret = ""
	} else if strings.TrimSpace(cfg.Secret) != "" {
		out.Secret = strings.TrimSpace(cfg.Secret)
	} else {
		out.Secret = strings.TrimSpace(existingSecret)
	}

	if out.Enabled && out.URL == "" {
		return Config{}, fmt.Errorf("webhook url is required when enabled")
	}
	if out.URL != "" {
		u, err := url.Parse(out.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return Config{}, fmt.Errorf("webhook url must be a valid http:// or https:// URL")
		}
	}

	var evs []string
	for _, ev := range cfg.Events {
		ev = strings.TrimSpace(ev)
		if validEvents[ev] && !slices.Contains(evs, ev) {
			evs = append(evs, ev)
		}
	}
	if len(evs) == 0 {
		evs = append([]string(nil), DefaultEvents...)
	}
	out.Events = evs
	return out, nil
}

func clampPollInterval(sec int) int {
	if sec <= 0 {
		return DefaultPollIntervalSec
	}
	if sec < MinPollIntervalSec {
		return MinPollIntervalSec
	}
	if sec > MaxPollIntervalSec {
		return MaxPollIntervalSec
	}
	return sec
}

// Payload is the JSON body delivered to outbound webhook receivers (e.g. WA-Bot).
type Payload struct {
	Event        string              `json:"event"`
	AccountID    string              `json:"account_id"`
	AccountLabel string              `json:"account_label"`
	ThreadID     string              `json:"thread_id,omitempty"`
	ThreadTitle  string              `json:"thread_title,omitempty"`
	MessageID    string              `json:"message_id,omitempty"`
	Role         string              `json:"role,omitempty"`
	Content      string              `json:"content,omitempty"`
	Widgets      []engine.ChatWidget `json:"widgets,omitempty"`
	Approval     map[string]any      `json:"approval,omitempty"`
	Timestamp    int64               `json:"timestamp"`
}

// WatcherStatus reports runtime health for one account's webhook watcher.
type WatcherStatus struct {
	AccountID      string `json:"account_id"`
	AccountLabel   string `json:"account_label"`
	Enabled        bool   `json:"enabled"`
	URL            string `json:"url"`
	Running        bool   `json:"running"`
	Connected      bool   `json:"connected"`
	LastPollAt     int64  `json:"last_poll_at,omitempty"`
	LastEventAt    int64  `json:"last_event_at,omitempty"`
	LastError      string `json:"last_error,omitempty"`
	DeliveredCount int64  `json:"delivered_count"`
	FailedCount    int64  `json:"failed_count"`
}

// DeliveryResult describes a single HTTP webhook delivery attempt.
type DeliveryResult struct {
	OK         bool   `json:"ok"`
	StatusCode int    `json:"status_code"`
	LatencyMs  int64  `json:"latency_ms"`
	Response   string `json:"response,omitempty"`
	Error      string `json:"error,omitempty"`
}
