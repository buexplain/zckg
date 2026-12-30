package zctask

import (
	"context"
	"time"
	"uuid"
)

// 固定内部常量用包内 var（包内可注入 seam），不可通过 Option 调整。
var (
	batch             = 100
	maxBatchesPerTick = 10
)

// reclaimReason 由 Go 侧按 rune 边界截断后作 ARGV 传入 reclaim（Lua 只做 HSET）。
const reclaimReasonText = "zctask: 租约过期回收（消费者失联或看门狗停摆）"

// clockFace 是包内可注入的单调时钟与定时器 seam，覆盖 PollInterval、W/C 与 safeUntil。
type clockFace interface {
	now() time.Time
	after(d time.Duration) <-chan time.Time
}

type realClock struct{}

func (realClock) now() time.Time                         { return time.Now() }
func (realClock) after(d time.Duration) <-chan time.Time { return time.After(d) }

// schedule 是单轮询 goroutine：每轮先检查节拍是否到期，
// 到期依次执行 promote / reclaim 的连续调用（各受 maxBatchesPerTick 上限），
// 上限到达后仍继续执行另一类脚本与 reserve；节拍检查不因 ready 非空而跳过。
func (q *Queue) schedule(ctx context.Context, e *executor) {
	nextTick := q.clock.now().Add(q.cfg.pollInterval)
	for {
		if ctx.Err() != nil {
			return
		}
		if !q.clock.now().Before(nextTick) {
			nextTick = q.clock.now().Add(q.cfg.pollInterval)
			q.runBatches(ctx, "promote", EventPromote, func() (int, error) { return q.scripts.promote(ctx) })
			q.runBatches(ctx, "reclaim", EventReclaim, func() (int, error) {
				return q.scripts.reclaim(ctx, durationMs(q.cfg.backoffBase), durationMs(q.cfg.backoffCap),
					q.cfg.deadMaxLen, truncateLastError(reclaimReasonText))
			})
			if q.metrics != nil && ctx.Err() == nil {
				q.collectDepth(ctx)
			}
		}

		// 有空闲槽位就连续 reserve；空队列或槽位满时退出本轮。
		for e.tryAcquireSlot() {
			if ctx.Err() != nil {
				e.releaseSlot(false)
				return
			}
			token := uuid.NewV7().String()
			issued := q.clock.now() // reserve 发令时刻：看门狗首次 safeUntil 的起点
			res, err := q.scripts.reserve(ctx, token, durationMs(q.cfg.lease))
			if err != nil {
				e.releaseSlot(false)
				q.record(EventReserve, 1, 0, 0, LabelOutcome, OutcomeError)
				q.reportRedis("reserve", err)
				break
			}
			// 成功路径必须过 reportRedis(nil)：只报失败会让收敛标记永久驻留，
			// 该阶段后续故障不再记 ERROR、恢复 INFO 永不触发（见 scheduler_test.go 的 TestReserveStageRecovery）。
			q.reportRedis("reserve", nil)
			if res == nil {
				e.releaseSlot(false)
				q.record(EventReserve, 1, 0, 0, LabelOutcome, OutcomeEmpty)
				break
			}
			q.record(EventReserve, 1, 0, 0, LabelOutcome, OutcomeHit)
			e.start(res, token, issued) // 槽位已由本次 tryAcquireSlot 持有
		}

		wait := nextTick.Sub(q.clock.now())
		if wait < 0 {
			wait = 0
		}
		select {
		case <-ctx.Done():
			return
		case <-e.releaseCh:
		case <-q.clock.after(wait):
		}
	}
}

// runBatches 每类脚本每节拍最多 maxBatchesPerTick 次 EVAL，返回不足 batch 立即停止。
func (q *Queue) runBatches(ctx context.Context, stage, event string, fn func() (int, error)) {
	for i := 0; i < maxBatchesPerTick; i++ {
		if ctx.Err() != nil {
			return
		}
		n, err := fn()
		if err != nil {
			q.record(event, 0, 0, 0, LabelOutcome, OutcomeError)
		} else {
			q.record(event, int64(n), 0, 0, LabelOutcome, OutcomeOK)
		}
		q.reportRedis(stage, err)
		if err != nil || n < batch {
			return
		}
	}
}
