package zccron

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

	"github.com/buexplain/zckg/zclock"
)

// TestIrregularTicksAllRun 端到端验证：不等间隔表达式的相邻两个 tick 必须都真的
// 执行。09:00 与 08:00 若算出同一个标记，08:00 写下的标记（TTL 6h）会把 09:00 挡在
// SetNX 上——单实例也会少跑，日志却只有一条"本周期已由其它实例执行"的 Info
func TestIrregularTicksAllRun(t *testing.T) {
	client := testRedis(t)

	const jobName = "testIrregularTicksAllRun"
	var runCount atomic.Int32
	j := newTestJob(t, testJobSpec{
		jobName:    jobName,
		expression: "0 0 8,9,12,15,18 * * *",
		runCount:   &runCount,
	})
	cleanKeys(t, client, j.lockKey)
	t.Cleanup(func() { cleanKeys(t, client, j.lockKey) })
	resetSkipState(t, j.s, jobName)

	first := j.sched.Next(time.Date(2026, 11, 4, 0, 0, 0, 0, time.UTC))
	second := j.sched.Next(first)
	if first.Hour() != 8 || second.Hour() != 9 {
		t.Fatalf("用例前提不成立：相邻 tick 应为 08:00 与 09:00，实际 %v / %v", first, second)
	}

	ctx := context.Background()
	j.run(ctx, first)
	if got := runCount.Load(); got != 1 {
		t.Fatalf("08:00 应执行 1 次，实际 %d 次", got)
	}
	j.run(ctx, second)
	if got := runCount.Load(); got != 2 {
		t.Fatalf("09:00 是独立的一次触发，应执行（共 2 次），实际共 %d 次", got)
	}
	if j.s.skips.state(jobName, skipPeriodClaimed).isNoted() {
		t.Error("单实例顺序触发不应进入\"本周期已由其它实例执行\"的跳过状态")
	}
}

// TestOncePerPeriodAcrossInstances 同一任务在两台机器上执行时，
// 同一周期只能有一次真正执行。
//
// 两台机器用两个独立的 job 表示（同一 lockKey），触发时刻分别固定：
// A 在周期起点、B 晚 3 分钟 —— 此时 A 早已释放互斥锁（持锁时长=业务耗时），
// 挡住 B 的只可能是周期标记。三条断言都要成立：
//  1. A 执行后，B 在同周期内被跳过；
//  2. 删掉标记后 B 立刻恢复执行（证明挡住它的是标记，而不是锁还没释放）；
//  3. 单次触发耗时就等于业务耗时。
func TestOncePerPeriodAcrossInstances(t *testing.T) {
	client := testRedis(t)

	const jobName = "testOncePerPeriod"
	var runCount atomic.Int32
	machineA := newTestJob(t, testJobSpec{
		jobName:    jobName,
		expression: "0 30 9 * * *",
		lockTTL:    10 * time.Second,
		runCount:   &runCount,
	})
	machineB := machineA
	machineB.owner = "machineB"
	if machineA.lockKey != machineB.lockKey {
		t.Fatalf("两台机器（同一 keyPrefix + 同一任务名）必须抢同一把锁: %q vs %q", machineA.lockKey, machineB.lockKey)
	}
	cleanKeys(t, client, machineA.lockKey)

	fireA := dailyTick
	fireB := fireA.Add(3 * time.Minute) // 同一周期、A 已经跑完并释放锁
	keyA, _ := machineA.markerKey(fireA)
	keyB, _ := machineB.markerKey(fireB)
	if keyA != keyB {
		t.Fatalf("同一周期内两台机器必须算出同一个标记: A=%q B=%q", keyA, keyB)
	}

	ctx := context.Background()
	start := time.Now()
	machineA.run(ctx, fireA)
	elapsed := time.Since(start)
	if got := runCount.Load(); got != 1 {
		t.Fatalf("周期内第一次触发应执行 1 次，实际 %d 次", got)
	}

	machineB.run(ctx, fireB)
	if got := runCount.Load(); got != 1 {
		t.Fatalf("同一周期内第二台机器应被周期标记跳过，实际共执行 %d 次", got)
	}

	// 反向证伪：标记被删掉后，同一周期再触发必须真的执行
	if err := client.Del(ctx, keyA).Err(); err != nil {
		t.Fatalf("删除周期标记失败: %v", err)
	}
	machineB.run(ctx, fireB)
	if got := runCount.Load(); got != 2 {
		t.Fatalf("标记删除后同周期触发应恢复执行，实际共执行 %d 次", got)
	}

	// 持锁时长必须等于业务耗时：为了凑秒边界而 sleep 会让 1ms 的任务也占锁近 1 秒，
	// 这里用宽松上限钉住这个语义
	if elapsed > 500*time.Millisecond {
		t.Fatalf("单次触发耗时应等于业务耗时，实际 %v（≈950ms 说明为了凑秒边界 sleep 了）", elapsed)
	}
}

