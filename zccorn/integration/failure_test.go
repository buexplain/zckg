package integration

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/buexplain/zckg/zccorn"

	"github.com/redis/go-redis/v9"
)

// 本文件证明异常路径的收敛行为：Redis 故障只告警一次并补一条恢复日志、
// 持锁者停止续期时按 PTTL 判据只告警一次、任务 ctx 在失锁时以 ErrLockLost 取消。

// TestRedisOutageConvergesToOneAlarmAndOneRecovery Redis 不可用期间：
// 整段故障只告警一次、不执行任何任务；恢复后补一条 Info 且任务重新执行
func TestRedisOutageConvergesToOneAlarmAndOneRecovery(t *testing.T) {
	client := mustRedis(t)
	prefix := newPrefix(t)
	cleanPrefix(t, client, prefix)

	spec := instanceSpec{
		ID:         "O",
		Scenario:   scenarioOutage,
		RedisAddr:  redisAddr(),
		KeyPrefix:  prefix,
		JobName:    "itOutage",
		Expression: "* * * * * *",
		DurationMs: 5000,
	}
	res := startInstance(t, spec).wait(t)

	cutAt, healAt := res.Times["cutAt"], res.Times["healAt"]
	if cutAt == 0 || healAt <= cutAt {
		t.Fatalf("子进程没有交回故障窗口：%+v", res.Times)
	}

	// 故障期间不得有任何任务执行
	for _, e := range res.Execs {
		if e.StartUnix > cutAt && e.StartUnix < healAt {
			t.Errorf("Redis 不可用期间任务仍执行了（故障开始后 %v）", time.Duration(e.StartUnix-cutAt))
		}
	}

	failures := res.errorsWith("本次未执行（Redis 不可用？）")
	if len(failures) != 1 {
		t.Fatalf("整段 Redis 故障应只告警 1 次，实际 %d 条：%+v", len(failures), failures)
	}
	if failures[0].Unix < cutAt || failures[0].Unix > healAt {
		t.Errorf("故障告警的时间点不在故障窗口内（cut=%d alarm=%d heal=%d）", cutAt, failures[0].Unix, healAt)
	}

	recovers := filterLogs(res.Logs, "定时任务执行已恢复")
	if len(recovers) != 1 {
		t.Fatalf("恢复应只补 1 条日志，实际 %d 条：%+v", len(recovers), recovers)
	}
	if recovers[0].Level != slog.LevelInfo.String() {
		t.Errorf("恢复日志应为 Info 级别，实际 %s", recovers[0].Level)
	}
	if recovers[0].Unix < healAt {
		t.Error("恢复日志早于恢复动作：停摆时长会算错")
	}

	after := 0
	for _, e := range res.Execs {
		if e.StartUnix >= healAt {
			after++
		}
	}
	if after == 0 {
		t.Fatal("Redis 恢复后任务没有重新执行")
	}
}

