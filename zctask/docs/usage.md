# zctask 使用指南

`zctask` 是基于 Redis 的异步任务队列：生产者用 `Pattern` + `Encode` 投递任务，消费者实现 `TaskHandler`（`Pattern` + `Decode` + `Handle`）并调用 `Run(ctx)` 消费。投递语义为 **at-least-once**，handler 必须自带幂等。可通过 `WithMetrics` 注入外部观测实现，获取任务事件、故障计数、耗时与队列深度仪表。

- 模块路径：`github.com/buexplain/zckg/zctask`
- 依赖：`github.com/redis/go-redis/v9`（`v9.24.1`）与 Go 1.27 标准库 `uuid`；与其他 `zckg` 模块无依赖关系，可与 `zcquit` 组合使用
- 运行环境：Go 1.27.0+；Redis 5.0+（推荐 7.x，脚本在 `TIME` 后继续写命令依赖 effects replication）
- 维护者视角见 [maintainers.md](maintainers.md)；下方 `go` 代码块为完整可编译程序，纳入 `docs_examples_compile_test.go` 校验

## 能力边界

| 做 | 不做 |
|---|---|
| 异步投递与消费：同一 `keyPrefix` 可被多个消费者实例（同进程或跨进程）共同消费 | exactly-once：进程崩溃、租约过期回收、确认回包丢失都会导致任务再次执行，业务副作用必须自带幂等键 |
| 延迟任务：`WithDelay` 投递，到期前不可被取走；到期后进入 ready 队尾 | 精确到点执行：延迟/重试精度约一个轮询间隔，只保证「不早于 `runAt`」，不抢占已有 ready 积压 |
| 失败重试：最大尝试次数（默认 3）与指数退避（默认 5s 起、上限 5m、×2） | 按任务优先级调度、饥饿保护、并发加权 |
| 死信队列：重试耗尽、租约过期耗尽、不可恢复错误进入死信；可列出、重放、删除，默认上限 1000 条淘汰最旧 | 任务去重/唯一键、任务取消、任务结果回传与状态查询、工作流编排 |
| 租约与续期：任务取出后进入带可见性超时的租约状态，看门狗续期；失去租约以 `ErrLeaseLost` 取消 handler ctx | 周期调度（用 `zccron`）；非 Redis 存储后端 |
| 优雅停机：收到退出信号后未开始的动作立即停止，已在跑的任务等待跑完（最多 `ShutdownTimeout`，超时后强制取消并进入有界收尾） | 进程信号接管：库不注册信号处理，由调用方把取消后的 ctx（通常为 `zcquit.GetCtx()`）交给 `Run`；也不干预任务内部是否响应退出信号 |
| 自定义 `keyPrefix`：同一 Redis 同一 DB 下多个队列命名空间互不干扰，可共享同一个 Redis 客户端 | 自动分片：Cluster / `redis.Ring` 需调用方自行保证 5 个固定 key 同槽/同节点；不自动补 hash tag |
| `slog.Default()` 日志按任务与阶段收敛；可选 `WithMetrics` 扩展点输出事件计数、耗时与队列深度仪表 | 内置指标导出器（Prometheus / OTel 由调用方自行对接）、管理 UI、管理 HTTP API |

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

## 任务契约

对外暴露 `Task`（生产者侧）与 `TaskHandler`（消费者侧）两个接口，任务结构体通常同时实现两者；只做投递的生产者只需实现 `Task`：

```text
type Task interface {
	Pattern() string
	Encode() ([]byte, error)
}

type TaskHandler interface {
	Pattern() string
	Decode(payload []byte) (TaskHandler, error)
	Handle(ctx context.Context, info TaskInfo) error
}
```

- `Pattern()` 是路由名，建议稳定、命名空间化（如 `"send:email"`、`"order.close"`），为空时 `Enqueue` 与 `Handle` 返回 error。
- `Encode()` 返回原始 payload 字节；框架不解析、不改写，`reserve` 原样交给 `Decode`。`Enqueue` 对编码结果做 `1MB` 软上限校验，超限在写 Redis 前返回 error。大对象应外置存储并传引用 ID。
- `Handle` 消费时先调用注册原型的 `Decode(payload)` 得到**新的任务实例**，再在该新实例上调用 `Handle(ctx, info)`；原型不承载业务数据，避免并发污染 receiver。`Decode` 必须返回非 nil 的新实例，不要返回原型自身；返回 `(nil, nil)` 视为解码失败。
- 不提供内嵌基类；运行期路由名由 `TaskInfo.Pattern` 提供，不依赖 receiver 保存 `pattern` 字段。

