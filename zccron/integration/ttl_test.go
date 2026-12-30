package integration

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/buexplain/zckg/zccron"
)

// 本文件证明任务锁 TTL 的推导口径与同名任务的对齐：
// 推导值 = clamp(周期/6, 30s, 10min)，周期取相邻触发的最短间隔、从固定参考时刻起扫，
// 因此与实例的启动时刻无关；同一任务名下的多条表达式共用一把锁，TTL 取各条推导值的最小值，
// 而且这个最小值真的用在运行期（外部能观察到 Redis 上那把锁的剩余 TTL）

// registerLogOf 从一批日志里取某任务的注册日志
func registerLogOf(t *testing.T, entries []logRecord, jobName string) logRecord {
	t.Helper()
	for _, l := range filterLogs(entries, "定时任务已注册") {
		if v, ok := l.Fields["jobName"]; ok && v == jobName {
			return l
		}
	}
	t.Fatalf("没有找到任务 %s 的注册日志：%+v", jobName, entries)
	return logRecord{}
}

// registerLogByExpression 从一批日志里取某任务某条表达式的注册日志
func registerLogByExpression(t *testing.T, entries []logRecord, jobName, expression string) logRecord {
	t.Helper()
	for _, l := range filterLogs(entries, "定时任务已注册") {
		if v, ok := l.Fields["jobName"]; ok && v == jobName {
			if e, ok := l.Fields["expression"]; ok && e == expression {
				return l
			}
		}
	}
	t.Fatalf("没有找到任务 %s 表达式 %s 的注册日志：%+v", jobName, expression, entries)
	return logRecord{}
}

func lockTTLOf(t *testing.T, l logRecord) string {
	t.Helper()
	ttl, ok := fieldOf(t, l, "lockTTL").(string)
	if !ok {
		t.Fatalf("注册日志的 lockTTL 应为字符串，实际 %T", fieldOf(t, l, "lockTTL"))
	}
	return ttl
}

// TestLockTTLDerivationMatchesFormula 默认口径 clamp(周期/6, 30s, 10min)，
// 周期取相邻两次触发的最短间隔。注册日志里的 lockTTL 就是调用方唯一能看到的口径
func TestLockTTLDerivationMatchesFormula(t *testing.T) {
	logs := &logCollector{}
	defer logs.install()()

	s, err := zccron.NewLocal(newPrefix(t))
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	t.Cleanup(func() { s.Stop() })

	cases := []struct {
		expression string
		want       string
		why        string
	}{
		{"* * * * * *", "30s", "1 秒周期 → 166ms，被下限 30s 兜住"},
		{"*/10 * * * * *", "30s", "10 秒周期 → 1.67s，被下限兜住"},
		{"@every 90s", "30s", "90 秒周期 → 15s，被下限兜住"},
		{"0 * * * * *", "30s", "1 分钟周期 → 10s，被下限兜住"},
		{"0 */3 * * * *", "30s", "3 分钟周期 → 30s，正好等于下限"},
		{"0 */4 * * * *", "40s", "4 分钟周期 → 40s，落在比例区间"},
		{"0 */6 * * * *", "1m0s", "6 分钟周期 → 1 分钟"},
		{"0 */7 * * * *", "40s", "取最短间隔：分钟 56→0 只有 4 分钟"},
		{"0 */11 * * * *", "50s", "取最短间隔：分钟 55→0 只有 5 分钟"},
		{"0 */30 * * * *", "5m0s", "30 分钟周期 → 5 分钟"},
		{"0 0 * * *", "10m0s", "日周期 → 4 小时，被上限 10 分钟压住"},
		{"0 0 1 1 *", "10m0s", "年周期 → 被上限压住"},
	}
	for i, tc := range cases {
		name := fmt.Sprintf("itDerive%d", i)
		if _, err := s.Register(zccron.Job{Name: name, Expression: tc.expression, Run: noop}); err != nil {
			t.Fatalf("注册 %s 失败: %v", tc.expression, err)
		}
		if got := lockTTLOf(t, registerLogOf(t, logs.snapshot(), name)); got != tc.want {
			t.Errorf("%s（%s）：lockTTL=%s，应为 %s", tc.expression, tc.why, got, tc.want)
		}
	}
}

