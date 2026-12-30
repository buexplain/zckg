package zctask

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/redis/go-redis/v9"
)

// ---------------- Redis 门控与队列脚手架 ----------------

func testRedisAddr() string {
	if addr := os.Getenv("ZCTASK_TEST_REDIS_ADDR"); addr != "" {
		return addr
	}
	return "127.0.0.1:6379"
}

// newTestRedis 遵循门控约定：TCP 不可达 t.Skip（消息含 Redis 与原始错误），
// 连通后的错误一律视为真实失败。
func newTestRedis(t *testing.T) *redis.Client {
	t.Helper()
	addr := testRedisAddr()
	conn, err := net.DialTimeout("tcp", addr, 500*time.Millisecond)
	if err != nil {
		t.Skipf("Redis 不可达，跳过集成测试: %v", err)
	}
	if err := conn.Close(); err != nil {
		t.Fatalf("关闭探测连接: %v", err)
	}
	client := redis.NewClient(&redis.Options{Addr: addr, ContextTimeoutEnabled: true})
	if err := client.Ping(context.Background()).Err(); err != nil {
		t.Fatalf("Redis 已连通但 Ping 失败: %v", err)
	}
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Errorf("关闭 Redis 客户端: %v", err)
		}
	})
	return client
}

// newTestQueue 使用唯一前缀，支持 t.Parallel()；收尾删除本队列的 5 个固定 key。
func newTestQueue(t *testing.T, client redis.UniversalClient, opts ...Option) *Queue {
	t.Helper()
	prefix := "{zctask:test}:" + strings.NewReplacer("/", "_", " ", "_").Replace(t.Name()) + ":" + uuid.NewV7().String()
	q, err := New(client, prefix, opts...)
	if err != nil {
		t.Fatalf("New 失败: %v", err)
	}
	t.Cleanup(func() {
		if err := client.Del(context.Background(), q.keys.keys()...).Err(); err != nil {
			t.Errorf("清理测试 key: %v", err)
		}
	})
	return q
}

// hfields 读取该 ID 的 9 个固定字段（nil 表示字段不存在）。
func hfields(t *testing.T, client redis.UniversalClient, q *Queue, id string) []any {
	t.Helper()
	vals, err := client.HMGet(context.Background(), q.keys.tasks, q.keys.fields(id)...).Result()
	if err != nil {
		t.Fatalf("HMGet 失败: %v", err)
	}
	return vals
}

func assertNoFieldResidue(t *testing.T, client redis.UniversalClient, q *Queue, id string) {
	t.Helper()
	for i, v := range hfields(t, client, q, id) {
		if v != nil {
			t.Fatalf("HDEL 后 <id>:%s 仍残留: %v", taskFieldSuffixes[i], v)
		}
	}
}

// ---------------- 状态机不变量表（与差分 fuzz 的权威不变量共用） ----------------

type invariant struct {
	name  string
	check func(context.Context, redis.UniversalClient, queueKeys) error
}

var stateInvariants = []invariant{
	{"同一 ID 在四个索引中至多一处", invariantAtMostOneIndex},
	{"token 仅在 processing 期间非空", invariantTokenOnlyWhileProcessing},
	{"索引中的 ID 必须有任务记录", invariantIndexedHasRecord},
}

func indexedIDs(ctx context.Context, c redis.UniversalClient, k queueKeys) (map[string]int, error) {
	ready, err := c.LRange(ctx, k.ready, 0, -1).Result()
	if err != nil {
		return nil, err
	}
	delayed, err := c.ZRange(ctx, k.delayed, 0, -1).Result()
	if err != nil {
		return nil, err
	}
	processing, err := c.ZRange(ctx, k.processing, 0, -1).Result()
	if err != nil {
		return nil, err
	}
	dead, err := c.LRange(ctx, k.dead, 0, -1).Result()
	if err != nil {
		return nil, err
	}
	counts := make(map[string]int)
	for _, ids := range [][]string{ready, delayed, processing, dead} {
		for _, id := range ids {
			counts[id]++
		}
	}
	return counts, nil
}

func invariantAtMostOneIndex(ctx context.Context, c redis.UniversalClient, k queueKeys) error {
	counts, err := indexedIDs(ctx, c, k)
	if err != nil {
		return err
	}
	for id, n := range counts {
		if n > 1 {
			return fmt.Errorf("ID %s 同时出现在 %d 个索引中", id, n)
		}
	}
	return nil
}

func invariantTokenOnlyWhileProcessing(ctx context.Context, c redis.UniversalClient, k queueKeys) error {
	counts, err := indexedIDs(ctx, c, k)
	if err != nil {
		return err
	}
	fields, err := c.HGetAll(ctx, k.tasks).Result()
	if err != nil {
		return err
	}
	for field, token := range fields {
		if !strings.HasSuffix(field, ":token") {
			continue
		}
		id := strings.TrimSuffix(field, ":token")
		if token != "" && counts[id] != 1 {
			return fmt.Errorf("ID %s 的 token 非空但不在 processing（索引计数 %d）", id, counts[id])
		}
	}
	return nil
}

