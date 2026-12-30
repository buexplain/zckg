package zctask

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// scriptContract 是 docs/maintainers.md「ARGV 契约」「返回值契约」两表的可执行副本，
// 与 scripts.go 的 typed wrapper 签名及 *Script.lua 的注释锁死在一起。
type scriptContract struct {
	name    string
	argv    []string
	returns string
	params  int // wrapper 参数个数（含 ctx，不含 receiver）
}

// scriptContracts 是 9 个 Lua 脚本契约的单一可执行清单。
var scriptContracts = []scriptContract{
	{"enqueue", []string{"id", "type", "payload", "delayMs", "maxAttempts"}, "nil", 6},
	{"promote", nil, "0 ~ batch 条数", 1},
	{"reserve", []string{"token", "leaseMs"}, "7 项数组 / 空 / Redis 错误原样返回", 3},
	{"renew", []string{"id", "token", "leaseMs"}, "0/1", 4},
	{"ack", []string{"id", "token"}, "0/1", 3},
	{"fail", []string{"id", "token", "permanent", "lastError", "baseMs", "capMs", "deadMaxLen"}, "0/1", 8},
	{"reclaim", []string{"baseMs", "capMs", "deadMaxLen", "reclaimReason"}, "0 ~ batch 条数", 5},
	{"replayDead", []string{"id", "delayMs", "maxAttempts（可选）"}, "0/1", 4},
	{"deleteDead", []string{"id"}, "0/1", 2},
}

// wrapperParamNames 用 AST 读出 scripts.go 中每个 wrapper 的参数名（不含 ctx 与 receiver）。
func wrapperParamNames(t *testing.T) map[string][]string {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), "scripts.go", nil, 0)
	if err != nil {
		t.Fatalf("解析 scripts.go: %v", err)
	}
	out := make(map[string][]string)
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv == nil || fn.Type.Params == nil {
			continue
		}
		if !isRedisScriptsReceiver(fn.Recv) {
			continue
		}
		names := make([]string, 0)
		for _, p := range fn.Type.Params.List {
			for _, n := range p.Names {
				names = append(names, n.Name)
			}
		}
		out[fn.Name.Name] = names
	}
	return out
}

func isRedisScriptsReceiver(recv *ast.FieldList) bool {
	for _, f := range recv.List {
		if star, ok := f.Type.(*ast.StarExpr); ok {
			if id, ok := star.X.(*ast.Ident); ok && id.Name == "redisScripts" {
				return true
			}
		}
	}
	return false
}

func TestScriptSourcesMatchContract(t *testing.T) {
	sources := scriptSources()
	if len(sources) != len(scriptContracts) {
		t.Fatalf("脚本数应为 %d，实际 %d", len(scriptContracts), len(sources))
	}
	for _, c := range scriptContracts {
		t.Run(c.name, func(t *testing.T) {
			src, ok := sources[c.name]
			if !ok || src == "" {
				t.Fatalf("缺少 embed 源 %sScript.lua", c.name)
			}
			if !strings.Contains(src, "-- "+c.name+"：") {
				t.Fatalf("脚本注释应声明脚本名 %s", c.name)
			}
			code := luaCodeOnly(src) // 注释不参与命令结构校验
			if strings.Contains(code, `redis.call("HKEYS"`) || strings.Contains(code, `redis.call("HSCAN"`) {
				t.Fatal("禁止 HKEYS/HSCAN 全表过滤，HDEL 必须按固定 9 个后缀一次传入")
			}
			if strings.Contains(code, `not redis.call("HEXISTS"`) {
				t.Fatal("HEXISTS 返回整数 0/1，Lua 中 0 为真值，必须显式 == 0 判断字段缺失")
			}
			if strings.Contains(code, "local FIELDS") && !strings.Contains(code, "unpack(fs)") {
				t.Fatal("HDEL 应由 FIELDS 拼出后 unpack 一次传入")
			}
			// TIME 只在脚本开头取一次（需要 now 的脚本），且改写成 Unix 毫秒。
			timeCount := strings.Count(code, `redis.call("TIME")`)
			if strings.Contains(code, "local now =") {
				if timeCount != 1 {
					t.Fatalf("脚本开头应只取一次 TIME，实际 %d 次", timeCount)
				}
				if !strings.Contains(code, "local t = redis.call(\"TIME\")") ||
					!strings.Contains(code, "local now = tonumber(t[1]) * 1000") {
					t.Fatal("now 应由 TIME 换算为 Unix 毫秒且全脚本复用")
				}
			} else if timeCount != 0 {
				t.Fatalf("不需要 now 的脚本不应调用 TIME，实际 %d 次", timeCount)
			}
			// KEYS 只用固定 5 个槽位，不动态构造 key。
			if regexp.MustCompile(`KEYS\[[6-9]\]`).MatchString(code) {
				t.Fatal("KEYS 只允许固定 5 个槽位")
			}
		})
	}
}

