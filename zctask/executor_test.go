package zctask

import (
	"context"
	"errors"
	"log/slog"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRunTaskStages(t *testing.T) {
	q, _, _, _ := newTestQueueWithSeams(t)
	panicHandler := &stubHandler{
		pattern: "p:panic",
		handle:  func(context.Context, TaskInfo) error { panic("index out of range") },
	}
	decodePanic := &stubHandler{
		pattern: "p:decodepanic",
		decode:  func([]byte) (TaskHandler, error) { panic("bad assertion") },
	}
	for _, h := range []*stubHandler{
		{pattern: "p:ok"},
		{pattern: "p:retry", handle: func(context.Context, TaskInfo) error { return errors.New("临时失败") }},
		{pattern: "p:permanent", handle: func(context.Context, TaskInfo) error { return Permanent(errors.New("参数非法")) }},
		{pattern: "p:decodeerr", decode: func([]byte) (TaskHandler, error) { return nil, errors.New("bad json") }},
		{pattern: "p:nilinstance", decode: func([]byte) (TaskHandler, error) { return nil, nil }},
		panicHandler, decodePanic,
	} {
		if err := q.Handle(h); err != nil {
			t.Fatalf("注册 %s: %v", h.pattern, err)
		}
	}

	cases := []struct {
		pattern   string
		stage     failureStage
		permanent bool
		level     slog.Level
		errHas    string
	}{
		{"p:ok", stageNone, false, slog.LevelInfo, ""},
		{"p:retry", stageHandle, false, slog.LevelWarn, "临时失败"},
		{"p:permanent", stageHandle, true, slog.LevelError, "参数非法"},
		{"p:decodeerr", stageDecode, true, slog.LevelError, "bad json"},
		{"p:nilinstance", stageDecode, true, slog.LevelError, "Decode 返回空实例"},
		{"p:panic", stagePanic, false, slog.LevelError, "panic"},
		{"p:decodepanic", stagePanic, false, slog.LevelError, "bad assertion"},
		{"p:unknown", stageUnregistered, false, slog.LevelWarn, "p:unknown"},
	}
	for _, tc := range cases {
		t.Run(tc.pattern, func(t *testing.T) {
			err, stage := runTask(context.Background(), q, &reservedTask{
				id: "id-1", pattern: tc.pattern, payload: []byte("{}"),
				attempt: 1, maxAttempts: 3, createdAt: 1, runAt: 1,
			})
			if stage != tc.stage {
				t.Fatalf("stage=%v，期望 %v (err=%v)", stage, tc.stage, err)
			}
			permanent, level, text := classify(stage, err)
			if permanent != tc.permanent || level != tc.level {
				t.Fatalf("classify=(%v,%v)，期望 (%v,%v)", permanent, level, tc.permanent, tc.level)
			}
			if tc.errHas != "" && !strings.Contains(text, tc.errHas) {
				t.Fatalf("错误文本 %q 未包含 %q", text, tc.errHas)
			}
			if stage == stagePanic && !strings.Contains(text, "goroutine") {
				t.Fatal("panic 文本应含堆栈")
			}
		})
	}
}

func TestRunTaskPassesTaskInfo(t *testing.T) {
	q, _, _, _ := newTestQueueWithSeams(t)
	var got TaskInfo
	if err := q.Handle(&stubHandler{pattern: "p", handle: func(_ context.Context, info TaskInfo) error {
		got = info
		return nil
	}}); err != nil {
		t.Fatal(err)
	}
	_, stage := runTask(context.Background(), q, &reservedTask{
		id: "task-42", pattern: "p", payload: []byte("{}"),
		attempt: 2, maxAttempts: 5, createdAt: 1767225600000, runAt: 1767225605000,
	})
	if stage != stageNone {
		t.Fatalf("成功应为 stageNone，实际 %v", stage)
	}
	if got.ID != "task-42" || got.Pattern != "p" || got.Attempt != 2 || got.MaxAttempts != 5 ||
		got.EnqueuedAt.UnixMilli() != 1767225600000 || got.RunAt.UnixMilli() != 1767225605000 {
		t.Fatalf("TaskInfo 字段映射错误: %+v", got)
	}
}

func TestExecutorSlotReleasedBeforeConfirm(t *testing.T) {
	q, fs, _, _ := newTestQueueWithSeams(t, WithConcurrency(1))
	if err := q.Handle(&stubHandler{pattern: "p"}); err != nil {
		t.Fatal(err)
	}
	e := newExecutor(q)
	if !e.tryAcquireSlot() {
		t.Fatal("应能取得槽位")
	}
	e.start(&reservedTask{id: "id-1", pattern: "p", payload: []byte("{}"),
		attempt: 1, maxAttempts: 3, createdAt: 1, runAt: 1}, "tok-1", time.Now())
	select {
	case <-e.handlersDone():
	case <-time.After(2 * time.Second):
		t.Fatal("handler 未返回")
	}
	if len(e.sem) != 0 {
		t.Fatal("槽位应在 handler 返回即释放，确认 goroutine 不占槽位")
	}
	q.life.markStoppedForConfirm()
	q.life.waitConfirm()
	if fs.count("ack") != 1 {
		t.Fatalf("成功任务应发起一次 ack，实际 %d", fs.count("ack"))
	}
}

func TestExecutorConcurrencyLimit(t *testing.T) {
	q, fs, _, _ := newTestQueueWithSeams(t, WithConcurrency(2), WithPollInterval(time.Hour))
	started := make(chan struct{}, 8)
	release := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	var active, maxActive atomic.Int32
	if err := q.Handle(&stubHandler{pattern: "p", handle: func(context.Context, TaskInfo) error {
		n := active.Add(1)
		defer active.Add(-1)
		for {
			old := maxActive.Load()
			if n <= old || maxActive.CompareAndSwap(old, n) {
				break
			}
		}
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		return nil
	}}); err != nil {
		t.Fatal(err)
	}
	var sequence atomic.Int32
	fs.reserveFn = func() (*reservedTask, error) {
		id := sequence.Add(1)
		return &reservedTask{id: TaskID(string(rune(id))), pattern: "p", payload: []byte("{}"),
			attempt: 1, maxAttempts: 3, createdAt: 1, runAt: 1}, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	e := newExecutor(q)
	done := make(chan struct{})
	go func() {
		q.schedule(ctx, e)
		close(done)
	}()
	for i := 0; i < 2; i++ {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("并发槽位未启动预期数量的 handler")
		}
	}
	select {
	case <-started:
		t.Fatal("超过 Concurrency=2 的 handler 不应开始执行")
	case <-time.After(50 * time.Millisecond):
	}
	if got := maxActive.Load(); got != 2 {
		t.Fatalf("最大在途 handler 数应为 2，实际 %d", got)
	}
	releaseOnce.Do(func() { close(release) })
	cancel()
	<-done
	<-e.handlersDone()
	q.life.markStoppedForConfirm()
	q.life.waitConfirm()
	e.leases.wait()
}

func TestExecutorSkipConfirmAfterStopped(t *testing.T) {
	q, fs, _, cl := newTestQueueWithSeams(t)
	if err := q.Handle(&stubHandler{pattern: "p"}); err != nil {
		t.Fatal(err)
	}
	q.life.markStoppedForConfirm()
	e := newExecutor(q)
	e.tryAcquireSlot()
	e.start(&reservedTask{id: "id-1", pattern: "p", payload: []byte("{}"),
		attempt: 1, maxAttempts: 3, createdAt: 1, runAt: 1}, "tok-1", time.Now())
	<-e.handlersDone()
	if fs.count("ack") != 0 || fs.count("fail") != 0 {
		t.Fatal("置「已停机」后迟到 handler 不得发起确认")
	}
	if cl.Count(slog.LevelWarn) != 1 {
		t.Fatalf("应记一条 WARN，实际 %d\n%s", cl.Count(slog.LevelWarn), cl.String())
	}
}

// TestExecutorWatchdogRegisteredBeforeHandlerStarts 锁死停机超时与 handler 启动的竞态：
// e.start 返回后，在途 handler 的看门狗与 ctx 必须已登记到 leaseSet，
// 否则 cancelAll(ErrShutdownTimeout) 可能漏取消一个刚创建、尚未执行的 handler，
// 导致其看门狗在 Run 返回后继续续期并访问 Redis。
func TestExecutorWatchdogRegisteredBeforeHandlerStarts(t *testing.T) {
	old := runtime.GOMAXPROCS(1)
	t.Cleanup(func() { runtime.GOMAXPROCS(old) })

	q, _, _, _ := newTestQueueWithSeams(t)
	causeCh := make(chan error, 1)
	if err := q.Handle(&stubHandler{pattern: "p", handle: func(ctx context.Context, _ TaskInfo) error {
		<-ctx.Done()
		causeCh <- context.Cause(ctx)
		return nil
	}}); err != nil {
		t.Fatal(err)
	}
	e := newExecutor(q)
	e.tryAcquireSlot()
	e.start(&reservedTask{id: "id-1", pattern: "p", payload: []byte("{}"),
		attempt: 1, maxAttempts: 3, createdAt: 1, runAt: 1}, "tok-1", time.Now())
	e.leases.cancelAll(ErrShutdownTimeout)
	select {
	case cause := <-causeCh:
		if !errors.Is(cause, ErrShutdownTimeout) {
			t.Fatalf("handler ctx 取消原因应为 ErrShutdownTimeout，实际 %v", cause)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("停机超时后 handler ctx 未被取消：看门狗登记晚于 handler 启动，存在漏取消窗口")
	}
	<-e.handlersDone()
	e.leases.wait()
}