### JSON helper（可选）

```text
func EncodeJSON(v any) ([]byte, error)
func DecodeJSON[T any, PT interface {
	*T
	TaskHandler
}](payload []byte) (TaskHandler, error)
```

`DecodeJSON` 反序列化到 `new(T)` 并返回 `PT(v)`，失败时自动包装为 `Permanent(err)`；调用时写 `zctask.DecodeJSON[SendEmail](payload)`（`PT` 由约束推断）。任务也可完全不用 JSON，改用 gob / protobuf / 自定义格式。使用 `encoding/json` 时需注意：

- 只有导出字段参与编解码，建议显式 `json` tag；跨进程只约定 `Pattern` 与 payload 格式，字段不兼容在 `Decode` 阶段暴露并进死信。
- `[]byte` 会编码成 base64 字符串；要原样透传 JSON 用 `json.RawMessage`。
- `json.Unmarshal([]byte("null"), new(T))` 按标准库语义成功返回零值 `*T`，必填字段请在 `Handle` 开头校验。
- `any` / `map[string]any` 中的数字统一解成 `float64`，大整数有精度风险，不建议作为跨进程契约。
- `chan` / `func` / `NaN` / `Inf` 等不可编码值使 `EncodeJSON` 返回 error，`Enqueue` 不写 Redis。

### 运行期元数据 `TaskInfo`

| 字段 | 语义 |
|---|---|
| `ID TaskID` | 任务唯一标识，重试期间保持不变，用于日志关联；业务幂等键仍建议使用业务唯一键 |
| `Pattern string` | 本次任务的路由名，来自队列信封字段，不依赖 payload 内容 |
| `Attempt int` | 当前是第几次尝试，从 1 开始；每次 `reserve` +1，租约回收本身不增加次数 |
| `MaxAttempts int` | 最大尝试次数（含首次执行） |
| `EnqueuedAt time.Time` | 入队时刻（Redis 服务端时间换算） |
| `RunAt time.Time` | 最近一次计划执行时刻（延迟/重试时更新） |

`ctx` 只负责取消、超时、失租约与停机超时，不承载业务元数据。

## API 参考

| API | 说明 |
|---|---|
| `New(client redis.UniversalClient, keyPrefix string, opts ...Option) (*Queue, error)` | 构造队列；`client == nil`、`keyPrefix == ""` 或选项非法返回 error |
| `(q *Queue) Enqueue(ctx, task Task, opts ...EnqueueOption) (TaskID, error)` | 投递任务；`task` 接口 nil、`Pattern()` 为空、选项非法或 `Encode()` 失败时在写 Redis 前返回 error |
| `(q *Queue) Handle(task TaskHandler) error` | 注册处理器；必须在 `Run` 之前完成；重复注册、空 `Pattern`、接口 nil 返回 error |
| `(q *Queue) Run(ctx context.Context) error` | 阻塞运行消费者；ctx 取消后停止未开始动作并进入收尾；每个 `*Queue` 只能成功调用一次，不可重启；正常排空返回 `nil`，超时返回 `ErrShutdownTimeout` |
| `(q *Queue) DeadTasks(ctx, limit int) ([]DeadTask, error)` | 按最新在前返回最多 `limit` 条死信；`limit <= 0` 返回 error；列表为空返回空切片 |
| `(q *Queue) ReplayDead(ctx, id TaskID, opts ...EnqueueOption) (bool, error)` | 重放死信（重置 `attempts=0`、保留原 TaskID）；未命中返回 `(false, nil)`；非法选项在写 Redis 前返回 error |
| `(q *Queue) DeleteDead(ctx, id TaskID) (bool, error)` | 删除死信；未命中返回 `(false, nil)` |

`DeadTask` 字段：

```text
type DeadTask struct {
	ID          TaskID
	Pattern     string
	Payload     []byte // task.Encode 得到的原始字节
	Attempts    int
	MaxAttempts int
	LastError   string
	CreatedAt   time.Time
	FailedAt    time.Time
}
```

