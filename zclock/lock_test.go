package zclock

// 本文件覆盖取锁主流程与重复取锁语义；真实 Redis 集成用例的环境依赖与门控见
// testhelpers_test.go 的 redisForTest（默认 127.0.0.1:6379，可用 REDIS_LOCK_TEST_ADDR 覆盖，
// TCP 不可达时 Skip）。

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"github.com/redis/go-redis/v9"
)

// TestAcquire 验证互斥语义：持有者未释放时竞争者取锁失败，
// 释放后 Redis 中锁 key 被按 token 删除。
func TestAcquire(t *testing.T) {
	ctx := t.Context()
	client, key := redisForTest(t)
	holder := New(client, key, 30*time.Second)
	contender := New(client, key, 30*time.Second)
	if !holder.Acquire(ctx, 0) {
		t.Fatal("holder 上锁失败")
	}
	releaseOnCleanup(t, holder)
	requireRedisOwner(t, ctx, client, key, holder.id)
	if contender.Acquire(ctx, 0) {
		releaseOnCleanup(t, contender)
		t.Fatal("holder 持锁时 contender 不应取锁成功")
	}
	if !holder.Release(ctx) {
		t.Fatal("holder 释放锁失败")
	}
	requireRedisKeyMissing(t, ctx, client, key)
}

// TestAcquireBlocking 验证 blocking 取锁在首次竞争失败后会重试：
// 第一次失败后原租约消失，竞争者应在预算内重试成功并接管锁。
func TestAcquireBlocking(t *testing.T) {
	ctx := t.Context()
	client, key := redisForTest(t)
	holder := New(client, key, 30*time.Second)
	if !holder.Acquire(ctx, 0) {
		t.Fatal("holder 上锁失败")
	}
	releaseOnCleanup(t, holder)

	var once sync.Once
	expired := make(chan error, 1)
	wrapper := &evalRedis{eval: func(ctx context.Context, script string, keys []string, args ...any) *redis.Cmd {
		cmd := client.Eval(ctx, script, keys, args...)
		if script == lockLuaScript && errors.Is(cmd.Err(), redis.Nil) {
			// 先观察一次真实竞争失败，再模拟原租约过期。
			once.Do(func() { expired <- client.Del(ctx, key).Err() })
		}
		return cmd
	}}
	contender := New(wrapper, key, 30*time.Second)
	releaseOnCleanup(t, contender)
	ok, err := contender.AcquireWithError(ctx, 2*time.Second)
	select {
	case expireErr := <-expired:
		if expireErr != nil {
			t.Fatalf("模拟租约过期失败：%v", expireErr)
		}
	default:
		t.Fatalf("未观察到 contender 的首次竞争失败，ok=%v err=%v", ok, err)
	}
	if !ok || err != nil {
		t.Fatalf("原租约消失后 contender 应取锁成功，ok=%v err=%v", ok, err)
	}
	if !holder.Release(ctx) {
		t.Fatal("旧持有者释放失败")
	}
	requireRedisOwner(t, ctx, client, key, contender.id)
	if !contender.Release(ctx) {
		t.Fatal("新持有者释放失败")
	}
	requireRedisKeyMissing(t, ctx, client, key)
}

// TestAcquireConcurrencyV2 验证非阻塞并发竞争恰好只有一个实例取锁成功。
func TestAcquireConcurrencyV2(t *testing.T) {
	const workers = 10
	ctx := t.Context()
	client, key := redisForTest(t)
	start, release := make(chan struct{}), make(chan struct{})
	results := make(chan bool, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			lock := New(client, key, 30*time.Second)
			<-start
			ok, err := lock.AcquireWithError(ctx, 0)
			if err != nil {
				t.Errorf("非阻塞取锁出错：%v", err)
			}
			results <- ok
			if ok {
				<-release
				if !lock.Release(ctx) {
					t.Error("释放锁失败")
				}
			}
		})
	}
	close(start)
	wins := 0
	for range workers {
		if <-results {
			wins++
		}
	}
	close(release)
	wg.Wait()
	if wins != 1 {
		t.Fatalf("非阻塞竞争应恰好有 1 个持有者，实际 %d", wins)
	}
}

