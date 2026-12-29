package integration

import (
	"testing"
	"time"
)

// 本文件证明两段式停止语义：StopScheduling 必须先阻止后续触发，
// Stop 必须等在跑任务结束；任务 ctx 不受停止调度影响。

// TestStopSchedulingStopsTicksAndStopWaitsInFlight 同一实例挂两条任务再停止调度：
//   - 短任务持锁只有一瞬：若 StopScheduling 没有先停调度，排空窗口里到点的 tick
//     必然被执行，所以"停止后短任务一次都不再执行"就是停止生效的证据；
//   - 长任务（4 秒）必须被 Stop 等完，而不是被掐掉；
//   - 两条任务的 ctx 都不因停止调度而取消；
//   - 停止是单向的，此后 StartScheduling 必须被拒绝。
func TestStopSchedulingStopsTicksAndStopWaitsInFlight(t *testing.T) {
	client := mustRedis(t)
	prefix := newPrefix(t)
	cleanPrefix(t, client, prefix)
	const (
		longJob  = "itShutdownLong"
		shortJob = "itShutdownShort"
	)

	spec := instanceSpec{
		ID:               "S",
		Scenario:         scenarioStop,
		RedisAddr:        redisAddr(),
		KeyPrefix:        prefix,
		JobName:          longJob,
		Expression:       "* * * * * *",
		RunMillis:        4000,
		DurationMs:       5000,
		SecondJobName:    shortJob,
		SecondExpression: "* * * * * *",
	}
	res := startInstance(t, spec).wait(t)

	shutdownStart := res.Times["shutdownStart"]
	stopSchedulingReturnedAt := res.Times["stopSchedulingReturnedAt"]
	shutdownDone := res.Times["shutdownDone"]
	level1Start := res.Times["level1Start"]
	level1End := res.Times["level1End"]
	if shutdownStart == 0 || stopSchedulingReturnedAt == 0 || shutdownDone == 0 || level1Start == 0 || level1End == 0 {
		t.Fatalf("子进程没有交回完整的时序：%+v", res.Times)
	}
	if stopSchedulingReturnedAt < shutdownStart {
		t.Errorf("StopScheduling 返回时刻早于调用时刻：%+v", res.Times)
	}
	if took := time.Duration(stopSchedulingReturnedAt - shutdownStart); took > time.Second {
		t.Errorf("StopScheduling 等了 %v 才返回：它只应阻止后续触发，不应等待在跑任务", took)
	}
	if level1Start < stopSchedulingReturnedAt {
		t.Errorf("模拟排空（%d）早于 StopScheduling 返回（%d）：两段式停止顺序不成立", level1Start, stopSchedulingReturnedAt)
	}
	if level1End <= level1Start {
		t.Fatalf("模拟排空没有真正执行（start=%d end=%d）：排空窗口不成立", level1Start, level1End)
	}

	long := execsOf(res, longJob)
	short := execsOf(res, shortJob)
	if len(long) != 1 {
		t.Fatalf("长任务应恰好执行 1 次（停止前就在跑的那一次），实际 %d 次：%+v", len(long), long)
	}
	if long[0].EndUnix <= stopSchedulingReturnedAt {
		t.Fatalf("StopScheduling 返回时在跑任务已经结束：用例没有证明它不等待在跑任务")
	}
	if len(short) == 0 {
		t.Fatal("短任务在停止前一次都没执行：场景前提不成立")
	}

	for _, e := range short {
		if e.StartUnix >= shutdownStart {
			t.Errorf("停止调度后短任务又执行了（%+v）：StopScheduling 没有先阻止新任务", e)
		}
		if e.StartUnix >= level1Start && e.StartUnix <= level1End {
			t.Errorf("模拟排空窗口内短任务仍在执行（%+v）：停止调度晚于排空", e)
		}
	}
	for _, e := range res.Execs {
		if e.CtxErr != "" {
			t.Errorf("任务 %s 的 ctx 被取消（%s）：停止调度不得取消在跑任务", e.Job, e.CtxErr)
		}
	}
	if long[0].EndUnix <= level1End {
		t.Fatalf("长任务在 Stop 调用前已经结束，用例没有证明 Stop 等待过在跑任务：任务结束 %d，排空结束 %d",
			long[0].EndUnix, level1End)
	}
	if delta := shutdownDone - long[0].EndUnix; delta < 0 || delta > int64(2*time.Second) {
		t.Errorf("Stop 应在在跑任务结束后及时返回，实际相对任务结束耗时 %v",
			time.Duration(delta))
	}

	if res.Notes["startAfterStop"] == "" {
		t.Error("停止之后 StartScheduling 必须返回 error：调度不可恢复")
	}
	if len(filterLogs(res.Logs, "定时调度已停止，不再触发新任务")) == 0 {
		t.Error("StopScheduling 没有执行：缺停止触发日志")
	}
	if len(filterLogs(res.Logs, "定时任务调度已停止")) == 0 {
		t.Error("Stop 没有输出完成日志")
	}
	if errs := res.errorLogs(); len(errs) != 0 {
		t.Errorf("正常停止流程不该有任何 Error，实际 %d 条：%+v", len(errs), errs)
	}
}
