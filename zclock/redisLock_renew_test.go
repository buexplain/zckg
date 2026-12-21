package zclock

// 本文件覆盖看门狗续期、失锁判定与 Context 派生；真实 Redis 集成用例的环境依赖与门控见
// testhelpers_test.go 的 redisForTest（默认 127.0.0.1:6379，可用 REDIS_LOCK_TEST_ADDR 覆盖，
// TCP 不可达时 Skip）。

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/redis/go-redis/v9"
)

// blockingErrorLogHandler 在记录 ERROR 日志时通知 entered 并阻塞到 release 关闭，
// 用来确定性地观察“失锁日志写入”与“看门狗退出 close(done)”的先后顺序。
type blockingErrorLogHandler struct {
	slog.Handler
	entered chan struct{}
	release <-chan struct{}
	once    sync.Once
}

func (h *blockingErrorLogHandler) Handle(ctx context.Context, record slog.Record) error {
	if record.Level >= slog.LevelError {
		h.once.Do(func() { close(h.entered) })
		<-h.release
	}
	return h.Handler.Handle(ctx, record)
}

// TestWatchdogRenewal 验证看门狗持续续期：持锁超过 3 个 TTL 后 key 仍归本实例，
// 释放后 key 被删除。
func TestWatchdogRenewal(t *testing.T) {
	ctx := t.Context()
	client, key := redisForTest(t)
	const ttl = time.Second
	lock := NewRedisLock(client, key, ttl)
	if !lock.Acquire(ctx, 0) {
		t.Fatal("上锁失败")
	}
	releaseOnCleanup(t, lock)
	time.Sleep(3 * ttl)
	requireRedisOwner(t, ctx, client, key, lock.id)
	if !lock.Release(ctx) {
		t.Fatal("释放锁失败")
	}
	requireRedisKeyMissing(t, ctx, client, key)
}

// TestRenewDoesNotRecreateLock 验证续期脚本只续期、不创建：
// 租约被外部删除后，续期返回 0 触发失锁，且不会把 key 重新建出来。
func TestRenewDoesNotRecreateLock(t *testing.T) {
	ctx := t.Context()
	client, key := redisForTest(t)
	renewed := make(chan *redis.Cmd, 1)
	wrapper := &evalRedis{eval: func(ctx context.Context, script string, keys []string, args ...any) *redis.Cmd {
		cmd := client.Eval(ctx, script, keys, args...)
		if script == renewLuaScript {
			select {
			case renewed <- cmd:
			default:
			}
		}
		return cmd
	}}
	lock := NewRedisLock(wrapper, key, time.Second)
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
	waitWatchdogExit(t, lock)
	select {
	case reply := <-renewed:
		if n, err := reply.Int64(); err != nil || n != 0 {
			t.Fatalf("对已不存在的键执行续期应返回 0，实际 %d，err=%v", n, err)
		}
	default:
		t.Fatal("未观察到真实 Redis 的续期结果")
	}
	requireRedisKeyMissing(t, ctx, client, key)
}

// TestWatchdogCancelsTaskOnLockLost 续期返回 0（锁已属于别人）时，
// 看门狗必须通过 Context 派生的 ctx 中止任务，并带上 ErrLockLost。
// 同时用阻塞 ERROR 日志写入的 handler 确定性地钉住顺序：失锁日志写入完成前
// 看门狗不得退出（done 未关闭），其它用例依赖该顺序避免日志串入后续用例的日志断言。
func TestWatchdogCancelsTaskOnLockLost(t *testing.T) {
	logs := &lockedWriter{}
	entered := make(chan struct{})
	release := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	previous := slog.Default()
	slog.SetDefault(slog.New(&blockingErrorLogHandler{
		Handler: slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}),
		entered: entered,
		release: release,
	}))
	t.Cleanup(func() {
		releaseOnce()
		slog.SetDefault(previous)
	})

	stub := &stubRedis{renewFunc: func(int) (any, error) { return int64(0), nil }}
	lock := NewRedisLock(stub, "TestWatchdogCancelsTaskOnLockLost", 300*time.Millisecond)
	if !lock.Acquire(context.Background(), 0) {
		t.Fatal("上锁失败")
	}
	taskCtx, cancel := lock.Context(context.Background())
	defer cancel()

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("续期发现锁已不属于自己时，看门狗未写入失锁日志")
	}
	if isClosed(lock.watchdogDone) {
		t.Fatal("失锁日志必须写入完成后再关闭 watchdogDone")
	}
	releaseOnce()
	waitWatchdogExit(t, lock)
	requireLockLost(t, taskCtx)
	if cause := context.Cause(taskCtx); !errors.Is(cause, ErrLockLost) {
		t.Fatalf("ctx 的 Cause 应为 ErrLockLost，实际 %v", cause)
	}
	requireWatchdogLossLogOnly(t, logs, lock.key, watchdogLossLogNotOwner)
}