### 队列级 Option

| Option | 默认值 | 校验 | 说明 |
|---|---|---|---|
| `WithConcurrency(n int)` | `10` | `n > 0` | 单实例同时执行中的 handler 上限；槽位在 handler 返回即释放，确认 goroutine 不占槽位 |
| `WithPollInterval(d time.Duration)` | `1s` | `d > 0` | 轮询节拍：延迟晋级、过期回收与空闲拉取的周期；延迟/重试精度约一个节拍 |
| `WithLease(d time.Duration)` | `30s` | `d >= MinLease` | 租约时长；看门狗按 `Lease/3` 续期；消费者失联后约一个租约周期任务可被回收 |
| `WithShutdownTimeout(d time.Duration)` | `10s` | `d > 0` | `Run` 的 ctx 取消后等待在途 handler 返回的预算；超时后强制取消并进入 `W = 1s`、`C = 5s` 两段有界收尾 |
| `WithDefaultMaxAttempts(n int)` | `3` | `n >= 1` | 默认最大尝试次数（含首次执行）；单个任务可用 `WithMaxAttempts` 覆盖 |
| `WithRetryBackoff(base, cap time.Duration)` | `5s`, `5m` | `base > 0` 且 `cap >= base` | 第 k 次尝试失败后延迟 `min(base × 2^(k-1), cap)` 再试，倍增按饱和运算截断，不做随机抖动 |
| `WithDeadLetterMaxLen(n int)` | `1000` | `n >= 0` | 死信队列最大条数；超出时淘汰最旧死信并同步删除其任务记录；`0` 表示不限 |
| `WithMetrics(m Metrics)` | 不采集 | `m == nil` 等价不采集 | 注入外部观测扩展点；默认无成本，详见「可观测性与 metrics」 |

### 任务级 EnqueueOption

| Option | 默认值 | 校验 | 说明 |
|---|---|---|---|
| `WithDelay(d time.Duration)` | 立即执行 | `d >= 0` | 延迟 `d` 后到期；`0` 等价立即；正延迟按毫秒向上取整，保证不早于 `runAt` |
| `WithMaxAttempts(n int)` | 队列默认值 | `n >= 1` | 覆盖该任务的最大尝试次数；`1` 表示失败即进死信 |

`ReplayDead` 复用同一组 `EnqueueOption`：`WithDelay` 决定重放后的到期时刻，`WithMaxAttempts` 覆盖并同步更新任务记录的 `max_attempts`。

### 常量与错误

| 名称 | 含义 |
|---|---|
| `MinLease` | `300ms`，允许的最小租约时长；生产用途应取秒级 |
| `ErrLeaseLost` | handler ctx 因租约失效被取消时的 `context.Cause`，用 `errors.Is(context.Cause(ctx), zctask.ErrLeaseLost)` 判断 |
| `ErrShutdownTimeout` | `Run` 等待在途任务超过 `ShutdownTimeout` 时的返回值，同时是 handler ctx 的强制取消原因 |
| `ErrPermanent` / `Permanent(err)` | 不可恢复错误哨兵与包装函数；`errors.Is(err, zctask.ErrPermanent)` 为真时直接死信不重试；`Permanent(nil)` 返回 `nil` |
| `EncodeJSON` / `DecodeJSON` | 可选 JSON helper；框架自身不调用，由任务的 `Encode`/`Decode` 转调 |

其余错误（参数非法、Redis 故障、序列化失败）携带上下文信息，不额外定义哨兵；`ReplayDead` / `DeleteDead` 用 `(bool, error)` 表示是否命中死信。

## 错误语义与重试

| `Handle` / `Decode` 返回 | 队列处理 |
|---|---|
| `nil` | 成功确认（`ack`），删除任务记录与索引 |
| `Permanent(err)` / 包装 `ErrPermanent` 的错误 | 不可恢复：直接进死信、不重试，`last_error` 记录原因 |
| 其他非 nil error | 可重试：按 `min(base × 2^(attempts-1), cap)` 退避重试；尝试次数耗尽进死信 |
| `Decode` 返回 error 或 `(nil, nil)` | 不可恢复：直接进死信不重试，无论是否包装 `Permanent`；`DecodeJSON` 已自动包装 |
| panic（`Decode` / `Handle` 阶段） | 在「原型 `Decode` 分发 + 新实例 `Handle`」整段捕获 recover，记 Error 日志，按可重试错误处理，不导致消费者进程崩溃 |

