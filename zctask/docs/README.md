# zctask 设计稿（v0.4）

> 状态：**设计已定稿，尚未实现**。第 11 节记录了全部已拍板决策；后续按本稿落地代码，实现完成后按仓库文档约定拆出 `usage.md`（使用者）与 `maintainers.md`（维护者），本文件保留为模块总览。

`zctask` 是**基于 Redis 的异步任务队列**模块：生产者把任务投递到由 `keyPrefix` 隔离的队列，消费者（单进程或多进程多实例）并发拉取执行。支持延迟任务、失败重试（指数退避）、死信队列、租约续期与失联取消、优雅停机。投递语义为 **at-least-once**，任务处理必须幂等。

- 模块路径：`github.com/buexplain/zckg/zctask`
- 依赖：`github.com/redis/go-redis/v9`（`v9.24.1`）；任务 ID 与租约 token 沿用 Go 1.27 标准库 `uuid` 的 `NewV7`（与 `zclock` 一致）
- Go 版本要求 **1.27.0+**（`Enqueue[T]` / `Handle[T]` 使用 Go 1.27 的方法级类型参数语法）
- 与其他 `zckg` 模块无依赖关系（不依赖 `zclock`/`zccorn`/`zcquit`；停机信号通过调用方传入 `Run(ctx)` 的 ctx 接入，可与 `zcquit` 组合使用）

## 1. 能力边界

| 做 | 不做 |
|---|---|
| 异步投递与消费：同一 `keyPrefix` 可被多个消费者实例并发消费 | exactly-once：进程崩溃、租约过期回收、确认回包丢失都会导致任务再次执行，业务副作用必须自带幂等键 |
| 延迟任务：`WithDelay` 投递，到期前不可被取走；到期后进入 ready 队尾 | 精确到点执行：延迟/重试精度约一个轮询间隔，且只保证「不早于 runAt」，不抢占已有 ready 积压 |
| 失败重试：最大尝试次数（默认 3）与指数退避（默认 5s 起、上限 5m、×2） | 按任务优先级调度、饥饿保护、并发加权 |
| 死信队列：重试耗尽、租约过期耗尽、不可恢复错误进入死信；可列出、重放、删除，默认上限 1000 条淘汰最旧 | 任务去重/唯一键、任务取消、任务结果回传与状态查询、工作流编排 |
| 租约与续期：任务取出后进入带可见性超时的租约状态，看门狗续期；失去租约以 `ErrLeaseLost` 取消 handler ctx | 周期调度（用 `zccorn`）；非 Redis 存储后端 |
| 优雅停机：收到退出信号后未开始的动作立即停止，已在跑的任务等待跑完（最多 `ShutdownTimeout`） | 进程信号接管：库不注册信号处理，由调用方把取消后的 ctx（通常为 `zcquit.GetCtx()`）交给 `Run`；也不干预任务内部是否响应退出信号 |
| 自定义 `keyPrefix`：同一 Redis 同一 DB 下多个队列命名空间互不干扰，可共享同一个 Redis 客户端 | 跨进程 payload 类型契约校验：生产与消费只靠显式任务类型名 + JSON 字段约定，结构不兼容由消费端解码阶段暴露 |
| 可观测性：`slog.Default()` 日志按任务与阶段收敛 | Redis Cluster 自动分片：所有 Lua 脚本都访问同一队列的多个 key，集群部署需在 `keyPrefix` 中带 hash tag（见 5.3） |

## 2. API 总览

```go
// 构造：keyPrefix 必填，派生该队列的全部 Redis key
func New(client redis.UniversalClient, keyPrefix string, opts ...Option) (*Queue, error)

// 入队：泛型方法（Go 1.27 方法级类型参数）
func (q *Queue) Enqueue[T any](ctx context.Context, taskType string, payload T, opts ...EnqueueOption) (TaskID, error)

// 注册任务处理器：必须在 Run 之前调用；taskType 唯一
func (q *Queue) Handle[T any](taskType string, handler func(ctx context.Context, payload T) error) error

// 阻塞运行消费者：ctx 取消触发优雅停机，正常排空返回 nil
func (q *Queue) Run(ctx context.Context) error

// 死信管理
func (q *Queue) DeadTasks(ctx context.Context, limit int) ([]DeadTask, error)
func (q *Queue) ReplayDead(ctx context.Context, id TaskID, opts ...EnqueueOption) (bool, error)
func (q *Queue) DeleteDead(ctx context.Context, id TaskID) (bool, error)
```

生产者与消费者可以分属不同进程，只要连接同一 Redis 并使用同一 `keyPrefix`；也可以在同一进程里构造一个 `*Queue` 同时入队和消费。只做生产者的进程不需要调用 `Run`，也不需要注册 handler。

### 2.1 最小示例（结合 `zcquit` 优雅退出）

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
	To      string `json:"to"`
	Subject string `json:"subject"`
}