// TestWatchdogLosesAfterConsecutiveErrors 连续续期失败要攒到阈值才判定失去锁：
// 单次抖动不中止任务，达到 renewMaxFailures 次后必须中止。
// 使用合成时钟避免真实时间睡眠带来的负载抖动。
func TestWatchdogLosesAfterConsecutiveErrors(t *testing.T) {
	initClockTestLogger()
	logs := captureRedisLockBusinessLogs(t)
	synctest.Test(t, func(t *testing.T) {
		stub := &stubRedis{renewFunc: func(int) (any, error) {
			return nil, errors.New("redis: connection refused")
		}}
		// ttl 1.5s → 续期间隔 500ms
		lock := NewRedisLock(stub, "TestWatchdogLosesAfterConsecutiveErrors", 1500*time.Millisecond)
		if !lock.Acquire(t.Context(), 0) {
			t.Fatal("上锁失败")
		}
		taskCtx, cancel := lock.Context(t.Context())
		defer cancel()

		// 一个续期间隔多一点：此时只失败过 1 次，任务还必须活着
		time.Sleep(700 * time.Millisecond)
		if taskCtx.Err() != nil {
			t.Fatalf("单次续期失败不应中止任务（阈值 %d 次）", renewMaxFailures)
		}

		select {
		case <-taskCtx.Done():
		case <-time.After(3 * time.Second):
			t.Fatalf("连续 %d 次续期失败后任务 ctx 应当被取消", renewMaxFailures)
		}
		if cause := context.Cause(taskCtx); !errors.Is(cause, ErrLockLost) {
			t.Fatalf("ctx 的 Cause 应为 ErrLockLost，实际 %v", cause)
		}
		if n := stub.renewCount(); n != renewMaxFailures {
			t.Fatalf("判定失锁前应恰好续期 %d 次，实际 %d 次", renewMaxFailures, n)
		}
		select {
		case <-lock.watchdogDone:
		case <-time.After(time.Second):
			t.Fatal("连续续期失败失锁后看门狗未退出")
		}
		requireWatchdogLossLogOnly(t, logs, lock.key, watchdogLossLogConsecutive)
	})
}

// TestRenewTimeoutFor 单次续期超时取 min(renewTimeout, ttl/6)：
// TTL 不小于 30s 时与原来的固定 5s 相同，更小的 TTL 按比例缩小
func TestRenewTimeoutFor(t *testing.T) {
	cases := []struct {
		ttl  time.Duration
		want time.Duration
	}{
		{1800 * time.Millisecond, 300 * time.Millisecond},
		{6 * time.Second, time.Second},
		{29 * time.Second, 29 * time.Second / 6},
		{30 * time.Second, renewTimeout},
		{10 * time.Minute, renewTimeout},
	}
	for _, tc := range cases {
		t.Run(tc.ttl.String(), func(t *testing.T) {
			if got := renewTimeoutFor(tc.ttl); got != tc.want {
				t.Errorf("renewTimeoutFor(%v) = %v, want %v", tc.ttl, got, tc.want)
			}
		})
	}
}

