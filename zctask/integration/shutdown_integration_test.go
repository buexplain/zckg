package integration

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/buexplain/zckg/zcquit"
	"github.com/buexplain/zckg/zctask"
	"github.com/redis/go-redis/v9"
)

// TestZcquitEndToEndExit 是 9.2 场景 9 的 zcquit 接线端到端验证：
// level 0 等 Run 返回，level 1 才关资源；Shutdown 全局只触发一次，故本包只此一处使用。
func TestZcquitEndToEndExit(t *testing.T) {
	client := testRedis(t)
	q, prefix := newQueue(t, client,
		zctask.WithShutdownTimeout(2*time.Second), zctask.WithPollInterval(50*time.Millisecond))
	if err := q.Handle(&pingTask{}); err != nil {
		t.Fatalf("注册处理器: %v", err)
	}
	if _, err := q.Enqueue(context.Background(), &pingTask{N: 1}); err != nil {
		t.Fatalf("投递: %v", err)
	}

	runDone := make(chan struct{})
	var runErr error
	go func() {
		defer close(runDone)
		runErr = q.Run(zcquit.GetCtx())
	}()
	waitUntil(t, func() bool {
		return client.LLen(context.Background(), prefix+":tq:ready").Val() == 0 &&
			client.HLen(context.Background(), prefix+":tq:tasks").Val() == 0
	}, 5*time.Second)

	level1Done := make(chan struct{})
	zcquit.AddSigHandler(0, func(os.Signal) { <-runDone })
	zcquit.AddSigHandler(1, func(os.Signal) { close(level1Done) })
	listenDone := make(chan struct{})
	go func() {
		zcquit.Listen()
		close(listenDone)
	}()

	zcquit.Shutdown()
	select {
	case <-runDone:
	case <-time.After(10 * time.Second):
		t.Fatal("zcquit 取消后 Run 未在上界内返回")
	}
	select {
	case <-listenDone:
	case <-time.After(5 * time.Second):
		t.Fatal("zcquit.Listen 未返回")
	}
	if runErr != nil {
		t.Fatalf("正常排空应返回 nil，实际 %v", runErr)
	}
	select {
	case <-level1Done:
	default:
		t.Fatal("level 1 应在 level 0 之后执行")
	}
}

// TestNoBackgroundRedisCallsAfterRun 用命令计数验证「Run 返回后无后台 Redis 调用」，
// 观测窗口覆盖 PollInterval + C（调用方显式触发的同步 API 不受限）。
func TestNoBackgroundRedisCallsAfterRun(t *testing.T) {
	client := testRedis(t)
	counter := &commandCounter{}
	client.AddHook(counter)
	q, _ := newQueue(t, client,
		zctask.WithPollInterval(50*time.Millisecond), zctask.WithShutdownTimeout(2*time.Second))
	if err := q.Handle(&pingTask{}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan struct{})
	var runErr error
	go func() {
		defer close(runDone)
		runErr = q.Run(ctx)
	}()
	waitUntil(t, func() bool { return counter.load() > 0 }, 3*time.Second)
	cancel()
	select {
	case <-runDone:
	case <-time.After(10 * time.Second):
		t.Fatal("Run 未在收口上界内返回")
	}
	if runErr != nil {
		t.Fatalf("正常排空应返回 nil，实际 %v", runErr)
	}
	before := counter.load()
	time.Sleep(5*time.Second + 200*time.Millisecond) // ≥ PollInterval + C
	if after := counter.load(); after != before {
		t.Fatalf("Run 返回后仍有后台 Redis 调用：%d → %d", before, after)
	}
}

// TestCrossInstancesShareQueue 验证同前缀多实例并发消费不产生重复租约与残留。
func TestCrossInstancesShareQueue(t *testing.T) {
	client := testRedis(t)
	q1, prefix := newQueue(t, client,
		zctask.WithPollInterval(50*time.Millisecond), zctask.WithShutdownTimeout(2*time.Second))
	q2, err := zctask.New(client, prefix,
		zctask.WithPollInterval(50*time.Millisecond), zctask.WithShutdownTimeout(2*time.Second))
	if err != nil {
		t.Fatalf("构造第二个实例: %v", err)
	}
	for _, q := range []*zctask.Queue{q1, q2} {
		if err := q.Handle(&pingTask{}); err != nil {
			t.Fatalf("注册处理器: %v", err)
		}
	}
	for i := 0; i < 20; i++ {
		if _, err := q1.Enqueue(context.Background(), &pingTask{N: i}); err != nil {
			t.Fatalf("投递第 %d 条: %v", i, err)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for _, q := range []*zctask.Queue{q1, q2} {
		wg.Add(1)
		go func(q *zctask.Queue) {
			defer wg.Done()
			if err := q.Run(ctx); err != nil {
				t.Errorf("Run: %v", err)
			}
		}(q)
	}
	keys := tqKeys(prefix)
	waitUntil(t, func() bool {
		pipe := client.Pipeline()
		_ = pipe.LLen(context.Background(), keys[0])
		_ = pipe.ZCard(context.Background(), keys[1])
		_ = pipe.ZCard(context.Background(), keys[2])
		_ = pipe.LLen(context.Background(), keys[3])
		_ = pipe.HLen(context.Background(), keys[4])
		cmds, err := pipe.Exec(context.Background())
		pipe.Discard()
		if err != nil {
			return false
		}
		for _, c := range cmds {
			v, ok := c.(*redis.IntCmd)
			if !ok || v.Val() != 0 {
				return false
			}
		}
		return true
	}, 15*time.Second)
	cancel()
	wg.Wait()
}
