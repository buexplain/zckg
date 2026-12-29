package integration

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/buexplain/zckg/zctask"
	"github.com/redis/go-redis/v9"
)

// integrationTask 保留原始 payload，并允许每个测试注入 Decode/Handle 行为。
type integrationTask struct {
	pattern string
	payload string
	decode  func([]byte) (zctask.TaskHandler, error)
	handle  func(context.Context, zctask.TaskInfo) error
}

func (t *integrationTask) Pattern() string { return t.pattern }
func (t *integrationTask) Encode() ([]byte, error) {
	return []byte(t.payload), nil
}
func (t *integrationTask) Decode(payload []byte) (zctask.TaskHandler, error) {
	if t.decode != nil {
		return t.decode(payload)
	}
	return &integrationTask{pattern: t.pattern, payload: string(payload), handle: t.handle}, nil
}
func (t *integrationTask) Handle(ctx context.Context, info zctask.TaskInfo) error {
	if t.handle != nil {
		return t.handle(ctx, info)
	}
	return nil
}

type consumerRun struct {
	cancel context.CancelFunc
	done   chan struct{}
	err    error
}

func startConsumer(t *testing.T, q *zctask.Queue) *consumerRun {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r := &consumerRun{cancel: cancel, done: make(chan struct{})}
	go func() {
		r.err = q.Run(ctx)
		close(r.done)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-r.done:
		case <-time.After(10 * time.Second):
			t.Error("消费者未在清理上界内退出")
		}
	})
	return r
}

func (r *consumerRun) stop(t *testing.T) error {
	t.Helper()
	r.cancel()
	select {
	case <-r.done:
		return r.err
	case <-time.After(10 * time.Second):
		t.Fatal("Run 未在清理上界内返回")
		return nil
	}
}

func waitFor(t *testing.T, budget time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(budget)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("等待条件超时")
}

func queueEmpty(client redis.UniversalClient, prefix string) bool {
	keys := tqKeys(prefix)
	pipe := client.Pipeline()
	cmds := []*redis.IntCmd{
		pipe.LLen(context.Background(), keys[0]),
		pipe.ZCard(context.Background(), keys[1]),
		pipe.ZCard(context.Background(), keys[2]),
		pipe.LLen(context.Background(), keys[3]),
		pipe.HLen(context.Background(), keys[4]),
	}
	if _, err := pipe.Exec(context.Background()); err != nil {
		return false
	}
	pipe.Discard()
	for _, cmd := range cmds {
		if cmd.Val() != 0 {
			return false
		}
	}
	return true
}

type attemptEvent struct {
	info       zctask.TaskInfo
	at         time.Time
	serverTime time.Time
}

