package zctask

import (
	"context"
	"errors"
	"fmt"
	"uuid"
)

// Enqueue 投递任务：task 为 nil、Pattern 为空、选项非法或 Encode 失败时，
// 在写 Redis 前直接返回 error。payload 超过 maxPayloadBytes 软上限同样在写 Redis 前拒绝。
func (q *Queue) Enqueue(ctx context.Context, task Task, opts ...EnqueueOption) (TaskID, error) {
	ec, err := parseEnqueueOptions(opts...)
	if err != nil {
		q.record(EventEnqueue, 1, 0, 0, LabelOutcome, OutcomeError)
		return "", err
	}
	if task == nil {
		q.record(EventEnqueue, 1, 0, 0, LabelOutcome, OutcomeError)
		return "", errors.New("zctask: 任务为 nil")
	}
	pattern := task.Pattern()
	if pattern == "" {
		q.record(EventEnqueue, 1, 0, 0, LabelOutcome, OutcomeError)
		return "", errors.New("zctask: 任务 Pattern 为空")
	}
	payload, err := task.Encode()
	if err != nil {
		q.record(EventEnqueue, 1, 0, 0, LabelPattern, pattern, LabelOutcome, OutcomeError)
		return "", fmt.Errorf("zctask: 任务 Encode 失败 pattern=%s: %w", pattern, err)
	}
	if len(payload) > maxPayloadBytes {
		q.record(EventEnqueue, 1, 0, 0, LabelPattern, pattern, LabelOutcome, OutcomeError)
		return "", fmt.Errorf("zctask: payload 超过软上限 %d 字节（实际 %d）pattern=%s",
			maxPayloadBytes, len(payload), pattern)
	}

	id := TaskID(uuid.NewV7().String())
	maxAttempts := q.cfg.maxAttempts
	if ec.maxAttemptsSet {
		maxAttempts = ec.maxAttempts
	}
	if err := q.scripts.enqueue(ctx, id, pattern, payload, delayMs(ec.delay), maxAttempts); err != nil {
		q.record(EventEnqueue, 1, 0, 0, LabelPattern, pattern, LabelOutcome, OutcomeError)
		return "", fmt.Errorf("zctask: 入队失败 id=%s pattern=%s: %w", id, pattern, err)
	}
	q.record(EventEnqueue, 1, 0, 0, LabelPattern, pattern, LabelOutcome, OutcomeOK)
	return id, nil
}