// TestWatchdogLosesBeforeExpiryOnHangingRenew 续期请求挂住不回时，判定失锁必须早于
// 锁过期。单次续期固定等 5s 时，TTL 小于 15s 的锁会先过期、可能被他人拿走，
// 本实例要等两次超时之后才中止任务，中间就是双跑窗口。
// 走真实的看门狗与 Context：只测 renewTimeoutFor 看不出 renew 有没有用上它
func TestWatchdogLosesBeforeExpiryOnHangingRenew(t *testing.T) {
	logs := captureRedisLockBusinessLogs(t)
	stub := &stubRedis{renewHang: true}
	// ttl 1.8s → 续期间隔 600ms、单次续期超时 300ms：两次失败在约 1.5s 判定，
	// 比过期早 ttl/6
	const ttl = 1800 * time.Millisecond
	lock := NewRedisLock(stub, "TestWatchdogLosesBeforeExpiryOnHangingRenew", ttl)
	acquiredAt := time.Now()
	if !lock.Acquire(context.Background(), 0) {
		t.Fatal("上锁失败")
	}
	releaseOnCleanup(t, lock)
	taskCtx, cancel := lock.Context(context.Background())
	defer cancel()

	select {
	case <-taskCtx.Done():
	case <-time.After(time.Until(acquiredAt.Add(ttl))):
		t.Fatalf("续期挂住时，任务 ctx 应在锁过期（ttl=%v）之前被取消", ttl)
	}
	if cause := context.Cause(taskCtx); !errors.Is(cause, ErrLockLost) {
		t.Fatalf("ctx 的 Cause 应为 ErrLockLost，实际 %v", cause)
	}
	select {
	case <-lock.watchdogDone:
	case <-time.After(time.Second):
		t.Fatal("续期挂住失锁后看门狗未退出")
	}
	requireWatchdogLossLogOnly(t, logs, lock.key, watchdogLossLogSafeUntil)
	requireLogContains(t, logs, "level=WARN", "Watchdog: failed to renew lock", "consecutive=1", lock.key)
}

// TestRenewTimeoutIsEnforcedByLibrary 客户端不按 ctx 截止返回时（默认客户端
// ContextTimeoutEnabled=false 的真实形态：按 ReadTimeout 5s 走、还会重发），
// renew 仍要在 renewTimeoutFor(ttl) 内返回 context.DeadlineExceeded：预算由库自己执行，
// 不能把判失锁的时刻交给客户端配置决定
func TestRenewTimeoutIsEnforcedByLibrary(t *testing.T) {
	hung := make(chan struct{})
	stub := &stubRedis{renewFunc: func(int) (any, error) {
		<-hung
		return int64(1), nil
	}}
	// ttl 1.8s → 单次续期预算 300ms
	lock := NewRedisLock(stub, "TestRenewTimeoutIsEnforcedByLibrary", 1800*time.Millisecond)
	t.Cleanup(func() { close(hung) })

	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), renewTimeoutFor(lock.ttl))
	defer cancel()
	n, err := lock.renew(ctx, "test-token")
	elapsed := time.Since(start)

	if err == nil {
		t.Fatalf("续期请求不响应 ctx 时必须按失败返回，got n=%d", n)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("续期预算到点应返回 context.DeadlineExceeded，实际 %v", err)
	}
	budget := renewTimeoutFor(lock.ttl)
	if elapsed > budget+300*time.Millisecond {
		t.Fatalf("续期应由库自身掐表在 %v 内返回，实际 %v", budget, elapsed)
	}
	if elapsed < budget-20*time.Millisecond {
		t.Fatalf("续期不应在预算到点前明显提前返回，实际 %v（预算 %v）", elapsed, budget)
	}
}

// TestWatchdogLosesBeforeExpiryOnUnresponsiveClient 验证客户端不响应 ctx 时，
// 不同 TTL（短/中/长）下看门狗都必须在租约到期前以 ErrLockLost 中止任务。
func TestWatchdogLosesBeforeExpiryOnUnresponsiveClient(t *testing.T) {
	initClockTestLogger()
	for _, ttl := range []time.Duration{1200 * time.Millisecond, 6 * time.Second, 14 * time.Second} {
		t.Run(ttl.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				hung := make(chan struct{})
				stub := &stubRedis{renewFunc: func(int) (any, error) {
					<-hung
					return int64(1), nil
				}}
				lock := NewRedisLock(stub, t.Name(), ttl)
				started := time.Now()
				if !lock.Acquire(ctx, 0) {
					t.Fatal("上锁失败")
				}
				defer releaseOnDefer(t, lock)
				defer close(hung)
				task, cancel := lock.Context(ctx)
				defer cancel()

				select {
				case <-task.Done():
				case <-time.After(ttl):
					t.Fatalf("续期不响应 ctx 时应在 TTL %v 前通知失锁", ttl)
				}
				if elapsed, cause := time.Since(started), context.Cause(task); elapsed >= ttl || !errors.Is(cause, ErrLockLost) {
					t.Fatalf("失锁通知错误：elapsed=%v ttl=%v cause=%v", elapsed, ttl, cause)
				}
				if stub.renewCount() == 0 {
					t.Fatal("用例未实际发起续期")
				}
			})
		})
	}
}