// TestAcquireConcurrency 验证阻塞并发竞争下临界区不会重叠执行，
// 且持锁期间 Redis 中的 token 始终与持锁实例一致。
func TestAcquireConcurrency(t *testing.T) {
	ctx := t.Context()
	client, key := redisForTest(t)
	start := make(chan struct{})
	var inCriticalSection atomic.Int32
	var wg sync.WaitGroup
	for i := range 100 {
		wg.Go(func() {
			lock := New(client, key, 30*time.Second)
			<-start
			if ok, err := lock.AcquireWithError(ctx, 30*time.Second); !ok || err != nil {
				t.Errorf("worker %d 取锁失败，ok=%v err=%v", i, ok, err)
				return
			}
			defer func() {
				if !lock.Release(ctx) {
					t.Errorf("worker %d 释放锁失败", i)
				}
			}()
			if n := inCriticalSection.Add(1); n != 1 {
				t.Errorf("worker %d 进入时临界区已有其他 worker，总数=%d", i, n)
			}
			defer inCriticalSection.Add(-1)
			if value, err := client.Get(ctx, key).Result(); err != nil || value != lock.id {
				t.Errorf("worker %d 的 Redis 持有者不匹配，值=%q err=%v", i, value, err)
			}
		})
	}
	close(start)
	wg.Wait()
}

// 释放未持有的锁应当幂等返回 true
func TestReleaseWithoutAcquire(t *testing.T) {
	client := &stubRedis{}
	lock := New(client, t.Name(), time.Second)
	if !lock.Release(context.Background()) || client.delCount() != 0 {
		t.Error("释放未持有的锁应当返回 true，且不发送删除命令")
	}
}

// TestReleaseAfterExpired 验证租约被外部删除后任务 ctx 以 ErrLockLost 取消，
// 此时 Release 仍返回成功并清除持锁状态。
func TestReleaseAfterExpired(t *testing.T) {
	ctx := t.Context()
	client, key := redisForTest(t)
	lock := New(client, key, 600*time.Millisecond)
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

// context 取消时 blocking Acquire 应当及时退出
func TestAcquireContextCancel(t *testing.T) {
	initClockTestLogger()
	synctest.Test(t, func(t *testing.T) {
		client := &evalRedis{eval: func(context.Context, string, []string, ...any) *redis.Cmd {
			return redis.NewCmdResult(nil, redis.Nil)
		}}
		lock := New(client, t.Name(), 30*time.Second)
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		defer cancel()

		started := time.Now()
		got := lock.Acquire(ctx, 10*time.Second)
		elapsed := time.Since(started)

		if got || !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			t.Fatalf("应等到调用方 ctx 超时再报告取锁失败，acquired=%v ctxErr=%v", got, ctx.Err())
		}
		if elapsed != 300*time.Millisecond {
			t.Fatalf("context 取消后应立即返回，实际耗时 %v", elapsed)
		}
	})
}

// New 传入非法参数应当 panic。TTL 低于 MinTTL 一律拒绝：
// 500µs 时 PX 取整为 0、取锁必然失败；50ms 时首次续期晚于过期、出现双持有；
// MinTTL-1ns 卡住边界，把校验改成 <= 或把下限调低都会被发现
func TestNewPanics(t *testing.T) {
	client := &stubRedis{}
	tests := []struct {
		name string
		want string
		fn   func()
	}{
		{"nil redis", "redis client must not be nil", func() { New(nil, "k", time.Second) }},
		{"empty key", "key must not be empty", func() { New(client, "", time.Second) }},
		{"zero ttl", "is less than MinTTL", func() { New(client, "k", 0) }},
		{"negative ttl", "is less than MinTTL", func() { New(client, "k", -time.Second) }},
		{"sub-millisecond ttl", "is less than MinTTL", func() { New(client, "k", 500*time.Microsecond) }},
		{"ttl 50ms", "is less than MinTTL", func() { New(client, "k", 50*time.Millisecond) }},
		{"ttl 299ms", "is less than MinTTL", func() { New(client, "k", 299*time.Millisecond) }},
		{"ttl MinTTL-1ns", "is less than MinTTL", func() { New(client, "k", MinTTL-time.Nanosecond) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defer func() {
				r := recover()
				if r == nil {
					t.Errorf("New(%s) 应当 panic", tt.name)
					return
				}
				message, ok := r.(string)
				if !ok || !strings.Contains(message, tt.want) {
					t.Errorf("New(%s) 的 panic 原因应包含 %q，实际 %v", tt.name, tt.want, r)
				}
			}()
			tt.fn()
		})
	}
}

// MinTTL 定为 300ms（3 × 续期间隔下限），恰好等于下限的 TTL 必须接受：
// 边界写成 <= 会把文档承诺的最小值也拒掉
func TestNewAcceptsMinTTL(t *testing.T) {
	if lock := New(&stubRedis{}, "TestNewAcceptsMinTTL", MinTTL); lock.ttl != 300*time.Millisecond {
		t.Fatalf("ttl = MinTTL 时应原样保存，实际 %v", lock.ttl)
	}
}

