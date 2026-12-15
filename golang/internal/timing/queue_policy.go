package timing

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
)

// DefaultQueueTimeout is the default queue timeout in seconds (3600), matching generation_timing.py.
const DefaultQueueTimeout = 3600

// QueueSettings mirrors generation_timing.py QueueSettings (extra="forbid", 0 <= queue_timeout <= 86400).
type QueueSettings struct {
	QueueTimeout int `json:"queue_timeout"`
}

// ParseQueueSettings strictly parses JSON rejecting unknown fields, explicit null, and out-of-range values.
func ParseQueueSettings(raw []byte) (QueueSettings, error) {
	var rawMap map[string]json.RawMessage
	decMap := json.NewDecoder(bytes.NewReader(raw))
	if err := decMap.Decode(&rawMap); err != nil {
		return QueueSettings{}, err
	}
	if err := decMap.Decode(&struct{}{}); err != io.EOF {
		return QueueSettings{}, errors.New("unexpected trailing JSON content")
	}
	if rawMap == nil {
		return QueueSettings{}, errors.New("queue settings must be a JSON object")
	}
	for k := range rawMap {
		if k != "queue_timeout" {
			return QueueSettings{}, fmt.Errorf("unknown field %q", k)
		}
	}
	if qtRaw, ok := rawMap["queue_timeout"]; ok && bytes.Equal(bytes.TrimSpace(qtRaw), []byte("null")) {
		return QueueSettings{}, errors.New("queue_timeout cannot be null")
	}

	s := QueueSettings{QueueTimeout: DefaultQueueTimeout}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return QueueSettings{}, err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return QueueSettings{}, errors.New("unexpected trailing JSON content")
	}
	if s.QueueTimeout < 0 || s.QueueTimeout > 86400 {
		return QueueSettings{}, fmt.Errorf("queue_timeout must be between 0 and 86400")
	}
	return s, nil
}

// QueuePolicy persists generation-queue.json atomically with fsync.
type QueuePolicy struct {
	mu    sync.RWMutex
	path  string
	value QueueSettings
}

func NewQueuePolicy(path string) *QueuePolicy {
	qp := &QueuePolicy{
		path:  path,
		value: QueueSettings{QueueTimeout: 3600},
	}
	if raw, err := os.ReadFile(path); err == nil {
		if parsed, err := ParseQueueSettings(raw); err == nil {
			qp.value = parsed
		}
	}
	return qp
}

func (p *QueuePolicy) Settings() QueueSettings {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.value
}

func (p *QueuePolicy) Save(val QueueSettings) error {
	if val.QueueTimeout < 0 || val.QueueTimeout > 86400 {
		return fmt.Errorf("queue_timeout must be between 0 and 86400")
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	dir := filepath.Dir(p.path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	raw, err := json.Marshal(val)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".queue-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, p.path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	p.value = val
	return nil
}
