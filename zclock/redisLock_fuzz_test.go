// 本文件是 RedisLock 与共享预算函数的模糊测试目标（LocalLock 目标见 localLock_fuzz_test.go）：
// 种子、不变量与探索命令写在各目标注释中。
// 普通 go test 只跑种子与 testdata/fuzz 下已存语料；探索需单独加 -fuzz。
//
// 纯函数与构造校验目标（不需要 Redis）：
//
//	go test ./zclock -run '^$' -fuzz '^FuzzRenewTimeoutFor$' -fuzztime=10s
//	go test ./zclock -run '^$' -fuzz '^FuzzLeaseBudget$' -fuzztime=10s
//	go test ./zclock -run '^$' -fuzz '^FuzzNewRedisLockValidation$' -fuzztime=10s
//
// 脚本差分目标需要可达 Redis（默认 127.0.0.1:6379，可用 REDIS_LOCK_TEST_ADDR 覆盖）；
// 仅设置 ZCLOCK_ENGINE_FUZZ=1 时运行，Redis 不可达时 Skip：
//
//	ZCLOCK_ENGINE_FUZZ=1 go test ./zclock -run '^$' -fuzz '^FuzzLockScriptsAgainstModel$' -fuzztime=10s

package zclock

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	// fuzzTTLMax 是 TTL 模糊输入的上界：New 接受任意不小于 MinTTL 的 TTL，
	// 这里截到 24h 以内只为避免溢出并让探索集中在有意义的区间。
	fuzzTTLMax = 24 * time.Hour
	// maxScriptFuzzOps 限制单轮脚本差分的操作数，避免外部引擎目标失控。
	maxScriptFuzzOps = 32
	// maxScriptFuzzToken 限制 token 长度，避免向 Redis 写入异常大的值。
	maxScriptFuzzToken = 64
)

// fuzzTTL 把任意输入视为相对 MinTTL 的偏移，映射到 New 接受的可信边界 [MinTTL, fuzzTTLMax) 内，
// 保证模糊输入不越过文档声明的 TTL 下限，也不会因加法溢出失真。
func fuzzTTL(ttlNs int64) time.Duration {
	return MinTTL + time.Duration(uint64(ttlNs)%uint64(fuzzTTLMax-MinTTL))
}

// fuzzTTLSeed 把落在 [MinTTL, fuzzTTLMax) 的 TTL 换算成 fuzzTTL 的偏移种子，
// 保证种子精确命中对应 TTL，避免直接传 TTL 值被 fuzzTTL 额外加上 MinTTL。
func fuzzTTLSeed(ttl time.Duration) int64 {
	return int64(ttl - MinTTL)
}

// FuzzRenewTimeoutFor 验证单次续期预算的契约：
//   - 恒等于 min(renewTimeout, ttl/6)：不超过固定上限，也不超过 TTL 的六分之一；
//     TTL 的六分之一不小于 renewTimeout 时即为 renewTimeout；
//   - 对 TTL 单调不减，预算不会因 TTL 变大而缩水。
func FuzzRenewTimeoutFor(f *testing.F) {
	f.Add(fuzzTTLSeed(MinTTL))
	f.Add(fuzzTTLSeed(MinTTL + 123*time.Nanosecond))
	f.Add(fuzzTTLSeed(600 * time.Millisecond))
	f.Add(fuzzTTLSeed(6 * time.Second))
	f.Add(fuzzTTLSeed(29 * time.Second))
	f.Add(fuzzTTLSeed(30*time.Second - time.Nanosecond))
	f.Add(fuzzTTLSeed(30 * time.Second))
	f.Add(fuzzTTLSeed(30*time.Second + time.Nanosecond))
	f.Add(fuzzTTLSeed(time.Hour))
	f.Add(fuzzTTLSeed(fuzzTTLMax - time.Nanosecond))
	f.Fuzz(func(t *testing.T, ttlNs int64) {
		ttl := fuzzTTL(ttlNs)
		got := renewTimeoutFor(ttl)
		want := min(renewTimeout, ttl/6)
		if got != want {
			t.Fatalf("续期预算应为 min(renewTimeout, ttl/6)：ttl=%v got=%v want=%v", ttl, got, want)
		}
		if next := renewTimeoutFor(ttl + time.Millisecond); next < got {
			t.Fatalf("预算随 TTL 增大而缩水：ttl=%v got=%v next=%v", ttl, got, next)
		}
	})
}

