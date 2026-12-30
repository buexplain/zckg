package integration

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/buexplain/zckg/zccron"
)

// 本文件证明多实例下的两道闸门：任务级单飞与周期幂等。
// 实例都是真实进程（各自 New + StartScheduling 自己的调度器），经同一个 Redis 协同。

// TestCrossProcessExactlyOncePerPeriod 两个进程同跑一个每 5 秒触发的任务：
// 每个周期恰好执行一次——既不重复（同一 tick 窗口内只有一次执行），
// 也不漏（相邻 tick 窗口之间没有空档），两个实例都确实参与了竞争。
//
// 断言按 tick 窗口（5 秒一档）归并而不是按"两次执行隔了多久"：执行时刻会被
// 进程启动与调度延迟挪动几百毫秒，按间隔判会把"上个 tick 延迟、下个 tick 准时"
// 误判成重复
func TestCrossProcessExactlyOncePerPeriod(t *testing.T) {
	client := mustRedis(t)
	prefix := newPrefix(t)
	cleanPrefix(t, client, prefix)
	const (
		jobName = "itExactlyOnce"
		tickSec = 5
	)

	spec := instanceSpec{
		Scenario:   scenarioRun,
		RedisAddr:  redisAddr(),
		KeyPrefix:  prefix,
		JobName:    jobName,
		Expression: "*/5 * * * * *",
		DurationMs: 12000,
	}
	specA, specB := spec, spec
	specA.ID, specB.ID = "A", "B"

	a := startInstance(t, specA)
	b := startInstance(t, specB)

	// 运行中快照：周期幂等标记必须真实落在 Redis 上，且带过期时间
	waitFor(t, 10*time.Second, "周期幂等标记落到 Redis", func() bool {
		return len(scanKeys(t, client, prefix+":cjLock:"+jobName+":ran:*")) > 0
	})
	markers := scanKeys(t, client, prefix+":cjLock:"+jobName+":ran:*")
	if len(markers) == 0 {
		t.Fatal("运行中 Redis 上没有任何周期标记：周期幂等没有落到共享存储上")
	}
	for _, key := range markers {
		ttl, err := client.PTTL(context.Background(), key).Result()
		if err != nil {
			t.Fatalf("读周期标记 %s 的 TTL 失败: %v", key, err)
		}
		if ttl <= 0 {
			t.Errorf("周期标记 %s 没有过期时间（ttl=%v）：标记会无限增长", key, ttl)
		}
	}

	ra, rb := a.wait(t), b.wait(t)
	all := mergeExecs(ra, rb)
	perTick := map[int64][]execRecord{}
	for _, e := range all {
		window := e.StartUnix / int64(tickSec*time.Second)
		perTick[window] = append(perTick[window], e)
	}
	if len(perTick) < 2 {
		t.Fatalf("12 秒窗口内应至少覆盖 2 个周期，实际 %d 个：%+v", len(perTick), all)
	}
	lo, hi := all[0].StartUnix/int64(tickSec*time.Second), all[len(all)-1].StartUnix/int64(tickSec*time.Second)
	for window := lo; window <= hi; window++ {
		got := perTick[window]
		if len(got) != 1 {
			t.Errorf("周期窗口 %d 应恰好执行 1 次，实际 %d 次：%+v", window, len(got), got)
		}
	}

	// 两个实例都必须留下参与过竞争的证据：执行过，或记过首次跳过
	for _, r := range []instanceResult{ra, rb} {
		if len(r.Execs) == 0 && len(r.logsWith("跳过本次触发")) == 0 {
			t.Errorf("实例 %s 既没执行也没留下跳过日志：它没有参与竞争", r.ID)
		}
		// 稳态竞争不该有任何告警
		if errs := r.errorLogs(); len(errs) != 0 {
			t.Errorf("实例 %s 在稳态竞争下输出了 %d 条 Error：%+v", r.ID, len(errs), errs)
		}
		// 每任务每成因至多一条首次 Info：持续跳过不逐条记录
		if skips := r.logsWith("跳过本次触发"); len(skips) > 2 {
			t.Errorf("实例 %s 输出了 %d 条跳过日志：两种成因各至多一条首次 Info，实际 %+v", r.ID, len(skips), skips)
		}
	}

	// 全部实例停止后任务锁必须已经释放，而不是等 TTL 自然过期
	if n, err := client.Exists(context.Background(), prefix+":cjLock:"+jobName).Result(); err != nil {
		t.Fatalf("查任务锁失败: %v", err)
	} else if n != 0 {
		t.Error("所有实例停止后任务锁仍在 Redis 上：锁没有跑完立刻释放")
	}
}

