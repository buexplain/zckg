// 本文件是 LocalLock 的模糊测试目标：种子、不变量与探索命令写在各目标注释中。
// 普通 go test 只跑种子与 testdata/fuzz 下已存语料；探索需单独加 -fuzz。
// 两个目标都是纯进程内执行，不需要 Redis，也不受环境变量门控：
//
//	go test ./zclock -run '^$' -fuzz '^FuzzNewLocalLockValidation$' -fuzztime=10s
//	go test ./zclock -run '^$' -fuzz '^FuzzLocalLeaseStoreAgainstModel$' -fuzztime=10s

package zclock

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	// maxLocalStoreFuzzOps 限制单轮租约存储差分的操作数，避免模糊输入放大成性能压力。
	maxLocalStoreFuzzOps = 64
	// localStoreFuzzTTL 固定租约 TTL 为 1h：保证清理定时器在单轮探索期间不会自然触发，
	// 过期分支由 force-expire 操作显式制造，避免真实时间引入不确定性。
	localStoreFuzzTTL = time.Hour
	// localStoreFuzzForeignToken 与 tryCreate 生成的 uuid 不可能相同，用于覆盖 token 不匹配分支。
	localStoreFuzzForeignToken = "foreign-token"
)

// FuzzNewLocalLockValidation 验证构造期校验契约：
//   - key 为空或 ttl < MinTTL 时必须 panic，且 panic 原因带对应关键字；
//   - 其余输入不得 panic，并原样保存 key 与 ttl、采用默认 maxHold，
//     且不启动任何持锁周期、不在注册表中创建租约条目。
func FuzzNewLocalLockValidation(f *testing.F) {
	f.Add("k", int64(time.Second))
	f.Add("", int64(time.Second))
	f.Add("k", int64(MinTTL))
	f.Add("k", int64(MinTTL-time.Nanosecond))
	f.Add("k", int64(0))
	f.Add("k", int64(-time.Second))
	f.Fuzz(func(t *testing.T, key string, ttlNs int64) {
		ttl := time.Duration(ttlNs)
		var lock *LocalLock
		var recovered any
		func() {
			defer func() { recovered = recover() }()
			lock = NewLocalLock(key, ttl)
		}()

		wantPanic := key == "" || ttl < MinTTL
		switch {
		case wantPanic && recovered == nil:
			t.Fatalf("非法参数应 panic：key=%q ttl=%v", key, ttl)
		case !wantPanic && recovered != nil:
			t.Fatalf("合法参数不应 panic：key=%q ttl=%v panic=%v", key, ttl, recovered)
		}
		if !wantPanic {
			if lock.key != key || lock.ttl != ttl {
				t.Fatalf("构造期应原样保存 key 与 ttl：key=%q ttl=%v got key=%q ttl=%v", key, ttl, lock.key, lock.ttl)
			}
			if lock.maxHold != maxHoldTimeout {
				t.Fatalf("构造期应采用默认 maxHold=%v：got %v", maxHoldTimeout, lock.maxHold)
			}
			if lock.status || lock.id != "" || lock.lost != nil || lock.watchdogDone != nil ||
				lock.stopWatchdog != nil || lock.markLost != nil || lock.releasedByCaller != nil {
				t.Fatalf("构造期不得启动持锁周期：status=%v id=%q lost=%v done=%v stop=%v markLost=%v released=%v",
					lock.status, lock.id, lock.lost, lock.watchdogDone,
					lock.stopWatchdog != nil, lock.markLost != nil, lock.releasedByCaller != nil)
			}
			if localLeaseExistsForTest(key) {
				t.Fatalf("构造期不得在注册表中创建 key=%q 的租约", key)
			}
			return
		}

		message, ok := recovered.(string)
		if !ok {
			t.Fatalf("panic 原因应为字符串，实际 %T：%v", recovered, recovered)
		}
		want := "is less than MinTTL"
		if key == "" {
			want = "key must not be empty"
		}
		if !strings.Contains(message, want) {
			t.Fatalf("panic 原因应包含 %q，实际 %q", want, message)
		}
	})
}

type localStoreFuzzState uint8

const (
	localStoreAbsent localStoreFuzzState = iota
	localStoreLive
	localStoreExpired
)