func invariantIndexedHasRecord(ctx context.Context, c redis.UniversalClient, k queueKeys) error {
	counts, err := indexedIDs(ctx, c, k)
	if err != nil {
		return err
	}
	for id := range counts {
		ok, err := c.HExists(ctx, k.tasks, id+":type").Result()
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("ID %s 在索引中但缺少 <id>:type 记录", id)
		}
	}
	return nil
}

func assertInvariants(t *testing.T, c redis.UniversalClient, k queueKeys) {
	t.Helper()
	for _, inv := range stateInvariants {
		t.Run("不变量/"+inv.name, func(t *testing.T) {
			if err := inv.check(context.Background(), c, k); err != nil {
				t.Fatalf("%s: %v", inv.name, err)
			}
		})
	}
}

// ---------------- 测试 seam 替身 ----------------

// fakeMetrics 记录库发出的全部 Event，供 metrics 埋点断言；不自动注入
// newTestQueueWithSeams，避免依赖 fakeScripts 的单元测试触发 collectDepth 访问真实 Redis。
type fakeMetrics struct {
	mu     sync.Mutex
	events []Event
}

func newFakeMetrics() *fakeMetrics { return &fakeMetrics{} }

func (f *fakeMetrics) Record(e Event) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, e)
}

func (f *fakeMetrics) list() []Event {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]Event, len(f.events))
	copy(out, f.events)
	return out
}

func (f *fakeMetrics) count(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, e := range f.events {
		if e.Name == name {
			n++
		}
	}
	return n
}

func (f *fakeMetrics) find(name string) (Event, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, e := range f.events {
		if e.Name == name {
			return e, true
		}
	}
	return Event{}, false
}

type fakeWaiter struct {
	at time.Time
	ch chan time.Time
}

type fakeClock struct {
	mu      sync.Mutex
	t       time.Time
	waiters []fakeWaiter
}

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Unix(1_700_000_000, 0)}
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) after(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan time.Time, 1)
	c.waiters = append(c.waiters, fakeWaiter{at: c.t.Add(d), ch: ch})
	return ch
}

// hasWaiterFromNow 精确判断是否存在「从当前时刻起 d 后到期」的定时器，
// 供 shutdown/scheduler 测试在推进时钟前等待目标 timer 注册完成。
func (c *fakeClock) hasWaiterFromNow(d time.Duration) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	target := c.t.Add(d)
	for _, w := range c.waiters {
		if w.at.Equal(target) {
			return true
		}
	}
	return false
}

// waiterCount 返回当前挂起定时器数量（诊断用）。
func (c *fakeClock) waiterCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.waiters)
}

// advance 推进单调时钟并唤醒已到期的定时器。
func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
	rest := c.waiters[:0]
	for _, w := range c.waiters {
		if !w.at.After(c.t) {
			select {
			case w.ch <- c.t:
			default:
			}
			continue
		}
		rest = append(rest, w)
	}
	c.waiters = rest
}

type fakeScripts struct {
	mu sync.Mutex

	enqueueFn func() error
	promoteFn func() (int, error)
	reserveFn func() (*reservedTask, error)
	renewFn   func() (bool, error)
	ackFn     func() (bool, error)
	failFn    func() (bool, error)
	reclaimFn func() (int, error)
	replayFn  func() (bool, error)
	deleteFn  func() (bool, error)

	counts map[string]int
	args   map[string][]any
	ctxs   map[string]context.Context
}

func newFakeScripts() *fakeScripts {
	return &fakeScripts{counts: make(map[string]int), args: make(map[string][]any), ctxs: make(map[string]context.Context)}
}

func (f *fakeScripts) record(name string, ctx context.Context, args ...any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.counts[name]++
	f.args[name] = args
	f.ctxs[name] = ctx
}

func (f *fakeScripts) count(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.counts[name]
}

func (f *fakeScripts) lastArgs(name string) []any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.args[name]
}

// lastCtx 返回最近一次调用该脚本时传入的 ctx（用于验证预算 ctx 的取消行为）。
func (f *fakeScripts) lastCtx(name string) context.Context {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ctxs[name]
}

func (f *fakeScripts) enqueue(ctx context.Context, id TaskID, pattern string, payload []byte, delayMs int64, maxAttempts int) error {
	f.record("enqueue", ctx, id, pattern, payload, delayMs, maxAttempts)
	if f.enqueueFn != nil {
		return f.enqueueFn()
	}
	return nil
}

func (f *fakeScripts) promote(ctx context.Context) (int, error) {
	f.record("promote", ctx)
	if f.promoteFn != nil {
		return f.promoteFn()
	}
	return 0, nil
}