// TestMinTTLStaysExclusive 下限本身必须是安全的：TTL = MinTTL 时看门狗
// 在 ttl/3 就续期，持锁远超 TTL 的整段时间里，另一个实例一次也不应拿到锁。
// 修复前的 50ms 反例中 B 在 51ms 拿到锁。走真实 Redis：过期与续期的先后只有
// 真实的 PX 计时才能验证
func TestMinTTLStaysExclusive(t *testing.T) {
	ctx := context.Background()
	client, key := redisForTest(t)
	holder := New(client, key, MinTTL)
	if !holder.Acquire(ctx, 0) {
		t.Fatal("holder 上锁失败")
	}
	releaseOnCleanup(t, holder)
	taskCtx, cancel := holder.Context(ctx)
	defer cancel()

	other := New(client, key, MinTTL)
	releaseOnCleanup(t, other)
	deadline := time.Now().Add(4 * MinTTL)
	for time.Now().Before(deadline) {
		ok, err := other.AcquireWithError(ctx, 0)
		if err != nil {
			t.Fatalf("取锁出错: %v", err)
		}
		if ok {
			t.Fatalf("TTL = MinTTL 时 holder 仍在持锁，另一实例却拿到了锁（双持有）")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := taskCtx.Err(); err != nil {
		t.Fatalf("续期正常时 holder 的任务 ctx 不应被取消: %v", context.Cause(taskCtx))
	}
}

// TestReacquireRenewTTL 验证持锁期间重复 Acquire 沿用当前周期（token 与 lost 通道不变），
// 并把 Redis 中的租约 TTL 刷新回完整时长。
func TestReacquireRenewTTL(t *testing.T) {
	ctx := t.Context()
	client, key := redisForTest(t)
	const ttl = 30 * time.Second
	lock := New(client, key, ttl)
	releaseOnCleanup(t, lock)
	if !lock.Acquire(ctx, 0) {
		t.Fatal("首次上锁失败")
	}
	id, lost := lock.id, lock.lost
	if ok, err := client.PExpire(ctx, key, 5*time.Second).Result(); !ok || err != nil {
		t.Fatalf("缩短租约以验证重复 Acquire 会刷新 TTL 失败，ok=%v err=%v", ok, err)
	}
	if !lock.Acquire(ctx, 0) || lock.id != id || lock.lost != lost {
		t.Fatal("持锁时重复 Acquire 应沿用当前周期")
	}
	if remaining, err := client.PTTL(ctx, key).Result(); err != nil || remaining <= ttl/2 {
		t.Fatalf("重复 Acquire 没有刷新 TTL，remaining=%v err=%v", remaining, err)
	}
}

// 同 token 重发取锁脚本（首次写入已生效但回包丢失，客户端重发同一命令）必须直接返回 OK
// 且不重置 TTL：续期与失锁判定都以首次发出时刻为基准，顺延过期时间会让租约活得比
// Go 层算好的安全余量更久。走真实 Redis：TTL 是否被重置只有真实的 PTTL 能验证
func TestSameTokenRetryDoesNotResetTTL(t *testing.T) {
	ctx := t.Context()
	client, key := redisForTest(t)
	id := uuid.NewV7().String()
	const ttl = 2 * time.Second
	if reply, err := client.Eval(ctx, lockLuaScript, []string{key}, id, ttl.Milliseconds(), false).Text(); err != nil || reply != "OK" {
		t.Fatalf("首次写入应成功，reply=%q err=%v", reply, err)
	}
	time.Sleep(600 * time.Millisecond)
	before, err := client.PTTL(ctx, key).Result()
	if err != nil || before <= 0 || before >= ttl {
		t.Fatalf("重发前应有剩余租约且已消耗大半，PTTL=%v err=%v", before, err)
	}
	if reply, err := client.Eval(ctx, lockLuaScript, []string{key}, id, ttl.Milliseconds(), false).Text(); err != nil || reply != "OK" {
		t.Fatalf("同 token 重发应直接返回 OK，reply=%q err=%v", reply, err)
	}
	after, err := client.PTTL(ctx, key).Result()
	if err != nil || after > before {
		t.Fatalf("同 token 重发不得重置 TTL，重发前 %v，重发后 %v err=%v", before, after, err)
	}
	requireRedisOwner(t, ctx, client, key, id)
}

// TestWatchdogRenewal 验证看门狗持续续期：持锁超过 3 个 TTL 后 key 仍归本实例，
// 释放后 key 被删除。
func TestWatchdogRenewal(t *testing.T) {
	ctx := t.Context()
	client, key := redisForTest(t)
	const ttl = time.Second
	lock := New(client, key, ttl)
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
		lock := New(stub, t.Name(), MinTTL)
		if !lock.Acquire(ctx, 0) {
			t.Fatal("上锁失败")
		}
		defer lock.Release(ctx)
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

// TestAcquireWithError 验证“锁被他人持有”与“Redis 故障”可被区分：
// 前者返回 (false, nil) 属于正常单飞，后者必须带回 error 供调用方告警
func TestAcquireWithError(t *testing.T) {
	ctx := context.Background()
	client, key := redisForTest(t)

	holder := New(client, key, 30*time.Second)
	if ok, err := holder.AcquireWithError(ctx, 0); !ok || err != nil {
		t.Fatalf("首次取锁应成功，ok=%v err=%v", ok, err)
	}
	releaseOnCleanup(t, holder)

	other := New(client, key, 30*time.Second)
	if ok, err := other.AcquireWithError(ctx, 0); ok || err != nil {
		t.Fatalf("锁被他人持有时应返回 (false, nil)，got ok=%v err=%v", ok, err)
	}
}

// TestAcquireWithErrorRedisDown 指向一个必定拒绝连接的端口模拟 Redis 故障：
// 必须返回 error，而不是像竞争失败那样返回 nil（否则调用方无法告警）
func TestAcquireWithErrorRedisDown(t *testing.T) {
	client := redis.NewClient(&redis.Options{
		Addr:        "127.0.0.1:1",
		DialTimeout: 200 * time.Millisecond,
		MaxRetries:  -1, // 关掉重试，避免用例耗时受默认重试策略影响
	})
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Errorf("close redis client: %v", err)
		}
	})

	lock := New(client, "TestAcquireWithErrorRedisDown", time.Second)
	ok, err := lock.AcquireWithError(context.Background(), 0)
	if ok {
		t.Fatal("Redis 不可达时不可能拿到锁")
	}
	if err == nil {
		t.Fatal("Redis 不可达应返回 error，否则调用方会把它当作正常竞争失败")
	}
}