// TestLockTTLIndependentOfStartTime 锁 TTL 必须与实例的启动时刻无关：
// 同一表达式在不同时刻构造的调度器算出同一个值，滚动发布期间新旧实例的
// "持锁者已死"判据才一致
func TestLockTTLIndependentOfStartTime(t *testing.T) {
	logs := &logCollector{}
	defer logs.install()()

	// `0 */11 * * * *` 的相邻间隔并不均匀：分钟 55→0 只有 5 分钟，其余都是 11 分钟。
	// 按启动时刻只扫未来几个间隔的实现，多数时刻会得到 11 分钟（TTL 1m50s），
	// 固定参考时刻扫满窗口则稳定取到最短的 5 分钟（TTL 50s）——固定值本身就是判据
	const expression = "0 */11 * * * *"
	newOne := func(jobName string) string {
		s, err := zccron.NewLocal(newPrefix(t))
		if err != nil {
			t.Fatalf("NewLocal: %v", err)
		}
		t.Cleanup(func() { s.Stop() })
		if _, err := s.Register(zccron.Job{Name: jobName, Expression: expression, Run: noop}); err != nil {
			t.Fatalf("Register: %v", err)
		}
		return lockTTLOf(t, registerLogOf(t, logs.snapshot(), jobName))
	}

	before := newOne("itStartBefore")
	time.Sleep(4 * time.Second)
	after := newOne("itStartAfter")

	if before != after {
		t.Errorf("同一表达式在不同时刻构造的调度器算出不同的锁 TTL：%s 与 %s", before, after)
	}
	if before != "50s" {
		t.Errorf("lockTTL=%s，应为 50s（最短间隔是分钟 55→0 的 5 分钟，除以 6）", before)
	}
}

