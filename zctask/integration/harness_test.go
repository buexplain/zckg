package integration

// 真 Redis 守卫、zcquit 接线脚手架与命令计数（9.1 独立 integration 包）。
// 该包对 zcquit 的引用属测试依赖，不改变 zctask 包的模块边界。

import (
	"context"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/buexplain/zckg/zctask"
	"github.com/redis/go-redis/v9"
)

func redisAddr() string {
	if addr := os.Getenv("ZCTASK_TEST_REDIS_ADDR"); addr != "" {
		return addr
	}
	return "127.0.0.1:6379"
}

// testRedis：TCP 不可达 t.Skip（消息含 Redis 与原始错误），连通后的错误一律视为真实失败。
func testRedis(t *testing.T) *redis.Client {
	t.Helper()
	addr := redisAddr()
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

func uniquePrefix(t *testing.T) string {
	t.Helper()
	return "{zctask:it}:" + strings.NewReplacer("/", "_", " ", "_").Replace(t.Name()) + ":" + uuid.NewV7().String()
}

func tqKeys(prefix string) []string {
	return []string{
		prefix + ":tq:ready", prefix + ":tq:delayed", prefix + ":tq:processing",
		prefix + ":tq:dead", prefix + ":tq:tasks",
	}
}

func newQueue(t *testing.T, client redis.UniversalClient, opts ...zctask.Option) (*zctask.Queue, string) {
	t.Helper()
	prefix := uniquePrefix(t)
	q, err := zctask.New(client, prefix, opts...)
	if err != nil {
		t.Fatalf("New 失败: %v", err)
	}
	t.Cleanup(func() {
		if err := client.Del(context.Background(), tqKeys(prefix)...).Err(); err != nil {
			t.Errorf("清理测试 key: %v", err)
		}
	})
	return q, prefix
}

// commandCounter 用 go-redis Hook 统计命令数，供场景 9「返回后无后台 Redis 调用」断言。
type commandCounter struct{ n atomic.Int64 }

func (h *commandCounter) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *commandCounter) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		h.n.Add(1)
		return next(ctx, cmd)
	}
}
func (h *commandCounter) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		h.n.Add(int64(len(cmds)))
		return next(ctx, cmds)
	}
}

var _ redis.Hook = (*commandCounter)(nil)

func (h *commandCounter) load() int64 { return h.n.Load() }

func waitUntil(t *testing.T, cond func() bool, budget time.Duration) {
	t.Helper()
	deadline := time.Now().Add(budget)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("等待条件超时")
}

// pingTask 同时实现 Task 与 TaskHandler，供跨包端到端场景使用。
type pingTask struct {
	N      int    `json:"n"`
	Result string `json:"result,omitempty"`
}

func (*pingTask) Pattern() string { return "integration:ping" }
func (p *pingTask) Encode() ([]byte, error) {
	return zctask.EncodeJSON(p)
}
func (p *pingTask) Decode(payload []byte) (zctask.TaskHandler, error) {
	return zctask.DecodeJSON[pingTask](payload)
}
func (p *pingTask) Handle(ctx context.Context, info zctask.TaskInfo) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
		return nil
	}
}