// TestCrossProcessSingleFlightWhileTaskRuns 两个进程同跑一个耗时 2.5 秒、每 2 秒触发的任务：
// 任意时刻只有一个实例在执行（跨进程互斥），持锁时长就是业务耗时（跑完立刻释放），
// 且执行延迟跨过桶边界也不会让同一 tick 被执行两次
func TestCrossProcessSingleFlightWhileTaskRuns(t *testing.T) {
	client := mustRedis(t)
	prefix := newPrefix(t)
	cleanPrefix(t, client, prefix)
	const (
		jobName   = "itSingleFlight"
		runMillis = 2500
	)

	spec := instanceSpec{
		Scenario:   scenarioRun,
		RedisAddr:  redisAddr(),
		KeyPrefix:  prefix,
		JobName:    jobName,
		Expression: "*/2 * * * * *",
		RunMillis:  runMillis,
		DurationMs: 10000,
	}
	specA, specB := spec, spec
	specA.ID, specB.ID = "A", "B"

	// 两个实例必须同时在跑：先都拉起来，再一起等结果
	a, b := startInstance(t, specA), startInstance(t, specB)
	ra, rb := a.wait(t), b.wait(t)
	all := mergeExecs(ra, rb)
	if len(all) < 2 {
		t.Fatalf("10 秒窗口内应至少执行 2 次，实际 %d 次：%+v", len(all), all)
	}

	want := time.Duration(runMillis) * time.Millisecond
	for i, e := range all {
		took := time.Duration(e.DurationNanos)
		if took < want {
			t.Errorf("第 %d 次执行（%s）只跑了 %v，短于业务耗时 %v", i+1, e.Instance, took, want)
		}
		// 持锁时长就是业务耗时：多出来的只该是调度与释放的零头，不是凑秒边界
		if took > want+time.Second {
			t.Errorf("第 %d 次执行（%s）跑了 %v，远超业务耗时 %v：持锁时长不是业务耗时", i+1, e.Instance, took, want)
		}
		if e.CtxErr != "" {
			t.Errorf("第 %d 次执行（%s）的任务 ctx 被取消（%s）：正常持锁期间不该取消", i+1, e.Instance, e.CtxErr)
		}
	}
	for i := 1; i < len(all); i++ {
		if all[i].StartUnix < all[i-1].EndUnix {
			t.Errorf("两个实例同时在跑：%s 的执行区间 [%d,%d] 与 %s 的 [%d,%d] 重叠",
				all[i-1].Instance, all[i-1].StartUnix, all[i-1].EndUnix,
				all[i].Instance, all[i].StartUnix, all[i].EndUnix)
		}
	}
	// 同一 tick 至多一次：按 2 秒一档的 tick 窗口归并。
	// 长任务会吞掉后续触发，所以这里只要求"不重复"，不要求窗口连续
	perTick := map[int64][]execRecord{}
	for _, e := range all {
		window := e.StartUnix / int64(2*time.Second)
		perTick[window] = append(perTick[window], e)
	}
	for window, got := range perTick {
		if len(got) > 1 {
			t.Errorf("tick 窗口 %d 执行了 %d 次：同一周期被两个实例各跑了一遍：%+v", window, len(got), got)
		}
	}

	// 至少有一个实例被挡下过：单飞是被闸门挡出来的，不是两个实例恰好错开
	skipped := len(ra.logsWith("跳过本次触发")) + len(rb.logsWith("跳过本次触发"))
	if skipped == 0 {
		t.Error("没有任何实例记录到跳过：两个实例从未真正竞争过同一把锁")
	}
}

