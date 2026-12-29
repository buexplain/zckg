package zccorn

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// skipReason 一次触发"本周期没有执行"的成因。两种成因的出现规律完全不同：
//   - lock_busy：锁在别的实例手里。多实例单飞下每周期都会出现，是稳态；
//   - period_claimed：抢到了锁，但本周期的标记已被写过。短任务加多实例、
//     或某台的时钟被校正时高频出现。
//
// 两种成因各存一份状态：共用会让其中一份的"首次已说过"把另一份的首次吞掉，
// 两者交替出现时日志上只能看到其中一种
type skipReason string

const (
	skipLockBusy      skipReason = "lock_busy"
	skipPeriodClaimed skipReason = "period_claimed"
)

// skipDescriptor 每种成因的日志文案。抽成表是为了让"新增一种成因却漏写文案"
// 在用例里直接变红，而不是运行时打出一句空话
//
// 每个任务每个成因两类日志：首次一条 Info、拿到"续期已断"证据时一条 Error
// （同一段异常只报一次，恢复后再次发生才重新告警）。
// alarm 为 nil 表示该成因永远不会告警（见 job.escalatesToAlarm）
type skipDescriptor struct {
	// info 首次进入该状态时的文案
	info string
	// alarm 拿到"持锁者已停止续期"的证据时的文案，按 Error 输出（进告警通道）。
	// 按实际阈值除数生成：判据是 lockPTTL < lockTTL/除数，除数可经 WithStuckPTTLDivisor
	// 覆盖，写死 1/3 会让除数被改后文案与真实判据不符。为 nil 表示该成因永远不会告警
	alarm func(divisor int) string
	// hint 告警里附带的排查提示，只对会告警的成因有意义；同样按实际除数生成
	hint func(divisor int) string
	// withLockPTTL 只有"锁在别人手里"时 PTTL 才是有效线索：
	// 周期认领分支里锁是自己刚抢到的，查出来只是自锁的剩余时间
	withLockPTTL bool
}

var skipDescriptors = map[skipReason]skipDescriptor{
	skipLockBusy: {
		info: "未抢到定时任务锁，跳过本次触发（持续跳过不再逐条记录）",
		alarm: func(divisor int) string {
			return fmt.Sprintf("定时任务未抢到锁，且锁的剩余 TTL 已低于 1/%d，持锁进程可能已停止续期", divisor)
		},
		hint: func(divisor int) string {
			return fmt.Sprintf("lockPTTL 低于 lockTTL/%d 说明持锁进程已连续续期失败（多为进程崩溃或与 Redis 断连）；锁会在 lockPTTL 内自行过期，无需手工删锁。同一任务反复出现说明持锁进程在反复崩溃，应排查该进程", divisor)
		},
		withLockPTTL: true,
	},
	skipPeriodClaimed: {
		info: "本周期已由其它实例执行，跳过本次触发（持续跳过不再逐条记录）",
	},
}

// skipState 同一任务同一成因的跳过状态。只回答两个问题：
//   - 本进程是否已经为该成因留下过首次 Info；
//   - 上一次采样时，持锁者是否已经停止续期（用于边沿触发）。
//
// 为什么不需要"期 / 阈值 / 计数"：稳态下每个周期都会没跑成，日志只需要两类——
// 首次一条 Info（证明本机确实参与了竞争），以及"持锁者已死"的证据出现时的一条
// Error。前者每进程一次就够，进程重启即重置；后者按 PTTL 判定，与跳过了多久无关
type skipState struct {
	mu sync.Mutex
	// noted 本进程已为该成因输出过首次 Info：之后同成因的跳过一律静默
	noted bool
	// stuck 上一次采样时 PTTL 已跌破 lockTTL/除数。只有"健康 → 濒死"的跨越才告警，
	// 锁换手或恢复后再次采到健康值就自动归零，下一次滞留可重新告警
	stuck bool
}

// markNoted 首次调用返回 true，之后恒为 false
func (s *skipState) markNoted() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.noted {
		return false
	}
	s.noted = true
	return true
}

// markStuck 用本次采样结果更新状态，返回是否构成"健康 → 濒死"的跨越。
// sampled=false（查不到 PTTL）时不更新：读不到不等于持锁者已经恢复
func (s *skipState) markStuck(stuckNow, sampled bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !sampled {
		return false
	}
	rising := stuckNow && !s.stuck
	s.stuck = stuckNow
	return rising
}

// skipStateKey 跳过状态的 key：成因参与 key，两种成因各自记"首次已说过"
func skipStateKey(name string, reason skipReason) string {
	return string(reason) + "|" + name
}

