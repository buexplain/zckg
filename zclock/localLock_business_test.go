package zclock

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// 本文件是 LocalLock 的进程内业务语义测试：
//   - 不依赖 Redis、子进程或外部环境，所有用例在单进程内用多个 LocalLock 实例模拟并发任务；
//   - 业务副作用用普通计数器或注册表断言表达，重点验证「同一 key 同一时刻只有一个执行者」
//     与「失锁/丢弃租约后任务停止写入、新持有者能接管且不被旧持有者误删」；
//   - 进程崩溃后注册表随进程消失、跨进程接管与 Redis 侧故障（暂停/重启）无法在进程内模拟，
//     由 redisLock_business_test.go 覆盖；本文件用「停止续期并丢弃租约」近似副作用后失联的边界。

// TestLocalLockBusinessSingleFlight 验证多个独立实例并发争抢同一任务时临界区无重叠、无饥饿，
// 业务副作用总数精确匹配，且全部释放后注册表无残留。
func TestLocalLockBusinessSingleFlight(t *testing.T) {
	ctx := t.Context()
	key := localTestKey(t)
	const (
		workers = 24
		cycles  = 4
	)
	acquired := make([]atomic.Int32, workers)
	var inCritical atomic.Int32
	var overlap atomic.Bool
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			lock := NewLocalLock(key, 2*time.Second)
			<-start
			for range cycles {
				ok, err := lock.AcquireWithError(ctx, 10*time.Second)
				if !ok || err != nil {
					t.Errorf("worker %d 取锁失败: ok=%v err=%v", i, ok, err)
					return
				}
				acquired[i].Add(1)
				if n := inCritical.Add(1); n != 1 {
					overlap.Store(true)
				}
				time.Sleep(time.Millisecond)
				inCritical.Add(-1)
				if !lock.Release(ctx) {
					t.Errorf("worker %d 释放锁失败", i)
					return
				}
			}
		})
	}
	close(start)
	wg.Wait()

	if overlap.Load() {
		t.Fatal("高竞争下临界区出现重叠执行")
	}
	total := int32(0)
	for i := range workers {
		if got := acquired[i].Load(); got != cycles {
			t.Fatalf("worker %d 出现饥饿或重复执行，期望 %d 次，实际 %d 次", i, cycles, got)
		}
		total += acquired[i].Load()
	}
	if total != workers*cycles {
		t.Fatalf("业务副作用总数不正确，期望 %d，实际 %d", workers*cycles, total)
	}
	requireLocalStoreMissing(t, key)
}

// TestLocalLockBusinessLongTaskRenewsLease 验证任务耗时远超 TTL 时看门狗持续续期，
// 整个执行窗口内竞争者都取不到锁且任务 ctx 不失锁；正常释放后下一次取锁立即可得。
func TestLocalLockBusinessLongTaskRenewsLease(t *testing.T) {
	ctx := t.Context()
	key := localTestKey(t)
	const ttl = MinTTL
	lock := NewLocalLock(key, ttl)
	if !lock.Acquire(ctx, 0) {
		t.Fatal("取锁失败")
	}
	releaseLocalOnCleanup(t, lock)
	taskCtx, cancel := lock.Context(ctx)
	defer cancel()

	effects := 0
	deadline := time.Now().Add(4 * ttl)
	contender := NewLocalLock(key, ttl)
	for time.Now().Before(deadline) {
		ok, err := contender.AcquireWithError(ctx, 0)
		if err != nil {
			t.Fatalf("竞争取锁失败: %v", err)
		}
		if ok {
			if !contender.Release(ctx) {
				t.Fatal("竞争者意外取得锁后释放失败")
			}
			t.Fatal("长任务仍在执行，其他实例不应取得锁")
		}
		if taskCtx.Err() != nil {
			t.Fatalf("长任务执行期间不应失锁，cause=%v", context.Cause(taskCtx))
		}
		time.Sleep(20 * time.Millisecond)
	}
	effects++
	if taskCtx.Err() != nil {
		t.Fatalf("长任务结束时不应失锁，cause=%v", context.Cause(taskCtx))
	}
	if effects != 1 {
		t.Fatalf("长任务业务副作用应发生 1 次，实际 %d", effects)
	}
	if !lock.Release(ctx) {
		t.Fatal("长任务释放失败")
	}
	requireLocalStoreMissing(t, key)

	next := NewLocalLock(key, ttl)
	if !next.Acquire(ctx, 0) {
		t.Fatal("长任务正常释放后下一次取锁应立即成功")
	}
	if !next.Release(ctx) {
		t.Fatal("next 释放失败")
	}
	requireLocalStoreMissing(t, key)
}