type localStoreFuzzModel struct {
	state localStoreFuzzState
	token string
}

type localStoreFuzzSnapshot struct {
	exists    bool
	token     string
	notify    chan struct{}
	expiresAt time.Time
}

// localStoreFuzzByte 把操作码、key 下标与 token 选择编码进单字节，种子与模糊输入共用同一编码。
func localStoreFuzzByte(op, keyIdx, useCurrent byte) byte {
	return (op % 5) | ((keyIdx & 1) << 3) | ((useCurrent & 1) << 4)
}

const (
	localStoreOpTryCreate byte = iota
	localStoreOpRenew
	localStoreOpDelete
	localStoreOpPTTL
	localStoreOpForceExpire
)

func snapshotLocalStoreFuzz(key string) localStoreFuzzSnapshot {
	shard := localLeaseStore.shard(key)
	shard.mu.Lock()
	defer shard.mu.Unlock()
	entry, ok := shard.entries[key]
	if !ok {
		return localStoreFuzzSnapshot{}
	}
	return localStoreFuzzSnapshot{
		exists:    true,
		token:     entry.token,
		notify:    entry.notify,
		expiresAt: entry.expiresAt,
	}
}

// forceExpireLocalStoreFuzz 在分片锁内把租约到期时间改到过去，模拟时间流逝，不触发清理定时器。
func forceExpireLocalStoreFuzz(key string) bool {
	shard := localLeaseStore.shard(key)
	shard.mu.Lock()
	defer shard.mu.Unlock()
	entry, ok := shard.entries[key]
	if !ok {
		return false
	}
	entry.expiresAt = time.Now().Add(-time.Millisecond)
	return true
}

func requireLocalStoreNotifyClosed(t *testing.T, ch chan struct{}, context string) {
	t.Helper()
	if ch == nil {
		t.Fatalf("%s：缺少通知通道", context)
	}
	select {
	case <-ch:
	default:
		t.Fatalf("%s：通知通道应已关闭", context)
	}
}

func requireLocalStoreNotifyOpen(t *testing.T, ch chan struct{}, context string) {
	t.Helper()
	if ch == nil {
		t.Fatalf("%s：缺少通知通道", context)
	}
	select {
	case <-ch:
		t.Fatalf("%s：通知通道不应关闭", context)
	default:
	}
}

func requireLocalStoreModelMatches(t *testing.T, key string, model localStoreFuzzModel) {
	t.Helper()
	snap := snapshotLocalStoreFuzz(key)
	switch model.state {
	case localStoreAbsent:
		if snap.exists {
			t.Fatalf("key %q 应不存在租约，实际 token=%q", key, snap.token)
		}
	case localStoreLive:
		if !snap.exists || snap.token != model.token || !time.Now().Before(snap.expiresAt) {
			t.Fatalf("key %q 应持有未过期租约 token=%q，实际 exists=%v token=%q expiresAt=%v",
				key, model.token, snap.exists, snap.token, snap.expiresAt)
		}
	case localStoreExpired:
		if !snap.exists || snap.token != model.token || time.Now().Before(snap.expiresAt) {
			t.Fatalf("key %q 应持有已过期租约 token=%q，实际 exists=%v token=%q expiresAt=%v",
				key, model.token, snap.exists, snap.token, snap.expiresAt)
		}
	}
}

