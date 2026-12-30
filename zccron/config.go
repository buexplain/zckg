package zccron

import (
	"errors"
	"fmt"
	"time"

	"github.com/buexplain/zckg/zclock"
)

// config 调度器的运行参数。默认值见 New，可经 Option 覆盖
type config struct {
	// newLock 为一次触发构造任务锁：锁对象持有本次持锁状态，不能跨触发复用。
	// 两种后端都由 zclock 提供（New 用 RedisLock、NewLocal 用 LocalLock），marker 是
	// 周期幂等标记的存储，仍由 zccron 自己实现。
	//
	// zccron 对锁的调用约定（zclock 两个实现都满足）：
	//  1. 每次触发由 newLock 构造一个全新的实例，实例只服务这一次触发，不跨触发复用；
	//  2. 先 AcquireWithError(ctx, 0)，且只调一次。返回 (true, nil) 之外的结果
	//     （没抢到、err 非 nil）之后只允许调用 PTTL，不会再调用 Context / Release；
	//  3. AcquireWithError 成功后先 Context 派生任务 ctx，任务结束时调用一次 Release——
	//     此时任务 ctx 可能已被取消，Release 用调用方另给的 ctx 完成释放；
	//  4. 同一实例的取锁 / Context / Release 不并发调用（cron 会为同一任务的不同表达式
	//     各起 goroutine，但一次触发内部是串行的）；PTTL 只读 key，任何时候都可调用。
	//
	// 三种取锁结果必须严格区分：把"没抢到"报成错误会在多实例稳态下刷告警，
	// 把"取锁失败"报成没抢到会让 Redis 挂掉时的集体停摆静默。zclock 对"锁在别人手里"
	// 与"调用方 ctx 已取消"一律返回 (false, nil)，只有 Redis 故障才返回 error
	newLock func(lockKey string, ttl time.Duration) zclock.Locker
	// marker 周期幂等标记的存储（接口契约见 store.go）：回答"这个周期跑过了吗"，
	// 与 newLock 回答的"现在有人在跑吗"分工，两道闸门缺一不可——
	// 毫秒级任务持锁只有毫秒级，另一台机器晚几毫秒触发就能在锁释放后接着跑。
	// 由 New / NewLocal 固定装配（redisMarker 用 SETNX + TTL，localMarker 用进程级 map），
	// 对外没有注入点。key 由 keyPrefix 派生：<keyPrefix>:cjLock:<jobName>:ran:<归一调度>:<桶号Unix>，
	// 归一调度由解析结果算出、写法不同但触发点相同的表达式取同一个值（见 scheduleKey）；
	// 桶号取 (now-width, now] 内最后一个 tick 的计划时刻、TTL 取 2 倍桶宽（见 job.markerKey）。
	// 认领发生在抢到锁之后（先锁后标记）：标记一旦写入就代表本周期已认领，
	// 放在锁之前会让"抢不到锁"的触发白白吞掉本该由别的实例执行的那个周期
	marker marker

	// allowEvery 是否允许 @every（ConstantDelaySchedule）这类"从注册时刻起算"的表达式。
	// 它的触发点随各实例的注册时刻错开，周期标记的桶号无法跨实例对齐（见 job.markerKey），
	// 多实例下同一周期会被各执行一次，与"同周期只执行一次"的承诺冲突。
	// New（多实例）置 false：在 newJob 里拒绝，把错误配置挡在注册期而不是静默双跑；
	// NewLocal（单进程）置 true：只有一个实例，每周期天然只执行一次。
	allowEvery bool

	// keyPrefix 派生任务锁 key 与周期标记 key 的前缀，调用方一般传应用名：
	// 锁 key = <keyPrefix>:cjLock:<jobName>，标记 key 在其后再带 :ran:<归一调度>:<桶号Unix>。
	// 改名等于换了一把锁：滚动发布期间新旧实例互不互斥、同一任务会被两个实例同时执行。
	// NewLocal 下它同时决定进程内的共享范围：同进程内 keyPrefix 相同的调度器互斥、
	// 周期标记也共享，不同 keyPrefix 互不相干。
	// 构造期校验：为空时构造失败并返回 error（缺失会让不同应用抢同一把锁）
	keyPrefix string
	// owner 写进周期标记的值，只用于排查"这个周期被谁认领了"（在 redis-cli 里看），
	// 不参与互斥与幂等判定，改它不影响任何行为。默认 <keyPrefix>/<pid>，可经 WithOwner 覆盖；
	// NewLocal 的进程内标记不保留它（进程内无处可查）。
	// 构造期校验：为空时构造失败并返回 error
	owner string

	// lockTTLMin 任务锁 TTL 的下限（默认 30s）。
	// 任务锁 TTL 不是任务最长运行时长（持锁期间看门狗每 TTL/3 续期），它同时决定两件相反的事：
	// 崩溃后的停摆窗口（TTL 越小越短）与 Redis 抖动的容忍度（连续 renewMaxFailures 次续期
	// 失败即判失锁并中止任务，能扛住的中断约为 TTL/3）。
	// 取 30s 是因为单次续期超时为 min(5s, TTL/6)：TTL 再小，能等的时间就被压到 5s 以下，
	// Redis 稍慢一点就被记成续期失败。
	// 构造期校验：必须 > 0 且 ≥ zclock.MinTTL。低于 zclock 下限时它会在第一次触发才 panic，
	// 被 cron 的 Recover 接住后表现为"任务静默不跑"，不如启动期直接拒绝
	lockTTLMin time.Duration
	// lockTTLMax 任务锁 TTL 的上限（默认 10min，约 3 分钟的中断容忍）。
	// Redis 中断更久时锁本身已不可信，应当中止任务；再大只会让持锁者崩溃后的停摆窗口更久，
	// "持锁者已死"的告警也要等到 PTTL 跌破 TTL/stuckDivisor 才会出现。
	// 构造期校验：必须 ≥ lockTTLMin
	lockTTLMax time.Duration
	// lockTTLDivisor 任务锁 TTL 的周期除数：TTL = clamp(周期/除数, lockTTLMin, lockTTLMax)。
	// 周期取相邻两次触发的最短间隔（见 config.lockPeriod：从固定 UTC 参考时刻向前后各扫 8 天，
	// 与各实例的启动时刻、主机本地时区无关，保证所有实例、每次重启算出同一个 TTL）。
	// 默认 6：TTL 不超过周期的 1/6，持锁进程崩溃最多吞掉一次触发、概率不超过 1/6。
	// 同一任务挂多条表达式时取各条推导值的最小值（见 Scheduler.realignLocked）。
	// 构造期校验：必须 > 0
	lockTTLDivisor int
	// stuckDivisor 判定"持锁进程可能已停止续期"的阈值：lockPTTL < lockTTL/该除数（默认 3）。
	// 只在"未抢到锁"时采样 PTTL（见 job.escalatesToAlarm）：周期认领分支里的锁是自己刚抢到的，
	// 查出来只是自锁的剩余时间。正常持锁的 PTTL 落在 [2/3·TTL, TTL]，跌破阈值才算真滞留。
	// 按"健康 → 濒死"的上升沿告警一次，恢复或换手后可再次告警；拿不到 PTTL 不算证据。
	// 构造期校验：必须 > 0
	stuckDivisor int
	// stopTimeout Stop 等待在跑任务退出的预算（默认 10s）。
	// 任务卡在不感知 ctx 的调用上时不能拖死调用方：超时即放弃等待并打一条 Error，
	// 被放弃的任务锁由 TTL 过期自然释放。
	// 构造期校验：必须 > 0
	stopTimeout time.Duration
	// gateTimeout 闸门阶段（取锁、认领周期标记、采样 PTTL）的 ctx 预算（默认 10s）。
	// 触发 ctx 是 context.Background()，没有它这些 Redis 调用只能靠客户端自身的超时。
	// 预算到期即放弃本次触发：不执行任务体，按 Redis 故障告警一次（见 job.gateAborted），
	// 不打跳过日志；到期发生在取锁阶段时周期标记还没写，别的实例仍可执行本周期。
	// 预算能立刻掐断的只有取锁（zclock 自己按 ctx 掐表）；周期标记与 PTTL 直接走客户端，
	// 在途调用要等客户端自己的超时才返回，返回后按预算到期分类——分类不受影响，只是返回得晚。
	// 任务体不受它约束——已认领周期的触发一律跑完，只有失锁才中止。
	// 构造期校验：必须 > 0
	gateTimeout time.Duration
}