- `Permanent(nil)` 返回 `nil`，等价于成功；`Permanent(err)` 保留原错误链（`errors.Is(err, 原错误)` 与 `errors.Is(err, ErrPermanent)` 均成立）。
- `WithMaxAttempts(1)` 可让普通业务错误首次失败即进死信，适合「不重试、人工处理」的任务。
- 注册期 `Pattern()`、入队期 `Encode()` 的用户代码 panic 属于同步 API 调用方错误，不捕获、直接暴露；接口 nil 显式拒绝，typed nil 指针不反射判空，请勿传入。
- 租约失效（`ErrLeaseLost`）或停机超时（`ErrShutdownTimeout`）会取消 handler ctx；此时 `Handle` 返回的 error 仍按普通错误走 `fail`，若 token 已易主则脚本返回 0、不改任务状态。
- 日志级别：进入死信、执行 panic、失租约判定、停机等待超时、确认命令失败记 ERROR；handler 错误但将重试、未注册 `Pattern` 退避重试、单次续期失败、旧持有者迟到确认被拒、迟到 handler 跳过确认记 WARN；Redis 故障恢复记 INFO。持续 Redis 故障按阶段收敛，不逐节拍刷屏；注入 `WithMetrics` 时 `EventStorageFailure` 不受该收敛影响，逐次计数。

### 未注册 Pattern 与滚动发布

`reserve` 取到任务后，若本实例注册表没有对应 `Pattern`，不视为不可恢复错误，而是按可重试错误计一次尝试并退避重试（`last_error = "未注册的任务类型: <pattern>"`，WARN 日志），给同前缀下已注册该 handler 的实例留出接管窗口；始终无实例注册时，尝试耗尽后进死信（ERROR 日志）。

新增任务类型时仍推荐先升级全部消费者再开放投递，以缩短滞留；默认重试窗口约 15s（`max_attempts=3`，退避 5s/10s），发布耗时更长时可对新类型用 `WithMaxAttempts`，或对队列用 `WithRetryBackoff` 放宽窗口（对所有任务生效）。长期需要不同 handler 集合的作业请使用不同 `keyPrefix`。

## 死信管理

- `DeadTasks(ctx, limit)` 按最新在前返回死信及 `LastError`；`limit <= 0` 返回 error。实现按 `batch` 分批 `PIPELINE` 读取任务记录；若期间某条被并发重放/删除/淘汰，则跳过该条，返回值可能少于 `limit`。
- `ReplayDead(ctx, id, opts...)` 默认立即重新入队、`attempts` 重置为 0、保留原 TaskID；可传 `WithDelay` / `WithMaxAttempts` 覆盖，非法选项在写 Redis 前返回 error，不会误删死信；未命中返回 `(false, nil)`。
- `DeleteDead(ctx, id)` 删除死信及其任务记录；未命中返回 `(false, nil)`。
- 死信列表超过 `WithDeadLetterMaxLen` 时，在进死信的同一 Lua 脚本内有界淘汰最旧条目并同步 `HDEL` 其任务记录；单次 EVAL 最多淘汰 100 条，剩余在后续失败中逐步收敛。`0` 表示不限。
- 运维侧把 `deadMaxLen` 调小且现存列表远超新上限时，可先 `LTRIM <prefix>:tq:dead 0 <newMax-1>` 并清理被裁 ID 的任务记录，或接受其逐步收敛。

## 租约与并发

- `reserve` 原子地 `attempts+1`、写入 UUID v7 token、把 ID 加入 `processing` ZSET（score = Redis 当前毫秒 + `leaseMs`）。token 由 Go 侧生成并持有，脚本不返回。
- 看门狗按 `Lease/3` 续期；`renew` 校验 token 相等且 ID 仍在 `processing`，仅更新 score，不创建缺失记录。续期返回 0、Redis 命令连续失败 2 次、或到达 `safeUntil`（基于本机单调时钟的保守截止）时判定失租约：停止看门狗，以 `ErrLeaseLost` 取消 handler ctx 并记 ERROR 日志。
- 消费者失联后，`reclaim` 把过期任务完整迁移：先 `ZREM processing` + 清空 `token`，再按 `attempts >= max_attempts` 进死信或按退避写入 `delayed`；旧持有者迟到的 `renew`/`ack`/`fail` 一律返回 0，不改动新持有者的任务。
- `ack` 校验 token 与 `processing` 成员身份，通过后原子 `ZREM processing` + `HDEL` 固定 9 个字段；`fail` 同样先断租约再写退避或死信。
- `WithConcurrency` 是**单实例**上限，不是全局总并发限制；同一 `keyPrefix` 的多实例共同消费同一队列，但任务不会在租约有效期内被两个实例同时执行。

