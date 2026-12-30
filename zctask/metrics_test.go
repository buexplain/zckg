package zctask

import (
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// TestWithMetricsAssembly 验证 WithMetrics 的装配与 nil/默认零成本语义。
func TestWithMetricsAssembly(t *testing.T) {
	client := redis.NewClient(&redis.Options{Addr: testRedisAddr()})
	defer func() { _ = client.Close() }()

	q, err := New(client, "{app}:orders")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if q.metrics != nil {
		t.Fatalf("未注入时应为 nil，实际 %T", q.metrics)
	}
	m := newFakeMetrics()
	q, err = New(client, "{app}:orders", WithMetrics(m))
	if err != nil {
		t.Fatalf("New WithMetrics: %v", err)
	}
	if q.metrics != m {
		t.Fatal("WithMetrics 未装配到 Queue")
	}
	q, err = New(client, "{app}:orders", WithMetrics(nil))
	if err != nil {
		t.Fatalf("New WithMetrics(nil): %v", err)
	}
	if q.metrics != nil {
		t.Fatal("WithMetrics(nil) 应维持未注入状态")
	}
}

// TestRecordEventContract 验证 Event 三选一字段、queue label 自动附加与 noop 安全。
func TestRecordEventContract(t *testing.T) {
	q, _, _, _ := newTestQueueWithSeams(t)
	m := newFakeMetrics()
	q.metrics = m

	q.record(EventTaskFinished, 1, 42*time.Millisecond, 0, LabelPattern, "p:a", LabelOutcome, OutcomeSuccess)
	evs := m.list()
	if len(evs) != 1 {
		t.Fatalf("应发出 1 条事件，实际 %d", len(evs))
	}
	e := evs[0]
	if e.Name != EventTaskFinished || e.Count != 1 || e.Duration != 42*time.Millisecond || e.Gauge != 0 {
		t.Fatalf("事件字段不符: %+v", e)
	}
	if len(e.Labels) != 3 || e.Labels[LabelQueue] != q.keyPrefix ||
		e.Labels[LabelPattern] != "p:a" || e.Labels[LabelOutcome] != OutcomeSuccess {
		t.Fatalf("label 不符: %+v", e.Labels)
	}

	q.record(EventQueueDepthReady, 0, 0, 7)
	e, ok := m.find(EventQueueDepthReady)
	if !ok || e.Count != 0 || e.Duration != 0 || e.Gauge != 7 ||
		len(e.Labels) != 1 || e.Labels[LabelQueue] != q.keyPrefix {
		t.Fatalf("仪表事件字段不符: %+v", e)
	}

	q.metrics = nil
	q.record(EventEnqueue, 1, 0, 0, LabelOutcome, OutcomeOK)
	noopMetrics{}.Record(Event{})
	if got := m.count(EventEnqueue); got != 0 {
		t.Fatalf("未注入时不应发出事件，实际 %d", got)
	}
}

// TestFailureStageString 锁死 metrics LabelStage 使用的阶段名契约。
func TestFailureStageString(t *testing.T) {
	for _, tc := range []struct {
		stage failureStage
		want  string
	}{
		{stageNone, "none"},
		{stageDecode, "decode"},
		{stageHandle, "handle"},
		{stagePanic, "panic"},
		{stageUnregistered, "unregistered"},
		{failureStage(99), "none"},
	} {
		if got := tc.stage.String(); got != tc.want {
			t.Fatalf("stage %d 应映射为 %q，实际 %q", tc.stage, tc.want, got)
		}
	}
}
