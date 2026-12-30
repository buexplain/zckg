package zctask

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// TestDelayedLag 验证延迟滞后在空集合、已逾期与未到期三种情形下的取值。
func TestDelayedLag(t *testing.T) {
	if got := delayedLag(1000, nil); got != 0 {
		t.Fatalf("无到期任务应为 0，实际 %v", got)
	}
	if got := delayedLag(1000, []redis.Z{{Score: 900}}); got != 100 {
		t.Fatalf("已逾期 100ms 应为 100，实际 %v", got)
	}
	if got := delayedLag(1000, []redis.Z{{Score: 1500}}); got != 0 {
		t.Fatalf("未到期任务不应产生滞后，实际 %v", got)
	}
}

// TestCollectDepthRedisIntegration 验证按 Redis TIME 口径采集的 6 项队列仪表。
// 依赖 Redis：默认 127.0.0.1:6379（ZCTASK_TEST_REDIS_ADDR 可覆盖），不可达时 t.Skip。
func TestCollectDepthRedisIntegration(t *testing.T) {
	client := newTestRedis(t)
	q := newTestQueue(t, client)
	m := newFakeMetrics()
	q.metrics = m
	ctx := context.Background()

	nowRes, err := client.Time(ctx).Result()
	if err != nil {
		t.Fatal(err)
	}
	now := nowRes.UnixMilli()
	if err := client.RPush(ctx, q.keys.ready, "r1").Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.ZAdd(ctx, q.keys.delayed,
		redis.Z{Score: float64(now - 5000), Member: "d1"},
		redis.Z{Score: float64(now + 5000), Member: "d2"}).Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.ZAdd(ctx, q.keys.processing,
		redis.Z{Score: float64(now - 1000), Member: "p1"},
		redis.Z{Score: float64(now + 10000), Member: "p2"}).Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.RPush(ctx, q.keys.dead, "dead1").Err(); err != nil {
		t.Fatal(err)
	}

	q.collectDepth(ctx)

	assertGauge := func(name string, want float64) {
		t.Helper()
		ev, ok := m.find(name)
		if !ok || ev.Count != 0 || ev.Duration != 0 || ev.Gauge != want ||
			ev.Labels[LabelQueue] != q.keyPrefix {
			t.Fatalf("%s 期望 gauge=%v，实际 %+v", name, want, ev)
		}
	}
	assertGauge(EventQueueDepthReady, 1)
	assertGauge(EventQueueDepthDelayed, 2)
	assertGauge(EventQueueDepthProcessing, 2)
	assertGauge(EventQueueExpiredProcessing, 1)
	assertGauge(EventQueueDepthDead, 1)
	lag, ok := m.find(EventQueueDelayedLagMs)
	if !ok || lag.Gauge < 5000 || lag.Gauge > 6000 {
		t.Fatalf("最早延迟任务逾期应约 5000ms，实际 %+v", lag)
	}
	if got := m.count(EventStorageFailure); got != 0 {
		t.Fatalf("采集成功不应产生存储故障事件，实际 %d", got)
	}
}

// TestCollectDepthStorageFailure 验证 Redis 不可达时采集跳过仪表、按阶段收敛故障事件。
func TestCollectDepthStorageFailure(t *testing.T) {
	q, _, _, _ := newTestQueueWithSeams(t)
	broken := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1, DialTimeout: 50 * time.Millisecond})
	defer func() { _ = broken.Close() }()
	q.client = broken
	m := newFakeMetrics()
	q.metrics = m

	q.collectDepth(context.Background())
	if got := m.count(EventQueueDepthReady); got != 0 {
		t.Fatalf("TIME 失败后不应发出深度仪表，实际 %d", got)
	}
	if got := m.count(EventStorageFailure); got != 1 {
		t.Fatalf("应发出 1 条存储故障事件，实际 %d", got)
	}
	if ev, _ := m.find(EventStorageFailure); ev.Labels[LabelStage] != "metrics:time" {
		t.Fatalf("故障阶段不符: %+v", ev.Labels)
	}
}

// TestDepthSampleStageRecovery 锁死深度采集阶段的收敛状态可恢复：
// 失败后成功必须清除 active 标记，再次失败必须重新记 ERROR。
// 只在失败路径调 reportRedis 会让标记永久驻留，该阶段后续故障被永久静默。
func TestDepthSampleStageRecovery(t *testing.T) {
	q, _, _, cl := newTestQueueWithSeams(t)
	m := newFakeMetrics()
	q.metrics = m
	boom := errors.New("connection reset")

	q.depthSample("ready", EventQueueDepthReady, 0, boom)
	if cl.Count(slog.LevelError) != 1 {
		t.Fatalf("首次失败应记 1 条 ERROR，实际 %d", cl.Count(slog.LevelError))
	}
	// 成功路径必须过 reportRedis(nil)：清除标记并记恢复 INFO。
	q.depthSample("ready", EventQueueDepthReady, 3, nil)
	if q.failures.active["metrics:ready"] {
		t.Fatal("成功后应清除 metrics:ready 收敛标记，否则该阶段后续故障被永久静默")
	}
	if cl.Count(slog.LevelInfo) != 1 {
		t.Fatalf("恢复应记 1 条 INFO，实际 %d", cl.Count(slog.LevelInfo))
	}
	// 再次失败必须重新记 ERROR（回归锁死：修复前此处为 0）。
	q.depthSample("ready", EventQueueDepthReady, 0, boom)
	if cl.Count(slog.LevelError) != 2 {
		t.Fatalf("恢复后再次失败应重新记 ERROR，实际 %d\n%s", cl.Count(slog.LevelError), cl.String())
	}
	if got := m.count(EventStorageFailure); got != 2 {
		t.Fatalf("两次失败应各计 1 次 EventStorageFailure，实际 %d", got)
	}
	// 各阶段互不干扰：processing 首次失败独立记 ERROR。
	q.depthSample("processing", EventQueueDepthProcessing, 0, boom)
	if cl.Count(slog.LevelError) != 3 {
		t.Fatalf("不同阶段各自首次记 ERROR，实际 %d", cl.Count(slog.LevelError))
	}
}
