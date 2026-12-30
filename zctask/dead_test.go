package zctask

import (
	"context"
	"errors"
	"log/slog"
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

// TestDeadManagementMetrics 验证死信重放/删除的 hit/miss/error 事件。
func TestDeadManagementMetrics(t *testing.T) {
	q, fs, _, _ := newTestQueueWithSeams(t)
	m := newFakeMetrics()
	q.metrics = m
	ctx := context.Background()

	if _, err := q.ReplayDead(ctx, "id-1", WithDelay(-1)); err == nil {
		t.Fatal("非法选项应返回 error")
	}
	fs.replayFn = func() (bool, error) { return true, nil }
	if ok, err := q.ReplayDead(ctx, "id-1"); err != nil || !ok {
		t.Fatalf("ReplayDead hit: %v %v", ok, err)
	}
	fs.replayFn = func() (bool, error) { return false, nil }
	if ok, err := q.ReplayDead(ctx, "id-2"); err != nil || ok {
		t.Fatalf("ReplayDead miss: %v %v", ok, err)
	}
	fs.replayFn = func() (bool, error) { return false, errors.New("redis down") }
	if _, err := q.ReplayDead(ctx, "id-3"); err == nil {
		t.Fatal("ReplayDead 存储失败应返回 error")
	}

	fs.deleteFn = func() (bool, error) { return true, nil }
	if ok, err := q.DeleteDead(ctx, "id-4"); err != nil || !ok {
		t.Fatalf("DeleteDead hit: %v %v", ok, err)
	}
	fs.deleteFn = func() (bool, error) { return false, nil }
	if ok, err := q.DeleteDead(ctx, "id-5"); err != nil || ok {
		t.Fatalf("DeleteDead miss: %v %v", ok, err)
	}
	fs.deleteFn = func() (bool, error) { return false, errors.New("redis down") }
	if _, err := q.DeleteDead(ctx, "id-6"); err == nil {
		t.Fatal("DeleteDead 存储失败应返回 error")
	}

	var replays, deletes []string
	for _, e := range m.list() {
		if e.Labels[LabelQueue] != q.keyPrefix {
			t.Fatalf("缺少 queue label: %+v", e)
		}
		switch e.Name {
		case EventDeadReplay:
			replays = append(replays, e.Labels[LabelOutcome])
		case EventDeadDelete:
			deletes = append(deletes, e.Labels[LabelOutcome])
		}
	}
	wantReplays := []string{OutcomeError, OutcomeHit, OutcomeMiss, OutcomeError}
	wantDeletes := []string{OutcomeHit, OutcomeMiss, OutcomeError}
	if strings.Join(replays, ",") != strings.Join(wantReplays, ",") ||
		strings.Join(deletes, ",") != strings.Join(wantDeletes, ",") {
		t.Fatalf("死信事件 outcome 序列不符: replay=%v delete=%v", replays, deletes)
	}
}

// TestDeadTasksMetrics 验证死信列表查询的 ok/error 事件、两类 Redis 失败的
// EventStorageFailure（stage=deadTasks）计数与日志收敛分离。
func TestDeadTasksMetrics(t *testing.T) {
	client := newTestRedis(t)
	m := newFakeMetrics()
	cl := &captureLogger{}
	q := newTestQueue(t, client, WithMetrics(m))
	q.logger = slog.New(cl.Handler())
	ctx := context.Background()

	// 参数非法：仅 EventDeadList error，不产生存储故障。
	if _, err := q.DeadTasks(ctx, 0); err == nil {
		t.Fatal("limit=0 应返回 error")
	}
	if m.count(EventStorageFailure) != 0 {
		t.Fatalf("参数校验失败不应计入存储故障，实际 %d", m.count(EventStorageFailure))
	}
	// 空列表成功：ok。
	empty, err := q.DeadTasks(ctx, 10)
	if err != nil || len(empty) != 0 {
		t.Fatalf("空列表应返回空切片: %v %v", empty, err)
	}

	// LRange 失败（WRONGTYPE）：EventDeadList error + EventStorageFailure。
	if err := client.Set(ctx, q.keys.dead, "wrong", 0).Err(); err != nil {
		t.Fatal(err)
	}
	if _, err := q.DeadTasks(ctx, 10); err == nil {
		t.Fatal("dead key 类型错误应返回 error")
	}
	// pipeline HMGET 失败（WRONGTYPE）：再次双埋点。
	if err := client.Del(ctx, q.keys.dead).Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.LPush(ctx, q.keys.dead, "id-missing").Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.Set(ctx, q.keys.tasks, "wrong", 0).Err(); err != nil {
		t.Fatal(err)
	}
	if _, err := q.DeadTasks(ctx, 10); err == nil {
		t.Fatal("tasks key 类型错误应返回 error")
	}
	// 恢复成功路径。
	if err := client.Del(ctx, q.keys.dead, q.keys.tasks).Err(); err != nil {
		t.Fatal(err)
	}
	if _, err := q.DeadTasks(ctx, 10); err != nil {
		t.Fatal(err)
	}

	var listOutcomes []string
	for _, e := range m.list() {
		if e.Labels[LabelQueue] != q.keyPrefix {
			t.Fatalf("缺少 queue label: %+v", e)
		}
		if e.Name == EventDeadList {
			if e.Count != 1 {
				t.Fatalf("EventDeadList Count 应为 1，实际 %d", e.Count)
			}
			listOutcomes = append(listOutcomes, e.Labels[LabelOutcome])
		}
		if e.Name == EventStorageFailure && e.Labels[LabelStage] != "deadTasks" {
			t.Fatalf("EventStorageFailure stage 应为 deadTasks，实际 %+v", e)
		}
	}
	want := []string{OutcomeError, OutcomeOK, OutcomeError, OutcomeError, OutcomeOK}
	if strings.Join(listOutcomes, ",") != strings.Join(want, ",") {
		t.Fatalf("EventDeadList outcome 序列不符: %v，期望 %v", listOutcomes, want)
	}
	if got := m.count(EventStorageFailure); got != 2 {
		t.Fatalf("两类 Redis 失败应各计 1 次 EventStorageFailure，实际 %d", got)
	}
	if got := cl.Count(slog.LevelError); got != 1 {
		t.Fatalf("同阶段故障日志应收敛为 1 条 ERROR，实际 %d", got)
	}
}

// TestDeadTasksStageRecovery 锁死死信列表阶段的收敛状态可恢复：
// 失败后成功必须清除 active 标记，再次失败必须重新记 ERROR。
// 依赖 Redis：默认 127.0.0.1:6379（ZCTASK_TEST_REDIS_ADDR 可覆盖），不可达时 t.Skip。
func TestDeadTasksStageRecovery(t *testing.T) {
	client := newTestRedis(t)
	cl := &captureLogger{}
	q := newTestQueue(t, client)
	q.logger = slog.New(cl.Handler())
	ctx := context.Background()

	// LRange 失败（WRONGTYPE）：首次记 ERROR 并置收敛标记。
	if err := client.Set(ctx, q.keys.dead, "wrong", 0).Err(); err != nil {
		t.Fatal(err)
	}
	if _, err := q.DeadTasks(ctx, 10); err == nil {
		t.Fatal("dead key 类型错误应返回 error")
	}
	if cl.Count(slog.LevelError) != 1 {
		t.Fatalf("首次失败应记 1 条 ERROR，实际 %d", cl.Count(slog.LevelError))
	}
	if !q.failures.active["deadTasks"] {
		t.Fatal("失败后应置 deadTasks 收敛标记")
	}

	// 成功路径必须过 reportRedis(nil)：清除标记并记恢复 INFO。
	if err := client.Del(ctx, q.keys.dead).Err(); err != nil {
		t.Fatal(err)
	}
	if _, err := q.DeadTasks(ctx, 10); err != nil {
		t.Fatalf("恢复后应成功: %v", err)
	}
	if q.failures.active["deadTasks"] {
		t.Fatal("成功后应清除 deadTasks 收敛标记，否则该阶段后续故障被永久静默")
	}
	if cl.Count(slog.LevelInfo) != 1 {
		t.Fatalf("恢复应记 1 条 INFO，实际 %d\n%s", cl.Count(slog.LevelInfo), cl.String())
	}

	// 再次失败必须重新记 ERROR（回归锁死：修复前此处为 0）。
	if err := client.Set(ctx, q.keys.dead, "wrong", 0).Err(); err != nil {
		t.Fatal(err)
	}
	if _, err := q.DeadTasks(ctx, 10); err == nil {
		t.Fatal("dead key 类型错误应返回 error")
	}
	if cl.Count(slog.LevelError) != 2 {
		t.Fatalf("恢复后再次失败应重新记 ERROR，实际 %d\n%s", cl.Count(slog.LevelError), cl.String())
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
	// 被淘汰的 4 条记录必须逐项清理干净（固定 9 个字段后缀）。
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
