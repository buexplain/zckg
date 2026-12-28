package zctask

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestFinalizeAckPath(t *testing.T) {
	q, fs, _, _ := newTestQueueWithSeams(t)
	q.finalize("id-1", "tok-1", nil, stageNone)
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
	q.finalize("id-2", "tok-2", errors.New(long), stageHandle)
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
	if len(lastError) > maxLastErrorBytes {
		t.Fatal("last_error 未截断")
	}
	if args[4] != int64(2000) || args[5] != int64(30000) || args[6] != 7 {
		t.Fatalf("退避/死信 ARGV 换算错误: %v", args)
	}
}

func TestFinalizePermanentAndDecodeStage(t *testing.T) {
	q, fs, _, cl := newTestQueueWithSeams(t)
	q.finalize("id-3", "tok-3", Permanent(errors.New("参数非法")), stageHandle)
	if got := fs.lastArgs("fail")[2]; got != true {
		t.Fatalf("Handle 阶段 Permanent 应 permanent=1，实际 %v", got)
	}
	q.finalize("id-4", "tok-4", errors.New("bad json"), stageDecode)
	if got := fs.lastArgs("fail")[2]; got != true {
		t.Fatalf("Decode 阶段任一 error 应 permanent=1，实际 %v", got)
	}
	if cl.Count(slog.LevelError) < 2 {
		t.Fatalf("进入死信应记 ERROR，实际 %d\n%s", cl.Count(slog.LevelError), cl.String())
	}
	q.finalize("id-5", "tok-5", fmt.Errorf("send:new"), stageUnregistered)
	if got := fs.lastArgs("fail")[2]; got != false {
		t.Fatalf("未注册 Pattern 应 permanent=0，实际 %v", got)
	}
	if got := fs.lastArgs("fail")[3]; !strings.Contains(got.(string), "未注册的任务类型: send:new") {
		t.Fatalf("last_error 应含具体 pattern，实际 %v", got)
	}
}

func TestFinalizeIndependentBudget(t *testing.T) {
	if confirmBudget != windowC || confirmBudget != 5*time.Second {
		t.Fatalf("确认预算应与窗口 C 同为 5s，实际 budget=%v C=%v", confirmBudget, windowC)
	}
	q, fs, _, cl := newTestQueueWithSeams(t)
	fs.ackFn = func() (bool, error) { return true, fmt.Errorf("ack 超时") }
	q.finalize("id-6", "tok-6", nil, stageNone)
	if cl.Count(slog.LevelError) < 1 || !strings.Contains(cl.String(), "确认命令失败") {
		t.Fatalf("确认命令失败应记 ERROR\n%s", cl.String())
	}
}