// TestAcquireLogsRedisFailure Acquire 是 bool 包装：Redis 故障时必须返回 false，
// 并留下带 key 的错误日志，否则调用方只看到“取锁失败”，分不清竞争失败与 Redis 故障
func TestAcquireLogsRedisFailure(t *testing.T) {
	logs := captureRedisLockBusinessLogs(t)

	client := redis.NewClient(&redis.Options{
		Addr:        "127.0.0.1:1",
		DialTimeout: 200 * time.Millisecond,
		MaxRetries:  -1,
	})
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Errorf("close redis client: %v", err)
		}
	})

	lock := New(client, t.Name(), time.Second)
	if lock.Acquire(context.Background(), 0) {
		t.Fatal("Redis 不可达时不可能拿到锁")
	}
	log := logs.String()
	for _, want := range []string{"level=ERROR", "Error on acquiring lock", "zckg=zclock", t.Name(), "error="} {
		if !strings.Contains(log, want) {
			t.Fatalf("取锁失败日志缺少 %q，实际：%q", want, log)
		}
	}
}

// ctx 已取消时取锁必须立刻返回 (false, nil)，且不得向 Redis 发出任何命令：
// 无论取消发生在进入重试循环之前，还是排队等实例互斥锁之后
func TestAcquireSkipsRedisWhenCanceled(t *testing.T) {
	t.Run("进入重试循环前", func(t *testing.T) {
		var calls atomic.Int32
		lock := New(countingClient(&calls, "OK"), t.Name(), time.Second)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		ok, err := lock.AcquireWithError(ctx, 0)
		if ok || err != nil {
			t.Fatalf("已取消的 ctx 应返回 (false, nil)，实际 (%v, %v)", ok, err)
		}
		if calls.Load() != 0 {
			t.Fatalf("已取消的 ctx 不应触发 Redis 命令，实际 %d 次", calls.Load())
		}
	})

	// 排队等实例互斥锁期间取消：持住实例互斥锁，确认 acquire 拿到锁后
	// 复查 ctx 直接返回，不再向 Redis 发出取锁命令。
	t.Run("拿到实例互斥锁后", func(t *testing.T) {
		var calls atomic.Int32
		lock := New(countingClient(&calls, "OK"), t.Name(), time.Second)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		lock.mu.Lock()
		done := make(chan error, 1)
		go func() {
			ok, err := lock.acquire(ctx, time.Time{}, false)
			if ok {
				err = errors.New("已取消的 ctx 不应取锁成功")
			}
			done <- err
		}()
		cancel()
		lock.mu.Unlock()

		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("已取消的 ctx 应返回 (false, nil)，实际 (false, %v)", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("acquire 未在 ctx 取消后及时返回")
		}
		if calls.Load() != 0 {
			t.Fatalf("已取消的 ctx 不应触发 Redis 命令，实际 %d 次", calls.Load())
		}
	})
}

