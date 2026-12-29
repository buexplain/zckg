package integration

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/buexplain/zckg/zctask"
	"github.com/redis/go-redis/v9"
)

// TestEndToEndLeaseReclaim 验证旧持有者失租约、新持有者接管，以及旧 token 的迟到确认不破坏任务。
func TestEndToEndLeaseReclaim(t *testing.T) {
	client := testRedis(t)
	q1, prefix := newQueue(t, client,
		zctask.WithPollInterval(time.Hour), // 禁止 q1 自主回收，模拟失联消费者
		zctask.WithLease(2*time.Second),    // 看门狗首次续期前给 q2 留出确定性回收窗口
		zctask.WithRetryBackoff(20*time.Millisecond, 20*time.Millisecond))
	lost := make(chan error, 1)
	if err := q1.Handle(&integrationTask{pattern: "e2e:lease", handle: func(ctx context.Context, _ zctask.TaskInfo) error {
		<-ctx.Done()
		lost <- context.Cause(ctx)
		return ctx.Err()
	}}); err != nil {
		t.Fatal(err)
	}
	id, err := q1.Enqueue(context.Background(), &integrationTask{pattern: "e2e:lease", payload: "lease"}, zctask.WithMaxAttempts(3))
	if err != nil {
		t.Fatal(err)
	}
	run1 := startConsumer(t, q1)
	waitFor(t, 3*time.Second, func() bool {
		n, err := client.ZCard(context.Background(), prefix+":tq:processing").Result()
		return err == nil && n == 1
	})

	q2, err := zctask.New(client, prefix,
		zctask.WithPollInterval(10*time.Millisecond),
		zctask.WithLease(zctask.MinLease),
		zctask.WithRetryBackoff(20*time.Millisecond, 20*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	handled := make(chan zctask.TaskInfo, 1)
	var attempts atomic.Int32
	if err := q2.Handle(&integrationTask{pattern: "e2e:lease", handle: func(_ context.Context, info zctask.TaskInfo) error {
		attempts.Add(1)
		handled <- info
		return nil
	}}); err != nil {
		t.Fatal(err)
	}
	run2 := startConsumer(t, q2)

	// 直接把租约分数改为已过期，等价于消费者失联后 Redis 侧租约到期。
	if err := client.ZAdd(context.Background(), prefix+":tq:processing", redis.Z{Score: 0, Member: string(id)}).Err(); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-handled:
		if got.ID != id || got.Attempt != 2 || got.MaxAttempts != 3 {
			t.Fatalf("接管任务信息不符: %+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("过期租约未被新消费者回收并执行")
	}
	select {
	case cause := <-lost:
		if !errors.Is(cause, zctask.ErrLeaseLost) {
			t.Fatalf("旧持有者取消原因应为 ErrLeaseLost，实际 %v", cause)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("旧持有者未因续期返回 0 而失租约")
	}
	if attempts.Load() != 1 {
		t.Fatalf("同一任务在新持有者处应只成功执行一次，实际 %d", attempts.Load())
	}
	waitFor(t, 3*time.Second, func() bool { return queueEmpty(client, prefix) })
	if err := run1.stop(t); err != nil {
		t.Fatal(err)
	}
	if err := run2.stop(t); err != nil {
		t.Fatal(err)
	}
}

// TestEndToEndReclaimExhausted 验证失联消费者在 attempts 已耗尽时由 reclaim 直接写入死信。
func TestEndToEndReclaimExhausted(t *testing.T) {
	client := testRedis(t)
	q1, prefix := newQueue(t, client, zctask.WithPollInterval(time.Hour), zctask.WithLease(2*time.Second))
	lost := make(chan error, 1)
	if err := q1.Handle(&integrationTask{pattern: "e2e:reclaim-dead", handle: func(ctx context.Context, _ zctask.TaskInfo) error {
		<-ctx.Done()
		lost <- context.Cause(ctx)
		return ctx.Err()
	}}); err != nil {
		t.Fatal(err)
	}
	id, err := q1.Enqueue(context.Background(), &integrationTask{pattern: "e2e:reclaim-dead", payload: "x"}, zctask.WithMaxAttempts(1))
	if err != nil {
		t.Fatal(err)
	}
	run1 := startConsumer(t, q1)
	waitFor(t, 3*time.Second, func() bool {
		n, err := client.ZCard(context.Background(), prefix+":tq:processing").Result()
		return err == nil && n == 1
	})

	q2, err := zctask.New(client, prefix, zctask.WithPollInterval(10*time.Millisecond), zctask.WithLease(zctask.MinLease))
	if err != nil {
		t.Fatal(err)
	}
	if err := q2.Handle(&integrationTask{pattern: "e2e:reclaim-dead"}); err != nil {
		t.Fatal(err)
	}
	run2 := startConsumer(t, q2)
	if err := client.ZAdd(context.Background(), prefix+":tq:processing", redis.Z{Score: 0, Member: string(id)}).Err(); err != nil {
		t.Fatal(err)
	}
	var dead []zctask.DeadTask
	waitFor(t, 5*time.Second, func() bool {
		var err error
		dead, err = q2.DeadTasks(context.Background(), 10)
		return err == nil && len(dead) == 1
	})
	if dead[0].ID != id || dead[0].Attempts != 1 || dead[0].MaxAttempts != 1 {
		t.Fatalf("回收耗尽死信字段不符: %+v", dead[0])
	}
	if dead[0].LastError == "" {
		t.Fatal("回收耗尽死信应记录回收原因")
	}
	select {
	case cause := <-lost:
		if !errors.Is(cause, zctask.ErrLeaseLost) {
			t.Fatalf("取消原因应为 ErrLeaseLost，实际 %v", cause)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("旧持有者未收到失租约取消")
	}
	if err := run1.stop(t); err != nil {
		t.Fatal(err)
	}
	if err := run2.stop(t); err != nil {
		t.Fatal(err)
	}
}