func main() {
	client := redis.NewClient(&redis.Options{
		Addr:                  "127.0.0.1:6379",
		ContextTimeoutEnabled: true,
	})

	q, err := zctask.New(client, "myapp:orders") // 自定义前缀：该 Redis DB 下可并存多个队列
	if err != nil {
		slog.Default().Error("构造队列失败", "error", err)
		os.Exit(1)
	}

	// 注册 handler：在 Run 之前调用（T 由 handler 形参推断，框架负责 JSON 解码）
	if err := q.Handle("mail.send", func(ctx context.Context, p SendEmail) error {
		slog.Default().Info("发送邮件", "to", p.To, "subject", p.Subject)
		return nil
	}); err != nil {
		slog.Default().Error("注册任务失败", "error", err)
		os.Exit(1)
	}

	// 投递一个 5 秒后的延迟任务（T 由 payload 实参推断；默认最多尝试 3 次）
	if _, err := q.Enqueue(zcquit.GetCtx(), "mail.send",
		SendEmail{To: "a@example.com", Subject: "hello"},
		zctask.WithDelay(5*time.Second),
	); err != nil {
		slog.Default().Error("投递任务失败", "error", err)
		os.Exit(1)
	}

	// 消费者在独立协程运行，把 zcquit.GetCtx() 交给 Run：
	//   - 收到退出信号后，未开始的动作（取新任务、延迟晋级、过期回收）立即停止；
	//   - 已在执行的任务不因退出信号取消 handler ctx，等待其跑完（最多 ShutdownTimeout）；
	//   - 任务体内部是否响应 zcquit.GetCtx() 或 handler ctx，由任务自己决定，zctask 管不到。
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		if err := q.Run(zcquit.GetCtx()); err != nil && !errors.Is(err, zctask.ErrShutdownTimeout) {
			slog.Default().Error("消费退出", "error", err)
		}
	}()

	// level 0：等待消费者完全退出（含在跑任务跑完）后才返回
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

## 3. 泛型 `Enqueue[T]` 与 `Handle[T]`

### 3.1 方法级类型参数

Go 1.27 支持在方法上声明类型参数，因此入队与注册直接做成 `*Queue` 的方法，调用处通常无需显式写类型实参，由实参/形参推断 `T`：

```go
type SendEmail struct {
	To      string `json:"to"`
	Subject string `json:"subject"`
}

// T 从 payload 实参推断为 SendEmail
id, err := q.Enqueue(ctx, "mail.send", SendEmail{To: "a@example.com", Subject: "hi"},
	zctask.WithDelay(5*time.Second))

// T 从 handler 形参推断为 SendEmail
err = q.Handle("mail.send", func(ctx context.Context, p SendEmail) error {
	return sendMail(ctx, p)
})
```

需要显式指定类型实参时（如 payload 类型无法从实参唯一推断，或想固定为接口/别名类型），也可以写成 `q.Enqueue[SendEmail](ctx, "mail.send", payload)` / `q.Handle[SendEmail]("mail.send", handler)`。

考虑了两种替代形态，初版不采用：

| 形态 | 取舍 |
|---|---|
| 包级函数 `zctask.Enqueue[T](ctx, q, taskType, payload, opts...)` | 与 `*Queue` 的状态割裂，多传一个 `q` 参数；`Run`/`DeadTasks` 等方法又在 `*Queue` 上，API 风格不统一 |
| 非泛型 `func (q *Queue) Enqueue(ctx, taskType string, payload any, opts ...) (TaskID, error)` | API 面更小，但调用处传入任意值无类型提示，handler 侧仍要手写 `json.Unmarshal` 样板与类型断言 |
| 泛型包装类型 `Producer[T]`（`p := NewProducer[SendEmail](q, "mail.send"); p.Enqueue(ctx, payload)`） | 与「一个队列承载多种任务类型」的用法不搭：每种任务类型要额外持有并传递一个包装对象 |

### 3.2 泛型带来的好处

1. **编译期形状约束**：投递时入参类型与 `T` 一致，handler 直接拿到 `T`，不需要 `any` 断言；类型写错在编译期暴露。
2. **省去序列化样板**：框架在 `Enqueue` 内做 `json.Marshal(payload)`、在 `Handle` 内做 `json.Unmarshal` 到 `T`，两端调用代码只关心业务结构。
3. **序列化失败前置**：`T` 含不可 JSON 编码的类型（`chan`/`func`/`math.NaN()` 等）时，`Enqueue` 在发 Redis 命令前就返回 `error`，不会写入任何键。
4. **对称性与调用风格统一**：生产端投递 `T`、消费端接收 `T`，且 `Enqueue`/`Handle`/`Run`/死信管理全部是 `*Queue` 的方法，不需要在方法调用与包级函数之间切换。
5. **类型实参可推断**：绝大多数场景直接写 `q.Enqueue(ctx, "mail.send", payload)` 与 `q.Handle("mail.send", func(ctx, p SendEmail) error {...})`，泛型只体现在 handler 的参数类型上，不增加调用噪音。

### 3.3 payload 类型与泛型边界

`T` 的约束是 `any`，**不限于 struct**：框架对 payload 只做 `encoding/json` 的 `Marshal`（入队）与 `Unmarshal`（消费），任何可 JSON 编解码的 Go 类型都可以作为 payload：

| 类型类别 | 示例 `T` | 说明 |
|---|---|---|
| 基础类型 | `string`、`int`、`int64`、`uint64`、`float64`、`bool` | 原生 JSON 标量；未标注类型的常量 `42` 会被推断为 `int`，需要 `int64` 时显式写 `int64(42)` |
| 结构体 | `SendEmail` | 最常用；只有导出字段参与编解码，字段语义由 `json` 标签决定 |
| 切片 / 数组 / map | `[]int64`、`map[string]string` | 原生 JSON 数组与对象 |
| 指针 | `*SendEmail` | `nil` 序列化为 `null`；消费端解回指针得到 `nil`，handler 需自行判空 |
| 原始 JSON | `json.RawMessage` | 原样透传，不二次转义；适合通用转发类任务 |
| 接口 / 泛型容器 | `any`、`map[string]any` | 语法上允许，但数字统一解成 `float64`，大整数存在精度风险，不建议作为跨进程契约 |

```go
// 基础类型
if _, err := q.Enqueue(ctx, "counter.bump", int64(1)); err != nil { /* ... */ }
err := q.Handle("counter.bump", func(ctx context.Context, delta int64) error {
	return bump(ctx, delta)
})

// 字符串
if _, err := q.Enqueue(ctx, "user.sync", "u-1001"); err != nil { /* ... */ }
err = q.Handle("user.sync", func(ctx context.Context, uid string) error {
	return syncUser(ctx, uid)
})

// 切片 / map 同理
_, err = q.Enqueue(ctx, "tags.refresh", []int64{1, 2, 3})
```

