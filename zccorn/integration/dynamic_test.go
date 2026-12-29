package integration

import (
	"context"
	"testing"
	"time"
)

// 本文件证明运行期增删的任务与启动期任务走同一套跨进程闸门：
// 注册与移除是进程内的，但任务锁与周期幂等标记仍落在共享 Redis 上

// TestRuntimeRegisteredJobKeepsCrossProcessGates 两个进程都在开始触发之后才注册同一个任务：
// 每个周期仍然恰好执行一次（既不重复也不漏），两个实例都确实参与了竞争
func TestRuntimeRegisteredJobKeepsCrossProcessGates(t *testing.T) {
	client := mustRedis(t)
	prefix := newPrefix(t)
	cleanPrefix(t, client, prefix)
	const (
		jobName = "itDynamicOnce"
		tickSec = 5
	)

	spec := instanceSpec{
		Scenario:   scenarioDynamic,
		RedisAddr:  redisAddr(),
		KeyPrefix:  prefix,
		JobName:    jobName,
		Expression: "*/5 * * * * *",
		DurationMs: 12000,
	}
	specA, specB := spec, spec
	specA.ID, specB.ID = "A", "B"

	a, b := startInstance(t, specA), startInstance(t, specB)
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
		if got := perTick[window]; len(got) != 1 {
			t.Errorf("周期窗口 %d 应恰好执行 1 次，实际 %d 次：%+v", window, len(got), got)
		}
	}

	// 两个实例都必须留下参与过竞争的证据：执行过，或记过首次跳过
	for _, r := range []instanceResult{ra, rb} {
		if len(r.Execs) == 0 && len(r.logsWith("跳过本次触发")) == 0 {
			t.Errorf("实例 %s 既没执行也没留下跳过日志：运行期注册的任务没有参与竞争", r.ID)
		}
		if errs := r.errorLogs(); len(errs) != 0 {
			t.Errorf("实例 %s 在稳态竞争下输出了 %d 条 Error：%+v", r.ID, len(errs), errs)
		}
	}

	// 全部实例停止后任务锁必须已经释放，而不是等 TTL 自然过期
	if n, err := client.Exists(context.Background(), prefix+":cjLock:"+jobName).Result(); err != nil {
		t.Fatalf("查任务锁失败: %v", err)
	} else if n != 0 {
		t.Error("所有实例停止后任务锁仍在 Redis 上：锁没有跑完立刻释放")
	}
}

// TestUnregisterStopsOnlyThatInstance 一个实例在运行中途摘掉自己的任务：
// 它此后再也不触发，另一个实例不受影响继续执行，同一秒里仍然只执行一次
func TestUnregisterStopsOnlyThatInstance(t *testing.T) {
	client := mustRedis(t)
	prefix := newPrefix(t)
	cleanPrefix(t, client, prefix)
	const jobName = "itDynamicRemove"

	specA := instanceSpec{
		ID:         "A",
		Scenario:   scenarioDynamic,
		RedisAddr:  redisAddr(),
		KeyPrefix:  prefix,
		JobName:    jobName,
		Expression: "* * * * * *",
		DurationMs: 8000,
	}
	specB := specA
	specB.ID = "B"
	specB.UnregisterAfterMs = 3000

	// 先让 B 单独跑出至少一个周期再拉起 A：否则"B 移除后不再触发"可能只是它一次都没抢到过
	b := startInstance(t, specB)
	waitFor(t, 15*time.Second, "实例 B 运行期注册的任务执行过", func() bool {
		return len(scanKeys(t, client, prefix+":cjLock:"+jobName+":ran:*")) > 0
	})
	a := startInstance(t, specA)
	ra, rb := a.wait(t), b.wait(t)

	removedAt := rb.Times["unregisteredAt"]
	if removedAt == 0 {
		t.Fatalf("实例 B 没有交回移除时刻：%v", rb.Times)
	}
	if took := rb.Times["unregisterTookNs"]; took < 0 || took > int64(250*time.Millisecond) {
		t.Errorf("Unregister 应及时返回并完成摘除，实际耗时 %v：%v", time.Duration(took), rb.Times)
	}
	// 场景已把移除调用对齐到两次 tick 之间；此时再出现的执行只可能是移除后仍被触发
	var before, after int
	for _, e := range rb.Execs {
		if e.StartUnix < removedAt {
			before++
		} else {
			after++
		}
	}
	if before == 0 {
		t.Fatalf("实例 B 移除前一次都没执行过：无法证明移除后的静默来自 Unregister：%+v", rb.Execs)
	}
	if after != 0 {
		t.Errorf("实例 B 移除后仍触发了 %d 次：Unregister 没有阻止后续触发：%+v", after, rb.Execs)
	}

	var aAfter int
	for _, e := range ra.Execs {
		if e.StartUnix > removedAt {
			aAfter++
		}
	}
	if aAfter == 0 {
		t.Errorf("实例 B 移除后实例 A 一次都没执行：摘掉一个实例的任务不该影响其它实例：%+v", ra.Execs)
	}

	perSecond := map[int64][]execRecord{}
	for _, e := range mergeExecs(ra, rb) {
		sec := e.StartUnix / int64(time.Second)
		perSecond[sec] = append(perSecond[sec], e)
	}
	for sec, got := range perSecond {
		if len(got) > 1 {
			t.Errorf("第 %d 秒执行了 %d 次：运行期注册的任务没有走跨进程闸门：%+v", sec, len(got), got)
		}
	}
}
