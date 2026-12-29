package zccorn

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/robfig/cron/v3"
)

// job 一条已注册的定时任务在运行期需要的全部上下文。
// 在 newJob 里一次性构造好，执行期间不再读调度器的可变状态
type job struct {
	s          *Scheduler
	name       string
	expression string
	fn         func(ctx context.Context) error
	sched      cron.Schedule
	// schedKey 归一后的调度标识（见 scheduleKey）：周期幂等标记按它隔离，
	// 写法不同但触发点相同的表达式落得到同一个标记上
	schedKey string

	lockKey string
	// lockTTL 按本条表达式推导出的锁 TTL（未对齐）。经调度器注册的任务实际用
	// cell 里的对齐值；直接用本字段构造的任务（用例）没有 cell，用自己的推导值
	lockTTL time.Duration
	// fixedTTL 调用方钉死的锁 TTL（Job.LockTTL），为 0 表示不钉死。它优先于推导值：
	// 同名任务下只要有一条钉死，整名都用它（见 Scheduler.realignLocked）
	fixedTTL time.Duration
	// cell 同名任务共享的锁 TTL；为空表示不经调度器注册
	cell *lockTTLCell
	// owner 写进周期标记的值，用于在 redis-cli 里看出"这个周期被谁认领了"
	owner string

	// pttl 是外部依赖的注入点，运行期为空：为空时从任务锁的后端读剩余 TTL
	// （Redis 或进程内租约表）。用例给它赋值即可在"读到多少 PTTL"上断言，
	// 不必为了覆盖分支去连真 Redis
	pttl func(ctx context.Context) (time.Duration, error)
}

// alignedLockTTL 本次触发实际使用的锁 TTL：经调度器注册的任务取同名共享单元格
// （同名各条表达式推导值的最小值，或 Job.LockTTL 钉死的值），没有单元格的任务取自己的推导值
func (j job) alignedLockTTL() time.Duration {
	if j.cell == nil {
		return j.lockTTL
	}
	return j.cell.get()
}