使用约束与边界：

- **两端 `T` 通过 `taskType` 字符串 + JSON 值对齐，不是同一个编译期类型**：生产端与消费端各写各的 `T`；只要 JSON 形状兼容即可正常解码。任务类型名是显式的 `taskType` 字符串，不是从 Go 类型名/包路径推导的（类型重命名、包移动、不同二进制版本都不该破坏跨进程兼容）。
- **类型不匹配在消费端解码阶段暴露**：例如生产端投字符串、消费端按 `int` 解，或数值超出目标整型范围，`Unmarshal` 失败按不可恢复错误处理，直接进入死信并记录 `last_error`（见 6.4），不重试、不消耗重试预算。
- **`json.Unmarshal` 的 `null` 语义**：`null` 解到指针/T 为 `nil`；解到非指针的基础类型或字段时标准库不报错、保持零值（`encoding/json` 既有行为，库不额外校验）。
- **`T` 必须可被 `encoding/json` 序列化**：含不可编码类型（`chan`、`func`、`math.NaN()`、`math.Inf` 等）时，`Enqueue` 在发 Redis 命令前就返回 `error`，不写入任何键。
- **`[]byte` 会被编码成 base64 字符串**：两端都用 `[]byte` 时能对称还原，但存储形态不是原始字节；需要原样透传 JSON 时用 `json.RawMessage`（它实现 `json.Marshaler`，在任务记录里保持原始字节）。
- **`taskType` 与 payload 的 Go 类型没有绑定关系**：多个任务类型可以复用同一个 `T`，同一个 `taskType` 在两端使用不同的 Go 类型别名/包装也允许（只要 JSON 兼容）。
- **不提供非泛型重载**：需要直接传原始 JSON 时，`q.Enqueue(ctx, "type", json.RawMessage(data), opts...)` 即可。
- **payload 体积不设硬上限**：受 Redis 单值大小与内存约束，建议只放小型必要字段，大对象存外部存储并传引用 ID。

### 3.4 任务类型名与 handler 注册

- `taskType` 由调用方显式给出，建议稳定、命名空间化（如 `"mail.send"`、`"order.close"`）；为空时 `Enqueue` 与 `Handle` 都返回 `error`。
- 同一 `*Queue` 上重复注册同一 `taskType`、handler 为 `nil`、在 `Run` 开始后或停止后调用 `Handle`，一律返回 `error`。
- **同一 `keyPrefix` 的所有消费者应注册同一套 handler**：任务被任一个消费者取到后若本进程没有对应 handler，会直接进入死信（不重试）。需要不同处理器集合的作业请使用不同的 `keyPrefix`（见 5.3）；滚动发布新增任务类型时，先完成全部消费者升级或启用新前缀后再投递新类型。

## 4. 配置项、默认值与错误

### 4.1 队列级 `Option`

| Option | 默认值 | 校验 | 说明 |
|---|---|---|---|
| `WithConcurrency(n int)` | `10` | `n > 0` | 单实例同时执行中的 handler 上限；达到上限后暂停取任务 |
| `WithPollInterval(d time.Duration)` | `1s` | `d > 0` | 轮询节拍：延迟任务晋级、过期租约回收、空闲拉取都按它进行；延迟/重试精度约一个节拍。有就绪任务时连续取任务不等待节拍 |
| `WithLease(d time.Duration)` | `30s` | `d >= MinLease` | 任务可见性超时（租约时长）；看门狗按 `Lease/3` 续期；消费者崩溃后最多约 `Lease` 可被其他消费者回收 |
| `WithShutdownTimeout(d time.Duration)` | `10s` | `d > 0` | `Run` 的 ctx 取消后等待在途 handler 返回的预算 |
| `WithDefaultMaxAttempts(n int)` | `3` | `n >= 1` | 任务的默认最大尝试次数；单个任务可用 `EnqueueOption` 的 `WithMaxAttempts` 覆盖 |
| `WithRetryBackoff(base, cap time.Duration)` | `5s`, `5m` | `base > 0` 且 `cap >= base` | 第 k 次尝试失败后延迟 `min(base × 2^(k-1), cap)` 再试（k 为已尝试次数）；默认基数取 `5s`（3 次尝试下总重试窗口约 15s，给依赖抖动留出余地）；初版不做随机抖动 |
| `WithDeadLetterMaxLen(n int)` | `1000` | `n >= 0` | 死信队列最大条数；超出时淘汰最旧死信并同步删除其任务记录；`0` 表示不限 |

构造期校验失败（`client == nil`、`keyPrefix == ""`、任一 Option 取值非法）时 `New` 返回 `error`，不返回半成品的 `*Queue`：`keyPrefix` 缺失会让所有队列挤在同一组 key 上；非法值直接决定租约/重试口径，静默兜底只会把错误推迟到运行期。

### 4.2 任务级 `EnqueueOption`

| Option | 默认值 | 校验 | 说明 |
|---|---|---|---|
| `WithDelay(d time.Duration)` | 无（立即执行） | `d >= 0` | 延迟 `d` 后到期；`0` 等价立即执行；负数返回 `error` |
| `WithMaxAttempts(n int)` | 队列默认值 | `n >= 1` | 覆盖该任务的最大尝试次数；`1` 表示失败即进死信 |

### 4.3 导出常量与错误

