package zctask

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestDeadTasksLimitValidation(t *testing.T) {
	q, _, _, _ := newTestQueueWithSeams(t)
	for _, limit := range []int{0, -1} {
		got, err := q.DeadTasks(context.Background(), limit)
		if err == nil || !strings.Contains(err.Error(), "limit 必须 > 0") {
			t.Fatalf("limit=%d 应返回 error，实际 %v", limit, err)
		}
		if got != nil {
			t.Fatalf("limit=%d 失败不应返回切片，实际 %v", limit, got)
		}
	}
}

func TestReplayDeadOptionsValidatedBeforeRedis(t *testing.T) {
	q, fs, _, _ := newTestQueueWithSeams(t)
	for _, opt := range []EnqueueOption{WithDelay(-time.Second), WithMaxAttempts(0)} {
		ok, err := q.ReplayDead(context.Background(), "id-1", opt)
		if err == nil || ok {
			t.Fatalf("非法选项应返回 (false, error)，实际 (%v, %v)", ok, err)
		}
	}
	if fs.count("replayDead") != 0 {
		t.Fatal("非法选项不得调用 Lua、不得误删死信")
	}
	ok, err := q.ReplayDead(context.Background(), "id-1", WithDelay(100*time.Millisecond), WithMaxAttempts(5))
	if err != nil || !ok {
		t.Fatalf("合法选项: %v %v", ok, err)
	}
	args := fs.lastArgs("replayDead")
	if len(args) != 3 || args[1] != int64(100) {
		t.Fatalf("replayDead ARGV 契约不符: %v", args)
	}
	if p, ok := args[2].(*int); !ok || p == nil || *p != 5 {
		t.Fatalf("显式 WithMaxAttempts 应同步更新 max_attempts，实际 %v", args[2])
	}
	if ok, err := q.ReplayDead(context.Background(), "id-1"); err != nil || !ok {
		t.Fatalf("未传 WithMaxAttempts: %v %v", ok, err)
	}
	if p, ok := fs.lastArgs("replayDead")[2].(*int); !ok || p != nil {
		t.Fatalf("未传时不应覆盖 max_attempts，实际 %v", fs.lastArgs("replayDead")[2])
	}
}

func TestDeadTasksRedisIntegration(t *testing.T) {
	client := newTestRedis(t)
	q := newTestQueue(t, client, WithDeadLetterMaxLen(1000))
	ctx := context.Background()

	empty, err := q.DeadTasks(ctx, 10)
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("空列表应返回空切片: %v %v", empty, err)
	}

	// 用 fail(permanent=1) 造 3 条死信，验证「最新在前」与字段完整性。
	ids := make([]TaskID, 3)
	for i := range ids {
		id := TaskID("dead-" + string(rune('a'+i)))
		ids[i] = id
		if err := q.scripts.enqueue(ctx, id, "p:dead", []byte("payload-"+string(rune('a'+i))), 0, 3); err != nil {
			t.Fatal(err)
		}
		task, err := q.scripts.reserve(ctx, "tok-"+string(id), 30000)
		if err != nil || task == nil || task.id != id {
			t.Fatalf("reserve: %+v %v", task, err)
		}
		if ok, err := q.scripts.fail(ctx, id, "tok-"+string(id), true, "原因-"+string(rune('a'+i)),
			5000, 300000, 1000); err != nil || !ok {
			t.Fatalf("fail: %v %v", ok, err)
		}
	}

	dead, err := q.DeadTasks(ctx, 10)
	if err != nil || len(dead) != 3 {
		t.Fatalf("应返回 3 条死信: %v %v", dead, err)
	}
	for i, d := range dead {
		wantID := ids[len(ids)-1-i] // LPUSH 入头 → 最新在前
		if d.ID != wantID || d.Pattern != "p:dead" ||
			string(d.Payload) != "payload-"+string(rune('a'+len(ids)-1-i)) ||
			d.Attempts != 1 || d.MaxAttempts != 3 ||
			d.LastError != "原因-"+string(rune('a'+len(ids)-1-i)) ||
			d.CreatedAt.IsZero() || d.FailedAt.IsZero() {
			t.Fatalf("第 %d 条死信字段错误: %+v", i, d)
		}
	}
	if limited, err := q.DeadTasks(ctx, 2); err != nil || len(limited) != 2 {
		t.Fatalf("limit 上限应生效: %v %v", limited, err)
	}
	assertInvariants(t, client, q.keys)

	// 非死信 ID 不影响活跃任务。
	active := TaskID("active-1")
	if err := q.scripts.enqueue(ctx, active, "p:active", []byte("a"), 0, 3); err != nil {
		t.Fatal(err)
	}
	if ok, err := q.ReplayDead(ctx, active); err != nil || ok {
		t.Fatalf("非死信 ID 的 ReplayDead 应返回 false: %v %v", ok, err)
	}
	if ok, err := q.DeleteDead(ctx, active); err != nil || ok {
		t.Fatalf("非死信 ID 的 DeleteDead 应返回 false: %v %v", ok, err)
	}
	if v := hfields(t, client, q, string(active))[1]; v != "a" {
		t.Fatalf("活跃任务记录不应被改动，实际 %v", v)
	}

	// 重放：attempts 重置、保留 TaskID、WithMaxAttempts 覆盖同步更新字段。
	if ok, err := q.ReplayDead(ctx, ids[0], WithMaxAttempts(7)); err != nil || !ok {
		t.Fatalf("ReplayDead: %v %v", ok, err)
	}
	fields := hfields(t, client, q, string(ids[0]))
	if fields[2] != "0" || fields[3] != "7" || fields[6] != nil || fields[7] != nil || fields[8] != nil {
		t.Fatalf("重放应重置 attempts/覆盖 max_attempts/清残留字段: %v", fields)
	}
	if ok, err := q.DeleteDead(ctx, ids[1]); err != nil || !ok {
		t.Fatalf("DeleteDead: %v %v", ok, err)
	}
	assertNoFieldResidue(t, client, q, string(ids[1]))
	assertInvariants(t, client, q.keys)
}

