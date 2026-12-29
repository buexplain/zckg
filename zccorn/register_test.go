package zccorn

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

// 本文件证明注册与移除任务的对外承诺：注册链路真的把任务体接进调度器、Register 失败时
// 一条都不注册、开始触发后立即生效，Unregister 只阻止后续触发、不取消在跑任务，同一任务名的
// 锁 TTL 随增删重新对齐，多条表达式共用一把锁时给出提示，日志一律走 slog.Default()

// entryByName 取某任务名下的第一个已注册条目
func entryByName(t *testing.T, s *Scheduler, name string) *registeredJob {
	t.Helper()
	for _, entry := range s.entries {
		if entry.job.name == name {
			return entry
		}
	}
	t.Fatalf("任务 %s 没有已注册的条目", name)
	return nil
}

// waitRuns 轮询直到计数大于 0，超时即失败
func waitRuns(t *testing.T, runs *atomic.Int32, what string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for runs.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if runs.Load() == 0 {
		t.Fatalf("10 秒内%s一次都没发生", what)
	}
}

// TestRegisterSchedulesJobAtRuntime 开始触发之后注册的任务必须真的被调度：
// 返回非空句柄、进调度器、按表达式触发
func TestRegisterSchedulesJobAtRuntime(t *testing.T) {
	s := newTestLocalScheduler(t)
	t.Cleanup(func() { s.Stop() })
	if _, err := s.Register(Job{Name: "testRegisterRuntimeStartup", Expression: "0 0 5 31 2 *", Run: noop}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := s.StartScheduling(); err != nil {
		t.Fatalf("StartScheduling: %v", err)
	}

	var runs atomic.Int32
	id, err := s.Register(Job{
		Name:       "testRegisterRuntime",
		Expression: "* * * * * *",
		Run:        func(context.Context) error { runs.Add(1); return nil },
	})
	if err != nil {
		t.Fatalf("运行期注册不应失败: %v", err)
	}
	if id == "" {
		t.Fatal("Register 必须返回非空句柄")
	}
	if n := len(s.entries); n != 2 {
		t.Fatalf("应新增 1 个条目，实际共 %d 个", n)
	}
	if n := len(s.cron.Entries()); n != 2 {
		t.Fatalf("调度器里应新增 1 个条目，实际共 %d 个", n)
	}
	waitRuns(t, &runs, "运行期注册的任务执行")
}

// TestRegisterRejectsAfterStop 注册只在停止之前有效：未启动时允许（注册与开始触发是
// 分开的两步），停止之后调度不可恢复、一律拒绝，两种情况都不得留下多余条目
func TestRegisterRejectsAfterStop(t *testing.T) {
	s := newTestLocalScheduler(t)
	t.Cleanup(func() { s.Stop() })
	job := Job{Name: "testRegisterState", Expression: "* * * * * *", Run: noop}

	if _, err := s.Register(job); err != nil {
		t.Fatalf("未启动时 Register 不应失败: %v", err)
	}
	if len(s.entries) != 1 || len(s.cron.Entries()) != 1 {
		t.Fatalf("注册应留下 1 个条目：entries=%d cron=%d", len(s.entries), len(s.cron.Entries()))
	}
	if err := s.StartScheduling(); err != nil {
		t.Fatalf("StartScheduling: %v", err)
	}
	s.StopScheduling()

	late := Job{Name: "testRegisterStateLate", Expression: "* * * * * *", Run: noop}
	if _, err := s.Register(late); err == nil {
		t.Fatal("停止之后 Register 必须返回 error：调度不可恢复")
	}
	if len(s.entries) != 1 {
		t.Fatalf("被拒绝的 Register 不得留下条目，实际 %d 个", len(s.entries))
	}
	if n := len(s.cron.Entries()); n != 1 {
		t.Fatalf("被拒绝的 Register 不得进调度器，实际 %d 个条目", n)
	}
}

// TestRegisterRejectsBadInputWithoutRegistering 配置可能来自数据库或接口，
// 缺参数、表达式为空或非法都按 error 返回，且一条都不注册
func TestRegisterRejectsBadInputWithoutRegistering(t *testing.T) {
	s := newTestLocalScheduler(t)
	t.Cleanup(func() { s.Stop() })
	cases := []struct {
		why string
		job Job
	}{
		{"任务名为空", Job{Expression: "* * * * * *", Run: noop}},
		{"执行体为空", Job{Name: "testRegisterNoRun", Expression: "* * * * * *"}},
		{"表达式为空", Job{Name: "testRegisterEmpty", Expression: "   ", Run: noop}},
		{"表达式非法", Job{Name: "testRegisterBad", Expression: "61 * * * * *", Run: noop}},
	}
	for _, tc := range cases {
		if _, err := s.Register(tc.job); err == nil {
			t.Errorf("%s：Register 必须返回 error", tc.why)
		}
	}
	if len(s.entries) != 0 || len(s.cells) != 0 || len(s.cron.Entries()) != 0 {
		t.Fatalf("被拒绝的 Register 不得留下任何痕迹：entries=%d cells=%d cron=%d",
			len(s.entries), len(s.cells), len(s.cron.Entries()))
	}
}

// TestRegisterRejectsDuplicate 未指定自定义 ID 时句柄按 name|归一 schedKey 派生，
// 故同名同调度（含前导零等等价写法）重复注册返回 ErrDuplicateJob 且一条都不注册；
// 同名不同表达式、不同名同表达式都允许；移除后可重新注册
func TestRegisterRejectsDuplicate(t *testing.T) {
	s := newTestLocalScheduler(t)
	t.Cleanup(func() { s.Stop() })
	const jobName = "testDuplicate"

	id, err := s.Register(Job{Name: jobName, Expression: "0 30 9 * * *", Run: noop})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}

	// 完全相同、两侧空格归一后相同、前导零等价写法：都是同一个调度，一律拒绝
	for _, expr := range []string{"0 30 9 * * *", " 0 30 9 * * * ", "00 30 09 * * *"} {
		if _, err := s.Register(Job{Name: jobName, Expression: expr, Run: noop}); !errors.Is(err, ErrDuplicateJob) {
			t.Fatalf("重复注册 %q 应返回 ErrDuplicateJob，实际 %v", expr, err)
		}
	}
	if n := len(s.entries); n != 1 {
		t.Fatalf("被拒绝的重复注册不得留下条目，实际 %d 个", n)
	}
	if n := len(s.cron.Entries()); n != 1 {
		t.Fatalf("被拒绝的重复注册不得进调度器，实际 %d 个条目", n)
	}

	// 同名不同表达式：允许多条表达式共用一把锁
	if _, err := s.Register(Job{Name: jobName, Expression: "0 0 10 * * *", Run: noop}); err != nil {
		t.Fatalf("同名不同表达式不应被拒: %v", err)
	}
	// 不同名同表达式：各自独立调度
	if _, err := s.Register(Job{Name: "testDuplicateOther", Expression: "0 30 9 * * *", Run: noop}); err != nil {
		t.Fatalf("不同名同表达式不应被拒: %v", err)
	}
	if n := len(s.entries); n != 3 {
		t.Fatalf("两条合法注册后应共 3 个条目，实际 %d 个", n)
	}

	// 移除后同名同调度可重新注册：判重只看存活条目
	if !s.Unregister(id) {
		t.Fatal("Unregister 应返回 true")
	}
	if _, err := s.Register(Job{Name: jobName, Expression: "0 30 9 * * *", Run: noop}); err != nil {
		t.Fatalf("移除后重新注册不应被拒: %v", err)
	}
}