| 名称 | 值 | 含义 |
|---|---|---|
| `MinLease` | `300ms` | 允许的最小租约时长：保证每 `Lease/3` 续期间隔至少 100ms（与 `zclock.MinTTL` 同口径）；生产用途应取秒级 |
| `ErrLeaseLost` | `errors.New("zctask: 已失去租约")` | handler ctx 因租约失效被取消时的 `context.Cause`，用 `errors.Is(context.Cause(ctx), zctask.ErrLeaseLost)` 判断 |
| `ErrShutdownTimeout` | `errors.New("zctask: 停机等待超时，强制取消任务")` | `Run` 等待在途任务超过 `ShutdownTimeout` 时：handler ctx 的强制取消原因，同时作为 `Run` 的返回值 |

其余错误（参数非法、Redis 故障、序列化失败等）携带上下文信息（如任务 ID、类型、阶段），不额外定义哨兵；`ReplayDead` / `DeleteDead` 用 `(bool, error)` 表示「是否命中死信」，不引入 NotFound 哨兵。

### 4.4 生命周期与 `Run`

- `New` 之后即可 `Enqueue`；`Run` 每个 `*Queue` 只能成功调用一次（运行中或已停止时再次调用返回 `error`）。
- `Run` 启动前若未注册任何 handler，返回 `error`（空消费者没有意义，应尽早暴露配置错误）。
- `Handle` 只能在 `Run` 启动前调用；`Run` 返回后但进程未退出时，`Enqueue` 仍可用（生产者可复用同一实例），但消费者不能重启（需要重启时重新 `New`）。
- `Run` 正常排空后返回 `nil`；等待超时返回 `ErrShutdownTimeout`（并记一条 Error 日志）；Redis 临时故障不使 `Run` 退出（按轮询节拍重试并收敛日志），只有调用方 ctx 取消才停机。

## 5. Redis 数据模型与显式前缀隔离

### 5.1 Key 布局

所有 key 都以前缀开头：`<keyPrefix>:tq:<槽位>`，每个队列固定 5 个 key：

| Key | 类型 | 内容 |
|---|---|---|
| `<prefix>:tq:ready` | LIST | 待执行任务 ID；入队/晋级/重试入队用 `RPUSH` 入尾，取任务用 `LPOP` 出队头（FIFO） |
| `<prefix>:tq:delayed` | ZSET | 延迟/重试任务 ID，member = 任务 ID，score = 到期时刻（Unix 毫秒，来自 Redis 服务端时间） |
| `<prefix>:tq:processing` | ZSET | 已租用任务 ID，member = 任务 ID，score = 租约到期时刻（Unix 毫秒，来自 Redis 服务端时间） |
| `<prefix>:tq:dead` | LIST | 死信任务 ID；`LPUSH` 新失败任务入头，超上限 `LTRIM` 淘汰队尾最旧条目 |
| `<prefix>:tq:tasks` | HASH | 任务记录，field 为 `<taskID>:<字段名>`，见下表 |

`<prefix>:tq:tasks` 的字段（都带 `<taskID>:` 前缀，删除/淘汰时统一 `HDEL`）：

| 字段后缀 | 示例值 | 说明 |
|---|---|---|
| `type` | `mail.send` | 任务类型名，与 handler 注册名对应 |
| `payload` | `{"to":"a@example.com"}` | `Enqueue` 时 `json.Marshal` 得到的原始 JSON 文本，之后任何 Lua 脚本都不改写它 |
| `attempts` | `0` | 已尝试次数；每次 `reserve` 原子加 1 |
| `max_attempts` | `3` | 该任务的最大尝试次数（入队时固化） |
| `created_at` | `1767225600000` | 入队时刻，Unix 毫秒 |
| `run_at` | `1767225605000` | 最近一次计划执行时刻（延迟/重试时更新），Unix 毫秒 |
| `token` | `019a...` | 当前租约 token（UUID v7），仅在 processing 期间非空；用于续期/确认时校验归属 |
| `last_error` | `...` | 最近一次失败原因，截断到 1024 字节；进入死信后保留 |
| `failed_at` | `1767225610000` | 进入死信的时刻；重试/重放时清空 |

统一存在一个 HASH 里，而不是每个任务一个 `task:<id>` key，是为了让所有 Lua 脚本只操作**固定的 5 个 key**、不动态构造 key：这样脚本天然可在 Redis Cluster 的同一 hash slot 中执行，也避免大量小 key 的元数据开销。`payload` 原始文本由 Go 侧编解码，Lua 只读写字段，不解析 JSON，不存在重序列化导致的数字精度/转义变化。

### 5.2 时间口径：以 Redis 服务端时间（TIME）为准

所有到期时刻（延迟 `runAt`、租约 `leaseUntil`、重试 `retryAt`、死信 `failedAt`、创建时刻）都在 Lua 脚本内通过 `redis.call("TIME")` 计算：Go 侧只传**时长**（`delayMs`、`leaseMs`、`baseMs`/`capMs`），不传绝对时间戳。这样多台业务机与 Redis 之间存在时钟漂移时，延迟、租约过期与回收的判断仍以 Redis 时间为唯一基准，不会出现「消费者本机时钟慢导致租约提前被回收」或「生产者本机时钟快导致延迟任务长期不到期」。

日志与 `DeadTask` 对外暴露的时间由这些毫秒时间戳转换为 `time.Time`（UTC）。

### 5.3 前缀隔离规则

