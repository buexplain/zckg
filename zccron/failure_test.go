package zccron

import (
	"errors"
	"log/slog"
	"testing"
	"time"
)

// TestFailuresTable 故障态表本身的三条语义：
//   - 同一段故障只判一次"首次"（否则每个周期一条 Error，告警通道会被限流）；
//   - 持续故障不刷新起点（否则恢复时算不出停摆时长）；
//   - end 只报告真正结束的那一段（否则恢复时会重复打一条）
func TestFailuresTable(t *testing.T) {
	table := failureTable{state: map[string]failure{}}
	start := time.Date(2026, 11, 4, 9, 30, 0, 0, time.UTC)

	cur, first := table.begin("job", stageLock, start)
	if !first || cur.stage != stageLock || !cur.since.Equal(start) {
		t.Fatalf("首次进入故障态应返回起点与阶段，got %+v first=%v", cur, first)
	}

	cur, first = table.begin("job", stageMarker, start.Add(time.Minute))
	if first {
		t.Fatal("同一段故障不该二次告警")
	}
	if !cur.since.Equal(start) {
		t.Errorf("持续故障不能刷新起点，否则恢复时算不出停摆时长: %v vs %v", cur.since, start)
	}
	if cur.stage != stageLock {
		t.Errorf("应保留首次失败的阶段，实际 %q", cur.stage)
	}

	got, recovered := table.end("job")
	if !recovered || !got.since.Equal(start) || got.stage != stageLock {
		t.Fatalf("end 应归还刚结束的那段故障，got %+v recovered=%v", got, recovered)
	}
	if _, recovered := table.end("job"); recovered {
		t.Fatal("已恢复后再次 end 不该报告恢复（会重复打一条）")
	}
}

// TestRedisFailureLoggedOnce 一段 Redis 故障只告警一次，恢复时补一条 Info。
// 两个入口（取锁、周期标记）共用同一份状态：同一段故障不该在两条路径上各告警一次
func TestRedisFailureLoggedOnce(t *testing.T) {
	const jobName = "testRedisFailureLoggedOnce"
	capture := captureLogs(t)
	j := newTestJob(t, testJobSpec{
		jobName:    jobName,
		expression: "0 30 9 * * *",
		lockTTL:    10 * time.Second,
	})
	resetFailure(t, j.s, jobName)

	lockErr := errors.New("redis: connection refused")
	j.logRedisFailure(stageLock, j.lockKey, lockErr)
	entry := capture.wantLog(t, slog.LevelError, "取锁失败必须告警：Redis 挂掉时定时任务会集体停摆")
	for _, key := range []string{"jobName", "stage", "expression", "lockKey", "since", "error"} {
		entry.field(t, key)
	}
	if got := entry.field(t, "stage"); got != stageLock {
		t.Errorf("stage 字段应为 %q，实际 %v", stageLock, got)
	}
	if got := entry.field(t, "error"); got != lockErr.Error() {
		t.Errorf("error 字段应带原始错误，实际 %v", got)
	}

	// 同一段故障的后续周期不再告警
	capture.reset()
	j.logRedisFailure(stageMarker, "some:marker:key", errors.New("boom"))
	capture.wantSilent(t, "同一段 Redis 故障只告警一次")

	// 恢复：补一条 Info，带上首次失败的阶段
	j.clearRedisFailure()
	recovered := capture.wantLog(t, slog.LevelInfo, "恢复时补一条 Info，让停摆有始有终")
	if got := recovered.field(t, "stage"); got != stageLock {
		t.Errorf("恢复日志的 stage 应是首次失败的阶段，实际 %v", got)
	}
	recovered.field(t, "outage")

	// 没有故障时结束不该打日志
	capture.reset()
	j.clearRedisFailure()
	capture.wantSilent(t, "不在故障态时不该打恢复日志")
}