// TestJobIDDeterministic 默认句柄是确定性 string：同一任务名+同一调度每次注册得到同一个值
// （name|归一 schedKey，等价写法归一后相同）；不同表达式/不同名得到不同值
func TestJobIDDeterministic(t *testing.T) {
	s := newTestLocalScheduler(t)
	t.Cleanup(func() { s.Stop() })
	const name = "testDeterministicID"
	const expr = "0 30 9 * * *"

	id, err := s.Register(Job{Name: name, Expression: " " + expr + " ", Run: noop})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	sched, err := cronParser.Parse(expr)
	if err != nil {
		t.Fatalf("解析表达式失败: %v", err)
	}
	if want := JobID(name + "|" + mustScheduleKey(t, sched)); id != want {
		t.Fatalf("句柄应为 %q（name|归一 schedKey），实际 %q", want, id)
	}
	// 移除后重新注册同一任务：拿回同一个句柄
	if !s.Unregister(id) {
		t.Fatal("Unregister 应返回 true")
	}
	again, err := s.Register(Job{Name: name, Expression: expr, Run: noop})
	if err != nil {
		t.Fatalf("重新 Register: %v", err)
	}
	if again != id {
		t.Fatalf("同一任务名+表达式应得到同一句柄：%q vs %q", id, again)
	}
	// 同名不同表达式、不同名同表达式：句柄不同
	other, err := s.Register(Job{Name: name, Expression: "0 0 10 * * *", Run: noop})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if other == id {
		t.Fatal("同名不同表达式不应得到同一句柄")
	}
	otherName, err := s.Register(Job{Name: "testDeterministicIDOther", Expression: expr, Run: noop})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if otherName == id {
		t.Fatal("不同名同表达式不应得到同一句柄")
	}
}