// run 执行一次调度触发。两道闸门各司其职：
//
//  1. 互斥锁（zclock 租约锁，Redis 或进程内）：同一任务同一时刻最多一个实例在执行。
//     持锁时长就是业务实际耗时，跑完立刻释放；
//  2. 周期幂等标记：同一任务、同一表达式、同一周期只执行一次。
//
// 顺序是先锁后标记：标记一旦写入就代表本周期已认领，放在锁之前会让"抢不到锁"
// 的触发白白消耗掉本周期，把本该由别的实例执行的 tick 吞掉
//
// 停止语义分两段：闸门阶段（取锁、认领周期、采样 PTTL）用可取消、带预算的 ctx，
// 调度停止时"还没开始的调度"放弃本次触发；一旦认领到本周期，任务体用与闸门解耦的 ctx
// 跑到结束——zccorn 不主动打断在跑的任务，只有看门狗判失锁才中止它
func (j job) run(ctx context.Context, now time.Time) {
	// 触发还没开始就被取消（调用方取消，或调度已停止）：直接放弃。
	// 不打日志、不动 Redis 故障态——它既不是"没抢到锁"，也不是 Redis 故障
	if ctx.Err() != nil || j.s.stopCtx.Err() != nil {
		return
	}
	// 本次触发定格此刻的锁 TTL：运行期间同名任务被动态增删会改写共享单元格，
	// 已开始的触发不能跟着变（锁对象按本次触发构造，判据要自洽）
	j.lockTTL = j.alignedLockTTL()

	// 闸门阶段的 ctx：跟着调用方 ctx 取消，另加两道保险——调度停止信号与 gateTimeout 预算。
	// 取锁（zclock 按 ctx 掐表）在它们触发时立刻返回；周期标记与 PTTL 直接走客户端，
	// 在途调用要等客户端自己的超时才返回，返回后据此判为放弃（见 config.gateTimeout）
	gateCtx, cancelGate := context.WithTimeout(ctx, j.s.cfg.gateTimeout)
	stopWatch := context.AfterFunc(j.s.stopCtx, cancelGate)
	defer func() {
		stopWatch()
		cancelGate()
	}()

	lock := j.s.cfg.newLock(j.lockKey, j.lockTTL)
	// "锁被他人持有"（正常单飞）与"取锁失败"（Redis 故障）在 AcquireWithError 眼里都是
	// false，必须分开处理：前者静默跳过，后者要告警，否则 Redis 挂掉时所有
	// 定时任务集体停摆，日志上却只看到一堆"未抢到锁"。
	// blocking 传 0：只试一次，不等锁——等下去会占住 cron 的触发 goroutine
	acquired, lockErr := lock.AcquireWithError(gateCtx, 0)
	if lockErr != nil {
		if j.gateAborted(gateCtx, ctx, stageLock, j.lockKey) {
			return
		}
		j.logRedisFailure(stageLock, j.lockKey, lockErr)
		return
	}
	if !acquired {
		// zclock 对"ctx 已取消"与"锁在别人手里"都返回 (false, nil)：
		// 不区分就会把停止误报成"未抢到锁"，还会误清 Redis 故障态
		if j.gateAborted(gateCtx, ctx, stageLock, j.lockKey) {
			return
		}
		// 锁在别人手里同样说明 Redis 是通的：清掉故障态
		j.clearRedisFailure()
		j.logCronSkip(gateCtx, skipLockBusy)
		return
	}
	// 抢到锁说明本机已接管：跳过状态不用清——首次 Info 是进程级的只记一次，
	// 告警的"濒死"标志会在下一次采样时按真实 PTTL 自行归零
	//
	// 释放锁用独立超时 context：任务 ctx 可能已被看门狗取消（失锁或超过 maxHold），
	// 直接复用会导致释放失败，锁要等 TTL 过期才自然释放。
	// 预算取 lockReleaseTimeout（= zclock.ReleaseTimeout）：写死更小的值会短于
	// "等看门狗退出"的上限，最坏情况下删除永远没机会发出
	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.Background(), lockReleaseTimeout)
		defer cancel()
		if !lock.Release(releaseCtx) {
			// 未获确认时 zclock 保留 token，可换新的 ctx 重试；zccorn 不重试，
			// 但必须留痕：否则"锁没释放成功、任务却已停止"在日志上完全看不出
			slog.Default().Warn("释放任务锁未获确认，锁将在 TTL 到期后自然释放",
				"zckg", "zccorn",
				"jobName", j.name, "lockKey", j.lockKey, "lockTTL", j.lockTTL.Truncate(time.Second).String())
		}
	}()

	key, ttl := j.markerKey(now)
	claimed, claimErr := j.s.cfg.marker.claim(gateCtx, key, j.owner, ttl)
	if claimErr != nil {
		// 闸门被取消不算 Redis 故障（与取锁的判断同口径）；锁由上面的 defer 释放。
		// 标记通常没写成，别的实例仍可执行；即便 SETNX 已落盘只是回包超时，也只是吞掉
		// 本周期（至多一次），不会双跑
		if j.gateAborted(gateCtx, ctx, stageMarker, key) {
			return
		}
		j.logRedisFailure(stageMarker, key, claimErr)
		return
	}
	if !claimed {
		// 与取锁、claimErr 两处闸门分支同口径：claim 回包瞬间调度停止/调用方取消/
		// 预算到期时静默放弃或按故障告警，不打跳过日志、不误清 Redis 故障态
		if j.gateAborted(gateCtx, ctx, stageMarker, key) {
			return
		}
		j.clearRedisFailure()
		// 抢到锁但标记已被写过：本周期没跑，与"未抢到锁"共用同一套跳过日志，
		// 但状态各自一份（短任务加多实例时这条同样会高频出现）
		j.logCronSkip(gateCtx, skipPeriodClaimed, "periodKey", key)
		return
	}
	// 取锁与写标记都成功，才算 Redis 链路完全恢复：两个入口共用一份故障态，
	// 避免"故障 → 恢复"在两条路径上各记一遍
	j.clearRedisFailure()
	// 抢到锁且认领到本周期，才算真的执行了一次。跳过状态同样不动

	// 已认领本周期：任务体必须跑完。任务 ctx 与闸门 ctx 解耦——调度停止、闸门预算到期、
	// 调用方取消都不打断它，只有看门狗确认失去任务锁（或持锁超过最长时限）才中止。
	// 任务体是否尊重 ctx 是任务自己的事，zccorn 只保证不主动打断
	stopWatch()
	taskCtx, cancelTask := lock.Context(context.WithoutCancel(gateCtx))
	defer cancelTask()
	j.execute(taskCtx)
	if errors.Is(context.Cause(taskCtx), ErrLockLost) {
		// 看门狗已经打过一条 Error（含 key），这里补上任务名：
		// 从告警上看得出"哪个任务被中止了"，而不是只知道"某个锁丢了"。
		// 两种成因共用这一个信号：锁确实丢了，或持锁超过最长时限
		slog.Default().Error("定时任务已不再保证独占任务锁（锁丢失或持锁超限），本次执行被中止",
			"zckg", "zccorn",
			"jobName", j.name, "lockKey", j.lockKey)
	}
}

// gateAborted 闸门阶段是否被取消；被取消时本次触发到此为止（任务体还没开始）。
//
// 取消分两类，处置不同：
//   - 调度停止、调用方取消：预期内的"未开始的调度直接停止"，静默返回——
//     它既不是"没抢到锁"，也不是 Redis 故障，打跳过日志会误导，误清故障态会打虚假恢复；
//   - 闸门预算到期：Redis 卡死才等得到期，按故障告警一次（走 failureTable 去重），
//     否则慢 Redis 会静默吞掉触发
func (j job) gateAborted(gateCtx, parent context.Context, stage, key string) bool {
	// 停止信号经 context.AfterFunc 异步取消 gateCtx，回包瞬间可能还没执行到
	// cancelGate；直接查 stopCtx / parent，避免停止/取消被误判成正常跳过或故障
	if gateCtx.Err() == nil && parent.Err() == nil && j.s.stopCtx.Err() == nil {
		return false
	}
	if parent.Err() == nil && j.s.stopCtx.Err() == nil {
		j.logRedisFailure(stage, key, gateCtx.Err())
	}
	return true
}

// execute 执行任务体并记录失败。
//
// 失去锁导致的中止由 run 记一条带任务名的 Error，这里不再重复记一条
// "执行失败: context canceled"
func (j job) execute(ctx context.Context) {
	err := j.fn(ctx)
	if err != nil && !errors.Is(context.Cause(ctx), ErrLockLost) {
		slog.Default().Error("定时任务执行失败",
			"zckg", "zccorn",
			"jobName", j.name, "error", err.Error())
	}
}
