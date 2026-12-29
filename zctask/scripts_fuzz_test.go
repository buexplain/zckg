package zctask

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/redis/go-redis/v9"
)

// Lua 脚本差分 fuzz：
//   - 权威断言：Redis 命令语义与状态机不变量（stateInvariants，与 testhelpers_test.go 共用一表）；
//   - 第二 oracle：下方进程内参考状态机 refModel，只做差分，报错先分流「实现错」还是「oracle 错」；
//   - ZCTASK_ENGINE_FUZZ=1 才开启 fuzz 目标内的 Redis 差分执行，未设置时按 Redis 门控跳过，
//     普通 go test 只跑种子与已存语料、不主动探索。
//   - 种子：下方 f.Add 的四组字节序列；失败语料落 testdata/fuzz/FuzzScriptInvariants。
//   - 探索命令：ZCTASK_ENGINE_FUZZ=1 go test ./zctask -run '^$' -fuzz FuzzScriptInvariants -fuzztime 30s
//   - 输入空间：最多 32 个操作、ID 限定在 8 个固定 ID 内，不越过文档声明的可信边界。

const (
	opEnqueue uint8 = iota
	opReserve
	opRenew
	opAck
	opFail
	opPromote
	opReclaim
	opReplayDead
	opDeleteDead
	opCount
)

// refModel 是与脚本同源的参考状态机（第二 oracle），刻意与 Lua 实现分开写以便差分。
type refModel struct {
	state    map[string]string // none/ready/delayed/processing/dead
	attempts map[string]int
	max      map[string]int
	tokens   map[string]string
	seq      int
}

func newRefModel() *refModel {
	return &refModel{
		state: make(map[string]string), attempts: make(map[string]int),
		max: make(map[string]int), tokens: make(map[string]string),
	}
}

func (m *refModel) token(id string) string {
	m.seq++
	return fmt.Sprintf("tok-%d", m.seq)
}

func (m *refModel) st(id string) string {
	if s, ok := m.state[id]; ok {
		return s
	}
	return "none"
}

func (m *refModel) apply(op uint8, id string) {
	switch op {
	case opEnqueue:
		if m.st(id) == "none" {
			m.state[id] = "ready"
			m.attempts[id] = 0
			m.max[id] = 3
			delete(m.tokens, id)
		}
	case opReserve:
		if m.st(id) == "ready" {
			m.attempts[id]++
			m.tokens[id] = m.token(id)
			m.state[id] = "processing"
		}
	case opRenew, opAck:
		if op == opAck && m.st(id) == "processing" {
			m.state[id] = "none"
			delete(m.tokens, id)
		}
	case opFail, opReclaim:
		if m.st(id) == "processing" {
			delete(m.tokens, id)
			if m.attempts[id] >= m.max[id] {
				m.state[id] = "dead"
			} else {
				m.state[id] = "delayed"
			}
		}
	case opPromote:
		if m.st(id) == "delayed" {
			m.state[id] = "ready"
		}
	case opReplayDead:
		if m.st(id) == "dead" {
			m.attempts[id] = 0
			delete(m.tokens, id)
			m.state[id] = "ready"
		}
	case opDeleteDead:
		if m.st(id) == "dead" {
			m.state[id] = "none"
			delete(m.tokens, id)
		}
	}
}

// check 是状态机不变量在模型侧的等价断言（第二 oracle 自身也需自洽）。
func (m *refModel) check() error {
	seen := make(map[string]bool)
	for id, st := range m.state {
		if st == "none" {
			continue
		}
		if seen[id] {
			return fmt.Errorf("ID %s 出现多份索引", id)
		}
		seen[id] = true
		if tok := m.tokens[id]; tok != "" && st != "processing" {
			return fmt.Errorf("ID %s 的 token 非空但状态为 %s", id, st)
		}
		if st == "processing" && m.tokens[id] == "" {
			return fmt.Errorf("ID %s 处于 processing 但没有 token", id)
		}
	}
	return nil
}

func fuzzOps(data []byte) []struct {
	op uint8
	id string
} {
	ids := []string{"f0", "f1", "f2", "f3", "f4", "f5", "f6", "f7"}
	ops := make([]struct {
		op uint8
		id string
	}, 0, 32)
	for i := 0; i+1 < len(data) && len(ops) < 32; i += 2 {
		ops = append(ops, struct {
			op uint8
			id string
		}{data[i] % opCount, ids[int(data[i+1])%len(ids)]})
	}
	return ops
}