1. `keyPrefix` 必填、非空；两个使用不同 `keyPrefix` 的 `*Queue` 在同一 Redis、同一 DB 下**没有任何共享 key**，可各自独立做生产者/消费者，互不竞争、互不可见。
2. 所有 key 都由 `<prefix>:tq:<固定槽位>` 派生（任务 ID 只作为 list/zset 成员和 HASH field 出现，不参与 key 名），不同前缀的 key 集合不会重合。
3. `keyPrefix` 一旦投入使用应保持稳定：改名等于换成一个全新的空队列，旧前缀下的 ready/delayed/processing/dead/tasks 全部成为无人消费的孤儿（滚动发布期间新旧版本前缀不一致会出现「投递了没人消费」或「同一任务被两套队列各跑一遍」）。
4. 建议 `keyPrefix` 使用可读的 ASCII 标识（如 `"myapp:orders"`、`"order-worker"`），不要使用会被其他业务代码手工删改的 key 空间；手工删除这些 key 等价于丢弃队列状态。
5. **Redis Cluster 部署**：所有 Lua 脚本在一次调用中访问同一队列的多个 key，要求这些 key 落在同一 hash slot。请在 `keyPrefix` 中包含 hash tag，例如 `"{myapp}:orders"`（派生出的 key 形如 `{myapp}:orders:tq:ready`，全部同槽）；单机/Sentinel 部署无此要求。初版不自动改写前缀、不自动加 hash tag。
6. 同一个 `redis.UniversalClient` 可被多个 `*Queue` 与多个 goroutine 共享（客户端本身并发安全，与 `zclock` 约定一致）。

## 6. 状态机、Lua 原子操作与语义

### 6.1 状态机

```text
                  Enqueue(立即)                 Reserve
   (无) ───────────────────────────▶ ready ────────────────▶ processing(已租用)
    │                                 ▲                          │
    │ Enqueue(延迟>0)                  │ Promote(到期)             │
    └─────────────▶ delayed ──────────┘                          │
                       ▲                                         │
                       │ Fail/Reclaim(attempts < max)            │
                       └─────────────────────────────────────────┤
                                                                  │
                      Ack(成功) ─────▶ 删除任务记录（完成）        │
                                                                  │
                      Fail/Reclaim(attempts >= max) ────────┐    │
                      未注册类型 / JSON 解码失败（立即，不重试） │    │
                                                             ▼    ▼
                                                           dead(死信)
                                                             │
                                    ReplayDead ──▶ attempts=0 回到 ready/delayed
                                    DeleteDead ──▶ 删除死信与任务记录
```

- `attempts` 在每次 `Reserve` 时原子加 1（首次执行时为 1）。失败路径判断 `attempts >= max_attempts` 决定重试还是进死信。
- 延迟任务到期后进入 `ready` **队尾**，不抢占已在 ready 中的任务；重试任务与租约过期回收任务同样走 `delayed` 再晋级。
- 资源类型定义之外没有任何隐式状态：是否在 ready/delayed/processing/dead 完全由索引结构与任务记录共同表达，且每次迁移都在单个 Lua 脚本内原子完成。

### 6.2 Lua 脚本清单（一次 `EVAL` 完成全部状态校验与写入）

| 脚本 | 操作 | 原子动作与关键约束 |
|---|---|---|
| `enqueue` | 投递 | 取 Redis TIME 计算 `created_at`/`run_at`；`HSET` 任务记录；`delayMs > 0` 则 `ZADD delayed runAt id`，否则 `RPUSH ready id` |
| `promote` | 延迟晋级 | `ZRANGEBYSCORE delayed -inf now LIMIT 0 batch`，逐条 `ZREM delayed` + `RPUSH ready`；并发消费者不会重复晋级 |
| `reserve` | 取任务建租约 | `LPOP ready`；`HINCRBY attempts 1`；`HSET token=<新 token>`；`ZADD processing now+leaseMs id`；返回 `type/payload/attempts/max_attempts/created_at`。若记录缺失（异常孤儿 ID）则跳过并清理索引，不阻塞队列 |
| `renew` | 看门狗续期 | 先校验 `HGET token == 当前 token` 且 `ZSCORE processing id` 存在，才 `ZADD processing now+leaseMs id`；**绝不创建**缺失的任务记录或 processing 成员；不匹配返回 0 由 Go 侧判定失租约 |
| `ack` | 成功确认 | 校验 token 归属与 processing 成员身份；匹配则 `ZREM processing` + `HDEL` 该任务全部字段；不匹配返回 0，不做任何修改（旧持有者不能删除新持有者的任务） |
| `fail` | 失败确认 | 校验 token 归属与成员身份；`attempts >= max_attempts` 则 `ZREM processing`、写 `last_error`/`failed_at`、`LPUSH dead`（超上限时弹出最旧条目并 `HDEL` 其任务记录）；否则计算退避时长、`ZREM processing`、写 `last_error`、`ZADD delayed retryAt` |
| `reclaim` | 过期租约回收 | `ZRANGEBYSCORE processing -inf now LIMIT 0 limit`；对每条：记录缺失则清理索引；`attempts >= max_attempts` 则进死信（同上限淘汰规则）；否则按退避重新 `ZADD delayed`；全程原子，不依赖原 token 存在 |
| `replayDead` | 死信重放 | 先 `LREM dead 1 id` 命中才继续（未命中返回 0，绝不动活跃任务）；命中则重置 `attempts=0`、清空 `token`/`last_error`/`failed_at`，按 `delayMs` 进 `delayed` 或 `ready`（保留原 TaskID） |
| `deleteDead` | 删除死信 | 先 `LREM dead 1 id`，命中才 `HDEL` 任务记录；未命中返回 0（绝不动活跃任务） |

所有脚本的 `KEYS` 只包含 `<prefix>:tq:` 下的固定槽位 key（`ready`/`delayed`/`processing`/`dead`/`tasks`）；token 由 Go 侧每次 `Reserve` 生成新的 UUID v7，续期、确认都在 Lua 内先校验 token 再写入，杜绝「先读后写」竞态与误确认。

### 6.3 租约、续期与失联

Reserve 成功后，worker 为该任务启动看门狗（策略与 `zclock` 同源）：

