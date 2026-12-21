package zclock

// 本文件只覆盖 eval 的 ctx 掐表分支，全部使用脚本替身，不需要 Redis。

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// cancelAfterChecksContext 让 Err() 在前 after 次调用返回 nil、其后返回 err 并关闭 Done()，
// 用来确定性地进入 eval 内部“复查 ctx”的各个分支（真实 ctx 的取消时机无法固定）。
// 嵌入的 Context 必须显式给出：派生 attemptCtx 时 context 包会调用 Value。
type cancelAfterChecksContext struct {
	context.Context

	after  int32
	err    error
	checks atomic.Int32
	done   chan struct{}
	once   sync.Once
}

func (c *cancelAfterChecksContext) Err() error {
	if c.checks.Add(1) > c.after {
		c.once.Do(func() { close(c.done) })
		return c.err
	}
	return nil
}

func (c *cancelAfterChecksContext) Done() <-chan struct{} { return c.done }

func (c *cancelAfterChecksContext) Deadline() (time.Time, bool) { return time.Time{}, false }

// expiredDeadlineContext 的截止时间已过但尚未被取消（Err() 仍为 nil）：
// 客户端不按 ctx 截止返回时，迟到的回包到达时正是这种形态
type expiredDeadlineContext struct{ context.Context }

func (expiredDeadlineContext) Err() error { return nil }

func (expiredDeadlineContext) Done() <-chan struct{} { return nil }

func (expiredDeadlineContext) Deadline() (time.Time, bool) {
	return time.Now().Add(-time.Second), true
}

// canceledWithoutDoneContext 的 Err() 恒为已取消，但 Done() 永不就绪
type canceledWithoutDoneContext struct{ context.Context }

func (canceledWithoutDoneContext) Err() error { return context.Canceled }

func (canceledWithoutDoneContext) Done() <-chan struct{} { return nil }

func (canceledWithoutDoneContext) Deadline() (time.Time, bool) { return time.Time{}, false }

// eval 在发出命令前查两次 ctx：外层一次、发命令的 goroutine 里一次。
// 两次之间被取消时不得写出命令，否则调用方放弃之后取锁/续期/删除仍会生效
func TestEvalSkipsCommandWhenContextDoneBeforeSend(t *testing.T) {
	var calls atomic.Int32
	lock := NewRedisLock(countingClient(&calls, int64(1)), t.Name(), time.Second)
	ctx := &cancelAfterChecksContext{Context: context.Background(), after: 1, err: context.Canceled, done: make(chan struct{})}

	cmd, err := lock.eval(ctx, delLuaScript, nil, "token")
	if cmd != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("应在命令发出前按 ctx 取消返回，实际 cmd=%v err=%v", cmd, err)
	}
	if calls.Load() != 0 {
		t.Fatalf("ctx 已取消时不应调用 Redis，实际 %d 次", calls.Load())
	}
}

// 回包到达时 ctx 已被取消：不得采信该回包，但必须把 cmd 带出去——
// 调用方靠它判断“命令已经发出”，从而清理未确认的取锁写入
func TestEvalRejectsReplyArrivingAfterCancel(t *testing.T) {
	var calls atomic.Int32
	lock := NewRedisLock(countingClient(&calls, int64(1)), t.Name(), time.Second)
	ctx := &cancelAfterChecksContext{Context: context.Background(), after: 2, err: context.Canceled, done: make(chan struct{})}

	cmd, err := lock.eval(ctx, delLuaScript, nil, "token")
	if cmd == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("迟到的回包应随 ctx 取消一起返回，实际 cmd=%v err=%v", cmd, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("应恰好发出一次命令，实际 %d 次", calls.Load())
	}
}

// 预算已过但 ctx 尚未被取消时，迟到的回包同样不得采信
func TestEvalRejectsReplyArrivingAfterDeadline(t *testing.T) {
	var calls atomic.Int32
	lock := NewRedisLock(countingClient(&calls, int64(1)), t.Name(), time.Second)

	cmd, err := lock.eval(expiredDeadlineContext{Context: context.Background()}, delLuaScript, nil, "token")
	if cmd == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("超过预算的回包应按 DeadlineExceeded 返回，实际 cmd=%v err=%v", cmd, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("应恰好发出一次命令，实际 %d 次", calls.Load())
	}
}

// countingClient 记录 Eval 调用次数，用来断言“某条路径根本不碰 Redis”
func countingClient(calls *atomic.Int32, reply any) *evalRedis {
	return &evalRedis{eval: func(context.Context, string, []string, ...any) *redis.Cmd {
		calls.Add(1)
		return redis.NewCmdResult(reply, nil)
	}}
}
