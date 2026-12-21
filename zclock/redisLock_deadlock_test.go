package zclock

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/redis/go-redis/v9"
)

// 本文件专测“会不会挂死”：所有入口在最坏交错下都必须有界返回，
// 覆盖三种此前无用例的挂死形态——
//   - 与卡在 DEL 上的 Release 交错时，Context / Acquire 排在实例互斥锁上必须照常返回；
//   - 客户端不回包时，eval 的发命令 goroutine 在客户端恢复后必须退出，否则每次超时都会泄漏一个 goroutine；
//   - 同实例并发取锁只允许有一个周期，不能互相挂住或叠出两个看门狗。
// 全部使用脚本替身，不需要 Redis。

func contextDuringHungRelease(lock *RedisLock, parent context.Context, got chan<- context.Context) {
	ctx, _ := lock.Context(parent)
	got <- ctx
}

func acquireDuringHungRelease(lock *RedisLock, result chan<- bool) {
	ok, err := lock.AcquireWithError(context.Background(), time.Minute)
	result <- ok && err == nil
}

// TestContextDuringHungReleaseDoesNotHang Release 持有实例互斥锁、DEL 卡住不回时，
// 并发的 Context（文档允许“与释放交错”）只能等互斥锁，不得挂死；
// Release 一开始就置 status=false，等它让出锁后 Context 必须按“未持锁”契约原样返回 parent
func TestContextDuringHungReleaseDoesNotHang(t *testing.T) {
	ctx := t.Context()
	entered, unblock := make(chan struct{}), make(chan struct{})
	onDelete := sync.OnceFunc(func() { close(entered) })
	allowDelete := sync.OnceFunc(func() { close(unblock) })
	defer allowDelete()
	stub := &stubRedis{
		renewFunc: func(int) (any, error) { return int64(1), nil },
		delFunc:   func() { onDelete(); <-unblock },
	}
	lock := NewRedisLock(stub, t.Name(), time.Second)
	if !lock.Acquire(ctx, 0) {
		t.Fatal("上锁失败")
	}

	released := make(chan bool, 1)
	go func() { released <- lock.Release(context.Background()) }()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("Release 未发起 DEL")
	}

	parent := context.Background()
	got := make(chan context.Context, 1)
	go contextDuringHungRelease(lock, parent, got)
	waitForCallerBlockedOnInstanceMutex(t, "contextDuringHungRelease")
	select {
	case <-got:
		t.Fatal("Release 持有实例互斥锁时 Context 不应返回")
	default:
	}
	select {
	case <-released:
		t.Fatal("DEL 卡住时 Release 不应返回")
	default:
	}

	allowDelete()
	select {
	case ok := <-released:
		if !ok {
			t.Fatal("DEL 恢复后 Release 应成功")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("DEL 恢复后 Release 未返回，实例互斥锁未释放")
	}
	select {
	case gotCtx := <-got:
		if gotCtx != parent {
			t.Fatal("Release 已开始释放，之后的 Context 应按未持锁契约原样返回 parent")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Release 完成后 Context 仍未返回，可能永久阻塞在实例互斥锁上")
	}
}

// TestAcquireDuringHungReleaseDoesNotHang 误用形态（文档不允许与释放并发，但也不能挂死）：
// Release 卡在 DEL 上时，同实例的取锁排在实例互斥锁后面，DEL 恢复后必须返回；
// 此时 Release 已释放租约，本次取锁按新取锁处理，用新 token 开新周期
func TestAcquireDuringHungReleaseDoesNotHang(t *testing.T) {
	ctx := t.Context()
	entered, unblock := make(chan struct{}), make(chan struct{})
	onDelete := sync.OnceFunc(func() { close(entered) })
	allowDelete := sync.OnceFunc(func() { close(unblock) })
	defer allowDelete()
	stub := &stubRedis{
		renewFunc: func(int) (any, error) { return int64(1), nil },
		delFunc:   func() { onDelete(); <-unblock },
	}
	lock := NewRedisLock(stub, t.Name(), time.Second)
	if !lock.Acquire(ctx, 0) {
		t.Fatal("上锁失败")
	}
	firstID := lock.id

	released := make(chan bool, 1)
	go func() { released <- lock.Release(context.Background()) }()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("Release 未发起 DEL")
	}

	result := make(chan bool, 1)
	go acquireDuringHungRelease(lock, result)
	waitForCallerBlockedOnInstanceMutex(t, "acquireDuringHungRelease")
	select {
	case <-result:
		t.Fatal("Release 持有实例互斥锁时取锁不应返回")
	default:
	}

	allowDelete()
	select {
	case ok := <-released:
		if !ok {
			t.Fatal("DEL 恢复后 Release 应成功")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("DEL 恢复后 Release 未返回")
	}
	select {
	case ok := <-result:
		if !ok {
			t.Fatal("Release 完成后取锁应按新取锁成功")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Release 完成后取锁仍未返回，可能永久阻塞在实例互斥锁上")
	}
	if lock.id == "" || lock.id == firstID {
		t.Fatalf("Release 之后的取锁应使用新 token 开新周期，first=%q current=%q", firstID, lock.id)
	}
	if !lock.Release(context.Background()) {
		t.Fatal("收尾释放失败")
	}
}

// TestAbandonedAcquireSenderExitsWhenClientUnblocks 客户端不按 ctx 返回时，eval 外层按预算
// 返回、发命令的 goroutine 留在客户端里：客户端恢复后它必须走“ctx 已取消”分支补清理并退出。
// 两个阶段各钉一半协议：预算到点前就要返回（外层必须能放弃等待），
// 客户端恢复后必须发出按 token 的清理 DEL 并退光 goroutine（不得泄漏）
func TestAbandonedAcquireSenderExitsWhenClientUnblocks(t *testing.T) {
	entered, unblock := make(chan struct{}), make(chan struct{})
	onEval := sync.OnceFunc(func() { close(entered) })
	allowEval := sync.OnceFunc(func() { close(unblock) })
	defer allowEval()
	var mu sync.Mutex
	deleteCount := 0
	client := &evalRedis{eval: func(_ context.Context, script string, _ []string, _ ...any) *redis.Cmd {
		switch script {
		case lockLuaScript:
			onEval()
			<-unblock
			return redis.NewCmdResult("OK", nil)
		case delLuaScript:
			mu.Lock()
			deleteCount++
			mu.Unlock()
			return redis.NewCmdResult(int64(1), nil)
		default:
			return redis.NewCmdResult(int64(1), nil)
		}
	}}
	// ttl = MinTTL → 单次取锁预算 = MinTTL - MinTTL/6，客户端全程不回也不用等满 5s
	lock := NewRedisLock(client, t.Name(), MinTTL)
	baseline := runtime.NumGoroutine()

	start := time.Now()
	ok, err := lock.AcquireWithError(context.Background(), 0)
	if ok || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("客户端不回包时应按预算返回取锁失败，实际 (%v, %v)", ok, err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("取锁应由库自己掐表在预算内返回，客户端仍未回包，实际 %v", elapsed)
	}
	select {
	case <-entered:
	default:
		t.Fatal("用例未实际发出取锁命令")
	}
	mu.Lock()
	if deleteCount != 0 {
		mu.Unlock()
		t.Fatal("客户端还没恢复，不应提前发出清理 DEL")
	}
	mu.Unlock()

	// 客户端恢复：迟到的 OK 不得采信，但发命令的 goroutine 要补上清理再退出
	allowEval()
	deadline := time.Now().Add(3 * time.Second)
	for {
		mu.Lock()
		got := deleteCount
		mu.Unlock()
		if got >= 1 {
			break
		}
		if !time.Now().Before(deadline) {
			t.Fatal("迟到的成功回包没有触发按 token 的清理 DEL")
		}
		time.Sleep(10 * time.Millisecond)
	}
	for {
		if n := runtime.NumGoroutine(); n <= baseline {
			break
		} else if !time.Now().Before(deadline) {
			t.Fatalf("发命令的 goroutine 未退出，泄漏 %d 个", n-baseline)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestConcurrentAcquireKeepsSingleCycle 同实例并发取锁是误用（文档不允许），
// 但内部按实例互斥锁串行后必须仍只有一个周期：后到的一次只能刷新当前租约，
// 不得叠出第二个看门狗、不得更换 token，也不得互相挂住。
// 用合成时钟推进一个续期间隔，断言只有看门狗发出一次续期。
func TestConcurrentAcquireKeepsSingleCycle(t *testing.T) {
	initClockTestLogger()
	synctest.Test(t, func(t *testing.T) {
		type acquireCall struct {
			id      string
			refresh bool
		}
		calls := make(chan acquireCall, 4)
		var renewCalls atomic.Int32
		client := &evalRedis{eval: func(_ context.Context, script string, _ []string, args ...any) *redis.Cmd {
			switch script {
			case lockLuaScript:
				calls <- acquireCall{id: args[0].(string), refresh: args[2].(bool)}
				return redis.NewCmdResult("OK", nil)
			case renewLuaScript:
				renewCalls.Add(1)
				return redis.NewCmdResult(int64(1), nil)
			default:
				return redis.NewCmdResult(int64(1), nil)
			}
		}}
		lock := NewRedisLock(client, t.Name(), MinTTL)
		defer releaseOnDefer(t, lock)

		const racers = 2
		results := make(chan bool, racers)
		for range racers {
			go func() {
				ok, err := lock.AcquireWithError(context.Background(), 0)
				results <- ok && err == nil
			}()
		}
		for range racers {
			select {
			case ok := <-results:
				if !ok {
					t.Fatal("并发取锁不应失败或互相挂住")
				}
			case <-time.After(2 * time.Second):
				t.Fatal("并发取锁未返回，可能互相阻塞在实例互斥锁上")
			}
		}

		var fresh, refresh *acquireCall
		for range racers {
			call := <-calls
			switch {
			case !call.refresh && fresh == nil:
				fresh = &call
			case call.refresh && refresh == nil:
				refresh = &call
			default:
				t.Fatalf("同实例并发取锁只应有一个新周期加一次刷新，实际多出 %+v", call)
			}
		}
		if fresh == nil || refresh == nil {
			t.Fatalf("应恰好一次新周期取锁加一次刷新，实际 fresh=%v refresh=%v", fresh, refresh)
		}
		if refresh.id != fresh.id {
			t.Fatalf("刷新应沿用新周期的 token，new=%q refresh=%q", fresh.id, refresh.id)
		}
		if lock.id != fresh.id {
			t.Fatalf("并发取锁后实例 token 应为新周期 token，want=%q got=%q", fresh.id, lock.id)
		}
		time.Sleep(MinTTL / 3)
		synctest.Wait()
		if got := renewCalls.Load(); got != 1 {
			t.Fatalf("同实例并发取锁后只能有一个看门狗，一个续期间隔内续期 %d 次", got)
		}
	})
}
