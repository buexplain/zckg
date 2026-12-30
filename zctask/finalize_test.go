package zctask

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// finalizeForTest 模拟 executor 的确认准入，并收口确认计数与预算 ctx。
func finalizeForTest(t *testing.T, q *Queue, task *reservedTask, token string, err error, stage failureStage) {
	t.Helper()
	ticket := q.life.tryBeginConfirm()
	if ticket == nil {
		t.Fatal("测试确认准入失败")
	}
	defer q.life.finishConfirm()
	defer q.life.untrackConfirm(ticket)
	defer ticket.cancel()
	q.finalize(ticket.ctx, task, token, err, stage, 0)
}

// task 构造确认路径所需的最小任务快照。
func task(id, pattern string, attempt, maxAttempts int) *reservedTask {
	return &reservedTask{id: TaskID(id), pattern: pattern, payload: []byte("{}"),
		attempt: attempt, maxAttempts: maxAttempts, createdAt: 1, runAt: 1}
}

func TestFinalizeAckPath(t *testing.T) {
	q, fs, _, _ := newTestQueueWithSeams(t)
	finalizeForTest(t, q, task("id-1", "p:a", 1, 3), "tok-1", nil, stageNone)
	args := fs.lastArgs("ack")
	if len(args) != 2 || args[0] != TaskID("id-1") || args[1] != "tok-1" {
		t.Fatalf("ack ARGV 契约不符: %v", args)
	}
	if fs.count("fail") != 0 {
		t.Fatal("成功路径不得调用 fail")
	}
}

func TestFinalizeFailArgs(t *testing.T) {
	q, fs, _, _ := newTestQueueWithSeams(t, WithRetryBackoff(2*time.Second, 30*time.Second),
		WithDeadLetterMaxLen(7))
	long := strings.Repeat("中文错误", 500)
	finalizeForTest(t, q, task("id-2", "p:a", 1, 3), "tok-2", errors.New(long), stageHandle)
	args := fs.lastArgs("fail")
	if len(args) != 7 {
		t.Fatalf("fail ARGV 契约应为 7 项，实际 %v", args)
	}
	if args[0] != TaskID("id-2") || args[1] != "tok-2" || args[2] != false {
		t.Fatalf("fail 前三项不符: %v", args)
	}
	lastError, ok := args[3].(string)
	if !ok {
		t.Fatalf("lastError 应为 string，实际 %T", args[3])
	}
	assertUTF8Bounded(t, lastError, maxLastErrorBytes)
	if len(lastError) == 0 || !strings.HasPrefix(long, lastError) {
		t.Fatalf("last_error 应是原错误文本的 rune 边界前缀，实际 %q", lastError)
	}
	if args[4] != int64(2000) || args[5] != int64(30000) || args[6] != 7 {
		t.Fatalf("退避/死信 ARGV 换算错误: %v", args)
	}
}

func TestFinalizePermanentAndDecodeStage(t *testing.T) {
	q, fs, _, cl := newTestQueueWithSeams(t)
	finalizeForTest(t, q, task("id-3", "p:a", 1, 3), "tok-3", Permanent(errors.New("参数非法")), stageHandle)
	if got := fs.lastArgs("fail")[2]; got != true {
		t.Fatalf("Handle 阶段 Permanent 应 permanent=1，实际 %v", got)
	}
	finalizeForTest(t, q, task("id-4", "p:a", 1, 3), "tok-4", errors.New("bad json"), stageDecode)
	if got := fs.lastArgs("fail")[2]; got != true {
		t.Fatalf("Decode 阶段任一 error 应 permanent=1，实际 %v", got)
	}
	if cl.Count(slog.LevelError) < 2 {
		t.Fatalf("进入死信应记 ERROR，实际 %d\n%s", cl.Count(slog.LevelError), cl.String())
	}
	finalizeForTest(t, q, task("id-5", "p:a", 1, 3), "tok-5", fmt.Errorf("send:new"), stageUnregistered)
	if got := fs.lastArgs("fail")[2]; got != false {
		t.Fatalf("未注册 Pattern 应 permanent=0，实际 %v", got)
	}
	if got := fs.lastArgs("fail")[3]; !strings.Contains(got.(string), "未注册的任务类型: send:new") {
		t.Fatalf("last_error 应含具体 pattern，实际 %v", got)
	}
}

// TestFinalizeExhaustedIsDeadLetterError 锁死死信分级：重试耗尽同样进死信，必须记 ERROR
// 且带 task_id/pattern/attempt；未耗尽的可重试错误才是 WARN。
func TestFinalizeExhaustedIsDeadLetterError(t *testing.T) {
	q, _, _, cl := newTestQueueWithSeams(t)
	finalizeForTest(t, q, task("id-7", "p:x", 3, 3), "tok-7", errors.New("临时失败"), stageHandle)
	if cl.Count(slog.LevelError) != 1 || !cl.Contains("任务进入死信") {
		t.Fatalf("尝试耗尽应记 ERROR「任务进入死信」\n%s", cl.String())
	}
	for _, want := range []string{"task_id=id-7", "pattern=p:x", "attempt=3"} {
		if !cl.Contains(want) {
			t.Fatalf("任务日志缺字段 %s\n%s", want, cl.String())
		}
	}

	q2, _, _, cl2 := newTestQueueWithSeams(t)
	finalizeForTest(t, q2, task("id-8", "p:x", 1, 3), "tok-8", errors.New("临时失败"), stageHandle)
	if cl2.Count(slog.LevelWarn) != 1 || !cl2.Contains("将重试") {
		t.Fatalf("未耗尽的可重试错误应记 WARN\n%s", cl2.String())
	}
}

