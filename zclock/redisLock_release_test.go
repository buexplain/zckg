package zclock

// 本文件覆盖释放路径的预算、幂等与并发语义；真实 Redis 集成用例的环境依赖与门控见
// testhelpers_test.go 的 redisForTest（默认 127.0.0.1:6379，可用 REDIS_LOCK_TEST_ADDR 覆盖，
// TCP 不可达时 Skip）。

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/redis/go-redis/v9"
)

// 释放未持有的锁应当幂等返回 true
func TestReleaseWithoutAcquire(t *testing.T) {
	client := &stubRedis{}
	lock := NewRedisLock(client, t.Name(), time.Second)
	if !lock.Release(context.Background()) || client.delCount() != 0 {
		t.Error("释放未持有的锁应当返回 true，且不发送删除命令")
	}
}

// TestReleaseAfterExpired 验证租约被外部删除后任务 ctx 以 ErrLockLost 取消，
// 此时 Release 仍返回成功并清除持锁状态。
func TestReleaseAfterExpired(t *testing.T) {
	ctx := t.Context()
	client, key := redisForTest(t)
	lock := NewRedisLock(client, key, 600*time.Millisecond)
	if !lock.Acquire(ctx, 0) {
		t.Fatal("上锁失败")
	}
	releaseOnCleanup(t, lock)
	task, cancel := lock.Context(ctx)
	defer cancel()
	if err := client.Del(ctx, key).Err(); err != nil {
		t.Fatalf("模拟租约过期失败：%v", err)
	}
	requireLockLost(t, task)
	if !lock.Release(ctx) || lock.status {
		t.Fatal("释放已失去的租约应成功，并清除持锁状态")
	}
}

// TestWatchdogStopsAfterRelease 验证 Release 返回前已取消并等看门狗退出，
// 且只发送一次删除命令。
func TestWatchdogStopsAfterRelease(t *testing.T) {
	initClockTestLogger()
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		renewed := make(chan struct{})
		onRenew := sync.OnceFunc(func() { close(renewed) })
		stub := &stubRedis{renewFunc: func(int) (any, error) {
			onRenew()
			return int64(1), nil
		}}
		lock := NewRedisLock(stub, t.Name(), MinTTL)
		if !lock.Acquire(ctx, 0) {
			t.Fatal("上锁失败")
		}
		defer releaseOnDefer(t, lock)
		select {
		case <-renewed:
		case <-time.After(MinTTL):
			t.Fatal("释放前看门狗未续期")
		}
		if !lock.Release(ctx) || !isClosed(lock.watchdogDone) {
			t.Fatal("Release 返回前应停止看门狗")
		}
		if got := stub.delCount(); got != 1 {
			t.Fatalf("Release 应发送一次 DEL，实际 %d 次", got)
		}
	})
}

// 释放的 ctx 预算必须覆盖 Release 内部的两段串行开销：
// 先等看门狗退出，再发 DEL。预算不够时最坏情况的 DEL 一定超时
func TestReleaseTimeoutCoversWait(t *testing.T) {
	if ReleaseTimeout <= watchdogStopTimeout {
		t.Fatalf("Release 的 ctx 预算 %v 必须大于“等看门狗退出”的上限 %v，否则最坏情况下的 DEL 永远没机会发出",
			ReleaseTimeout, watchdogStopTimeout)
	}
	// 派生关系也要钉住：以后把 renewTimeout（DEL 那一趟的预算）改大而不同步这里，就是同一个洞
	if want := watchdogStopTimeout + renewTimeout; ReleaseTimeout != want {
		t.Fatalf("Release 的 ctx 预算应为 watchdogStopTimeout+renewTimeout = %v，实际 %v", want, ReleaseTimeout)
	}
}

