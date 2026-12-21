package zclock

import (
	"context"
	"time"
)

// Locker 抽象了锁的完整公开契约，*RedisLock（跨进程分布式）与 *LocalLock（单机单进程）都实现该接口。
// 调用方依赖该接口可以在测试中替换为替身，或在不改动调用代码的前提下切换锁实现。各方法语义与
// *RedisLock 的同名方法完全一致，包括“不应与同实例的取锁或释放并发调用”等约定。
type Locker interface {
	// Acquire 尝试在 blocking 预算内取锁；Redis 故障会记错误日志后以 false 返回。
	Acquire(ctx context.Context, blocking time.Duration) bool
	// AcquireWithError 与 Acquire 相同，但区分竞争失败/ctx 取消与 Redis 故障。
	AcquireWithError(ctx context.Context, blocking time.Duration) (bool, error)
	// Context 返回随锁失效而取消的任务 ctx；调用方仍需调用返回的 cancel。
	Context(parent context.Context) (context.Context, context.CancelFunc)
	// PTTL 返回锁 key 的剩余有效期；key 不存在时返回 (0, nil)。
	PTTL(ctx context.Context) (time.Duration, error)
	// Release 停止续期并按 token 删除锁；未获确认时返回 false，可用新 ctx 重试。
	Release(ctx context.Context) bool
}

// 编译期断言两个实现都满足 Locker。
var (
	_ Locker = (*RedisLock)(nil)
	_ Locker = (*LocalLock)(nil)
)
