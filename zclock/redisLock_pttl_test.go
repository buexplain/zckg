package zclock

// 本文件覆盖 PTTL 的返回值归一与错误路径；真实 Redis 集成用例的环境依赖与门控见
// testhelpers_test.go 的 redisForTest。

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// TestPTTL 验证持锁时返回正的剩余有效期、释放后 key 不存在返回 (0, nil)，
// 并通过对接口值的调用覆盖 Locker.PTTL。
func TestPTTL(t *testing.T) {
	ctx := t.Context()
	client, key := redisForTest(t)
	lock := NewRedisLock(client, key, 30*time.Second)
	var locker Locker = lock
	if !locker.Acquire(ctx, 0) {
		t.Fatal("取锁失败")
	}
	releaseOnCleanup(t, lock)

	ttl, err := locker.PTTL(ctx)
	if err != nil || ttl <= 0 || ttl > 30*time.Second {
		t.Fatalf("持锁时 PTTL 应为 (0, 30s] 内的剩余有效期，got ttl=%v err=%v", ttl, err)
	}
	if !locker.Release(ctx) {
		t.Fatal("释放锁失败")
	}
	ttl, err = locker.PTTL(ctx)
	if err != nil || ttl != 0 {
		t.Fatalf("key 不存在时 PTTL 应返回 (0, nil)，got ttl=%v err=%v", ttl, err)
	}
}

// TestPTTLNoExpiry 验证 key 存在但没有过期时间这一违反租约约定的状态会以 error 暴露，
// 而不是把 Redis 的 -1 哨兵当成负的剩余有效期返回。
func TestPTTLNoExpiry(t *testing.T) {
	ctx := t.Context()
	client, key := redisForTest(t)
	lock := NewRedisLock(client, key, 30*time.Second)
	if err := client.Set(ctx, key, "foreign", 0).Err(); err != nil {
		t.Fatalf("写入无过期时间的 key 失败：%v", err)
	}
	ttl, err := lock.PTTL(ctx)
	if err == nil {
		t.Fatalf("无过期时间的 key 应返回 error，got ttl=%v", ttl)
	}
	if ttl != 0 {
		t.Fatalf("出错时剩余有效期应为 0，got %v", ttl)
	}
	if !strings.Contains(err.Error(), "没有设置过期时间") || !strings.Contains(err.Error(), key) {
		t.Fatalf("error 应包含原因与 key，got %v", err)
	}
}

// TestPTTLCanceledContext 验证已取消的 ctx 直接返回取消错误，不查询 Redis：
// 用一个调用 PTTL 即 panic 的替身客户端证明命令未发出。
func TestPTTLCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	lock := NewRedisLock(panicOnPTTL{}, "TestPTTLCanceledContext", time.Second)
	ttl, err := lock.PTTL(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("已取消的 ctx 应返回 context.Canceled，got ttl=%v err=%v", ttl, err)
	}
	if ttl != 0 {
		t.Fatalf("出错时剩余有效期应为 0，got %v", ttl)
	}
}

// TestPTTLRedisDown 指向必定拒绝连接的端口：PTTL 必须返回带 key 上下文的 error。
func TestPTTLRedisDown(t *testing.T) {
	client := downRedisClient(t)
	lock := NewRedisLock(client, "TestPTTLRedisDown", time.Second)
	ttl, err := lock.PTTL(context.Background())
	if err == nil {
		t.Fatalf("Redis 不可达时 PTTL 应返回 error，got ttl=%v", ttl)
	}
	if ttl != 0 {
		t.Fatalf("出错时剩余有效期应为 0，got %v", ttl)
	}
	if !strings.Contains(err.Error(), "TestPTTLRedisDown") {
		t.Fatalf("error 应包含 key 上下文，got %v", err)
	}
}

// panicOnPTTL 在 PTTL 被调用时 panic，用于证明已取消的 ctx 不会触达 Redis。
type panicOnPTTL struct {
	redis.UniversalClient
}

func (panicOnPTTL) PTTL(context.Context, string) *redis.DurationCmd {
	panic("已取消的 ctx 不应调用 Redis PTTL")
}
