package zctask

import (
	"context"
	"errors"
	"log/slog"
	"strings"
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
		attempt: 1, maxAttempts: 3, createdAt: 1, runAt: 1}, "tok-1")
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

func TestExecutorSkipConfirmAfterStopped(t *testing.T) {
	q, fs, _, cl := newTestQueueWithSeams(t)
	if err := q.Handle(&stubHandler{pattern: "p"}); err != nil {
		t.Fatal(err)
	}
	q.life.markStoppedForConfirm()
	e := newExecutor(q)
	e.tryAcquireSlot()
	e.start(&reservedTask{id: "id-1", pattern: "p", payload: []byte("{}"),
		attempt: 1, maxAttempts: 3, createdAt: 1, runAt: 1}, "tok-1")
	<-e.handlersDone()
	if fs.count("ack") != 0 || fs.count("fail") != 0 {
		t.Fatal("置「已停机」后迟到 handler 不得发起确认")
	}
	if cl.Count(slog.LevelWarn) != 1 {
		t.Fatalf("应记一条 WARN，实际 %d\n%s", cl.Count(slog.LevelWarn), cl.String())
	}
}