// TestTaskOutlivesLockTTLViaRenewal 任务耗时超过锁 TTL 时必须靠看门狗续期跑完：
// 持锁期间锁仍在 Redis 上、剩余 TTL 始终不超过 lockTTL（没有为长任务放大 TTL），
// 任务体不被取消、耗时就是业务耗时；期间到点的其它 tick 被锁挡下且不算异常
func TestTaskOutlivesLockTTLViaRenewal(t *testing.T) {
	client := mustRedis(t)
	prefix := newPrefix(t)
	cleanPrefix(t, client, prefix)
	const (
		jobName   = "itRenewal"
		lockTTL   = 2 * time.Second
		runMillis = 5000
	)
	lockKey := prefix + ":cjLock:" + jobName

	spec := instanceSpec{
		ID:         "R",
		Scenario:   scenarioRun,
		RedisAddr:  redisAddr(),
		KeyPrefix:  prefix,
		JobName:    jobName,
		Expression: "* * * * * *",
		LockTTLMs:  int(lockTTL / time.Millisecond),
		RunMillis:  runMillis,
		DurationMs: 12000,
	}
	inst := startInstance(t, spec)

	// 运行中采样：任务已持锁超过一个 TTL，锁仍在、剩余 TTL 仍不超过 lockTTL
	waitFor(t, 15*time.Second, "任务抢到锁", func() bool {
		n, err := client.Exists(context.Background(), lockKey).Result()
		return err == nil && n == 1
	})
	time.Sleep(3 * time.Second)
	if pttl, err := client.PTTL(context.Background(), lockKey).Result(); err != nil {
		t.Fatalf("读任务锁剩余 TTL 失败: %v", err)
	} else if pttl <= 0 || pttl > lockTTL {
		t.Errorf("任务已持锁超过一个 TTL，锁的剩余 TTL=%v 应仍在 (0, %v]：要么锁丢了，要么为长任务放大了 TTL", pttl, lockTTL)
	}

	res := inst.wait(t)
	execs := res.Execs
	if len(execs) < 2 {
		t.Fatalf("12 秒窗口内 5 秒的任务应至少执行 2 次，实际 %d 次：%+v", len(execs), execs)
	}
	want := time.Duration(runMillis) * time.Millisecond
	for i, e := range execs {
		if took := time.Duration(e.DurationNanos); took < want {
			t.Errorf("第 %d 次执行只跑了 %v，短于业务耗时 %v", i+1, took, want)
		}
		if e.CtxErr != "" {
			t.Errorf("第 %d 次执行的 ctx 被取消（%s）：续期正常时持锁超过 TTL 不得中止任务", i+1, e.CtxErr)
		}
	}
	for i := 1; i < len(execs); i++ {
		if execs[i].StartUnix < execs[i-1].EndUnix {
			t.Errorf("第 %d 次执行与第 %d 次重叠：续期没有挡住下一拍", i+1, i)
		}
	}
	if errs := res.errorLogs(); len(errs) != 0 {
		t.Errorf("正常续期不该有任何 Error，实际 %d 条：%+v", len(errs), errs)
	}
}