| 项目 | 取值/规则 |
|---|---|
| 续期间隔 | `Lease / 3` |
| 单次续期命令预算 | `min(5s, Lease / 6)`（库自己掐表，不完全依赖客户端 ctx 行为） |
| 判定失租约 | ① 续期返回 0（token 不匹配、processing 成员不存在）；② 连续 2 次续期失败（单次抖动不中止任务）；③ 到达租约安全截止时间（再续期也来不及在过期前停下任务） |
| 失租约动作 | 停止看门狗，以 `ErrLeaseLost` 作为取消原因取消 handler ctx，并记一条 Error 日志 |
| 最长运行时长 | 不设上限（与 `zclock` 的 24h 兜底不同）：任务执行多久就续期多久，由 handler 自行响应 ctx 与停机预算约束 |

与 `zclock` 不同，这里不直接复用 `zclock.RedisLock`：任务的「出队 + 建租约」必须与状态变更在同一个 Lua 脚本内原子完成，而 `zclock` 的锁是独立的 key 与独立的取锁协议，两步执行会在中间留下崩溃丢任务的窗口。因此 `zctask` 自带基于 `processing` ZSET + token 字段的轻量租约，但沿用相同的 token 校验与看门狗策略。

handler ctx 的取消规则：

- handler ctx **不由** `zcquit.GetCtx()` 直接派生：库不向任务注入退出信号，退出信号只取消 `Run` 的 ctx；
- 正常返回、优雅停机排空期间**不会**取消 handler ctx；
- 只有失租约（`ErrLeaseLost`）或停机等待超过 `ShutdownTimeout` 强制取消（`ErrShutdownTimeout`）才会取消；
- 任务内部是否自行监听 `zcquit.GetCtx()`、是否尊重 handler ctx、因响应退出而提前返回什么值，由任务自己决定，zctask 不干预也不做特殊豁免：handler 返回 `nil` 照常确认，返回非 `nil` 照常按重试/死信处理；
- 任务完成后（无论成功或失败）一律先停看门狗，再用**独立的 5 秒预算 ctx** 调 `ack`/`fail`（不受停机 ctx 影响）；若此时 token 已不属于自己（例如已失租约并被回收），脚本返回 0，worker 只记日志不再写任务状态，由回收流程决定后续重试/死信。

### 6.4 重试、死信与不可恢复错误

- **可重试错误**：handler 返回非 `nil` error（包括 panic，见下），且 `attempts < max_attempts` 时进入 `delayed`，延迟 `min(base × 2^(attempts-1), cap)`；`attempts >= max_attempts` 进入死信。
- **租约过期（Reclaim）**：消费者崩溃或卡死超过租约未续期，任务被回收；这次尝试已经计过数（Reserve 时 +1），`attempts >= max_attempts` 则进死信，否则按同一退避公式重新延迟。
- **不可恢复错误**（不重试，首次即进死信，`last_error` 记录原因）：
  - 未注册 handler 的任务类型（说明该前缀的消费者版本不匹配，或投错了前缀）；
  - payload 无法 `json.Unmarshal` 到 handler 注册的 `T`（生产/消费端 JSON 结构不兼容）。
- **panic**：worker 的 goroutine 内捕获 recover，记录 Error 日志（含任务 ID、类型与堆栈），按可重试错误处理（计入尝试次数，走重试/死信）。
- **死信记录**：`DeadTasks` 返回 `DeadTask` 列表（最新在前）：

```go
type TaskID string

type DeadTask struct {
	ID          TaskID
	Type        string
	Payload     json.RawMessage // 原始 payload JSON，不强制绑定到某个 Go 类型
	Attempts    int
	MaxAttempts int
	LastError   string
	CreatedAt   time.Time
	FailedAt    time.Time
}
```

- 死信上限：超过 `WithDeadLetterMaxLen` 时淘汰最旧死信及其任务记录（与 `LPUSH dead` 在同一脚本内完成），被淘汰的死信不可恢复；`0` 表示不限。
- `ReplayDead` 默认立即重新入队（`attempts` 重置为 0，保留原 TaskID），可传 `WithDelay` / `WithMaxAttempts` 覆盖；未命中返回 `(false, nil)`。

### 6.5 语义与使用约束

| 主题 | 承诺 |
|---|---|
| 投递语义 | at-least-once：可能重复执行（handler 执行完但 ack 未到达、ack 回包丢失、租约过期被回收、进程崩溃等）；handler 必须幂等，建议用业务唯一键/幂等表 |
| 顺序 | 同一队列内 ready 为 FIFO，但延迟任务/重试任务到期后进入队尾；多消费者并发下不保证全局执行顺序 |
| 延迟与重试精度 | 不早于 `runAt`；实际执行时间受轮询节拍与在途并发影响，典型误差约一个 `PollInterval` |
| 消费者一致性 | 同一 `keyPrefix` 的多实例共享同一套队列数据，任务只会被一个 reserve 成功；各实例应按同一套 handler 部署 |
| 生产者重试 | `Enqueue` 返回错误时无法区分「未写入」与「写入成功但回包丢失」，调用方重放投递同样需要业务幂等（或依赖业务键去重） |
| 手动操作安全 | `ReplayDead` / `DeleteDead` 只作用于 `dead` 列表内的 ID，不会影响执行中或待执行任务；库不提供按前缀清空等破坏性接口 |

## 7. 消费者运行模型

`Run(ctx)` 内部由**轮询循环 + 并发槽位 + 每任务看门狗**组成：