// luaCodeOnly 去掉 Lua 注释行，便于对实际命令结构做断言。
func luaCodeOnly(src string) string {
	var b strings.Builder
	for _, line := range strings.Split(src, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "--") {
			continue
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}

func TestScriptFieldsMatchLua(t *testing.T) {
	// Lua 的 FIELDS 必须与 keys.go 的 taskFieldSuffixes 完全一致。
	fieldsRe := regexp.MustCompile(`local FIELDS = \{(.*?)\}`)
	quoted := regexp.MustCompile(`"([a-z_]+)"`)
	checked := 0
	for name, src := range scriptSources() {
		m := fieldsRe.FindStringSubmatch(strings.ReplaceAll(src, "\n", " "))
		if m == nil {
			continue
		}
		got := quoted.FindAllStringSubmatch(m[1], -1)
		var fields []string
		for _, g := range got {
			fields = append(fields, g[1])
		}
		if strings.Join(fields, ",") != strings.Join(taskFieldSuffixes, ",") {
			t.Fatalf("%s 的 FIELDS 与 keys.go 固定 9 个后缀不一致: %v", name, fields)
		}
		checked++
	}
	if checked < 5 {
		t.Fatalf("应至少 5 个脚本声明固定 FIELDS，实际 %d", checked)
	}
}

func TestScriptEmbedFilesMatchContract(t *testing.T) {
	body, err := os.ReadFile("scripts.go")
	if err != nil {
		t.Fatalf("读取 scripts.go: %v", err)
	}
	re := regexp.MustCompile(`//go:embed (\w+Script\.lua)`)
	matches := re.FindAllStringSubmatch(string(body), -1)
	if len(matches) != len(scriptContracts) {
		t.Fatalf("embed 文件数应为 %d，实际 %d", len(scriptContracts), len(matches))
	}
	got := make(map[string]bool, len(matches))
	for _, m := range matches {
		got[m[1]] = true
	}
	for _, c := range scriptContracts {
		if !got[c.name+"Script.lua"] {
			t.Fatalf("缺少 %sScript.lua 的 go:embed 声明", c.name)
		}
	}
}

func TestScriptWrappersMatchContract(t *testing.T) {
	names := wrapperParamNames(t)
	for _, c := range scriptContracts {
		t.Run(c.name, func(t *testing.T) {
			got, ok := names[c.name]
			if !ok {
				t.Fatalf("scripts.go 缺少 %s wrapper", c.name)
			}
			if len(got) != c.params {
				t.Fatalf("%s wrapper 入参个数应为 %d，实际 %d (%v)", c.name, c.params, len(got), got)
			}
			if got[0] != "ctx" {
				t.Fatalf("%s wrapper 首参应为 ctx，实际 %v", c.name, got)
			}
			joined := strings.Join(got, ",")
			for _, a := range c.argv {
				arg := strings.SplitN(a, "（", 2)[0]
				if arg == "type" {
					arg = "pattern" // type 是 Go 关键字，wrapper 用 pattern
				}
				if arg != "" && !strings.Contains(joined, arg) {
					t.Fatalf("%s wrapper 入参 %v 未覆盖 ARGV %s", c.name, got, arg)
				}
			}
		})
	}
	var _ scriptRunner = (*redisScripts)(nil) // 编译期锁死 wrapper 集合
}

// TestScriptsRedisIntegration 是 9 个脚本的端到端契约验证（无 Redis 时按门控 Skip）。
func TestScriptsRedisIntegration(t *testing.T) {
	client := newTestRedis(t)
	ctx := context.Background()

	t.Run("enqueue_reserve_renew_ack", func(t *testing.T) {
		q := newTestQueue(t, client)
		s, k := q.scripts, q.keys
		id := TaskID("a-1")
		if err := s.enqueue(ctx, id, "p:a", []byte("raw\x00bytes"), 0, 3); err != nil {
			t.Fatalf("enqueue: %v", err)
		}
		vals := hfields(t, client, q, string(id))
		if vals[0] != "p:a" || vals[1] != "raw\x00bytes" || vals[2] != "0" || vals[3] != "3" {
			t.Fatalf("入队字段错误: %v", vals)
		}
		if vals[6] != nil {
			t.Fatal("reserve 前不应存在 token")
		}
		createdAt, runAt := vals[4].(string), vals[5].(string)
		if createdAt == "" || runAt != createdAt {
			t.Fatalf("created_at/run_at 时间口径错误: %v %v", createdAt, runAt)
		}
		task, err := s.reserve(ctx, "tok-a1", 30000)
		if err != nil || task == nil {
			t.Fatalf("reserve: %v %v", task, err)
		}
		if task.id != id || task.pattern != "p:a" || string(task.payload) != "raw\x00bytes" ||
			task.attempt != 1 || task.maxAttempts != 3 {
			t.Fatalf("reserve 返回值错误: %+v", task)
		}
		if ok, err := s.renew(ctx, id, "tok-a1", 60000); err != nil || !ok {
			t.Fatalf("renew 应成功: %v %v", ok, err)
		}
		if ok, err := s.renew(ctx, id, "wrong-token", 60000); err != nil || ok {
			t.Fatalf("错误 token 的 renew 应返回 0: %v %v", ok, err)
		}
		if ok, err := s.ack(ctx, id, "wrong-token"); err != nil || ok {
			t.Fatalf("错误 token 的 ack 应返回 0: %v %v", ok, err)
		}
		if ok, err := s.ack(ctx, id, "tok-a1"); err != nil || !ok {
			t.Fatalf("ack 应成功: %v %v", ok, err)
		}
		assertNoFieldResidue(t, client, q, string(id))
		assertInvariants(t, client, k)
	})

	t.Run("promote_and_reclaim_migration", func(t *testing.T) {
		q := newTestQueue(t, client)
		s, k := q.scripts, q.keys
		// 过期租约 → 完整迁移（ZREM processing + 清 token）→ delayed → 到期晋级 ready。
		pID := TaskID("p-1")
		if err := s.enqueue(ctx, pID, "p:p", []byte("p"), 0, 3); err != nil {
			t.Fatal(err)
		}
		task, err := s.reserve(ctx, "tok-p1", 1) // 立刻过期的租约
		if err != nil || task == nil || task.id != pID {
			t.Fatalf("reserve 应取到 p-1: %+v %v", task, err)
		}
		time.Sleep(5 * time.Millisecond)
		n, err := s.reclaim(ctx, 5000, 300000, 1000, truncateLastError(reclaimReasonText))
		if err != nil || n == 0 {
			t.Fatalf("reclaim 应回收过期租约: %d %v", n, err)
		}
		if client.ZScore(ctx, k.processing, string(pID)).Err() == nil {
			t.Fatal("回收后 processing 不应残留该 ID")
		}
		fields := hfields(t, client, q, string(pID))
		if fields[6] != nil {
			t.Fatalf("回收后 token 应清空，实际 %v", fields[6])
		}
		if fields[7] != truncateLastError(reclaimReasonText) {
			t.Fatalf("回收原因应写入 last_error，实际 %v", fields[7])
		}
		if ok, err := s.renew(ctx, pID, "tok-p1", 30000); err != nil || ok {
			t.Fatalf("旧持有者 renew 应被拒: %v %v", ok, err)
		}
		if ok, err := s.ack(ctx, pID, "tok-p1"); err != nil || ok {
			t.Fatalf("旧持有者 ack 应被拒: %v %v", ok, err)
		}
		if ok, err := s.fail(ctx, pID, "tok-p1", false, "late", 5000, 300000, 1000); err != nil || ok {
			t.Fatalf("旧持有者 fail 应被拒: %v %v", ok, err)
		}
		// 人为把 delayed score 调到已到期，验证 promote 的 ZREM + RPUSH 入尾。
		if err := client.ZAdd(ctx, k.delayed, redis.Z{Score: 0, Member: string(pID)}).Err(); err != nil {
			t.Fatalf("调整到期时刻: %v", err)
		}
		promoted, err := s.promote(ctx)
		if err != nil || promoted == 0 {
			t.Fatalf("promote 应晋级到期任务: %d %v", promoted, err)
		}
		members, err := client.LRange(ctx, k.ready, 0, -1).Result()
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, m := range members {
			if m == string(pID) {
				found = true
			}
		}
		if !found {
			t.Fatalf("晋级后 ready 应含 p-1，实际 %v", members)
		}
		assertInvariants(t, client, k)
	})

	t.Run("fail_replay_delete", func(t *testing.T) {
		q := newTestQueue(t, client)
		s, k := q.scripts, q.keys
		id := TaskID("f-1")
		if err := s.enqueue(ctx, id, "p:f", []byte("f"), 0, 1); err != nil {
			t.Fatal(err)
		}
		if task, err := s.reserve(ctx, "tok-f1", 30000); err != nil || task == nil {
			t.Fatalf("reserve: %v", task)
		}
		ok, err := s.fail(ctx, id, "tok-f1", false, "含中文的失败原因", 5000, 300000, 1000)
		if err != nil || !ok {
			t.Fatalf("fail: %v %v", ok, err)
		}
		if v := hfields(t, client, q, string(id))[6]; v != nil {
			t.Fatalf("fail 后 token 应清空，实际 %v", v)
		}
		dead, err := q.DeadTasks(ctx, 10)
		if err != nil {
			t.Fatalf("DeadTasks: %v", err)
		}
		found := false
		for _, d := range dead {
			if d.ID == id {
				found = true
				if d.Pattern != "p:f" || d.LastError != "含中文的失败原因" || d.Attempts != 1 {
					t.Fatalf("死信字段错误: %+v", d)
				}
			}
		}
		if !found {
			t.Fatal("fail 后应能在死信列表找到该任务")
		}
		if ok, err := s.replayDead(ctx, id, 0, nil); err != nil || !ok {
			t.Fatalf("replayDead: %v %v", ok, err)
		}
		if v := hfields(t, client, q, string(id))[2]; v != "0" {
			t.Fatalf("重放应重置 attempts，实际 %v", v)
		}
		if ok, err := s.deleteDead(ctx, TaskID("not-in-dead")); err != nil || ok {
			t.Fatalf("非死信 ID 的 deleteDead 应返回 false: %v %v", ok, err)
		}
		assertInvariants(t, client, k)
	})
}

// TestReserveErrorPropagation 锁死 reserve wrapper 不吞真实 Redis 错误。
// 修复前判断顺序为 `errors.Is(err, redis.Nil) || v == nil` 先于 `err != nil`，
// 而 go-redis 出错时 v 恰为 nil，导致连接错误与 context 取消都返回 (nil, nil)，
// scheduler 因而把存储故障当作空队列静默跳过（不记 EventStorageFailure）。
func TestReserveErrorPropagation(t *testing.T) {
	for _, tc := range []struct {
		name     string
		addr     string
		canceled bool
		wantErr  error
	}{
		{name: "connection_error", addr: "127.0.0.1:1"},
		{name: "context_canceled", addr: testRedisAddr(), canceled: true, wantErr: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := redis.NewClient(&redis.Options{Addr: tc.addr, MaxRetries: 0})
			t.Cleanup(func() {
				if err := client.Close(); err != nil {
					t.Errorf("关闭 Redis 客户端: %v", err)
				}
			})
			ctx := context.Background()
			if tc.canceled {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			s := newRedisScripts(client, newQueueKeys("{zctask:test}:reserve_err"))
			task, err := s.reserve(ctx, "tok", 30000)
			if err == nil {
				t.Fatalf("真实 Redis 错误不应被吞成 (nil, nil)，实际 task=%+v", task)
			}
			if errors.Is(err, redis.Nil) {
				t.Fatalf("非 redis.Nil 错误不应归一化为 redis.Nil: %v", err)
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("错误链应包含 %v，实际 %v", tc.wantErr, err)
			}
			if task != nil {
				t.Fatalf("出错时 task 应为 nil，实际 %+v", task)
			}
		})
	}
}

// TestReserveErrorPropagationRedisIntegration 用 WRONGTYPE 验证真实 EVAL 脚本错误原样透传，
// 并以空队列 (nil, nil) 作对照。无 Redis 时按门控 Skip，连通后的错误视为真实失败。
func TestReserveErrorPropagationRedisIntegration(t *testing.T) {
	client := newTestRedis(t)
	ctx := context.Background()
	q := newTestQueue(t, client)

	if task, err := q.scripts.reserve(ctx, "tok-empty", 30000); err != nil || task != nil {
		t.Fatalf("空队列应返回 (nil, nil)，实际 %+v %v", task, err)
	}
	// 让 reserve 脚本读 KEYS[5] 时命中 WRONGTYPE，且 ready 中有条目触发读取。
	if err := client.Set(ctx, q.keys.tasks, "not-a-hash", 0).Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.RPush(ctx, q.keys.ready, "ghost-id").Err(); err != nil {
		t.Fatal(err)
	}
	task, err := q.scripts.reserve(ctx, "tok-wrong", 30000)
	if err == nil || errors.Is(err, redis.Nil) {
		t.Fatalf("WRONGTYPE 应透传真实 Redis 错误，实际 task=%+v err=%v", task, err)
	}
	if !strings.Contains(err.Error(), "WRONGTYPE") {
		t.Fatalf("错误文本应含 WRONGTYPE，实际 %v", err)
	}
	if task != nil {
		t.Fatalf("出错时 task 应为 nil，实际 %+v", task)
	}
}