// TestLocalLockBusinessPanicReleasesLock 验证任务 panic 时 defer 中的 Release 仍会释放锁，
// 新实例可立即取得锁，注册表无残留。
func TestLocalLockBusinessPanicReleasesLock(t *testing.T) {
	ctx := t.Context()
	key := localTestKey(t)
	const ttl = time.Second
	effects := 0
	func() {
		defer func() {
			r := recover()
			if r != "boom" {
				t.Fatalf("任务 panic 应原样传播，实际 recover=%v", r)
			}
		}()
		lock := NewLocalLock(key, ttl)
		if !lock.Acquire(ctx, 0) {
			t.Fatal("取锁失败")
		}
		defer func() {
			if !lock.Release(context.Background()) {
				t.Errorf("任务 panic 后收尾释放失败")
			}
		}()
		effects++
		panic("boom")
	}()
	if effects != 1 {
		t.Fatalf("panic 前业务副作用应发生 1 次，实际 %d", effects)
	}
	requireLocalStoreMissing(t, key)

	next := NewLocalLock(key, ttl)
	if !next.Acquire(ctx, 0) {
		t.Fatal("任务 panic 并释放后，新实例应立即取得锁")
	}
	if !next.Release(ctx) {
		t.Fatal("next 释放失败")
	}
	requireLocalStoreMissing(t, key)
}

// TestLocalLockBusinessParentCancelReleaseRetry 验证优雅停机路径：父 ctx 取消后任务 ctx 立即停止，
// 用已取消的父 ctx 释放不会确认成功且保留租约，换独立 ctx 重试后才能删除锁并让新实例立即取得锁。
func TestLocalLockBusinessParentCancelReleaseRetry(t *testing.T) {
	ctx := t.Context()
	key := localTestKey(t)
	lock := NewLocalLock(key, 2*time.Second)
	if !lock.Acquire(ctx, 0) {
		t.Fatal("取锁失败")
	}
	releaseLocalOnCleanup(t, lock)
	parent, cancelParent := context.WithCancel(ctx)
	taskCtx, cancelTask := lock.Context(parent)
	defer cancelTask()

	cancelParent()
	select {
	case <-taskCtx.Done():
	case <-time.After(time.Second):
		t.Fatal("父 ctx 取消后任务 ctx 应及时停止")
	}
	if cause := context.Cause(taskCtx); !errors.Is(cause, context.Canceled) {
		t.Fatalf("父 ctx 取消后任务 ctx 的 Cause 应为 context.Canceled，实际 %v", cause)
	}
	if lock.Release(parent) {
		t.Fatal("已取消的 ctx 释放不应确认成功")
	}
	if ttl, err := lock.PTTL(ctx); err != nil || ttl <= 0 {
		t.Fatalf("释放未确认时应保留租约，got ttl=%v err=%v", ttl, err)
	}
	if !lock.Release(ctx) {
		t.Fatal("换新 ctx 重试释放应成功")
	}
	requireLocalStoreMissing(t, key)

	next := NewLocalLock(key, 2*time.Second)
	if !next.Acquire(ctx, 0) {
		t.Fatal("释放成功后新实例应立即取得锁")
	}
	if !next.Release(ctx) {
		t.Fatal("next 释放失败")
	}
}

