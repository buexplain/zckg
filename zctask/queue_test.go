package zctask

import (
	"context"
	"errors"
	"log/slog"
	"strings"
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
	if q.life.state.Load() != stateStopped {
		t.Fatal("Run 返回后应置 stopped")
	}
	if err := q.Run(context.Background()); err == nil {
		t.Fatal("停止后再次 Run 应返回 error")
	}
	if err := q.Run(nil); err == nil {
		t.Fatal("nil ctx 应返回 error")
	}
}

func TestRunConcurrentCallsOnlyOneSucceeds(t *testing.T) {
	// 直接验证装配点的状态裁决（不阻塞等待 ctx 取消）。
	q, _, _, _ := newTestQueueWithSeams(t)
	if err := q.life.beginRun(); err != nil {
		t.Fatalf("首次切换: %v", err)
	}
	if err := q.Run(context.Background()); err == nil {
		t.Fatal("运行中再次 Run 应返回 error")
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
