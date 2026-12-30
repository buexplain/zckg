package zctask

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// TestReserveDuplicateAndOrphanBoundaries 验证重复 ready 副本不覆盖 token，孤儿扫描单次不超过 batch。
func TestReserveDuplicateAndOrphanBoundaries(t *testing.T) {
	client := newTestRedis(t)
	ctx := context.Background()
	t.Run("duplicate_ready", func(t *testing.T) {
		q := newTestQueue(t, client)
		id := TaskID("duplicate")
		if err := q.scripts.enqueue(ctx, id, "p", []byte("x"), 0, 3); err != nil {
			t.Fatal(err)
		}
		if err := client.RPush(ctx, q.keys.ready, string(id)).Err(); err != nil {
			t.Fatal(err)
		}
		first, err := q.scripts.reserve(ctx, "first-token", 30000)
		if err != nil || first == nil || first.id != id || first.attempt != 1 {
			t.Fatalf("首次 reserve 不符: %+v %v", first, err)
		}
		second, err := q.scripts.reserve(ctx, "second-token", 30000)
		if err != nil || second != nil {
			t.Fatalf("重复副本不应产生第二个租约: %+v %v", second, err)
		}
		if token := hfields(t, client, q, string(id))[6]; token != "first-token" {
			t.Fatalf("重复副本覆盖了原 token: %v", token)
		}
		if n, err := client.ZCard(ctx, q.keys.processing).Result(); err != nil || n != 1 {
			t.Fatalf("processing 应只有一个成员: %d %v", n, err)
		}
		assertInvariants(t, client, q.keys)
	})

	t.Run("orphan_scan_cap", func(t *testing.T) {
		q := newTestQueue(t, client)
		orphans := batch + 37
		pipe := client.Pipeline()
		for i := 0; i < orphans; i++ {
			pipe.RPush(ctx, q.keys.ready, fmt.Sprintf("orphan-%d", i))
		}
		if _, err := pipe.Exec(ctx); err != nil {
			t.Fatal(err)
		}
		got, err := q.scripts.reserve(ctx, "token", 30000)
		if err != nil || got != nil {
			t.Fatalf("纯孤儿队列应返回空: %+v %v", got, err)
		}
		n, err := client.LLen(ctx, q.keys.ready).Result()
		if err != nil || n != int64(orphans-batch) {
			t.Fatalf("单次 reserve 应扫描 batch=%d 个孤儿，剩余 %d，实际 %d", batch, orphans-batch, n)
		}
		if got, err := q.scripts.reserve(ctx, "token", 30000); err != nil || got != nil {
			t.Fatalf("第二次 reserve 应清完余量并返回空: %+v %v", got, err)
		}
		if n, err := client.LLen(ctx, q.keys.ready).Result(); err != nil || n != 0 {
			t.Fatalf("余量应被下一次调用清理: %d %v", n, err)
		}
		assertInvariants(t, client, q.keys)
	})
}

// TestReclaimOrphanProcessing 验证 processing 孤儿只清索引与残留字段，不写入 delayed/dead。
func TestReclaimOrphanProcessing(t *testing.T) {
	client := newTestRedis(t)
	q := newTestQueue(t, client)
	ctx := context.Background()
	if err := client.ZAdd(ctx, q.keys.processing, redis.Z{Score: 0, Member: "orphan-processing"}).Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.HSet(ctx, q.keys.tasks, "orphan-processing:last_error", "residual").Err(); err != nil {
		t.Fatal(err)
	}
	n, err := q.scripts.reclaim(ctx, 1000, 1000, 1000, "reclaim")
	if err != nil || n != 1 {
		t.Fatalf("reclaim 应扫描 1 条孤儿: %d %v", n, err)
	}
	assertNoFieldResidue(t, client, q, "orphan-processing")
	if n, err := client.ZCard(ctx, q.keys.processing).Result(); err != nil || n != 0 {
		t.Fatalf("processing 应清空: %d %v", n, err)
	}
	if n, err := client.ZCard(ctx, q.keys.delayed).Result(); err != nil || n != 0 {
		t.Fatalf("孤儿不应写入 delayed: %d %v", n, err)
	}
	if n, err := client.LLen(ctx, q.keys.dead).Result(); err != nil || n != 0 {
		t.Fatalf("孤儿不应写入 dead: %d %v", n, err)
	}
	assertInvariants(t, client, q.keys)
}

// TestBackoffSaturation 验证 fail 的指数退避在 cap 处饱和，且重试期间 ID/attempts 保持不变。
func TestBackoffSaturation(t *testing.T) {
	client := newTestRedis(t)
	q := newTestQueue(t, client)
	ctx := context.Background()
	id := TaskID("backoff")
	if err := q.scripts.enqueue(ctx, id, "p", []byte("x"), 0, 10); err != nil {
		t.Fatal(err)
	}
	for attempt := 1; attempt <= 2; attempt++ {
		task, err := q.scripts.reserve(ctx, fmt.Sprintf("token-%d", attempt), 30000)
		if err != nil || task == nil || task.attempt != attempt {
			t.Fatalf("第 %d 次 reserve 不符: %+v %v", attempt, task, err)
		}
		before := time.Now().UnixMilli()
		if ok, err := q.scripts.fail(ctx, id, fmt.Sprintf("token-%d", attempt), false, "retry", 4000, 5000, 1000); err != nil || !ok {
			t.Fatalf("fail: %v %v", ok, err)
		}
		score, err := client.ZScore(ctx, q.keys.delayed, string(id)).Result()
		if err != nil {
			t.Fatal(err)
		}
		want := int64(4000)
		if attempt == 2 {
			want = 5000
		}
		delay := int64(score) - before
		if delay < want-100 || delay > want+200 {
			t.Fatalf("第 %d 次退避=%dms，期望约 %dms", attempt, delay, want)
		}
		if attempt == 1 {
			if err := client.ZAdd(ctx, q.keys.delayed, redis.Z{Score: 0, Member: string(id)}).Err(); err != nil {
				t.Fatal(err)
			}
			if n, err := q.scripts.promote(ctx); err != nil || n != 1 {
				t.Fatalf("promote: %d %v", n, err)
			}
		}
	}
	assertInvariants(t, client, q.keys)
}

