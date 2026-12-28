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
		attempt: 1, maxAttempts: 3, createdAt: 1, runAt: 1}, "tok-1")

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
}
