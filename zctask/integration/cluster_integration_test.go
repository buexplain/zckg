package integration

import (
	"context"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/buexplain/zckg/zctask"
	"github.com/redis/go-redis/v9"
)

// TestRedisServerVersionSupported 记录并校验真实 Redis 版本满足设计稿的 >=5.0 要求。
// 兼容性矩阵仍需在 CI 分别以 Redis 5.x 与 7.x 运行本套件。
func TestRedisServerVersionSupported(t *testing.T) {
	client := testRedis(t)
	info, err := client.Info(context.Background(), "server").Result()
	if err != nil {
		t.Fatal(err)
	}
	version := ""
	for _, line := range strings.Split(info, "\n") {
		if strings.HasPrefix(line, "redis_version:") {
			version = strings.TrimSpace(strings.TrimPrefix(line, "redis_version:"))
			break
		}
	}
	parts := strings.Split(version, ".")
	if len(parts) < 2 {
		t.Fatalf("无法解析 Redis 版本: %q", version)
	}
	major, err := strconv.Atoi(parts[0])
	if err != nil {
		t.Fatalf("无法解析 Redis 主版本: %q", version)
	}
	if major < 5 {
		t.Fatalf("Redis 版本 %s 低于要求的 5.0", version)
	}
	t.Logf("当前集成测试 Redis 版本: %s", version)
}

// TestEndToEndRedisCluster 在提供 ZCTASK_TEST_REDIS_CLUSTER_ADDR 时验证 hash tag 同槽与完整消费链路。
func TestEndToEndRedisCluster(t *testing.T) {
	addr := os.Getenv("ZCTASK_TEST_REDIS_CLUSTER_ADDR")
	if addr == "" {
		t.Skip("未设置 ZCTASK_TEST_REDIS_CLUSTER_ADDR，跳过真实 Redis Cluster 测试")
	}
	client := redis.NewClusterClient(&redis.ClusterOptions{
		Addrs: strings.Split(addr, ","),
	})
	t.Cleanup(func() { _ = client.Close() }) // 先于 newQueue 的 key 清理注册，后执行
	if err := client.Ping(context.Background()).Err(); err != nil {
		t.Fatalf("Redis Cluster Ping 失败: %v", err)
	}
	q, prefix := newQueue(t, client, zctask.WithPollInterval(10*time.Millisecond))
	handled := make(chan zctask.TaskInfo, 1)
	if err := q.Handle(&integrationTask{pattern: "e2e:cluster", handle: func(_ context.Context, info zctask.TaskInfo) error {
		handled <- info
		return nil
	}}); err != nil {
		t.Fatal(err)
	}
	id, err := q.Enqueue(context.Background(), &integrationTask{pattern: "e2e:cluster", payload: "cluster"})
	if err != nil {
		t.Fatalf("Cluster 入队失败（检查 keyPrefix hash tag）: %v", err)
	}
	run := startConsumer(t, q)
	select {
	case got := <-handled:
		if got.ID != id {
			t.Fatalf("Cluster 消费 ID 不符: %+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Cluster 任务未被消费")
	}
	waitFor(t, 3*time.Second, func() bool { return queueEmpty(client, prefix) })
	if err := run.stop(t); err != nil {
		t.Fatal(err)
	}
}
