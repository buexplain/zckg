package zclock

// 本文件验证 Locker 接口满足关系及其接口调用路径；Redis 依赖与门控见
// testhelpers_test.go 的 redisForTest。

import (
	"context"
	"testing"
	"time"
)

// TestLocker 锁死 *RedisLock 满足 Locker，并验证通过接口值走完取锁、派生任务 ctx 与释放的主流程。
func TestLocker(t *testing.T) {
	ctx := t.Context()
	client, key := redisForTest(t)
	lock := NewRedisLock(client, key, 30*time.Second)
	var locker Locker = lock
	ok, err := locker.AcquireWithError(ctx, 0)
	if err != nil || !ok {
		t.Fatalf("通过 Locker 取锁失败：ok=%v err=%v", ok, err)
	}
	releaseOnCleanup(t, lock)
	requireRedisOwner(t, ctx, client, key, lock.id)

	taskCtx, cancel := locker.Context(ctx)
	defer cancel()
	if taskCtx.Err() != nil {
		t.Fatalf("持锁时任务 ctx 不应已取消：%v", context.Cause(taskCtx))
	}
	if !locker.Release(ctx) {
		t.Fatal("通过 Locker 释放失败")
	}
	requireRedisKeyMissing(t, ctx, client, key)
}