// TestFinalizeUnregisteredExhaustedIsError 锁死未注册 Pattern 耗尽语义：始终无实例注册时耗尽后进死信（ERROR）。
func TestFinalizeUnregisteredExhaustedIsError(t *testing.T) {
	q, fs, _, cl := newTestQueueWithSeams(t)
	finalizeForTest(t, q, task("id-9", "send:new", 3, 3), "tok-9", fmt.Errorf("send:new"), stageUnregistered)
	if got := fs.lastArgs("fail")[2]; got != false {
		t.Fatalf("未注册 Pattern 仍应 permanent=0（由次数耗尽进死信），实际 %v", got)
	}
	if cl.Count(slog.LevelError) != 1 || !cl.Contains("任务进入死信") {
		t.Fatalf("未注册 Pattern 耗尽后应记 ERROR\n%s", cl.String())
	}
}

func TestFinalizeIndependentBudget(t *testing.T) {
	if confirmBudget != windowC || confirmBudget != 5*time.Second {
		t.Fatalf("确认预算应与窗口 C 同为 5s，实际 budget=%v C=%v", confirmBudget, windowC)
	}
	q, fs, _, cl := newTestQueueWithSeams(t)
	fs.ackFn = func() (bool, error) { return true, fmt.Errorf("ack 超时") }
	finalizeForTest(t, q, task("id-6", "p:a", 1, 3), "tok-6", nil, stageNone)
	if cl.Count(slog.LevelError) < 1 || !strings.Contains(cl.String(), "确认命令失败") {
		t.Fatalf("确认命令失败应记 ERROR\n%s", cl.String())
	}
}

// TestFinalizeTracksConfirmTicket 锁死确认预算 ctx 已登记到 lifecycle：
// 停机窗口 C 到点时可被统一取消，保证 Run 返回后无后台 Redis 调用。
func TestFinalizeTracksConfirmTicket(t *testing.T) {
	q, fs, _, _ := newTestQueueWithSeams(t)
	started := make(chan struct{})
	fs.ackFn = func() (bool, error) {
		close(started)
		// 只等待预算 ctx 取消，不能靠外部 release 通道放行，否则 cancelPendingConfirms
		// 失效时本用例仍会通过（假绿）。
		ctx := fs.lastCtx("ack")
		<-ctx.Done()
		return false, ctx.Err()
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticket := q.life.tryBeginConfirm()
		if ticket == nil {
			return
		}
		defer q.life.finishConfirm()
		defer q.life.untrackConfirm(ticket)
		defer ticket.cancel()
		q.finalize(ticket.ctx, task("id-10", "p:a", 1, 3), "tok-10", nil, stageNone, 0)
	}()
	<-started
	q.life.cancelPendingConfirms() // 模拟窗口 C 到点：取消在飞确认的预算 ctx
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("取消在飞确认后 finalize 应返回")
	}
	if n := len(q.life.confirm.tickets); n != 0 {
		t.Fatalf("确认返回后应注销登记，实际残留 %d", n)
	}
}

// TestFinalizeMetrics 验证确认路径四类 outcome、阶段 label 与 handler 耗时透传。
func TestFinalizeMetrics(t *testing.T) {
	q, fs, _, _ := newTestQueueWithSeams(t)
	m := newFakeMetrics()
	q.metrics = m

	finalizeForTest(t, q, task("id-1", "p:ok", 1, 3), "tok-1", nil, stageNone)
	finalizeForTest(t, q, task("id-2", "p:retry", 1, 3), "tok-2", errors.New("retry me"), stageHandle)
	finalizeForTest(t, q, task("id-3", "p:dead", 1, 3), "tok-3", errors.New("bad json"), stageDecode)
	fs.ackFn = func() (bool, error) { return false, nil }
	finalizeForTest(t, q, task("id-4", "p:lost", 1, 3), "tok-4", nil, stageNone)

	evs := m.list()
	if len(evs) != 4 {
		t.Fatalf("应发出 4 条 EventTaskFinished，实际 %d", len(evs))
	}
	for _, e := range evs {
		if e.Name != EventTaskFinished || e.Count != 1 || e.Labels[LabelQueue] != q.keyPrefix {
			t.Fatalf("公共字段不符: %+v", e)
		}
	}
	for i, want := range []struct{ pattern, stage, outcome string }{
		{"p:ok", "none", OutcomeSuccess},
		{"p:retry", "handle", OutcomeRetry},
		{"p:dead", "decode", OutcomeDeadLetter},
		{"p:lost", "none", OutcomeLeaseLost},
	} {
		e := evs[i]
		if e.Labels[LabelPattern] != want.pattern || e.Labels[LabelStage] != want.stage ||
			e.Labels[LabelOutcome] != want.outcome {
			t.Fatalf("第 %d 条事件不符: %+v，期望 %+v", i+1, e.Labels, want)
		}
	}

	ticket := q.life.tryBeginConfirm()
	if ticket == nil {
		t.Fatal("确认准入失败")
	}
	defer q.life.finishConfirm()
	defer q.life.untrackConfirm(ticket)
	defer ticket.cancel()
	q.finalize(ticket.ctx, task("id-5", "p:dur", 1, 3), "tok-5", nil, stageNone, 123*time.Millisecond)
	got := m.list()
	if len(got) != 5 {
		t.Fatalf("应发出 5 条事件，实际 %d", len(got))
	}
	if got[4].Duration != 123*time.Millisecond {
		t.Fatalf("handler 耗时应透传，实际 %v", got[4].Duration)
	}
}
