package zctask

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/redis/go-redis/v9"
)

// DeadTasks 按最新在前返回最多 limit 条死信；limit <= 0 返回 error，列表为空返回空切片。
// 先 LRANGE，再一次 PIPELINE 批量 HMGET 按 ID 读取任务记录（不逐 ID 往返）。
func (q *Queue) DeadTasks(ctx context.Context, limit int) ([]DeadTask, error) {
	if limit <= 0 {
		return nil, fmt.Errorf("zctask: DeadTasks 的 limit 必须 > 0，实际 %d", limit)
	}
	ids, err := q.client.LRange(ctx, q.keys.dead, 0, int64(limit)-1).Result()
	if err != nil {
		return nil, fmt.Errorf("zctask: 读取死信列表失败: %w", err)
	}
	out := make([]DeadTask, 0, len(ids))
	if len(ids) == 0 {
		return out, nil
	}

	pipe := q.client.Pipeline()
	defer pipe.Discard()
	cmds := make([]*redis.SliceCmd, len(ids))
	for i, id := range ids {
		cmds[i] = pipe.HMGet(ctx, q.keys.tasks, q.keys.fields(id)...)
	}
	if _, err := pipe.Exec(ctx); err != nil && !errors.Is(err, redis.Nil) {
		return nil, fmt.Errorf("zctask: 批量读取死信记录失败: %w", err)
	}

	for i, cmd := range cmds {
		vals, err := cmd.Result()
		if err != nil || len(vals) != len(taskFieldSuffixes) {
			continue // 并发重放/删除/淘汰导致记录缺失：跳过，不报错、不补零值
		}
		// 顺序与 taskFieldSuffixes 一致：
		// 0 type, 1 payload, 2 attempts, 3 max_attempts, 4 created_at,
		// 5 run_at, 6 token, 7 last_error, 8 failed_at
		pattern, ok := hgetString(vals[0])
		if !ok {
			continue
		}
		payload, ok := hgetString(vals[1])
		if !ok {
			continue
		}
		attempts, ok := hgetInt(vals[2])
		if !ok {
			continue
		}
		maxAttempts, ok := hgetInt(vals[3])
		if !ok {
			continue
		}
		createdAt, ok := hgetInt(vals[4])
		if !ok {
			continue
		}
		failedAt, ok := hgetInt(vals[8])
		if !ok {
			continue
		}
		lastError, _ := hgetString(vals[7])
		out = append(out, DeadTask{
			ID:          TaskID(ids[i]),
			Pattern:     pattern,
			Payload:     []byte(payload),
			Attempts:    int(attempts),
			MaxAttempts: int(maxAttempts),
			LastError:   lastError,
			CreatedAt:   msTime(createdAt),
			FailedAt:    msTime(failedAt),
		})
	}
	return out, nil
}

func hgetString(v any) (string, bool) {
	switch x := v.(type) {
	case string:
		return x, true
	case []byte:
		return string(x), true
	default:
		return "", false
	}
}

func hgetInt(v any) (int64, bool) {
	s, ok := hgetString(v)
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	return n, err == nil
}

// ReplayDead 重放一条死信（重置 attempts，保留 TaskID）；未命中返回 (false, nil)。
// EnqueueOption 在调用 Lua 前校验，非法不误删死信。
func (q *Queue) ReplayDead(ctx context.Context, id TaskID, opts ...EnqueueOption) (bool, error) {
	ec, err := parseEnqueueOptions(opts...)
	if err != nil {
		return false, err
	}
	var maxAttempts *int
	if ec.maxAttemptsSet {
		v := ec.maxAttempts
		maxAttempts = &v
	}
	ok, err := q.scripts.replayDead(ctx, id, durationMs(ec.delay), maxAttempts)
	if err != nil {
		return false, fmt.Errorf("zctask: 重放死信失败 id=%s: %w", id, err)
	}
	return ok, nil
}

// DeleteDead 删除一条死信；未命中返回 (false, nil)。
func (q *Queue) DeleteDead(ctx context.Context, id TaskID) (bool, error) {
	ok, err := q.scripts.deleteDead(ctx, id)
	if err != nil {
		return false, fmt.Errorf("zctask: 删除死信失败 id=%s: %w", id, err)
	}
	return ok, nil
}
