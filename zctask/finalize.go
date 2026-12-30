package zctask

import (
	"context"
	"log/slog"
	"time"
)

// confirmBudget 是 ack/fail 的独立预算 ctx，不受停机 ctx 影响（与窗口 C 同值）。
var confirmBudget = 5 * time.Second

// finalize 是确认路径的唯一落点：成功走 ack；失败按 classify 的裁决走 fail，
// last_error 文本由 textutil.go 在 Go 侧按 rune 边界截断后作 ARGV 传入。
//
// 「是否进死信」除 classify 裁决的 permanent 外还取决于尝试次数是否耗尽
// （fail 脚本按 attempts >= max_attempts 判定），因此日志级别在耗尽时提升为 ERROR（见 docs/maintainers.md「日志分级」）。
func (q *Queue) finalize(ctx context.Context, t *reservedTask, token string, err error, stage failureStage, elapsed time.Duration) {
	// ctx 是 lifecycle 在确认准入时原子登记过的独立预算 ctx；窗口 C 到点可统一取消。
	attrs := append(q.taskAttrs(t.id, t.pattern), "attempt", t.attempt)
	record := func(outcome string) {
		q.record(EventTaskFinished, 1, elapsed, 0,
			LabelPattern, t.pattern, LabelStage, stage.String(), LabelOutcome, outcome)
	}

	if err == nil && stage == stageNone {
		ok, redisErr := q.scripts.ack(ctx, t.id, token)
		q.reportRedis("ack", redisErr)
		if redisErr != nil {
			record(OutcomeError)
			q.logger.Error("zctask: 确认命令失败", append(attrs, "error", redisErr)...)
			return
		}
		if !ok {
			record(OutcomeLeaseLost)
			q.logger.Warn("zctask: 确认时发现租约已不归自己", attrs...)
			return
		}
		record(OutcomeSuccess)
		return
	}

	permanent, level, text := classify(stage, err)
	ok, redisErr := q.scripts.fail(ctx, t.id, token, permanent, truncateLastError(text),
		durationMs(q.cfg.backoffBase), durationMs(q.cfg.backoffCap), q.cfg.deadMaxLen)
	q.reportRedis("fail", redisErr)
	attrs = append(attrs, "error", text, "permanent", permanent)
	if redisErr != nil {
		record(OutcomeError)
		q.logger.Error("zctask: 确认命令失败", append(attrs, "cause", redisErr)...)
		return
	}
	if !ok {
		record(OutcomeLeaseLost)
		q.logger.Warn("zctask: 确认时发现租约已不归自己", attrs...)
		return
	}

	// 尝试次数耗尽同样进死信：任务进入死信（含原因：重试耗尽）记 ERROR。
	deadLetter := permanent || t.attempt >= t.maxAttempts
	if deadLetter {
		record(OutcomeDeadLetter)
	} else {
		record(OutcomeRetry)
	}
	msg := "zctask: handler 返回错误但将重试"
	switch {
	case deadLetter:
		msg = "zctask: 任务进入死信"
		level = slog.LevelError
	case stage == stagePanic:
		msg = "zctask: 任务执行 panic"
	case stage == stageUnregistered:
		msg = "zctask: 本实例未注册任务 Pattern，按退避重试"
	}
	q.logger.Log(context.Background(), level, msg, attrs...)
}