// FuzzLocalLeaseStoreAgainstModel 用 Go 参考模型对进程内租约注册表做差分。
// 每个输入字节编码一次操作（低 3 位操作码：tryCreate / renew / delete / pttl / force-expire；
// 第 3 位选 key；第 4 位选使用当前 token 还是外来 token），逐步比对注册表归属与通知通道状态。
// 不变量：
//   - tryCreate 仅在无有效租约时成功并写入新 token；竞争失败返回当前租约的 notify 通道；
//   - 过期租约被 tryCreate 替换或被 renew / pttl 清理时关闭旧通知通道；
//   - renew / delete 先校验 token：不匹配时不续期、不删除、不关闭通知通道；
//   - renew 绝不创建租约，也绝不续期已过期租约；delete 对已过期但 token 匹配的租约仍生效；
//   - pttl 对不存在/已过期返回 0，live 返回 (0, ttl] 内的剩余时间；
//   - 每轮结束清理后注册表无残留，被清理条目的通知通道已关闭。
//
// 输入上限：单轮最多 maxLocalStoreFuzzOps 次操作；TTL 固定 1h，过期由 force-expire 显式制造，
// 避免真实时间与清理定时器引入不确定性。
func FuzzLocalLeaseStoreAgainstModel(f *testing.F) {
	op := localStoreFuzzByte
	f.Add([]byte{
		op(localStoreOpTryCreate, 0, 0),
		op(localStoreOpRenew, 0, 1),
		op(localStoreOpPTTL, 0, 0),
		op(localStoreOpDelete, 0, 1),
	})
	f.Add([]byte{
		op(localStoreOpTryCreate, 0, 0),
		op(localStoreOpRenew, 0, 0),
		op(localStoreOpDelete, 0, 0),
		op(localStoreOpForceExpire, 0, 0),
		op(localStoreOpTryCreate, 0, 0),
		op(localStoreOpPTTL, 0, 0),
		op(localStoreOpDelete, 0, 1),
	})
	f.Add([]byte{
		op(localStoreOpTryCreate, 0, 0),
		op(localStoreOpForceExpire, 0, 0),
		op(localStoreOpRenew, 0, 1),
		op(localStoreOpRenew, 0, 0),
		op(localStoreOpPTTL, 0, 0),
	})
	f.Add([]byte{
		op(localStoreOpTryCreate, 0, 0),
		op(localStoreOpForceExpire, 0, 0),
		op(localStoreOpDelete, 0, 0),
		op(localStoreOpDelete, 0, 1),
	})
	f.Add([]byte{
		op(localStoreOpTryCreate, 0, 0),
		op(localStoreOpTryCreate, 1, 0),
		op(localStoreOpDelete, 0, 1),
		op(localStoreOpTryCreate, 0, 0),
	})
	f.Add([]byte{
		op(localStoreOpTryCreate, 0, 0),
		op(localStoreOpForceExpire, 0, 0),
		op(localStoreOpTryCreate, 1, 0),
		op(localStoreOpPTTL, 0, 0),
		op(localStoreOpTryCreate, 0, 0),
	})
	f.Fuzz(func(t *testing.T, ops []byte) {
		keys := [2]string{"zclock:fuzz:localstore:a", "zclock:fuzz:localstore:b"}
		t.Cleanup(func() {
			deleteLocalLeaseForTest(keys[0])
			deleteLocalLeaseForTest(keys[1])
		})
		for _, key := range keys {
			deleteLocalLeaseForTest(key)
		}

		var models [2]localStoreFuzzModel
		if len(ops) > maxLocalStoreFuzzOps {
			ops = ops[:maxLocalStoreFuzzOps]
		}
		for step, b := range ops {
			opCode := b % 5
			keyIdx := int((b >> 3) & 1)
			useCurrent := (b>>4)&1 == 1
			key := keys[keyIdx]
			model := &models[keyIdx]
			requireLocalStoreModelMatches(t, key, *model)
			before := snapshotLocalStoreFuzz(key)

			switch opCode {
			case localStoreOpTryCreate:
				token, wait, ok := localLeaseStore.tryCreate(key, time.Now(), localStoreFuzzTTL)
				if model.state == localStoreLive {
					if ok || token != "" || wait == nil {
						t.Fatalf("step %d: 已持有未过期租约时 tryCreate 应竞争失败，ok=%v token=%q wait=%v",
							step, ok, token, wait)
					}
					if wait != before.notify {
						t.Fatalf("step %d: 竞争失败应返回当前租约的 notify 通道", step)
					}
					break
				}
				if !ok || token == "" || wait != nil {
					t.Fatalf("step %d: 无有效租约时 tryCreate 应成功，ok=%v token=%q wait=%v",
						step, ok, token, wait)
				}
				if before.exists {
					requireLocalStoreNotifyClosed(t, before.notify, "step "+strconv.Itoa(step)+": 替换过期租约")
					if token == before.token {
						t.Fatalf("step %d: 新周期必须生成新的 token，仍为 %q", step, token)
					}
				}
				model.state = localStoreLive
				model.token = token

			case localStoreOpRenew:
				tok := localStoreFuzzForeignToken
				if useCurrent && model.token != "" {
					tok = model.token
				}
				got := localLeaseStore.renew(key, tok, localStoreFuzzTTL)
				switch {
				case model.state == localStoreLive && model.token == tok:
					if got != 1 {
						t.Fatalf("step %d: 持有者续期应成功返回 1，实际 %d", step, got)
					}
					requireLocalStoreNotifyOpen(t, before.notify, "step "+strconv.Itoa(step)+": 续期成功")
				case model.state == localStoreLive:
					if got != 0 {
						t.Fatalf("step %d: token 不匹配时续期应返回 0，实际 %d", step, got)
					}
					requireLocalStoreNotifyOpen(t, before.notify, "step "+strconv.Itoa(step)+": 续期失败")
				case model.state == localStoreExpired && model.token == tok:
					if got != 0 {
						t.Fatalf("step %d: 已过期租约续期应返回 0，实际 %d", step, got)
					}
					requireLocalStoreNotifyClosed(t, before.notify, "step "+strconv.Itoa(step)+": 清理过期租约")
					model.state = localStoreAbsent
					model.token = ""
				case model.state == localStoreExpired:
					if got != 0 {
						t.Fatalf("step %d: token 不匹配的过期租约续期应返回 0，实际 %d", step, got)
					}
					requireLocalStoreNotifyOpen(t, before.notify, "step "+strconv.Itoa(step)+": 不匹配续期")
				default:
					if got != 0 {
						t.Fatalf("step %d: 租约不存在时续期应返回 0，实际 %d", step, got)
					}
				}

			case localStoreOpDelete:
				tok := localStoreFuzzForeignToken
				if useCurrent && model.token != "" {
					tok = model.token
				}
				localLeaseStore.delete(key, tok)
				if model.state != localStoreAbsent && model.token == tok {
					requireLocalStoreNotifyClosed(t, before.notify, "step "+strconv.Itoa(step)+": 按 token 删除")
					model.state = localStoreAbsent
					model.token = ""
				} else if before.exists {
					requireLocalStoreNotifyOpen(t, before.notify, "step "+strconv.Itoa(step)+": 删除未命中")
				}

			case localStoreOpPTTL:
				remaining := localLeaseStore.pttl(key)
				switch model.state {
				case localStoreLive:
					if remaining <= 0 || remaining > localStoreFuzzTTL {
						t.Fatalf("step %d: 未过期租约 PTTL 应落在 (0, %v]，实际 %v",
							step, localStoreFuzzTTL, remaining)
					}
				case localStoreExpired:
					if remaining != 0 {
						t.Fatalf("step %d: 已过期租约 PTTL 应返回 0，实际 %v", step, remaining)
					}
					requireLocalStoreNotifyClosed(t, before.notify, "step "+strconv.Itoa(step)+": PTTL 清理过期租约")
					model.state = localStoreAbsent
					model.token = ""
				default:
					if remaining != 0 {
						t.Fatalf("step %d: 租约不存在时 PTTL 应返回 0，实际 %v", step, remaining)
					}
				}

			case localStoreOpForceExpire:
				switch model.state {
				case localStoreAbsent:
					if forceExpireLocalStoreFuzz(key) {
						t.Fatalf("step %d: 租约不存在时不应有可强制过期的条目", step)
					}
				default:
					if !forceExpireLocalStoreFuzz(key) {
						t.Fatalf("step %d: 未找到应存在的租约条目", step)
					}
					requireLocalStoreNotifyOpen(t, before.notify, "step "+strconv.Itoa(step)+": 强制过期")
					model.state = localStoreExpired
				}
			}
			requireLocalStoreModelMatches(t, key, *model)
		}

		for _, key := range keys {
			before := snapshotLocalStoreFuzz(key)
			deleteLocalLeaseForTest(key)
			if snapshotLocalStoreFuzz(key).exists {
				t.Fatalf("收尾清理后 key %q 仍有租约残留", key)
			}
			if before.exists {
				requireLocalStoreNotifyClosed(t, before.notify, "收尾清理 key "+key)
			}
		}
	})
}