// TestReacquireKeepsCurrentCycle 持锁期间重复 Acquire 沿用当前周期。
// 修复前重复 Acquire 会停掉旧看门狗、重建一套 channel：一是要等在途续期返回才能拿到结果；
// 二是重复 Acquire 之前派生的 ctx 还挂在旧 lost 上，旧看门狗从 stop 退出后它永远不会关闭，
// 之后真的失锁，这个 ctx 也不会取消，任务静默双跑
func TestReacquireKeepsCurrentCycle(t *testing.T) {
	entered := make(chan struct{})
	unblock := make(chan struct{})
	var lostFlag atomic.Bool
	stub := &stubRedis{renewFunc: func(call int) (any, error) {
		if call == 1 {
			close(entered)
			<-unblock
		}
		if lostFlag.Load() {
			return int64(0), nil
		}
		return int64(1), nil
	}}
	// ttl 300ms → 续期间隔 100ms
	lock := NewRedisLock(stub, "TestReacquireKeepsCurrentCycle", 300*time.Millisecond)
	if !lock.Acquire(context.Background(), 0) {
		t.Fatal("上锁失败")
	}
	releaseOnCleanup(t, lock)
	before, cancelBefore := lock.Context(context.Background())
	defer cancelBefore()

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("续期请求未按预期发起")
	}
	// 续期还卡在路上时重复 Acquire：沿用当前周期就不必等它
	reacquired := make(chan bool, 1)
	go func() { reacquired <- lock.Acquire(context.Background(), 0) }()
	select {
	case ok := <-reacquired:
		close(unblock)
		if !ok {
			t.Fatal("重复 Acquire 失败")
		}
	case <-time.After(300 * time.Millisecond):
		close(unblock)
		<-reacquired
		t.Error("重复 Acquire 不应等待在途续期返回")
	}
	after, cancelAfter := lock.Context(context.Background())
	defer cancelAfter()

	// 续期照常成功的这段时间里，两个 ctx 都必须活着
	time.Sleep(300 * time.Millisecond)
	if before.Err() != nil || after.Err() != nil {
		t.Fatalf("续期正常时 ctx 不应取消 before=%v after=%v", before.Err(), after.Err())
	}

	lostFlag.Store(true)
	for name, ctx := range map[string]context.Context{"重复 Acquire 之前": before, "重复 Acquire 之后": after} {
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
			t.Fatalf("%s派生的 ctx 在失锁后应当被取消", name)
		}
		if cause := context.Cause(ctx); !errors.Is(cause, ErrLockLost) {
			t.Fatalf("%s派生的 ctx 的 Cause 应为 ErrLockLost，实际 %v", name, cause)
		}
	}
	waitWatchdogExit(t, lock)
}

// TestReacquireAfterLostStartsNewCycle 当前周期已判定失锁（lost 已关闭）时，
// 重新 Acquire 必须新开一个周期：沿用的话看门狗已退出、新派生的 ctx 一拿到就是取消的
func TestReacquireAfterLostStartsNewCycle(t *testing.T) {
	var lostFlag atomic.Bool
	lostFlag.Store(true)
	stub := &stubRedis{renewFunc: func(int) (any, error) {
		if lostFlag.Load() {
			return int64(0), nil
		}
		return int64(1), nil
	}}
	lock := NewRedisLock(stub, "TestReacquireAfterLostStartsNewCycle", 300*time.Millisecond)
	if !lock.Acquire(context.Background(), 0) {
		t.Fatal("上锁失败")
	}
	releaseOnCleanup(t, lock)
	first, cancelFirst := lock.Context(context.Background())
	defer cancelFirst()
	select {
	case <-first.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("续期回 0 后 ctx 应当被取消")
	}
	waitWatchdogExit(t, lock)

	lostFlag.Store(false)
	if !lock.Acquire(context.Background(), 0) {
		t.Fatal("失锁后重新上锁失败")
	}
	second, cancelSecond := lock.Context(context.Background())
	defer cancelSecond()
	// 几个续期间隔：新周期的看门狗在续期、ctx 活着
	time.Sleep(350 * time.Millisecond)
	if err := second.Err(); err != nil {
		t.Fatalf("重新上锁后派生的 ctx 不应取消，实际 %v（Cause=%v）", err, context.Cause(second))
	}
}

