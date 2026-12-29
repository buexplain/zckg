package zccorn

import (
	"context"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/buexplain/zckg/zclock"
	"github.com/redis/go-redis/v9"
	"github.com/robfig/cron/v3"
)

// 本文件是 zccorn 包的测试脚手架：真 Redis 的跳过守卫、任务构造、日志捕获。
// 用例只表达"要验证什么"，不再各自重复这几段样板

func noop(context.Context) error { return nil }

// testKeyPrefix 测试用的 key 前缀：与生产一样经它派生任务锁与周期标记
const testKeyPrefix = "testapp"

// dailyTick 用例里反复用到的"每日 09:30"触发时刻：固定日期加 UTC，
// 让断言不随本机时区与当天日期漂移
var dailyTick = time.Date(2026, 11, 4, 9, 30, 0, 0, time.UTC)

// testRedisAddr 测试用 Redis 地址，ZCCORN_TEST_REDIS_ADDR 可覆盖
func testRedisAddr() string {
	if addr := os.Getenv("ZCCORN_TEST_REDIS_ADDR"); addr != "" {
		return addr
	}
	return "127.0.0.1:6379"
}

// testClient 构造一个测试用客户端。redis.NewClient 不做网络 IO，
// 因此不需要 Redis 的用例也能安全构造调度器
func testClient() redis.UniversalClient {
	return redis.NewClient(&redis.Options{Addr: testRedisAddr()})
}

// testRedis 需要真 Redis 的用例统一从这里取客户端（取锁、周期标记、PTTL 都依赖它），
// 不可达时跳过
func testRedis(t *testing.T) redis.UniversalClient {
	t.Helper()
	client := testClient()
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Ping(context.Background()).Err(); err != nil {
		t.Skipf("Redis 不可达，跳过该用例: %v", err)
	}
	return client
}

// cleanKeys 清掉一个任务在 Redis 上的残留：锁、指定 key 与按前缀能扫到的周期标记。
// 周期标记的 key 里带桶号（无法预知），不扫干净会让 -count=2 的第二轮被上一轮的标记挡住
func cleanKeys(t *testing.T, client redis.UniversalClient, lockKey string, extraKeys ...string) {
	t.Helper()
	ctx := context.Background()
	_ = client.Del(ctx, append([]string{lockKey}, extraKeys...)...).Err()
	iter := client.Scan(ctx, 0, lockKey+":ran:*", 100).Iterator()
	for key := range iter.Vals(ctx) {
		_ = client.Del(ctx, key).Err()
	}
	if err := iter.Err(); err != nil {
		t.Fatalf("清理周期标记失败: %v", err)
	}
}

// newTestScheduler 构造一个未启动的调度器：每个用例一份自己的状态，
// 不再需要隔离包级全局注册表
func newTestScheduler(t *testing.T, opts ...Option) *Scheduler {
	t.Helper()
	s, err := New(testClient(), testKeyPrefix, opts...)
	if err != nil {
		t.Fatalf("构造调度器失败: %v", err)
	}
	return s
}

// newTestLocalScheduler 构造一个未启动的单机调度器：任务锁与周期幂等标记都在进程内。
// 本地后端的存在意义就是"不部署 Redis 也能跑"，用它写的用例一律不碰 Redis
func newTestLocalScheduler(t *testing.T, opts ...Option) *Scheduler {
	t.Helper()
	// 周期标记表是进程级共享的：用例之间必须清干净，否则上一条用例留下的标记
	// 会把下一条（含 -count=2 的第二遍）挡在 claim 上
	t.Cleanup(func() {
		localMarks.mu.Lock()
		localMarks.marks = make(map[string]time.Time)
		localMarks.mu.Unlock()
	})
	s, err := NewLocal(testKeyPrefix, opts...)
	if err != nil {
		t.Fatalf("构造单机调度器失败: %v", err)
	}
	return s
}

// testJobSpec 构造测试任务的入参。零值即最常用配置：owner=machineA、lockTTL=10s
// （直接写进 job，绕过按周期推导，让用例不必等 30s 的锁自然过期）
type testJobSpec struct {
	jobName    string
	expression string
	owner      string
	lockTTL    time.Duration
	pttl       func(context.Context) (time.Duration, error)
	runCount   *atomic.Int32
	// local 用单机内存后端构造调度器（不碰 Redis）
	local bool
}