// Option 覆盖调度器的默认参数
type Option func(*config)

// 默认参数。取值理由见 config.lockTTL 与 job.escalatesToAlarm
const (
	defaultLockTTLMin     = 30 * time.Second
	defaultLockTTLMax     = 10 * time.Minute
	defaultLockTTLDivisor = 6
	// defaultStuckDivisor 判定"持锁者已停止续期"的 PTTL 阈值 = lockTTL / 该除数
	defaultStuckDivisor = 3
	// defaultStopTimeout 优雅关闭时等待在跑任务退出的预算
	defaultStopTimeout = 10 * time.Second
	// defaultGateTimeout 闸门阶段（取锁、认领周期标记、采样 PTTL）的 ctx 预算
	defaultGateTimeout = 10 * time.Second
)

// WithOwner 指定写进周期幂等标记的值，默认 "<keyPrefix>/<pid>"。
// 该值只用于在 redis-cli 里看出"这个周期被谁认领了"；单机内存后端不保留它
func WithOwner(owner string) Option {
	return func(c *config) { c.owner = owner }
}

// WithLockTTL 覆盖任务锁 TTL 的推导口径：clamp(周期/divisor, min, max)
func WithLockTTL(min, max time.Duration, divisor int) Option {
	return func(c *config) {
		c.lockTTLMin, c.lockTTLMax, c.lockTTLDivisor = min, max, divisor
	}
}

