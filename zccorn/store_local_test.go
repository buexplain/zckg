package zccorn

import (
	"bytes"
	"context"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/buexplain/zckg/zclock"
)

// 本文件覆盖单机内存后端（NewLocal / zclock.LocalLock / localMarker）：互斥、释放、
// 周期幂等、标记过期与并发认领。
//
// 全部用例不碰 Redis：本地后端的存在意义就是"不部署 Redis 也能跑"，
// 用例一旦依赖 Redis，就测不到它与 Redis 实现的差异
//
// zclock 的进程内租约表是包级全局的、且租约带 TTL：锁不释放会一直占着 key，同一进程内
// 后续用例（以及 -count=2 的第二遍）会抢不到锁。因此每把抢到手的锁都登记到 t.Cleanup 释放

// releaseOnCleanup 用例结束时释放一把锁：未持锁的实例释放是幂等的，不会误放别人的锁
func releaseOnCleanup(t *testing.T, lock zclock.Locker) {
	t.Helper()
	t.Cleanup(func() { lock.Release(context.Background()) })
}

// TestLocalLockerMutualExclusion 同一任务锁同时只有一个持锁者；锁是任务级的，
// 不同 key 之间互不影响
func TestLocalLockerMutualExclusion(t *testing.T) {
	s := newTestLocalScheduler(t)
	ctx := context.Background()
	const key = testKeyPrefix + ":cjLock:localMutex"

	holder := s.cfg.newLock(key, 10*time.Second)
	releaseOnCleanup(t, holder)
	acquired, err := holder.AcquireWithError(ctx, 0)
	if !acquired || err != nil {
		t.Fatalf("首个抢锁应成功: acquired=%v err=%v", acquired, err)
	}

	other := s.cfg.newLock(key, 10*time.Second)
	acquired, err = other.AcquireWithError(ctx, 0)
	if acquired || err != nil {
		t.Fatalf("持锁期间别人不该抢到: acquired=%v err=%v", acquired, err)
	}

	// 另一个任务的锁与它无关
	unrelated := s.cfg.newLock(key+":other", 10*time.Second)
	releaseOnCleanup(t, unrelated)
	if acquired, err := unrelated.AcquireWithError(ctx, 0); !acquired || err != nil {
		t.Fatalf("不同 key 的锁不该互相阻塞: acquired=%v err=%v", acquired, err)
	}
	unrelated.Release(ctx)
}

// TestLocalLockerSharedAcrossSchedulers zclock 的进程内租约表是包级全局的：同进程内
// 再建一个调度器、keyPrefix 相同时，两者抢的是同一把锁
func TestLocalLockerSharedAcrossSchedulers(t *testing.T) {
	ctx := context.Background()
	const key = testKeyPrefix + ":cjLock:localShared"

	holder := newTestLocalScheduler(t).cfg.newLock(key, 10*time.Second)
	releaseOnCleanup(t, holder)
	if acquired, err := holder.AcquireWithError(ctx, 0); !acquired || err != nil {
		t.Fatalf("首个调度器抢锁应成功: acquired=%v err=%v", acquired, err)
	}

	other := newTestLocalScheduler(t).cfg.newLock(key, 10*time.Second)
	if acquired, err := other.AcquireWithError(ctx, 0); acquired || err != nil {
		t.Fatalf("同进程另一个调度器不该抢到同一把锁: acquired=%v err=%v", acquired, err)
	}
}

// TestLocalLockerRelease 释放后别人能抢到；重复释放、以及没抢到锁的实例释放，
// 都不得误放别人后来抢到的锁（zccorn 只保证调用一次 Release，实现仍须容忍）
func TestLocalLockerRelease(t *testing.T) {
	s := newTestLocalScheduler(t)
	ctx := context.Background()
	const key = testKeyPrefix + ":cjLock:localRelease"

	holder := s.cfg.newLock(key, 10*time.Second)
	if acquired, err := holder.AcquireWithError(ctx, 0); !acquired || err != nil {
		t.Fatalf("首个抢锁应成功: acquired=%v err=%v", acquired, err)
	}
	holder.Release(ctx)
	holder.Release(ctx)

	next := s.cfg.newLock(key, 10*time.Second)
	releaseOnCleanup(t, next)
	if acquired, err := next.AcquireWithError(ctx, 0); !acquired || err != nil {
		t.Fatalf("释放后应能抢到: acquired=%v err=%v", acquired, err)
	}

	// 已释放的实例再次释放、没抢到锁的实例释放，都不该动别人手里的锁
	holder.Release(ctx)
	loser := s.cfg.newLock(key, 10*time.Second)
	if acquired, err := loser.AcquireWithError(ctx, 0); acquired || err != nil {
		t.Fatalf("抢锁应失败: acquired=%v err=%v", acquired, err)
	}
	loser.Release(ctx)

	third := s.cfg.newLock(key, 10*time.Second)
	if acquired, err := third.AcquireWithError(ctx, 0); acquired || err != nil {
		t.Fatalf("别人仍持锁时不该被误放: acquired=%v err=%v", acquired, err)
	}
}