1. **轮询循环**（单 goroutine）：每隔 `PollInterval`（或主动唤醒）依次执行 `promote`（把到期 delayed 晋级 ready）与 `reclaim`（回收过期租约）；只要有空闲并发槽位就连续 `reserve` 取任务，取到后为任务起一个执行 goroutine；ready 为空或槽位占满时等待下一个节拍或槽位释放通知。
2. **并发控制**：在途任务数不超过 `Concurrency`；槽位在 handler 返回并完成确认（或确认尝试）后释放。handler 忽略 ctx 一直不返回时，槽位不会释放（库无法强行终止 goroutine，这是使用方责任）。
3. **单任务执行**：`reserve` 得到任务与租约 token → 启动看门狗 → 查 handler 注册表：
   - 未注册或解码失败 → 直接 `fail` 为死信类别；
   - 已注册 → 以派生 ctx 调用 handler（ctx 取消规则见 6.3），捕获 panic；
   - handler 返回 → 停看门狗 → `ack`（成功）或 `fail`（失败，含退避计算所需的 `baseMs/capMs` 与死信上限参数）。
4. **优雅停机（与 `zcquit` 组合）**：`Run` 的 ctx 取消（通常来自 `zcquit.GetCtx()`）后：
   - **未开始的动作立即停止**：不再 `reserve` 取新任务、不再 `promote` 延迟晋级、不再 `reclaim` 过期回收、不再启动任何新 handler；`ready`/`delayed` 中的任务保持原样，留给其他消费者或下次启动继续消费；
   - **已在跑的任务必须等待跑完**：不因退出信号取消 handler ctx，在排空期内正常完成并 `ack`/`fail`，等待上限为 `ShutdownTimeout`；超时则以 `ErrShutdownTimeout` 取消其 ctx、记 Error 日志并返回 `ErrShutdownTimeout`（goroutine 无法被强制终止，是否响应 ctx 由 handler 自己决定）；
   - 未确认的任务留在 `processing`，租约到期后由任意消费者回收——**不会在停机时主动把任务放回 ready**（handler 可能尚未真正停止，立即放回会造成更短窗口的双跑）；
   - 任务内部是否尊重 `zcquit.GetCtx()` 或 handler ctx，不属于 zctask 的管理范围：zctask 不向 handler 注入退出信号，只按 handler 的返回值走确认/重试，也不因任务提前返回或忽略 ctx 做特殊处理。
5. **Redis 故障**：轮询/晋级/回收/确认阶段遇到 Redis 错误时记录收敛日志（同一阶段首次 Error，持续故障不刷屏，恢复后一条 Info），按节拍重试；不退出 `Run`。确认阶段的失败（如 `ack` 超时）记日志后留给租约回收，体现 at-least-once 语义。

### 7.1 与 `zcquit` 的接线约定

1. `q.Run(zcquit.GetCtx())` 放在独立 goroutine，`defer close(runDone)` 标记消费者完全退出（含在途任务跑完）。
2. 用 `zcquit.AddSigHandler` 的级别表达资源依赖：level 0 等 `<-runDone`，level 1 再关闭 Redis 客户端等下游资源。
3. 最后调用 `zcquit.Listen()` 阻塞等待全部 handler 完成；`zcquit` 取消全局 ctx → `Run` 停止未开始动作 → 等在途任务 → `runDone` 关闭 → level 1 关资源 → `Listen` 返回。
4. zctask 不注册信号处理、不读取 `zcquit.TriggeredSignal()`；完整示例见 2.1 节。

## 8. 日志与可观测性

统一使用 `slog.Default()`，框架自身日志携带 `"zckg", "zctask"` 属性，任务相关日志附带 `task_id`、`task_type`、`attempts` 等字段（避开 `level`/`msg`/`time`/`source` 等保留键）：

| 级别 | 场景 |
|---|---|
| ERROR | 任务进入死信（含原因：重试耗尽 / 租约过期 / 未注册类型 / 解码失败）、handler panic、失租约判定、停机等待超时、确认命令失败（回包丢失/Redis 故障） |
| WARN | handler 返回错误但将重试、单次续期失败（未达连续阈值）、确认时发现租约已不归自己（旧持有者迟到确认被拒） |
| INFO | Redis 轮询故障恢复（收敛后的恢复日志）；死信相关操作不强制打日志，由调用方按需记录 |

## 9. 测试计划与验收

### 9.1 测试分层（遵循 AGENTS.md 测试文件命名约定）

| 层次 | 内容 | 环境 |
|---|---|---|
| 包内纯单元测试 | Option 校验、key 派生/前缀隔离（`keys_test.go`）、退避公式、`Enqueue` 序列化失败、`Handle` 注册校验 | 无 Redis |
| Redis 集成测试（`*_test.go` 内门控） | 默认 `127.0.0.1:6379`，`ZCTASK_TEST_REDIS_ADDR` 可覆盖；TCP 不可达 `t.Skip`（消息含 Redis 与原始错误），连通后的错误一律视为真实失败 | 本机 Redis 7（与 zclock/zccorn 同款容器） |
| 并发/多实例场景测试 | 同一进程构造多个 `*Queue` 共享同一客户端与前缀，验证只有一个消费者拿到同一任务 | 本机 Redis |
| Lua 脚本差分 fuzz | 脚本执行结果与进程内参考状态机（模型）差分比对，门控 `ZCTASK_ENGINE_FUZZ=1`，普通 `go test` 只跑种子；失败语料落 `testdata/fuzz` | 本机 Redis（门控） |
| 文档编译校验 | 实现期加入 `docs_examples_compile_test.go`（`usage.md` 的 go 块必须是完整程序，索引/维护者文档片段用 text 块） | 无 Redis |

### 9.2 必测场景