// 重试间隔结束、下一轮尝试开始前 ctx 已取消时必须直接返回 (false, nil)，
// 不得再向 Redis 发出第二次取锁命令。循环头的 ctx 复查与 acquire 内的复查构成双重保险，
// 本用例锁定外部可观察行为：取消之后取锁命令数不再增长。
func TestAcquireStopsBeforeRetryWhenContextCanceled(t *testing.T) {
	initClockTestLogger()
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		client := &evalRedis{eval: func(context.Context, string, []string, ...any) *redis.Cmd {
			calls.Add(1)
			return redis.NewCmdResult(nil, redis.Nil)
		}}
		lock := New(client, t.Name(), 30*time.Second)
		// 前 4 次 Err() 检查（入口、循环头、acquire、acquire 返回后）返回 nil，
		// 第 5 次即下一轮循环头开始返回已取消。
		ctx := &cancelAfterChecksContext{Context: context.Background(), after: 4, err: context.Canceled, done: make(chan struct{})}

		ok, err := lock.AcquireWithError(ctx, time.Second)
		if ok || err != nil {
			t.Fatalf("ctx 取消后应返回 (false, nil)，实际 (%v, %v)", ok, err)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("ctx 在重试间隔后已取消，不应发出第二次取锁命令，实际 %d 次", got)
		}
	})
}

// 取锁脚本返回的不是 OK 时必须按失败处理：既不能当作持锁，
// 也不能把已经写进 Redis 的 token 留在原地等 TTL 过期
func TestAcquireRejectsUnexpectedReply(t *testing.T) {
	ctx := t.Context()
	client, key := redisForTest(t)
	cleaned := make(chan error, 1)
	wrapper := &evalRedis{eval: func(ctx context.Context, script string, keys []string, args ...any) *redis.Cmd {
		if script == lockLuaScript {
			if err := client.Eval(ctx, script, keys, args...).Err(); err != nil {
				return redis.NewCmdResult(nil, err)
			}
			return redis.NewCmdResult("NOT-OK", nil)
		}
		cmd := client.Eval(ctx, script, keys, args...)
		if script == delLuaScript {
			cleaned <- cmd.Err()
		}
		return cmd
	}}
	lock := New(wrapper, key, 30*time.Second)

	ok, err := lock.AcquireWithError(ctx, 0)
	if ok || err == nil || !strings.Contains(err.Error(), "unexpected acquire reply") {
		t.Fatalf("非 OK 的回包必须按取锁失败返回，ok=%v err=%v", ok, err)
	}
	if lock.status {
		t.Fatal("非 OK 的回包不得让实例进入持锁状态")
	}
	select {
	case err := <-cleaned:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("已写入的锁未被清理")
	}
	requireRedisKeyMissing(t, ctx, client, key)
}

// TestAcquireAttemptBudget 验证单次取锁的预算上限：
// blocking 是总预算；非阻塞也受单次尝试上限约束；调用方 ctx 取消按正常失败返回。
func TestAcquireAttemptBudget(t *testing.T) {
	initClockTestLogger()
	const shortBudget = 200 * time.Millisecond
	for _, tc := range []struct {
		name         string
		blocking     time.Duration
		callerBudget time.Duration
		wantElapsed  time.Duration
		wantErr      error
	}{
		{"blocking 是总预算", shortBudget, 8 * time.Second, shortBudget, context.DeadlineExceeded},
		{"nonblocking 仍限单次尝试", 0, 8 * time.Second, acquireAttemptTimeout, context.DeadlineExceeded},
		{"cancel 调用方 ctx 结束不算故障", 10 * time.Second, shortBudget, shortBudget, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), tc.callerBudget)
				defer cancel()
				lock := New(&stubRedis{acquireHang: true}, t.Name(), 30*time.Second)
				started := time.Now()
				ok, err := lock.AcquireWithError(ctx, tc.blocking)
				if ok || !errors.Is(err, tc.wantErr) {
					t.Fatalf("取锁应返回 (false, %v)，实际 (%v, %v)", tc.wantErr, ok, err)
				}
				if elapsed := time.Since(started); elapsed != tc.wantElapsed {
					t.Fatalf("应在预算 %v 到期时返回，实际 %v", tc.wantElapsed, elapsed)
				}
			})
		})
	}
}

// TestAcquireRejectsLateSuccess 验证迟到的取锁成功回包不得启动持锁周期：
// 超过 blocking 预算、调用方取消或超出租约安全预算时都必须返回失败。
func TestAcquireRejectsLateSuccess(t *testing.T) {
	initClockTestLogger()
	for _, tc := range []struct {
		name     string
		blocking time.Duration
		cancel   bool
		ttl      time.Duration
		limit    time.Duration
	}{
		{"blocking budget", 200 * time.Millisecond, false, 10 * time.Second, 200 * time.Millisecond},
		{"caller cancel", 0, true, 10 * time.Second, 200 * time.Millisecond},
		{"lease budget", 0, false, time.Second, time.Second - renewTimeoutFor(time.Second)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				defer time.Sleep(2 * time.Second)
				client := &evalRedis{eval: func(ctx context.Context, script string, _ []string, _ ...any) *redis.Cmd {
					if script == lockLuaScript {
						time.Sleep(2 * time.Second)
						return redis.NewCmdResult("OK", nil)
					}
					return redis.NewCmdResult(int64(1), nil)
				}}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.cancel {
					time.AfterFunc(tc.limit, cancel)
				}
				lock := New(client, t.Name(), tc.ttl)
				defer lock.Release(context.Background())
				start := time.Now()
				ok, err := lock.AcquireWithError(ctx, tc.blocking)
				if ok || (tc.cancel && err != nil) || (!tc.cancel && !errors.Is(err, context.DeadlineExceeded)) {
					t.Fatalf("迟到的 OK 不应启动持锁周期，ok=%v err=%v", ok, err)
				}
				if elapsed := time.Since(start); elapsed != tc.limit {
					t.Fatalf("加锁应在预算 %v 到点时返回，实际耗时 %v", tc.limit, elapsed)
				}
			})
		})
	}
}

