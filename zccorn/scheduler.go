package zccorn

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/robfig/cron/v3"
)

// 本文件负责调度器自身的类型与生命周期：任务声明、状态机、开始触发与停止。
// 任务怎么注册见 register.go，构造与后端装配见 new.go。

// Job 一条定时任务。
type Job struct {
	// Name 任务名：派生任务锁 key 与日志字段。同一任务名下的所有表达式共抢一把锁
	Name string
	// ID 自定义句柄，覆盖默认的 "任务名|归一 schedKey" 派生值；为空则用派生值。
	// 供调用方用自己的业务 ID 作句柄（便于管理界面按它 Unregister）。判重以 JobID 为
	// 唯一条件：与已注册条目撞车时 Register 返回 ErrDuplicateJob、一条都不注册；
	// 换一个不同的 ID 即可注册同名同调度的另一条（绕过按调度判重）
	ID JobID
	// Expression cron 表达式：6 个字段（秒起步，Seconds Minutes Hours Day Month Week）
	// 或 5 个字段（分钟起步，秒字段可选），也支持 @daily 之类的描述符。
	// @every 从注册时刻起算、各实例触发点错开，无法跨实例去重：New 拒绝它，仅 NewLocal 可用
	Expression string
	// Run 执行体。ctx 在任务锁丢失或持锁超过最长时限时被取消，本次执行随即中止
	Run func(ctx context.Context) error
	// LockTTL 钉死该任务名的任务锁 TTL；为 0 时按 clamp(周期/6, 30s, 10min) 推导，
	// 并与同一任务名下的其它条目取最小值。
	//
	// 什么时候用它：多实例部署下，同名任务在各个实例上注册的表达式集合不一致
	// （有的实例挂多条、有的只挂一条），各实例算出的锁 TTL 就不同，而它们抢的是同一把锁。
	// 互斥不受影响，但"持锁者已死"的判据（观察者拿自己的 lockTTL/除数去比对方的 PTTL）
	// 会误报或漏报，崩溃后的停摆窗口与能扛住的 Redis 中断也随"谁抢到锁"而变。
	// 给该任务名钉死一个 TTL，各个实例用同一个值，这些差异就消失了。
	//
	// 它是任务名级的：同名任务下任意一条指定即可，整名生效（不再取推导值的最小值）；
	// 同名两条指定了不同的值时 Register 返回 error、一条都不注册——锁只有一把，TTL 只能有一个。
	// 取值必须 ≥ zclock.MinTTL（300ms），低于它 zclock 会在第一次触发时才 panic。
	//
	// 钉死即放弃按周期推导的保护：崩溃后的停摆窗口与抗 Redis 抖动的容忍度（约 TTL/3）
	// 都由这个值决定，取太小会让任务在一次主从切换里就被判失锁中止。
	// 各实例仍须给同一个值——zccorn 无从校验跨实例的一致性。它不影响周期幂等标记：
	// 标记 key 里没有 TTL。
	LockTTL time.Duration
}

// Scheduler 定时调度器。Register 注册任务，StartScheduling 开始触发，
// 运行期用 Register / Unregister 增删
type Scheduler struct {
	cfg      config
	cron     *cron.Cron
	skips    skipTable
	failures failureTable

	// stopCtx 调度停止信号：StopScheduling / Stop 时取消。
	// 只掐"还没开始的调度"——卡在闸门阶段（取锁、认领周期标记、采样 PTTL）的触发据此放弃
	// （在途的周期标记 / PTTL 调用要等客户端自己的超时才返回，见 config.gateTimeout）；
	// 已经进入任务体的触发用与它解耦的 ctx，不受影响、尽力跑完
	stopCtx context.Context
	// stopCancel 取消 stopCtx，幂等
	stopCancel context.CancelFunc

	// mu 保护 state / entries / cells：Register、Unregister、
	// StartScheduling、StopScheduling、Stop 全部串行。
	//
	// 触发路径不碰这把锁：cron 为每次触发单起 goroutine，任务只读共享的 TTL 单元格，
	// 因此 Register / Unregister 不会被在跑任务卡住，Stop 等在跑任务时也不会挡住它们
	mu sync.Mutex
	// state 生命周期：idle → started → stopped 单向推进
	state int32
	// entries 已注册进 cron 的条目：句柄 → 条目
	entries map[JobID]*registeredJob
	// cells 任务名 → 该名共享的锁 TTL 单元格
	cells map[string]*lockTTLCell
}

// 调度器生命周期状态。单向推进：StartScheduling 抢 idle → started，Stop 置 stopped
const (
	stateIdle int32 = iota
	stateStarted
	stateStopped
)