// TestDifferentlySpelledExpressionsShareMarker 两个进程为同一任务注册写法完全不同、触发点
// 完全相同的两条表达式：周期标记按解析结果归一，两个实例共用同一把标记。
//
// 三层断言：同一 tick 窗口内合计只执行一次；两个实例都真的参与了竞争；运行期间 Redis 上
// 出现过的标记 key 只带一个归一调度片段——写法若跟着标记走，两个实例会各写各的片段
func TestDifferentlySpelledExpressionsShareMarker(t *testing.T) {
	client := mustRedis(t)
	prefix := newPrefix(t)
	cleanPrefix(t, client, prefix)
	const (
		jobName = "itSpelling"
		tickSec = 2
	)

	spec := instanceSpec{
		Scenario:   scenarioRun,
		RedisAddr:  redisAddr(),
		KeyPrefix:  prefix,
		JobName:    jobName,
		Expression: "TZ=UTC */2 * * * * *",
		DurationMs: 10000,
	}
	specA, specB := spec, spec
	specA.ID, specB.ID = "A", "B"
	// 步长、范围、逐字段取满，再换一种等价时区前缀：与 A 没有一个字段写法相同，触发点一模一样
	specB.Expression = "CRON_TZ=UTC 0-58/2 0-59 0-23 1-31 1-12 0-6"

	a, b := startInstance(t, specA), startInstance(t, specB)

	// 运行期间持续收集出现过的归一调度片段：等第一个标记出现（证明实例真的跑起来了），
	// 再收集到实例收尾
	segments := map[string]struct{}{}
	pattern := prefix + ":cjLock:" + jobName + ":ran:*"
	collect := func() {
		for _, key := range scanKeys(t, client, pattern) {
			segments[markerSegment(t, key)] = struct{}{}
		}
	}
	waitFor(t, 15*time.Second, "周期标记落到 Redis", func() bool {
		collect()
		return len(segments) > 0
	})
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		collect()
		time.Sleep(200 * time.Millisecond)
	}

	ra, rb := a.wait(t), b.wait(t)
	all := mergeExecs(ra, rb)
	if len(all) < 2 {
		t.Fatalf("10 秒窗口内应至少执行 2 次，实际 %d 次：%+v", len(all), all)
	}
	perTick := map[int64][]execRecord{}
	for _, e := range all {
		window := e.StartUnix / int64(tickSec*time.Second)
		perTick[window] = append(perTick[window], e)
	}
	for window, got := range perTick {
		if len(got) > 1 {
			t.Errorf("tick 窗口 %d 执行了 %d 次：写法不同的两个实例各写各的周期标记：%+v", window, len(got), got)
		}
	}
	if len(segments) != 1 {
		t.Errorf("运行期间出现过 %d 种归一调度片段，应只有 1 种：%v", len(segments), segments)
	}
	for _, r := range []instanceResult{ra, rb} {
		if len(r.Execs) == 0 && len(r.logsWith("跳过本次触发")) == 0 {
			t.Errorf("实例 %s 既没执行也没留下跳过日志：它没有参与竞争", r.ID)
		}
		if errs := r.errorLogs(); len(errs) != 0 {
			t.Errorf("实例 %s 在稳态竞争下输出了 %d 条 Error：%+v", r.ID, len(errs), errs)
		}
	}
}

// TestCustomIDsStillShareCrossProcessGates 自定义 JobID 只作为进程内句柄：
// 两个进程用不同 ID 注册同名同调度任务时，仍必须共用任务锁与周期标记，每周期只执行一次
func TestCustomIDsStillShareCrossProcessGates(t *testing.T) {
	client := mustRedis(t)
	prefix := newPrefix(t)
	cleanPrefix(t, client, prefix)
	const (
		jobName = "itCustomIDGates"
		tickSec = 2
	)

	spec := instanceSpec{
		Scenario:   scenarioRun,
		RedisAddr:  redisAddr(),
		KeyPrefix:  prefix,
		JobName:    jobName,
		Expression: "*/2 * * * * *",
		DurationMs: 10000,
	}
	specA, specB := spec, spec
	specA.ID, specA.JobID = "A", "biz-a"
	specB.ID, specB.JobID = "B", "biz-b"

	a, b := startInstance(t, specA), startInstance(t, specB)
	ra, rb := a.wait(t), b.wait(t)
	all := mergeExecs(ra, rb)
	if len(all) < 2 {
		t.Fatalf("10 秒窗口内应至少执行 2 次，实际 %d 次：%+v", len(all), all)
	}
	perTick := map[int64][]execRecord{}
	for _, e := range all {
		window := e.StartUnix / int64(tickSec*time.Second)
		perTick[window] = append(perTick[window], e)
	}
	for window, got := range perTick {
		if len(got) != 1 {
			t.Errorf("tick 窗口 %d 应恰好执行 1 次，实际 %d 次：自定义 ID 绕过了跨进程闸门：%+v", window, len(got), got)
		}
	}
	for _, r := range []instanceResult{ra, rb} {
		if len(r.Execs) == 0 && len(r.logsWith("跳过本次触发")) == 0 {
			t.Errorf("实例 %s 既没执行也没留下跳过日志：它没有参与竞争", r.ID)
		}
		if errs := r.errorLogs(); len(errs) != 0 {
			t.Errorf("实例 %s 在稳态竞争下输出了 %d 条 Error：%+v", r.ID, len(errs), errs)
		}
	}
}

