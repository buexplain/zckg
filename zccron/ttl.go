package zccron

import (
	"sync/atomic"
	"time"

	"github.com/robfig/cron/v3"
)

// 本文件负责任务锁 TTL：按表达式周期推导，以及同名任务间的共享与对齐。
// 取锁、释放与 PTTL 采样的运行时约定见 lock.go。

// lockTTLCell 同一任务名共享的任务锁 TTL。
//
// 任务锁是任务级的，TTL 却按各条表达式自己的周期推导：同名任务的所有条目必须用同一个
// TTL（否则持锁者与观察者的"已死"判据不一致，会误报或漏报；短 TTL 的锁还会把同任务
// 长周期那条一起挡久）。增删条目时都按"同名条目推导值的最小值"重写这个
// 单元格（见 Scheduler.realignLocked）；调用方用 Job.LockTTL 钉死时整名改用钉死的值。
//
// 用原子值而不是每次触发去读调度器：触发路径不与注册/移除抢锁，任务体也不会在运行中途
// 换 TTL——已开始的触发在 run 入口把 TTL 定格成本次触发的快照
type lockTTLCell struct{ ns atomic.Int64 }

func newLockTTLCell(ttl time.Duration) *lockTTLCell {
	cell := &lockTTLCell{}
	cell.set(ttl)
	return cell
}

func (c *lockTTLCell) get() time.Duration    { return time.Duration(c.ns.Load()) }
func (c *lockTTLCell) set(ttl time.Duration) { c.ns.Store(int64(ttl)) }

// cronLockPeriodWindow 推导锁 TTL 的周期时从参考时刻向前后各扫多长：
// 8 天盖住一整周，按星期限定的表达式，每种"相邻两天"的组合都能扫到
const cronLockPeriodWindow = 8 * 24 * time.Hour

// cronLockTTLReference 推导锁 TTL 时扫描触发点的参考时刻：用固定 UTC 时刻而不是启动时刻，
// 同一表达式在所有实例、每次重启都扫同一段时间，算出同一个 TTL（不随主机本地时区漂移）。
// 选在 1 月，远离各地夏令时切换
var cronLockTTLReference = time.Date(2001, time.January, 1, 0, 0, 0, 0, time.UTC)

// lockTTL 任务锁的 TTL：clamp(周期/lockTTLDivisor, lockTTLMin, lockTTLMax)，
// 周期取相邻两次触发的最短间隔（lockPeriod，从固定参考时刻起扫，与启动时刻无关）。
// 默认口径即 clamp(周期/6, 30s, 10min)：周期 ≤3min 取 30s、3min~1h 取周期的 1/6、
// 小时级及以上取 10min。
//
// 锁 TTL 不是任务最长运行时间（持锁期间看门狗每 TTL/3 续期），它同时决定两件相反的事：
//   - 崩溃后的停摆窗口：持锁进程死后锁还要被霸占 TTL，期间到点的触发都被跳过。
//     TTL 不超过周期的 1/6，崩溃最多吞掉一次触发、且概率不超过 1/6；
//   - Redis 抖动的容忍度：连续 renewMaxFailures=2 次续期失败即判失锁、中止任务，
//     能扛住的中断约为 TTL/3。小时级任务跑上几小时，60s 的锁扛不住一次主从切换。
//
// 按周期比例取值，让短周期任务停摆短、长周期任务容忍度高。下限 30s：
// 单次续期超时取 min(5s, TTL/6)（zclock），判定失锁总在 5TTL/6 之前、早于锁过期；
// TTL 再小，单次续期能等的时间就被压到 5s 以下，Redis 稍慢一点就被记成失败。
// 上限 10min（约 3 分钟的中断容忍）：Redis 中断更久时锁本身已不可信，应当中止任务，
// 再大只会让崩溃后等得更久，"持锁者已死"的告警也要等到 PTTL 跌破 TTL/3 才会出现
func (c config) lockTTL(sched cron.Schedule) time.Duration {
	ttl := c.lockPeriod(sched, cronLockTTLReference) / time.Duration(c.lockTTLDivisor)
	switch {
	case ttl < c.lockTTLMin:
		return c.lockTTLMin
	case ttl > c.lockTTLMax:
		return c.lockTTLMax
	}
	return ttl
}

// lockPeriod 锁 TTL 用的调度周期：from 前后各一个 cronLockPeriodWindow 窗口内，
// 相邻两次触发的最短间隔。
//
// 不复用 cronPeriod：那是周期桶的宽度，从"现在"往后只看 3 个间隔，起点不同结果就不同——
// `0 */11 * * * *` 在 :22 前后启动分别得到 11min 与 5min。桶宽随时刻变化无妨（每次触发
// 现算），锁 TTL 却要求所有实例一致：TTL 50s 的健康持锁者续期前的 PTTL 低到 33.3s，
// 已经低于 TTL 110s 的观察者的阈值 36.7s，会被判为已死并告警。
// 从参考时刻前一个窗口起扫、跨度取两个窗口，才能把落在参考时刻附近的触发簇（如每月 1 号
// 00:00 与 00:00:01）完整覆盖——若从 from 之后第一个 tick 起扫，from 恰好落在簇中间时会
// 漏掉簇内更短的间隔，TTL 随 from 漂移。lockTTL 再把 from 固定成 UTC 参考时刻，连窗口盖不住
// 的极端表达式也不随启动时刻或主机本地时区变化。
//
// 最短间隔不超过 lockTTLMin×除数时 TTL 已取到下限，不必再扫（秒级表达式只走一步）。
// 没有触发点时退化为 cronPeriodFallback，与周期桶同口径
func (c config) lockPeriod(sched cron.Schedule, from time.Time) time.Duration {
	// 减 1ns 把恰好落在窗口起点的 tick 也纳入枚举（Next 是严格大于）
	first := sched.Next(from.Add(-cronLockPeriodWindow - time.Nanosecond))
	if first.IsZero() {
		return cronPeriodFallback
	}
	floor := c.lockTTLMin * time.Duration(c.lockTTLDivisor)
	var shortest time.Duration
	span := 2 * cronLockPeriodWindow
	for prev := first; prev.Sub(first) < span; {
		next := sched.Next(prev)
		if next.IsZero() {
			break
		}
		if gap := next.Sub(prev); shortest == 0 || gap < shortest {
			shortest = gap
		}
		if shortest <= floor {
			break
		}
		prev = next
	}
	if shortest <= 0 {
		return cronPeriodFallback
	}
	return shortest
}