// TestLocalLockerConcurrentAcquire 并发抢同一把锁恰好一个成功，
// 且未抢到的一方释放后不影响持锁者
func TestLocalLockerConcurrentAcquire(t *testing.T) {
	s := newTestLocalScheduler(t)
	ctx := context.Background()
	const key = testKeyPrefix + ":cjLock:localConcurrent"
	const contenders = 32

	var wg sync.WaitGroup
	var wins atomic.Int32
	start := make(chan struct{})
	lockers := make([]zclock.Locker, contenders)
	for i := range lockers {
		lockers[i] = s.cfg.newLock(key, 10*time.Second)
		releaseOnCleanup(t, lockers[i])
	}
	for _, lock := range lockers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			acquired, err := lock.AcquireWithError(ctx, 0)
			if err != nil {
				t.Errorf("抢锁不该报错: %v", err)
				return
			}
			if acquired {
				wins.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()

	if got := wins.Load(); got != 1 {
		t.Fatalf("并发抢锁应恰好 1 个成功，实际 %d", got)
	}
	for _, lock := range lockers {
		lock.Release(ctx)
	}
	final := s.cfg.newLock(key, 10*time.Second)
	releaseOnCleanup(t, final)
	if acquired, err := final.AcquireWithError(ctx, 0); !acquired || err != nil {
		t.Fatalf("全部释放后应能抢到: acquired=%v err=%v", acquired, err)
	}
}

// TestLocalMarkerExpires 标记到期后重新可认领；过期标记必须被清掉，
// 进程内没有后台过期，不清会让标记 key 无限增长
func TestLocalMarkerExpires(t *testing.T) {
	s := newTestLocalScheduler(t)
	marker, ok := s.cfg.marker.(*localMarker)
	if !ok {
		t.Fatalf("NewLocal 应装配进程内周期标记，实际 %T", s.cfg.marker)
	}
	ctx := context.Background()
	const key = testKeyPrefix + ":ran:local:expiry"

	if claimed, err := marker.claim(ctx, key, "machineA", 200*time.Millisecond); !claimed || err != nil {
		t.Fatalf("首次认领应成功: claimed=%v err=%v", claimed, err)
	}
	if claimed, err := marker.claim(ctx, key, "machineB", time.Minute); claimed || err != nil {
		t.Fatalf("有效期内的重复认领应被挡: claimed=%v err=%v", claimed, err)
	}

	time.Sleep(250 * time.Millisecond)
	if claimed, err := marker.claim(ctx, key, "machineB", time.Minute); !claimed || err != nil {
		t.Fatalf("标记过期后应能重新认领: claimed=%v err=%v", claimed, err)
	}

	const stale = testKeyPrefix + ":ran:local:stale"
	if claimed, err := marker.claim(ctx, stale, "machineA", 20*time.Millisecond); !claimed || err != nil {
		t.Fatalf("首次认领应成功: claimed=%v err=%v", claimed, err)
	}
	time.Sleep(60 * time.Millisecond)
	if claimed, err := marker.claim(ctx, testKeyPrefix+":ran:local:fresh", "machineA", time.Minute); !claimed || err != nil {
		t.Fatalf("新 key 认领应成功: claimed=%v err=%v", claimed, err)
	}
	marker.mu.Lock()
	_, stillStale := marker.marks[stale]
	marker.mu.Unlock()
	if stillStale {
		t.Fatal("过期标记应在下一次认领时被清掉，否则 key 会无限增长")
	}
}

// TestLocalMarkerConcurrentclaim 并发认领同一周期的标记恰好一个成功
func TestLocalMarkerConcurrentclaim(t *testing.T) {
	s := newTestLocalScheduler(t)
	ctx := context.Background()
	const key = testKeyPrefix + ":ran:local:concurrent"
	const contenders = 32

	var wg sync.WaitGroup
	var wins atomic.Int32
	start := make(chan struct{})
	for range contenders {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			claimed, err := s.cfg.marker.claim(ctx, key, "machineA", time.Minute)
			if err != nil {
				t.Errorf("认领不该报错: %v", err)
				return
			}
			if claimed {
				wins.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()

	if got := wins.Load(); got != 1 {
		t.Fatalf("并发认领同一周期应恰好 1 个成功，实际 %d", got)
	}
}

// TestLocalMarkerSharedAcrossSchedulers 同进程内两个同 keyPrefix 的本地调度器，
// 同一周期只执行一次：zclock 的进程内租约表是包级全局的，周期标记必须与它同范围，
// 否则锁互斥成立、周期幂等不成立
func TestLocalMarkerSharedAcrossSchedulers(t *testing.T) {
	const jobName = "testLocalMarkerShared"
	var a, b atomic.Int32
	jA := newTestJob(t, testJobSpec{jobName: jobName, expression: "0 30 9 * * *", lockTTL: 10 * time.Second, local: true})
	jA.fn = func(context.Context) error { a.Add(1); return nil }
	jB := newTestJob(t, testJobSpec{jobName: jobName, expression: "0 30 9 * * *", lockTTL: 10 * time.Second, local: true})
	jB.fn = func(context.Context) error { b.Add(1); return nil }

	ctx := context.Background()
	now := time.Now()
	jA.run(ctx, now)
	jB.run(ctx, now)
	if a.Load() != 1 || b.Load() != 0 {
		t.Fatalf("同一周期只应由先到的一方执行一次，实际 A=%d B=%d", a.Load(), b.Load())
	}

	// 换到下一个周期：标记落到另一个桶，B 可以执行
	jB.run(ctx, now.Add(48*time.Hour))
	if b.Load() != 1 {
		t.Fatalf("换周期后 B 应执行 1 次，实际 %d 次", b.Load())
	}
}

// TestLocalAcquireCancelledContext 单机后端下"没抢到锁"与"ctx 已取消"都不算故障：
// 前者静默跳过（与 zclock 同口径返回 (false, nil)），后者不告警
func TestLocalAcquireCancelledContext(t *testing.T) {
	s := newTestLocalScheduler(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	acquired, err := s.cfg.newLock(testKeyPrefix+":cjLock:localCancelled", 10*time.Second).AcquireWithError(ctx, 0)
	if acquired || err != nil {
		t.Fatalf("ctx 已取消应返回 (false, nil)，与 zclock 同口径: acquired=%v err=%v", acquired, err)
	}
	if _, err := s.cfg.marker.claim(ctx, testKeyPrefix+":ran:local:cancelled", "machineA", time.Minute); err == nil {
		t.Fatal("ctx 已取消时认领应失败，调用方据此判断不是故障")
	}
}

// waitForLocalMarkerBlockedOnMutex 等待认领 goroutine 确实阻塞在标记表的互斥锁上：
// 仅睡几毫秒不能确定它已进入 claim，用运行栈确认才能把后面的取消钉在该分支上
func waitForLocalMarkerBlockedOnMutex(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		stack := make([]byte, 1<<20)
		n := runtime.Stack(stack, true)
		if bytes.Contains(stack[:n], []byte("sync.(*Mutex).Lock")) &&
			bytes.Contains(stack[:n], []byte("localMarker).claim")) {
			return
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("认领 goroutine 未阻塞在标记表互斥锁上，当前栈：\n%s", stack[:n])
		}
		runtime.Gosched()
	}
}

// TestLocalMarkerCancelledWhileWaiting 认领在等待进程内互斥锁期间 ctx 被取消：
// 拿到锁后必须复查 ctx，返回 (false, context canceled) 且不得写入标记
func TestLocalMarkerCancelledWhileWaiting(t *testing.T) {
	s := newTestLocalScheduler(t)
	marker, ok := s.cfg.marker.(*localMarker)
	if !ok {
		t.Fatalf("NewLocal 应装配进程内周期标记，实际 %T", s.cfg.marker)
	}
	const key = testKeyPrefix + ":ran:local:cancelWhileWaiting"
	ctx, cancel := context.WithCancel(context.Background())
	marker.mu.Lock()
	var unlockOnce sync.Once
	unlock := func() { unlockOnce.Do(marker.mu.Unlock) }
	defer unlock()

	type claimResult struct {
		claimed bool
		err     error
	}
	result := make(chan claimResult, 1)
	go func() {
		claimed, err := marker.claim(ctx, key, "machineA", time.Minute)
		result <- claimResult{claimed: claimed, err: err}
	}()
	waitForLocalMarkerBlockedOnMutex(t)
	cancel()
	unlock()

	select {
	case got := <-result:
		if got.claimed || !errors.Is(got.err, context.Canceled) {
			t.Fatalf("等待锁期间 ctx 取消应返回 (false, context canceled)，实际 claimed=%v err=%v", got.claimed, got.err)
		}
	case <-time.After(time.Second):
		t.Fatal("ctx 取消后认领未及时返回")
	}
	marker.mu.Lock()
	_, exists := marker.marks[key]
	marker.mu.Unlock()
	if exists {
		t.Fatal("ctx 已取消的认领不得写入标记")
	}
}
