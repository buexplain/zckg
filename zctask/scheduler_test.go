package zctask

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"
)

func TestSchedulerBatchCapsAndFairness(t *testing.T) {
	q, fs, fc, _ := newTestQueueWithSeams(t, WithPollInterval(10*time.Millisecond))
	origBatch, origMax := batch, maxBatchesPerTick
	batch, maxBatchesPerTick = 2, 3
	defer func() { batch, maxBatchesPerTick = origBatch, origMax }()

	fs.promoteFn = func() (int, error) { return batch, nil } // 永远满批
	fs.reclaimFn = func() (int, error) { return 0, nil }
	fs.reserveFn = func() (*reservedTask, error) { return nil, nil }

	ctx, cancel := context.WithCancel(context.Background())
	e := newExecutor(q)
	done := make(chan struct{})
	go func() {
		q.schedule(ctx, e)
		close(done)
	}()
	waitUntil(t, func() bool { return fc.hasWaiterFromNow(10 * time.Millisecond) })
	fc.advance(10 * time.Millisecond)
	waitUntil(t, func() bool { return fs.count("promote") >= 3 })
	cancel()
	<-done

	if fs.count("promote") != 3 {
		t.Fatalf("本节拍 promote 应恰好调用 maxBatchesPerTick=3 次，实际 %d", fs.count("promote"))
	}
	if fs.count("reclaim") == 0 {
		t.Fatal("上限到达后仍应继续执行另一类脚本")
	}
	if fs.count("reserve") == 0 {
		t.Fatal("上限到达后仍应照常 reserve")
	}
}

func TestSchedulerRedisFailureKeepsRunning(t *testing.T) {
	q, fs, fc, cl := newTestQueueWithSeams(t, WithPollInterval(10*time.Millisecond))
	origBatch, origMax := batch, maxBatchesPerTick
	batch, maxBatchesPerTick = 2, 3
	defer func() { batch, maxBatchesPerTick = origBatch, origMax }()

	fs.promoteFn = func() (int, error) { return 0, errors.New("redis down") }
	ctx, cancel := context.WithCancel(context.Background())
	e := newExecutor(q)
	done := make(chan struct{})
	go func() {
		q.schedule(ctx, e)
		close(done)
	}()
	waitUntil(t, func() bool { return fc.hasWaiterFromNow(10 * time.Millisecond) })
	fc.advance(10 * time.Millisecond)
	waitUntil(t, func() bool { return fs.count("promote") >= 1 })
	waitUntil(t, func() bool { return fc.hasWaiterFromNow(10 * time.Millisecond) })
	fc.advance(10 * time.Millisecond)
	waitUntil(t, func() bool { return fs.count("promote") >= 2 })
	cancel()
	<-done
	if cl.Count(slog.LevelError) != 1 {
		t.Fatalf("持续故障应收敛为 1 条 ERROR，实际 %d\n%s", cl.Count(slog.LevelError), cl.String())
	}
	if fs.count("reserve") == 0 {
		t.Fatal("Redis 故障不应使轮询循环退出")
	}
}

func TestSchedulerContinuousReserveUntilEmpty(t *testing.T) {
	q, fs, _, _ := newTestQueueWithSeams(t, WithConcurrency(3), WithPollInterval(10*time.Millisecond))
	if err := q.Handle(&stubHandler{pattern: "p"}); err != nil {
		t.Fatal(err)
	}
	remaining := 2
	fs.reserveFn = func() (*reservedTask, error) {
		if remaining <= 0 {
			return nil, nil
		}
		remaining--
		return &reservedTask{id: TaskID("id"), pattern: "p", payload: []byte("{}"),
			attempt: 1, maxAttempts: 3, createdAt: 1, runAt: 1}, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	e := newExecutor(q)
	done := make(chan struct{})
	go func() {
		q.schedule(ctx, e)
		close(done)
	}()
	waitUntil(t, func() bool { return fs.count("reserve") >= 3 })
	cancel()
	<-done
	if fs.count("reserve") < 3 {
		t.Fatalf("有空闲槽位时应连续 reserve，实际 %d 次", fs.count("reserve"))
	}
	q.life.markStoppedForConfirm()
	q.life.waitConfirm()
}