// TestSchedulerBatchLimits 验证每节拍 promote/reclaim 各最多 maxBatchesPerTick*batch 条，余量留给下一节拍。
func TestSchedulerBatchLimits(t *testing.T) {
	client := newTestRedis(t)
	q := newTestQueue(t, client)
	ctx := context.Background()
	total := maxBatchesPerTick*batch + 5
	pipe := client.Pipeline()
	for i := 0; i < total; i++ {
		promoteID := fmt.Sprintf("promote-%d", i)
		reclaimID := fmt.Sprintf("reclaim-%d", i)
		pipe.ZAdd(ctx, q.keys.delayed, redis.Z{Score: 0, Member: promoteID})
		pipe.ZAdd(ctx, q.keys.processing, redis.Z{Score: 0, Member: reclaimID})
		pipe.HSet(ctx, q.keys.tasks, promoteID+":type", "p", promoteID+":payload", "x", promoteID+":attempts", 0, promoteID+":max_attempts", 3, promoteID+":created_at", 1, promoteID+":run_at", 1)
		pipe.HSet(ctx, q.keys.tasks, reclaimID+":type", "p", reclaimID+":payload", "x", reclaimID+":attempts", 1, reclaimID+":max_attempts", 3, reclaimID+":created_at", 1, reclaimID+":run_at", 1)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		t.Fatal(err)
	}
	q.runBatches(ctx, "promote", EventPromote, func() (int, error) { return q.scripts.promote(ctx) })
	if n, err := client.LLen(ctx, q.keys.ready).Result(); err != nil || n != int64(maxBatchesPerTick*batch) {
		t.Fatalf("promote 单节拍应推进 %d 条，实际 %d (%v)", maxBatchesPerTick*batch, n, err)
	}
	if n, err := client.ZCard(ctx, q.keys.delayed).Result(); err != nil || n != 5 {
		t.Fatalf("promote 应余 5 条，实际 %d (%v)", n, err)
	}
	q.runBatches(ctx, "reclaim", EventReclaim, func() (int, error) {
		return q.scripts.reclaim(ctx, 1000, 1000, 1000, "test reclaim")
	})
	if n, err := client.ZCard(ctx, q.keys.processing).Result(); err != nil || n != 5 {
		t.Fatalf("reclaim 单节拍应回收 %d 条、余 5 条，实际余 %d (%v)", maxBatchesPerTick*batch, n, err)
	}
	// 注意：reclaim 会把任务写入 delayed，因此此时 delayed 包含 promote 余量 + reclaim 的 1000 条。
	if n, err := client.ZCard(ctx, q.keys.delayed).Result(); err != nil || n != 1005 {
		t.Fatalf("reclaim 后 delayed 应为 1005 条，实际 %d (%v)", n, err)
	}
}

// TestDeadLetterEvictionSingleEvalBounded 验证历史死信远超上限时，单次 EVAL 最多淘汰 batch 条。
func TestDeadLetterEvictionSingleEvalBounded(t *testing.T) {
	client := newTestRedis(t)
	q := newTestQueue(t, client, WithDeadLetterMaxLen(0))
	ctx := context.Background()
	oldCount := 2*batch + 5
	pipe := client.Pipeline()
	for i := 0; i < oldCount; i++ {
		id := TaskID(fmt.Sprintf("old-dead-%d", i))
		pipe.LPush(ctx, q.keys.dead, string(id))
		pipe.HSet(ctx, q.keys.tasks, string(id)+":type", "p", string(id)+":payload", "x", string(id)+":attempts", 1, string(id)+":max_attempts", 1, string(id)+":created_at", 1, string(id)+":run_at", 1, string(id)+":last_error", "old", string(id)+":failed_at", 1)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		t.Fatal(err)
	}
	bounded, err := New(client, q.keyPrefix, WithDeadLetterMaxLen(batch))
	if err != nil {
		t.Fatal(err)
	}
	id := TaskID("new-dead")
	if err := bounded.scripts.enqueue(ctx, id, "p", []byte("x"), 0, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := bounded.scripts.reserve(ctx, "new-token", 30000); err != nil {
		t.Fatal(err)
	}
	if ok, err := bounded.scripts.fail(ctx, id, "new-token", true, "new", 1000, 1000, batch); err != nil || !ok {
		t.Fatalf("fail: %v %v", ok, err)
	}
	wantRemaining := oldCount + 1 - batch
	if n, err := client.LLen(ctx, bounded.keys.dead).Result(); err != nil || n != int64(wantRemaining) {
		t.Fatalf("单次 EVAL 应只淘汰 %d 条，剩余 %d，实际 %d (%v)", batch, wantRemaining, n, err)
	}
	for i := 0; i < batch; i++ {
		assertNoFieldResidue(t, client, bounded, fmt.Sprintf("old-dead-%d", i))
	}
	if n, err := client.HExists(ctx, bounded.keys.tasks, fmt.Sprintf("old-dead-%d:type", batch)).Result(); err != nil || !n {
		t.Fatalf("未被淘汰的记录不应被清理: %v %v", n, err)
	}
}