// TestReacquireCannotReviveMissingLease 验证重复取锁刷新现有租约时若发现锁已丢失，
// 不得新建周期；已失锁的 Context 立即取消，之后的取锁调用才使用新 token 开新周期。
func TestReacquireCannotReviveMissingLease(t *testing.T) {
	ctx := t.Context()
	client, key := redisForTest(t)
	lock := New(client, key, 30*time.Second)
	releaseOnCleanup(t, lock)
	if !lock.Acquire(ctx, 0) {
		t.Fatal("首次取锁失败")
	}
	firstID := lock.id
	task, cancel := lock.Context(ctx)
	defer cancel()
	if err := client.Del(ctx, key).Err(); err != nil {
		t.Fatal(err)
	}
	if ok, err := lock.AcquireWithError(ctx, 0); ok || err != nil {
		t.Fatalf("重复取锁不得重建已断开的租约，ok=%v err=%v", ok, err)
	}
	requireRedisKeyMissing(t, ctx, client, key)
	alreadyLost, cancelLost := lock.Context(ctx)
	defer cancelLost()
	if !errors.Is(context.Cause(alreadyLost), ErrLockLost) {
		t.Fatalf("已知失锁的 Context 必须在返回前取消，cause=%v", context.Cause(alreadyLost))
	}
	requireLockLost(t, task)
	if !lock.Acquire(ctx, 0) || lock.id == firstID {
		t.Fatal("后续取锁应启动不同 token 的新周期")
	}
}

// blocking 重复取锁发现租约已断开时必须立即返回 (false, nil)：
// 即使预算还剩很多也不能重试，更不能在同一调用内新建周期；失锁要有日志
func TestBlockingReacquireStopsWhenLeaseLost(t *testing.T) {
	logs := captureRedisLockBusinessLogs(t)

	ctx := t.Context()
	client, key := redisForTest(t)
	var attempts atomic.Int32
	wrapper := &evalRedis{eval: func(ctx context.Context, script string, keys []string, args ...any) *redis.Cmd {
		if script == lockLuaScript {
			attempts.Add(1)
		}
		return client.Eval(ctx, script, keys, args...)
	}}
	lock := New(wrapper, key, 30*time.Second)
	if !lock.Acquire(ctx, 0) {
		t.Fatal("首次取锁失败")
	}
	releaseOnCleanup(t, lock)
	firstID := lock.id
	task, cancel := lock.Context(ctx)
	defer cancel()
	if err := client.Del(ctx, key).Err(); err != nil {
		t.Fatal(err)
	}

	attempts.Store(0)
	ok, err := lock.AcquireWithError(ctx, 3*time.Second)
	if ok || err != nil {
		t.Fatalf("重复取锁发现租约已断开应返回 (false, nil)，实际 (%v, %v)", ok, err)
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("重复取锁发现失锁后不得重试或新建周期，取锁脚本应只执行 1 次，实际 %d 次", got)
	}
	if lock.id != firstID {
		t.Fatal("重复取锁发现失锁不得更换 token")
	}
	requireRedisKeyMissing(t, ctx, client, key)
	requireLockLost(t, task)
	log := logs.String()
	for _, want := range []string{"level=ERROR", "zckg=zclock", "重复取锁", "锁已不属于本实例", key} {
		if !strings.Contains(log, want) {
			t.Fatalf("重复取锁失锁日志缺少 %q，实际：%q", want, log)
		}
	}
}