1. 立即任务：投递 → 消费 → handler 收到原始 payload（泛型解码正确）→ 任务记录与索引全部清理。
2. 延迟任务：`WithDelay` 到期前不可被取走；到期后晋级并执行；不早于 `runAt`；多消费者并发晋级不重复。
3. 重试：handler 连续失败按退避延迟重试，第 `max_attempts` 次失败后进入死信；`WithMaxAttempts(1)` 首次失败即死信。
4. 死信管理：`DeadTasks` 字段与顺序；`ReplayDead` 重置 `attempts` 并保留 TaskID，重放后可成功执行；`DeleteDead` 移除记录；超过 `DeadLetterMaxLen` 淘汰最旧死信并清理其任务记录；对非死信 ID 的 `ReplayDead`/`DeleteDead` 返回 `false` 且不影响活跃任务。
5. 租约：handler 正常执行超过 `Lease` 仍持续续期不被回收；模拟消费者失联（停止续期/直接改 Redis）后租约到期被回收并重试/进死信；失租约时 handler ctx 以 `ErrLeaseLost` 取消；旧 token 的 `renew`/`ack`/`fail` 均被拒绝。
6. 不可恢复错误：未注册类型、解码失败直接进死信且 `last_error` 可读；不重试。
7. panic：捕获并按失败重试/死信处理，进程不崩溃。
8. 并发与在途限制：`Concurrency` 上限生效；多消费者（同前缀多个实例）并发取任务无重复执行（在租约有效期内）。
9. 优雅停机：ctx 取消后未开始的动作（取新任务、延迟晋级、过期回收）立即停止；在途任务在 `ShutdownTimeout` 内完成并正常确认；超时后 handler ctx 以 `ErrShutdownTimeout` 取消且 `Run` 返回 `ErrShutdownTimeout`，未确认任务留在 processing 等待租约回收；另用 `zcquit.GetCtx()` 接线做一次端到端退出验证（level 0 等消费者退出、level 1 关资源）。
10. 前缀隔离：同一 Redis DB 上两个不同前缀队列互不可见、互不阻塞；同前缀不同客户端共享队列。
11. 语义要求：原始 `payload` 字节在整条链路（写入/读取/重放）中不被改写（含大整数、转义字符场景）；`json.RawMessage` 原样透传；`[]byte` 按 base64 编码是文档行为。
12. 日志收敛：Redis 故障持续期间不按轮询节拍刷屏，恢复后输出一条 Info。

### 9.3 质量要求

- 新增代码的每个可执行行映射到 `go tool cover` 的 block，确认无 `count=0` 的未验证分支；关键分支做一次变异自检（如把 token 校验去掉、把 `attempts >= max` 改反，确认用例失败）。
- `gofmt -l .` 无输出，`go vet ./...` 通过，`go test -race ./...` 通过。
- Lua 脚本契约的注释与测试同步说明每个返回值含义（0/1/2 或 nil）。

## 10. 落地文件规划

实现阶段预计拆分为（具体以实现为准，模块文档结构对齐 `zclock`/`zccorn`）：

| 文件 | 职责 |
|---|---|
| `doc.go` | 包注释与文件职责索引 |
| `queue.go` | `Queue` 类型、`New`、生命周期、`Run` 装配 |
| `config.go` | `Option`/`EnqueueOption`、默认值与构造期校验 |
| `keys.go` | 前缀派生 5 个固定 key 与字段名拼接 |
| `enqueue.go` | `Enqueue[T]`、任务 ID 生成、JSON 序列化与入队脚本 |
| `handler.go` | `Handle[T]`、handler 注册表、解码与分发、panic 捕获 |
| `worker.go` | 轮询循环、并发槽位、promote/reclaim/reserve 调度、优雅停机 |
| `lease.go` | 看门狗续期、失租约判定、`ErrLeaseLost` |
| `finalize.go` | `ack`/`fail` 确认路径与独立预算 ctx |
| `dead.go` | `DeadTasks`、`ReplayDead`、`DeleteDead` 与 `DeadTask` 类型 |
| `errors.go` | `ErrLeaseLost`、`ErrShutdownTimeout`、常量导出 |
| `*Script.lua` | 每个 Lua 脚本独立文件（`//go:embed`），与 `zclock` 一致 |
| `docs/README.md` | 本设计稿（实现后更新为最终总览） |
| `docs/usage.md`、`docs/maintainers.md` | 实现完成后补齐 |

实现落地时还需同步：根 `README.md` 的模块总览表、`AGENTS.md` 中的模块清单/构建测试说明/关键行为不变量，以及全套测试文件。

## 11. 已定决策

1. **默认值**：并发 `10`、轮询 `1s`、租约 `30s`（最小 `MinLease` `300ms`）、停机 `10s`、默认最大尝试次数 `3`、重试退避 `5s ~ 5m`（×2）、死信上限 `1000`。其中退避基数取 `5s` 而非 `1s`：3 次尝试下总重试窗口约 15s，给偶发依赖抖动留出余地。
2. **API 形态**：方法式泛型 `q.Enqueue[T]` / `q.Handle[T]`（Go 1.27 方法级类型参数）+ 阻塞式 `Run(ctx)`；**不提供** `Start`/`Stop` 两段式生命周期，后台运行用 `go q.Run(ctx)`。
3. **不可恢复错误策略**：未注册任务类型与 JSON 解码失败直接进死信、不消耗重试；初版**不提供** handler 主动返回的「不可重试」哨兵错误，单任务可用 `WithMaxAttempts(1)` 表达「失败即死信」。
4. **停机超时返回值**：`Run` 等待在途任务超过 `ShutdownTimeout` 时返回 `ErrShutdownTimeout`，并把它作为 handler ctx 的强制取消原因；正常排空返回 `nil`。
5. **死信重放**：`ReplayDead` 默认重置 `attempts=0`、保留原 `TaskID`，支持 `WithDelay` / `WithMaxAttempts` 覆盖，便于延迟重放与调整重试上限。
