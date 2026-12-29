package zccorn

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestStopSchedulingDoesNotWaitForInFlight StopScheduling 只阻止后续触发，不能等待
// 在跑任务：调用方要把它放在排空之前，若这里同步等待，排在后面的退出阶段会被一起拖住。
func TestStopSchedulingDoesNotWaitForInFlight(t *testing.T) {
	s := newTestLocalScheduler(t)

	var runs atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	finished := make(chan struct{})
	var releaseOnce sync.Once
	releaseJob := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(func() {
		releaseJob()
		s.Stop()
	})

	if _, err := s.Register(Job{
		Name:       "testStopSchedulingInFlight",
		Expression: "* * * * * *",
		Run: func(context.Context) error {
			if runs.Add(1) != 1 {
				return nil
			}
			close(started)
			<-release
			close(finished)
			return nil
		},
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := s.StartScheduling(); err != nil {
		t.Fatalf("StartScheduling: %v", err)
	}

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("5 秒内秒级任务一次都没开始，调度器未真正运行")
	}

	returned := make(chan struct{})
	go func() {
		s.StopScheduling()
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(time.Second):
		t.Fatal("StopScheduling 必须立即返回，不能等待在跑任务")
	}
	select {
	case <-finished:
		t.Fatal("StopScheduling 返回时在跑任务已经结束，用例没有证明它不等待")
	default:
	}

	releaseJob()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("释放后在跑任务应自行结束")
	}
	s.Stop()

	stopped := runs.Load()
	time.Sleep(2500 * time.Millisecond)
	if got := runs.Load(); got != stopped {
		t.Fatalf("StopScheduling 之后不得再触发：停止时 %d 次，现 %d 次", stopped, got)
	}
}

// TestStopSchedulingBeforeStartRejectsStart 停止是单向的：即使调度器尚未开始触发，
// StopScheduling 之后也不得再被 StartScheduling 拉起来，此后的注册同样被拒绝。
// 调用方可据此在退出流程开始后安全兜底。
func TestStopSchedulingBeforeStartRejectsStart(t *testing.T) {
	s := newTestLocalScheduler(t)

	var runs atomic.Int32
	if _, err := s.Register(Job{
		Name:       "testStopSchedulingBeforeStart",
		Expression: "* * * * * *",
		Run:        func(context.Context) error { runs.Add(1); return nil },
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}

	s.StopScheduling()

	if err := s.StartScheduling(); err == nil {
		t.Fatal("StopScheduling 之后 StartScheduling 必须返回 error")
	}
	if _, err := s.Register(Job{
		Name:       "testStopSchedulingBeforeStartLate",
		Expression: "* * * * * *",
		Run:        noop,
	}); err == nil {
		t.Fatal("停止之后 Register 必须返回 error")
	}
	time.Sleep(2500 * time.Millisecond)
	if got := runs.Load(); got != 0 {
		t.Fatalf("停止后不得触发：实际执行 %d 次", got)
	}
}

// TestStopAbortsTriggerStillInGate 停止只掐"还没开始的调度"：卡在闸门阶段（取锁）的触发
// 必须立刻放弃——不执行任务体、不打跳过日志、不动 Redis 故障态。它既不是"没抢到锁"
// 也不是 Redis 故障，误报会让停止看起来像一次业务跳过
func TestStopAbortsTriggerStillInGate(t *testing.T) {
	capture := captureLogs(t)
	s, locker := newStalledScheduler(t)

	const jobName = "testStopInGate"
	var runs atomic.Int32
	if _, err := s.Register(Job{
		Name:       jobName,
		Expression: "0 30 9 * * *",
		Run:        func(context.Context) error { runs.Add(1); return nil },
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	entry := entryByName(t, s, jobName)

	done := make(chan struct{})
	go func() {
		defer close(done)
		entry.job.run(context.Background(), time.Now())
	}()
	select {
	case <-locker.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("触发没有进入取锁阶段，用例前提不成立")
	}

	capture.reset()
	s.StopScheduling()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("停止后卡在闸门阶段的触发必须立刻放弃，不能挂住触发 goroutine")
	}

	if got := runs.Load(); got != 0 {
		t.Fatalf("被停止掐掉的触发不得执行任务体，实际 %d 次", got)
	}
	logs := capture.snapshot()
	if len(logs) != 1 || !strings.Contains(logs[0].msg, "已停止") {
		t.Fatalf("被停止掐掉的触发不得打跳过或故障日志，实际输出 %d 条：%+v", len(logs), logs)
	}

	// 停止之后再来的触发连锁都不该碰：停止是不可恢复的
	entry.job.run(context.Background(), time.Now())
	if got := locker.callCount(); got != 1 {
		t.Fatalf("停止后的触发不该再取锁，实际取锁 %d 次", got)
	}
}

// TestStopDoesNotCancelRunningTask 停止不得取消已经在跑的任务：任务 ctx 与停止信号解耦，
// 只随失锁（或持锁超限）取消。任务体是否尊重 ctx 是任务自己的事，zccorn 只保证不主动打断
func TestStopDoesNotCancelRunningTask(t *testing.T) {
	s := newTestLocalScheduler(t)

	var runs atomic.Int32
	var cancelled atomic.Bool
	started := make(chan struct{})
	release := make(chan struct{})
	finished := make(chan struct{})
	var releaseOnce sync.Once
	releaseJob := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(func() {
		releaseJob()
		s.Stop()
	})

	if _, err := s.Register(Job{
		Name:       "testStopKeepsRunning",
		Expression: "* * * * * *",
		Run: func(ctx context.Context) error {
			if runs.Add(1) != 1 {
				return nil
			}
			close(started)
			select {
			case <-ctx.Done():
				cancelled.Store(true)
			case <-release:
			}
			close(finished)
			return nil
		},
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := s.StartScheduling(); err != nil {
		t.Fatalf("StartScheduling: %v", err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("5 秒内秒级任务一次都没开始，调度器未真正运行")
	}

	stopReturned := make(chan struct{})
	go func() {
		s.Stop()
		close(stopReturned)
	}()
	select {
	case <-stopReturned:
		t.Fatal("Stop 返回时在跑任务仍未结束：用例没有证明它会等待")
	case <-time.After(100 * time.Millisecond):
	}
	if cancelled.Load() {
		t.Fatal("Stop 不得取消已经在跑的任务")
	}

	releaseJob()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("释放后在跑任务没有跑完")
	}
	select {
	case <-stopReturned:
	case <-time.After(2 * time.Second):
		t.Fatal("在跑任务结束后 Stop 应及时返回，不能无条件等满 stopTimeout")
	}
	if cancelled.Load() {
		t.Fatal("Stop 不得取消已经在跑的任务")
	}
	if got := runs.Load(); got != 1 {
		t.Fatalf("在跑的任务应恰好跑完 1 次，实际执行 %d 次", got)
	}
}