// TestReleaseIgnoresAbandonedRenewal 验证正常释放不等待在途续期返回：
// 看门狗立即退出、DEL 立刻发出；迟到的续期成功或失锁回包都不能再改变
// 释放后的状态或取消任务 ctx。
func TestReleaseIgnoresAbandonedRenewal(t *testing.T) {
	initClockTestLogger()
	for _, tc := range []struct {
		name  string
		reply int64
	}{
		{"迟到的成功", 1},
		{"迟到的失锁", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				entered, unblock := make(chan struct{}), make(chan struct{})
				onRenew := sync.OnceFunc(func() { close(entered) })
				allowRenew := sync.OnceFunc(func() { close(unblock) })
				defer allowRenew()
				stub := &stubRedis{renewFunc: func(int) (any, error) {
					onRenew()
					<-unblock
					return tc.reply, nil
				}}
				lock := NewRedisLock(stub, t.Name(), MinTTL)
				if !lock.Acquire(ctx, 0) {
					t.Fatal("上锁失败")
				}
				task, cancel := lock.Context(ctx)
				defer cancel()
				select {
				case <-entered:
				case <-time.After(MinTTL):
					t.Fatal("看门狗未发起续期")
				}
				started := time.Now()
				if !lock.Release(ctx) || stub.delCount() != 1 || !isClosed(lock.watchdogDone) {
					t.Fatal("Release 应停止看门狗并发送一次 DEL")
				}
				if elapsed := time.Since(started); elapsed != 0 {
					t.Fatalf("Release 不等待续期自行超时，虚拟时钟前进了 %v", elapsed)
				}
				allowRenew()
				synctest.Wait()
				if lock.status || isClosed(lock.lost) || task.Err() != nil {
					t.Fatalf("迟到的续期不应改变正常释放的状态，held=%v cause=%v", lock.status, context.Cause(task))
				}
			})
		})
	}
}

// TestReleaseStartedSuppressesMaxHold 验证释放已开始（releasedByCaller 置位）后，
// 看门狗因 maxHold 到期退出时不得把正常释放记作失锁，也不得再续期或自行 DEL。
func TestReleaseStartedSuppressesMaxHold(t *testing.T) {
	initClockTestLogger()
	synctest.Test(t, func(t *testing.T) {
		stub := &stubRedis{renewFunc: func(int) (any, error) { return int64(1), nil }}
		lock := NewRedisLock(stub, t.Name(), MinTTL)
		lock.maxHold = 50 * time.Millisecond
		if !lock.Acquire(t.Context(), 0) {
			t.Fatal("上锁失败")
		}
		task, cancel := lock.Context(t.Context())
		defer cancel()
		lock.releasedByCaller.Store(true)
		<-lock.watchdogDone
		if isClosed(lock.lost) || task.Err() != nil {
			t.Fatalf("释放已开始时，持锁到期不能记作失锁，cause=%v", context.Cause(task))
		}
		if stub.renewCount() != 0 || stub.delCount() != 0 {
			t.Fatal("持锁到期后看门狗不应再续期或自行 DEL")
		}
		if !lock.Release(t.Context()) || stub.delCount() != 1 {
			t.Fatal("Release 应发出一次 DEL")
		}
	})
}

// TestConcurrentReleaseDoesNotPanic 验证同一实例并发调用 Release 被内部互斥锁串行：
// 第一个 DEL 未确认时第二个调用阻塞等待，最终两个调用都成功且只发送一次 DEL。
func TestConcurrentReleaseDoesNotPanic(t *testing.T) {
	ctx := t.Context()
	entered, unblock := make(chan struct{}), make(chan struct{})
	onDelete := sync.OnceFunc(func() { close(entered) })
	allowDelete := sync.OnceFunc(func() { close(unblock) })
	stub := &stubRedis{
		renewFunc: func(int) (any, error) { return int64(1), nil },
		delFunc: func() {
			onDelete()
			<-unblock
		},
	}
	lock := NewRedisLock(stub, t.Name(), time.Second)
	if !lock.Acquire(ctx, 0) {
		t.Fatal("上锁失败")
	}
	defer func() {
		allowDelete()
		lock.stopWatchdog()
		select {
		case <-lock.watchdogDone:
		case <-time.After(2 * time.Second):
			t.Error("清理测试时看门狗未退出")
		}
	}()

	results := make(chan bool, 2)
	go func() { results <- lock.Release(ctx) }()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("第一个 Release 未发起 DEL")
	}
	go releaseFromConcurrentCaller(ctx, lock, results)
	waitForCallerBlockedOnInstanceMutex(t, "releaseFromConcurrentCaller")

	select {
	case ok := <-results:
		t.Fatalf("首个 DEL 未确认时 Release 提前返回，ok=%v", ok)
	default:
	}
	allowDelete()

	for range 2 {
		select {
		case ok := <-results:
			if !ok {
				t.Fatal("两个 Release 都应报告成功")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Release 未返回")
		}
	}
	if got := stub.delCount(); got != 1 {
		t.Fatalf("两个 Release 只应发送一次 DEL，实际 %d 次", got)
	}
}