## 优雅停机与 zcquit 接线

`Run(ctx)` 的 ctx 取消后按两阶段收尾：

1. **阶段 ① 排空（至 `ShutdownTimeout`）**：未开始的 `reserve` / `promote` / `reclaim` 立即停止；已在跑的 handler 不因退出信号取消，等待其返回（最多 `ShutdownTimeout`）。排空完成后置「已停机」，在确认收口窗口 `C = 5s` 内等已发起的 `ack`/`fail` 退出，然后返回 `nil`（上界 `ShutdownTimeout + 5s`）。
2. **阶段 ② 强制取消与两段收尾**：超时则以 `ErrShutdownTimeout` 取消所有在途 handler ctx、停止其看门狗并记 ERROR；窗口 `W = 1s` 等响应 ctx 的 handler 退出并允许发起确认，W 到点置「已停机」，窗口 `C = 5s` 等已发起确认退出（C 到点取消其独立 5s 预算 ctx 并等 goroutine 退出）；W 结束后迟到的 handler 跳过确认并记 WARN；`Run` 返回 `ErrShutdownTimeout`（总上界 `ShutdownTimeout + 1s + 5s`）。

核心不变量：`Run` 返回时库自有后台 goroutine 全部退出，此后不再发起任何**后台** Redis 调用（调用方显式触发的 `Enqueue` / 死信管理等同步 API 不受此约束）。超时后未确认任务留在 `processing`，租约自然到期后由任意消费者回收——停机时不会主动把任务放回 `ready`。

与 `zcquit` 接线约定：

1. `go func() { defer close(runDone); _ = q.Run(zcquit.GetCtx()) }()`；
2. `zcquit.AddSigHandler(0, ...)` 等 `<-runDone`，`zcquit.AddSigHandler(1, ...)` 再关闭 Redis 客户端等下游资源；
3. 最后调用 `zcquit.Listen()` 阻塞等待退出；`zctask` 不注册信号处理、不读取 `zcquit.TriggeredSignal()`。

`ShutdownTimeout` 应大于 handler 响应取消并收尾所需时间；handler 应检查 `errors.Is(context.Cause(ctx), zctask.ErrShutdownTimeout)` 尽快退出。Go 无法强制终止 goroutine，超时后仍可能有不响应 ctx 的 handler 访问业务下游，level 1 关闭资源时必须容忍，并由业务幂等兜底重复执行。

## 可观测性与 metrics

通过 `WithMetrics` 注入外部观测实现，由调用方转发到 Prometheus / OpenTelemetry 等后端；库本身不引入第三方指标依赖，未注入时热路径零堆分配。

```text
type Event struct {
    Name     string
    Count    int64
    Duration time.Duration
    Gauge    float64
    Labels   map[string]string
}
type Metrics interface { Record(Event) }
func WithMetrics(m Metrics) Option
```

**契约与约束**：

- `Record` 在库内热路径同步调用，实现必须**非阻塞**、不等待外部 I/O、不回调 `Queue` 方法，否则会拖长停机窗口 C；`Event.Labels` 每次独立构造，调用方不得就地修改。
- `Labels` 至少包含 `LabelQueue`（`keyPrefix`）；可选 `LabelPattern`（任务路由名）、`LabelStage`、`LabelOutcome`。`LabelStage` 在 `EventStorageFailure` 取存储阶段名（`promote`/`reclaim`/`reserve`/`renew`/`ack`/`fail`/`deadTasks`/`metrics:*`），在 `EventTaskFinished` 取 `none`/`decode`/`handle`/`panic`/`unregistered`；`LabelOutcome` 取 `ok`/`error`/`empty`/`hit`/`miss`/`success`/`retry`/`dead_letter`/`lease_lost`/`expired`。事件名与 label 取值是稳定契约，后续版本只增不改。
- 不要把 `task_id`、`last_error` 等高基数字段作为 label 值；单任务失败细节仍由 slog 日志提供。
- `EventStorageFailure` 在故障日志收敛**之前**逐次发出：持续故障下日志只记第一条 ERROR，metrics 仍逐次计数，可用于错误率告警与恢复确认。