func lifecycleName(state int32) string {
	switch state {
	case stateStarted:
		return "已启动"
	case stateStopped:
		return "已停止"
	default:
		return "未启动"
	}
}

// HasJobs 报告是否注册了定时任务，供启动序列判断"是否需要探测 Redis"。
// 注册是逐条的、被拒绝的注册不留痕迹，因此它就是"已注册条目数是否大于 0"：
// 空表达式与非法表达式在 Register 阶段就返回 error，进不了调度器，也就不需要任务锁
func (s *Scheduler) HasJobs() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.entries) > 0
}

// StartScheduling 开始按表达式触发已注册的任务。
//
// 注册与开始触发是分开的两步：Register 只挂条目、不触发，调用方跑一次性命令时不会把
// 定时任务一并拉起来。只能调用一次：重复调用、或停止之后调用一律返回 error，
// 不会把已停止的调度重新拉起来
//
// 不接管进程信号，也不注册任何退出处理；调用方按自己的退出编排调用
// StopScheduling（只停后续触发）与 Stop（停调度并等待在途任务）
//
// 并发：与 Register / Unregister / Stop 互斥；返回后调度器处于已启动状态，
// 此后 Register / Unregister 立即生效
func (s *Scheduler) StartScheduling() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != stateIdle {
		return fmt.Errorf("zccorn: StartScheduling 只能调用一次（当前%s）：不会重复启动，也不会恢复已停止的调度", lifecycleName(s.state))
	}
	s.state = stateStarted
	s.cron.Start()
	// jobs 是已注册的条数：注册失败的任务在 Register 阶段就返回了 error，进不到这里
	slog.Default().Info("定时任务调度已启动", "zckg", "zccorn", "jobs", len(s.entries))
	return nil
}

// StopScheduling 停止调度循环，不再触发新任务，立即返回。
//
// 在跑任务继续执行，调用方需要等待它们收尾时再调用 Stop。幂等，停止后调度不可恢复：
// 再调用 StartScheduling 返回 error，Register 也一律被拒绝。StartScheduling 之前调用
// 同样会把调度器置为已停止。
//
// 停止只掐"还没开始的调度"：cron 停触发，正卡在闸门阶段（取锁、认领周期标记、采样 PTTL）
// 的触发放弃本次触发——它们既没抢到锁也没写周期标记，放弃不影响本周期由别的实例执行。
// 取锁（zclock 按 ctx 掐表）立刻返回；周期标记与 PTTL 的在途调用要等客户端自己的超时
// 才返回，返回后按停止分类：静默、不告警（见 config.gateTimeout）。
// 已经在跑的任务不被取消：任务 ctx 只随失锁（或持锁超限）取消，与停止信号解耦。
//
// 并发：与 Register / Unregister 互斥——状态一旦置为已停止，此后的 Register 一律返回
// error，不会再有条目进到已停的调度器里
func (s *Scheduler) StopScheduling() {
	s.markStopped()
	s.cron.Stop()
	slog.Default().Info("定时调度已停止，不再触发新任务", "zckg", "zccorn")
}

// Stop 停止调度循环并等待在跑任务退出。
//
// 幂等：调度循环已停时只等在跑任务退出。等待受 stopTimeout 约束：任务卡在不感知 ctx
// 的调用上时不能拖死调用方，超时放弃的任务锁由 TTL 过期自然释放。
// Stop 之后调度不可恢复：再调用 StartScheduling 返回 error
//
// 与 StopScheduling 一样不取消在跑任务：任务体是否尊重 ctx 是任务自己的事，zccorn 只保证
// 不主动打断它；只有看门狗判失锁（或持锁超过最长时限）才中止任务
//
// 并发：状态切换与 Register / Unregister 互斥；等待在跑任务期间不持锁，
// 因此 Unregister 不会被在跑任务拖住
func (s *Scheduler) Stop() {
	s.markStopped()
	done := s.cron.Stop().Done()
	timer := time.NewTimer(s.cfg.stopTimeout)
	defer timer.Stop()
	select {
	case <-done:
		slog.Default().Info("定时任务调度已停止", "zckg", "zccorn")
	case <-timer.C:
		slog.Default().Error("等待在跑定时任务退出超时，放弃等待",
			"zckg", "zccorn",
			"timeout", s.cfg.stopTimeout)
	}
}

// markStopped 把状态置为已停止，并掐掉还没开始的调度。cron 的停止留给调用方在锁外执行：
// Stop 等在跑任务时不能挡住 Unregister
func (s *Scheduler) markStopped() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state = stateStopped
	// 闸门阶段的触发据此放弃；在跑的任务 ctx 与它解耦，不受影响
	s.stopCancel()
}
