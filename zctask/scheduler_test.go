package zctask

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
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

type flakyPromoteScripts struct {
	scriptRunner
	failures atomic.Int32
}

func (s *flakyPromoteScripts) promote(ctx context.Context) (int, error) {
	if s.failures.Add(-1) >= 0 {
		return 0, errors.New("injected promote failure")
	}
	return s.scriptRunner.promote(ctx)
}

// TestSchedulerRedisFailureRecoveryIntegration 验证真实 Redis 链路故障持续时日志收敛，恢复后只输出一条 Info。
func TestSchedulerRedisFailureRecoveryIntegration(t *testing.T) {
	client := newTestRedis(t)
	q := newTestQueue(t, client, WithPollInterval(5*time.Millisecond))
	flaky := &flakyPromoteScripts{scriptRunner: q.scripts}
	flaky.failures.Store(3)
	q.scripts = flaky
	cl := &captureLogger{}
	q.logger = slog.New(cl.Handler())
	if err := q.Handle(&stubHandler{pattern: "p"}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- q.Run(ctx) }()
	waitUntil(t, func() bool { return cl.Count(slog.LevelInfo) == 1 })
	if cl.Count(slog.LevelError) != 1 {
		t.Fatalf("持续故障应只记录一次 ERROR\n%s", cl.String())
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run 未退出")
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

// TestRunBatchesMetrics 验证 promote/reclaim 的批次条数、结果与关联故障计数。
func TestRunBatchesMetrics(t *testing.T) {
	q, fs, _, _ := newTestQueueWithSeams(t)
	m := newFakeMetrics()
	q.metrics = m
	ctx := context.Background()

	fs.promoteFn = func() (int, error) { return 3, nil }
	q.runBatches(ctx, "promote", EventPromote, func() (int, error) { return q.scripts.promote(ctx) })
	fs.promoteFn = func() (int, error) { return 0, errors.New("redis down") }
	q.runBatches(ctx, "promote", EventPromote, func() (int, error) { return q.scripts.promote(ctx) })
	fs.reclaimFn = func() (int, error) { return 2, nil }
	q.runBatches(ctx, "reclaim", EventReclaim, func() (int, error) {
		return q.scripts.reclaim(ctx, 1000, 1000, 1000, "test")
	})

	evs := m.list()
	if len(evs) != 4 {
		t.Fatalf("应发出 3 条批次事件 + 1 条存储故障，实际 %d: %+v", len(evs), evs)
	}
	find := func(name, outcome string) (Event, bool) {
		for _, e := range evs {
			if e.Name == name && e.Labels[LabelOutcome] == outcome {
				return e, true
			}
		}
		return Event{}, false
	}
	if e, ok := find(EventPromote, OutcomeOK); !ok || e.Count != 3 {
		t.Fatalf("promote 成功事件不符: %+v", e)
	}
	if e, ok := find(EventPromote, OutcomeError); !ok || e.Count != 0 {
		t.Fatalf("promote 失败事件不符: %+v", e)
	}
	if e, ok := find(EventReclaim, OutcomeOK); !ok || e.Count != 2 {
		t.Fatalf("reclaim 成功事件不符: %+v", e)
	}
	if e, ok := m.find(EventStorageFailure); !ok || e.Labels[LabelStage] != "promote" {
		t.Fatalf("关联存储故障事件不符: %+v", e)
	}
}

// TestReserveMetrics 验证 reserve 的 empty/error/hit 三种 outcome 与关联故障计数。
// schedule 在 empty/error 后即退出本轮，故三种 outcome 各自独立驱动，避免依赖节拍推进。
func TestReserveMetrics(t *testing.T) {
	for _, tc := range []struct {
		name       string
		reserveFn  func() (*reservedTask, error)
		wantEvents []string
		wantFail   int
	}{
		{
			name:       "empty",
			reserveFn:  func() (*reservedTask, error) { return nil, nil },
			wantEvents: []string{OutcomeEmpty},
		},
		{
			name:       "error",
			reserveFn:  func() (*reservedTask, error) { return nil, errors.New("redis down") },
			wantEvents: []string{OutcomeError},
			wantFail:   1,
		},
		{
			name: "hit then empty",
			reserveFn: func() func() (*reservedTask, error) {
				calls := 0
				return func() (*reservedTask, error) {
					calls++
					if calls == 1 {
						return &reservedTask{id: "id-1", pattern: "p", payload: []byte("{}"),
							attempt: 1, maxAttempts: 3, createdAt: 1, runAt: 1}, nil
					}
					return nil, nil
				}
			}(),
			wantEvents: []string{OutcomeHit, OutcomeEmpty},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q, fs, _, _ := newTestQueueWithSeams(t, WithPollInterval(time.Hour))
			if err := q.Handle(&stubHandler{pattern: "p"}); err != nil {
				t.Fatal(err)
			}
			m := newFakeMetrics()
			q.metrics = m
			fs.reserveFn = tc.reserveFn
			ctx, cancel := context.WithCancel(context.Background())
			e := newExecutor(q)
			done := make(chan struct{})
			go func() {
				q.schedule(ctx, e)
				close(done)
			}()
			waitUntil(t, func() bool { return m.count(EventReserve) >= len(tc.wantEvents) })
			cancel()
			<-done
			q.life.markStoppedForConfirm()
			q.life.waitConfirm()

			var outcomes []string
			for _, e := range m.list() {
				if e.Name == EventReserve {
					outcomes = append(outcomes, e.Labels[LabelOutcome])
				}
			}
			// hit 后 handler 释放槽位会再次唤醒轮询，因此只锁死前缀序列（后续均为 empty）。
			if len(outcomes) < len(tc.wantEvents) {
				t.Fatalf("reserve outcome 数量不足: %v，期望前缀 %v", outcomes, tc.wantEvents)
			}
			for i, want := range tc.wantEvents {
				if outcomes[i] != want {
					t.Fatalf("reserve outcome 前缀不符: %v，期望 %v", outcomes, tc.wantEvents)
				}
			}
			for i := len(tc.wantEvents); i < len(outcomes); i++ {
				if outcomes[i] != OutcomeEmpty {
					t.Fatalf("后续 reserve 应为空，实际 %v", outcomes)
				}
			}
			if got := m.count(EventStorageFailure); got != tc.wantFail {
				t.Fatalf("关联存储故障事件应为 %d，实际 %d", tc.wantFail, got)
			}
		})
	}
}

// TestReserveStageRecovery 锁死 reserve 阶段的收敛状态可恢复：
// 失败后成功必须清除 active 标记，再次失败必须重新记 ERROR。
// 只在失败路径调 reportRedis 会让标记永久驻留，该阶段后续故障被永久静默。
// 不注入 Metrics，避免节拍到期时 collectDepth 访问真实 Redis 干扰断言。
func TestReserveStageRecovery(t *testing.T) {
	q, fs, fc, cl := newTestQueueWithSeams(t, WithPollInterval(10*time.Millisecond))
	boom := errors.New("redis down")
	var calls atomic.Int32
	fs.reserveFn = func() (*reservedTask, error) {
		switch calls.Add(1) {
		case 1, 3:
			return nil, boom
		default:
			return nil, nil // empty：reserve 成功路径
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	e := newExecutor(q)
	done := make(chan struct{})
	go func() {
		q.schedule(ctx, e)
		close(done)
	}()

	// 第一次 reserve 失败：记 ERROR 并置收敛标记，随后进入等待。
	waitUntil(t, func() bool { return fs.count("reserve") >= 1 })
	waitUntil(t, func() bool { return fc.hasWaiterFromNow(10 * time.Millisecond) })
	fc.advance(10 * time.Millisecond)

	// 第二次 reserve 成功（empty）：必须过 reportRedis(nil) 清除标记并记恢复 INFO。
	waitUntil(t, func() bool { return fs.count("reserve") >= 2 })
	waitUntil(t, func() bool { return fc.hasWaiterFromNow(10 * time.Millisecond) })
	fc.advance(10 * time.Millisecond)

	// 第三次 reserve 再次失败：必须重新记 ERROR（回归锁死：修复前此处为 0）。
	waitUntil(t, func() bool { return fs.count("reserve") >= 3 })
	cancel()
	<-done

	if got := cl.Count(slog.LevelError); got != 2 {
		t.Fatalf("两次失败应各记 1 条 ERROR，实际 %d\n%s", got, cl.String())
	}
	if got := cl.Count(slog.LevelInfo); got != 1 {
		t.Fatalf("恢复应记 1 条 INFO，实际 %d\n%s", got, cl.String())
	}
	if !q.failures.active["reserve"] {
		t.Fatal("末次失败后应重新置 reserve 收敛标记")
	}
}

// TestReserveRealRedisErrorMetrics 锁死真实 Redis 故障经 reserve wrapper 透传后，
// scheduler 会发 EventReserve(error) 与 EventStorageFailure(stage=reserve)。
// 修复前 wrapper 吞错，本用例等不到任何事件；无 Redis 时按门控 Skip。
func TestReserveRealRedisErrorMetrics(t *testing.T) {
	client := newTestRedis(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	q := newTestQueue(t, client, WithPollInterval(time.Hour))
	// 让 reserve 读 KEYS[5] 时命中 WRONGTYPE；promote/reclaim 在空队列下不碰 KEYS[5]。
	if err := client.Set(ctx, q.keys.tasks, "not-a-hash", 0).Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.RPush(ctx, q.keys.ready, "ghost-id").Err(); err != nil {
		t.Fatal(err)
	}
	m := newFakeMetrics()
	q.metrics = m
	done := make(chan struct{})
	go func() {
		q.schedule(ctx, newExecutor(q))
		close(done)
	}()
	waitUntil(t, func() bool {
		for _, ev := range m.list() {
			if ev.Name == EventReserve && ev.Labels[LabelOutcome] == OutcomeError {
				return true
			}
		}
		return false
	})
	cancel()
	<-done
	q.life.markStoppedForConfirm()
	q.life.waitConfirm()

	var gotReserveError, gotStorageFailure bool
	for _, ev := range m.list() {
		if ev.Name == EventReserve && ev.Labels[LabelOutcome] == OutcomeError {
			gotReserveError = true
		}
		if ev.Name == EventStorageFailure && ev.Labels[LabelStage] == "reserve" {
			gotStorageFailure = true
		}
	}
	if !gotReserveError {
		t.Fatal("真实 Redis 故障下应记 EventReserve(error)")
	}
	if !gotStorageFailure {
		t.Fatal("真实 Redis 故障下应发 EventStorageFailure(stage=reserve)")
	}
}