**事件表**（计数事件填 `Count`，耗时事件填 `Count=1` 与 `Duration`，仪表事件填 `Gauge`）：

| 事件常量 | 值 | 语义与字段 |
|---|---|---|
| `EventEnqueue` | `zctask.enqueue` | 投递，Count=1；带 `LabelOutcome`（`ok`/`error`）；`LabelPattern` 仅在 Pattern 可得时携带（选项非法或任务为 nil 的前置校验失败发生在读取 Pattern 之前，此时无该 label） |
| `EventPromote` | `zctask.promote` | 延迟晋级，Count=本次晋级条数；带 `LabelOutcome`（`ok`/`error`） |
| `EventReclaim` | `zctask.reclaim` | 过期租约回收，Count=本次扫描条数；带 `LabelOutcome`（`ok`/`error`） |
| `EventReserve` | `zctask.reserve` | 取任务，Count=1；带 `LabelOutcome`（`hit`/`empty`/`error`） |
| `EventRenew` | `zctask.renew` | 看门狗续期，Count=1；带 `LabelOutcome`（`ok`/`expired`/`error`） |
| `EventTaskFinished` | `zctask.task_finished` | 执行并确认结束，Count=1、Duration=handler 耗时；带 `LabelPattern`、`LabelStage`、`LabelOutcome`（`success`/`retry`/`dead_letter`/`lease_lost`/`error`） |
| `EventDeadReplay` | `zctask.dead_replay` | 死信重放，Count=1；带 `LabelOutcome`（`hit`/`miss`/`error`） |
| `EventDeadDelete` | `zctask.dead_delete` | 死信删除，Count=1；带 `LabelOutcome`（`hit`/`miss`/`error`） |
| `EventDeadList` | `zctask.dead_list` | 死信列表查询，Count=1；带 `LabelOutcome`（`ok`/`error`）；存储失败时另发 `EventStorageFailure`（`stage=deadTasks`） |
| `EventStorageFailure` | `zctask.storage_failure` | 单次存储命令失败，Count=1；带 `LabelStage`（逐次计数，不随日志收敛） |
| `EventLeaseLost` | `zctask.lease_lost` | 看门狗判定失租约，Count=1；带 `LabelPattern` |
| `EventConfirmSkipped` | `zctask.confirm_skipped` | 停机后迟到 handler 跳过确认，Count=1；带 `LabelPattern` |
| `EventShutdownTimeout` | `zctask.shutdown_timeout` | 停机等待超时，Count=1 |
| `EventQueueDepthReady` | `zctask.queue_depth.ready` | Gauge=ready 待执行条数 |
| `EventQueueDepthDelayed` | `zctask.queue_depth.delayed` | Gauge=delayed 延迟/重试条数 |
| `EventQueueDepthProcessing` | `zctask.queue_depth.processing` | Gauge=processing 在途租约条数 |
| `EventQueueDepthDead` | `zctask.queue_depth.dead` | Gauge=dead 死信条数 |
| `EventQueueDelayedLagMs` | `zctask.queue_delayed_lag_ms` | Gauge=最早到期任务已逾期毫秒（无到期任务为 0） |
| `EventQueueExpiredProcessing` | `zctask.queue_expired_processing` | Gauge=processing 中租约已过期条数 |

**队列深度采集成本**：6 项仪表事件仅在注入 Metrics 时按轮询节拍采集，每节拍额外执行 `TIME` + `LLEN`×2 + `ZCARD`×2 + `ZCOUNT` + `ZRANGEBYSCORE` 共 7 条 Redis 命令（默认 1s 节拍即约 7 QPS/实例），到期时刻统一取 Redis 服务端时间，与 delayed/processing 的 score 同源。同一 `keyPrefix` 的多实例会重复采集同一全局 key 的状态，告警规则应按队列聚合而非按实例累加。

**接入示例**（演示把 `Event` 转发到 `slog`，生产环境改为对接指标后端）：

