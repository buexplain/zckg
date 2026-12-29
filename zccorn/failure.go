package zccorn

import (
	"log/slog"
	"sync"
	"time"
)

// 定时任务因 Redis 出错而未执行的两个阶段
const (
	stageLock   = "取锁"
	stageMarker = "周期标记"
)

// failure 一段 Redis 故障：起点（停摆从哪刻算起）与首次失败的阶段
type failure struct {
	since time.Time
	stage string
}

// failureTable 各任务的故障态（key 为任务名）。
//
// 为什么要去重：cron 每个调度周期都会触发一次，Redis 长时间不可用时每个周期一条
// Error 就是告警风暴，所以只在"正常 → 故障"时告警一次，"故障 → 正常"时补一条恢复日志。
// 取锁与写标记两个入口共用同一份故障态：同一段故障不该在两个入口各告警一次
type failureTable struct {
	mu    sync.Mutex
	state map[string]failure
}

// begin 进入故障态，返回当前故障与"是否首次"。
// 持续故障不刷新起点：否则恢复时算不出停摆时长，且每个周期都会重发一次告警
func (t *failureTable) begin(jobName, stage string, now time.Time) (failure, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if cur, ok := t.state[jobName]; ok {
		return cur, false
	}
	cur := failure{since: now, stage: stage}
	t.state[jobName] = cur
	return cur, true
}

// end 离开故障态，返回刚结束的故障与"此前是否处于故障态"
func (t *failureTable) end(jobName string) (failure, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	cur, ok := t.state[jobName]
	if ok {
		delete(t.state, jobName)
	}
	return cur, ok
}

// logRedisFailure 记录一次"因 Redis 出错而未执行"：只在进入故障态时告警，
// 持续故障不再重复
func (j job) logRedisFailure(stage, key string, err error) {
	cur, first := j.s.failures.begin(j.name, stage, time.Now())
	if !first {
		return
	}
	slog.Default().Error("定时任务"+stage+"失败，本次未执行（Redis 不可用？）",
		"zckg", "zccorn",
		"jobName", j.name,
		"stage", stage,
		"expression", j.expression,
		"lockKey", key,
		"since", cur.since.Format(time.RFC3339),
		"error", err.Error(),
	)
}

// clearRedisFailure 在取锁与写周期标记都恢复正常时调用；从故障态恢复时补一条 Info，
// 带上停摆时长与首次失败的阶段——停摆了多久、卡在哪一步一目了然
func (j job) clearRedisFailure() {
	cur, recovered := j.s.failures.end(j.name)
	if !recovered {
		return
	}
	slog.Default().Info("定时任务执行已恢复",
		"zckg", "zccorn",
		"jobName", j.name,
		"stage", cur.stage,
		"outage", time.Since(cur.since).Truncate(time.Second).String(),
	)
}
