// 本文件集中放置 zclock 各测试文件共享的基础设施：
// Redis 集成环境门控与建连、Redis 状态断言、脚本替身、日志捕获与失锁日志断言。

package zclock

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/redis/go-redis/v9"
)

const (
	// redisTestAddrEnv 显式指定集成测试使用的 Redis 地址；未设置时默认连接本机 6379。
	redisTestAddrEnv = "REDIS_LOCK_TEST_ADDR"
	// defaultRedisTestAddr 与仓库 zcdb 集成测试一致，默认探测本机服务，不可达时 Skip。
	defaultRedisTestAddr = "127.0.0.1:6379"
)

// redisTestAddr 返回集成测试地址，默认为本地 6379，可用 REDIS_LOCK_TEST_ADDR 覆盖。
func redisTestAddr() string {
	if addr := os.Getenv(redisTestAddrEnv); addr != "" {
		return addr
	}
	return defaultRedisTestAddr
}

// requireRedisReachable 只把 TCP 不可达视为环境缺失并跳过；
// 端口可达后的建连或 Ping 失败说明驱动、认证或服务异常，必须 Fatal。
func requireRedisReachable(t *testing.T, addr string) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Skipf("Redis 不可达（%s）：%v；可执行 docker run -d --name zclock_test_redis -p 6379:6379 redis:7-alpine", addr, err)
	}
	if err := conn.Close(); err != nil {
		t.Errorf("关闭 Redis 探测连接失败：%v", err)
	}
}

// redisForTest 为每个用例建立独立 Redis 客户端并分配唯一锁 key，用例结束后删除 key。
// 环境依赖：REDIS_LOCK_TEST_ADDR（默认 127.0.0.1:6379）；Redis 不可达时 Skip。
// docker run -d -p 6379:6379 --name zclock_test_redis redis:7-alpine
func redisForTest(t *testing.T) (*redis.Client, string) {
	t.Helper()
	addr := redisTestAddr()
	requireRedisReachable(t, addr)
	client := redis.NewClient(&redis.Options{Addr: addr, ContextTimeoutEnabled: true})
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Errorf("close redis client: %v", err)
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		t.Fatalf("connect to Redis at %s: %v", addr, err)
	}
	key := "redislock:test:" + t.Name() + ":" + uuid.NewV7().String()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := client.Del(ctx, key).Err(); err != nil {
			t.Errorf("clean up test key %q: %v", key, err)
		}
	})
	return client, key
}

// downRedisClient 返回指向必定拒绝连接端口的独立 Redis 客户端，用于验证 Redis 故障路径。
// 固定关闭重试，避免用例耗时受默认重试策略影响；关闭 cleanup 统一注册在 helper 内。
func downRedisClient(t *testing.T) *redis.Client {
	t.Helper()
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
	return client
}

// requireRedisOwner 确认 Redis 中锁 key 的值等于期望 token。
func requireRedisOwner(t *testing.T, ctx context.Context, client *redis.Client, key, token string) {
	t.Helper()
	if value, err := client.Get(ctx, key).Result(); err != nil || value != token {
		t.Fatalf("Redis key %q 的持有者应为 %q，实际 %q，err=%v", key, token, value, err)
	}
}

func requireRedisKeyMissing(t *testing.T, ctx context.Context, client *redis.Client, key string) {
	t.Helper()
	if value, err := client.Get(ctx, key).Result(); !errors.Is(err, redis.Nil) {
		t.Fatalf("Redis key %q 应不存在，实际值=%q，err=%v", key, value, err)
	}
}

func requireLockLost(t *testing.T, ctx context.Context) {
	t.Helper()
	select {
	case <-ctx.Done():
		if cause := context.Cause(ctx); !errors.Is(cause, ErrLockLost) {
			t.Fatalf("任务取消原因应为 ErrLockLost，实际 %v", cause)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("任务未收到失锁信号")
	}
}

// waitWatchdogExit 等看门狗退出。看门狗的失锁日志先于 close(done) 写入（顺序由
// TestWatchdogCancelsTaskOnLockLost 的断言钉住），用例结束前等它退出，
// 失锁日志就不会串进后续用例的日志断言
func waitWatchdogExit(t *testing.T, lock *RedisLock) {
	t.Helper()
	select {
	case <-lock.watchdogDone:
	case <-time.After(2 * time.Second):
		t.Fatal("看门狗未退出")
	}
}

// waitForCallerBlockedOnInstanceMutex 确认指定调用方正阻塞在实例互斥锁上。
// 有它打底，后面的“未返回 / 之后返回”断言才落在互斥锁这条路径上，
// 而不是别处的偶发延迟
func waitForCallerBlockedOnInstanceMutex(t *testing.T, caller string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		stack := make([]byte, 1<<20)
		n := runtime.Stack(stack, true)
		if bytes.Contains(stack[:n], []byte("sync.(*Mutex).Lock")) && bytes.Contains(stack[:n], []byte(caller)) {
			return
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("%s 未阻塞在实例互斥锁上，当前栈：\n%s", caller, stack[:n])
		}
		runtime.Gosched()
	}
}

type evalRedis struct {
	redis.UniversalClient
	eval func(context.Context, string, []string, ...any) *redis.Cmd
}

func (r *evalRedis) Eval(ctx context.Context, script string, keys []string, args ...any) *redis.Cmd {
	return r.eval(ctx, script, keys, args...)
}

// lockedWriter 收集日志：别的用例遗留的看门狗可能同时在写，不能直接读 bytes.Buffer
type lockedWriter struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *lockedWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