// TestEndToEndImmediateTask 覆盖公开 API 的完整成功链路与原始字节保真。
func TestEndToEndImmediateTask(t *testing.T) {
	client := testRedis(t)
	q, prefix := newQueue(t, client, zctask.WithPollInterval(10*time.Millisecond))
	events := make(chan attemptEvent, 1)
	payload := "raw\x00bytes\xff"
	var receivedPayload string
	proto := &integrationTask{pattern: "e2e:immediate", handle: func(_ context.Context, info zctask.TaskInfo) error {
		events <- attemptEvent{info: info, at: time.Now()}
		return nil
	}}
	proto.decode = func(p []byte) (zctask.TaskHandler, error) {
		receivedPayload = string(p)
		return &integrationTask{pattern: proto.pattern, payload: string(p), handle: proto.handle}, nil
	}
	if err := q.Handle(proto); err != nil {
		t.Fatal(err)
	}
	id, err := q.Enqueue(context.Background(), &integrationTask{pattern: proto.pattern, payload: payload})
	if err != nil {
		t.Fatal(err)
	}
	run := startConsumer(t, q)
	select {
	case got := <-events:
		if got.info.ID != id || got.info.Pattern != proto.pattern || got.info.Attempt != 1 || got.info.MaxAttempts != 3 {
			t.Fatalf("TaskInfo 不符: %+v", got.info)
		}
		if got.info.EnqueuedAt.IsZero() || got.info.RunAt.IsZero() || !got.info.RunAt.Equal(got.info.EnqueuedAt) {
			t.Fatalf("TaskInfo 时间不符: %+v", got.info)
		}
		if receivedPayload != payload {
			t.Fatalf("payload 被改写: %q", receivedPayload)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("任务未被消费")
	}
	waitFor(t, 3*time.Second, func() bool { return queueEmpty(client, prefix) })
	if err := run.stop(t); err != nil {
		t.Fatalf("正常停机应返回 nil: %v", err)
	}
}

// TestEndToEndDelayedTask 验证到期前不可执行，到期后经 promote 进入 ready 并执行。
func TestEndToEndDelayedTask(t *testing.T) {
	client := testRedis(t)
	q, prefix := newQueue(t, client, zctask.WithPollInterval(10*time.Millisecond))
	events := make(chan attemptEvent, 1)
	if err := q.Handle(&integrationTask{pattern: "e2e:delay", handle: func(ctx context.Context, info zctask.TaskInfo) error {
		serverTime, err := client.Time(ctx).Result()
		if err != nil {
			return err
		}
		events <- attemptEvent{info: info, at: time.Now(), serverTime: serverTime}
		return nil
	}}); err != nil {
		t.Fatal(err)
	}
	const delay = 250 * time.Millisecond
	started := time.Now()
	if _, err := q.Enqueue(context.Background(), &integrationTask{pattern: "e2e:delay", payload: "later"}, zctask.WithDelay(delay)); err != nil {
		t.Fatal(err)
	}
	run := startConsumer(t, q)
	select {
	case got := <-events:
		t.Fatalf("任务在 runAt 前被执行: %+v", got)
	case <-time.After(100 * time.Millisecond):
	}
	select {
	case got := <-events:
		if got.serverTime.Before(got.info.RunAt) {
			t.Fatalf("执行早于 runAt: serverTime=%v runAt=%v", got.serverTime, got.info.RunAt)
		}
		if elapsed := got.at.Sub(started); elapsed < delay-20*time.Millisecond {
			t.Fatalf("延迟任务执行过早: %v", elapsed)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("延迟任务到期后未执行")
	}
	waitFor(t, 3*time.Second, func() bool { return queueEmpty(client, prefix) })
	if err := run.stop(t); err != nil {
		t.Fatal(err)
	}
}

// TestEndToEndRetryBackoff 验证失败重试、Attempt 递增、ID 不变及指数退避。
func TestEndToEndRetryBackoff(t *testing.T) {
	client := testRedis(t)
	q, prefix := newQueue(t, client, zctask.WithPollInterval(10*time.Millisecond), zctask.WithRetryBackoff(40*time.Millisecond, 80*time.Millisecond))
	events := make(chan attemptEvent, 4)
	var calls atomic.Int32
	if err := q.Handle(&integrationTask{pattern: "e2e:retry", handle: func(ctx context.Context, info zctask.TaskInfo) error {
		serverTime, err := client.Time(ctx).Result()
		if err != nil {
			return err
		}
		events <- attemptEvent{info: info, at: time.Now(), serverTime: serverTime}
		if calls.Add(1) < 3 {
			return errors.New("临时失败")
		}
		return nil
	}}); err != nil {
		t.Fatal(err)
	}
	id, err := q.Enqueue(context.Background(), &integrationTask{pattern: "e2e:retry", payload: "retry"})
	if err != nil {
		t.Fatal(err)
	}
	run := startConsumer(t, q)
	var eventsSeen []attemptEvent
	for i := 0; i < 3; i++ {
		select {
		case got := <-events:
			eventsSeen = append(eventsSeen, got)
		case <-time.After(5 * time.Second):
			t.Fatalf("第 %d 次尝试未执行", i+1)
		}
	}
	for i, got := range eventsSeen {
		if got.info.ID != id || got.info.Attempt != i+1 || got.info.MaxAttempts != 3 {
			t.Fatalf("第 %d 次 TaskInfo 不符: %+v", i+1, got.info)
		}
		if got.serverTime.Before(got.info.RunAt) {
			t.Fatalf("第 %d 次尝试早于 runAt", i+1)
		}
		if i > 0 {
			want := time.Duration(1<<(i-1)) * 40 * time.Millisecond
			if elapsed := got.at.Sub(eventsSeen[i-1].at); elapsed < want-10*time.Millisecond {
				t.Fatalf("第 %d 次退避不足: got=%v want=%v", i+1, elapsed, want)
			}
		}
	}
	waitFor(t, 3*time.Second, func() bool { return queueEmpty(client, prefix) })
	if err := run.stop(t); err != nil {
		t.Fatal(err)
	}
}

// TestEndToEndDeadLetterAndReplay 覆盖重试耗尽、死信字段、保留 ID 重放及删除死信。
func TestEndToEndDeadLetterAndReplay(t *testing.T) {
	client := testRedis(t)
	q, prefix := newQueue(t, client, zctask.WithPollInterval(10*time.Millisecond), zctask.WithRetryBackoff(20*time.Millisecond, 20*time.Millisecond))
	var succeed atomic.Bool
	events := make(chan zctask.TaskInfo, 4)
	if err := q.Handle(&integrationTask{pattern: "e2e:dead", handle: func(_ context.Context, info zctask.TaskInfo) error {
		events <- info
		if !succeed.Load() {
			return errors.New("always fails")
		}
		return nil
	}}); err != nil {
		t.Fatal(err)
	}
	id, err := q.Enqueue(context.Background(), &integrationTask{pattern: "e2e:dead", payload: "dead-payload"}, zctask.WithMaxAttempts(2))
	if err != nil {
		t.Fatal(err)
	}
	run := startConsumer(t, q)
	var dead []zctask.DeadTask
	waitFor(t, 5*time.Second, func() bool {
		var err error
		dead, err = q.DeadTasks(context.Background(), 10)
		return err == nil && len(dead) == 1
	})
	if dead[0].ID != id || dead[0].Attempts != 2 || dead[0].MaxAttempts != 2 ||
		dead[0].Pattern != "e2e:dead" || string(dead[0].Payload) != "dead-payload" || dead[0].LastError != "always fails" {
		t.Fatalf("死信字段不符: %+v", dead[0])
	}
	// 消费并丢弃初始两次失败事件，避免把旧尝试误认为重放结果。
	for i := 0; i < 2; i++ {
		select {
		case <-events:
		case <-time.After(time.Second):
			t.Fatal("未收到初始失败尝试事件")
		}
	}
	succeed.Store(true)
	ok, err := q.ReplayDead(context.Background(), id, zctask.WithMaxAttempts(3))
	if err != nil || !ok {
		t.Fatalf("重放失败: ok=%v err=%v", ok, err)
	}
	select {
	case got := <-events:
		if got.ID != id || got.Attempt != 1 || got.MaxAttempts != 3 {
			t.Fatalf("重放后的 TaskInfo 不符: %+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("重放任务未再次执行")
	}
	waitFor(t, 3*time.Second, func() bool { return queueEmpty(client, prefix) })

	// 再次制造死信并验证 DeleteDead 清理全部记录。
	succeed.Store(false)
	if _, err := q.Enqueue(context.Background(), &integrationTask{pattern: "e2e:dead", payload: "delete"}, zctask.WithMaxAttempts(1)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, func() bool {
		dead, err = q.DeadTasks(context.Background(), 10)
		return err == nil && len(dead) == 1
	})
	if ok, err := q.DeleteDead(context.Background(), dead[0].ID); err != nil || !ok {
		t.Fatalf("删除死信失败: ok=%v err=%v", ok, err)
	}
	waitFor(t, 3*time.Second, func() bool { return queueEmpty(client, prefix) })
	if err := run.stop(t); err != nil {
		t.Fatal(err)
	}
}

// TestEndToEndFailureClassification 通过真实队列验证不可恢复错误、空实例与 panic。
func TestEndToEndFailureClassification(t *testing.T) {
	cases := []struct {
		name         string
		max          int
		wantAttempts int // 不可恢复错误首次即死信；panic 按可重试耗尽后才死信
		decode       func([]byte) (zctask.TaskHandler, error)
		handle       func(context.Context, zctask.TaskInfo) error
		wantError    string
	}{
		{name: "permanent", max: 3, wantAttempts: 1, handle: func(context.Context, zctask.TaskInfo) error {
			return zctask.Permanent(errors.New("参数非法"))
		}, wantError: "参数非法"},
		{name: "decode_error", max: 3, wantAttempts: 1, decode: func([]byte) (zctask.TaskHandler, error) {
			return nil, errors.New("decode failed")
		}, wantError: "decode failed"},
		{name: "nil_instance", max: 3, wantAttempts: 1, decode: func([]byte) (zctask.TaskHandler, error) {
			return nil, nil
		}, wantError: "Decode 返回空实例"},
		{name: "handle_panic", max: 3, wantAttempts: 3, handle: func(context.Context, zctask.TaskInfo) error {
			panic("handle boom")
		}, wantError: "handle boom"},
		{name: "decode_panic", max: 3, wantAttempts: 3, decode: func([]byte) (zctask.TaskHandler, error) {
			panic("decode boom")
		}, wantError: "decode boom"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := testRedis(t)
			q, _ := newQueue(t, client, zctask.WithPollInterval(10*time.Millisecond), zctask.WithRetryBackoff(20*time.Millisecond, 20*time.Millisecond))
			if err := q.Handle(&integrationTask{pattern: "e2e:" + tc.name, decode: tc.decode, handle: tc.handle}); err != nil {
				t.Fatal(err)
			}
			if _, err := q.Enqueue(context.Background(), &integrationTask{pattern: "e2e:" + tc.name, payload: "x"}, zctask.WithMaxAttempts(tc.max)); err != nil {
				t.Fatal(err)
			}
			run := startConsumer(t, q)
			var dead []zctask.DeadTask
			waitFor(t, 5*time.Second, func() bool {
				var err error
				dead, err = q.DeadTasks(context.Background(), 10)
				return err == nil && len(dead) == 1
			})
			if dead[0].Attempts != tc.wantAttempts || !strings.Contains(dead[0].LastError, tc.wantError) {
				t.Fatalf("失败分类或重试次数不符: wantAttempts=%d, got=%+v", tc.wantAttempts, dead[0])
			}
			if err := run.stop(t); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestEndToEndUnregisteredPattern 覆盖滚动发布窗口与始终未注册时的重试耗尽。
func TestEndToEndUnregisteredPattern(t *testing.T) {
	t.Run("rolling_release", func(t *testing.T) {
		client := testRedis(t)
		// q1 周期远长于退避：失败任务由 q2 的节拍晋级并立即 reserve，
		// 避免「谁晋级谁在同一轮抢到任务」导致 q1 耗尽 attempts 的偶发失败。
		q1, prefix := newQueue(t, client, zctask.WithPollInterval(800*time.Millisecond), zctask.WithRetryBackoff(200*time.Millisecond, 200*time.Millisecond))
		if err := q1.Handle(&integrationTask{pattern: "e2e:other"}); err != nil {
			t.Fatal(err)
		}
		if _, err := q1.Enqueue(context.Background(), &integrationTask{pattern: "e2e:new", payload: "new"}, zctask.WithMaxAttempts(6)); err != nil {
			t.Fatal(err)
		}
		run1 := startConsumer(t, q1)
		waitFor(t, 3*time.Second, func() bool {
			n, err := client.ZCard(context.Background(), prefix+":tq:delayed").Result()
			return err == nil && n == 1
		})
		handled := make(chan zctask.TaskInfo, 1)
		q2, err := zctask.New(client, prefix, zctask.WithPollInterval(5*time.Millisecond))
		if err != nil {
			t.Fatal(err)
		}
		if err := q2.Handle(&integrationTask{pattern: "e2e:new", handle: func(_ context.Context, info zctask.TaskInfo) error {
			handled <- info
			return nil
		}}); err != nil {
			t.Fatal(err)
		}
		run2 := startConsumer(t, q2)
		select {
		case got := <-handled:
			if got.Pattern != "e2e:new" || got.Attempt < 2 {
				t.Fatalf("滚动发布后消费信息不符: %+v", got)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("新实例未在重试窗口内消费任务")
		}
		waitFor(t, 3*time.Second, func() bool { return queueEmpty(client, prefix) })
		if err := run1.stop(t); err != nil {
			t.Fatal(err)
		}
		if err := run2.stop(t); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("never_registered", func(t *testing.T) {
		client := testRedis(t)
		q, _ := newQueue(t, client, zctask.WithPollInterval(10*time.Millisecond), zctask.WithRetryBackoff(20*time.Millisecond, 20*time.Millisecond))
		if err := q.Handle(&integrationTask{pattern: "e2e:other"}); err != nil {
			t.Fatal(err)
		}
		if _, err := q.Enqueue(context.Background(), &integrationTask{pattern: "e2e:missing", payload: "x"}, zctask.WithMaxAttempts(2)); err != nil {
			t.Fatal(err)
		}
		run := startConsumer(t, q)
		var dead []zctask.DeadTask
		waitFor(t, 5*time.Second, func() bool {
			var err error
			dead, err = q.DeadTasks(context.Background(), 10)
			return err == nil && len(dead) == 1
		})
		if dead[0].Attempts != 2 || !strings.Contains(dead[0].LastError, "e2e:missing") {
			t.Fatalf("未注册 Pattern 应重试耗尽且记录具体类型: %+v", dead[0])
		}
		if err := run.stop(t); err != nil {
			t.Fatal(err)
		}
	})
}

// TestEndToEndConcurrencyLimit 验证单 Queue 的并发上限，且确认不占用 handler 槽位。
func TestEndToEndConcurrencyLimit(t *testing.T) {
	client := testRedis(t)
	q, prefix := newQueue(t, client, zctask.WithConcurrency(2), zctask.WithPollInterval(10*time.Millisecond))
	started := make(chan struct{}, 8)
	release := make(chan struct{})
	var once sync.Once
	releaseAll := func() { once.Do(func() { close(release) }) }
	defer releaseAll()
	var active, maxActive atomic.Int32
	var handled atomic.Int32
	if err := q.Handle(&integrationTask{pattern: "e2e:concurrency", handle: func(context.Context, zctask.TaskInfo) error {
		n := active.Add(1)
		defer active.Add(-1)
		for {
			old := maxActive.Load()
			if n <= old || maxActive.CompareAndSwap(old, n) {
				break
			}
		}
		started <- struct{}{}
		<-release
		handled.Add(1)
		return nil
	}}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 6; i++ {
		if _, err := q.Enqueue(context.Background(), &integrationTask{pattern: "e2e:concurrency", payload: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	run := startConsumer(t, q)
	for i := 0; i < 2; i++ {
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("未启动预期数量的 handler")
		}
	}
	select {
	case <-started:
		t.Fatal("超过 Concurrency=2 的 handler 开始执行")
	case <-time.After(100 * time.Millisecond):
	}
	if got := maxActive.Load(); got != 2 {
		t.Fatalf("最大并发应为 2，实际 %d", got)
	}
	releaseAll()
	waitFor(t, 5*time.Second, func() bool { return handled.Load() == 6 && queueEmpty(client, prefix) })
	if err := run.stop(t); err != nil {
		t.Fatal(err)
	}
}

// TestEndToEndPrefixIsolation 验证不同前缀互不阻塞、互不可见。
func TestEndToEndPrefixIsolation(t *testing.T) {
	client := testRedis(t)
	q1, prefix1 := newQueue(t, client, zctask.WithPollInterval(10*time.Millisecond))
	q2, prefix2 := newQueue(t, client, zctask.WithPollInterval(10*time.Millisecond))
	release := make(chan struct{})
	var once sync.Once
	releaseAll := func() { once.Do(func() { close(release) }) }
	defer releaseAll()
	aStarted := make(chan struct{}, 1)
	if err := q1.Handle(&integrationTask{pattern: "e2e:isolated", handle: func(context.Context, zctask.TaskInfo) error {
		aStarted <- struct{}{}
		<-release
		return nil
	}}); err != nil {
		t.Fatal(err)
	}
	bHandled := make(chan struct{}, 1)
	if err := q2.Handle(&integrationTask{pattern: "e2e:isolated", handle: func(context.Context, zctask.TaskInfo) error {
		bHandled <- struct{}{}
		return nil
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := q1.Enqueue(context.Background(), &integrationTask{pattern: "e2e:isolated", payload: "a"}); err != nil {
		t.Fatal(err)
	}
	if _, err := q2.Enqueue(context.Background(), &integrationTask{pattern: "e2e:isolated", payload: "b"}); err != nil {
		t.Fatal(err)
	}
	run1 := startConsumer(t, q1)
	run2 := startConsumer(t, q2)
	select {
	case <-aStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("队列 A 未开始处理")
	}
	select {
	case <-bHandled:
	case <-time.After(3 * time.Second):
		t.Fatal("队列 A 的在途任务阻塞了队列 B")
	}
	waitFor(t, 3*time.Second, func() bool { return queueEmpty(client, prefix2) })
	if queueEmpty(client, prefix1) {
		t.Fatal("队列 A 的在途任务不应被队列 B 消费或清理")
	}
	releaseAll()
	waitFor(t, 3*time.Second, func() bool { return queueEmpty(client, prefix1) })
	if err := run1.stop(t); err != nil {
		t.Fatal(err)
	}
	if err := run2.stop(t); err != nil {
		t.Fatal(err)
	}
}

// TestEndToEndInvalidOptionsWriteNothing 验证非法任务选项在写 Redis 前失败。
func TestEndToEndInvalidOptionsWriteNothing(t *testing.T) {
	client := testRedis(t)
	q, prefix := newQueue(t, client)
	for _, opt := range []zctask.EnqueueOption{zctask.WithDelay(-time.Second), zctask.WithMaxAttempts(0)} {
		if _, err := q.Enqueue(context.Background(), &integrationTask{pattern: "e2e:invalid"}, opt); err == nil {
			t.Fatalf("非法选项应失败: %T", opt)
		}
	}
	if !queueEmpty(client, prefix) {
		t.Fatal("非法选项不应产生任何 Redis key")
	}
	if _, err := q.Enqueue(context.Background(), &integrationTask{pattern: "e2e:large", payload: strings.Repeat("x", (1<<20)+1)}); err == nil {
		t.Fatal("超过 payload 软上限应失败")
	}
	if !queueEmpty(client, prefix) {
		t.Fatal("超大 payload 不应产生任何 Redis key")
	}
	if _, err := q.ReplayDead(context.Background(), "missing", zctask.WithMaxAttempts(0)); err == nil {
		t.Fatal("非法重放选项应失败")
	}
	if !queueEmpty(client, prefix) {
		t.Fatal("非法重放选项不应修改 Redis")
	}
}