func (f *fakeScripts) reserve(ctx context.Context, token string, leaseMs int64) (*reservedTask, error) {
	f.record("reserve", ctx, token, leaseMs)
	if f.reserveFn != nil {
		return f.reserveFn()
	}
	return nil, nil
}

func (f *fakeScripts) renew(ctx context.Context, id TaskID, token string, leaseMs int64) (bool, error) {
	f.record("renew", ctx, id, token, leaseMs)
	if f.renewFn != nil {
		return f.renewFn()
	}
	return true, nil
}

func (f *fakeScripts) ack(ctx context.Context, id TaskID, token string) (bool, error) {
	f.record("ack", ctx, id, token)
	if f.ackFn != nil {
		return f.ackFn()
	}
	return true, nil
}

func (f *fakeScripts) fail(ctx context.Context, id TaskID, token string, permanent bool, lastError string, baseMs, capMs int64, deadMaxLen int) (bool, error) {
	f.record("fail", ctx, id, token, permanent, lastError, baseMs, capMs, deadMaxLen)
	if f.failFn != nil {
		return f.failFn()
	}
	return true, nil
}

func (f *fakeScripts) reclaim(ctx context.Context, baseMs, capMs int64, deadMaxLen int, reason string) (int, error) {
	f.record("reclaim", ctx, baseMs, capMs, deadMaxLen, reason)
	if f.reclaimFn != nil {
		return f.reclaimFn()
	}
	return 0, nil
}

func (f *fakeScripts) replayDead(ctx context.Context, id TaskID, delayMs int64, maxAttempts *int) (bool, error) {
	f.record("replayDead", ctx, id, delayMs, maxAttempts)
	if f.replayFn != nil {
		return f.replayFn()
	}
	return true, nil
}

func (f *fakeScripts) deleteDead(ctx context.Context, id TaskID) (bool, error) {
	f.record("deleteDead", ctx, id)
	if f.deleteFn != nil {
		return f.deleteFn()
	}
	return true, nil
}

var _ scriptRunner = (*fakeScripts)(nil)

// captureLogger 基于可注入 logger 捕获日志，不使用全局 slog.SetDefault（避免与 t.Parallel 冲突）。
type captureRecord struct {
	level slog.Level
	msg   string
	attrs string
}

type captureLogger struct {
	mu      sync.Mutex
	records []captureRecord
}

func (c *captureLogger) Handler() slog.Handler { return &captureHandler{c: c} }

func (c *captureLogger) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var b strings.Builder
	for _, r := range c.records {
		fmt.Fprintf(&b, "%s %s %s\n", r.level, r.msg, r.attrs)
	}
	return b.String()
}

func (c *captureLogger) Count(level slog.Level) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, r := range c.records {
		if r.level == level {
			n++
		}
	}
	return n
}

// Contains 判断是否有日志的 msg 或属性包含 s（用于锁死任务日志字段）。
func (c *captureLogger) Contains(s string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, r := range c.records {
		if strings.Contains(r.msg, s) || strings.Contains(r.attrs, s) {
			return true
		}
	}
	return false
}

type captureHandler struct{ c *captureLogger }

func (h *captureHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *captureHandler) Handle(_ context.Context, r slog.Record) error {
	var b strings.Builder
	r.Attrs(func(a slog.Attr) bool {
		fmt.Fprintf(&b, "%s=%v ", a.Key, a.Value)
		return true
	})
	h.c.mu.Lock()
	defer h.c.mu.Unlock()
	h.c.records = append(h.c.records, captureRecord{level: r.Level, msg: r.Message, attrs: b.String()})
	return nil
}
func (h *captureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *captureHandler) WithGroup(string) slog.Handler      { return h }

func newTestQueueWithSeams(t *testing.T, opts ...Option) (*Queue, *fakeScripts, *fakeClock, *captureLogger) {
	t.Helper()
	client := redis.NewClient(&redis.Options{Addr: testRedisAddr()})
	t.Cleanup(func() { _ = client.Close() })
	q, err := New(client, "{zctask:unit}:"+t.Name(), opts...)
	if err != nil {
		t.Fatalf("New 失败: %v", err)
	}
	fs := newFakeScripts()
	fc := newFakeClock()
	cl := &captureLogger{}
	q.scripts = fs
	q.clock = fc
	q.logger = slog.New(cl.Handler())
	return q, fs, fc, cl
}

// assertUTF8Bounded 用于 last_error 截断断言：合法 UTF-8 且不超过上限。
func assertUTF8Bounded(t *testing.T, s string, limit int) {
	t.Helper()
	if !utf8.ValidString(s) {
		t.Fatalf("截断结果不是合法 UTF-8: %q", s)
	}
	if len(s) > limit {
		t.Fatalf("截断结果 %d 字节超过上限 %d", len(s), limit)
	}
}
