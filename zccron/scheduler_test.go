package zccron

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

// 本文件钉住调度器的生命周期契约：
//   - Register 只挂条目、不触发，StartScheduling 之前一条任务都不该跑；
//   - StartScheduling 一次性：重复调用、Stop 之后再调用都返回 error，
//     不得重复启动，也不得复活已停止的调度；
//   - HasJobs 与调度是否开始触发无关，只看已注册条目数

// TestStartSchedulingGate 注册与开始触发是分开的两步：Register 只把条目挂进调度器，
// StartScheduling 之后才真正触发。手动执行其它命令时因此不会把定时任务一并拉起来
func TestStartSchedulingGate(t *testing.T) {
	s := newTestLocalScheduler(t)
	t.Cleanup(func() { s.Stop() })

	var runs atomic.Int32
	if _, err := s.Register(Job{
		Name:       "testStartGate",
		Expression: "* * * * * *",
		Run:        func(context.Context) error { runs.Add(1); return nil },
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if n := len(s.cron.Entries()); n != 1 {
		t.Fatalf("注册后调度器中应有 1 个条目，got %d", n)
	}
	time.Sleep(2500 * time.Millisecond)
	if got := runs.Load(); got != 0 {
		t.Fatalf("StartScheduling 之前不得触发任何任务，实际执行 %d 次", got)
	}

	if err := s.StartScheduling(); err != nil {
		t.Fatalf("StartScheduling: %v", err)
	}
	waitRuns(t, &runs, "StartScheduling 之后的任务执行")
}

// TestStartSchedulingOnlyOnce 开始触发是一次性的：重复调用必须返回错误，
// 且不得再输出"调度已启动"、不得新增调度条目
func TestStartSchedulingOnlyOnce(t *testing.T) {
	capture := captureLogs(t)
	s := newTestLocalScheduler(t)
	t.Cleanup(func() { s.Stop() })
	if _, err := s.Register(Job{Name: "testStartOnce", Expression: "0 0 5 31 2 *", Run: noop}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := s.StartScheduling(); err != nil {
		t.Fatalf("首次 StartScheduling: %v", err)
	}

	capture.reset()
	if err := s.StartScheduling(); err == nil {
		t.Fatal("重复 StartScheduling 应返回错误")
	}
	capture.wantSilent(t, "重复 StartScheduling 不得再输出任何日志：谎报 jobs=0 会让日志与实际调度对不上")
	if n := len(s.cron.Entries()); n != 1 {
		t.Fatalf("重复 StartScheduling 不得新增调度条目，实际 %d", n)
	}
}

// TestStartSchedulingAfterStopKeepsSchedulingStopped Stop 之后调度不可恢复：
// 再调用 StartScheduling 必须返回错误，且不得让已注册的任务重新被触发
func TestStartSchedulingAfterStopKeepsSchedulingStopped(t *testing.T) {
	s := newTestLocalScheduler(t)
	t.Cleanup(func() { s.Stop() })

	var runs atomic.Int32
	if _, err := s.Register(Job{
		Name:       "testStartAfterStop",
		Expression: "* * * * * *",
		Run:        func(context.Context) error { runs.Add(1); return nil },
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := s.StartScheduling(); err != nil {
		t.Fatalf("StartScheduling: %v", err)
	}
	waitRuns(t, &runs, "秒级任务执行")

	s.Stop()
	stopped := runs.Load()
	if err := s.StartScheduling(); err == nil {
		t.Fatal("Stop 之后 StartScheduling 应返回错误")
	}
	time.Sleep(2500 * time.Millisecond)
	if got := runs.Load(); got != stopped {
		t.Fatalf("Stop 之后 StartScheduling 不得复活调度：停止时 %d 次，现 %d 次", stopped, got)
	}
}

// TestHasJobs HasJobs 报告的是"已注册条目数是否大于 0"：被拒绝的注册（空表达式）
// 不留痕迹，也就不需要任务锁与 Redis；开始触发之后已注册的任务仍然在，HasJobs 保持 true
func TestHasJobs(t *testing.T) {
	s := newTestLocalScheduler(t)
	t.Cleanup(func() { s.Stop() })
	if s.HasJobs() {
		t.Error("没有注册任何任务时不应报告需要 Redis")
	}
	if _, err := s.Register(Job{Name: "testHasJobsEmpty", Expression: "   ", Run: noop}); err == nil {
		t.Fatal("空表达式应让 Register 返回 error")
	}
	if s.HasJobs() {
		t.Error("被拒绝的注册不得让 HasJobs 变 true：它不进调度器，也就不需要任务锁")
	}
	if _, err := s.Register(Job{Name: "testHasJobs", Expression: "0 30 9 * * *", Run: noop}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if !s.HasJobs() {
		t.Error("注册任务后应报告需要 Redis")
	}
	if err := s.StartScheduling(); err != nil {
		t.Fatalf("StartScheduling: %v", err)
	}
	if !s.HasJobs() {
		t.Error("开始触发后已注册的任务仍然存在，HasJobs 应保持 true")
	}
}