// blocking 重复取锁遇到 Redis 故障属于可重试失败：在预算内继续刷新现有租约，
// 成功后沿用同一周期，不更换 token、不重建 lost
func TestBlockingReacquireRetriesRefreshFailure(t *testing.T) {
	ctx := t.Context()
	client, key := redisForTest(t)
	var attempts atomic.Int32
	var failFirst atomic.Bool
	wrapper := &evalRedis{eval: func(ctx context.Context, script string, keys []string, args ...any) *redis.Cmd {
		if script == lockLuaScript && attempts.Add(1) == 1 && failFirst.Load() {
			return redis.NewCmdResult(nil, errors.New("injected refresh error"))
		}
		return client.Eval(ctx, script, keys, args...)
	}}
	lock := New(wrapper, key, 30*time.Second)
	if !lock.Acquire(ctx, 0) {
		t.Fatal("首次取锁失败")
	}
	releaseOnCleanup(t, lock)
	firstID, firstLost := lock.id, lock.lost
	task, cancel := lock.Context(ctx)
	defer cancel()

	attempts.Store(0)
	failFirst.Store(true)
	ok, err := lock.AcquireWithError(ctx, 2*time.Second)
	if !ok || err != nil {
		t.Fatalf("续租故障后应在预算内重试并成功，实际 (%v, %v)", ok, err)
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("首次续租失败后应再续租一次，实际取锁脚本执行 %d 次", got)
	}
	if lock.id != firstID || lock.lost != firstLost {
		t.Fatal("重复取锁重试成功应沿用现有周期，不得更换 token 或 lost")
	}
	requireRedisOwner(t, ctx, client, key, firstID)
	if task.Err() != nil {
		t.Fatalf("续租重试成功不应取消任务 ctx，cause=%v", context.Cause(task))
	}
}

// blocking 重复取锁在重试等待期间当前周期失锁时，必须终止重试并返回 (false, nil)：
// 不能因为 lost 已关闭就被当成新取锁、在同一调用内启动新周期
func TestBlockingReacquireDoesNotSwitchToNewCycleAfterLoss(t *testing.T) {
	ctx := t.Context()
	var attempts atomic.Int32
	var lock *Lock
	client := &evalRedis{eval: func(ctx context.Context, script string, _ []string, _ ...any) *redis.Cmd {
		switch script {
		case lockLuaScript:
			n := attempts.Add(1)
			if n == 2 {
				lock.markLost()
				return redis.NewCmdResult(nil, errors.New("injected refresh error"))
			}
			return redis.NewCmdResult("OK", nil)
		default:
			return redis.NewCmdResult(int64(1), nil)
		}
	}}
	lock = New(client, t.Name(), time.Hour)
	releaseOnCleanup(t, lock)
	if !lock.Acquire(ctx, 0) {
		t.Fatal("首次取锁失败")
	}
	firstID := lock.id
	task, cancel := lock.Context(ctx)
	defer cancel()

	ok, err := lock.AcquireWithError(ctx, 2*time.Second)
	if ok || err != nil {
		t.Fatalf("重试期间失锁应直接返回 (false, nil)，实际 (%v, %v)", ok, err)
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("重试期间失锁不得再试或新建周期，取锁脚本应执行 2 次，实际 %d 次", got)
	}
	if lock.id != firstID {
		t.Fatal("重试期间失锁不得更换 token")
	}
	requireLockLost(t, task)
}

// 重复取锁的刷新命令返回 OK，但本周期在往返期间已失锁时必须按失败处理：
// 不得把已断开的租约当作续约成功，也不得更换 token 或启动新周期
func TestRefreshSuccessAfterLossIsRejected(t *testing.T) {
	ctx := t.Context()
	var attempts atomic.Int32
	var lock *Lock
	client := &evalRedis{eval: func(_ context.Context, script string, _ []string, args ...any) *redis.Cmd {
		if script != lockLuaScript {
			return redis.NewCmdResult(int64(1), nil)
		}
		attempts.Add(1)
		if refresh, _ := args[2].(bool); refresh {
			lock.markLost()
		}
		return redis.NewCmdResult("OK", nil)
	}}
	lock = New(client, t.Name(), time.Hour)
	releaseOnCleanup(t, lock)
	if !lock.Acquire(ctx, 0) {
		t.Fatal("首次取锁失败")
	}
	firstID := lock.id
	task, cancel := lock.Context(ctx)
	defer cancel()

	ok, err := lock.AcquireWithError(ctx, time.Second)
	if ok || err != nil {
		t.Fatalf("刷新成功但本周期已失锁应返回 (false, nil)，实际 (%v, %v)", ok, err)
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("应只执行一次刷新取锁脚本，实际 %d 次", got)
	}
	if lock.id != firstID {
		t.Fatal("刷新后失锁不得更换 token 或启动新周期")
	}
	requireLockLost(t, task)
}