// TestDifferentExpressionsDoNotBlockEachOther 同一任务的两条不同表达式分给两个进程：
// 周期标记按表达式隔离，谁也挡不住谁；两条表达式都必须在窗口内执行过
func TestDifferentExpressionsDoNotBlockEachOther(t *testing.T) {
	client := mustRedis(t)
	prefix := newPrefix(t)
	cleanPrefix(t, client, prefix)
	const jobName = "itTwoExpressions"

	specA := instanceSpec{
		ID:         "A",
		Scenario:   scenarioRun,
		RedisAddr:  redisAddr(),
		KeyPrefix:  prefix,
		JobName:    jobName,
		Expression: "*/4 * * * * *",
		DurationMs: 6000,
	}
	specB := specA
	specB.ID = "B"
	specB.Expression = "2-59/4 * * * * *"

	a, b := startInstance(t, specA), startInstance(t, specB)
	ra, rb := a.wait(t), b.wait(t)
	for _, r := range []instanceResult{ra, rb} {
		if len(r.Execs) == 0 {
			t.Errorf("实例 %s 一次都没执行：被另一条表达式的周期标记挡掉了", r.ID)
		}
		if claimed := r.logsWith("本周期已由其它实例执行"); len(claimed) != 0 {
			t.Errorf("实例 %s 被判成本周期已由其它实例执行：不同表达式的周期标记串了：%+v", r.ID, claimed)
		}
	}
}