// WithStuckPTTLDivisor 覆盖"持锁者已停止续期"的判据：lockPTTL < lockTTL / divisor
func WithStuckPTTLDivisor(divisor int) Option {
	return func(c *config) { c.stuckDivisor = divisor }
}

// WithStopTimeout 覆盖优雅关闭时等待在跑任务退出的预算
func WithStopTimeout(timeout time.Duration) Option {
	return func(c *config) { c.stopTimeout = timeout }
}

// WithGateTimeout 覆盖闸门阶段（取锁、认领周期标记、采样 PTTL）的 ctx 预算
func WithGateTimeout(timeout time.Duration) Option {
	return func(c *config) { c.gateTimeout = timeout }
}

// validate 参数非法时返回 error，由 New / NewLocal 原样交给调用方：
// 这些值直接决定"哪些实例互斥""什么算持锁者已死"，静默兜底会让错误的口径一路带到生产
func (c config) validate() error {
	switch {
	case c.owner == "":
		return errors.New("zccron: owner 为空：周期标记需要它才能在 redis-cli 里看出被谁认领")
	case c.lockTTLMin <= 0 || c.lockTTLMax < c.lockTTLMin:
		return fmt.Errorf("zccron: 任务锁 TTL 区间非法 min=%v max=%v", c.lockTTLMin, c.lockTTLMax)
	case c.lockTTLMin < zclock.MinTTL:
		// 锁对象每次触发才构造，zclock 的 TTL 下限 panic 会推迟到第一次触发，
		// 被 cron 的 Recover 接住后表现为"任务静默不跑"，不如构造期直接拒绝
		return fmt.Errorf("zccron: 任务锁 TTL 下限 %v 低于 zclock 的 MinTTL %v", c.lockTTLMin, zclock.MinTTL)
	case c.lockTTLDivisor <= 0:
		return fmt.Errorf("zccron: 任务锁 TTL 的周期除数非法 divisor=%d", c.lockTTLDivisor)
	case c.stuckDivisor <= 0:
		return fmt.Errorf("zccron: 持锁者已停止续期的 PTTL 除数非法 divisor=%d", c.stuckDivisor)
	case c.stopTimeout <= 0:
		return fmt.Errorf("zccron: 停机等待预算非法 timeout=%v", c.stopTimeout)
	case c.gateTimeout <= 0:
		return fmt.Errorf("zccron: 闸门阶段预算非法 timeout=%v", c.gateTimeout)
	}
	return nil
}