// FuzzLeaseBudget 验证租约安全余量的契约：
//   - 0 < budget < ttl，保证任务来得及在租约过期前停下；
//   - budget 加一次续期预算不超过 Redis 实际过期时间（PX 被截断到毫秒），
//     也就是不得高估安全余量；
//   - 与 ttl 的差值小于 1ms，即截断损失有界。
func FuzzLeaseBudget(f *testing.F) {
	f.Add(fuzzTTLSeed(MinTTL))
	f.Add(fuzzTTLSeed(MinTTL + 123*time.Nanosecond))
	f.Add(fuzzTTLSeed(600 * time.Millisecond))
	f.Add(fuzzTTLSeed(time.Second + 999*time.Nanosecond))
	f.Add(fuzzTTLSeed(30 * time.Second))
	f.Add(fuzzTTLSeed(30*time.Second + time.Nanosecond))
	f.Add(fuzzTTLSeed(time.Hour))
	f.Add(fuzzTTLSeed(fuzzTTLMax - time.Nanosecond))
	f.Fuzz(func(t *testing.T, ttlNs int64) {
		ttl := fuzzTTL(ttlNs)
		lock := NewRedisLock(&stubRedis{}, "FuzzLeaseBudget", ttl)
		budget, renew := lock.leaseBudget(), renewTimeoutFor(ttl)
		if budget <= 0 || budget >= ttl {
			t.Fatalf("安全余量必须落在 (0, ttl) 内：ttl=%v budget=%v", ttl, budget)
		}
		if budget+renew > ttl.Truncate(time.Millisecond) {
			t.Fatalf("安全余量不得高估 Redis 截断到毫秒后的过期时间：ttl=%v budget=%v renew=%v 截断后=%v",
				ttl, budget, renew, ttl.Truncate(time.Millisecond))
		}
		if ttl-(budget+renew) >= time.Millisecond {
			t.Fatalf("截断损失必须小于 1ms：ttl=%v budget=%v renew=%v", ttl, budget, renew)
		}
	})
}

// FuzzNewRedisLockValidation 验证构造期校验契约：
//   - 客户端为 nil、key 为空或 ttl < MinTTL 时必须 panic，且 panic 原因带对应关键字；
//   - 其余输入不得 panic，并原样保存 key 与 ttl、采用默认 maxHold 与 stopTimeout，
//     且不启动任何持锁周期（无 token、无看门狗通道）。
func FuzzNewRedisLockValidation(f *testing.F) {
	f.Add("k", int64(time.Second), false)
	f.Add("", int64(time.Second), false)
	f.Add("k", int64(MinTTL), false)
	f.Add("k", int64(MinTTL-time.Nanosecond), false)
	f.Add("k", int64(0), false)
	f.Add("k", int64(-time.Second), false)
	f.Add("k", int64(time.Second), true)
	f.Fuzz(func(t *testing.T, key string, ttlNs int64, nilClient bool) {
		ttl := time.Duration(ttlNs)
		var client redis.UniversalClient = &stubRedis{}
		if nilClient {
			client = nil
		}

		var lock *RedisLock
		var recovered any
		func() {
			defer func() { recovered = recover() }()
			lock = NewRedisLock(client, key, ttl)
		}()

		wantPanic := nilClient || key == "" || ttl < MinTTL
		switch {
		case wantPanic && recovered == nil:
			t.Fatalf("非法参数应 panic：nilClient=%v key=%q ttl=%v", nilClient, key, ttl)
		case !wantPanic && recovered != nil:
			t.Fatalf("合法参数不应 panic：key=%q ttl=%v panic=%v", key, ttl, recovered)
		}
		if !wantPanic {
			if lock.key != key || lock.ttl != ttl {
				t.Fatalf("构造期应原样保存 key 与 ttl：key=%q ttl=%v got key=%q ttl=%v", key, ttl, lock.key, lock.ttl)
			}
			if lock.maxHold != maxHoldTimeout || lock.stopTimeout != watchdogStopTimeout {
				t.Fatalf("构造期应采用默认 maxHold 与 stopTimeout：got %v / %v", lock.maxHold, lock.stopTimeout)
			}
			if lock.redis != client {
				t.Fatalf("构造期应原样保存 redis 客户端：got %v want %v", lock.redis, client)
			}
			if lock.status || lock.id != "" || lock.lost != nil || lock.watchdogDone != nil ||
				lock.stopWatchdog != nil || lock.markLost != nil || lock.releasedByCaller != nil {
				t.Fatalf("构造期不得启动持锁周期：status=%v id=%q lost=%v done=%v stop=%v markLost=%v released=%v",
					lock.status, lock.id, lock.lost, lock.watchdogDone,
					lock.stopWatchdog != nil, lock.markLost != nil, lock.releasedByCaller != nil)
			}
			return
		}

		message, ok := recovered.(string)
		if !ok {
			t.Fatalf("panic 原因应为字符串，实际 %T：%v", recovered, recovered)
		}
		want := "is less than MinTTL"
		switch {
		case nilClient:
			want = "redis client must not be nil"
		case key == "":
			want = "key must not be empty"
		}
		if !strings.Contains(message, want) {
			t.Fatalf("panic 原因应包含 %q，实际 %q", want, message)
		}
	})
}