func FuzzScriptInvariants(f *testing.F) {
	f.Add([]byte{0, 0, 1, 0, 3, 0})
	f.Add([]byte{0, 1, 1, 1, 4, 1, 5, 1, 1, 1, 6, 1})
	f.Add([]byte{0, 2, 1, 2, 4, 2, 7, 2, 1, 2, 3, 2})
	f.Add([]byte{0, 3, 1, 3, 4, 3, 8, 3})

	f.Fuzz(func(t *testing.T, data []byte) {
		ops := fuzzOps(data)
		model := newRefModel()
		if os.Getenv("ZCTASK_ENGINE_FUZZ") != "1" {
			for _, op := range ops {
				model.apply(op.op, op.id)
				if err := model.check(); err != nil {
					t.Fatalf("参考模型不变量失败（先分流 oracle 错还是实现错）: %v", err)
				}
			}
			return
		}
		client := newTestRedis(t)
		q := newTestQueue(t, client)
		ctx := context.Background()
		for _, op := range ops {
			before := model.st(op.id)
			model.apply(op.op, op.id)
			// 只在当前状态下有意义的操作才打到 Redis，避免人为制造索引成员。
			if opMeaningful(op.op, before) {
				applyToRedis(t, ctx, q, op.op, op.id)
			}
			if err := model.check(); err != nil {
				t.Fatalf("参考模型不变量失败: %v", err)
			}
			assertInvariants(t, client, q.keys)
			if err := diffRedisState(model, client, q.keys); err != nil {
				t.Fatalf("差分不一致（先分流实现错/oracle 错再补定向回归）: %v", err)
			}
		}
	})
}

func opMeaningful(op uint8, before string) bool {
	switch op {
	case opEnqueue:
		return before == "none"
	case opReserve:
		return before == "ready"
	case opPromote:
		return before == "delayed"
	case opRenew, opAck, opFail, opReclaim:
		return before == "processing"
	case opReplayDead, opDeleteDead:
		return before == "dead"
	}
	return false
}

func applyToRedis(t *testing.T, ctx context.Context, q *Queue, op uint8, id string) {
	t.Helper()
	s := q.scripts
	tid := TaskID(id)
	var err error
	switch op {
	case opEnqueue:
		err = s.enqueue(ctx, tid, "p", []byte("x"), 0, 3)
	case opReserve:
		_, err = s.reserve(ctx, "tok-"+id, 30000)
	case opRenew:
		_, err = s.renew(ctx, tid, "tok-"+id, 30000)
	case opAck:
		_, err = s.ack(ctx, tid, "tok-"+id)
	case opFail:
		_, err = s.fail(ctx, tid, "tok-"+id, false, "err", 5000, 300000, 1000)
	case opPromote:
		// 人为把 delayed score 调到已到期，等价于到期晋级。
		err = q.client.ZAdd(ctx, q.keys.delayed, redis.Z{Score: 0, Member: id}).Err()
		if err == nil {
			_, err = s.promote(ctx)
		}
	case opReclaim:
		// 人为把 processing score 调到已过期，等价于租约到期回收。
		err = q.client.ZAdd(ctx, q.keys.processing, redis.Z{Score: 0, Member: id}).Err()
		if err == nil {
			_, err = s.reclaim(ctx, 5000, 300000, 1000, "租约过期回收")
		}
	case opReplayDead:
		_, err = s.replayDead(ctx, tid, 0, nil)
	case opDeleteDead:
		_, err = s.deleteDead(ctx, tid)
	}
	if err != nil {
		t.Fatalf("脚本执行失败 op=%d id=%s: %v", op, id, err)
	}
}

func diffRedisState(m *refModel, c redis.UniversalClient, k queueKeys) error {
	ctx := context.Background()
	got := make(map[string]string)
	for _, st := range []struct {
		name string
		key  string
	}{{"ready", k.ready}, {"delayed", k.delayed}, {"processing", k.processing}, {"dead", k.dead}} {
		var ids []string
		var err error
		if st.name == "ready" || st.name == "dead" {
			ids, err = c.LRange(ctx, st.key, 0, -1).Result()
		} else {
			ids, err = c.ZRange(ctx, st.key, 0, -1).Result()
		}
		if err != nil {
			return err
		}
		for _, id := range ids {
			if _, exists := got[id]; exists {
				return fmt.Errorf("Redis 侧 ID %s 出现多份索引", id)
			}
			got[id] = st.name
		}
	}
	for id, want := range m.state {
		if want == "none" {
			continue
		}
		if got[id] != want {
			return fmt.Errorf("ID %s 模型状态 %s、Redis 状态 %s", id, want, got[id])
		}
	}
	for id, st := range got {
		if !strings.HasPrefix(id, "f") {
			continue
		}
		if m.st(id) != st {
			return fmt.Errorf("Redis 多出 ID %s (%s)", id, st)
		}
	}
	return nil
}