```go
package main

import (
	"context"
	"log/slog"
	"os"
	"time"

	"github.com/buexplain/zckg/zctask"
	"github.com/redis/go-redis/v9"
)

// printMetrics 仅作演示：生产环境应转发到 Prometheus / OpenTelemetry 等后端。
type printMetrics struct{}

func (printMetrics) Record(e zctask.Event) {
	slog.Default().Info("zctask metric",
		"name", e.Name,
		"count", e.Count,
		"duration_ms", e.Duration.Milliseconds(),
		"gauge", e.Gauge,
		"labels", e.Labels)
}

type Ping struct{}

func (p *Ping) Pattern() string                                 { return "ping" }
func (p *Ping) Encode() ([]byte, error)                          { return zctask.EncodeJSON(p) }
func (p *Ping) Decode([]byte) (zctask.TaskHandler, error)       { return &Ping{}, nil }
func (p *Ping) Handle(context.Context, zctask.TaskInfo) error   { return nil }

func main() {
	client := redis.NewClient(&redis.Options{Addr: "127.0.0.1:6379"})
	defer func() { _ = client.Close() }()
	q, err := zctask.New(client, "myapp:orders", zctask.WithMetrics(printMetrics{}))
	if err != nil {
		slog.Default().Error("构造队列失败", "error", err)
		os.Exit(1)
	}
	if err := q.Handle(&Ping{}); err != nil {
		slog.Default().Error("注册任务失败", "error", err)
		os.Exit(1)
	}
	if _, err := q.Enqueue(context.Background(), &Ping{}, zctask.WithDelay(time.Second)); err != nil {
		slog.Default().Error("投递失败", "error", err)
		os.Exit(1)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := q.Run(ctx); err != nil && err != zctask.ErrShutdownTimeout {
		slog.Default().Error("消费退出", "error", err)
		os.Exit(1)
	}
}
```

## 接入要点与常见问题

- **前缀隔离**：`keyPrefix` 必填，派生该队列的全部 5 个 Redis key；不同前缀在同一 Redis DB 下互不竞争、互不可见。前缀一旦投入使用应保持稳定，改名等于换成全新空队列。同一个 `redis.UniversalClient` 可被多个 `*Queue` 与多个 goroutine 共享。
- **Redis Cluster**：所有脚本在一次 EVAL 中访问同一队列的 5 个固定 key，部署方必须在 `keyPrefix` 中带 hash tag（如 `"{myapp}:orders"`）保证同槽；`New` 不校验也不自动补 tag，漏配会在首个 EVAL 报 CROSSSLOT。`redis.Ring` 等客户端侧分片同样需保证 5 个 key 落同一节点，不纳入支持范围；需要水平分散时用不同 `keyPrefix`（不同 hash tag）拆成多个队列。
- **容量与规模**：活跃任务集中在单个 `<prefix>:tq:tasks` HASH 和同槽固定 key 上，单个 HASH 的字段数、payload 总量与单 key 吞吐即该队列的容量上限；初版不做自动分片，payload 只放小型必要字段。
- **生命周期**：`New` 之后即可 `Enqueue`；`Handle` 必须在 `Run` 启动前完成；`Run` 每个 `*Queue` 只能成功调用一次，不可重启（需重启时重新 `New`）。`Run` 的 ctx 为 nil 或未注册 handler 时返回 error 且不消耗生命周期；Redis 临时故障不使 `Run` 退出，只按节拍重试。
- **顺序与精度**：`ready` 为 FIFO，但延迟/重试任务到期后进入队尾；多消费者并发下不保证全局执行顺序；只保证「不早于 `runAt`」，实际执行受轮询节拍与并发槽位影响。
- **投递重试**：`Enqueue` 返回错误时无法区分「未写入」与「写入成功但回包丢失」，调用方重放投递同样需要业务幂等或业务键去重。
- **日志与巡检**：框架日志使用 `slog.Default()`，携带 `"zckg", "zctask"` 及 `task_id`、`pattern`、`attempt` 等字段，按阶段收敛；故障次数、任务耗时与队列深度通过 `WithMetrics` 获取（见「可观测性与 metrics」），未接入时的临时人工巡检命令见 [maintainers.md](maintainers.md#无-metrics-时的巡检命令)。