// scriptModel 是三个 Lua 脚本的 Go 参考模型，按包注释与脚本注释描述的契约
// 推演单个锁 key 的状态，用于对真实 Redis 做差分。
type scriptModel struct {
	exists bool
	value  string
}

// lock 推演取锁脚本：refresh 为 true 时只校验 token 并刷新 TTL，
// 否则仅在 key 不存在时写入；同 token 重发直接返回 OK 且不重置 TTL。
// 返回值表示脚本应回 "OK"（true）还是 nil（false）。
func (m *scriptModel) lock(id string, refresh bool) bool {
	if m.exists {
		return m.value == id
	}
	if refresh {
		return false
	}
	m.exists, m.value = true, id
	return true
}

func (m *scriptModel) renew(id string) int64 {
	if m.exists && m.value == id {
		return 1
	}
	return 0
}

func (m *scriptModel) del(id string) int64 {
	if m.exists && m.value == id {
		m.exists, m.value = false, ""
		return 1
	}
	return 0
}

// scriptFuzzState 读取 key 的存在性、值与剩余 TTL；读取失败一律 Fatal，不降级。
func scriptFuzzState(t *testing.T, ctx context.Context, client *redis.Client, key string) (bool, string, time.Duration) {
	t.Helper()
	value, err := client.Get(ctx, key).Result()
	switch {
	case err == nil:
	case errors.Is(err, redis.Nil):
		return false, "", 0
	default:
		t.Fatalf("读取锁 key %q 失败：%v", key, err)
	}
	pttl, err := client.PTTL(ctx, key).Result()
	if err != nil {
		t.Fatalf("读取锁 key %q 的 TTL 失败：%v", key, err)
	}
	return true, value, pttl
}

