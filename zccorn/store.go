package zccorn

import (
	"context"
	"time"
)

// marker 周期幂等标记：同一任务、同一表达式、同一周期只认领一次。
//
// zclock 只提供锁（RedisLock / LocalLock），没有"不存在才写入"的标记能力，
// 所以这一层仍由 zccorn 自己实现，两种后端见 redisMarker / localMarker。
// 两种后端由 New / NewLocal 固定装配、对外没有注入点，因此不导出。
//
// 契约：
//   - claim 必须是原子的"不存在才写入"：多个 goroutine、多个实例并发认领同一个 key 时
//     恰好一个返回 true；
//   - 写入的 key 带 ttl，ttl 到期后必须失效；没有后台过期机制的存储要自己清理，
//     否则 key 无限增长；
//   - owner 原样写进标记的值，只用于排查"这个周期被谁认领了"
type marker interface {
	// claim 认领本周期。返回 (true, nil)：本实例认领成功，可以执行；
	// 返回 (false, nil)：本周期已被认领（调用方静默跳过）；
	// 返回 err 非 nil：写入失败（调用方按故障告警，ctx 已取消时除外）
	claim(ctx context.Context, key, owner string, ttl time.Duration) (bool, error)
}