// TestLocalLockBusinessMultiKeyIsolation 验证不同 key（如不同租户）互不阻塞，
// 各自持有独立 token、业务副作用独立生效，释放后均无残留。
func TestLocalLockBusinessMultiKeyIsolation(t *testing.T) {
	ctx := t.Context()
	base := localTestKey(t)
	keyA, keyB := base+":tenant-a", base+":tenant-b"
	t.Cleanup(func() {
		deleteLocalLeaseForTest(keyA)
		deleteLocalLeaseForTest(keyB)
	})
	lockA := NewLocalLock(keyA, 2*time.Second)
	lockB := NewLocalLock(keyB, 2*time.Second)
	if !lockA.Acquire(ctx, 0) {
		t.Fatal("租户 A 取锁失败")
	}
	releaseLocalOnCleanup(t, lockA)
	contenderA := NewLocalLock(keyA, 2*time.Second)
	if ok, err := contenderA.AcquireWithError(ctx, 0); ok || err != nil {
		if ok {
			contenderA.Release(ctx)
		}
		t.Fatalf("同 key 另一实例不应取得锁，ok=%v err=%v", ok, err)
	}
	if !lockB.Acquire(ctx, 0) {
		t.Fatal("租户 B 不应被租户 A 的锁阻塞")
	}
	releaseLocalOnCleanup(t, lockB)

	tokenA, tokenB := requireLocalLeaseToken(t, keyA), requireLocalLeaseToken(t, keyB)
	if tokenA == tokenB {
		t.Fatal("不同 key 应持有各自独立的租约 token")
	}
	effectA, effectB := 0, 0
	effectA++
	effectB++
	if effectA != 1 || effectB != 1 {
		t.Fatalf("两个租户的业务副作用应各自生效 1 次，实际 A=%d B=%d", effectA, effectB)
	}
	if !lockA.Release(ctx) || !lockB.Release(ctx) {
		t.Fatal("释放租户锁失败")
	}
	requireLocalStoreMissing(t, keyA)
	requireLocalStoreMissing(t, keyB)
}

// TestLocalLockBusinessNestedDeadlockIsBounded 验证嵌套交叉加锁（A 持锁等 B、B 持锁等 A）时，
// 等待受 ctx 预算约束有界返回，不会永久挂死，且各自释放后注册表无残留。
func TestLocalLockBusinessNestedDeadlockIsBounded(t *testing.T) {
	ctx := t.Context()
	base := localTestKey(t)
	keyA, keyB := base+":a", base+":b"
	t.Cleanup(func() {
		deleteLocalLeaseForTest(keyA)
		deleteLocalLeaseForTest(keyB)
	})

	holdingA := make(chan struct{})
	holdingB := make(chan struct{})
	// 两次尝试都结束后才允许释放各自的锁：否则先超时的一方释放锁会通过通知唤醒另一方，
	// 让后者在自己 300ms 预算到期前的极短窗口里抢到锁，破坏「双方都持锁」的前提。
	releaseLocks := make(chan struct{})
	var attempts sync.WaitGroup
	attempts.Add(2)
	go func() {
		attempts.Wait()
		close(releaseLocks)
	}()
	run := func(name, ownKey, otherKey string, ownHeld, peerHeld chan struct{}) {
		lock := NewLocalLock(ownKey, 2*time.Second)
		if !lock.Acquire(ctx, 0) {
			close(ownHeld)
			t.Errorf("任务 %s 获取锁 %s 失败", name, ownKey)
			attempts.Done()
			<-releaseLocks
			return
		}
		defer func() {
			if !lock.Release(context.Background()) {
				t.Errorf("任务 %s 收尾释放锁 %s 失败", name, ownKey)
			}
		}()
		close(ownHeld)
		<-peerHeld

		attemptCtx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		defer cancel()
		other := NewLocalLock(otherKey, 2*time.Second)
		ok, err := other.AcquireWithError(attemptCtx, time.Second)
		if ok {
			other.Release(context.Background())
		}
		if ok || err != nil {
			t.Errorf("任务 %s 反向等待锁 %s 应超时失败，ok=%v err=%v", name, otherKey, ok, err)
		}
		if !errors.Is(attemptCtx.Err(), context.DeadlineExceeded) {
			t.Errorf("任务 %s 应因等待预算耗尽退出，ctxErr=%v", name, attemptCtx.Err())
		}
		attempts.Done()
		<-releaseLocks
	}
	var wg sync.WaitGroup
	wg.Go(func() { run("A", keyA, keyB, holdingA, holdingB) })
	wg.Go(func() { run("B", keyB, keyA, holdingB, holdingA) })
	wg.Wait()
	requireLocalStoreMissing(t, keyA)
	requireLocalStoreMissing(t, keyB)
}