// TestDifferentSpellingsSharePeriodMarker 两台机器为同一任务注册写法不同、触发点完全相同
// 的表达式：周期标记按解析结果归一，A 跑完释放锁之后，B 只能被同一个标记挡下。
//
// 先跑 A 再跑 B（而不是并发）：此时锁已经释放，挡住 B 的只可能是周期标记——
// 标记若跟着写法走，B 会照常执行，断言立刻变红
func TestDifferentSpellingsSharePeriodMarker(t *testing.T) {
	client := testRedis(t)

	const jobName = "testSpelling"
	var runCount atomic.Int32
	machineA := newTestJob(t, testJobSpec{
		jobName:    jobName,
		expression: "*/2 * * * * *",
		lockTTL:    10 * time.Second,
		owner:      "machineA",
		runCount:   &runCount,
	})
	machineB := newTestJob(t, testJobSpec{
		jobName:    jobName,
		expression: "0-58/2 0-59 0-23 1-31 1-12 0-6",
		lockTTL:    10 * time.Second,
		owner:      "machineB",
		runCount:   &runCount,
	})

	start := time.Date(2026, 11, 4, 12, 0, 0, 0, time.UTC)
	tickA, tickB := machineA.sched.Next(start), machineB.sched.Next(start)
	if !tickA.Equal(tickB) {
		t.Fatalf("用例前提不成立：两条写法应算出同一个 tick，实际 %v / %v", tickA, tickB)
	}
	keyA, _ := machineA.markerKey(tickA)
	keyB, _ := machineB.markerKey(tickB)
	if keyA != keyB {
		t.Fatalf("写法不同但触发点相同的两台必须算出同一个标记: A=%q B=%q", keyA, keyB)
	}
	cleanKeys(t, client, machineA.lockKey, keyA)
	t.Cleanup(func() { cleanKeys(t, client, machineA.lockKey) })

	ctx := context.Background()
	machineA.run(ctx, tickA)
	if got := runCount.Load(); got != 1 {
		t.Fatalf("周期内第一次触发应执行 1 次，实际 %d 次", got)
	}
	machineB.run(ctx, tickB)
	if got := runCount.Load(); got != 1 {
		t.Fatalf("写法不同的另一台应被同一个周期标记跳过，实际共执行 %d 次", got)
	}

	// 反向证伪：标记删掉后 B 立刻恢复执行，证明挡住它的确实是标记
	if err := client.Del(ctx, keyA).Err(); err != nil {
		t.Fatalf("删除周期标记失败: %v", err)
	}
	machineB.run(ctx, tickB)
	if got := runCount.Load(); got != 2 {
		t.Fatalf("标记删除后同周期触发应恢复执行，实际共执行 %d 次", got)
	}
}

// TestLockHeldDoesNotConsumePeriodMarker 锁在别人手里时，本次触发必须既不执行、
// 也不消耗本周期的标记（顺序约束：先取锁、后写标记）。
//
// 这是"先锁后标记"唯一的可证伪点：把标记提到 Acquire 之前，本用例的第二条断言立刻
// 变红——否则这个顺序只写在注释里，没有任何用例守着。
//
// 最后一步是对照组：锁释放后同一 tick 必须能执行，证明"标记不存在"不是因为它压根
// 没被写入（那种情况下本用例同样会通过，等于空转）
func TestLockHeldDoesNotConsumePeriodMarker(t *testing.T) {
	client := testRedis(t)

	const jobName = "testLockHeldNoMarker"
	var runCount atomic.Int32
	j := newTestJob(t, testJobSpec{
		jobName:    jobName,
		expression: "0 30 9 * * *",
		lockTTL:    10 * time.Second,
		owner:      "machineB",
		runCount:   &runCount,
	})

	tick := dailyTick
	marker, _ := j.markerKey(tick)
	ctx := context.Background()
	cleanKeys(t, client, j.lockKey, marker)

	// 模拟"另一个实例正在执行这个任务"：锁 key 已被别人持有，
	// 于是 acquire 的 SET NX 必然失败、返回 (false, nil)
	if err := client.Set(ctx, j.lockKey, "other-instance", 10*time.Second).Err(); err != nil {
		t.Fatalf("预置任务锁失败: %v", err)
	}

	j.run(ctx, tick)
	if got := runCount.Load(); got != 0 {
		t.Fatalf("锁在别人手里时不应执行，实际执行 %d 次", got)
	}
	if n := client.Exists(ctx, marker).Val(); n != 0 {
		t.Fatalf("未抢到锁的触发不应写入周期标记 %q：那会把本该由持锁实例执行的本周期一起吞掉", marker)
	}

	// 对照组：锁释放后同一 tick 必须能执行（先锁后标记的正确实现才会写标记）
	if err := client.Del(ctx, j.lockKey).Err(); err != nil {
		t.Fatalf("删除预置锁失败: %v", err)
	}
	j.run(ctx, tick)
	if got := runCount.Load(); got != 1 {
		t.Fatalf("锁释放后同一周期应执行 1 次，实际 %d 次", got)
	}
	if n := client.Exists(ctx, marker).Val(); n != 1 {
		t.Fatalf("执行后本周期标记应已写入: %q", marker)
	}
}

