package zctask

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/redis/go-redis/v9"
)

func TestNewValidation(t *testing.T) {
	client := redis.NewClient(&redis.Options{Addr: testRedisAddr()})
	defer func() { _ = client.Close() }()

	for _, tc := range []struct {
		name   string
		client redis.UniversalClient
		prefix string
		opts   []Option
		want   string
	}{
		{"nil client", nil, "app", nil, "Redis 客户端为空"},
		{"空前缀", client, "", nil, "keyPrefix 为空"},
		{"非法 Option", client, "app", []Option{WithConcurrency(0)}, "并发数非法"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q, err := New(tc.client, tc.prefix, tc.opts...)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("期望错误含 %q，实际 %v", tc.want, err)
			}
			if q != nil {
				t.Fatal("构造失败不应返回半成品 *Queue")
			}
		})
	}
}

func TestNewAssembly(t *testing.T) {
	client := redis.NewClient(&redis.Options{Addr: testRedisAddr()})
	defer func() { _ = client.Close() }()
	q, err := New(client, "{app}:orders")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if q.client != client || q.keyPrefix != "{app}:orders" || q.cfg != defaultQueueConfig() {
		t.Fatalf("装配错误: %+v", q)
	}
	if q.logger == nil || q.clock == nil || q.scripts == nil || q.life == nil || q.handlers == nil {
		t.Fatal("seam 字段应有默认实现")
	}
	if _, ok := q.scripts.(*redisScripts); !ok {
		t.Fatalf("生产路径应使用 redisScripts，实际 %T", q.scripts)
	}
	if got := q.keys.keys()[0]; got != "{app}:orders:tq:ready" {
		t.Fatalf("key 派生错误: %s", got)
	}
}

func TestRunLifecycleGuards(t *testing.T) {
	q, _, _, _ := newTestQueueWithSeams(t)
	if err := q.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "未注册任何任务处理器") {
		t.Fatalf("空消费者应尽早报错，实际 %v", err)
	}
	// 只有「成功调用」才消耗一次性生命周期，空消费者的失败调用不得把队列置为 stopped。
	if q.life.state.Load() != stateNew {
		t.Fatal("未注册 handler 的 Run 失败不应消耗一次性生命周期")
	}
	if err := q.Handle(&stubHandler{pattern: "p"}); err != nil {
		t.Fatalf("失败调用后仍应可注册: %v", err)
	}
	if err := q.Run(nil); err == nil {
		t.Fatal("nil ctx 应返回 error")
	}
	if q.life.state.Load() != stateNew {
		t.Fatal("nil ctx 的失败调用同样不应消耗生命周期")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // 已取消：调度立即返回，走正常排空收口
	if err := q.Run(ctx); err != nil {
		t.Fatalf("注册后应可成功 Run，实际 %v", err)
	}
	if q.life.state.Load() != stateStopped {
		t.Fatal("Run 返回后应置 stopped")
	}
	if err := q.Run(context.Background()); err == nil {
		t.Fatal("停止后再次 Run 应返回 error")
	}
}

func TestRunConcurrentCallsOnlyOneSucceeds(t *testing.T) {
	q, _, _, _ := newTestQueueWithSeams(t)
	if err := q.Handle(&stubHandler{pattern: "p"}); err != nil {
		t.Fatal(err)
	}
	const callers = 16
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errs := make(chan error, callers)
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- q.Run(ctx)
		}()
	}
	cancel()
	wg.Wait()
	close(errs)
	succeeded := 0
	for err := range errs {
		if err == nil {
			succeeded++
			continue
		}
		if !strings.Contains(err.Error(), "只能成功调用一次") {
			t.Fatalf("并发 Run 失败应仅返回一次性生命周期错误，实际 %v", err)
		}
	}
	if succeeded != 1 {
		t.Fatalf("并发 Run 应恰好成功 1 次，实际 %d", succeeded)
	}
	if q.life.state.Load() != stateStopped {
		t.Fatal("唯一成功的 Run 返回后应置 stopped")
	}
}

func TestReportRedisConvergence(t *testing.T) {
	q, _, _, cl := newTestQueueWithSeams(t)
	boom := errors.New("connection reset")
	for i := 0; i < 5; i++ {
		q.reportRedis("promote", boom)
	}
	if cl.Count(slog.LevelError) != 1 {
		t.Fatalf("持续故障只应输出 1 条 ERROR，实际 %d\n%s", cl.Count(slog.LevelError), cl.String())
	}
	q.reportRedis("promote", nil)
	if cl.Count(slog.LevelInfo) != 1 {
		t.Fatalf("恢复应输出 1 条 INFO，实际 %d\n%s", cl.Count(slog.LevelInfo), cl.String())
	}
	q.reportRedis("promote", nil)
	if cl.Count(slog.LevelInfo) != 1 {
		t.Fatalf("无故障时不重复输出恢复 INFO，实际 %d", cl.Count(slog.LevelInfo))
	}
	q.reportRedis("reclaim", boom)
	if cl.Count(slog.LevelError) != 2 {
		t.Fatalf("不同阶段各自首次记 ERROR，实际 %d", cl.Count(slog.LevelError))
	}
}

// TestReportRedisConvergenceWithMetrics 锁死日志收敛与指标计数的分离：
// 持续故障日志只记一次，但 metrics 必须每次失败都计数，否则监控看不到故障规模。
func TestReportRedisConvergenceWithMetrics(t *testing.T) {
	q, _, _, cl := newTestQueueWithSeams(t)
	m := newFakeMetrics()
	q.metrics = m
	boom := errors.New("connection reset")
	for i := 0; i < 5; i++ {
		q.reportRedis("promote", boom)
	}
	if cl.Count(slog.LevelError) != 1 {
		t.Fatalf("日志仍应收敛为 1 条 ERROR，实际 %d", cl.Count(slog.LevelError))
	}
	evs := m.list()
	if len(evs) != 5 {
		t.Fatalf("metrics 应逐次计数 5 条，实际 %d", len(evs))
	}
	for _, e := range evs {
		if e.Name != EventStorageFailure || e.Count != 1 ||
			e.Labels[LabelStage] != "promote" || e.Labels[LabelQueue] != q.keyPrefix {
			t.Fatalf("存储故障事件不符: %+v", e)
		}
	}
	q.reportRedis("promote", nil)
	if got := m.count(EventStorageFailure); got != 5 {
		t.Fatalf("恢复不应新增失败事件，实际 %d", got)
	}
}
