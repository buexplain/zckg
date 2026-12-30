package zccron

import (
	"fmt"
	"time"

	"github.com/robfig/cron/v3"
)

// 周期桶的取值口径，见 cronPeriod
const (
	// cronPeriodFallback 表达式没有可计算的触发点（如 2 月 31 日）时的桶宽。
	// 这类表达式在生产里一次都不会跑，桶宽只影响"手工触发时两台的去重范围"，
	// 取 1 分钟而不是 1 秒：秒级桶会让两台机器的触发恰好跨秒时不去重
	cronPeriodFallback = time.Minute
	// cronPeriodMin / cronPeriodMax 桶宽上下限：cron 最小粒度是 1 秒；
	// 上限 24 小时是为了不让年度任务的标记 key 留到明年——同一天内的触发
	// 归到同一个桶已足够覆盖实例间的执行延迟（时钟偏斜由"桶号取 tick"消除）
	cronPeriodMin = time.Second
	cronPeriodMax = 24 * time.Hour
	// cronPeriodProbes 取未来几个触发点来估周期。用间隔的最小值：桶宽一旦
	// 超过真实间隔，相邻两次触发就会挤进同一个桶，后一次被误判成重复
	cronPeriodProbes = 3
)

// cronPeriod 返回该表达式的一个调度周期，用作周期桶的宽度。
//
// 严格说它返回的是"桶宽"而不是周期：取未来 3 个触发点间隔的最小值，再 clamp 到
// [1s, 24h]，因此周/月/年任务得到 24h 而非真实周期。桶比周期窄是安全的——相邻两次
// 触发必然跨桶；代价只是标记 key 更早过期
func cronPeriod(sched cron.Schedule, now time.Time) time.Duration {
	prev := sched.Next(now)
	if prev.IsZero() {
		return cronPeriodFallback
	}
	shortest := time.Duration(0)
	for range cronPeriodProbes {
		next := sched.Next(prev)
		if next.IsZero() {
			break
		}
		if gap := next.Sub(prev); shortest == 0 || gap < shortest {
			shortest = gap
		}
		prev = next
	}
	switch {
	case shortest <= 0:
		return cronPeriodFallback
	case shortest < cronPeriodMin:
		return cronPeriodMin
	case shortest > cronPeriodMax:
		return cronPeriodMax
	}
	return shortest
}

// periodMarkerKey 周期幂等标记的 key：与任务锁同前缀（lockKey），再带调度标识与桶号。
//
// 调度标识必须参与 key：同一任务的多条表达式是各自独立的调度，若只按任务去重，
// 09:30 那条执行完就会把 10:00 那条挡掉。它取归一后的 schedKey 而不是表达式原文，
// 多实例各用一种写法注册同一调度时仍落到同一个标记上（见 scheduleKey）
func periodMarkerKey(lockKey, schedKey string, bucket int64) string {
	return fmt.Sprintf("%s:ran:%s:%d", lockKey, schedKey, bucket)
}

// markerKey 本次触发所属周期的标记 key 与租约时长。
//
// 桶号取 lastTick(now, width)——"(now-width, now] 内最后一个 tick" 的计划时刻，
// 而不是执行时刻墙钟截断：cron 表达式的 tick 按绝对时间对齐，两台机器完全相同，因此与
// 执行延迟、时钟偏斜都无关（@every 从注册时刻起算、做不到这点，New 已拒绝它）。
// 用执行时刻截断在常规场景也成立，但延迟一旦跨过桶终点就会分到相邻桶——截断对齐的是
// Unix epoch，UTC+8 下 24h 桶的终点在本地 08:00，于是 07:59 的任务晚 61 秒执行就落到下一桶。
// 延迟超过一个完整桶宽时，窗口里的最后一个 tick 已是下一个周期，桶号随之归属到该 tick，
// 避免把下一次执行误判成重复（见 period_test.go 的 TestBucketSurvivesExecutionDelay）。
//
// 兜底：算不出 tick（永不触发的表达式，或窗口内没有 tick）时退回按墙钟截断，
// 同一桶内的两台仍去重（永不触发的表达式桶宽退化为 1 分钟）。
// TTL 取两倍桶宽：够覆盖同一周期的实例晚到，key 里带桶号，跨桶本来也不冲突
func (j job) markerKey(now time.Time) (string, time.Duration) {
	width := cronPeriod(j.sched, now)
	bucket := now.Truncate(width)
	if tick := j.lastTick(now, width); !tick.IsZero() {
		bucket = tick
	}
	return periodMarkerKey(j.lockKey, j.schedKey, bucket.Unix()), 2 * width
}

// lastTick 返回 (now-width, now] 内最后一个触发点，没有则返回零值。
//
// 窗口内未必只有一个 tick：桶宽取的是"未来"间隔的最小值，当前 tick 之前的间隔可以更小
// （`0 0 0,1,6,12,18 * * *` 在 01:00 时桶宽 6h，窗口里有 00:00 和 01:00）。取最早的那个就是
// 上一次执行的 tick，本次会被上次的标记当成"本周期已执行"挡掉；取最后一个
// 才是本次触发的计划时刻。步数不超过 width/1s（上限 cronPeriodMax/cronPeriodMin），
// 规则表达式只有一步
func (j job) lastTick(now time.Time, width time.Duration) time.Time {
	var last time.Time
	for tick := j.sched.Next(now.Add(-width)); !tick.IsZero() && !tick.After(now); tick = j.sched.Next(tick) {
		last = tick
	}
	return last
}
