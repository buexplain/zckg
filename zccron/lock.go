package zccron

import (
	"context"
	"time"

	"github.com/buexplain/zckg/zclock"
)

// 本文件是任务锁的运行时约定：失锁哨兵、释放预算与 PTTL 采样。
// 锁 TTL 怎么推导、怎么在同名任务间共享见 ttl.go。

// ErrLockLost 持锁者已失去独占保证：任务 ctx 被取消时 context.Cause 返回它。
// 两种后端都沿用 zclock 的哨兵（看门狗判失锁，或持锁超过 zclock 的最长时限）
var ErrLockLost = zclock.ErrLockLost

// lockReleaseTimeout 释放任务锁的 ctx 预算。
//
// zclock 的 Release 内部是两段串行开销：先等看门狗退出（最多 zclock 的等待上限），
// 再发一次删除（进程内实现是删租约）。预算给得比两段之和少，最坏情况下的删除一定超时，
// 锁只能等 TTL 自然过期——那正是"跑完立刻释放"想要避免的结果。下限为什么是那个值
// 只有 zclock 知道，所以取 zclock 导出的常量而不是在这里写死。
// 包成变量只为了让用例能钉住这层耦合（生产路径不修改它）
var lockReleaseTimeout = zclock.ReleaseTimeout

// sampleLockPTTL 读任务锁的剩余 TTL。查不到（锁刚被释放、查询失败、值不为正）
// 时返回 sampled=false：没有证据，既不算滞留也不算恢复
func (j job) sampleLockPTTL(ctx context.Context) (time.Duration, bool) {
	read := j.pttl
	if read == nil {
		read = func(ctx context.Context) (time.Duration, error) {
			// PTTL 不要求持锁，另造一个锁对象只用来读 key 是允许的
			return j.s.cfg.newLock(j.lockKey, j.lockTTL).PTTL(ctx)
		}
	}
	pttl, err := read(ctx)
	if err != nil || pttl <= 0 {
		return 0, false
	}
	return pttl, true
}
