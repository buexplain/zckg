package zctask

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"
)

func TestRenewTimeoutForAndLeaseBudget(t *testing.T) {
	if got := renewTimeoutFor(30 * time.Second); got != 5*time.Second {
		t.Fatalf("min(5s, lease/6) 应为 5s，实际 %v", got)
	}
	if got := renewTimeoutFor(MinLease); got != 50*time.Millisecond {
		t.Fatalf("300ms/6=50ms，实际 %v", got)
	}
	if got := leaseBudget(30 * time.Second); got != 25*time.Second {
		t.Fatalf("leaseBudget(30s) 应为 25s，实际 %v", got)
	}
	if got := leaseBudget(MinLease); got != 250*time.Millisecond {
		t.Fatalf("leaseBudget(300ms) 应为 250ms，实际 %v", got)
	}
}

func TestWatchdogFirstSafeUntilUsesReserveTime(t *testing.T) {
	q, fs, fc, _ := newTestQueueWithSeams(t, WithLease(MinLease))
	fs.renewFn = func() (bool, error) { return true, nil }
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	wd := q.newWatchdog(&reservedTask{id: "id-1", pattern: "p", attempt: 1, maxAttempts: 3}, "tok-1", cancel, fc.now())
	if !wd.start.Equal(fc.now()) {
		t.Fatal("首次 safeUntil 应以 reserve 发令时刻为起点")
	}
	e := newExecutor(q)
	e.leases.start(wd)
	waitUntil(t, func() bool { return fc.hasWaiterFromNow(MinLease / 3) })
	fc.advance(MinLease / 3) // 100ms < safeUntil(250ms)：应正常续期而非立刻判失租约
	waitUntil(t, func() bool { return fs.count("renew") == 1 })
	if ctx.Err() != nil {
		t.Fatal("首次节拍不应误判失租约")
	}
	wd.stop()
	e.leases.wait()
}

