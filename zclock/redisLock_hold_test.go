package zclock

// 本文件覆盖最长持锁时间（maxHold）与租约安全截止时间；真实 Redis 集成用例的环境依赖与门控见
// testhelpers_test.go 的 redisForTest（默认 127.0.0.1:6379，可用 REDIS_LOCK_TEST_ADDR 覆盖，
// TCP 不可达时 Skip）。

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/redis/go-redis/v9"
)

// 最长持锁时间的默认值是 24h：它拦的是“忘记 Release”，
// 不对外暴露配置，正常任务到不了这个上限（cron 的锁 TTL 只有 30s~10min）
func TestMaxHoldDefault(t *testing.T) {
	want := 24 * time.Hour
	if maxHoldTimeout != want {
		t.Fatalf("最长持锁时间应定为 24h，实际 %v", maxHoldTimeout)
	}
	lock := NewRedisLock(&stubRedis{}, "TestMaxHoldDefault", want)
	if lock.maxHold != want {
		t.Fatalf("默认最长持锁时间应为 24h，实际 %v", lock.maxHold)
	}
}

// 忘记 Release 的兜底：持锁超过 maxHold 后必须停止续期、
// 关闭 lost 让任务 ctx 被中止，且不主动 DEL——
// 锁交给最后一个 TTL 自然过期，任务可能还在写数据，删锁等于主动开放双跑
func TestWatchdogStopsRenewingAfterMaxHold(t *testing.T) {
	logs := captureRedisLockBusinessLogs(t)
	stub := &stubRedis{renewFunc: func(int) (any, error) { return int64(1), nil }}
	// ttl 300ms → 续期间隔 100ms；maxHold 250ms 时第 3 个 tick 就该停
	lock := NewRedisLock(stub, "TestWatchdogStopsRenewingAfterMaxHold", 300*time.Millisecond)
	lock.maxHold = 250 * time.Millisecond
	if !lock.Acquire(context.Background(), 0) {
		t.Fatal("上锁失败")
	}
	taskCtx, cancel := lock.Context(context.Background())
	defer cancel()

	select {
	case <-taskCtx.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("持锁超过 maxHold 后任务 ctx 应当被取消")
	}
	// 与“锁被抢走/续期失败”共用同一个 Cause：对任务而言都是“马上别再写了”
	if cause := context.Cause(taskCtx); !errors.Is(cause, ErrLockLost) {
		t.Fatalf("ctx 的 Cause 应为 ErrLockLost，实际 %v", cause)
	}
	select {
	case <-lock.watchdogDone:
	case <-time.After(time.Second):
		t.Fatal("超过 maxHold 失锁后看门狗未退出")
	}
	requireWatchdogLossLogOnly(t, logs, lock.key, watchdogLossLogMaxHold)

	n := stub.renewCount()
	time.Sleep(300 * time.Millisecond)
	if got := stub.renewCount(); got != n {
		t.Fatalf("超过 maxHold 后不应继续续期，续期次数 %d → %d", n, got)
	}
	if got := stub.delCount(); got != 0 {
		t.Fatalf("超过 maxHold 后不应主动 DEL，实际 %d 次", got)
	}
	// 任务收尾仍会走到 defer Release：按 id 删除，幂等
	if !lock.Release(context.Background()) {
		t.Fatal("超时自停后 Release 仍应返回 true")
	}
	if got := stub.delCount(); got != 1 {
		t.Fatalf("Release 后应发出一次 DEL，实际 %d 次", got)
	}
}

