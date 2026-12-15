package timing

import (
	"path/filepath"
	"testing"
)

type fakeUpdater struct {
	updates []map[string]any
}

func (f *fakeUpdater) UpdateTask(_ string, kw map[string]any) map[string]any {
	f.updates = append(f.updates, kw)
	return kw
}

func TestQueuePolicyAndValidation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "generation-queue.json")
	qp := NewQueuePolicy(path)
	if qp.Settings().QueueTimeout != 3600 {
		t.Fatalf("expected default 3600, got %d", qp.Settings().QueueTimeout)
	}
	if err := qp.Save(QueueSettings{QueueTimeout: 120}); err != nil {
		t.Fatalf("Save failed: %v", err)
	}
	qp2 := NewQueuePolicy(path)
	if qp2.Settings().QueueTimeout != 120 {
		t.Fatalf("expected reloaded 120, got %d", qp2.Settings().QueueTimeout)
	}

	// Reject unknown fields (including case-variant keys) and out-of-range
	if _, err := ParseQueueSettings([]byte(`{"queue_timeout":10,"extra":1}`)); err == nil {
		t.Fatalf("expected unknown field rejected")
	}
	if _, err := ParseQueueSettings([]byte(`{"QUEUE_TIMEOUT":10}`)); err == nil {
		t.Fatalf("expected uppercase QUEUE_TIMEOUT rejected")
	}
	if _, err := ParseQueueSettings([]byte(`{"Queue_Timeout":10}`)); err == nil {
		t.Fatalf("expected mixed-case Queue_Timeout rejected")
	}
	if _, err := ParseQueueSettings([]byte(`{"queue_timeout":99999}`)); err == nil {
		t.Fatalf("expected >86400 rejected")
	}
	if _, err := ParseQueueSettings([]byte(`{"queue_timeout":-1}`)); err == nil {
		t.Fatalf("expected <0 rejected")
	}
	if _, err := ParseQueueSettings([]byte(`{"queue_timeout":null}`)); err == nil {
		t.Fatalf("expected explicit null queue_timeout rejected")
	}
	if _, err := ParseQueueSettings([]byte(`null`)); err == nil {
		t.Fatalf("expected top-level null rejected")
	}
	gotDefault, err := ParseQueueSettings([]byte(`{}`))
	if err != nil || gotDefault.QueueTimeout != DefaultQueueTimeout {
		t.Fatalf("expected {} to default to %d, got %+v err=%v", DefaultQueueTimeout, gotDefault, err)
	}
}

func TestTaskTiming(t *testing.T) {
	fu := &fakeUpdater{}
	tt := NewTaskTiming(fu, "task_1")
	tt.Queued(1.26)
	tt.Acquired()
	tt.Account("acc1", 1)
	tt.Error("err1")
	fin := tt.Finish()
	if fin["queue_elapsed"] != 1.3 {
		t.Fatalf("expected queue_elapsed 1.3, got %v", fin["queue_elapsed"])
	}
	if len(fu.updates) != 4 {
		t.Fatalf("expected 4 updates, got %d", len(fu.updates))
	}
}