func TestWatchdogLostAtSafeUntil(t *testing.T) {
	q, fs, fc, cl := newTestQueueWithSeams(t, WithLease(MinLease))
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	wd := q.newWatchdog(&reservedTask{id: "id-safe", pattern: "p", attempt: 1, maxAttempts: 3}, "tok-safe", cancel, fc.now())
	e := newExecutor(q)
	e.leases.start(wd)
	waitUntil(t, func() bool { return fc.hasWaiterFromNow(MinLease / 3) })
	// 一次跨过 safeUntil：即使定时器刚到，也必须先判失租约，不能继续续期。
	fc.advance(leaseBudget(MinLease))
	select {
	case <-ctx.Done():
		if !errors.Is(context.Cause(ctx), ErrLeaseLost) {
			t.Fatalf("safeUntil 到点取消原因应为 ErrLeaseLost，实际 %v", context.Cause(ctx))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("safeUntil 到点应判失租约")
	}
	e.leases.wait()
	if fs.count("renew") != 0 {
		t.Fatal("safeUntil 到点后不应再发起续期")
	}
	if !cl.Contains("租约安全截止时间已到") {
		t.Fatalf("失租约日志缺少原因\n%s", cl.String())
	}
}

func TestWatchdogLostOnRenewZero(t *testing.T) {
	q, fs, fc, cl := newTestQueueWithSeams(t, WithLease(MinLease))
	fs.renewFn = func() (bool, error) { return false, nil }
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	wd := q.newWatchdog(&reservedTask{id: "id-1", pattern: "p", attempt: 1, maxAttempts: 3}, "tok-1", cancel, fc.now())
	e := newExecutor(q)
	e.leases.start(wd)
	waitUntil(t, func() bool { return fc.hasWaiterFromNow(MinLease / 3) })
	fc.advance(MinLease / 3)
	select {
	case <-ctx.Done():
		if !errors.Is(context.Cause(ctx), ErrLeaseLost) {
			t.Fatalf("取消原因应为 ErrLeaseLost，实际 %v", context.Cause(ctx))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("renew 返回 0 应立即判失租约")
	}
	e.leases.wait()
	if cl.Count(slog.LevelError) == 0 {
		t.Fatal("失租约判定应记一条 ERROR")
	}
}

func TestWatchdogEndedSilencesRenewZero(t *testing.T) {
	q, fs, fc, _ := newTestQueueWithSeams(t, WithLease(MinLease))
	var wd *watchdog
	fs.renewFn = func() (bool, error) {
		wd.stop() // 模拟 renew 在飞时 handler 返回并置「任务已结束」
		return false, nil
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	wd = q.newWatchdog(&reservedTask{id: "id-1", pattern: "p", attempt: 1, maxAttempts: 3}, "tok-1", cancel, fc.now())
	e := newExecutor(q)
	e.leases.start(wd)
	waitUntil(t, func() bool { return fc.hasWaiterFromNow(MinLease / 3) })
	fc.advance(MinLease / 3)
	e.leases.wait()
	if ctx.Err() != nil {
		t.Fatalf("任务已结束后的 renew=0 应静默退出，实际取消原因 %v", context.Cause(ctx))
	}
}

func TestWatchdogConsecutiveFailures(t *testing.T) {
	q, fs, fc, _ := newTestQueueWithSeams(t, WithLease(MinLease))
	fs.renewFn = func() (bool, error) { return false, errors.New("redis timeout") }
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	wd := q.newWatchdog(&reservedTask{id: "id-1", pattern: "p", attempt: 1, maxAttempts: 3}, "tok-1", cancel, fc.now())
	e := newExecutor(q)
	e.leases.start(wd)
	waitUntil(t, func() bool { return fc.hasWaiterFromNow(MinLease / 3) })
	fc.advance(MinLease / 3)
	waitUntil(t, func() bool { return fs.count("renew") == 1 })
	waitUntil(t, func() bool { return fc.hasWaiterFromNow(MinLease / 3) })
	fc.advance(MinLease / 3)
	select {
	case <-ctx.Done():
		if !errors.Is(context.Cause(ctx), ErrLeaseLost) {
			t.Fatalf("取消原因应为 ErrLeaseLost，实际 %v", context.Cause(ctx))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("连续 renewMaxFailures 次错误应判失租约")
	}
	e.leases.wait()
}

// TestWatchdogMetrics 验证续期成功/过期与失租约事件及其 pattern label。
func TestWatchdogMetrics(t *testing.T) {
	q, fs, fc, _ := newTestQueueWithSeams(t, WithLease(MinLease))
	m := newFakeMetrics()
	q.metrics = m
	calls := 0
	fs.renewFn = func() (bool, error) {
		calls++
		return calls == 1, nil
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	wd := q.newWatchdog(&reservedTask{id: "id-1", pattern: "p:m", attempt: 1, maxAttempts: 3}, "tok-1", cancel, fc.now())
	e := newExecutor(q)
	e.leases.start(wd)
	waitUntil(t, func() bool { return fc.hasWaiterFromNow(MinLease / 3) })
	fc.advance(MinLease / 3)
	waitUntil(t, func() bool { return fs.count("renew") == 1 })
	waitUntil(t, func() bool { return fc.hasWaiterFromNow(MinLease / 3) })
	fc.advance(MinLease / 3)
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("renew 返回 0 应判失租约")
	}
	e.leases.wait()

	evs := m.list()
	if len(evs) != 3 {
		t.Fatalf("应发出 2 条 renew + 1 条失租约事件，实际 %d: %+v", len(evs), evs)
	}
	if evs[0].Name != EventRenew || evs[0].Labels[LabelOutcome] != OutcomeOK ||
		evs[1].Name != EventRenew || evs[1].Labels[LabelOutcome] != OutcomeExpired {
		t.Fatalf("renew outcome 顺序不符: %+v", evs[:2])
	}
	if evs[2].Name != EventLeaseLost || evs[2].Labels[LabelPattern] != "p:m" ||
		evs[2].Labels[LabelQueue] != q.keyPrefix {
		t.Fatalf("失租约事件不符: %+v", evs[2])
	}
}

// TestWatchdogRenewErrorMetrics 验证续期命令失败同时计入 EventRenew 与 EventStorageFailure。
func TestWatchdogRenewErrorMetrics(t *testing.T) {
	q, fs, fc, _ := newTestQueueWithSeams(t, WithLease(MinLease))
	m := newFakeMetrics()
	q.metrics = m
	fs.renewFn = func() (bool, error) { return false, errors.New("redis timeout") }
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	wd := q.newWatchdog(&reservedTask{id: "id-1", pattern: "p:e", attempt: 1, maxAttempts: 3}, "tok-1", cancel, fc.now())
	e := newExecutor(q)
	e.leases.start(wd)
	waitUntil(t, func() bool { return fc.hasWaiterFromNow(MinLease / 3) })
	fc.advance(MinLease / 3)
	waitUntil(t, func() bool { return fs.count("renew") == 1 })
	waitUntil(t, func() bool { return fc.hasWaiterFromNow(MinLease / 3) })
	fc.advance(MinLease / 3)
	e.leases.wait()
	if !errors.Is(context.Cause(ctx), ErrLeaseLost) {
		t.Fatalf("连续失败应判失租约，实际取消原因 %v", context.Cause(ctx))
	}

	if got := m.count(EventRenew); got != 2 {
		t.Fatalf("应有 2 条 renew error 事件，实际 %d", got)
	}
	if got := m.count(EventStorageFailure); got != 2 {
		t.Fatalf("应有 2 条存储故障事件，实际 %d", got)
	}
	if ev, ok := m.find(EventRenew); !ok || ev.Labels[LabelOutcome] != OutcomeError {
		t.Fatalf("renew 失败 outcome 不符: %+v", ev)
	}
}

// TestLeaseSetReleasesFinishedWatchdogs 锁死：任务结束即把看门狗移出在途集合，
// 避免长跑消费者进程内 leaseSet 无界增长，也让停机 cancelAll 只作用于真正的在途任务。
func TestLeaseSetReleasesFinishedWatchdogs(t *testing.T) {
	q, _, _, _ := newTestQueueWithSeams(t, WithLease(MinLease))
	if err := q.Handle(&stubHandler{pattern: "p"}); err != nil {
		t.Fatal(err)
	}
	e := newExecutor(q)
	for i := 0; i < 3; i++ {
		if !e.tryAcquireSlot() {
			t.Fatal("应取得槽位")
		}
		e.start(&reservedTask{id: TaskID("id"), pattern: "p", payload: []byte("{}"),
			attempt: 1, maxAttempts: 3, createdAt: 1, runAt: 1}, "tok", time.Now())
	}
	<-e.handlersDone()
	q.life.markStoppedForConfirm()
	q.life.waitConfirm()

	e.leases.mu.Lock()
	n := len(e.leases.m)
	e.leases.mu.Unlock()
	if n != 0 {
		t.Fatalf("任务结束后看门狗应移出在途集合，实际残留 %d", n)
	}
	e.leases.wait()
}

// TestWatchdogExitClearsRenewStage 锁死：看门狗退出时若最近一次续期上报为失败，
// 必须静默清除 renew 阶段收敛标记（不记恢复 INFO，故障并未恢复而是阶段流量随任务终止）。
// 否则队列空闲后标记滞留，后续任务的首次续期失败不再记 ERROR
// （EventStorageFailure 逐次计数不受收敛影响，本缺陷只影响日志）。
func TestWatchdogExitClearsRenewStage(t *testing.T) {
	q, fs, fc, cl := newTestQueueWithSeams(t, WithLease(MinLease))
	fs.renewFn = func() (bool, error) { return false, errors.New("redis timeout") }
	renewStageActive := func() bool {
		q.failures.mu.Lock()
		defer q.failures.mu.Unlock()
		return q.failures.active["renew"]
	}

	// 第一只看门狗：两轮失败后判失租约退出。
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	wd := q.newWatchdog(&reservedTask{id: "id-1", pattern: "p", attempt: 1, maxAttempts: 3}, "tok-1", cancel, fc.now())
	e := newExecutor(q)
	e.leases.start(wd)
	waitUntil(t, func() bool { return fc.hasWaiterFromNow(MinLease / 3) })
	fc.advance(MinLease / 3)
	waitUntil(t, func() bool { return fs.count("renew") == 1 })
	waitUntil(t, func() bool { return fc.hasWaiterFromNow(MinLease / 3) })
	fc.advance(MinLease / 3)
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("连续失败应判失租约")
	}
	e.leases.wait()

	// 收敛下两轮续期失败只记 1 条 ERROR，失租约判定另记 1 条，共 2 条。
	if got := cl.Count(slog.LevelError); got != 2 {
		t.Fatalf("首轮续期失败 + 失租约应共 2 条 ERROR，实际 %d\n%s", got, cl.String())
	}
	if renewStageActive() {
		t.Fatal("看门狗退出后 renew 收敛标记应被清除，否则后续任务的首次续期失败被静默")
	}
	if got := cl.Count(slog.LevelInfo); got != 0 {
		t.Fatalf("退出清除是静默的，不应记恢复 INFO，实际 %d\n%s", got, cl.String())
	}

	// 后续新任务的看门狗：首轮续期失败必须重新按首次 ERROR 收敛
	// （修复前滞留标记会吞掉这条 ERROR，只记失租约 1 条）。
	wd2 := q.newWatchdog(&reservedTask{id: "id-2", pattern: "p", attempt: 1, maxAttempts: 3}, "tok-2", cancel, fc.now())
	e.leases.start(wd2)
	waitUntil(t, func() bool { return fc.hasWaiterFromNow(MinLease / 3) })
	fc.advance(MinLease / 3)
	waitUntil(t, func() bool { return fs.count("renew") == 3 })
	waitUntil(t, func() bool { return fc.hasWaiterFromNow(MinLease / 3) })
	fc.advance(MinLease / 3)
	e.leases.wait()
	if got := cl.Count(slog.LevelError); got != 4 {
		t.Fatalf("新任务首轮续期失败应重新记 ERROR（2+2=4 条），实际 %d\n%s", got, cl.String())
	}
	if renewStageActive() {
		t.Fatal("第二只看门狗退出后 renew 收敛标记同样应被清除")
	}
}

// waitUntil 给 fakeClock 驱动的 goroutine 留出执行时间，带硬超时避免挂住套件。
func waitUntil(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("等待条件超时")
}
