package zctask

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"strconv"

	"github.com/redis/go-redis/v9"
)

// Lua 执行层：docs/maintainers.md「返回值契约」「ARGV 契约」两表即下方 9 个 typed wrapper 的签名，
// 是脚本契约的单一事实来源；调用方只调 wrapper，不重复拼 KEYS/ARGV 或解释返回值。
//
//go:embed enqueueScript.lua
var enqueueScriptSource string

//go:embed promoteScript.lua
var promoteScriptSource string

//go:embed reserveScript.lua
var reserveScriptSource string

//go:embed renewScript.lua
var renewScriptSource string

//go:embed ackScript.lua
var ackScriptSource string

//go:embed failScript.lua
var failScriptSource string

//go:embed reclaimScript.lua
var reclaimScriptSource string

//go:embed replayDeadScript.lua
var replayDeadScriptSource string

//go:embed deleteDeadScript.lua
var deleteDeadScriptSource string

// scriptSources 供 scripts_test.go 做 embed 文件名 ↔ 契约表的结构校验。
func scriptSources() map[string]string {
	return map[string]string{
		"enqueue":    enqueueScriptSource,
		"promote":    promoteScriptSource,
		"reserve":    reserveScriptSource,
		"renew":      renewScriptSource,
		"ack":        ackScriptSource,
		"fail":       failScriptSource,
		"reclaim":    reclaimScriptSource,
		"replayDead": replayDeadScriptSource,
		"deleteDead": deleteDeadScriptSource,
	}
}

// reservedTask 是 reserve 脚本的固定 7 项返回值（顺序与 docs/maintainers.md「返回值契约」一致）。
type reservedTask struct {
	id          TaskID
	pattern     string
	payload     []byte
	attempt     int
	maxAttempts int
	createdAt   int64 // Unix 毫秒
	runAt       int64 // Unix 毫秒
}

// scriptRunner 是 Queue 的包内可注入脚本执行器（包内可注入 seam）。
type scriptRunner interface {
	enqueue(ctx context.Context, id TaskID, pattern string, payload []byte, delayMs int64, maxAttempts int) error
	promote(ctx context.Context) (int, error)
	reserve(ctx context.Context, token string, leaseMs int64) (*reservedTask, error)
	renew(ctx context.Context, id TaskID, token string, leaseMs int64) (bool, error)
	ack(ctx context.Context, id TaskID, token string) (bool, error)
	fail(ctx context.Context, id TaskID, token string, permanent bool, lastError string, baseMs, capMs int64, deadMaxLen int) (bool, error)
	reclaim(ctx context.Context, baseMs, capMs int64, deadMaxLen int, reason string) (int, error)
	replayDead(ctx context.Context, id TaskID, delayMs int64, maxAttempts *int) (bool, error)
	deleteDead(ctx context.Context, id TaskID) (bool, error)
}

type redisScripts struct {
	client redis.UniversalClient
	keys   queueKeys
}

func newRedisScripts(client redis.UniversalClient, keys queueKeys) *redisScripts {
	return &redisScripts{client: client, keys: keys}
}

func (s *redisScripts) eval(ctx context.Context, src string, args ...any) *redis.Cmd {
	return s.client.Eval(ctx, src, s.keys.keys(), args...)
}

// enqueue：ARGV id, type, payload, delayMs, maxAttempts；返回值 nil（redis.Nil 视为成功）。
func (s *redisScripts) enqueue(ctx context.Context, id TaskID, pattern string, payload []byte, delayMs int64, maxAttempts int) error {
	_, err := s.eval(ctx, enqueueScriptSource,
		string(id), pattern, payload, delayMs, maxAttempts).Result()
	if errors.Is(err, redis.Nil) {
		return nil
	}
	return err
}

// promote：无 ARGV；返回本次晋级条数 0 ~ batch。
func (s *redisScripts) promote(ctx context.Context) (int, error) {
	n, err := s.eval(ctx, promoteScriptSource).Int64()
	if errors.Is(err, redis.Nil) {
		return 0, nil
	}
	return int(n), err
}