// TestGatesInOrderAcrossInstances 端到端串起两道闸门，覆盖既有用例都测不到的组合：
//
//  1. 同一 tick 并发触发：互斥锁只放行一台；
//  2. 持锁的那台跑完已释放锁，此时再触发同一 tick：能挡住它的只剩周期标记
//     （既有用例靠"手工删标记"证明这一点，这里锁是自然释放的，更接近真实）；
//  3. 下一个 tick：两道闸门都不该再拦，必须执行。
//
// 第 2 步是"标记确实写下了、且没有随 Release 一起消失"的唯一证据。
// 若把 run 里的 SetNX 去掉，第 1 步仍然只有 1 次（靠锁），只有第 2 步会变红
func TestGatesInOrderAcrossInstances(t *testing.T) {
	client := testRedis(t)

	const (
		jobName    = "testGatesInOrder"
		expression = "0 30 9 * * *"
	)
	var runCount atomic.Int32
	machineA := newTestJob(t, testJobSpec{
		jobName:    jobName,
		expression: expression,
		lockTTL:    10 * time.Second,
		owner:      "machineA",
		runCount:   &runCount,
	})
	machineB := newTestJob(t, testJobSpec{
		jobName:    jobName,
		expression: expression,
		lockTTL:    10 * time.Second,
		owner:      "machineB",
		runCount:   &runCount,
	})

	tick := dailyTick
	nextTick := tick.Add(24 * time.Hour)
	marker, _ := machineA.markerKey(tick)
	nextMarker, _ := machineA.markerKey(nextTick)
	if marker == nextMarker {
		t.Fatalf("用例前提不成立：相邻两个周期必须是不同的标记")
	}
	ctx := context.Background()
	cleanKeys(t, client, machineA.lockKey, marker, nextMarker)

	// 第 1 步：同一 tick 并发触发，用起始屏障让两台尽可能同时开始
	var wg sync.WaitGroup
	start := make(chan struct{})
	for _, m := range []job{machineA, machineB} {
		wg.Add(1)
		go func(m job) {
			defer wg.Done()
			<-start
			m.run(ctx, tick)
		}(m)
	}
	close(start)
	wg.Wait()
	if got := runCount.Load(); got != 1 {
		t.Fatalf("同一 tick 并发触发应恰好执行 1 次，实际 %d 次", got)
	}
	if n := client.Exists(ctx, marker).Val(); n != 1 {
		t.Fatalf("执行后本周期标记应已写入: %q", marker)
	}

	// 第 2 步：第一台的 defer 已释放锁，此时锁是空的；同一 tick 再触发，
	// 抢锁必然成功，只能靠标记把它挡在 SetNX 上
	machineA.run(ctx, tick)
	if got := runCount.Load(); got != 1 {
		t.Fatalf("锁已释放后同一周期仍应被周期标记挡住，实际共执行 %d 次", got)
	}

	// 第 3 步：下一周期必须执行，标记不能越界挡住下一次
	machineA.run(ctx, nextTick)
	if got := runCount.Load(); got != 2 {
		t.Fatalf("下一个周期应执行 1 次（共 2 次），实际共 %d 次", got)
	}
	if n := client.Exists(ctx, nextMarker).Val(); n != 1 {
		t.Fatalf("执行后下一周期的标记应已写入: %q", nextMarker)
	}
}

