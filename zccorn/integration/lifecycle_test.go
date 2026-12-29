package integration

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/buexplain/zckg/zccorn"
)

// 本文件证明调度器的生命周期契约与 Option 覆盖：这些行为调用方直接看得到，
// 写错构造参数一律返回 error，Register 逐条生效且失败时一条都不注册，
// StartScheduling 一次性，停止之后调度不可恢复。

// TestSchedulerLifecycleContract 注册不触发、StartScheduling 一次性、
// Stop 之后调度不可恢复、被拒绝的注册不留痕迹
func TestSchedulerLifecycleContract(t *testing.T) {
	logs := &logCollector{}
	defer logs.install()()

	if s, err := zccorn.New(nil, "p"); err == nil || s != nil {
		t.Errorf("Redis 客户端为空必须返回 error 且不返回调度器，实际 (%v, %v)", s, err)
	}
	if s, err := zccorn.NewLocal(""); err == nil || s != nil {
		t.Errorf("keyPrefix 为空必须返回 error 且不返回调度器，实际 (%v, %v)", s, err)
	}

	s, err := zccorn.NewLocal(newPrefix(t))
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	if _, err := s.Register(zccorn.Job{Expression: "* * * * * *", Run: noop}); err == nil {
		t.Fatal("任务名为空必须让 Register 返回 error")
	}
	if _, err := s.Register(zccorn.Job{Name: "itNoRun", Expression: "* * * * * *"}); err == nil {
		t.Fatal("执行体为空必须让 Register 返回 error")
	}
	if _, err := s.Register(zccorn.Job{Name: "itEmptyExpr", Expression: "   ", Run: noop}); err == nil {
		t.Fatal("空表达式必须让 Register 返回 error")
	}
	if s.HasJobs() {
		t.Fatal("被拒绝的注册不得让 HasJobs 变 true：它不进调度器，也不需要任务锁与 Redis")
	}

	var runs atomic.Int32
	if _, err := s.Register(zccorn.Job{
		Name:       "itLifecycle",
		Expression: "* * * * * *",
		Run:        func(context.Context) error { runs.Add(1); return nil },
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if !s.HasJobs() {
		t.Fatal("注册任务后 HasJobs 应为 true")
	}

	// 注册只挂条目：开始触发之前一条都不该跑
	time.Sleep(2500 * time.Millisecond)
	if got := runs.Load(); got != 0 {
		t.Fatalf("StartScheduling 之前不得触发，实际执行 %d 次", got)
	}

	if err := s.StartScheduling(); err != nil {
		t.Fatalf("StartScheduling: %v", err)
	}
	if !s.HasJobs() {
		t.Fatal("开始触发后已注册的任务仍然存在，HasJobs 应保持 true")
	}
	if err := s.StartScheduling(); err == nil {
		t.Fatal("重复 StartScheduling 必须返回 error：不得重复启动")
	}

	// 启动日志必须说清"注册了几条"
	started := filterLogs(logs.snapshot(), "调度已启动")
	if len(started) != 1 {
		t.Fatalf("应恰好输出一条启动日志，实际 %d 条：%+v", len(started), started)
	}
	if got := intField(t, started[0], "jobs"); got != 1 {
		t.Errorf("启动日志 jobs=%d，应为 1（已注册的条数）", got)
	}

	waitFor(t, 10*time.Second, "秒级任务执行", func() bool { return runs.Load() > 0 })

	s.Stop()
	s.Stop() // 幂等：再停一次不得 panic、不得重新拉起调度
	if err := s.StartScheduling(); err == nil {
		t.Fatal("Stop 之后 StartScheduling 必须返回 error：已停止的调度不可恢复")
	}
	stopped := runs.Load()
	time.Sleep(2500 * time.Millisecond)
	if got := runs.Load(); got != stopped {
		t.Fatalf("Stop 之后不得再触发：停止时 %d 次，现 %d 次", stopped, got)
	}
}

// TestJobIDAndDuplicateRegistrationContract 经导出 API 证明默认句柄可预先计算、
// 与 Register 同源，等价写法撞车返回 ErrDuplicateJob，自定义 ID 撞车同样被拒
func TestJobIDAndDuplicateRegistrationContract(t *testing.T) {
	s, err := zccorn.NewLocal(newPrefix(t))
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	t.Cleanup(func() { s.Stop() })

	const (
		name = "itJobIDContract"
		expr = "*/5 * * * * *"
	)
	id, err := zccorn.NewJobID(name, expr)
	if err != nil || id == "" {
		t.Fatalf("NewJobID 应返回非空句柄，实际 (%q, %v)", id, err)
	}
	for _, tc := range []struct {
		name string
		expr string
	}{
		{"", expr},
		{name, "   "},
		{name, "not a cron"},
	} {
		if got, err := zccorn.NewJobID(tc.name, tc.expr); err == nil || got != "" {
			t.Errorf("NewJobID(%q, %q) 应返回空句柄和 error，实际 (%q, %v)", tc.name, tc.expr, got, err)
		}
	}
	registered, err := s.Register(zccorn.Job{Name: name, Expression: "0-55/5 * * * * *", Run: noop})
	if err != nil {
		t.Fatalf("Register 等价表达式失败: %v", err)
	}
	if registered != id {
		t.Fatalf("NewJobID 与 Register 默认句柄应一致：%q vs %q", id, registered)
	}
	if _, err := s.Register(zccorn.Job{Name: name, Expression: expr, Run: noop}); !errors.Is(err, zccorn.ErrDuplicateJob) {
		t.Fatalf("等价写法重复注册应返回 ErrDuplicateJob，实际 %v", err)
	}
	if _, err := s.Register(zccorn.Job{ID: id, Name: name + "Other", Expression: expr, Run: noop}); !errors.Is(err, zccorn.ErrDuplicateJob) {
		t.Fatalf("自定义 ID 撞上已占用句柄应返回 ErrDuplicateJob，实际 %v", err)
	}

	custom := zccorn.JobID("it-custom-id")
	if got, err := s.Register(zccorn.Job{ID: custom, Name: name, Expression: expr, Run: noop}); err != nil || got != custom {
		t.Fatalf("不同自定义 ID 应可注册同名同调度，实际 (%q, %v)", got, err)
	}
	if !s.Unregister(id) || !s.Unregister(custom) {
		t.Fatal("Register 返回的句柄应能各自 Unregister")
	}
	if s.Unregister(id) {
		t.Fatal("重复 Unregister 应返回 false")
	}
}

// TestEveryBackendContract New 必须在注册期拒绝 @every；NewLocal 允许且按间隔反复触发
func TestEveryBackendContract(t *testing.T) {
	client := mustRedis(t)
	prefix := newPrefix(t)
	cleanPrefix(t, client, prefix)

	multi, err := zccorn.New(client, prefix)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := multi.Register(zccorn.Job{Name: "itEveryMulti", Expression: "@every 1s", Run: noop}); err == nil {
		t.Fatal("New 应拒绝 @every")
	}
	if multi.HasJobs() {
		t.Fatal("被拒绝的 @every 不得留下任务")
	}
	multi.Stop()

	local, err := zccorn.NewLocal(newPrefix(t))
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	t.Cleanup(func() { local.Stop() })
	var runs atomic.Int32
	if _, err := local.Register(zccorn.Job{
		Name:       "itEveryLocal",
		Expression: "@every 1s",
		Run: func(context.Context) error {
			runs.Add(1)
			return nil
		},
	}); err != nil {
		t.Fatalf("NewLocal Register(@every): %v", err)
	}
	if err := local.StartScheduling(); err != nil {
		t.Fatalf("StartScheduling: %v", err)
	}
	waitFor(t, 10*time.Second, "@every 至少周期执行 3 次", func() bool { return runs.Load() >= 3 })
	if got := runs.Load(); got < 3 {
		t.Fatalf("@every 1s 应至少执行 3 次，实际 %d 次", got)
	}
}

// TestRestartDoesNotBackfillMissedPeriods 停机错过的周期不得在重启后补跑：
// 重启后只按未来的 cron tick 触发，不能把停机期间的几次触发立即突发执行
func TestRestartDoesNotBackfillMissedPeriods(t *testing.T) {
	client := mustRedis(t)
	prefix := newPrefix(t)
	cleanPrefix(t, client, prefix)
	const (
		jobName = "itNoBackfill"
		expr    = "* * * * * *"
	)

	newOne := func() *zccorn.Scheduler {
		s, err := zccorn.New(client, prefix)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		return s
	}

	first := newOne()
	var firstRuns atomic.Int32
	if _, err := first.Register(zccorn.Job{
		Name: jobName, Expression: expr,
		Run: func(context.Context) error { firstRuns.Add(1); return nil },
	}); err != nil {
		t.Fatalf("首次 Register: %v", err)
	}
	if err := first.StartScheduling(); err != nil {
		t.Fatalf("首次 StartScheduling: %v", err)
	}
	waitFor(t, 10*time.Second, "首次调度执行", func() bool { return firstRuns.Load() > 0 })
	first.Stop()

	// 让至少三个周期和两倍标记 TTL 过去，重启后不能拿旧标记或旧 tick 补跑
	time.Sleep(3200 * time.Millisecond)
	restartedAt := time.Now().UnixNano()
	second := newOne()
	t.Cleanup(func() { second.Stop() })
	var mu sync.Mutex
	var starts []int64
	if _, err := second.Register(zccorn.Job{
		Name: jobName, Expression: expr,
		Run: func(context.Context) error {
			mu.Lock()
			starts = append(starts, time.Now().UnixNano())
			mu.Unlock()
			return nil
		},
	}); err != nil {
		t.Fatalf("重启后 Register: %v", err)
	}
	if err := second.StartScheduling(); err != nil {
		t.Fatalf("重启后 StartScheduling: %v", err)
	}
	waitFor(t, 10*time.Second, "重启后至少执行 2 次", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(starts) >= 2
	})
	time.Sleep(1200 * time.Millisecond)
	second.Stop()

	mu.Lock()
	defer mu.Unlock()
	if len(starts) < 2 || len(starts) > 6 {
		t.Fatalf("重启后约 3.2 秒窗口应执行 2~6 次，实际 %d 次：%v", len(starts), starts)
	}
	firstAllowed := time.Unix(0, restartedAt).Truncate(time.Second).Add(time.Second).UnixNano()
	if starts[0] < firstAllowed {
		t.Fatalf("重启后第一次执行早于下一个整秒 tick：可能在补跑停机期间错过的周期（start=%d firstAllowed=%d）", starts[0], firstAllowed)
	}
	perSecond := map[int64]int{}
	for _, start := range starts {
		if start < restartedAt {
			t.Fatalf("重启前出现了执行时刻 %d：用例时序不成立", start)
		}
		sec := start / int64(time.Second)
		perSecond[sec]++
		if perSecond[sec] > 1 {
			t.Errorf("第 %d 秒执行了 %d 次：重启后在补跑停机期间错过的周期", sec, perSecond[sec])
		}
	}
}

// TestJobLockTTLValidationRejectsBeforeScheduling 非法 Job.LockTTL 必须在注册期拒绝，
// 不能等第一次触发才由 zclock panic 后被 cron.Recover 吞掉
func TestJobLockTTLValidationRejectsBeforeScheduling(t *testing.T) {
	s, err := zccorn.NewLocal(newPrefix(t))
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	t.Cleanup(func() { s.Stop() })
	for _, ttl := range []time.Duration{-time.Second, 100 * time.Millisecond} {
		if _, err := s.Register(zccorn.Job{Name: "itBadJobTTL", Expression: "* * * * * *", LockTTL: ttl, Run: noop}); err == nil {
			t.Errorf("Job.LockTTL=%v 应在注册期返回 error", ttl)
		}
	}
	if s.HasJobs() {
		t.Fatal("非法 Job.LockTTL 不得留下任务")
	}
	if _, err := s.Register(zccorn.Job{Name: "itPinnedJobTTL", Expression: "* * * * * *", LockTTL: time.Second, Run: noop}); err != nil {
		t.Fatalf("合法 Job.LockTTL 应注册成功: %v", err)
	}
	if _, err := s.Register(zccorn.Job{Name: "itPinnedJobTTL", Expression: "*/2 * * * * *", LockTTL: 2 * time.Second, Run: noop}); err == nil {
		t.Fatal("同名任务指定冲突的 Job.LockTTL 应在注册期返回 error")
	}
	if !s.HasJobs() {
		t.Fatal("冲突注册失败不得移除第一次成功注册的任务")
	}
}

// TestStopSchedulingBeforeStartIsTerminal 尚未启动就停止调度同样是单向的：
// 之后 StartScheduling 与 Register 都必须被拒绝
func TestStopSchedulingBeforeStartIsTerminal(t *testing.T) {
	s, err := zccorn.NewLocal(newPrefix(t))
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	t.Cleanup(func() { s.Stop() })
	s.StopScheduling()
	if err := s.StartScheduling(); err == nil {
		t.Fatal("StopScheduling 之后 StartScheduling 必须返回 error")
	}
	if _, err := s.Register(zccorn.Job{Name: "itAfterEarlyStop", Expression: "* * * * * *", Run: noop}); err == nil {
		t.Fatal("StopScheduling 之后 Register 必须返回 error")
	}
}

// TestInvalidExpressionRejectsOnlyThatJob 注册是逐条生效的：非法表达式只让那一条失败，
// 被拒绝的注册不留痕迹，同一调度器里已注册的其它任务照常调度
func TestInvalidExpressionRejectsOnlyThatJob(t *testing.T) {
	logs := &logCollector{}
	defer logs.install()()

	var runs atomic.Int32
	s, err := zccorn.NewLocal(newPrefix(t))
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	t.Cleanup(func() { s.Stop() })

	if _, err := s.Register(zccorn.Job{
		Name:       "itGood",
		Expression: "* * * * * *",
		Run:        func(context.Context) error { runs.Add(1); return nil },
	}); err != nil {
		t.Fatalf("合法表达式不应注册失败: %v", err)
	}
	if _, err := s.Register(zccorn.Job{Name: "itBad", Expression: "不是 cron 表达式", Run: noop}); err == nil {
		t.Fatal("非法表达式必须让 Register 返回 error")
	}
	if err := s.StartScheduling(); err != nil {
		t.Fatalf("StartScheduling: %v", err)
	}

	waitFor(t, 10*time.Second, "合法任务执行", func() bool { return runs.Load() > 0 })

	// 被拒绝的那条不得进调度器：注册日志里只应有合法的那条
	registered := filterLogs(logs.snapshot(), "定时任务已注册")
	if len(registered) != 1 {
		t.Fatalf("应恰好输出一条注册日志，实际 %d 条：%+v", len(registered), registered)
	}
	if got := fieldOf(t, registered[0], "jobName"); got != "itGood" {
		t.Errorf("注册日志应指向 itGood，实际 %v", got)
	}
}

// TestOptionsTakeEffect Option 覆盖必须真的接到运行期：
// WithLockTTL 决定注册日志里的 lockTTL，WithOwner 决定写进周期标记的值
func TestOptionsTakeEffect(t *testing.T) {
	client := mustRedis(t)
	prefix := newPrefix(t)
	cleanPrefix(t, client, prefix)
	const jobName = "itOptions"

	logs := &logCollector{}
	defer logs.install()()

	s, err := zccorn.New(client, prefix,
		zccorn.WithOwner("it-owner"),
		zccorn.WithLockTTL(2*time.Second, 2*time.Second, 6),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := s.Register(zccorn.Job{Name: jobName, Expression: "* * * * * *", Run: noop}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := s.StartScheduling(); err != nil {
		t.Fatalf("StartScheduling: %v", err)
	}
	// 周期标记只活 2 倍桶宽（秒级表达式即 2 秒），必须在运行中读
	var keys []string
	waitFor(t, 10*time.Second, "周期标记落到 Redis", func() bool {
		keys = scanKeys(t, client, prefix+":cjLock:"+jobName+":ran:*")
		return len(keys) > 0
	})
	if len(keys) == 0 {
		t.Fatal("等待周期标记成功后键集合为空，WithOwner 断言会空跑")
	}
	for _, key := range keys {
		val, err := client.Get(context.Background(), key).Result()
		if err != nil {
			t.Fatalf("读周期标记 %s 失败: %v", key, err)
		}
		if val != "it-owner" {
			t.Errorf("周期标记 %s 的值是 %q，应为 WithOwner 指定的 it-owner", key, val)
		}
	}
	s.Stop()

	registered := filterLogs(logs.snapshot(), "定时任务已注册")
	if len(registered) != 1 {
		t.Fatalf("应恰好输出一条注册日志，实际 %d 条：%+v", len(registered), registered)
	}
	if got := fieldOf(t, registered[0], "lockTTL"); got != "2s" {
		t.Errorf("注册日志 lockTTL=%v，应为 2s：WithLockTTL 没有生效", got)
	}
}

// TestStopGivesUpAfterTimeout 任务卡在不感知 ctx 的调用上时，
// Stop 只能等满 stopTimeout 就放弃，并留一条 Error：不能把调用方拖死
func TestStopGivesUpAfterTimeout(t *testing.T) {
	logs := &logCollector{}
	defer logs.install()()

	started := make(chan struct{})
	var once sync.Once
	s, err := zccorn.NewLocal(newPrefix(t), zccorn.WithStopTimeout(time.Second))
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	if _, err := s.Register(zccorn.Job{
		Name:       "itStopTimeout",
		Expression: "* * * * * *",
		Run: func(context.Context) error {
			once.Do(func() { close(started) })
			time.Sleep(3 * time.Second)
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
	case <-time.After(10 * time.Second):
		t.Fatal("10 秒内任务一次都没开始执行")
	}

	begin := time.Now()
	s.Stop()
	took := time.Since(begin)
	if took < time.Second {
		t.Errorf("Stop 只等了 %v 就返回：没有等到 stopTimeout", took)
	}
	if took > 3*time.Second {
		t.Errorf("Stop 等了 %v：远超 stopTimeout 预算", took)
	}
	timeouts := filterLogs(logs.snapshot(), "等待在跑定时任务退出超时")
	if len(timeouts) != 1 {
		t.Fatalf("放弃等待必须留恰好一条日志，实际 %d 条：%+v", len(timeouts), timeouts)
	}
	if timeouts[0].Level != slog.LevelError.String() {
		t.Errorf("放弃等待应为 Error 级别（进告警通道），实际 %s", timeouts[0].Level)
	}
}

// TestOptionValidationReturnsError 决定"哪些实例互斥""什么算持锁者已死"的参数，
// 写错一律在构造期返回 error，而不是 panic 或静默兜底
func TestOptionValidationReturnsError(t *testing.T) {
	cases := []struct {
		why  string
		opts []zccorn.Option
	}{
		{"owner 为空", []zccorn.Option{zccorn.WithOwner("")}},
		{"TTL 区间非法", []zccorn.Option{zccorn.WithLockTTL(time.Second, 500*time.Millisecond, 6)}},
		{"TTL 低于 zclock 下限", []zccorn.Option{zccorn.WithLockTTL(100*time.Millisecond, time.Second, 6)}},
		{"TTL 除数非法", []zccorn.Option{zccorn.WithLockTTL(time.Second, time.Second, 0)}},
		{"PTTL 除数非法", []zccorn.Option{zccorn.WithStuckPTTLDivisor(0)}},
		{"停机预算非法", []zccorn.Option{zccorn.WithStopTimeout(0)}},
		{"闸门预算非法", []zccorn.Option{zccorn.WithGateTimeout(0)}},
	}
	for _, tc := range cases {
		s, err := zccorn.NewLocal(newPrefix(t), tc.opts...)
		if err == nil || s != nil {
			t.Errorf("%s：必须返回 error 且不返回调度器，实际 (%v, %v)", tc.why, s, err)
		}
	}
}