// TestLocalSchedulersShareProcessScope NewLocal 的锁与周期标记都是进程级共享的：
// 同进程内两个同 keyPrefix 的调度器，同一周期只执行一次；keyPrefix 不同则互不相干
func TestLocalSchedulersShareProcessScope(t *testing.T) {
	prefix := newPrefix(t)
	other := prefix + "-other"

	var mu sync.Mutex
	shared := map[int64]int{}
	isolated := map[int64]int{}
	participants := map[string]int{}
	s1Run := func(context.Context) error {
		mu.Lock()
		shared[time.Now().Unix()]++
		participants["s1"]++
		mu.Unlock()
		return nil
	}
	s2Run := func(context.Context) error {
		mu.Lock()
		shared[time.Now().Unix()]++
		participants["s2"]++
		mu.Unlock()
		return nil
	}
	isolatedRun := func(context.Context) error {
		mu.Lock()
		isolated[time.Now().Unix()]++
		mu.Unlock()
		return nil
	}

	s1, err := zccron.NewLocal(prefix)
	if err != nil {
		t.Fatalf("第 1 个本地调度器构造失败: %v", err)
	}
	s2, err := zccron.NewLocal(prefix)
	if err != nil {
		t.Fatalf("第 2 个本地调度器构造失败: %v", err)
	}
	s3, err := zccron.NewLocal(other)
	if err != nil {
		t.Fatalf("第 3 个本地调度器构造失败: %v", err)
	}
	if _, err := s1.Register(zccron.Job{Name: "itLocalShared", Expression: "* * * * * *", Run: s1Run}); err != nil {
		t.Fatalf("第 1 个本地调度器注册失败: %v", err)
	}
	if _, err := s2.Register(zccron.Job{Name: "itLocalShared", Expression: "* * * * * *", Run: s2Run}); err != nil {
		t.Fatalf("第 2 个本地调度器注册失败: %v", err)
	}
	if _, err := s3.Register(zccron.Job{Name: "itLocalShared", Expression: "* * * * * *", Run: isolatedRun}); err != nil {
		t.Fatalf("第 3 个本地调度器注册失败: %v", err)
	}
	if err := s1.StartScheduling(); err != nil {
		t.Fatalf("第 1 个本地调度器 StartScheduling 失败: %v", err)
	}
	if err := s3.StartScheduling(); err != nil {
		t.Fatalf("第 3 个本地调度器 StartScheduling 失败: %v", err)
	}
	waitFor(t, 5*time.Second, "第 1 个本地调度器执行", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return participants["s1"] > 0
	})
	if err := s2.StartScheduling(); err != nil {
		t.Fatalf("第 2 个本地调度器 StartScheduling 失败: %v", err)
	}
	time.Sleep(2 * time.Second)
	s1.Stop()
	waitFor(t, 5*time.Second, "第 2 个本地调度器执行", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return participants["s2"] > 0
	})
	s2.Stop()
	s3.Stop()

	mu.Lock()
	defer mu.Unlock()
	if len(shared) < 3 {
		t.Fatalf("4 秒窗口内应至少覆盖 3 个周期，实际 %d 个：%v", len(shared), shared)
	}
	if participants["s1"] == 0 || participants["s2"] == 0 {
		t.Fatalf("同进程两个调度器都必须真正参与执行，实际 %v", participants)
	}
	if len(isolated) < 3 {
		t.Fatalf("4 秒窗口内另一个 keyPrefix 应至少覆盖 3 个周期，实际 %d 个：%v", len(isolated), isolated)
	}
	for sec, n := range shared {
		if n != 1 {
			t.Errorf("周期 %d 同进程两个调度器共执行 %d 次：进程内锁与周期标记没有共享", sec, n)
		}
	}
	for sec, n := range isolated {
		if n != 1 {
			t.Errorf("周期 %d 另一个 keyPrefix 执行了 %d 次：不同 keyPrefix 不该互相干扰", sec, n)
		}
	}
}

// TestLocalBackendIsNotSharedAcrossProcesses NewLocal 只保证进程内互斥：
// 两个进程各跑一个同 keyPrefix 的本地调度器时，同一周期会被各执行一次
func TestLocalBackendIsNotSharedAcrossProcesses(t *testing.T) {
	prefix := newPrefix(t)
	spec := instanceSpec{
		Scenario:   scenarioRun,
		Local:      true,
		KeyPrefix:  prefix,
		JobName:    "itLocalProcess",
		Expression: "* * * * * *",
		DurationMs: 4000,
	}
	specA, specB := spec, spec
	specA.ID, specB.ID = "L1", "L2"

	a, b := startInstance(t, specA), startInstance(t, specB)
	ra, rb := a.wait(t), b.wait(t)
	all := mergeExecs(ra, rb)
	if len(all) < 4 {
		t.Fatalf("4 秒窗口内两个进程应各自执行多次，实际合计 %d 次：%+v", len(all), all)
	}
	// 进程级范围：同一秒里两个进程各执行一次，正是 NewLocal 文档写明的边界
	perSecond := map[int64]map[string]int{}
	for _, e := range all {
		sec := e.StartUnix / int64(time.Second)
		if perSecond[sec] == nil {
			perSecond[sec] = map[string]int{}
		}
		perSecond[sec][e.Instance]++
	}
	both := 0
	for sec, byInstance := range perSecond {
		if byInstance["L1"] > 0 && byInstance["L2"] > 0 {
			both++
			if byInstance["L1"] != 1 || byInstance["L2"] != 1 {
				t.Errorf("第 %d 秒两个进程应各执行 1 次，实际 %v", sec, byInstance)
			}
		}
	}
	if both < 2 {
		t.Fatalf("至少应有 2 秒出现两个进程各执行一次：本地后端的互斥范围不是进程级：%+v", perSecond)
	}
}
