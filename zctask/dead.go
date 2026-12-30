package zctask

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// DeadTask 是死信队列中的任务记录（字段与 Redis 任务记录的映射见 docs/maintainers.md「Redis 数据模型」）。
type DeadTask struct {
	ID          TaskID
	Pattern     string
	Payload     []byte // task.Encode 得到的原始字节，格式由任务自行解释
	Attempts    int
	MaxAttempts int
	LastError   string
	CreatedAt   time.Time
	FailedAt    time.Time
}

// DeadTasks 按最新在前返回最多 limit 条死信；limit <= 0 返回 error，列表为空返回空切片。
// 先 LRANGE，再按 batch 分批 PIPELINE 批量 HMGET 读取任务记录（不逐 ID 往返，也不把 limit 条塞进单次 pipeline）。
// 存储故障按 deadTasks 阶段整体收敛：任一命令失败即 reportRedis(err) 并返回，
// 整操作成功才 reportRedis(nil) 清除收敛标记——只报失败会让标记永久驻留，
// 该阶段后续故障不再记 ERROR、恢复 INFO 永不触发（见 dead_test.go 的 TestDeadTasksStageRecovery）。
func (q *Queue) DeadTasks(ctx context.Context, limit int) ([]DeadTask, error) {
	if limit <= 0 {
		q.record(EventDeadList, 1, 0, 0, LabelOutcome, OutcomeError)
		return nil, fmt.Errorf("zctask: DeadTasks 的 limit 必须 > 0，实际 %d", limit)
	}
	ids, err := q.client.LRange(ctx, q.keys.dead, 0, int64(limit)-1).Result()
	if err != nil {
		q.record(EventDeadList, 1, 0, 0, LabelOutcome, OutcomeError)
		q.reportRedis("deadTasks", err)
		return nil, fmt.Errorf("zctask: 读取死信列表失败: %w", err)
	}
	out := make([]DeadTask, 0, len(ids))

	step := batch
	if step <= 0 {
		step = 100
	}
	for start := 0; start < len(ids); start += step {
		end := min(start+step, len(ids))
		pipe := q.client.Pipeline()
		cmds := make([]*redis.SliceCmd, 0, end-start)
		for _, id := range ids[start:end] {
			cmds = append(cmds, pipe.HMGet(ctx, q.keys.tasks, q.keys.fields(id)...))
		}
		_, execErr := pipe.Exec(ctx)
		pipe.Discard()
		if execErr != nil && !errors.Is(execErr, redis.Nil) {
			q.record(EventDeadList, 1, 0, 0, LabelOutcome, OutcomeError)
			q.reportRedis("deadTasks", execErr)
			return nil, fmt.Errorf("zctask: 批量读取死信记录失败: %w", execErr)
		}
		for i, cmd := range cmds {
			if d, ok := deadTaskFrom(cmd, ids[start+i]); ok {
				out = append(out, d)
			}
		}
	}
	q.reportRedis("deadTasks", nil)
	q.record(EventDeadList, 1, 0, 0, LabelOutcome, OutcomeOK)
	return out, nil
}

// deadTaskFrom 把一次 HMGET 结果还原成 DeadTask；记录缺失或字段不全时返回 false
// （并发 ReplayDead/DeleteDead/死信淘汰导致记录缺失：跳过，不报错、不补零值）。
func deadTaskFrom(cmd *redis.SliceCmd, id string) (DeadTask, bool) {
	vals, err := cmd.Result()
	if err != nil || len(vals) != len(taskFieldSuffixes) {
		return DeadTask{}, false
	}
	// 顺序与 taskFieldSuffixes 一致：
	// 0 type, 1 payload, 2 attempts, 3 max_attempts, 4 created_at,
	// 5 run_at, 6 token, 7 last_error, 8 failed_at
	pattern, ok := hgetString(vals[0])
	if !ok {
		return DeadTask{}, false
	}
	payload, ok := hgetString(vals[1])
	if !ok {
		return DeadTask{}, false
	}
	attempts, ok := hgetInt(vals[2])
	if !ok {
		return DeadTask{}, false
	}
	maxAttempts, ok := hgetInt(vals[3])
	if !ok {
		return DeadTask{}, false
	}
	createdAt, ok := hgetInt(vals[4])
	if !ok {
		return DeadTask{}, false
	}
	failedAt, ok := hgetInt(vals[8])
	if !ok {
		return DeadTask{}, false
	}
	lastError, _ := hgetString(vals[7])
	return DeadTask{
		ID:          TaskID(id),
		Pattern:     pattern,
		Payload:     []byte(payload),
		Attempts:    int(attempts),
		MaxAttempts: int(maxAttempts),
		LastError:   lastError,
		CreatedAt:   msTime(createdAt),
		FailedAt:    msTime(failedAt),
	}, true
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
		q.record(EventDeadReplay, 1, 0, 0, LabelOutcome, OutcomeError)
		return false, err
	}
	var maxAttempts *int
	if ec.maxAttemptsSet {
		v := ec.maxAttempts
		maxAttempts = &v
	}
	ok, err := q.scripts.replayDead(ctx, id, delayMs(ec.delay), maxAttempts)
	if err != nil {
		q.record(EventDeadReplay, 1, 0, 0, LabelOutcome, OutcomeError)
		return false, fmt.Errorf("zctask: 重放死信失败 id=%s: %w", id, err)
	}
	if ok {
		q.record(EventDeadReplay, 1, 0, 0, LabelOutcome, OutcomeHit)
	} else {
		q.record(EventDeadReplay, 1, 0, 0, LabelOutcome, OutcomeMiss)
	}
	return ok, nil
}

// DeleteDead 删除一条死信；未命中返回 (false, nil)。
func (q *Queue) DeleteDead(ctx context.Context, id TaskID) (bool, error) {
	ok, err := q.scripts.deleteDead(ctx, id)
	if err != nil {
		q.record(EventDeadDelete, 1, 0, 0, LabelOutcome, OutcomeError)
		return false, fmt.Errorf("zctask: 删除死信失败 id=%s: %w", id, err)
	}
	if ok {
		q.record(EventDeadDelete, 1, 0, 0, LabelOutcome, OutcomeHit)
	} else {
		q.record(EventDeadDelete, 1, 0, 0, LabelOutcome, OutcomeMiss)
	}
	return ok, nil
}