// newTestJob 构造一个可直接调 run / logCronSkip 的 job：锁 key 与 newJob 同口径，
// 让用例与生产走同一条 key 规则
func newTestJob(t *testing.T, spec testJobSpec) job {
	t.Helper()
	if spec.lockTTL <= 0 {
		spec.lockTTL = 10 * time.Second
	}
	if spec.owner == "" {
		spec.owner = "machineA"
	}
	sched, err := cronParser.Parse(spec.expression)
	if err != nil {
		t.Fatalf("解析表达式 %q 失败: %v", spec.expression, err)
	}
	runCount := spec.runCount
	s := newTestScheduler(t)
	if spec.local {
		s = newTestLocalScheduler(t)
	}
	return job{
		s:          s,
		name:       spec.jobName,
		expression: spec.expression,
		fn: func(context.Context) error {
			if runCount != nil {
				runCount.Add(1)
			}
			return nil
		},
		sched:    sched,
		schedKey: mustScheduleKey(t, sched),
		lockKey:  testKeyPrefix + ":cjLock:" + spec.jobName,
		lockTTL:  spec.lockTTL,
		owner:    spec.owner,
		pttl:     spec.pttl,
	}
}

// mustScheduleKey 取归一后的调度标识，失败即用例失败
func mustScheduleKey(t *testing.T, sched cron.Schedule) string {
	t.Helper()
	key, err := scheduleKey(sched)
	if err != nil {
		t.Fatalf("归一调度失败: %v", err)
	}
	return key
}

// newPeriodJob 构造一个只用于推算周期桶的 job（不执行、不碰 Redis、不打日志）
func newPeriodJob(t *testing.T, lockKey, expression string) job {
	t.Helper()
	sched, err := cronParser.Parse(expression)
	if err != nil {
		t.Fatalf("解析表达式 %q 失败: %v", expression, err)
	}
	return job{s: newTestScheduler(t), expression: expression, sched: sched, schedKey: mustScheduleKey(t, sched), lockKey: lockKey}
}

// stalledLocker 取锁时一直等到 ctx 被取消（模拟 Redis 卡死），用来验证闸门阶段的
// 取消与预算：调度停止、调用方取消时触发必须立刻静默放弃，预算到期则按故障告警。
// 其余方法闸门阶段走不到，按最小实现返回
type stalledLocker struct {
	entered chan struct{}
	mu      sync.Mutex
	calls   int
}

func newStalledLocker() *stalledLocker {
	return &stalledLocker{entered: make(chan struct{}, 8)}
}

func (l *stalledLocker) newLock(string, time.Duration) zclock.Locker { return l }

func (l *stalledLocker) Acquire(ctx context.Context, blocking time.Duration) bool {
	ok, _ := l.AcquireWithError(ctx, blocking)
	return ok
}

func (l *stalledLocker) AcquireWithError(ctx context.Context, _ time.Duration) (bool, error) {
	l.mu.Lock()
	l.calls++
	l.mu.Unlock()
	l.entered <- struct{}{}
	<-ctx.Done()
	// 与 zclock 同口径：ctx 已取消按"没抢到"返回，不报 Redis 故障
	return false, nil
}

func (l *stalledLocker) Context(parent context.Context) (context.Context, context.CancelFunc) {
	return parent, func() {}
}

func (l *stalledLocker) PTTL(context.Context) (time.Duration, error) { return 0, nil }

func (l *stalledLocker) Release(context.Context) bool { return true }

func (l *stalledLocker) callCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.calls
}

// newStalledScheduler 用卡死的锁装配调度器（周期标记仍是进程内的），并登记标记表清理
func newStalledScheduler(t *testing.T, opts ...Option) (*Scheduler, *stalledLocker) {
	t.Helper()
	locker := newStalledLocker()
	s, err := newScheduler(testKeyPrefix, locker.newLock, localMarks, true, opts...)
	if err != nil {
		t.Fatalf("构造调度器失败: %v", err)
	}
	t.Cleanup(func() {
		localMarks.mu.Lock()
		localMarks.marks = make(map[string]time.Time)
		localMarks.mu.Unlock()
	})
	return s, locker
}