// reserve：ARGV token, leaseMs；返回 7 项数组或空数组（未取到有效任务）。
// 仅 redis.Nil（或 err == nil 且 v == nil）代表未取到；其余 Redis 错误必须原样返回，
// 否则 scheduler 会把真实存储故障当作空队列静默跳过，既不记 EventStorageFailure
// 也不发 EventReserve 的 error outcome（见 scripts_test.go 的 TestReserveErrorPropagation）。
func (s *redisScripts) reserve(ctx context.Context, token string, leaseMs int64) (*reservedTask, error) {
	v, err := s.eval(ctx, reserveScriptSource, token, leaseMs).Result()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if v == nil {
		return nil, nil
	}
	items, ok := v.([]interface{})
	if !ok {
		return nil, fmt.Errorf("zctask: reserve 返回类型异常 %T", v)
	}
	if len(items) == 0 {
		return nil, nil
	}
	if len(items) != 7 {
		return nil, fmt.Errorf("zctask: reserve 应返回 7 项，实际 %d 项", len(items))
	}
	strs := make([]string, len(items))
	for i, item := range items {
		switch x := item.(type) {
		case string:
			strs[i] = x
		case int64:
			strs[i] = strconv.FormatInt(x, 10)
		case []byte:
			strs[i] = string(x)
		default:
			return nil, fmt.Errorf("zctask: reserve 第 %d 项类型异常 %T", i+1, item)
		}
	}
	parse := func(i int) (int64, error) {
		n, err := strconv.ParseInt(strs[i], 10, 64)
		if err != nil {
			return 0, fmt.Errorf("zctask: reserve 第 %d 项不是整数 %q: %w", i+1, strs[i], err)
		}
		return n, nil
	}
	attempt, err := parse(3)
	if err != nil {
		return nil, err
	}
	maxAttempts, err := parse(4)
	if err != nil {
		return nil, err
	}
	createdAt, err := parse(5)
	if err != nil {
		return nil, err
	}
	runAt, err := parse(6)
	if err != nil {
		return nil, err
	}
	return &reservedTask{
		id:          TaskID(strs[0]),
		pattern:     strs[1],
		payload:     []byte(strs[2]),
		attempt:     int(attempt),
		maxAttempts: int(maxAttempts),
		createdAt:   createdAt,
		runAt:       runAt,
	}, nil
}

// renew：ARGV id, token, leaseMs；1 续期成功 / 0 token 或 processing 成员不匹配。
func (s *redisScripts) renew(ctx context.Context, id TaskID, token string, leaseMs int64) (bool, error) {
	return s.one(ctx, renewScriptSource, string(id), token, leaseMs)
}

// ack：ARGV id, token；1 确认生效 / 0 校验未通过。
func (s *redisScripts) ack(ctx context.Context, id TaskID, token string) (bool, error) {
	return s.one(ctx, ackScriptSource, string(id), token)
}

// fail：ARGV id, token, permanent, lastError, baseMs, capMs, deadMaxLen；1 生效 / 0 校验未通过。
func (s *redisScripts) fail(ctx context.Context, id TaskID, token string, permanent bool, lastError string, baseMs, capMs int64, deadMaxLen int) (bool, error) {
	flag := "0"
	if permanent {
		flag = "1"
	}
	return s.one(ctx, failScriptSource,
		string(id), token, flag, lastError, baseMs, capMs, deadMaxLen)
}

// reclaim：ARGV baseMs, capMs, deadMaxLen, reclaimReason；返回本次扫描条数 0 ~ batch。
func (s *redisScripts) reclaim(ctx context.Context, baseMs, capMs int64, deadMaxLen int, reclaimReason string) (int, error) {
	n, err := s.eval(ctx, reclaimScriptSource, baseMs, capMs, deadMaxLen, reclaimReason).Int64()
	if errors.Is(err, redis.Nil) {
		return 0, nil
	}
	return int(n), err
}

// replayDead：ARGV id, delayMs, maxAttempts（可选）；1 命中 / 0 未命中。
func (s *redisScripts) replayDead(ctx context.Context, id TaskID, delayMs int64, maxAttempts *int) (bool, error) {
	args := []any{string(id), delayMs}
	if maxAttempts != nil {
		args = append(args, *maxAttempts)
	}
	return s.one(ctx, replayDeadScriptSource, args...)
}

// deleteDead：ARGV id；1 命中 / 0 未命中。
func (s *redisScripts) deleteDead(ctx context.Context, id TaskID) (bool, error) {
	return s.one(ctx, deleteDeadScriptSource, string(id))
}

func (s *redisScripts) one(ctx context.Context, src string, args ...any) (bool, error) {
	n, err := s.eval(ctx, src, args...).Int64()
	if errors.Is(err, redis.Nil) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return n == 1, nil
}