func TestDeadLetterEvictionBounded(t *testing.T) {
	client := newTestRedis(t)
	q := newTestQueue(t, client, WithDeadLetterMaxLen(2))
	ctx := context.Background()
	k := q.keys

	// 先用「不限」配置造 5 条历史死信，再让上限为 2 的脚本逐次收敛。
	loose, err := New(client, q.keyPrefix, WithDeadLetterMaxLen(0))
	if err != nil {
		t.Fatal(err)
	}
	loose.scripts = newRedisScripts(client, k)
	for i := 0; i < 5; i++ {
		id := TaskID("ev-" + string(rune('a'+i)))
		if err := loose.scripts.enqueue(ctx, id, "p", []byte("x"), 0, 1); err != nil {
			t.Fatal(err)
		}
		if _, err := loose.scripts.reserve(ctx, "tok-"+string(id), 30000); err != nil {
			t.Fatal(err)
		}
		if ok, err := loose.scripts.fail(ctx, id, "tok-"+string(id), true, "boom", 5000, 300000, 0); err != nil || !ok {
			t.Fatalf("fail: %v %v", ok, err)
		}
	}
	if n, err := client.LLen(ctx, k.dead).Result(); err != nil || n != 5 {
		t.Fatalf("历史死信应为 5 条，实际 %d %v", n, err)
	}

	id := TaskID("ev-new")
	if err := q.scripts.enqueue(ctx, id, "p", []byte("x"), 0, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := q.scripts.reserve(ctx, "tok-new", 30000); err != nil {
		t.Fatal(err)
	}
	if ok, err := q.scripts.fail(ctx, id, "tok-new", true, "boom", 5000, 300000, 2); err != nil || !ok {
		t.Fatalf("fail: %v %v", ok, err)
	}
	if n, err := client.LLen(ctx, k.dead).Result(); err != nil || n != 2 {
		t.Fatalf("有界循环应收敛到 deadMaxLen=2，实际 %d %v", n, err)
	}
	// 被淘汰的 4 条记录必须逐项清理干净（5.1 固定 9 个后缀）。
	remaining, err := client.LRange(ctx, k.dead, 0, -1).Result()
	if err != nil {
		t.Fatal(err)
	}
	keep := map[string]bool{}
	for _, r := range remaining {
		keep[r] = true
	}
	for i := 0; i < 5; i++ {
		old := "ev-" + string(rune('a'+i))
		if !keep[old] {
			assertNoFieldResidue(t, client, q, old)
		}
	}
	assertInvariants(t, client, k)
}