// TestSameNameExpressionsAlignToShortestLockTTL 同名任务的多条表达式共用一把锁，
// TTL 取各条推导值的最小值，而且这个最小值真的用在运行期：
// 长周期那条（每小时到点一次，自己的推导值是上限 10 分钟）执行时，Redis 上那把锁的剩余 TTL 只有约 30 秒
func TestSameNameExpressionsAlignToShortestLockTTL(t *testing.T) {
	client := mustRedis(t)
	prefix := newPrefix(t)
	cleanPrefix(t, client, prefix)
	const jobName = "itAlignedTTL"
	lockKey := prefix + ":cjLock:" + jobName

	logs := &logCollector{}
	defer logs.install()()

	s, err := zccron.New(client, prefix)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// 长周期那条几秒后到点（按秒与分钟写死，每小时到点一次），短周期那条每 2 秒到点；
	// 长周期那条避开偶数秒，免得两条在同一秒抢锁、谁执行成了掷骰子
	target := time.Now().Add(4 * time.Second)
	if target.Second()%2 == 0 {
		target = target.Add(time.Second)
	}
	longExpr := fmt.Sprintf("%d %d * * * *", target.Second(), target.Minute())
	const shortExpr = "*/2 * * * * *"

	started := make(chan struct{})
	var once sync.Once
	longBody := func(context.Context) error {
		once.Do(func() { close(started) })
		time.Sleep(1500 * time.Millisecond)
		return nil
	}
	if _, err := s.Register(zccron.Job{Name: jobName, Expression: longExpr, Run: longBody}); err != nil {
		t.Fatalf("注册长周期表达式失败: %v", err)
	}
	if _, err := s.Register(zccron.Job{Name: jobName, Expression: shortExpr, Run: noop}); err != nil {
		t.Fatalf("注册短周期表达式失败: %v", err)
	}

	// 先注册的那条按自己的推导值记 10 分钟；第二条注册后把共享单元格压到 30 秒
	if got := lockTTLOf(t, registerLogOf(t, logs.snapshot(), jobName)); got != "10m0s" {
		t.Errorf("长周期那条的推导值应为 10m0s，实际 %s", got)
	}
	realigned := filterLogs(logs.snapshot(), "同名任务的锁 TTL 已按最短周期重新对齐")
	if len(realigned) != 1 {
		t.Fatalf("注册第二条表达式后应恰好重新对齐一次，实际 %d 条：%+v", len(realigned), realigned)
	}
	if got := fieldOf(t, realigned[0], "lockTTL"); got != "30s" {
		t.Errorf("重新对齐后的 lockTTL=%v，应为 30s", got)
	}
	shared := filterLogs(logs.snapshot(), "同一任务挂有多条定时表达式")
	if len(shared) != 1 {
		t.Fatalf("同名多条表达式应提示一次，实际 %d 条：%+v", len(shared), shared)
	}
	exprs, _ := fieldOf(t, shared[0], "expressions").(string)
	if !strings.Contains(exprs, longExpr) || !strings.Contains(exprs, shortExpr) {
		t.Errorf("提示里应同时列出两条表达式，实际 %q", exprs)
	}

	if err := s.StartScheduling(); err != nil {
		t.Fatalf("StartScheduling: %v", err)
	}
	select {
	case <-started:
	case <-time.After(20 * time.Second):
		t.Fatal("长周期那条在 20 秒内没到点：用例前提不成立")
	}

	pttl, err := client.PTTL(context.Background(), lockKey).Result()
	if err != nil {
		t.Fatalf("读任务锁剩余 TTL 失败: %v", err)
	}
	if pttl <= 0 {
		t.Fatalf("长周期那条执行时任务锁不在 Redis 上（pttl=%v）", pttl)
	}
	if pttl > 45*time.Second {
		t.Errorf("任务锁剩余 TTL=%v：同名任务没有按最短周期对齐（应约 30 秒，长周期那条自己的推导值是 10 分钟）", pttl)
	}
	s.Stop()

	// 另一个实例按相反顺序注册同一对表达式：对齐结果必须与注册顺序无关，
	// 且不需要再打一条"重新对齐"（共享单元格已经是最小值）
	other := &logCollector{}
	restore := other.install()
	s2, err := zccron.New(client, prefix)
	if err != nil {
		restore()
		t.Fatalf("第二个实例构造失败: %v", err)
	}
	if _, err := s2.Register(zccron.Job{Name: jobName, Expression: shortExpr, Run: noop}); err != nil {
		restore()
		t.Fatalf("第二个实例注册短周期表达式失败: %v", err)
	}
	if _, err := s2.Register(zccron.Job{Name: jobName, Expression: longExpr, Run: noop}); err != nil {
		restore()
		t.Fatalf("第二个实例注册长周期表达式失败: %v", err)
	}
	restore()
	s2.Stop()

	if got := lockTTLOf(t, registerLogByExpression(t, other.snapshot(), jobName, longExpr)); got != "30s" {
		t.Errorf("第二个实例里长周期那条的 lockTTL=%s，应为 30s：后注册的条目也必须用对齐后的最小值", got)
	}
	if again := filterLogs(other.snapshot(), "同名任务的锁 TTL 已按最短周期重新对齐"); len(again) != 0 {
		t.Errorf("共享单元格已经是最小值，不该再打重新对齐日志：%+v", again)
	}
}

