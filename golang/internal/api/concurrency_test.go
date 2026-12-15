package api

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"muse2api/internal/config"
	"muse2api/internal/engine"
	"muse2api/internal/store"
	"muse2api/internal/timing"
)

func newTestRunner(t *testing.T, maxConc int) (*Runner, *store.Store) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("MUSE2API_HOME", dir)
	cfg := config.Load()
	cfg.MaxConcurrency = maxConc
	st := store.New(cfg)
	qp := timing.NewQueuePolicy(filepath.Join(dir, "generation-queue.json"))
	r := NewRunner(cfg, st, nil, qp)
	r.TestRenewFn = func(ctx context.Context, accID string, wakeVM, force bool) (map[string]any, error) {
		return st.GetAccount(accID), nil
	}
	return r, st
}

func TestAccountPoolConcurrentNoDoubleBook(t *testing.T) {
	r, st := newTestRunner(t, 4)
	a1 := st.AddAccount(map[string]string{"hatch_sess": "s1"}, "acc1", nil)
	a2 := st.AddAccount(map[string]string{"hatch_sess": "s2"}, "acc2", nil)
	_ = a1
	_ = a2

	var mu sync.Mutex
	inUse := map[string]bool{}
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			acc, err := r.Pool.Acquire(context.Background(), AcquireOptions{
				Rotate:    true,
				Timeout:   5 * time.Second,
				RecordUse: true,
			})
			if err != nil {
				t.Errorf("acquire failed: %v", err)
				return
			}
			id := acc["id"].(string)
			mu.Lock()
			if inUse[id] {
				t.Errorf("double-booked account %s", id)
			}
			inUse[id] = true
			mu.Unlock()

			time.Sleep(25 * time.Millisecond)

			mu.Lock()
			delete(inUse, id)
			mu.Unlock()
			r.Pool.Release(id)
		}()
	}
	wg.Wait()
	if r.Pool.IdleAccountCount() != 2 {
		t.Fatalf("expected 2 idle accounts after release, got %d", r.Pool.IdleAccountCount())
	}
}

func TestThreadAccountCacheLRU(t *testing.T) {
	c := NewThreadAccountCache(2)
	c.Remember("t1", "a1")
	c.Remember("t2", "a2")
	c.Remember("t1", "a1b") // refresh t1
	c.Remember("t3", "a3")  // evicts t2
	if c.Get("t2") != "" {
		t.Fatalf("expected t2 evicted, got %q", c.Get("t2"))
	}
	if c.Get("t1") != "a1b" || c.Get("t3") != "a3" {
		t.Fatalf("unexpected cache contents: t1=%q t3=%q", c.Get("t1"), c.Get("t3"))
	}
}

func TestVideoHedgeWinnerCancelsLoser(t *testing.T) {
	r, st := newTestRunner(t, 2)
	st.AddAccount(map[string]string{"hatch_sess": "s1"}, "acc1", nil)
	st.AddAccount(map[string]string{"hatch_sess": "s2"}, "acc2", nil)

	r.VideoHedge = true
	r.Overload.NoteOverload()

	var started atomic.Int32
	var loserCancelled atomic.Bool
	r.TestGenerateFn = func(ctx context.Context, acc map[string]any, req GenerationRequest, remaining time.Duration) (*engine.GenerateResult, error) {
		n := started.Add(1)
		if n == 1 {
			time.Sleep(20 * time.Millisecond)
			return &engine.GenerateResult{Filename: "win.mp4", Kind: "video", Size: 100}, nil
		}
		select {
		case <-ctx.Done():
			loserCancelled.Store(true)
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
			return &engine.GenerateResult{Filename: "slow.mp4", Kind: "video", Size: 100}, nil
		}
	}

	res, accID, err := r.RunGeneration(context.Background(), GenerationRequest{
		Prompt:  "test video",
		Kind:    "video",
		Timeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("hedged generation failed: %v", err)
	}
	if res.Filename != "win.mp4" || accID == "" {
		t.Fatalf("unexpected winner: res=%+v accID=%q", res, accID)
	}
	// Give loser goroutine a brief moment to observe cancellation and release slot.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if loserCancelled.Load() && r.GenLock.ActiveCount() == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !loserCancelled.Load() {
		t.Fatalf("expected losing hedge branch to be cancelled")
	}
	if r.GenLock.ActiveCount() != 0 {
		t.Fatalf("expected all concurrency slots released, active=%d", r.GenLock.ActiveCount())
	}
}

