package zctask

import (
	"context"
	"time"
)

// confirmBudget 是 ack/fail 的独立预算 ctx，不受停机 ctx 影响（与窗口 C 同值）。
var confirmBudget = 5 * time.Second

// finalize 是确认路径的唯一落点：成功走 ack；失败按 classify 的裁决走 fail，
// last_error 文本由 textutil.go 在 Go 侧按 rune 边界截断后作 ARGV 传入。
func (q *Queue) finalize(id TaskID, token string, err error, stage failureStage) {
	ctx, cancel := context.WithTimeout(context.Background(), confirmBudget)
	defer cancel()

	if err == nil && stage == stageNone {
		ok, redisErr := q.scripts.ack(ctx, id, token)
		q.reportRedis("ack", redisErr)
		if redisErr != nil {
			q.logger.Error("zctask: 确认命令失败", append(q.taskAttrs(id, ""), "error", redisErr)...)
			return
		}
		if !ok {
			q.logger.Warn("zctask: 确认时发现租约已不归自己", q.taskAttrs(id, "")...)
		}
		return
	}

	permanent, level, text := classify(stage, err)
	ok, redisErr := q.scripts.fail(ctx, id, token, permanent, truncateLastError(text),
		durationMs(q.cfg.backoffBase), durationMs(q.cfg.backoffCap), q.cfg.deadMaxLen)
	q.reportRedis("fail", redisErr)
	attrs := append(q.taskAttrs(id, ""), "error", text, "permanent", permanent)
	if redisErr != nil {
		q.logger.Error("zctask: 确认命令失败", append(attrs, "cause", redisErr)...)
		return
	}
	if !ok {
		q.logger.Warn("zctask: 确认时发现租约已不归自己", attrs...)
		return
	}
	msg := "zctask: handler 返回错误但将重试"
	if permanent {
		msg = "zctask: 任务进入死信"
	} else if stage == stagePanic {
		msg = "zctask: 任务执行 panic"
	} else if stage == stageUnregistered {
		msg = "zctask: 本实例未注册任务 Pattern，按退避重试"
	}
	q.logger.Log(context.Background(), level, msg, attrs...)
}