// FuzzLockScriptsAgainstModel 用 Go 参考模型对取锁/续期/删除三个脚本做差分。
// 每个输入字节编码一次操作（低两位选脚本，第三位选 token），逐步比对脚本回包、
// key 归属与 TTL 变化。不变量：
//   - 取锁只在 key 不存在时写入，刷新只在值仍等于本 token 时续 TTL；
//   - 续期与删除绝不创建 key，也绝不改动或删除他人持有的锁；
//   - 同 token 重发取锁返回 OK 且不重置 TTL；
//   - 失败的续期与删除不得重置 TTL。
//
// 输入上限：单轮最多 maxScriptFuzzOps 次操作、token 非空且不超过 maxScriptFuzzToken 字节、
// 两个 token 必须不同；TTL 固定 1h，避免过期时间干扰差分。
// 需要真实 Redis，仅设置 ZCLOCK_ENGINE_FUZZ=1 时运行（不可达时由 redisForTest 跳过）：
//
//	ZCLOCK_ENGINE_FUZZ=1 go test ./zclock -run '^$' -fuzz '^FuzzLockScriptsAgainstModel$' -fuzztime=10s
func FuzzLockScriptsAgainstModel(f *testing.F) {
	if os.Getenv("ZCLOCK_ENGINE_FUZZ") == "" {
		f.Skip("set ZCLOCK_ENGINE_FUZZ=1 to run Redis script differential fuzz (requires local Redis)")
	}
	// 操作字节编码：低两位选脚本（0 新取锁 / 1 刷新 / 2 续期 / 3 删除），第三位选 token。
	f.Add([]byte{0, 1, 2, 3}, "token-a", "token-b")
	f.Add([]byte{0, 0, 3, 3}, "same-token", "other-token")
	f.Add([]byte{0, 1, 1, 3, 0}, "a", "b")
	// 空 key 上的续期与删除不得创建 key；他人 token 的续期/删除/取锁不得改动锁。
	f.Add([]byte{2, 3, 0, 6, 7, 4, 5}, "a", "b")
	f.Add([]byte{0, 6, 7, 3, 2, 5, 1}, "a", "b")
	f.Add([]byte{4, 2, 3, 0}, "a", "b")
	// 同 token 重发取锁不得重置 TTL，随后刷新与续期才重置。
	f.Add([]byte{0, 0, 1, 2, 3, 0}, "a", "b")
	f.Add([]byte{}, "a", "b")
	f.Fuzz(func(t *testing.T, ops []byte, tokenA, tokenB string) {
		if len(ops) > maxScriptFuzzOps {
			t.Skip("操作序列超过上限")
		}
		if len(tokenA) == 0 || len(tokenB) == 0 ||
			len(tokenA) > maxScriptFuzzToken || len(tokenB) > maxScriptFuzzToken {
			t.Skip("token 长度不在上限内")
		}
		if tokenA == tokenB {
			t.Skip("两个 token 必须不同，否则无法区分误续与误删")
		}

		ctx := t.Context()
		client, key := redisForTest(t)
		const ttl = time.Hour

		var model scriptModel
		for i, op := range ops {
			token := tokenA
			if op>>2&1 == 1 {
				token = tokenB
			}
			beforeExists, beforeValue, beforePTTL := scriptFuzzState(t, ctx, client, key)
			if beforeExists != model.exists || beforeValue != model.value {
				t.Fatalf("第 %d 步执行前状态已偏离模型：模型 exists=%v value=%q，Redis exists=%v value=%q",
					i, model.exists, model.value, beforeExists, beforeValue)
			}

			refreshed := false
			switch op % 4 {
			case 0, 1:
				refresh := op%4 == 1
				want := model.lock(token, refresh)
				reply, err := client.Eval(ctx, lockLuaScript, []string{key}, token, ttl.Milliseconds(), refresh).Text()
				switch {
				case errors.Is(err, redis.Nil):
					if want {
						t.Fatalf("第 %d 步：模型预期 OK，Redis 返回 nil（refresh=%v token=%q）", i, refresh, token)
					}
				case err != nil:
					t.Fatalf("第 %d 步：取锁脚本出错：%v", i, err)
				case reply != "OK":
					t.Fatalf("第 %d 步：取锁脚本回包应为 OK，实际 %q", i, reply)
				case !want:
					t.Fatalf("第 %d 步：模型预期 nil，Redis 返回 OK（refresh=%v token=%q）", i, refresh, token)
				default:
					refreshed = refresh
				}
			case 2:
				want := model.renew(token)
				got, err := client.Eval(ctx, renewLuaScript, []string{key}, token, ttl.Milliseconds()).Int64()
				if err != nil {
					t.Fatalf("第 %d 步：续期脚本出错：%v", i, err)
				}
				if got != want {
					t.Fatalf("第 %d 步：续期回包不符，模型 %d 实际 %d（token=%q）", i, want, got, token)
				}
				refreshed = want == 1
			default:
				want := model.del(token)
				got, err := client.Eval(ctx, delLuaScript, []string{key}, token).Int64()
				if err != nil {
					t.Fatalf("第 %d 步：删除脚本出错：%v", i, err)
				}
				if got != want {
					t.Fatalf("第 %d 步：删除回包不符，模型 %d 实际 %d（token=%q）", i, want, got, token)
				}
			}

			exists, value, pttl := scriptFuzzState(t, ctx, client, key)
			if exists != model.exists || value != model.value {
				t.Fatalf("第 %d 步后状态与模型不一致：模型 exists=%v value=%q，Redis exists=%v value=%q",
					i, model.exists, model.value, exists, value)
			}
			switch {
			case !exists:
				// 删除成功或本就没有 key：不得残留。
			case !beforeExists:
				if pttl <= 0 || pttl > ttl {
					t.Fatalf("第 %d 步：新建锁的 TTL 应落在 (0, %v]，实际 %v", i, ttl, pttl)
				}
			case refreshed:
				if pttl <= ttl/2 || pttl > ttl {
					t.Fatalf("第 %d 步：成功续期/刷新后 TTL 应接近完整时长，实际 %v（ttl=%v）", i, pttl, ttl)
				}
			default:
				if pttl > beforePTTL {
					t.Fatalf("第 %d 步：同 token 重发或失败操作不得重置 TTL，操作前 %v 操作后 %v", i, beforePTTL, pttl)
				}
			}
		}
	})
}