func releaseFromConcurrentCaller(ctx context.Context, lock *RedisLock, results chan<- bool) {
	results <- lock.Release(ctx)
}

// TestReleaseRetriesUnconfirmedDelete 验证 DEL 失败时不确认释放、保留 token 且 Redis
// 仍归本实例；换用新的 ctx 重试后成功删除并清空 token。
func TestReleaseRetriesUnconfirmedDelete(t *testing.T) {
	ctx := t.Context()
	client, key := redisForTest(t)
	var deletes int
	wrapper := &evalRedis{eval: func(ctx context.Context, script string, keys []string, args ...any) *redis.Cmd {
		if script == delLuaScript {
			deletes++
			if deletes == 1 {
				return redis.NewCmdResult(nil, errors.New("injected error before delete"))
			}
		}
		return client.Eval(ctx, script, keys, args...)
	}}
	lock := NewRedisLock(wrapper, key, 30*time.Second)
	if !lock.Acquire(ctx, 0) {
		t.Fatal("取锁失败")
	}
	if lock.Release(ctx) {
		t.Fatal("首次 DEL 未执行，不应确认释放成功")
	}
	requireRedisOwner(t, ctx, client, key, lock.id)
	if !lock.Release(ctx) {
		t.Fatal("第二次释放应重试并成功")
	}
	if deletes != 2 {
		t.Fatalf("应执行两次 DEL，实际 %d 次", deletes)
	}
	requireRedisKeyMissing(t, ctx, client, key)
}

// TestReleaseHonorsContextDuringIO 验证 DEL 回包超过 ctx 预算时不得采信迟到的回包，
// Release 必须在预算内返回 false。
func TestReleaseHonorsContextDuringIO(t *testing.T) {
	initClockTestLogger()
	synctest.Test(t, func(t *testing.T) {
		defer time.Sleep(2 * time.Second)
		client := &evalRedis{eval: func(ctx context.Context, script string, _ []string, _ ...any) *redis.Cmd {
			if script == lockLuaScript {
				return redis.NewCmdResult("OK", nil)
			}
			time.Sleep(2 * time.Second)
			return redis.NewCmdResult(int64(1), nil)
		}}
		lock := NewRedisLock(client, t.Name(), 30*time.Second)
		if !lock.Acquire(t.Context(), 0) {
			t.Fatal("取锁失败")
		}
		const budget = 100 * time.Millisecond
		start := time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), budget)
		defer cancel()
		if ok := lock.Release(ctx); ok || time.Since(start) > budget {
			t.Fatalf("不能用迟到的 DEL 回包确认释放，ok=%v elapsed=%v", ok, time.Since(start))
		}
	})
}