// inFailure 某任务是否处于 Redis 故障态（只读，不改状态）
func inFailure(s *Scheduler, jobName string) bool {
	s.failures.mu.Lock()
	defer s.failures.mu.Unlock()
	_, ok := s.failures.state[jobName]
	return ok
}

// resetSkipState 清掉某任务的跳过状态并登记清理
func resetSkipState(t *testing.T, s *Scheduler, name string) {
	t.Helper()
	s.skips.reset(name)
	t.Cleanup(func() { s.skips.reset(name) })
}

// resetFailure 清掉某任务的 Redis 故障态并登记清理
func resetFailure(t *testing.T, s *Scheduler, name string) {
	t.Helper()
	s.failures.end(name)
	t.Cleanup(func() { s.failures.end(name) })
}

// isNoted / isStuck 断言状态本身。放在测试文件里而不是生产代码：
// 它们不参与任何业务判断，只是把状态读出来给用例看
func (s *skipState) isNoted() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.noted
}

func (s *skipState) isStuck() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stuck
}

// capturedLog 一条被捕获的日志：级别、文案与结构化字段（key/value 已配好对）
type capturedLog struct {
	level  slog.Level
	msg    string
	fields map[string]any
}

// field 取结构化字段；缺失直接失败——字段静默消失和字段值错都是缺陷
func (l capturedLog) field(t *testing.T, key string) any {
	t.Helper()
	value, ok := l.fields[key]
	if !ok {
		t.Fatalf("%q 级别 %v 的日志缺少字段 %q，实际字段 %v", l.msg, l.level, key, l.fields)
	}
	return value
}

// logCapture 收集 slog 默认 logger 打出的日志。zccorn 不带日志注入点，一律走
// slog.Default()，用例装上这个 handler 后断言的就是"到底打没打、哪一条、什么级别"
type logCapture struct {
	mu      sync.Mutex
	entries []capturedLog
}

// captureLogs 把捕获器装成 slog 默认 logger，用例结束后恢复原 logger
func captureLogs(t *testing.T) *logCapture {
	t.Helper()
	c := &logCapture{}
	prev := slog.Default()
	slog.SetDefault(slog.New(c))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return c
}

func (c *logCapture) Enabled(context.Context, slog.Level) bool { return true }

func (c *logCapture) Handle(_ context.Context, record slog.Record) error {
	fields := make(map[string]any, record.NumAttrs())
	record.Attrs(func(attr slog.Attr) bool {
		fields[attr.Key] = attr.Value.Any()
		return true
	})
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = append(c.entries, capturedLog{level: record.Level, msg: record.Message, fields: fields})
	return nil
}

func (c *logCapture) WithAttrs([]slog.Attr) slog.Handler { return c }

func (c *logCapture) WithGroup(string) slog.Handler { return c }

// snapshot 返回已捕获日志的副本
func (c *logCapture) snapshot() []capturedLog {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]capturedLog(nil), c.entries...)
}

// reset 丢弃已捕获的日志：同一个用例要分段断言"这一步打了几条"
func (c *logCapture) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = nil
}

// wantSilent 断言没有任何输出
func (c *logCapture) wantSilent(t *testing.T, why string) {
	t.Helper()
	if logs := c.snapshot(); len(logs) != 0 {
		t.Fatalf("%s：不应有任何输出，实际 %d 条 %+v", why, len(logs), logs)
	}
}

// wantLog 断言恰好一条输出且级别匹配，返回该条便于继续断言字段
func (c *logCapture) wantLog(t *testing.T, level slog.Level, why string) capturedLog {
	t.Helper()
	logs := c.snapshot()
	if len(logs) != 1 {
		t.Fatalf("%s：应恰好输出 1 条日志，实际 %d 条 %+v", why, len(logs), logs)
	}
	if logs[0].level != level {
		t.Fatalf("%s：级别应为 %v，实际 %v（文案 %q）——告警必须是 Error 才进告警通道", why, level, logs[0].level, logs[0].msg)
	}
	if logs[0].msg == "" {
		t.Fatalf("%s：文案不能为空，否则日志上看不出发生了什么", why)
	}
	return logs[0]
}
