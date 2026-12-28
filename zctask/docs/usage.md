# zctask 使用指南

`zctask` 是基于 Redis 的异步任务队列：生产者用 `Pattern` + `Encode` 投递任务，消费者实现 `TaskHandler`（`Pattern` + `Decode` + `Handle`）并调用 `Run(ctx)` 消费。投递语义为 **at-least-once**，handler 必须自带幂等。

> 实现已按 [设计稿](README.md) 落地（Redis + Lua 原子状态迁移、租约看门狗、优雅停机、死信管理），公开签名与原 API 骨架一致；文件职责与维护说明见 [maintainers.md](maintainers.md)。下方示例已纳入编译级校验（见 `docs_examples_compile_test.go`）。

## 快速开始：生产者 + 消费者 + zcquit 优雅退出

```go
package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"time"

	"github.com/buexplain/zckg/zcquit"
	"github.com/buexplain/zckg/zctask"
	"github.com/redis/go-redis/v9"
)

type SendEmail struct {
	Email   string `json:"email"`
	Subject string `json:"subject"`
}

func (r *SendEmail) Pattern() string {
	return "send:email"
}

func (r *SendEmail) Encode() ([]byte, error) {
	return zctask.EncodeJSON(r)
}

func (r *SendEmail) Decode(payload []byte) (zctask.TaskHandler, error) {
	return zctask.DecodeJSON[SendEmail](payload)
}

func (r *SendEmail) Handle(ctx context.Context, info zctask.TaskInfo) error {
	if r.Email == "" {
		// 业务参数非法：标记为不可恢复错误，队列以 fail(permanent=1) 直接进死信、不重试
		// （区别于未注册 Pattern：后者按可重试错误走退避，容忍滚动发布窗口）
		return zctask.Permanent(errors.New("send:email: 收件人为空"))
	}
	slog.Default().Info("发送邮件",
		"task_id", info.ID, "pattern", info.Pattern,
		"attempt", info.Attempt, "max_attempts", info.MaxAttempts,
		"to", r.Email, "subject", r.Subject)
	return nil
}

func main() {
	client := redis.NewClient(&redis.Options{
		Addr:                  "127.0.0.1:6379",
		ContextTimeoutEnabled: true,
	})

	q, err := zctask.New(client, "myapp:orders", zctask.WithConcurrency(10)) // 自定义前缀：该 Redis DB 下可并存多个队列
	if err != nil {
		slog.Default().Error("构造队列失败", "error", err)
		os.Exit(1)
	}

	// 注册处理器：在 Run 之前调用；传入零值原型，框架用它取 Pattern 并调用 Decode 得到新实例
	if err := q.Handle(&SendEmail{}); err != nil {
		slog.Default().Error("注册任务失败", "error", err)
		os.Exit(1)
	}

	// 投递一个 5 秒后的延迟任务（默认最多尝试 3 次）
	if _, err := q.Enqueue(zcquit.GetCtx(), &SendEmail{Email: "a@example.com", Subject: "hello"},
		zctask.WithDelay(5*time.Second),
	); err != nil {
		slog.Default().Error("投递任务失败", "error", err)
		os.Exit(1)
	}

	// 死信巡检：limit 必须 > 0（<= 0 返回 error）；
	// 需要重放时可调用 ReplayDead(ctx, id, zctask.WithMaxAttempts(5)) 同步覆盖 max_attempts
	dead, err := q.DeadTasks(zcquit.GetCtx(), 10)
	if err != nil {
		slog.Default().Error("读取死信失败", "error", err)
	} else {
		slog.Default().Info("死信巡检", "count", len(dead))
	}

	// 消费者在独立协程运行，把 zcquit.GetCtx() 交给 Run：
	//   - 收到退出信号后，未开始的动作（取新任务、延迟晋级、过期回收）立即停止；
	//   - 已在执行的任务不因退出信号取消 handler ctx，等待其跑完（最多 ShutdownTimeout，超时后强制取消并进入两段有界收尾：W = 1s 等 handler 退出、C = 5s 等已发起确认完成，均为固定内部常量）；
	//   - 任务体内部是否响应 zcquit.GetCtx() 或 handler ctx，由任务自己决定，zctask 管不到。
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		if err := q.Run(zcquit.GetCtx()); err != nil && !errors.Is(err, zctask.ErrShutdownTimeout) {
			slog.Default().Error("消费退出", "error", err)
		}
	}()

	// level 0：等待 Run 返回（正常排空或有界收尾完成）后才返回
	zcquit.AddSigHandler(0, func(sig os.Signal) {
		<-runDone
		slog.Default().Info("队列消费者已退出", "signal", sig)
	})
	// level 1：业务停止后再关闭 Redis 客户端
	zcquit.AddSigHandler(1, func(sig os.Signal) {
		if err := client.Close(); err != nil {
			slog.Default().Error("关闭 Redis 客户端失败", "error", err)
		}
	})

	zcquit.Listen()
	slog.Default().Info("程序优雅退出")
}
```

## 接入要点

- `keyPrefix` 必填，派生该队列的全部 Redis key；同一 Redis DB 下不同前缀互不干扰；Redis Cluster 部署**必须**在 `keyPrefix` 中带 hash tag（如 `"{myapp}:orders"`）：5 个固定 key 不带 tag 时会散落到不同 slot，首个 Lua 脚本即报 CROSSSLOT；`New` 不校验也不自动补 tag，`redis.Ring` 等客户端侧分片同样不在初版支持范围。
- `Handle` 必须在 `Run` 之前完成全部注册；`Run` 每个 `*Queue` 只能成功调用一次，后台运行用 `go q.Run(ctx)`。
- 停机时 `zcquit.GetCtx()` 取消 → `Run` 停止未开始动作 → 等待在途任务（最多 `ShutdownTimeout`，超时后强制取消并进入两段有界收尾：W = 1s 等 handler 退出并允许发起确认、随后置「已停机」，C = 5s 等已发起确认完成（均为固定内部常量），总上界 `ShutdownTimeout + 1s + 5s`；正常排空同样先置「已停机」并在 C 内等已发起确认退出后才返回 `nil`，上界 `ShutdownTimeout + 5s`）→ level 0 等 `runDone` → level 1 关闭 Redis 客户端。handler 应检查 `errors.Is(context.Cause(ctx), zctask.ErrShutdownTimeout)` 尽快收尾；`ShutdownTimeout` 应大于 handler 响应取消所需时间。
- 业务参数非法可返回 `zctask.Permanent(err)` 直接进死信；未注册 `Pattern` 按可重试错误走退避，容忍滚动发布窗口。
- 死信管理：`DeadTasks(ctx, limit)` 的 `limit` 必须 `> 0`；`ReplayDead` 支持 `WithDelay` / `WithMaxAttempts` 覆盖，非法选项在写 Redis 前报错、不误删死信。
