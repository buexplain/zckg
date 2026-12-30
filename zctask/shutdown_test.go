package zctask

import (
	"context"
	"log/slog"
	"testing"
	"time"
)

func TestShutdownWindowsAreFixed(t *testing.T) {
	if windowW != time.Second || windowC != 5*time.Second {
		t.Fatalf("W/C 应为固定内部常量 1s/5s，实际 %v/%v", windowW, windowC)
	}
}

func TestShutdownNormalDrain(t *testing.T) {
	q, _, _, _ := newTestQueueWithSeams(t)
	e := newExecutor(q)
	schedDone := make(chan struct{})
	close(schedDone)
	got := make(chan error, 1)
	go func() { got <- q.shutdown(e, schedDone) }()
	select {
	case err := <-got:
		if err != nil {
			t.Fatalf("正常排空应返回 nil，实际 %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("无在途任务时收口不应挂住")
	}
	if q.life.allowConfirm() {
		t.Fatal("排空完成应置「已停机」禁止发起新确认")
	}
}

func TestShutdownTimeoutPath(t *testing.T) {
	q, fs, fc, cl := newTestQueueWithSeams(t, WithShutdownTimeout(2*time.Second), WithLease(MinLease))
	m := newFakeMetrics()
	q.metrics = m
	release := make(chan struct{})
	if err := q.Handle(&stubHandler{pattern: "p", handle: func(context.Context, TaskInfo) error {
		<-release // 顽固 handler：不响应 ctx，W 窗口内不返回
		return nil
	}}); err != nil {
		t.Fatal(err)
	}
	e := newExecutor(q)
	if !e.tryAcquireSlot() {
		t.Fatal("应取得槽位")
	}
	e.start(&reservedTask{id: "id-1", pattern: "p", payload: []byte("{}"),
		attempt: 1, maxAttempts: 3, createdAt: 1, runAt: 1}, "tok-1", time.Now())

	schedDone := make(chan struct{})
	close(schedDone)
	got := make(chan error, 1)
	go func() { got <- q.shutdown(e, schedDone) }()
	waitUntil(t, func() bool { return fc.hasWaiterFromNow(q.cfg.shutdownTimeout) })
	fc.advance(2 * time.Second) // 阶段 ① 超时 → cancelAll → 进入 W 窗口
	waitUntil(t, func() bool { return fc.hasWaiterFromNow(windowW) })
	fc.advance(windowW) // W 到点 → 置「已停机」→ C 收口

	select {
	case err := <-got:
		if err != ErrShutdownTimeout {
			t.Fatalf("超时路径应返回 ErrShutdownTimeout，实际 %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("两段有界收尾应在上界内返回")
	}
	if q.life.allowConfirm() {
		t.Fatal("W 到点应置「已停机」")
	}
	if cl.Count(slog.LevelError) == 0 {
		t.Fatal("停机等待超时应记 Error 日志")
	}

	close(release) // W 结束后迟到返回：跳过确认并记 WARN
	<-e.handlersDone()
	if fs.count("ack") != 0 || fs.count("fail") != 0 {
		t.Fatal("W 结束后迟到的 handler 不得发起确认")
	}
	if cl.Count(slog.LevelWarn) == 0 {
		t.Fatalf("迟到 handler 应记 WARN\n%s", cl.String())
	}
	if ev, ok := m.find(EventShutdownTimeout); !ok || ev.Count != 1 || ev.Labels[LabelQueue] != q.keyPrefix {
		t.Fatalf("停机超时事件不符: %+v", ev)
	}
	if ev, ok := m.find(EventConfirmSkipped); !ok || ev.Labels[LabelPattern] != "p" {
		t.Fatalf("迟到 handler 跳过确认事件不符: %+v", ev)
	}
}

// TestShutdownWindowCCancelsAdmittedConfirmBeforeStart 覆盖已准入但尚未被调度执行的确认：
// C 到点必须能取消它的预算 ctx，不能因确认 goroutine 尚未开跑而漏登记。
func TestShutdownWindowCCancelsAdmittedConfirmBeforeStart(t *testing.T) {
	q, _, fc, _ := newTestQueueWithSeams(t)
	ticket := q.life.tryBeginConfirm()
	if ticket == nil {
		t.Fatal("应允许确认准入")
	}
	e := newExecutor(q)
	schedDone := make(chan struct{})
	close(schedDone)
	got := make(chan error, 1)
	go func() { got <- q.shutdown(e, schedDone) }()
	waitUntil(t, func() bool { return fc.hasWaiterFromNow(windowC) })
	fc.advance(windowC)

	select {
	case <-ticket.ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("C 到点应取消已准入但尚未开始执行的确认")
	}
	q.life.untrackConfirm(ticket)
	ticket.cancel()
	q.life.finishConfirm() // 模拟确认 goroutine 收到取消后退出
	select {
	case err := <-got:
		if err != nil {
			t.Fatalf("正常排空应返回 nil，实际 %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("确认退出后 shutdown 应返回")
	}
}

// TestShutdownWindowCCancelsInFlightConfirm 锁死停机确认收口核心不变量：
// 窗口 C 到点仍有在飞确认时，取消其预算 ctx 并等其退出，Run 返回后不得残留确认 goroutine。
func TestShutdownWindowCCancelsInFlightConfirm(t *testing.T) {
	q, fs, fc, _ := newTestQueueWithSeams(t, WithLease(MinLease))
	if err := q.Handle(&stubHandler{pattern: "p"}); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	fs.ackFn = func() (bool, error) {
		close(started)
		ctx := fs.lastCtx("ack")
		<-ctx.Done() // 只有预算 ctx 被取消才返回
		return false, ctx.Err()
	}
	e := newExecutor(q)
	if !e.tryAcquireSlot() {
		t.Fatal("应取得槽位")
	}
	e.start(&reservedTask{id: "id-1", pattern: "p", payload: []byte("{}"),
		attempt: 1, maxAttempts: 3, createdAt: 1, runAt: 1}, "tok-1", time.Now())
	<-started // 确认已发起并在飞

	schedDone := make(chan struct{})
	close(schedDone)
	got := make(chan error, 1)
	go func() { got <- q.shutdown(e, schedDone) }()
	waitUntil(t, func() bool { return fc.hasWaiterFromNow(windowC) })
	fc.advance(windowC) // C 到点 → 取消在飞确认 → 等其退出

	select {
	case err := <-got:
		if err != nil {
			t.Fatalf("正常排空路径应返回 nil，实际 %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("C 到点后应取消在飞确认并返回，不得留下确认 goroutine")
	}
}