// TestJobLockTTLPinsAcrossProcesses Job.LockTTL 的用途是消除多实例下的锁 TTL 分歧：
// 各实例注册的表达式集合不一致时，按周期推导出的 TTL 各不相同，而它们抢的是同一把锁。
// A 在同一任务名下挂秒级与小时级两条表达式（对齐到 30s），B 只挂小时级那条（推导为上限 10 分钟）：
//   - 不钉死：两个实例的 lockTTL 各说各话，Redis 上那把锁的剩余 TTL 取决于谁在持锁；
//   - 用 Job.LockTTL 钉死：两个实例的 lockTTL 一致，持锁期间 Redis 上的剩余 TTL 也落在钉死值附近
func TestJobLockTTLPinsAcrossProcesses(t *testing.T) {
	client := mustRedis(t)
	const (
		jobName    = "itPinnedAcrossProcesses"
		shortExpr  = "*/2 * * * * *"
		hourlyExpr = "0 0 * * * *"
		pinnedTTL  = 2 * time.Minute
		// 秒级那条持锁 1.5 秒：锁才来得及在 Redis 上被观察到
		shortRunMillis = 1500
	)

	type outcome struct {
		a, b instanceResult
		pttl time.Duration
	}
	run := func(t *testing.T, jobLockTTL time.Duration) outcome {
		prefix := newPrefix(t)
		cleanPrefix(t, client, prefix)
		base := instanceSpec{
			Scenario:     scenarioRun,
			RedisAddr:    redisAddr(),
			KeyPrefix:    prefix,
			JobName:      jobName,
			Expression:   hourlyExpr,
			DurationMs:   4000,
			JobLockTTLMs: int(jobLockTTL / time.Millisecond),
		}
		specA, specB := base, base
		specA.ID = "A"
		specA.SecondJobName = jobName
		specA.SecondExpression = shortExpr
		specA.SecondRunMillis = shortRunMillis
		specB.ID = "B"
		ia, ib := startInstance(t, specA), startInstance(t, specB)

		lockKey := prefix + ":cjLock:" + jobName
		waitFor(t, 10*time.Second, "秒级那条抢到锁", func() bool {
			n, err := client.Exists(context.Background(), lockKey).Result()
			return err == nil && n == 1
		})
		pttl, err := client.PTTL(context.Background(), lockKey).Result()
		if err != nil {
			t.Fatalf("读任务锁剩余 TTL 失败: %v", err)
		}
		return outcome{a: ia.wait(t), b: ib.wait(t), pttl: pttl}
	}

	derived := run(t, 0)
	if got := lockTTLOf(t, registerLogByExpression(t, derived.a.Logs, jobName, shortExpr)); got != "30s" {
		t.Errorf("不钉死时 A 的秒级那条 lockTTL=%s，应为 30s", got)
	}
	if got := lockTTLOf(t, registerLogByExpression(t, derived.b.Logs, jobName, hourlyExpr)); got != "10m0s" {
		t.Errorf("不钉死时 B 的小时级那条 lockTTL=%s，应为 10m0s：两个实例为同一把锁推导出了不同的 TTL", got)
	}
	if derived.pttl <= 0 || derived.pttl > 30*time.Second {
		t.Errorf("不钉死时 Redis 上锁的剩余 TTL=%v，应落在 (0, 30s]（此刻持锁的是 A 的秒级那条）", derived.pttl)
	}

	pinned := run(t, pinnedTTL)
	for _, tc := range []struct {
		who        string
		expression string
		logs       []logRecord
	}{
		{"A 的秒级那条", shortExpr, pinned.a.Logs},
		{"A 的小时级那条", hourlyExpr, pinned.a.Logs},
		{"B 的小时级那条", hourlyExpr, pinned.b.Logs},
	} {
		if got := lockTTLOf(t, registerLogByExpression(t, tc.logs, jobName, tc.expression)); got != "2m0s" {
			t.Errorf("钉死后 %s 的 lockTTL=%s，应为 2m0s：Job.LockTTL 没有在该实例上生效", tc.who, got)
		}
	}
	if pinned.pttl <= 30*time.Second || pinned.pttl > pinnedTTL {
		t.Errorf("钉死后 Redis 上锁的剩余 TTL=%v，应落在 (30s, %v]：钉死的值没有用到运行期", pinned.pttl, pinnedTTL)
	}
}