// TestLocalLockBusinessLeaseLossTakeover 验证租约被外部移除后旧持有者经看门狗判定失锁、
// 任务 ctx 以 ErrLockLost 取消；新实例接管后旧持有者释放不会误删新持有者的租约。
func TestLocalLockBusinessLeaseLossTakeover(t *testing.T) {
	logs := captureRedisLockBusinessLogs(t)
	ctx := t.Context()
	key := localTestKey(t)
	const ttl = MinTTL
	holder := NewLocalLock(key, ttl)
	if !holder.Acquire(ctx, 0) {
		t.Fatal("holder 取锁失败")
	}
	releaseLocalOnCleanup(t, holder)
	taskCtx, cancel := holder.Context(ctx)
	defer cancel()

	deleteLocalLeaseForTest(key)
	requireLockLost(t, taskCtx)
	waitForLogContains(t, logs, 2*time.Second, watchdogLossLogNotOwner, key)
	requireWatchdogLossLogOnly(t, logs, key, watchdogLossLogNotOwner)

	contender := NewLocalLock(key, ttl)
	if ok, err := contender.AcquireWithError(ctx, 0); !ok || err != nil {
		t.Fatalf("租约丢失后新实例应接管，ok=%v err=%v", ok, err)
	}
	releaseLocalOnCleanup(t, contender)
	newToken := contender.id
	if !holder.Release(ctx) {
		t.Fatal("旧持有者释放失效租约应成功")
	}
	if token := requireLocalLeaseToken(t, key); token != newToken {
		t.Fatalf("旧持有者释放不应删除新持有者的租约，期望 token=%q 实际 %q", newToken, token)
	}
	if !contender.Release(ctx) {
		t.Fatal("contender 释放失败")
	}
	requireLocalStoreMissing(t, key)
}

// TestLocalLockBusinessAbandonedLeaseTakeover 验证持锁方未确认删除（已取消 ctx 的释放）后
// 看门狗停止续期，租约按 TTL 自然过期，阻塞等待的新实例接管；旧持有者重试释放不会误删新租约。
func TestLocalLockBusinessAbandonedLeaseTakeover(t *testing.T) {
	ctx := t.Context()
	key := localTestKey(t)
	const ttl = MinTTL
	holder := NewLocalLock(key, ttl)
	if !holder.Acquire(ctx, 0) {
		t.Fatal("holder 取锁失败")
	}
	releaseLocalOnCleanup(t, holder)
	oldToken := holder.id

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if holder.Release(canceled) {
		t.Fatal("已取消 ctx 的释放应返回 false")
	}
	if !localLeaseExistsForTest(key) {
		t.Fatal("释放未确认时应保留租约")
	}
	if ttl, err := holder.PTTL(ctx); err != nil || ttl <= 0 {
		t.Fatalf("释放未确认时应保留租约剩余时间，got ttl=%v err=%v", ttl, err)
	}

	contender := NewLocalLock(key, ttl)
	if ok, err := contender.AcquireWithError(ctx, 2*time.Second); !ok || err != nil {
		t.Fatalf("租约 TTL 过期后新实例应接管，ok=%v err=%v", ok, err)
	}
	releaseLocalOnCleanup(t, contender)
	newToken := contender.id
	if newToken == oldToken {
		t.Fatalf("新周期必须使用新的 token，first=%q current=%q", oldToken, newToken)
	}
	if !holder.Release(ctx) {
		t.Fatal("旧持有者换新 ctx 重试释放应成功清理本地 token")
	}
	if token := requireLocalLeaseToken(t, key); token != newToken {
		t.Fatalf("旧持有者重试释放不应误删新持有者的租约，期望 token=%q 实际 %q", newToken, token)
	}
	if !contender.Release(ctx) {
		t.Fatal("contender 释放失败")
	}
	requireLocalStoreMissing(t, key)
}