// TestStuckPTTLDivisorChangesTheCriterion "什么算持锁者已死"由 WithStuckPTTLDivisor 决定：
// 判据是"外部锁的剩余 TTL < 实例自己的 lockTTL / 除数"。父进程写一把 40 秒后过期的外部锁，
// 实例只跑 5 秒，于是 PTTL 稳定落在 [35s,40s]：
//   - 默认除数 3 的阈值是 30s，PTTL 一直高于它，全程不得告警；
//   - 除数 2 的阈值是 45s，PTTL 一直低于它，必须恰好告警一次。
//
// 用"稳定落在两个阈值之间"而不是让 PTTL 自然衰减：衰减穿过阈值只有约 1 秒，
// 每秒一次的采样可能整个错过，判据就成了掷骰子
func TestStuckPTTLDivisorChangesTheCriterion(t *testing.T) {
	client := mustRedis(t)
	const (
		jobName   = "itPinnedHolder"
		lockTTLMs = 90000
		keyTTL    = 40 * time.Second
	)

	run := func(t *testing.T, divisor int) instanceResult {
		prefix := newPrefix(t)
		cleanPrefix(t, client, prefix)
		lockKey := prefix + ":cjLock:" + jobName
		if err := client.Set(context.Background(), lockKey, "foreign-holder", keyTTL).Err(); err != nil {
			t.Fatalf("写入外部锁失败: %v", err)
		}
		spec := instanceSpec{
			ID:         fmt.Sprintf("D%d", divisor),
			Scenario:   scenarioRun,
			RedisAddr:  redisAddr(),
			KeyPrefix:  prefix,
			JobName:    jobName,
			Expression: "* * * * * *",
			LockTTLMs:  lockTTLMs,
			StuckDiv:   divisor,
			DurationMs: 5000,
		}
		return startInstance(t, spec).wait(t)
	}

	calm := run(t, 3)
	if alarms := calm.errorsWith("持锁进程可能已停止续期"); len(alarms) != 0 {
		t.Errorf("PTTL 稳定在 35~40s、高于默认阈值 30s 时不该告警，实际 %d 条：%+v", len(alarms), alarms)
	}
	if len(calm.Execs) != 0 {
		t.Errorf("锁在别人手里时不该执行，实际执行 %d 次", len(calm.Execs))
	}
	if skips := calm.logsWith("跳过本次触发"); len(skips) != 1 {
		t.Errorf("未抢到锁应只留一条首次 Info，实际 %d 条：%+v", len(skips), skips)
	}

	strict := run(t, 2)
	alarms := strict.errorsWith("持锁进程可能已停止续期")
	if len(alarms) != 1 {
		t.Fatalf("除数 2 下 PTTL 低于 45s 必须告警、且同一段滞留只告警一次，实际 %d 条：%+v", len(alarms), alarms)
	}
	fieldOf(t, alarms[0], "jobName")
	fieldOf(t, alarms[0], "reason")
	fieldOf(t, alarms[0], "hint")
	pttl, err := time.ParseDuration(fieldOf(t, alarms[0], "lockPTTL").(string))
	if err != nil {
		t.Fatalf("解析告警里的 lockPTTL 失败: %v", err)
	}
	if pttl < 30*time.Second || pttl >= 45*time.Second {
		t.Errorf("告警时 lockPTTL=%v：应落在 [30s,45s)，正是只有除数 2 才成立的判据", pttl)
	}
}

// TestCrashedLockHolderAlarmsOnce 持锁进程被强杀后锁不再续期：
// 观察者进程在锁还健康时完全静默，PTTL 跌破阈值后恰好告警一次；
// 锁过期后观察者必须接管执行——崩溃后的停摆窗口以锁 TTL 为上限，不是永久停摆
func TestCrashedLockHolderAlarmsOnce(t *testing.T) {
	client := mustRedis(t)
	prefix := newPrefix(t)
	cleanPrefix(t, client, prefix)
	const (
		jobName = "itCrashedHolder"
		lockTTL = 6 * time.Second
	)
	lockKey := prefix + ":cjLock:" + jobName

	holder := instanceSpec{
		ID:         "holder",
		Scenario:   scenarioRun,
		RedisAddr:  redisAddr(),
		KeyPrefix:  prefix,
		JobName:    jobName,
		Expression: "* * * * * *",
		RunMillis:  20000,
		LockTTLMs:  int(lockTTL / time.Millisecond),
		DurationMs: 20000,
	}
	a := startInstance(t, holder)
	waitFor(t, 15*time.Second, "持锁进程抢到任务锁", func() bool {
		n, err := client.Exists(context.Background(), lockKey).Result()
		return err == nil && n == 1
	})

	observer := holder
	observer.ID = "observer"
	observer.RunMillis = 0
	observer.DurationMs = 12000
	b := startInstance(t, observer)

	// 持锁者还活着：观察者抢不到锁，但锁在正常续期，不该告警
	time.Sleep(3 * time.Second)
	killAt := time.Now().UnixNano()
	a.kill()
	a.waitKilled(t)

	res := b.wait(t)
	alarms := res.errorsWith("持锁进程可能已停止续期")
	if len(alarms) != 1 {
		t.Fatalf("持锁者崩溃后应恰好告警 1 次，实际 %d 条：%+v", len(alarms), alarms)
	}
	if alarms[0].Unix <= killAt {
		t.Errorf("告警出现在持锁者被杀之前（%v）：锁还在正常续期时就误报了",
			time.Duration(alarms[0].Unix-killAt))
	}
	if skips := res.logsWith("跳过本次触发"); len(skips) != 1 {
		t.Errorf("未抢到锁应只留一条首次 Info，实际 %d 条：%+v", len(skips), skips)
	}

	// 接管：持锁者被杀后锁最多再活一个 TTL，观察者在之后的下一拍必须真的执行
	if len(res.Execs) == 0 {
		t.Fatalf("持锁者崩溃、锁过期后观察者一次都没执行：崩溃变成了永久停摆：%+v", res.Logs)
	}
	for _, e := range res.Execs {
		if e.StartUnix <= killAt {
			t.Errorf("观察者在持锁者被杀之前就执行了（早 %v）：锁没有挡住它", time.Duration(killAt-e.StartUnix))
		}
	}
	// 停摆窗口 = 被杀时锁的剩余 TTL（≤ lockTTL）+ 等到下一拍（≤ 1s）；再留 2s 给调度与进程启动的零头
	if delay := time.Duration(res.Execs[0].StartUnix - killAt); delay > lockTTL+3*time.Second {
		t.Errorf("持锁者崩溃后 %v 观察者才接管，远超锁 TTL %v：停摆窗口不止一个 TTL", delay, lockTTL)
	}
}

