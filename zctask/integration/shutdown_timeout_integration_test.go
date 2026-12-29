package integration

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/buexplain/zckg/zctask"
	"github.com/redis/go-redis/v9"
)

// TestEndToEndShutdownTimeoutResponsiveHandler 验证超时取消原因，以及响应取消的 handler 仍能完成确认。
func TestEndToEndShutdownTimeoutResponsiveHandler(t *testing.T) {
	client := testRedis(t)
	q, prefix := newQueue(t, client,
		zctask.WithPollInterval(10*time.Millisecond),
		zctask.WithLease(zctask.MinLease),
		zctask.WithShutdownTimeout(100*time.Millisecond))
	started := make(chan struct{}, 1)
	causes := make(chan error, 1)
	if err := q.Handle(&integrationTask{pattern: "e2e:shutdown-responsive", handle: func(ctx context.Context, _ zctask.TaskInfo) error {
		started <- struct{}{}
		<-ctx.Done()
		causes <- context.Cause(ctx)
		return nil
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.Enqueue(context.Background(), &integrationTask{pattern: "e2e:shutdown-responsive", payload: "x"}); err != nil {
		t.Fatal(err)
	}
	run := startConsumer(t, q)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("handler 未开始")
	}
	begin := time.Now()
	run.cancel()
	select {
	case <-run.done:
		if !errors.Is(run.err, zctask.ErrShutdownTimeout) {
			t.Fatalf("超时停机应返回 ErrShutdownTimeout，实际 %v", run.err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("超时停机未在 W+C 上界内返回")
	}
	if elapsed := time.Since(begin); elapsed > 3*time.Second {
		t.Fatalf("响应取消的 handler 不应等待完整 W 窗口: %v", elapsed)
	}
	select {
	case cause := <-causes:
		if !errors.Is(cause, zctask.ErrShutdownTimeout) {
			t.Fatalf("handler 取消原因应为 ErrShutdownTimeout，实际 %v", cause)
		}
	default:
		t.Fatal("handler 未收到停机取消")
	}
	waitFor(t, 3*time.Second, func() bool { return queueEmpty(client, prefix) })
}

// TestEndToEndShutdownStubbornHandler 验证 W 后迟到 handler 不确认、Run 返回后无后台调用，任务可由新实例回收。
func TestEndToEndShutdownStubbornHandler(t *testing.T) {
	client := testRedis(t)
	counter := &commandCounter{}
	client.AddHook(counter)
	q, prefix := newQueue(t, client,
		zctask.WithPollInterval(10*time.Millisecond),
		zctask.WithLease(zctask.MinLease),
		zctask.WithShutdownTimeout(100*time.Millisecond))
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	handlerDone := make(chan struct{}, 1)
	var once sync.Once
	releaseHandler := func() { once.Do(func() { close(release) }) }
	defer releaseHandler()
	if err := q.Handle(&integrationTask{pattern: "e2e:shutdown-stubborn", handle: func(context.Context, zctask.TaskInfo) error {
		started <- struct{}{}
		<-release // 故意不响应 ctx
		handlerDone <- struct{}{}
		return nil
	}}); err != nil {
		t.Fatal(err)
	}
	id, err := q.Enqueue(context.Background(), &integrationTask{pattern: "e2e:shutdown-stubborn", payload: "x"}, zctask.WithMaxAttempts(2))
	if err != nil {
		t.Fatal(err)
	}
	run := startConsumer(t, q)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("handler 未开始")
	}
	begin := time.Now()
	run.cancel()
	select {
	case <-run.done:
		if !errors.Is(run.err, zctask.ErrShutdownTimeout) {
			t.Fatalf("顽固 handler 应返回 ErrShutdownTimeout，实际 %v", run.err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("顽固 handler 未在 W+C 上界内返回")
	}
	if elapsed := time.Since(begin); elapsed > 3*time.Second {
		t.Fatalf("顽固 handler 停机超过预期上界: %v", elapsed)
	}
	before := counter.load()
	time.Sleep(5*time.Second + 200*time.Millisecond) // ≥ PollInterval + C
	if after := counter.load(); after != before {
		t.Fatalf("超时 Run 返回后仍有后台 Redis 调用: %d → %d", before, after)
	}
	releaseHandler()
	select {
	case <-handlerDone:
	case <-time.After(2 * time.Second):
		t.Fatal("handler 未退出")
	}
	time.Sleep(50 * time.Millisecond)
	if after := counter.load(); after != before {
		t.Fatalf("W 后迟到 handler 不应再发起确认: %d → %d", before, after)
	}

	q2, err := zctask.New(client, prefix,
		zctask.WithPollInterval(10*time.Millisecond),
		zctask.WithLease(zctask.MinLease),
		zctask.WithRetryBackoff(20*time.Millisecond, 20*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	handled := make(chan zctask.TaskInfo, 1)
	if err := q2.Handle(&integrationTask{pattern: "e2e:shutdown-stubborn", handle: func(_ context.Context, info zctask.TaskInfo) error {
		handled <- info
		return nil
	}}); err != nil {
		t.Fatal(err)
	}
	run2 := startConsumer(t, q2)
	select {
	case got := <-handled:
		if got.ID != id || got.Attempt != 2 {
			t.Fatalf("失联任务回收信息不符: %+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("停机后任务未被新实例回收")
	}
	waitFor(t, 3*time.Second, func() bool { return queueEmpty(client, prefix) })
	if err := run2.stop(t); err != nil {
		t.Fatal(err)
	}
}

// TestEndToEndConfirmWindowC 验证正常排空时，在飞确认超过 C 会被取消，Run 仍有界返回且无后台调用。
func TestEndToEndConfirmWindowC(t *testing.T) {
	for _, tc := range []struct {
		name    string
		handler func(context.Context, zctask.TaskInfo) error
		script  string
	}{
		{name: "ack", handler: nil, script: "-- ack："},
		{name: "fail", handler: func(context.Context, zctask.TaskInfo) error {
			return errors.New("retryable")
		}, script: "-- fail："},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testRedis(t)
			gate := make(chan struct{})
			hit := make(chan struct{}, 1)
			var once sync.Once
			release := func() { once.Do(func() { close(gate) }) }
			defer release()
			proxy := startFaultProxyMatch(t, redisAddr(), func(name string, raw []byte) bool {
				if name == "EVAL" && strings.Contains(string(raw), tc.script) {
					select {
					case hit <- struct{}{}:
					default:
					}
					return true
				}
				return false
			}, 0, gate)
			client := redis.NewClient(&redis.Options{Addr: proxy.addr(), ContextTimeoutEnabled: true})
			t.Cleanup(func() { _ = client.Close() }) // 先于 newQueue 的 key 清理注册，后执行
			counter := &commandCounter{}
			client.AddHook(counter)
			q, prefix := newQueue(t, client, zctask.WithPollInterval(10*time.Millisecond), zctask.WithLease(zctask.MinLease))
			if err := q.Handle(&integrationTask{pattern: "e2e:confirm-" + tc.name, handle: tc.handler}); err != nil {
				t.Fatal(err)
			}
			if _, err := q.Enqueue(context.Background(), &integrationTask{pattern: "e2e:confirm-" + tc.name, payload: "x"}); err != nil {
				t.Fatal(err)
			}
			run := startConsumer(t, q)
			select {
			case <-hit:
			case <-time.After(3 * time.Second):
				t.Fatal("目标确认命令未进入故障代理")
			}
			begin := time.Now()
			run.cancel()
			select {
			case <-run.done:
				if run.err != nil {
					t.Fatalf("正常排空应返回 nil，实际 %v", run.err)
				}
			case <-time.After(8 * time.Second):
				t.Fatal("C 到点后未取消在飞确认")
			}
			if elapsed := time.Since(begin); elapsed > 7*time.Second {
				t.Fatalf("确认收口超过 C 上界: %v", elapsed)
			}
			release()
			time.Sleep(50 * time.Millisecond)
			before := counter.load()
			time.Sleep(5*time.Second + 200*time.Millisecond)
			if after := counter.load(); after != before {
				t.Fatalf("Run 返回后仍有后台 Redis 调用: %d → %d", before, after)
			}
			_ = prefix
		})
	}
}