// TestLocalLockBusinessGracefulShutdownReleasesLock 验证优雅停机路径：任务执行副作用后收到
// 停机信号及时停止，使用独立 ctx 的 Release 删除锁并让新实例立即取得锁。
func TestLocalLockBusinessGracefulShutdownReleasesLock(t *testing.T) {
	ctx := t.Context()
	key := localTestKey(t)
	const ttl = 2 * time.Second
	lock := NewLocalLock(key, ttl)
	if !lock.Acquire(ctx, 0) {
		t.Fatal("取锁失败")
	}
	releaseLocalOnCleanup(t, lock)
	taskCtx, cancelTask := lock.Context(ctx)
	defer cancelTask()

	var effects atomic.Int32
	started := make(chan struct{})
	jobDone := make(chan struct{})
	go func() {
		defer close(jobDone)
		effects.Add(1)
		close(started)
		<-taskCtx.Done()
	}()
	<-started

	cancelTask()
	select {
	case <-jobDone:
	case <-time.After(time.Second):
		t.Fatal("优雅停机后任务未及时停止")
	}
	if effects.Load() != 1 {
		t.Fatalf("优雅停机前业务副作用应恰好发生 1 次，实际 %d", effects.Load())
	}
	if !lock.Release(context.Background()) {
		t.Fatal("优雅停机释放锁失败")
	}
	requireLocalStoreMissing(t, key)

	next := NewLocalLock(key, ttl)
	if !next.Acquire(ctx, 0) {
		t.Fatal("优雅停机释放后，新实例应立即取得锁")
	}
	if !next.Release(context.Background()) {
		t.Fatal("next 释放失败")
	}
	requireLocalStoreMissing(t, key)
}

// TestLocalLockBusinessLockIsNotReentrant 验证同一实例重复 Acquire 只刷新当前租约而非重入计数，
// 一次 Release 后其他实例即可取得锁，且新周期使用不同 token。
func TestLocalLockBusinessLockIsNotReentrant(t *testing.T) {
	ctx := t.Context()
	key := localTestKey(t)
	const ttl = 2 * time.Second
	lock := NewLocalLock(key, ttl)
	if !lock.Acquire(ctx, 0) {
		t.Fatal("首次取锁失败")
	}
	releaseLocalOnCleanup(t, lock)
	firstID := lock.id
	if firstID == "" {
		t.Fatal("首次取锁应生成非空 token")
	}
	if !lock.Acquire(ctx, 0) {
		t.Fatal("重复 Acquire 应刷新当前租约")
	}
	if lock.id != firstID {
		t.Fatalf("重复 Acquire 不应创建新周期，first=%q second=%q", firstID, lock.id)
	}
	if !lock.Release(ctx) {
		t.Fatal("一次 Release 应释放当前租约")
	}
	requireLocalStoreMissing(t, key)

	contender := NewLocalLock(key, ttl)
	if !contender.Acquire(ctx, 0) {
		t.Fatal("一次 Release 后其他实例应立即取得锁，锁不应按重入计数保留")
	}
	releaseLocalOnCleanup(t, contender)
	if contender.id == firstID {
		t.Fatal("新周期必须使用新的 token")
	}
	if !contender.Release(ctx) {
		t.Fatal("contender 释放失败")
	}
	requireLocalStoreMissing(t, key)
}

// TestLocalLockBusinessReleaseFailureRetry 从业务视角验证释放失败（已取消 ctx）后保留 token、
// 租约仍归本实例，重试释放成功并清除注册表条目。
func TestLocalLockBusinessReleaseFailureRetry(t *testing.T) {
	logs := captureRedisLockBusinessLogs(t)
	ctx := t.Context()
	key := localTestKey(t)
	lock := NewLocalLock(key, 2*time.Second)
	if !lock.Acquire(ctx, 0) {
		t.Fatal("取锁失败")
	}
	releaseLocalOnCleanup(t, lock)
	token := lock.id
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if lock.Release(canceled) {
		t.Fatal("首次释放失败时不应确认释放")
	}
	if lock.id != token {
		t.Fatalf("首次释放失败后应保留 token，first=%q current=%q", token, lock.id)
	}
	if got := requireLocalLeaseToken(t, key); got != token {
		t.Fatalf("首次释放失败后租约应仍归本实例，期望 token=%q 实际 %q", token, got)
	}
	if ttl, err := lock.PTTL(ctx); err != nil || ttl <= 0 {
		t.Fatalf("首次释放失败后应保留租约剩余时间，got ttl=%v err=%v", ttl, err)
	}
	if !lock.Release(ctx) {
		t.Fatal("换新 Context 重试后应释放成功")
	}
	requireLogContains(t, logs, "level=ERROR", "zckg=zclock", "Error on releasing lock", key, "context canceled")
	requireLocalStoreMissing(t, key)
}