func TestBusyRetryBudgetAndOverloadSeed(t *testing.T) {
	r, st := newTestRunner(t, 1)
	st.AddAccount(map[string]string{"hatch_sess": "s1"}, "acc1", nil)
	r.BusyRetries = 2
	r.BusyRetryDelay = 10 * time.Millisecond
	r.BusyRetryMinRemaining = 100 * time.Millisecond

	var attempts atomic.Int32
	r.TestGenerateFn = func(ctx context.Context, acc map[string]any, req GenerationRequest, remaining time.Duration) (*engine.GenerateResult, error) {
		n := attempts.Add(1)
		if n <= 2 {
			return nil, &engine.MuseServiceBusyError{Msg: "媒体服务暂时不可用"}
		}
		return &engine.GenerateResult{Filename: "ok.png", Kind: "image", Size: 50}, nil
	}

	res, _, err := r.RunGeneration(context.Background(), GenerationRequest{
		Prompt:  "cat",
		Kind:    "image",
		Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("expected retry to succeed, got %v", err)
	}
	if res.Filename != "ok.png" || attempts.Load() != 3 {
		t.Fatalf("unexpected result=%+v attempts=%d", res, attempts.Load())
	}
	if !r.Overload.OverloadRecent() {
		t.Fatalf("expected overload tracker to record busy error")
	}

	// Verify SeedFromTasks
	ot := NewOverloadTracker(20 * time.Minute)
	now := float64(time.Now().Unix())
	seeded := ot.SeedFromTasks([]map[string]any{
		{"error": "媒体服务暂时不可用", "updated_at": now - 60},
	}, now)
	if !seeded || !ot.OverloadRecent() {
		t.Fatalf("expected overload to be seeded from recent task")
	}

	// Refusal error must not retry
	var refAttempts atomic.Int32
	r.TestGenerateFn = func(ctx context.Context, acc map[string]any, req GenerationRequest, remaining time.Duration) (*engine.GenerateResult, error) {
		refAttempts.Add(1)
		return nil, &engine.MuseModelRefusalError{Msg: "模型拒绝生成"}
	}
	_, _, err = r.RunGeneration(context.Background(), GenerationRequest{
		Prompt:  "refused",
		Kind:    "image",
		Timeout: 5 * time.Second,
	})
	var refErr *engine.MuseModelRefusalError
	if !errors.As(err, &refErr) || refAttempts.Load() != 1 {
		t.Fatalf("expected immediate refusal without retry, err=%v attempts=%d", err, refAttempts.Load())
	}
}

func TestRecordGenerationFailureParity(t *testing.T) {
	r, st := newTestRunner(t, 1)
	acc := st.AddAccount(map[string]string{"hatch_sess": "s1"}, "acc1", nil)
	accID, _ := acc["id"].(string)

	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "RefImageSafetyError", err: &engine.RefImageSafetyError{Msg: "参考图片触发安全限制"}},
		{name: "MuseSessionUnavailable", err: &engine.MuseSessionUnavailable{Msg: "会话不可用"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sess *engine.WorkerSession
			outErr := r.recordGenerationFailure(context.Background(), accID, sess, &sess, tc.err)
			if outErr != tc.err {
				t.Fatalf("expected original error returned without wrapping, got %T (%v)", outErr, outErr)
			}
			updated := st.GetAccount(accID)
			if okVal, _ := updated["ok"].(bool); !okVal {
				t.Fatalf("expected account ok=true for %s, got %#v", tc.name, updated["ok"])
			}
			if note, _ := updated["note"].(string); !strings.HasPrefix(note, "任务异常: ") {
				t.Fatalf("expected note prefixed with 任务异常: , got %q", note)
			}
		})
	}
}

func TestRetryLeaseCancellationNotMaskedByLastErr(t *testing.T) {
	r, st := newTestRunner(t, 2)
	a1 := st.AddAccount(map[string]string{"hatch_sess": "s1"}, "acc1", nil)
	a2 := st.AddAccount(map[string]string{"hatch_sess": "s2"}, "acc2", nil)
	a1ID, _ := a1["id"].(string)
	a2ID, _ := a2["id"].(string)
	r.BusyRetries = 1
	r.BusyRetryDelay = 10 * time.Millisecond
	r.BusyRetryMinRemaining = 50 * time.Millisecond

	// Hold a2 busy in the pool while our branch leases a1, fails with a retryable error,
	// and then blocks waiting to lease an account for retry.
	held, err := r.Pool.Acquire(context.Background(), AcquireOptions{PreferredID: a2ID, Timeout: time.Second})
	if err != nil || held["id"] != a2ID {
		t.Fatalf("failed to pre-lease a2: acc=%v err=%v", held, err)
	}
	defer r.Pool.Release(a2ID)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	r.TestGenerateFn = func(gctx context.Context, acc map[string]any, req GenerationRequest, remaining time.Duration) (*engine.GenerateResult, error) {
		// Disable a1 so that after attempt 0 releases a1, the retry lease cannot re-pick a1
		// and must block waiting for the still-enabled, pre-leased a2 until ctx is cancelled.
		st.UpdateAccount(a1ID, map[string]any{"enabled": false})
		go func() {
			time.Sleep(30 * time.Millisecond)
			cancel()
		}()
		return nil, &engine.MuseServiceBusyError{Msg: "媒体服务暂时不可用"}
	}

	r.VideoHedge = false
	_, _, err = r.RunGeneration(ctx, GenerationRequest{
		Prompt:  "video hedge loser",
		Kind:    "video",
		Timeout: 5 * time.Second,
	})
	var cErr *MuseCancelledError
	if !errors.As(err, &cErr) {
		t.Fatalf("expected MuseCancelledError when ctx cancelled during retry lease, got %T (%v)", err, err)
	}
}