// TestNewJobID 未注册也能预先算出默认句柄：NewJobID 与 Register 默认派生同源，不依赖调度器
// 实例；等价写法归一后相同、不同名/不同调度不同；空名、空表达式、非法表达式返回 error；
// @every 也能算出句柄（与 NewLocal 注册一致）
func TestNewJobID(t *testing.T) {
	const name = "testNewJobID"
	const expr = "0 30 9 * * *"

	// 不依赖调度器：直接算出句柄，且与 name|归一 schedKey 一致
	got, err := NewJobID(name, expr)
	if err != nil {
		t.Fatalf("NewJobID: %v", err)
	}
	sched, err := cronParser.Parse(expr)
	if err != nil {
		t.Fatalf("解析表达式失败: %v", err)
	}
	if want := JobID(name + "|" + mustScheduleKey(t, sched)); got != want {
		t.Fatalf("句柄应为 %q，实际 %q", want, got)
	}

	// 等价写法（前导零、两侧空格、5 字段省秒）归一后同一句柄
	for _, equivalent := range []string{"00 30 09 * * *", " " + expr + " ", "30 9 * * *"} {
		id, err := NewJobID(name, equivalent)
		if err != nil {
			t.Fatalf("NewJobID(%q): %v", equivalent, err)
		}
		if id != got {
			t.Fatalf("等价写法 %q 应得到同一句柄：%q vs %q", equivalent, id, got)
		}
	}
	// 不同名、不同调度：句柄不同，且合法输入必须成功返回非空句柄
	otherNameID, err := NewJobID(name+"Other", expr)
	if err != nil {
		t.Fatalf("NewJobID 不同名输入应成功: %v", err)
	}
	if otherNameID == "" || otherNameID == got {
		t.Fatalf("不同名应得到不同的非空句柄：%q vs %q", otherNameID, got)
	}
	otherScheduleID, err := NewJobID(name, "0 0 10 * * *")
	if err != nil {
		t.Fatalf("NewJobID 不同调度输入应成功: %v", err)
	}
	if otherScheduleID == "" || otherScheduleID == got {
		t.Fatalf("不同调度应得到不同的非空句柄：%q vs %q", otherScheduleID, got)
	}

	// 与 Register 默认派生完全一致（未指定 Job.ID）
	s := newTestLocalScheduler(t)
	t.Cleanup(func() { s.Stop() })
	registered, err := s.Register(Job{Name: name, Expression: expr, Run: noop})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if registered != got {
		t.Fatalf("NewJobID 应与 Register 默认句柄一致：%q vs %q", got, registered)
	}

	// 空名、空表达式、非法表达式：返回 error、不返回句柄
	if _, err := NewJobID("", expr); err == nil {
		t.Fatal("空任务名应返回 error")
	}
	if _, err := NewJobID(name, "   "); !errors.Is(err, errExpressionEmpty) {
		t.Fatalf("空表达式应返回 errExpressionEmpty，实际 %v", err)
	}
	if _, err := NewJobID(name, "not a cron"); err == nil {
		t.Fatal("非法表达式应返回 error")
	}

	// @every 也能算出句柄，且与 NewLocal 注册派生一致（New 会在 Register 期拒绝它）
	everyID, err := NewJobID(name, "@every 5s")
	if err != nil {
		t.Fatalf("NewJobID(@every): %v", err)
	}
	everyRegistered, err := s.Register(Job{Name: name, Expression: "@every 5s", Run: noop})
	if err != nil {
		t.Fatalf("NewLocal Register(@every): %v", err)
	}
	if everyRegistered != everyID {
		t.Fatalf("@every 句柄应与 NewLocal 注册一致：%q vs %q", everyID, everyRegistered)
	}
}

// TestJobCustomID Job.ID 非空时用作句柄（覆盖派生值），可按它 Unregister。
// 判重以 JobID 为唯一条件：同一个 ID 撞车被拒；不同自定义 ID 可绕过按调度判重，
// 注册同名同调度的多条条目；自定义 ID 撞上派生句柄同样被拒
func TestJobCustomID(t *testing.T) {
	s := newTestLocalScheduler(t)
	t.Cleanup(func() { s.Stop() })

	var runs atomic.Int32
	run := func(context.Context) error {
		runs.Add(1)
		return nil
	}
	id, err := s.Register(Job{ID: "biz-1", Name: "testCustomID", Expression: "0 30 9 * * *", Run: run})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if id != "biz-1" {
		t.Fatalf("自定义句柄应原样返回，实际 %q", id)
	}
	// 同一个自定义 ID 再注册（即便任务名/表达式不同）：撞车被拒
	if _, err := s.Register(Job{ID: "biz-1", Name: "testCustomIDOther", Expression: "0 0 10 * * *", Run: noop}); !errors.Is(err, ErrDuplicateJob) {
		t.Fatalf("自定义 ID 撞车应返回 ErrDuplicateJob，实际 %v", err)
	}
	// 不同自定义 ID：绕过按调度判重，同名同调度也能再注册一条
	if _, err := s.Register(Job{ID: "biz-2", Name: "testCustomID", Expression: "0 30 9 * * *", Run: run}); err != nil {
		t.Fatalf("不同自定义 ID 应能绕过调度判重: %v", err)
	}
	if n := len(s.entries); n != 2 {
		t.Fatalf("同名同调度经不同 ID 注册后应有 2 个条目，实际 %d 个", n)
	}

	first := s.entries["biz-1"].job
	second := s.entries["biz-2"].job
	if first.lockKey != second.lockKey {
		t.Fatalf("自定义 ID 只作句柄，同名任务仍应共用任务锁：%q vs %q", first.lockKey, second.lockKey)
	}
	firstMarker, _ := first.markerKey(dailyTick)
	secondMarker, _ := second.markerKey(dailyTick)
	if firstMarker != secondMarker {
		t.Fatalf("自定义 ID 只作句柄，同周期仍应共用周期标记：%q vs %q", firstMarker, secondMarker)
	}
	first.run(context.Background(), dailyTick)
	second.run(context.Background(), dailyTick)
	if got := runs.Load(); got != 1 {
		t.Fatalf("同名同调度经不同自定义 ID 注册后，同周期仍只应执行 1 次，实际 %d 次", got)
	}

	// 按自定义句柄各自移除
	if !s.Unregister("biz-1") || !s.Unregister("biz-2") {
		t.Fatal("应能按自定义句柄 Unregister")
	}
	if len(s.entries) != 0 {
		t.Fatalf("移除后不应剩条目，实际 %d 个", len(s.entries))
	}
	// 自定义 ID 与另一任务的派生句柄相同：撞车被拒
	derived, err := s.Register(Job{Name: "testCustomIDDerived", Expression: "0 30 9 * * *", Run: noop})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if _, err := s.Register(Job{ID: derived, Name: "testCustomIDCollide", Expression: "0 0 10 * * *", Run: noop}); !errors.Is(err, ErrDuplicateJob) {
		t.Fatalf("自定义 ID 撞上派生句柄应返回 ErrDuplicateJob，实际 %v", err)
	}
}