// TestLocalLockBusinessRollingDeploymentCompatibility 模拟新旧版本（不同 TTL）并存期间
// 交替执行任务：两者不重叠、活跃计数归零，最终各完成一次业务且释放锁。
func TestLocalLockBusinessRollingDeploymentCompatibility(t *testing.T) {
	ctx := t.Context()
	key := localTestKey(t)
	executedOld := make(chan struct{})
	executedNew := make(chan struct{})
	stop := make(chan struct{})
	releaseStop := sync.OnceFunc(func() { close(stop) })
	defer releaseStop()

	var active, overlap, executions atomic.Int32
	var wg sync.WaitGroup
	runVersion := func(name string, ttl time.Duration, executed chan struct{}) {
		defer wg.Done()
		lock := NewLocalLock(key, ttl)
		for {
			if err := ctx.Err(); err != nil {
				t.Errorf("%s 滚动发布任务超时: %v", name, err)
				return
			}
			ok, err := lock.AcquireWithError(ctx, 100*time.Millisecond)
			if err != nil {
				t.Errorf("%s 取锁失败: %v", name, err)
				return
			}
			if !ok {
				continue
			}
			if n := active.Add(1); n > 1 {
				overlap.Add(1)
			}
			time.Sleep(10 * time.Millisecond)
			active.Add(-1)
			executions.Add(1)
			if !lock.Release(ctx) {
				t.Errorf("%s 释放锁失败", name)
				return
			}
			close(executed)
			<-stop
			return
		}
	}
	wg.Add(2)
	// 用不同 TTL 模拟滚动发布期间新旧版本并存。
	go runVersion("old", MinTTL, executedOld)
	go runVersion("new", 600*time.Millisecond, executedNew)

	for _, item := range []struct {
		name     string
		executed <-chan struct{}
	}{{"old", executedOld}, {"new", executedNew}} {
		select {
		case <-item.executed:
		case <-time.After(5 * time.Second):
			releaseStop()
			wg.Wait()
			t.Fatalf("%s 版本未在时限内完成业务任务", item.name)
		}
	}
	releaseStop()
	wg.Wait()

	if got := overlap.Load(); got != 0 {
		t.Fatalf("滚动发布期间新旧实例不应重叠执行业务，实际重叠 %d 次", got)
	}
	if got := active.Load(); got != 0 {
		t.Fatalf("滚动发布实例退出后活跃计数应归零，实际 %d", got)
	}
	if got := executions.Load(); got != 2 {
		t.Fatalf("新旧版本应各完成 1 次业务任务，实际共执行 %d 次", got)
	}
	requireLocalStoreMissing(t, key)
}

