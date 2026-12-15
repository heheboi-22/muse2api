package timing

import (
	"math"
	"time"
)

// TaskUpdater is the minimal Store subset needed by TaskTiming.
type TaskUpdater interface {
	UpdateTask(tid string, kw map[string]any) map[string]any
}

// TaskTiming tracks queue, generation, and total durations matching generation_timing.py 1:1.
type TaskTiming struct {
	store        TaskUpdater
	taskID       string
	created      time.Time
	queueElapsed float64
	started      bool
}

func NewTaskTiming(st TaskUpdater, taskID string) *TaskTiming {
	return &TaskTiming{
		store:   st,
		taskID:  taskID,
		created: time.Now(),
	}
}

func round1(v float64) float64 {
	return math.Round(v*10) / 10
}

func (t *TaskTiming) Queued(seconds float64) {
	t.queueElapsed = seconds
	t.store.UpdateTask(t.taskID, map[string]any{
		"queue_elapsed": round1(seconds),
	})
}

func (t *TaskTiming) Acquired() {
	t.started = true
	t.store.UpdateTask(t.taskID, map[string]any{
		"status":     "processing",
		"started_at": float64(time.Now().UnixNano()) / 1e9,
	})
}

func (t *TaskTiming) Account(aid string, attempt int) {
	t.store.UpdateTask(t.taskID, map[string]any{
		"account": aid,
		"attempt": attempt,
	})
}

func (t *TaskTiming) Error(message string) {
	t.store.UpdateTask(t.taskID, map[string]any{
		"last_error": message,
	})
}

func (t *TaskTiming) Finish() map[string]any {
	total := time.Since(t.created).Seconds()
	elapsed := 0.0
	if t.started {
		elapsed = round1(math.Max(0, total-t.queueElapsed))
	}
	return map[string]any{
		"elapsed":       elapsed,
		"queue_elapsed": round1(t.queueElapsed),
		"total_elapsed": round1(total),
	}
}