// 已取消的 ctx 不得删除锁：Release 返回 false 且保留 token，换用新的 ctx 可以重试
func TestReleaseWithCanceledContextKeepsTokenForRetry(t *testing.T) {
	stub := &stubRedis{renewFunc: func(int) (any, error) { return int64(1), nil }}
	lock := NewRedisLock(stub, t.Name(), time.Second)
	if !lock.Acquire(context.Background(), 0) {
		t.Fatal("上锁失败")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if lock.Release(ctx) {
		t.Fatal("已取消的 ctx 不得确认释放")
	}
	if got := stub.delCount(); got != 0 {
		t.Fatalf("已取消的 ctx 不应发出 DEL，实际 %d 次", got)
	}
	if lock.id == "" {
		t.Fatal("未确认释放时必须保留 token 以便重试")
	}
	if !lock.Release(context.Background()) || stub.delCount() != 1 {
		t.Fatalf("换用新的 ctx 重试应成功并发送一次 DEL，实际 %d 次", stub.delCount())
	}
}

// 看门狗迟迟不退出时 Release 不能无限等待：到 stopTimeout 后仍要按 token 删除锁，
// 并记录等待超时的错误日志
func TestReleaseProceedsWhenWatchdogDoesNotExit(t *testing.T) {
	initClockTestLogger()
	logs := captureRedisLockBusinessLogs(t)
	synctest.Test(t, func(t *testing.T) {
		stub := &stubRedis{renewFunc: func(int) (any, error) { return int64(1), nil }}
		lock := NewRedisLock(stub, t.Name(), MinTTL)
		if !lock.Acquire(t.Context(), 0) {
			t.Fatal("上锁失败")
		}
		lock.stopWatchdog()
		<-lock.watchdogDone
		// 真实看门狗已退出；换成一个永不关闭的通道，模拟卡住不退出的看门狗
		lock.mu.Lock()
		lock.watchdogDone = make(chan struct{})
		lock.mu.Unlock()

		started := time.Now()
		if !lock.Release(t.Context()) {
			t.Fatal("看门狗未退出时 Release 仍应删除锁并返回 true")
		}
		if elapsed := time.Since(started); elapsed != watchdogStopTimeout {
			t.Fatalf("应在等看门狗 %v 后继续删除，实际等待 %v", watchdogStopTimeout, elapsed)
		}
		if got := stub.delCount(); got != 1 {
			t.Fatalf("Release 应发送一次 DEL，实际 %d 次", got)
		}
		requireLogContains(t, logs, "level=ERROR", "zckg=zclock", "Watchdog: 释放锁时等待看门狗退出超时", lock.key, "timeout=")
	})
}

// TestLateCommandsCannotTouchNextCycle 验证旧周期迟到的续期或删除命令只按旧 token 校验，
// 既不能续期也不能删除新周期的锁。
func TestLateCommandsCannotTouchNextCycle(t *testing.T) {
	for _, lateScript := range []string{"renew", "delete"} {
		t.Run(lateScript, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			client, key := redisForTest(t)
			scriptToDelay := renewLuaScript
			if lateScript == "delete" {
				scriptToDelay = delLuaScript
			}
			entered, unblock := make(chan struct{}), make(chan struct{})
			unblockOnce := sync.OnceFunc(func() { close(unblock) })
			defer unblockOnce()
			lateReply := make(chan *redis.Cmd, 1)
			var mu sync.Mutex
			var deferred bool
			wrapper := &evalRedis{eval: func(cmdCtx context.Context, script string, keys []string, args ...any) *redis.Cmd {
				mu.Lock()
				delay := script == scriptToDelay && !deferred
				if delay {
					deferred = true
				}
				mu.Unlock()
				if delay {
					close(entered)
					<-unblock
					cmd := client.Eval(ctx, script, keys, args...)
					lateReply <- cmd
					return cmd
				}
				return client.Eval(cmdCtx, script, keys, args...)
			}}
			lock := NewRedisLock(wrapper, key, 3*time.Second)
			if !lock.Acquire(ctx, 0) {
				t.Fatal("首次取锁失败")
			}
			releaseOnCleanup(t, lock)
			if lateScript == "delete" {
				releaseCtx, stop := context.WithTimeout(ctx, 200*time.Millisecond)
				defer stop()
				result := make(chan bool, 1)
				go func() { result <- lock.Release(releaseCtx) }()
				select {
				case <-entered:
				case <-ctx.Done():
					t.Fatal("未发出第一周期的 DEL")
				}
				select {
				case ok := <-result:
					if ok {
						t.Fatal("挂起的 DEL 不得确认释放")
					}
				case <-time.After(time.Second):
					unblockOnce()
					<-result
					t.Fatal("Release 没有按预算返回")
				}
			} else {
				select {
				case <-entered:
				case <-ctx.Done():
					t.Fatal("未发出第一周期的续期")
				}
			}
			if !lock.Release(ctx) || !lock.Acquire(ctx, 0) {
				t.Fatal("释放第一轮并取得第二轮失败")
			}
			unblockOnce()
			select {
			case cmd := <-lateReply:
				n, err := cmd.Int64()
				if err != nil || n != 0 {
					t.Fatalf("旧周期脚本不应影响新周期，n=%d err=%v", n, err)
				}
			case <-ctx.Done():
				t.Fatal("旧周期命令未执行")
			}
			requireRedisOwner(t, ctx, client, key, lock.id)
		})
	}
}