// TestLocalLockBusinessExactlyOnceBoundary 验证锁本身不是 exactly-once：
// 持锁方在副作用后未确认删除并停止续期时，租约按 TTL 过期被接管，接管者会再次执行副作用；
// 配合幂等键才能避免重复生效。
func TestLocalLockBusinessExactlyOnceBoundary(t *testing.T) {
	run := func(t *testing.T, idempotent bool) {
		ctx := t.Context()
		key := localTestKey(t)
		const ttl = MinTTL
		holder := NewLocalLock(key, ttl)
		if !holder.Acquire(ctx, 0) {
			t.Fatal("holder 取锁失败")
		}
		releaseLocalOnCleanup(t, holder)

		sideEffects, idempotencyClaimed := 0, false
		apply := func() bool {
			if idempotent {
				if idempotencyClaimed {
					return false
				}
				idempotencyClaimed = true
			}
			sideEffects++
			return true
		}
		if !apply() {
			t.Fatal("首次业务副作用应生效")
		}
		// 副作用后不确认删除：停止续期并保留租约，模拟持锁方在释放前失联。
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if holder.Release(canceled) {
			t.Fatal("已取消 ctx 的释放应返回 false")
		}

		contender := NewLocalLock(key, ttl)
		if ok, err := contender.AcquireWithError(ctx, 2*time.Second); !ok || err != nil {
			t.Fatalf("租约过期后接管失败，ok=%v err=%v", ok, err)
		}
		releaseLocalOnCleanup(t, contender)
		applied := apply()
		if idempotent {
			if applied {
				t.Fatal("幂等业务副作用不应重复生效")
			}
			if sideEffects != 1 {
				t.Fatalf("幂等业务副作用应只生效 1 次，实际 %d", sideEffects)
			}
		} else {
			if !applied {
				t.Fatal("仅靠锁时接管任务应再次执行业务副作用")
			}
			if sideEffects != 2 {
				t.Fatalf("仅靠锁应观察到重复副作用，实际 %d", sideEffects)
			}
		}
		if !contender.Release(ctx) {
			t.Fatal("contender 释放失败")
		}
		requireLocalStoreMissing(t, key)
	}
	t.Run("lock-alone-allows-duplicate", func(t *testing.T) { run(t, false) })
	t.Run("idempotent-effect", func(t *testing.T) { run(t, true) })
}

// TestLocalLockBusinessLockObservability 验证业务可观测性：
// 正常竞争不记错误日志；失锁日志带原因与 key；释放失败日志带错误详情。
func TestLocalLockBusinessLockObservability(t *testing.T) {
	t.Run("normal-contention", func(t *testing.T) {
		logs := captureRedisLockBusinessLogs(t)
		ctx := t.Context()
		key := localTestKey(t)
		holder := NewLocalLock(key, 30*time.Second)
		if !holder.Acquire(ctx, 0) {
			t.Fatal("holder 取锁失败")
		}
		releaseLocalOnCleanup(t, holder)
		contender := NewLocalLock(key, 30*time.Second)
		if contender.Acquire(ctx, 0) {
			contender.Release(ctx)
			t.Fatal("正常竞争时 contender 不应取得锁")
		}
		if strings.Contains(logs.String(), "Error on acquiring lock") {
			t.Fatalf("正常竞争不应记录取锁错误日志: %s", logs.String())
		}
	})

	t.Run("lock-loss", func(t *testing.T) {
		logs := captureRedisLockBusinessLogs(t)
		ctx := t.Context()
		key := localTestKey(t)
		const ttl = MinTTL
		holder := NewLocalLock(key, ttl)
		if !holder.Acquire(ctx, 0) {
			t.Fatal("holder 取锁失败")
		}
		releaseLocalOnCleanup(t, holder)
		task, cancel := holder.Context(ctx)
		defer cancel()
		deleteLocalLeaseForTest(key)
		requireLockLost(t, task)
		waitForLogContains(t, logs, 2*time.Second, watchdogLossLogNotOwner, key)
		select {
		case <-holder.watchdogDone:
		case <-time.After(time.Second):
			t.Fatal("失锁后看门狗未退出")
		}
		requireWatchdogLossLogOnly(t, logs, key, watchdogLossLogNotOwner)
	})

	t.Run("release-failure", func(t *testing.T) {
		logs := captureRedisLockBusinessLogs(t)
		ctx := t.Context()
		key := localTestKey(t)
		lock := NewLocalLock(key, 30*time.Second)
		if !lock.Acquire(ctx, 0) {
			t.Fatal("取锁失败")
		}
		releaseLocalOnCleanup(t, lock)
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if lock.Release(canceled) {
			t.Fatal("注入释放失败时不应确认释放")
		}
		requireLogContains(t, logs, "level=ERROR", "zckg=zclock", "Error on releasing lock", key, "context canceled")
	})
}