// TestPeriodClaimedFeedsSkipState "本周期已由其它实例执行"这条路径必须真的进入
// 跳过状态。首次 Info 是这条分支唯一的外部可见证据，分支若忘了接线，
// 日志会无声消失而不会报错，只有状态本身才能证伪。
//
// 同时覆盖"成功不清状态"：认领成功后首次标志保留，进程生命周期内不会再输出
// 第二条，避免短周期交替时每成功一次就重新记一条
func TestPeriodClaimedFeedsSkipState(t *testing.T) {
	client := testRedis(t)

	const (
		jobName    = "testPeriodClaimedState"
		expression = "0 30 9 * * *"
	)
	var runCount atomic.Int32
	j := newTestJob(t, testJobSpec{
		jobName:    jobName,
		expression: expression,
		lockTTL:    10 * time.Second,
		runCount:   &runCount,
	})

	ctx := context.Background()
	tick := dailyTick
	marker, ttl := j.markerKey(tick)
	cleanKeys(t, client, j.lockKey, marker)
	resetSkipState(t, j.s, jobName)

	// 模拟"别的实例已经跑过本周期"：标记已存在，而锁是空的（本机抢锁必然成功）
	if err := client.Set(ctx, marker, "machineB", ttl).Err(); err != nil {
		t.Fatalf("预置周期标记失败: %v", err)
	}
	// 两种成因各存一份状态：预置一份 lock_busy，用来验证认领路径不去改写它
	j.s.skips.state(jobName, skipLockBusy).markNoted()

	j.run(ctx, tick)
	if got := runCount.Load(); got != 0 {
		t.Fatalf("本周期标记已被占时不应执行，实际执行 %d 次", got)
	}
	if !j.s.skips.state(jobName, skipPeriodClaimed).isNoted() {
		t.Fatal("\"本周期已由其它实例执行\"必须进入跳过状态，否则这条日志会被无声抹掉")
	}
	// 本机抢到了锁，认领路径不该碰 lock_busy 那份状态；抢锁成功也不清状态
	if !j.s.skips.state(jobName, skipLockBusy).isNoted() {
		t.Error("认领路径不该改写 lock_busy 的状态，应仍为\"首次已说过\"")
	}

	// 再触发同一 tick：仍被标记挡下，状态保持不变
	j.run(ctx, tick)
	if !j.s.skips.state(jobName, skipPeriodClaimed).isNoted() {
		t.Error("第二次跳过不该重新记一条首次 Info")
	}

	// 对照组：标记消失后本周期必须真的执行；成功不清状态
	if err := client.Del(ctx, marker).Err(); err != nil {
		t.Fatalf("删除周期标记失败: %v", err)
	}
	j.run(ctx, tick)
	if got := runCount.Load(); got != 1 {
		t.Fatalf("标记消失后应执行 1 次，实际 %d 次", got)
	}
	if !j.s.skips.state(jobName, skipPeriodClaimed).isNoted() {
		t.Error("认领成功不应清掉跳过状态：否则短周期交替时每次成功都会重新打一条首次 Info")
	}
}

// TestLocalRunMutexThenPeriodClaimed 端到端走一遍两道闸门：
// 任务执行期间（持锁）再次触发抢不到锁；任务结束后锁已释放，但同一周期的标记
// 仍把后续触发挡下；换到下一个周期才再执行一次。
// 同时钉住本地后端下健康持锁者不产生告警：进程内租约同样有 TTL 与看门狗续期，
// 观察者采到的 PTTL 落在 [2/3·TTL, TTL]，高于 lockTTL/3 的告警阈值
func TestLocalRunMutexThenPeriodClaimed(t *testing.T) {
	capture := captureLogs(t)
	const jobName = "testLocalRunMutex"

	var runs atomic.Int32
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	j := newTestJob(t, testJobSpec{
		jobName:    jobName,
		expression: "0 30 9 * * *",
		lockTTL:    10 * time.Second,
		local:      true,
	})
	j.fn = func(context.Context) error {
		runs.Add(1)
		started <- struct{}{}
		<-release
		return nil
	}

	ctx := context.Background()
	now := time.Now()
	done := make(chan struct{})
	go func() {
		defer close(done)
		j.run(ctx, now)
	}()
	<-started

	// 持锁期间再次触发：抢不到锁，不执行
	j.run(ctx, now)
	if got := runs.Load(); got != 1 {
		t.Fatalf("持锁期间不该有第二次执行，实际执行 %d 次", got)
	}

	close(release)
	<-done

	// 锁已释放，但本周期标记已写：同一 tick 再触发仍不执行
	j.run(ctx, now)
	if got := runs.Load(); got != 1 {
		t.Fatalf("同一周期只应执行 1 次，实际 %d 次", got)
	}

	// 换到下一个周期：锁可抢、标记落到另一个桶，执行
	j.run(ctx, now.Add(48*time.Hour))
	if got := runs.Load(); got != 2 {
		t.Fatalf("换周期后应执行第 2 次，实际 %d 次", got)
	}

	for _, entry := range capture.snapshot() {
		if entry.level == slog.LevelError {
			t.Fatalf("健康持锁者不该触发告警：%q %v", entry.msg, entry.fields)
		}
	}
}