// blockingErrorLogHandler 在记录 ERROR 日志时通知 entered 并阻塞到 release 关闭，
// 用来确定性地观察失锁日志写入与其它步骤（如 watchdogDone 关闭）的先后顺序。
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

// initClockTestLogger 在进入合成时钟（synctest）气泡前先写一条默认日志，
// 让默认 logger 的首次写入发生在气泡之外；各合成时钟用例在 synctest.Test 之前调用。
var initClockTestLogger = sync.OnceFunc(func() {
	slog.Default().Info("Initialize logger before synthetic clock tests")
})

// releaseOnCleanup 注册用例收尾的释放：释放失败必须可见，不能静默吞掉。
func releaseOnCleanup(t *testing.T, lock *RedisLock) {
	t.Helper()
	t.Cleanup(func() {
		if !lock.Release(context.Background()) {
			t.Errorf("用例收尾释放锁 %q 失败", lock.key)
		}
	})
}

// releaseOnDefer 供 synctest 气泡内的 defer 使用：t.Cleanup 在气泡退出后才执行，
// 所以气泡内必须在函数返回时释放；释放失败同样必须可见，不能静默吞掉。
func releaseOnDefer(t *testing.T, lock *RedisLock) {
	t.Helper()
	if !lock.Release(context.Background()) {
		t.Errorf("用例收尾释放锁 %q 失败", lock.key)
	}
}

// releaseNow 立即释放并断言成功：收尾路径上的释放失败不能静默吞掉。
func releaseNow(t *testing.T, lock *RedisLock) {
	t.Helper()
	if !lock.Release(context.Background()) {
		t.Errorf("释放锁 %q 失败", lock.key)
	}
}

type stubRedis struct {
	redis.UniversalClient

	acquireHang bool
	renewHang   bool
	renewFunc   func(call int) (any, error)
	delFunc     func()

	renewCalls atomic.Int32
	delCalls   atomic.Int32
}

func (s *stubRedis) Eval(ctx context.Context, script string, _ []string, _ ...any) *redis.Cmd {
	switch script {
	case lockLuaScript:
		if s.acquireHang {
			<-ctx.Done()
			return redis.NewCmdResult(nil, ctx.Err())
		}
		return redis.NewCmdResult("OK", nil)
	case renewLuaScript:
		call := s.renewCalls.Add(1)
		if s.renewHang {
			<-ctx.Done()
			return redis.NewCmdResult(nil, ctx.Err())
		}
		if s.renewFunc == nil {
			return redis.NewCmdResult(nil, errors.New("stubRedis: renewFunc 未设置"))
		}
		value, err := s.renewFunc(int(call))
		return redis.NewCmdResult(value, err)
	case delLuaScript:
		s.delCalls.Add(1)
		if s.delFunc != nil {
			s.delFunc()
		}
		return redis.NewCmdResult(int64(1), nil)
	default:
		return redis.NewCmdResult(nil, errors.New("stubRedis: 未预期的脚本"))
	}
}

func (s *stubRedis) renewCount() int {
	return int(s.renewCalls.Load())
}

func (s *stubRedis) delCount() int {
	return int(s.delCalls.Load())
}

const (
	watchdogLossLogMaxHold     = "Watchdog: 持锁已超过最长时限，停止续期，锁将在 TTL 后自然过期"
	watchdogLossLogSafeUntil   = "Watchdog: 已到租约安全截止时间，停止续期"
	watchdogLossLogConsecutive = "Watchdog: 连续续期失败，已无法保证持锁，正在中止任务"
	watchdogLossLogNotOwner    = "Watchdog: 锁已不属于本实例，正在中止任务"
)

// requireLogContains 断言捕获的日志同时包含全部片段，失败信息带截断后的实际日志。
func requireLogContains(t *testing.T, logs *lockedWriter, wants ...string) {
	t.Helper()
	output := logs.String()
	for _, want := range wants {
		if !strings.Contains(output, want) {
			t.Fatalf("日志缺少 %q，实际：%.4096s", want, output)
		}
	}
}

// waitForLogContains 轮询等待异步写入的日志包含全部片段，超时失败。
func waitForLogContains(t *testing.T, logs *lockedWriter, timeout time.Duration, wants ...string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		output := logs.String()
		missing := ""
		for _, want := range wants {
			if !strings.Contains(output, want) {
				missing = want
				break
			}
		}
		if missing == "" {
			return
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("日志超时未出现 %q，实际：%.4096s", missing, output)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func requireWatchdogLossLogOnly(t *testing.T, logs *lockedWriter, key, want string) {
	t.Helper()
	output := logs.String()
	if !strings.Contains(output, "level=ERROR") || !strings.Contains(output, "zckg=zclock") ||
		!strings.Contains(output, want) || !strings.Contains(output, key) {
		t.Fatalf("失锁日志应为 ERROR 级别且携带 zckg=zclock、包含 %q 与锁 Key %q，实际：%s", want, key, output)
	}
	for _, other := range []string{
		watchdogLossLogMaxHold,
		watchdogLossLogSafeUntil,
		watchdogLossLogConsecutive,
		watchdogLossLogNotOwner,
	} {
		if other == want {
			continue
		}
		if strings.Contains(output, other) {
			t.Fatalf("只应命中失锁分支日志 %q，实际还出现了 %q，日志：%s", want, other, output)
		}
	}
}

// captureRedisLockBusinessLogs 在用例期间把默认 logger 重定向到线程安全的 writer，
// 用例结束自动恢复，避免依赖日志的断言串入其他用例输出。
func captureRedisLockBusinessLogs(t *testing.T) *lockedWriter {
	t.Helper()
	previous := slog.Default()
	output := &lockedWriter{}
	slog.SetDefault(slog.New(slog.NewTextHandler(output, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return output
}