// skipTable 记录各任务各成因的跳过状态。
// 用 sync.Map 而不是普通 map：同一任务的多条表达式由 cron 在不同 goroutine 里触发
type skipTable struct {
	states sync.Map
}

// state 取某任务某成因的状态，没有则创建
func (t *skipTable) state(name string, reason skipReason) *skipState {
	entry, _ := t.states.LoadOrStore(skipStateKey(name, reason), &skipState{})
	return entry.(*skipState)
}

// reset 丢弃某任务两种成因的状态。
//
// 只有用例会调用：运行期从不手动清状态。首次 Info 是进程级语义，成功执行也不该让它
// 回来（否则短周期交替时每成功一次就重新记一条）
func (t *skipTable) reset(name string) {
	for _, reason := range []skipReason{skipLockBusy, skipPeriodClaimed} {
		t.states.Delete(skipStateKey(name, reason))
	}
}

// escalatesToAlarm 是否升到告警级别（Error）。只有"锁在别人手里 +
// 对方的续期已断"才算异常：
//   - period_claimed 永不告警：它只说明本周期已被别的实例执行，是协同的正常结果，
//     10 台部署里 9 台天然长期处于该状态；
//   - lock_busy 要看 PTTL：正常持锁的 PTTL 在 [2/3·TTL, TTL]，掉到 TTL/3 以下才是
//     真滞留。拿不到 PTTL（锁刚被释放/查询失败）时没有证据，同样不告警。
//
// lockTTL 是观察者自己的 TTL，判据隐含"持锁者与它用同一个 TTL"：同一版本内由推导公式与
// 任务内对齐保证（见 config.lockTTL、Scheduler.realignLocked；推导从固定参考时刻起扫，与各实例的
// 启动时刻无关）；推导口径不同的新旧版本混跑时（滚动发布）该假设不成立，可能误报或漏报
func (j job) escalatesToAlarm(reason skipReason, pttl time.Duration) bool {
	if reason != skipLockBusy {
		return false
	}
	if pttl <= 0 || j.lockTTL <= 0 {
		return false
	}
	return pttl < j.lockTTL/time.Duration(j.s.cfg.stuckDivisor)
}

// logCronSkip 记录一次"本周期没有执行"。稳态下每个周期都会走到这里（多实例单飞、
// 同一任务多表达式、短任务被周期标记挡下），因此只输出两类：
//   - 首次一条 Info：本进程第一次因该成因跳过，用来证明多机部署确实生效
//     （任务没有被重复执行）；之后同成因的跳过一律静默，进程重启才重新记；
//   - 拿到"持锁者已停止续期"的证据时一条 Error：判据只有 `lockPTTL < lockTTL/除数`，
//     按"健康 → 濒死"的跨越触发，锁恢复或换手后可以再次告警。
//
// 其余情况——稳态竞争、PTTL 仍在正常区间、查不到 PTTL——一律不输出。
// 两者同时成立时以 Error 为准：首次就发现持锁者已死，告警比"本机参与了竞争"更有用。
// extra 是该成因特有的定位字段（如 period_claimed 的 periodKey）
func (j job) logCronSkip(ctx context.Context, reason skipReason, extra ...any) {
	desc, known := skipDescriptors[reason]
	if !known {
		return
	}
	state := j.s.skips.state(j.name, reason)
	noted := state.markNoted()
	// PTTL 只在"锁在别人手里"时查：period_claimed 的锁是自己刚抢到的，
	// 查出来只是自锁剩余时间，拿它当证据会把 10 台部署里 9 台的稳态全变成告警
	var pttl time.Duration
	sampled := false
	if desc.withLockPTTL {
		pttl, sampled = j.sampleLockPTTL(ctx)
	}
	rising := state.markStuck(j.escalatesToAlarm(reason, pttl), sampled)
	if !noted && !rising {
		return
	}
	fields := []any{
		"zckg", "zccorn",
		"jobName", j.name,
		"reason", string(reason),
		"expression", j.expression,
		"lockKey", j.lockKey,
		"lockTTL", j.lockTTL.Truncate(time.Second).String(),
	}
	fields = append(fields, extra...)
	if sampled {
		fields = append(fields, "lockPTTL", pttl.Truncate(time.Second).String())
	}
	// 首次与上升沿同时成立时先报 Error：首次就遇到持锁者已死，告警不能等下一次
	if !rising {
		slog.Default().Info(desc.info, fields...)
		return
	}
	divisor := j.s.cfg.stuckDivisor
	slog.Default().Error(desc.alarm(divisor), append(fields, "hint", desc.hint(divisor))...)
}