// 看门狗被定时器唤醒后若发现 ctx 已取消，必须直接退出、不再续期：
// 释放流程正是靠这一点保证“停止续期”之后不会再发出任何续期请求
func TestWatchdogSkipsRenewWhenCanceledAtWakeup(t *testing.T) {
	initClockTestLogger()
	synctest.Test(t, func(t *testing.T) {
		stub := &stubRedis{renewFunc: func(int) (any, error) { return int64(1), nil }}
		lock := NewRedisLock(stub, t.Name(), time.Second)
		done := make(chan struct{})
		var lost bool

		started := time.Now()
		lock.watchdog(canceledWithoutDoneContext{Context: context.Background()}, "token", started, done, func() bool {
			lost = true
			return true
		})

		if elapsed := time.Since(started); elapsed != time.Second/3 {
			t.Fatalf("看门狗应在首个续期点被唤醒，实际 %v", elapsed)
		}
		if !isClosed(done) {
			t.Fatal("看门狗应已退出")
		}
		if n := stub.renewCount(); n != 0 {
			t.Fatalf("ctx 已取消时不应续期，实际 %d 次", n)
		}
		if lost {
			t.Fatal("ctx 已取消不是失锁，不应标记 lost")
		}
	})
}

// 看门狗标记失锁后立刻退出，Context 的监听 goroutine 可能先看到 done：
// 两条通道都已关闭时，无论 select 选中哪一条都必须取消任务 ctx
func TestContextCancelsWhenWatchdogExitsAfterLoss(t *testing.T) {
	for i := range 200 {
		lock := NewRedisLock(&stubRedis{}, t.Name(), time.Second)
		lost, done := make(chan struct{}), make(chan struct{})
		lock.status, lock.lost, lock.watchdogDone = true, lost, done

		ctx, cancel := lock.Context(context.Background())
		close(lost)
		close(done)
		select {
		case <-ctx.Done():
			if cause := context.Cause(ctx); !errors.Is(cause, ErrLockLost) {
				t.Fatalf("第 %d 轮：取消原因应为 ErrLockLost，实际 %v", i, cause)
			}
		case <-time.After(time.Second):
			t.Fatalf("第 %d 轮：失锁后任务 ctx 未被取消", i)
		}
		cancel()
	}
}

// TestContextOnUnheldLock 未持锁就调用 Context 不应 panic：
// 原样返回 parent，并在持锁后重新派生才具备“失去锁即取消”的能力（误用可观测）
func TestContextOnUnheldLock(t *testing.T) {
	logs := captureRedisLockBusinessLogs(t)

	stub := &stubRedis{renewFunc: func(int) (any, error) { return int64(1), nil }}
	lock := NewRedisLock(stub, "TestContextOnUnheldLock", time.Second)

	parent, cancelParent := context.WithCancel(context.Background())
	ctx, cancel := lock.Context(parent)
	defer cancel()
	if ctx != parent {
		t.Fatal("未持锁时 Context 应当原样返回 parent")
	}
	cancelParent()
	if ctx.Err() == nil {
		t.Fatal("返回的 ctx 仍应跟随 parent 的取消")
	}
	output := logs.String()
	for _, want := range []string{"level=WARN", "zckg=zclock", "未持锁就调用 Context", lock.key} {
		if !strings.Contains(output, want) {
			t.Fatalf("未持锁调用 Context 的告警日志缺少 %q，实际：%q", want, output)
		}
	}
}