// TestTaskContextCancelledWhenLockIsStolen 锁被别的进程抢走后，看门狗必须中止在跑任务，
// 且任务 ctx 的取消原因是 zccorn.ErrLockLost（调用方据此决定要不要继续写）
func TestTaskContextCancelledWhenLockIsStolen(t *testing.T) {
	client := mustRedis(t)
	prefix := newPrefix(t)
	cleanPrefix(t, client, prefix)
	const jobName = "itLockStolen"
	lockKey := prefix + ":cjLock:" + jobName

	spec := instanceSpec{
		ID:         "victim",
		Scenario:   scenarioRun,
		RedisAddr:  redisAddr(),
		KeyPrefix:  prefix,
		JobName:    jobName,
		Expression: "* * * * * *",
		LockTTLMs:  2000,
		WaitCtx:    true,
		DurationMs: 12000,
	}
	inst := startInstance(t, spec)
	waitFor(t, 15*time.Second, "任务抢到锁并开始执行", func() bool {
		n, err := client.Exists(context.Background(), lockKey).Result()
		return err == nil && n == 1
	})
	// 别的进程把锁抢走：键还在，但值已经不是本实例的 token
	if err := client.Set(context.Background(), lockKey, "someone-else", 30*time.Second).Err(); err != nil {
		t.Fatalf("抢走任务锁失败: %v", err)
	}

	res := inst.wait(t)
	if len(res.Execs) == 0 {
		t.Fatal("任务一次都没执行：场景前提不成立")
	}
	first := res.Execs[0]
	if !first.LostLock {
		t.Fatalf("任务 ctx 应以 zccorn.ErrLockLost 取消，实际 cause=%q ctxErr=%q", first.Cause, first.CtxErr)
	}
	if first.CtxErr == "" {
		t.Error("任务 ctx 应已被取消")
	}
	if len(filterLogs(res.Logs, "已不再保证独占任务锁")) == 0 {
		t.Error("失锁中止必须留一条带任务名的 Error：否则从告警上看不出哪个任务被中止了")
	}
}