// TestUnregisterStopsFutureTriggersOnly Unregister 只摘掉这一条：它不再被触发，
// 同一调度器里的其它任务照常跑；重复移除与该任务名下的共享 TTL 单元格一并清理
func TestUnregisterStopsFutureTriggersOnly(t *testing.T) {
	s := newTestLocalScheduler(t)
	t.Cleanup(func() { s.Stop() })

	var firstRuns, dynamicRuns atomic.Int32
	if _, err := s.Register(Job{
		Name:       "testUnregisterStartup",
		Expression: "* * * * * *",
		Run:        func(context.Context) error { firstRuns.Add(1); return nil },
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := s.StartScheduling(); err != nil {
		t.Fatalf("StartScheduling: %v", err)
	}
	id, err := s.Register(Job{
		Name:       "testUnregisterDynamic",
		Expression: "* * * * * *",
		Run:        func(context.Context) error { dynamicRuns.Add(1); return nil },
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	waitRuns(t, &dynamicRuns, "运行期注册的任务执行")

	if !s.Unregister(id) {
		t.Fatal("Unregister 应返回 true")
	}
	if s.Unregister(id) {
		t.Fatal("重复 Unregister 必须返回 false")
	}
	if got := len(s.cron.Entries()); got != 1 {
		t.Fatalf("Unregister 返回时必须已从 cron 摘掉该条，实际还剩 %d 个条目", got)
	}
	if _, ok := s.cells["testUnregisterDynamic"]; ok {
		t.Error("该任务名下已无条目，共享 TTL 单元格应一并清掉")
	}

	// 移除只摘后续触发：与移除撞车的那一拍（已派发、任务体还没开始）仍会落地，
	// 拿移除时刻当基线会把它误判成移除失效。先等这一拍落地，再以此刻的计数为基线
	time.Sleep(1500 * time.Millisecond)
	dynamicBefore := dynamicRuns.Load()
	firstBefore := firstRuns.Load()
	time.Sleep(2500 * time.Millisecond)
	if got := dynamicRuns.Load(); got != dynamicBefore {
		t.Errorf("移除后又触发了 %d 次：Unregister 没有阻止后续触发", got-dynamicBefore)
	}
	if firstRuns.Load() <= firstBefore {
		t.Error("移除一条任务不得影响其它任务：先注册的那条没有再执行")
	}
}

// TestUnregisterDoesNotCancelInFlight 移除不得取消、也不得等待在跑任务：
// 已经触发的那一次自己跑完，任务 ctx 不受影响
func TestUnregisterDoesNotCancelInFlight(t *testing.T) {
	s := newTestLocalScheduler(t)
	started := make(chan struct{})
	release := make(chan struct{})
	finished := make(chan struct{})
	var startOnce, finishOnce, releaseOnce sync.Once
	var ctxErr atomic.Value
	releaseJob := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(func() {
		releaseJob()
		s.Stop()
	})

	if err := s.StartScheduling(); err != nil {
		t.Fatalf("StartScheduling: %v", err)
	}
	id, err := s.Register(Job{
		Name:       "testUnregisterInFlight",
		Expression: "* * * * * *",
		Run: func(ctx context.Context) error {
			startOnce.Do(func() { close(started) })
			<-release
			if err := ctx.Err(); err != nil {
				ctxErr.Store(err.Error())
			}
			finishOnce.Do(func() { close(finished) })
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}

	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("10 秒内任务一次都没开始")
	}

	if !s.Unregister(id) {
		t.Fatal("Unregister 应返回 true")
	}
	select {
	case <-finished:
		t.Fatal("Unregister 返回时在跑任务已经结束：用例没有证明它不取消在跑任务")
	default:
	}

	releaseJob()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("在跑任务没有跑完")
	}
	if got := ctxErr.Load(); got != nil {
		t.Errorf("移除不得取消在跑任务的 ctx，实际 %v", got)
	}
}

// TestUnregisterRejectsUnknownHandle 只有已注册的句柄才能移除（派生或自定义皆然）：
// 未知句柄一律返回 false，且不得摘掉任何条目；开始触发之前注册的条目同样可以被摘掉
func TestUnregisterRejectsUnknownHandle(t *testing.T) {
	s := newTestLocalScheduler(t)
	t.Cleanup(func() { s.Stop() })
	id, err := s.Register(Job{Name: "testUnregisterOnly", Expression: "0 0 5 31 2 *", Run: noop})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}

	if s.Unregister(JobID("no-such-handle")) {
		t.Fatal("未知句柄必须返回 false")
	}
	if len(s.entries) != 1 || len(s.cron.Entries()) != 1 {
		t.Fatalf("不得移除任何条目：entries=%d cron=%d", len(s.entries), len(s.cron.Entries()))
	}

	if !s.Unregister(id) {
		t.Fatal("开始触发之前注册的条目也应能被 Unregister 移除")
	}
	if len(s.entries) != 0 || len(s.cron.Entries()) != 0 {
		t.Fatalf("移除后不应剩任何条目：entries=%d cron=%d", len(s.entries), len(s.cron.Entries()))
	}
	if s.Unregister(id) {
		t.Fatal("重复 Unregister 必须返回 false")
	}
}

// lockTTLRecorder 记录每次触发构造任务锁时用的 TTL
type lockTTLRecorder struct {
	mu   sync.Mutex
	ttls []time.Duration
}

func (r *lockTTLRecorder) newLock(lockKey string, ttl time.Duration) zclock.Locker {
	r.mu.Lock()
	r.ttls = append(r.ttls, ttl)
	r.mu.Unlock()
	return zclock.NewLocalLock(lockKey, ttl)
}

// take 取走上一次调用以来记录到的 TTL
func (r *lockTTLRecorder) take() []time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	taken := r.ttls
	r.ttls = nil
	return taken
}

// wantLockTTLs 断言上一次 take 以来构造任务锁用的全是同一个 TTL
func wantLockTTLs(t *testing.T, rec *lockTTLRecorder, want time.Duration, why string) {
	t.Helper()
	got := rec.take()
	if len(got) == 0 {
		t.Fatalf("%s：没有记录到任何锁构造", why)
	}
	for _, ttl := range got {
		if ttl != want {
			t.Errorf("%s：锁 TTL 应为 %v，实际 %v", why, want, ttl)
		}
	}
}

// newRecordingLocalScheduler 装配一个记录锁 TTL 的单机调度器
func newRecordingLocalScheduler(t *testing.T) (*Scheduler, *lockTTLRecorder) {
	t.Helper()
	t.Cleanup(func() {
		localMarks.mu.Lock()
		localMarks.marks = make(map[string]time.Time)
		localMarks.mu.Unlock()
	})
	rec := &lockTTLRecorder{}
	s, err := newScheduler(testKeyPrefix, rec.newLock, localMarks, true)
	if err != nil {
		t.Fatalf("构造调度器失败: %v", err)
	}
	return s, rec
}

// TestRealignReachesAlreadyRegisteredEntriesAtTriggerTime 增删同名任务后，
// **先前就已注册**的条目下一次触发必须用重新对齐后的锁 TTL：TTL 写死在注册时的话，
// 它永远拿不到新值。移除更短周期那条后，剩余条目回到自己的推导值
func TestRealignReachesAlreadyRegisteredEntriesAtTriggerTime(t *testing.T) {
	s, rec := newRecordingLocalScheduler(t)
	t.Cleanup(func() { s.Stop() })
	const jobName = "testRealignTrigger"

	// 两条表达式都限定在 1 月 1 日，今天不会到点：记录到的锁构造只来自下面手工触发的三次，
	// 不会被 cron 自己的触发混进来
	if _, err := s.Register(Job{Name: jobName, Expression: "0 0 0 1 1 *", Run: noop}); err != nil { // 年级：推导为 10min
		t.Fatalf("Register: %v", err)
	}
	// 已注册的条目，任务对象此后不再被替换：TTL 若写死在注册时，它永远拿不到新值
	first := entryByName(t, s, jobName).job
	rec.take()

	ctx := context.Background()
	now := time.Now()

	first.run(ctx, now)
	wantLockTTLs(t, rec, 10*time.Minute, "先注册的条目首次触发")

	id, err := s.Register(Job{Name: jobName, Expression: "0 * * 1 1 *", Run: noop}) // 分钟级：推导为 30s
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	first.run(ctx, now.Add(time.Minute))
	wantLockTTLs(t, rec, 30*time.Second, "同名任务新增更短周期后")

	if !s.Unregister(id) {
		t.Fatal("Unregister 应返回 true")
	}
	first.run(ctx, now.Add(2*time.Minute))
	wantLockTTLs(t, rec, 10*time.Minute, "更短周期的那条被移除后")
}

// TestJobLockTTLPinsTaskNameTTL Job.LockTTL 是任务名级的：同名任务下任意一条钉死，
// 整名都改用这个值——不再取推导值的最小值，之后新挂的短周期条目也拉不回去。
// 钉死的那条被移除后，剩余条目回到自己的推导值
func TestJobLockTTLPinsTaskNameTTL(t *testing.T) {
	s, rec := newRecordingLocalScheduler(t)
	t.Cleanup(func() { s.Stop() })
	const jobName = "testFixedTTL"

	// 表达式都限定在 1 月 1 日，今天不会到点：记录到的锁构造只来自下面手工触发的几次
	if _, err := s.Register(Job{Name: jobName, Expression: "0 0 0 1 1 *", Run: noop}); err != nil { // 年级：推导为 10min
		t.Fatalf("Register: %v", err)
	}
	first := entryByName(t, s, jobName).job
	rec.take()

	ctx := context.Background()
	now := time.Now()

	first.run(ctx, now)
	wantLockTTLs(t, rec, 10*time.Minute, "未钉死时按推导值")

	// 钉死 2 分钟：比两条表达式的推导值（10min 与 30s）都大，必须整名生效
	pinned, err := s.Register(Job{Name: jobName, Expression: "0 * * 1 1 *", Run: noop, LockTTL: 2 * time.Minute})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	first.run(ctx, now.Add(time.Minute))
	wantLockTTLs(t, rec, 2*time.Minute, "同名任务钉死 TTL 后")

	if _, err := s.Register(Job{Name: jobName, Expression: "0 */5 * 1 1 *", Run: noop}); err != nil { // 推导为 50s
		t.Fatalf("Register: %v", err)
	}
	first.run(ctx, now.Add(2*time.Minute))
	wantLockTTLs(t, rec, 2*time.Minute, "钉死之后新挂的短周期条目")

	if !s.Unregister(pinned) {
		t.Fatal("Unregister 应返回 true")
	}
	first.run(ctx, now.Add(3*time.Minute))
	wantLockTTLs(t, rec, 50*time.Second, "钉死的那条被移除后")
}

// TestJobLockTTLRejectsBadInput LockTTL 非法（负值、低于 zclock 的 MinTTL）或与同名任务
// 已钉死的值冲突时 Register 返回 error 且一条都不注册；同一个值重复钉死不算冲突
func TestJobLockTTLRejectsBadInput(t *testing.T) {
	s := newTestLocalScheduler(t)
	t.Cleanup(func() { s.Stop() })

	if _, err := s.Register(Job{Name: "testFixedNegative", Expression: "* * * * * *", Run: noop, LockTTL: -time.Second}); err == nil {
		t.Error("负值应让 Register 返回 error")
	}
	if _, err := s.Register(Job{Name: "testFixedTooSmall", Expression: "* * * * * *", Run: noop, LockTTL: zclock.MinTTL - time.Millisecond}); err == nil {
		t.Error("低于 zclock MinTTL 的值应让 Register 返回 error：否则第一次触发时才 panic")
	}
	if len(s.entries) != 0 || len(s.cells) != 0 || len(s.cron.Entries()) != 0 {
		t.Fatalf("被拒绝的 Register 不得留下任何痕迹：entries=%d cells=%d cron=%d",
			len(s.entries), len(s.cells), len(s.cron.Entries()))
	}

	const jobName = "testFixedConflict"
	if _, err := s.Register(Job{Name: jobName, Expression: "0 * * * * *", Run: noop, LockTTL: 2 * time.Minute}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if _, err := s.Register(Job{Name: jobName, Expression: "0 */5 * * * *", Run: noop, LockTTL: 2 * time.Minute}); err != nil {
		t.Fatalf("同一个值重复钉死不应冲突: %v", err)
	}
	if _, err := s.Register(Job{Name: jobName, Expression: "0 */7 * * * *", Run: noop, LockTTL: 3 * time.Minute}); err == nil {
		t.Error("同名任务钉死不同的值必须返回 error：锁只有一把，TTL 只能有一个")
	}
	if n := len(s.entries); n != 2 {
		t.Fatalf("冲突的注册不得留下条目，实际 %d 个", n)
	}
	if got := entryByName(t, s, jobName).job.alignedLockTTL(); got != 2*time.Minute {
		t.Errorf("冲突被拒后共享单元格应仍是先钉死的 2m0s，实际 %v", got)
	}
}

// TestRegisterConcurrentWithTriggers 注册与移除可与触发并发：全部成功、条目数对得上，
// 调度器没有被拖死（并发安全由 -race 下的本用例把关）
func TestRegisterConcurrentWithTriggers(t *testing.T) {
	s := newTestLocalScheduler(t)
	t.Cleanup(func() { s.Stop() })

	var runs atomic.Int32
	if _, err := s.Register(Job{
		Name:       "testConcurrentStartup",
		Expression: "* * * * * *",
		Run:        func(context.Context) error { runs.Add(1); return nil },
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := s.StartScheduling(); err != nil {
		t.Fatalf("StartScheduling: %v", err)
	}

	const workers = 20
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			// 同名（i%5）但秒字段各不同：既压到同名共享 TTL 的并发对齐，
			// 又不触发"同名同调度重复注册"的拒绝
			id, err := s.Register(Job{
				Name:       fmt.Sprintf("testConcurrent%d", i%5),
				Expression: fmt.Sprintf("%d * * * * *", i),
				Run:        noop,
			})
			if err != nil {
				t.Errorf("并发 Register 不应失败: %v", err)
				return
			}
			if i%2 == 0 {
				s.Unregister(id)
			}
		}(i)
	}
	wg.Wait()

	if n := len(s.entries); n != 1+workers/2 {
		t.Fatalf("应剩 1 个先注册的条目 + %d 个运行期条目，实际 %d 个", workers/2, n)
	}
	before := runs.Load()
	time.Sleep(2500 * time.Millisecond)
	if runs.Load() <= before {
		t.Fatal("并发增删之后先注册的任务不再触发：注册/移除把调度器拖死了")
	}
}

// TestRegisterRunsJob 注册链路必须真的把任务体接进调度器：
// Register → schedule → 调度器里的任务执行任务体。
// 用例手工触发调度器条目（表达式永不触发），因此不依赖等待秒级 tick
func TestRegisterRunsJob(t *testing.T) {
	client := testRedis(t)
	const jobName = "testRegisterRunsJob"
	cleanKeys(t, client, testKeyPrefix+":cjLock:"+jobName)

	var runCount atomic.Int32
	s := newTestScheduler(t)
	t.Cleanup(func() { s.cron.Stop() })
	before := len(s.cron.Entries())
	if _, err := s.Register(Job{
		Name:       jobName,
		Expression: "0 0 5 31 2 *",
		Run: func(context.Context) error {
			runCount.Add(1)
			return nil
		},
	}); err != nil {
		t.Fatalf("合法表达式不应让 Register 失败: %v", err)
	}
	if err := s.StartScheduling(); err != nil {
		t.Fatalf("StartScheduling: %v", err)
	}
	entries := s.cron.Entries()
	if len(entries) != before+1 {
		t.Fatalf("注册后应新增 1 个任务，实际 %d", len(entries)-before)
	}

	entries[len(entries)-1].Job.Run()
	if got := runCount.Load(); got != 1 {
		t.Fatalf("调度器里的任务必须执行任务体，实际执行 %d 次", got)
	}
}

// TestSameNameEntriesShareShortestLockTTL 锁是任务级的：同一任务名下的条目必须共用同一个
// 锁 TTL，且取各条表达式推导值的最小值，否则持锁者在执行小时级那条时崩溃，10min 的锁会
// 把同任务分钟级那条也挡 10 分钟，"持锁者已死"的判据也会因为观察者与持锁者 TTL 不同而
// 误报。对齐只在同名任务内生效，且由共享单元格统一：同名条目指向同一个单元格
func TestSameNameEntriesShareShortestLockTTL(t *testing.T) {
	s := newTestScheduler(t)
	t.Cleanup(func() { s.cron.Stop() })
	for _, j := range []Job{
		{Name: "jobA", Expression: "0 0 * * * *", Run: noop}, // 单独推导为 10min
		{Name: "jobA", Expression: "0 * * * * *", Run: noop}, // 单独推导为 30s
		{Name: "jobB", Expression: "0 0 * * * *", Run: noop},
		{Name: "jobC", Expression: "0 */30 * * * *", Run: noop}, // 单独推导为 5min
		{Name: "jobC", Expression: "0 0 * * * *", Run: noop},
	} {
		if _, err := s.Register(j); err != nil {
			t.Fatalf("注册 %s/%q 失败: %v", j.Name, j.Expression, err)
		}
	}

	want := map[string]time.Duration{
		"jobA": 30 * time.Second, // 对齐到同任务里更短的那条
		"jobB": 10 * time.Minute, // 其它任务的短周期不能把它拉低
		"jobC": 5 * time.Minute,  // 对齐取最小值，不是取第一条或最后一条
	}
	cells := map[string]*lockTTLCell{}
	for _, entry := range s.entries {
		if entry.job.cell == nil {
			t.Fatalf("任务 %s 经调度器注册却没有共享 TTL 单元格", entry.job.name)
		}
		if got := entry.job.alignedLockTTL(); got != want[entry.job.name] {
			t.Errorf("任务 %s 的锁 TTL 应为 %v，实际 %v", entry.job.name, want[entry.job.name], got)
		}
		if cell, ok := cells[entry.job.name]; ok && cell != entry.job.cell {
			t.Errorf("任务 %s 的条目没有共用同一个 TTL 单元格", entry.job.name)
		}
		cells[entry.job.name] = entry.job.cell
	}
	if len(s.entries) != 5 {
		t.Fatalf("应注册 5 个条目，实际 %d", len(s.entries))
	}
}

// TestSharedLockWarnings 同一任务挂多条表达式时共用一把锁，同时到点只有一条能执行。
// 提示必须是"每新增一条让它成立的表达式报一次、按已注册条目去重"的：默认句柄下同名同调度
// 重复注册被 Register 拒绝、不进调度器也不提示（自定义 ID 可绕过判重，见 TestJobCustomID）；
// 空表达式同样被拒绝，也不参与抢锁
func TestSharedLockWarnings(t *testing.T) {
	capture := captureLogs(t)
	s := newTestLocalScheduler(t)
	t.Cleanup(func() { s.Stop() })

	sharedWarnings := func() []capturedLog {
		var out []capturedLog
		for _, entry := range capture.snapshot() {
			if entry.level == slog.LevelWarn && strings.Contains(entry.msg, "同一任务挂有多条定时表达式") {
				out = append(out, entry)
			}
		}
		return out
	}
	register := func(j Job) {
		t.Helper()
		if _, err := s.Register(j); err != nil {
			t.Fatalf("注册 %s/%q 失败: %v", j.Name, j.Expression, err)
		}
	}

	register(Job{Name: "jobA", Expression: "0 30 9 * * *", Run: noop})
	if got := sharedWarnings(); len(got) != 0 {
		t.Fatalf("单条表达式不该有共享锁提示，实际 %d 条", len(got))
	}
	// 同一表达式重复注册（两侧空格归一后相同）被拒绝：不进调度器，也不提示
	if _, err := s.Register(Job{Name: "jobA", Expression: " 0 30 9 * * * ", Run: noop}); err == nil {
		t.Fatal("同名同调度重复注册应让 Register 返回 error")
	}
	if got := sharedWarnings(); len(got) != 0 {
		t.Fatalf("被拒绝的重复注册不该提示，实际 %d 条", len(got))
	}
	// 空表达式被拒绝：它不进调度器，不参与抢锁
	if _, err := s.Register(Job{Name: "jobA", Expression: "   ", Run: noop}); err == nil {
		t.Fatal("空表达式应让 Register 返回 error")
	}
	if got := sharedWarnings(); len(got) != 0 {
		t.Fatalf("被拒绝的注册不该提示，实际 %d 条", len(got))
	}

	register(Job{Name: "jobA", Expression: "0 0 10 * * *", Run: noop})
	got := sharedWarnings()
	if len(got) != 1 {
		t.Fatalf("新增一条让它成立的表达式应提示 1 条，实际 %d 条: %+v", len(got), got)
	}
	if name := got[0].field(t, "jobName"); name != "jobA" {
		t.Errorf("提示应指向 jobA，实际 %v", name)
	}
	if want := "0 0 10 * * * | 0 30 9 * * *"; got[0].field(t, "expressions") != want {
		t.Errorf("表达式应去重后一并给出，want %q got %v", want, got[0].field(t, "expressions"))
	}
	// 等价写法经不同自定义 ID 注册后调度相同、不会竞争执行，不该再提示一次
	register(Job{Name: "jobA", ID: "jobA-alias", Expression: "30 9 * * *", Run: noop})
	if got := sharedWarnings(); len(got) != 1 {
		t.Fatalf("写法不同但调度相同的条目不该误报竞争执行，实际共 %d 条: %+v", len(got), got)
	}

	// 其它任务挂多条表达式时各自提示一次，不受 jobA 影响
	register(Job{Name: "jobB", Expression: "*/5 * * * * *", Run: noop})
	if got := sharedWarnings(); len(got) != 1 {
		t.Fatalf("单条表达式的任务不该提示，实际共 %d 条", len(got))
	}
}

// TestSchedulerLogsGoToSlogDefault 调度器自身的注册/启动日志一律走 slog.Default()：
// 没有日志注入点，调用方装了什么 handler 就输出到哪里
func TestSchedulerLogsGoToSlogDefault(t *testing.T) {
	capture := captureLogs(t)
	s := newTestScheduler(t)
	t.Cleanup(func() { s.cron.Stop() })
	if _, err := s.Register(Job{Name: "testSlogDefault", Expression: "0 0 5 31 2 *", Run: noop}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := s.StartScheduling(); err != nil {
		t.Fatalf("StartScheduling: %v", err)
	}
	var registered bool
	for _, entry := range capture.snapshot() {
		if entry.msg == "定时任务已注册" {
			registered = true
			if got := entry.field(t, "jobName"); got != "testSlogDefault" {
				t.Errorf("jobName 应为 testSlogDefault，实际 %v", got)
			}
			if got := entry.field(t, "zckg"); got != "zccorn" {
				t.Errorf("zckg 应为 zccorn，实际 %v", got)
			}
			// 标记 key 里的调度片段是位图十六进制：注册日志必须带上它，运维才反查得到表达式
			want := newPeriodJob(t, testKeyPrefix+":cjLock:testSlogDefault", "0 0 5 31 2 *").schedKey
			if got := entry.field(t, "schedKey"); got != want {
				t.Errorf("schedKey 应为 %q，实际 %v", want, got)
			}
		}
	}
	if !registered {
		t.Fatal("注册日志应经 slog.Default() 输出")
	}
}