// 超时自停的语义是“停续期、等自然过期”而不是“删锁”：用真实 Redis 确认
// key 在没有任何 Release 的前提下自己消失
func TestLockExpiresNaturallyAfterMaxHold(t *testing.T) {
	ctx := t.Context()
	client, key := redisForTest(t)
	const ttl = 600 * time.Millisecond
	var renewals atomic.Int32
	wrapper := &evalRedis{eval: func(ctx context.Context, script string, keys []string, args ...any) *redis.Cmd {
		cmd := client.Eval(ctx, script, keys, args...)
		if script == renewLuaScript {
			if n, err := cmd.Int64(); err == nil && n == 1 {
				renewals.Add(1)
			}
		}
		return cmd
	}}
	lock := NewRedisLock(wrapper, key, ttl)
	lock.maxHold = 500 * time.Millisecond
	if !lock.Acquire(ctx, 0) {
		t.Fatal("上锁失败")
	}
	releaseOnCleanup(t, lock)
	acquiredAt := time.Now()
	requireRedisOwner(t, ctx, client, key, lock.id)

	renewDeadline := acquiredAt.Add(ttl)
	for renewals.Load() == 0 {
		if !time.Now().Before(renewDeadline) {
			t.Fatal("maxHold 到期前应至少续期一次，否则无法证明是续期停止后自然过期")
		}
		time.Sleep(10 * time.Millisecond)
	}
	requireRedisOwner(t, ctx, client, key, lock.id)

	// 留足调度抖动余量：正常在最后一次续期后一个 TTL 内过期，失败时才走满该上限。
	deadline := acquiredAt.Add(lock.maxHold + ttl + 2*time.Second)
	var expiredAt time.Time
	for {
		exists, err := client.Exists(ctx, key).Result()
		if err != nil {
			t.Fatalf("检查租约是否过期失败：%v", err)
		}
		if exists == 0 {
			expiredAt = time.Now()
			break
		}
		if !time.Now().Before(deadline) {
			t.Fatal("超过 maxHold 后锁应按 TTL 自然过期，但 Redis key 仍存在")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if expiredAt.Before(acquiredAt.Add(lock.maxHold)) {
		t.Fatalf("锁不应在 maxHold 之前过期，实际于 %v 过期", expiredAt.Sub(acquiredAt))
	}
	// 全程没有调用 Release：持锁者仍“占着”这个对象，锁却已过期
	lock.mu.Lock()
	status := lock.status
	lock.mu.Unlock()
	if !status {
		t.Fatal("用例本身应当在不 Release 的前提下观察自然过期")
	}
	if !lock.Release(ctx) {
		t.Fatal("锁已过期时 Release 仍应返回 true")
	}
}

// TestWatchdogAccountsForAcquireRoundTrip 验证看门狗的租约安全截止时间从取锁命令
// 发出时刻起算而不是从回包到达后起算：取锁往返耗掉一半 TTL 时，任务仍须在 TTL
// 到期之前收到失锁通知。
func TestWatchdogAccountsForAcquireRoundTrip(t *testing.T) {
	initClockTestLogger()
	synctest.Test(t, func(t *testing.T) {
		const ttl = 1200 * time.Millisecond
		client := &evalRedis{eval: func(ctx context.Context, script string, _ []string, _ ...any) *redis.Cmd {
			switch script {
			case lockLuaScript:
				time.Sleep(ttl / 2)
				return redis.NewCmdResult("OK", nil)
			case renewLuaScript:
				<-ctx.Done()
				return redis.NewCmdResult(nil, ctx.Err())
			default:
				return redis.NewCmdResult(int64(1), nil)
			}
		}}
		lock := NewRedisLock(client, t.Name(), ttl)
		defer releaseOnDefer(t, lock)
		issuedAt := time.Now()
		if !lock.Acquire(t.Context(), 0) {
			t.Fatal("租约还有足够时间时，取锁应该成功")
		}
		task, cancel := lock.Context(t.Context())
		defer cancel()
		<-task.Done()
		waitWatchdogExit(t, lock)
		if elapsed := time.Since(issuedAt); elapsed >= ttl || !errors.Is(context.Cause(task), ErrLockLost) {
			t.Fatalf("Redis 开始计 TTL 后 %v 才通知失锁，ttl=%v cause=%v", elapsed, ttl, context.Cause(task))
		}
	})
}

// TestMaxHoldDeadlineDoesNotWaitForNextRenewal 验证 maxHold 到点时看门狗立即唤醒并判定失锁，
// 不必等到下一个 ttl/3 续期点；且只停续期、不主动删除锁。
func TestMaxHoldDeadlineDoesNotWaitForNextRenewal(t *testing.T) {
	initClockTestLogger()
	for _, maxHold := range []time.Duration{50 * time.Millisecond, 110 * time.Millisecond} {
		t.Run(maxHold.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := &stubRedis{renewHang: true}
				lock := NewRedisLock(client, t.Name(), MinTTL)
				lock.maxHold = maxHold
				defer releaseOnDefer(t, lock)
				started := time.Now()
				if !lock.Acquire(t.Context(), 0) {
					t.Fatal("取锁失败")
				}
				task, cancel := lock.Context(t.Context())
				defer cancel()
				<-task.Done()
				if elapsed := time.Since(started); elapsed != maxHold || !errors.Is(context.Cause(task), ErrLockLost) {
					t.Fatalf("持锁上限 %v，实际于 %v 通知，cause=%v", maxHold, elapsed, context.Cause(task))
				}
				if n := client.delCount(); n != 0 {
					t.Fatalf("持锁到期只应停止续期，不应主动 DEL，实际 %d 次", n)
				}
			})
		})
	}
}