// 调用开始时当前周期已判定失锁时，blocking 取锁按新的取锁处理：
// 使用新 token 开启新周期，而不是继续旧的失效周期
func TestBlockingAcquireAfterKnownLossStartsNewCycle(t *testing.T) {
	ctx := t.Context()
	var attempts atomic.Int32
	client := &evalRedis{eval: func(ctx context.Context, script string, _ []string, _ ...any) *redis.Cmd {
		if script == lockLuaScript {
			attempts.Add(1)
			return redis.NewCmdResult("OK", nil)
		}
		return redis.NewCmdResult(int64(1), nil)
	}}
	lock := New(client, t.Name(), time.Hour)
	releaseOnCleanup(t, lock)
	if !lock.Acquire(ctx, 0) {
		t.Fatal("首次取锁失败")
	}
	firstID := lock.id
	lock.markLost()
	lock.stopWatchdog()

	ok, err := lock.AcquireWithError(ctx, time.Second)
	if !ok || err != nil {
		t.Fatalf("已判失锁后的新取锁调用应成功开启新周期，实际 (%v, %v)", ok, err)
	}
	if lock.id == firstID {
		t.Fatal("已判失锁后的取锁应使用新的 token")
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("应只执行一次新周期取锁脚本，实际取锁脚本执行 %d 次", got)
	}
}

// 普通竞争失败（新取锁撞上他人的键）不应误记“重复取锁发现失锁”日志
func TestContendedAcquireDoesNotLogRefreshLoss(t *testing.T) {
	logs := captureRedisLockBusinessLogs(t)

	ctx := t.Context()
	client, key := redisForTest(t)
	holder := New(client, key, 30*time.Second)
	if !holder.Acquire(ctx, 0) {
		t.Fatal("首次取锁失败")
	}
	releaseOnCleanup(t, holder)
	contender := New(client, key, 30*time.Second)
	if ok, err := contender.AcquireWithError(ctx, 0); ok || err != nil {
		t.Fatalf("竞争失败应返回 (false, nil)，实际 (%v, %v)", ok, err)
	}
	if log := logs.String(); strings.Contains(log, "重复取锁") || strings.Contains(log, "锁已不属于本实例") {
		t.Fatalf("普通竞争失败不应记录重复取锁失锁日志：%q", log)
	}
}

// TestAcquireCleansUpUnconfirmedWrite 验证取锁写入已执行但回包丢失时，
// 返回错误并按 token 清理已写入的锁，避免残留到 TTL 过期。
func TestAcquireCleansUpUnconfirmedWrite(t *testing.T) {
	ctx := t.Context()
	client, key := redisForTest(t)
	lostReply := errors.New("injected acquire reply loss")
	cleaned := make(chan error, 1)
	wrapper := &evalRedis{eval: func(ctx context.Context, script string, keys []string, args ...any) *redis.Cmd {
		if script == lockLuaScript {
			if err := client.Eval(ctx, script, keys, args...).Err(); err != nil {
				return redis.NewCmdResult(nil, err)
			}
			return redis.NewCmdResult(nil, lostReply)
		}
		cmd := client.Eval(ctx, script, keys, args...)
		if script == delLuaScript {
			cleaned <- cmd.Err()
		}
		return cmd
	}}
	lock := New(wrapper, key, 30*time.Second)
	if ok, err := lock.AcquireWithError(ctx, 0); ok || !errors.Is(err, lostReply) {
		t.Fatalf("回包丢失应报告取锁失败，ok=%v err=%v", ok, err)
	}
	select {
	case err := <-cleaned:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("未清理已执行但未确认的取锁写入")
	}
	requireRedisKeyMissing(t, ctx, client, key)
}

// TestCanceledAcquireCleansUpLateSuccess 验证取锁命令已发出但调用方取消时，
// 立即返回 (false, nil)；迟到的成功回包到达后按 token 清理，Redis 不残留锁。
func TestCanceledAcquireCleansUpLateSuccess(t *testing.T) {
	client, key := redisForTest(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reply := make(chan struct{})
	unblockReply := sync.OnceFunc(func() { close(reply) })
	defer unblockReply()
	written, cleaned := make(chan error, 1), make(chan error, 1)
	wrapper := &evalRedis{eval: func(ctx context.Context, script string, keys []string, args ...any) *redis.Cmd {
		cmd := client.Eval(ctx, script, keys, args...)
		switch script {
		case lockLuaScript:
			written <- cmd.Err()
			<-reply
		case delLuaScript:
			cleaned <- cmd.Err()
		}
		return cmd
	}}
	lock := New(wrapper, key, 30*time.Second)
	result := make(chan error, 1)
	go func() {
		ok, err := lock.AcquireWithError(ctx, 0)
		if ok {
			err = errors.New("canceled acquire reported success")
		}
		result <- err
	}()
	select {
	case err := <-written:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("未执行 Redis 取锁写入")
	}
	cancel()
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("取消后仍在等待已发送命令的回包")
	}
	if exists, err := client.Exists(t.Context(), key).Result(); err != nil || exists != 1 {
		t.Fatalf("回包被扣住时，Redis 应仍持有未确认的锁，exists=%d err=%v", exists, err)
	}
	unblockReply()
	select {
	case err := <-cleaned:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("迟到的成功回包没有触发清理")
	}
	requireRedisKeyMissing(t, t.Context(), client, key)
}