// TestLostLockAbortsWithOneAlarmAndNoDuplicateFailure 锁被别的进程抢走后，任务体如实把
// ctx 的取消错误返回给 zccorn：告警必须恰好一条且带任务名，不得再重复记一条"执行失败"。
//
// 持锁超过最长时限（zclock 的 maxHold，24 小时硬编码、没有导出入口）走的是同一条
// ErrLockLost 分支，端到端造不出那个现场（要持锁 24 小时）；zccorn 对它的处理与
// "锁被抢走"完全共用，这里证明的就是共用的这部分
func TestLostLockAbortsWithOneAlarmAndNoDuplicateFailure(t *testing.T) {
	client := mustRedis(t)
	prefix := newPrefix(t)
	cleanPrefix(t, client, prefix)
	const jobName = "itLostLockLogs"
	lockKey := prefix + ":cjLock:" + jobName

	logs := &logCollector{}
	defer logs.install()()

	type outcome struct {
		ctxErr string
		cause  string
		lost   bool
	}
	results := make(chan outcome, 4)

	// 锁 TTL 压到 2 秒：看门狗每 TTL/3 续期一次，抢走锁后不到一秒就会判定失锁
	s, err := zccorn.New(client, prefix, zccorn.WithLockTTL(2*time.Second, 2*time.Second, 6))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := s.Register(zccorn.Job{
		Name:       jobName,
		Expression: "* * * * * *",
		Run: func(ctx context.Context) error {
			<-ctx.Done()
			results <- outcome{
				ctxErr: errText(ctx.Err()),
				cause:  fmt.Sprint(context.Cause(ctx)),
				lost:   errors.Is(context.Cause(ctx), zccorn.ErrLockLost),
			}
			return ctx.Err()
		},
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := s.StartScheduling(); err != nil {
		t.Fatalf("StartScheduling: %v", err)
	}
	waitFor(t, 15*time.Second, "任务抢到锁并开始执行", func() bool {
		n, err := client.Exists(context.Background(), lockKey).Result()
		return err == nil && n == 1
	})
	if err := client.Set(context.Background(), lockKey, "someone-else", 30*time.Second).Err(); err != nil {
		t.Fatalf("抢走任务锁失败: %v", err)
	}

	var got outcome
	select {
	case got = <-results:
	case <-time.After(15 * time.Second):
		t.Fatal("锁被抢走后任务 ctx 没有被取消：看门狗没有判定失锁")
	}
	s.Stop()

	if !got.lost {
		t.Errorf("任务 ctx 的取消原因应是 zccorn.ErrLockLost，实际 cause=%q ctxErr=%q", got.cause, got.ctxErr)
	}
	entries := logs.snapshot()
	alarms := filterLogs(entries, "已不再保证独占任务锁")
	if len(alarms) != 1 {
		t.Fatalf("失锁中止应恰好一条带任务名的 Error，实际 %d 条：%+v", len(alarms), alarms)
	}
	if v := fieldOf(t, alarms[0], "jobName"); v != jobName {
		t.Errorf("失锁告警 jobName=%v，应为 %s", v, jobName)
	}
	if dup := filterLogs(entries, "定时任务执行失败"); len(dup) != 0 {
		t.Errorf("失锁中止不得再记一条“执行失败”：%+v", dup)
	}
	if gaveUp := filterLogs(entries, "等待在跑定时任务退出超时"); len(gaveUp) != 0 {
		t.Errorf("任务体在 ctx 取消后立刻返回，Stop 不该放弃等待：%+v", gaveUp)
	}
}

// TestTaskErrorAndPanicRecovery 真实 cron 下，任务返回 error 必须逐次留一条执行失败日志；
// panic 必须由 cron.Recover 接住并逐次留一条恢复日志，且不能重复记成执行失败
func TestTaskErrorAndPanicRecovery(t *testing.T) {
	logs := &logCollector{}
	defer logs.install()()

	s, err := zccorn.NewLocal(newPrefix(t))
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	t.Cleanup(func() { s.Stop() })
	var errorRuns, panicRuns atomic.Int32
	if _, err := s.Register(zccorn.Job{
		Name:       "itTaskError",
		Expression: "* * * * * *",
		Run: func(context.Context) error {
			errorRuns.Add(1)
			return errors.New("boom from job")
		},
	}); err != nil {
		t.Fatalf("Register error job: %v", err)
	}
	if _, err := s.Register(zccorn.Job{
		Name:       "itTaskPanic",
		Expression: "* * * * * *",
		Run: func(context.Context) error {
			panicRuns.Add(1)
			panic("panic from job")
		},
	}); err != nil {
		t.Fatalf("Register panic job: %v", err)
	}
	if err := s.StartScheduling(); err != nil {
		t.Fatalf("StartScheduling: %v", err)
	}
	waitFor(t, 10*time.Second, "error 与 panic 任务都至少执行 2 次", func() bool {
		return errorRuns.Load() >= 2 && panicRuns.Load() >= 2
	})
	s.Stop()

	entries := logs.snapshot()
	failures := filterLogs(entries, "定时任务执行失败")
	if got, want := len(failures), int(errorRuns.Load()); got != want {
		t.Fatalf("每次任务 error 应恰好留一条执行失败日志：执行 %d 次，实际 %d 条", want, got)
	}
	for _, entry := range failures {
		if got := fieldOf(t, entry, "jobName"); got != "itTaskError" {
			t.Errorf("执行失败日志 jobName=%v，应为 itTaskError", got)
		}
		if got := fieldOf(t, entry, "error"); got != "boom from job" {
			t.Errorf("执行失败日志 error=%v，应为原始错误", got)
		}
	}
	panics := filterLogs(entries, "panic")
	if got, want := len(panics), int(panicRuns.Load()); got != want {
		t.Fatalf("每次任务 panic 应恰好留一条恢复日志：执行 %d 次，实际 %d 条", want, got)
	}
	for _, entry := range panics {
		if entry.Level != slog.LevelError.String() {
			t.Errorf("panic 恢复日志应为 Error，实际 %s", entry.Level)
		}
		if got := fmt.Sprint(entry.Fields["error"]); !strings.Contains(got, "panic from job") {
			t.Errorf("panic 恢复日志应带原始 panic 值，实际 error=%q", got)
		}
	}
}

// TestReleaseFailureWarnsAfterRealRedisDeleteHangs 真 Redis 前挡掉释放删除命令：
// zccorn 必须等释放预算结束后留一条 Warn，而不是无限等待或静默释放失败
func TestReleaseFailureWarnsAfterRealRedisDeleteHangs(t *testing.T) {
	client := mustRedis(t)
	prefix := newPrefix(t)
	cleanPrefix(t, client, prefix)
	const jobName = "itReleaseFailure"
	lockKey := prefix + ":cjLock:" + jobName

	logs := &logCollector{}
	defer logs.install()()
	var failRelease atomic.Bool
	proxy := newFaultProxy(t, redisAddr(), func(kind string) bool {
		return kind == kindDelete && failRelease.Load()
	})
	hc := redis.NewClient(&redis.Options{
		Addr:                  proxy.addr(),
		MaxRetries:            -1,
		ReadTimeout:           15 * time.Second,
		WriteTimeout:          15 * time.Second,
		DialTimeout:           2 * time.Second,
		ContextTimeoutEnabled: true,
	})
	t.Cleanup(func() { _ = hc.Close() })
	s, err := zccorn.New(hc, prefix, zccorn.WithStopTimeout(20*time.Second))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { s.Stop() })

	started := make(chan struct{})
	var once sync.Once
	if _, err := s.Register(zccorn.Job{
		Name:       jobName,
		Expression: "*/3 * * * * *",
		Run: func(context.Context) error {
			once.Do(func() { close(started) })
			failRelease.Store(true)
			return nil
		},
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := s.StartScheduling(); err != nil {
		t.Fatalf("StartScheduling: %v", err)
	}
	select {
	case <-started:
	case <-time.After(15 * time.Second):
		t.Fatal("任务没有开始执行")
	}
	warn := waitLog(t, logs, "释放任务锁未获确认", 20*time.Second)
	s.Stop()

	if warn.Level != slog.LevelWarn.String() {
		t.Errorf("释放未获确认应为 Warn，实际 %s", warn.Level)
	}
	if got := fieldOf(t, warn, "jobName"); got != jobName {
		t.Errorf("释放告警 jobName=%v，应为 %s", got, jobName)
	}
	if got := fieldOf(t, warn, "lockKey"); got != lockKey {
		t.Errorf("释放告警 lockKey=%v，应为 %s", got, lockKey)
	}
	if proxy.countKind(kindDelete) == 0 {
		t.Error("故障代理没有观察到释放删除命令：用例没有制造到真实释放失败")
	}
	if n, err := client.Exists(context.Background(), lockKey).Result(); err != nil {
		t.Fatalf("查任务锁失败: %v", err)
	} else if n != 1 {
		t.Error("删除命令被挂起时真 Redis 上应仍保留任务锁")
	}
}