// TestCancelledTriggerIsSilent 触发还没开始就被取消：静默放弃——不执行任务体、不打日志、
// 不清 Redis 故障态。zclock 对"ctx 已取消"与"锁在别人手里"都返回 (false, nil)，
// 不区分就会把取消误报成"未抢到锁"，并打一条虚假的"执行已恢复"
func TestCancelledTriggerIsSilent(t *testing.T) {
	capture := captureLogs(t)

	const jobName = "testCancelledTrigger"
	var runs atomic.Int32
	j := newTestJob(t, testJobSpec{
		jobName:    jobName,
		expression: "0 30 9 * * *",
		local:      true,
		runCount:   &runs,
	})
	j.s.failures.begin(jobName, stageLock, time.Now())
	capture.reset()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	j.run(ctx, time.Now())

	if got := runs.Load(); got != 0 {
		t.Fatalf("已取消的触发不得执行任务体，实际 %d 次", got)
	}
	capture.wantSilent(t, "已取消的触发不得打任何日志")
	if !inFailure(j.s, jobName) {
		t.Error("已取消的触发不得清掉 Redis 故障态：否则会打一条虚假的\"执行已恢复\"")
	}
}

// TestCallerCancelDuringGateIsSilent 调用方在闸门阶段取消：触发必须立刻、静默地放弃，
// 既不能被当成"没抢到锁"，也不能清掉 Redis 故障态
func TestCallerCancelDuringGateIsSilent(t *testing.T) {
	capture := captureLogs(t)
	s, locker := newStalledScheduler(t)

	const jobName = "testCancelInGate"
	var runs atomic.Int32
	if _, err := s.Register(Job{
		Name:       jobName,
		Expression: "0 30 9 * * *",
		Run:        func(context.Context) error { runs.Add(1); return nil },
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	s.failures.begin(jobName, stageLock, time.Now())
	entry := entryByName(t, s, jobName)
	capture.reset()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		entry.job.run(ctx, time.Now())
	}()
	select {
	case <-locker.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("触发没有进入取锁阶段，用例前提不成立")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("调用方取消后卡在闸门阶段的触发必须立刻放弃")
	}

	if got := runs.Load(); got != 0 {
		t.Fatalf("被取消的触发不得执行任务体，实际 %d 次", got)
	}
	capture.wantSilent(t, "调用方取消的触发不得打任何日志")
	if !inFailure(s, jobName) {
		t.Error("调用方取消不得清掉 Redis 故障态：否则会打一条虚假的\"执行已恢复\"")
	}
}

// TestGateTimeoutAlertsAsRedisFailure 闸门预算到期只有 Redis 卡死才等得到：触发必须放弃
// （不能挂住 cron 的触发 goroutine），并按故障告警一次——否则慢 Redis 会静默吞掉触发
func TestGateTimeoutAlertsAsRedisFailure(t *testing.T) {
	capture := captureLogs(t)
	s, locker := newStalledScheduler(t, WithGateTimeout(200*time.Millisecond))

	const jobName = "testGateTimeout"
	var runs atomic.Int32
	if _, err := s.Register(Job{
		Name:       jobName,
		Expression: "0 30 9 * * *",
		Run:        func(context.Context) error { runs.Add(1); return nil },
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	entry := entryByName(t, s, jobName)
	capture.reset()

	done := make(chan struct{})
	go func() {
		defer close(done)
		entry.job.run(context.Background(), time.Now())
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("闸门预算到期后触发必须放弃，不能挂住触发 goroutine")
	}
	<-locker.entered

	if got := runs.Load(); got != 0 {
		t.Fatalf("闸门预算到期的触发不得执行任务体，实际 %d 次", got)
	}
	log := capture.wantLog(t, slog.LevelError, "闸门预算到期应按 Redis 故障告警")
	if got := log.field(t, "stage"); got != stageLock {
		t.Errorf("stage 应为 %q，实际 %v", stageLock, got)
	}
	if !inFailure(s, jobName) {
		t.Error("闸门预算到期应进入 Redis 故障态")
	}
}

// TestRunningTaskSurvivesGateCancelAndStop 任务体一旦开始，闸门预算到期、调用方取消、
// 调度停止都不得打断它：已经在跑的任务尽力跑完，只有失锁才中止
func TestRunningTaskSurvivesGateCancelAndStop(t *testing.T) {
	s := newTestLocalScheduler(t, WithGateTimeout(200*time.Millisecond))

	const jobName = "testRunningSurvives"
	var runs atomic.Int32
	var cancelled atomic.Bool
	started := make(chan struct{})
	if _, err := s.Register(Job{
		Name:       jobName,
		Expression: "0 30 9 * * *",
		Run: func(ctx context.Context) error {
			close(started)
			time.Sleep(600 * time.Millisecond) // 远超闸门预算
			if ctx.Err() != nil {
				cancelled.Store(true)
			}
			runs.Add(1)
			return nil
		},
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	entry := entryByName(t, s, jobName)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		entry.job.run(ctx, time.Now())
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("任务体没有开始，用例前提不成立")
	}

	// 三种取消同时发生：闸门预算（200ms）到期、调用方取消、调度停止
	cancel()
	s.StopScheduling()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("任务体必须跑完")
	}

	if cancelled.Load() {
		t.Fatal("已经在跑的任务不得被闸门预算、调用方取消或调度停止打断")
	}
	if got := runs.Load(); got != 1 {
		t.Fatalf("任务体应跑完 1 次，实际 %d 次", got)
	}
}

// unreleasableLocker 每次都能取到锁、但 Release 永远拿不到确认。zclock 保留 token、
// 可换 ctx 重试，zccron 不重试——必须留痕，否则"锁没释放成功、任务却已停止"在日志上
// 看不出来。其余方法与 stalledLocker 同样取最小实现
type unreleasableLocker struct {
	releases      atomic.Int32
	releaseBudget atomic.Int64
}

func (l *unreleasableLocker) newLock(string, time.Duration) zclock.Locker { return l }

func (l *unreleasableLocker) Acquire(context.Context, time.Duration) bool { return true }

func (l *unreleasableLocker) AcquireWithError(context.Context, time.Duration) (bool, error) {
	return true, nil
}

func (l *unreleasableLocker) Context(parent context.Context) (context.Context, context.CancelFunc) {
	return parent, func() {}
}

func (l *unreleasableLocker) PTTL(context.Context) (time.Duration, error) { return 0, nil }

func (l *unreleasableLocker) Release(ctx context.Context) bool {
	l.releases.Add(1)
	if deadline, ok := ctx.Deadline(); ok {
		l.releaseBudget.Store(time.Until(deadline).Nanoseconds())
	}
	return false
}

// TestReleaseFailureIsLogged 任务跑完后锁没释放成功，必须留一条带 key 与 TTL 的 Warn：
// 它不是 Error（锁到期后自然释放，任务不会因此停摆），但 TTL 决定了其它实例多久才能接管
func TestReleaseFailureIsLogged(t *testing.T) {
	const jobName = "testReleaseFailureIsLogged"
	capture := captureLogs(t)

	locker := &unreleasableLocker{}
	s, err := newScheduler(testKeyPrefix, locker.newLock, localMarks, true)
	if err != nil {
		t.Fatalf("构造调度器失败: %v", err)
	}
	t.Cleanup(func() {
		localMarks.mu.Lock()
		localMarks.marks = make(map[string]time.Time)
		localMarks.mu.Unlock()
	})

	var runs atomic.Int32
	j := newTestJob(t, testJobSpec{jobName: jobName, expression: "0 30 9 * * *", runCount: &runs})
	j.s = s
	j.run(context.Background(), dailyTick)

	if got := runs.Load(); got != 1 {
		t.Fatalf("任务体应跑完 1 次，实际 %d 次", got)
	}
	if got := locker.releases.Load(); got != 1 {
		t.Fatalf("跑完应尝试释放锁 1 次，实际 %d 次", got)
	}
	entry := capture.wantLog(t, slog.LevelWarn, "释放未获确认必须留一条 Warn")
	if entry.msg != "释放任务锁未获确认，锁将在 TTL 到期后自然释放" {
		t.Errorf("Warn 文案不符，实际 %q", entry.msg)
	}
	if got := entry.field(t, "jobName"); got != jobName {
		t.Errorf("jobName=%v，应为 %s", got, jobName)
	}
	if got := entry.field(t, "lockKey"); got != j.lockKey {
		t.Errorf("lockKey=%v，应为 %s", got, j.lockKey)
	}
	if got := entry.field(t, "lockTTL"); got != "10s" {
		t.Errorf("lockTTL=%v，应为 10s：其它实例要等这么久才能接管", got)
	}
}

// TestTaskErrorIsLogged 任务体返回 error 时必须记一条带任务名与原始错误的 Error；
// 返回 nil 则不打任何日志
func TestTaskErrorIsLogged(t *testing.T) {
	const jobName = "testTaskErrorIsLogged"
	capture := captureLogs(t)

	j := newTestJob(t, testJobSpec{jobName: jobName, expression: "0 30 9 * * *", local: true})
	ctx := context.Background()
	j.run(ctx, dailyTick)
	capture.wantSilent(t, "任务体返回 nil 不该打日志")

	j.fn = func(context.Context) error { return errors.New("boom") }
	j.run(ctx, dailyTick.Add(24*time.Hour))
	entry := capture.wantLog(t, slog.LevelError, "任务体返回 error 必须记一条 Error")
	if entry.msg != "定时任务执行失败" {
		t.Errorf("Error 文案不符，实际 %q", entry.msg)
	}
	if got := entry.field(t, "jobName"); got != jobName {
		t.Errorf("jobName=%v，应为 %s", got, jobName)
	}
	if got := entry.field(t, "error"); got != "boom" {
		t.Errorf("error 字段应带原始错误，实际 %v", got)
	}
}

// TestTaskPanicIsRecovered 任务体 panic 不得拖垮调度：由 cron.Recover 兜住并经 slog 记一条
// Error，之后的周期照常触发；panic 不再被记成"执行失败"
func TestTaskPanicIsRecovered(t *testing.T) {
	const jobName = "testTaskPanicIsRecovered"
	capture := captureLogs(t)

	s := newTestLocalScheduler(t)
	var runs atomic.Int32
	if _, err := s.Register(Job{Name: jobName, Expression: "* * * * * *", Run: func(context.Context) error {
		runs.Add(1)
		panic("boom in job")
	}}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := s.StartScheduling(); err != nil {
		t.Fatalf("StartScheduling: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for runs.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	s.Stop()

	if got := runs.Load(); got < 2 {
		t.Fatalf("panic 之后调度器应继续触发，10 秒内应至少执行 2 次，实际 %d 次：%+v", got, capture.snapshot())
	}
	var panics, failures []capturedLog
	for _, entry := range capture.snapshot() {
		switch {
		case strings.Contains(entry.msg, "panic"):
			panics = append(panics, entry)
		case entry.msg == "定时任务执行失败":
			failures = append(failures, entry)
		}
	}
	if got := int(runs.Load()); len(panics) != got {
		t.Fatalf("每次任务体 panic 都应留下恰好一条恢复日志：执行 %d 次，实际 %d 条", got, len(panics))
	}
	for _, entry := range panics {
		if entry.level != slog.LevelError {
			t.Errorf("panic 恢复日志应为 Error 级别，实际 %v（文案 %q）", entry.level, entry.msg)
		}
		if !strings.Contains(fmt.Sprint(entry.fields["error"]), "boom in job") {
			t.Errorf("panic 恢复日志应带原始 panic 值，实际字段 %v", entry.fields)
		}
		if got := entry.field(t, "jobName"); got != jobName {
			t.Errorf("panic 恢复日志应带 jobName=%s，实际 %v", jobName, got)
		}
		if want := testKeyPrefix + ":cjLock:" + jobName; entry.field(t, "lockKey") != want {
			t.Errorf("panic 恢复日志应带 lockKey=%s，实际 %v", want, entry.field(t, "lockKey"))
		}
	}
	if len(failures) != 0 {
		t.Errorf("panic 已由恢复日志记录，不该再记一条“执行失败”：%+v", failures)
	}
}

// TestLockBusyClearsRedisFailure 锁被别的实例持有，说明 Redis 是通的：即使任务还没能执行，
// 也必须结束故障态并补一条恢复日志（停摆时长从首次失败算起）
func TestLockBusyClearsRedisFailure(t *testing.T) {
	const jobName = "testLockBusyClearsRedisFailure"
	capture := captureLogs(t)
	client := testRedis(t)

	j := newTestJob(t, testJobSpec{jobName: jobName, expression: "0 30 9 * * *", lockTTL: 10 * time.Second})
	cleanKeys(t, client, j.lockKey)
	t.Cleanup(func() { cleanKeys(t, client, j.lockKey) })
	resetFailure(t, j.s, jobName)
	resetSkipState(t, j.s, jobName)
	since := time.Now().Add(-time.Minute)
	if _, first := j.s.failures.begin(jobName, stageMarker, since); !first {
		t.Fatal("用例前提不成立：任务应能进入故障态")
	}

	ctx := context.Background()
	if err := client.Set(ctx, j.lockKey, "foreign-holder", 10*time.Second).Err(); err != nil {
		t.Fatalf("写入外部锁失败: %v", err)
	}
	j.run(ctx, dailyTick)

	if inFailure(j.s, jobName) {
		t.Error("锁被别的实例持有说明 Redis 是通的，故障态必须结束")
	}
	var recovered, skipped []capturedLog
	for _, entry := range capture.snapshot() {
		switch entry.msg {
		case "定时任务执行已恢复":
			recovered = append(recovered, entry)
		case "未抢到定时任务锁，跳过本次触发（持续跳过不再逐条记录）":
			skipped = append(skipped, entry)
		}
	}
	if len(recovered) != 1 {
		t.Fatalf("应恰好补 1 条恢复日志，实际 %d 条：%+v", len(recovered), capture.snapshot())
	}
	if recovered[0].level != slog.LevelInfo {
		t.Errorf("恢复日志应为 Info 级别，实际 %v", recovered[0].level)
	}
	if got := recovered[0].field(t, "stage"); got != stageMarker {
		t.Errorf("恢复日志的 stage 应是首次失败的阶段 %q，实际 %v", stageMarker, got)
	}
	outage, err := time.ParseDuration(recovered[0].field(t, "outage").(string))
	if err != nil || outage < time.Minute {
		t.Errorf("停摆时长应不短于 1 分钟，实际 %v", recovered[0].field(t, "outage"))
	}
	if len(skipped) != 1 || skipped[0].level != slog.LevelInfo {
		t.Errorf("未抢到锁应只留一条首次 Info，实际 %+v", skipped)
	}
	for _, entry := range capture.snapshot() {
		if entry.level == slog.LevelError {
			t.Errorf("Redis 正常、只是锁被别人持有，不该有 Error：%+v", entry)
		}
	}
}

// claimedAbortMarker 在 claim 回包瞬间执行 onClaim，用来复现"本周期已被认领"与
// 闸门取消/预算到期并发的竞态
type claimedAbortMarker struct {
	onClaim func(ctx context.Context)
}

func (m claimedAbortMarker) claim(ctx context.Context, _ string, _ string, _ time.Duration) (bool, error) {
	if m.onClaim != nil {
		m.onClaim(ctx)
	}
	return false, nil
}

// TestPeriodClaimedAbortedByStopIsSilent 调度停止与 claim 返回 (false, nil) 并发时：
// 与取锁、claimErr 两处闸门分支同口径，必须静默放弃——不打"本周期已由其它实例执行"
// 的跳过日志，也不误清 Redis 故障态
func TestPeriodClaimedAbortedByStopIsSilent(t *testing.T) {
	capture := captureLogs(t)

	const jobName = "testPeriodClaimedStop"
	var runs atomic.Int32
	j := newTestJob(t, testJobSpec{
		jobName:    jobName,
		expression: "0 30 9 * * *",
		local:      true,
		runCount:   &runs,
	})
	j.s.cfg.marker = claimedAbortMarker{onClaim: func(context.Context) { j.s.stopCancel() }}
	j.s.failures.begin(jobName, stageLock, time.Now())
	capture.reset()

	j.run(context.Background(), dailyTick)

	if got := runs.Load(); got != 0 {
		t.Fatalf("停止的触发不得执行任务体，实际 %d 次", got)
	}
	capture.wantSilent(t, "停止与 !claimed 并发时必须静默：不打跳过日志、不打虚假恢复日志")
	if !inFailure(j.s, jobName) {
		t.Error("停止与 !claimed 并发时不得清掉 Redis 故障态")
	}
}

// TestPeriodClaimedAfterGateTimeoutAlerts 闸门预算在 claim 回包前到期时：
// !claimed 分支必须按 Redis 故障告警，而不是静默吞掉触发
func TestPeriodClaimedAfterGateTimeoutAlerts(t *testing.T) {
	capture := captureLogs(t)

	const jobName = "testPeriodClaimedTimeout"
	var runs atomic.Int32
	j := newTestJob(t, testJobSpec{
		jobName:    jobName,
		expression: "0 30 9 * * *",
		local:      true,
		runCount:   &runs,
	})
	j.s.cfg.gateTimeout = 50 * time.Millisecond
	j.s.cfg.marker = claimedAbortMarker{onClaim: func(ctx context.Context) { <-ctx.Done() }}
	capture.reset()

	j.run(context.Background(), dailyTick)

	if got := runs.Load(); got != 0 {
		t.Fatalf("闸门预算到期的触发不得执行任务体，实际 %d 次", got)
	}
	entry := capture.wantLog(t, slog.LevelError, "预算到期与 !claimed 并发时应按 Redis 故障告警")
	if got := entry.field(t, "stage"); got != stageMarker {
		t.Errorf("stage 应为 %q，实际 %v", stageMarker, got)
	}
	if !inFailure(j.s, jobName) {
		t.Error("闸门预算到期应进入 Redis 故障态")
	}
}
