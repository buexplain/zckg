# zctask 设计稿（v0.5）

> 状态：**设计已冻结，已按稿实现**。完整可编译示例见 [usage.md](usage.md)，维护者文档见 [maintainers.md](maintainers.md)；第 11 节记录了全部已拍板决策。本文件为设计稿与模块总览，按仓库文档约定片段统一用 `text` 块。

`zctask` 是**基于 Redis 的异步任务队列**模块：生产者把任务投递到由 `keyPrefix` 隔离的队列，消费者（单进程或多进程多实例）并发拉取执行。支持延迟任务、失败重试（指数退避）、死信队列、租约续期与失联取消、优雅停机。投递语义为 **at-least-once**，任务处理必须幂等。

- 模块路径：`github.com/buexplain/zckg/zctask`
- 依赖：`github.com/redis/go-redis/v9`（`v9.24.1`）与 Go 1.27 标准库 `uuid`，无其他外部依赖；**Redis 服务端要求 5.0+（推荐 7.x）**：所有到期时刻都在 Lua 脚本内由 `redis.call("TIME")` 计算，Redis 5 起脚本默认采用 effects replication，才允许非确定性命令后跟写命令（见 5.2、5.3 第 7 点）
- Go 版本要求 **1.27.0+**：由 Go 1.27 新增的标准库 `uuid`（`uuid.NewV7` 生成任务 ID 与租约 token，与 `zclock` 一致）与 `go.mod` 声明的 `go 1.27.0` 共同决定；`DecodeJSON` 的泛型约束与约束类型推断自 Go 1.18 起即支持，不是版本门槛
- 与其他 `zckg` 模块无依赖关系（不依赖 `zclock`/`zccorn`/`zcquit`；停机信号通过调用方传入 `Run(ctx)` 的 ctx 接入，可与 `zcquit` 组合使用）

## 1. 能力边界

| 做 | 不做 |
|---|---|
| 异步投递与消费：同一 `keyPrefix` 可被多个消费者实例并发消费 | exactly-once：进程崩溃、租约过期回收、确认回包丢失都会导致任务再次执行，业务副作用必须自带幂等键 |
| 延迟任务：`WithDelay` 投递，到期前不可被取走；到期后进入 ready 队尾 | 精确到点执行：延迟/重试精度约一个轮询间隔，且只保证「不早于 runAt」，不抢占已有 ready 积压 |
| 失败重试：最大尝试次数（默认 3）与指数退避（默认 5s 起、上限 5m、×2） | 按任务优先级调度、饥饿保护、并发加权 |
| 死信队列：重试耗尽、租约过期耗尽、不可恢复错误进入死信；可列出、重放、删除，默认上限 1000 条淘汰最旧 | 任务去重/唯一键、任务取消、任务结果回传与状态查询、工作流编排 |
| 租约与续期：任务取出后进入带可见性超时的租约状态，看门狗续期；失去租约以 `ErrLeaseLost` 取消 handler ctx | 周期调度（用 `zccorn`）；非 Redis 存储后端 |
| 优雅停机：收到退出信号后未开始的动作立即停止，已在跑的任务等待跑完（最多 `ShutdownTimeout`，超时后强制取消并进入有界收尾） | 进程信号接管：库不注册信号处理，由调用方把取消后的 ctx（通常为 `zcquit.GetCtx()`）交给 `Run`；也不干预任务内部是否响应退出信号 |
| 自定义 `keyPrefix`：同一 Redis 同一 DB 下多个队列命名空间互不干扰，可共享同一个 Redis 客户端 | 跨进程 payload 类型契约校验：生产与消费只约定显式路由名（`Pattern`）与任务自身的 `Encode`/`Decode` 格式（默认 JSON 字段），结构不兼容由消费端 `Decode` 暴露 |
| 可观测性：`slog.Default()` 日志按任务与阶段收敛 | Redis Cluster / `redis.Ring` 等自动分片：所有 Lua 脚本都访问同一队列的多个 key，集群部署需自行在 `keyPrefix` 中带 hash tag 保证同槽（见 5.3），库不自动改写前缀 |
| 使用规模约束：活跃任务数、payload 总量与并发吞吐受单个 Redis HASH / 单个 hash slot 限制（见 5.1） | 海量任务积压与高吞吐下的单 key 水平扩展：所有状态写入集中在同一 `<prefix>:tq:tasks` 与同槽固定 key，必要时按业务拆多个 `keyPrefix` / hash tag 分散 |

## 2. API 总览

公开 API（签名与原骨架一致，实现按第 10 节拆分到各落地文件）：

```text
// 构造：keyPrefix 必填，派生该队列的全部 Redis key；client 为 nil 或 keyPrefix 为空返回 error
func New(client redis.UniversalClient, keyPrefix string, opts ...Option) (*Queue, error)

// 生产者：投递任务；task 为 nil、Pattern 为空、选项非法或 Encode 失败时在写 Redis 前返回 error
func (q *Queue) Enqueue(ctx context.Context, task Task, opts ...EnqueueOption) (TaskID, error)

// 消费者：注册任务处理器；必须在 Run 之前调用；重复注册、空 Pattern、传入接口 nil 均返回 error
// （typed nil 不反射判空，其 Pattern() 的 panic 由调用方承担，见 3.2、3.4）
func (q *Queue) Handle(task TaskHandler) error

// 阻塞运行消费者：ctx 取消后未开始的动作停止，在途任务等待跑完；
// 每个 *Queue 只能成功调用一次，运行中或停止后再次调用返回 error（不可重启）
func (q *Queue) Run(ctx context.Context) error

// 死信管理（实现阶段补齐）：DeadTasks 的 limit <= 0 返回 error；
// ReplayDead 的 EnqueueOption 在写 Redis 前校验，非法直接返回 error
func (q *Queue) DeadTasks(ctx context.Context, limit int) ([]DeadTask, error)
func (q *Queue) ReplayDead(ctx context.Context, id TaskID, opts ...EnqueueOption) (bool, error)
func (q *Queue) DeleteDead(ctx context.Context, id TaskID) (bool, error)
```

任务契约与公共类型：

```text
// Task 是生产者侧任务契约：路由名 + 序列化。
type Task interface {
	Pattern() string
	Encode() ([]byte, error)
}

// TaskHandler 是消费者侧任务契约：路由名 + 反序列化 + 处理逻辑。
type TaskHandler interface {
	Pattern() string
	Decode(payload []byte) (TaskHandler, error)
	Handle(ctx context.Context, info TaskInfo) error
}

// TaskInfo 是单次任务执行的运行期元数据，不参与 payload 序列化。
type TaskInfo struct {
	ID          TaskID
	Pattern     string // 本次任务的路由名（来自队列信封字段，不依赖 payload 内容）
	Attempt     int    // 第几次尝试，从 1 开始；被回收的尝试已计入，回收本身不增加次数
	MaxAttempts int    // 最大尝试次数（含首次执行）
	EnqueuedAt  time.Time
	RunAt       time.Time
}

// 任务级选项与错误标记
func WithDelay(d time.Duration) EnqueueOption
func WithMaxAttempts(n int) EnqueueOption
func Permanent(err error) error
var ErrPermanent error
```

生产者与消费者可以分属不同进程，只要连接同一 Redis 并使用同一 `keyPrefix`；也可以在同一进程里构造一个 `*Queue` 同时入队和消费。只做生产者的进程只需要实现 `Task`（`Pattern` + `Encode`），不需要调用 `Run`，也不需要实现 `Decode`/`Handle`。

### 2.1 最小示例（结合 `zcquit` 优雅退出）

完整可编译示例见 [usage.md](usage.md)（`SendEmail` 任务 + `Permanent` 标记 + 死信巡检 + `zcquit` 分级退出接线），由 `docs_examples_compile_test.go` 编译级校验；本文件按仓库文档约定不放 `go` 代码块，接口签名片段统一用 `text` 块。

## 3. 任务模型与接口契约

### 3.1 两个接口按角色拆分

任务结构体同时封装**任务内容、路由名、序列化/反序列化与处理逻辑**，但对外只暴露两个按角色区分的接口：

| 接口 | 角色 | 方法 | 使用者 |
|---|---|---|---|
| `Task` | 生产者侧 | `Pattern() string`、`Encode() ([]byte, error)` | `Queue.Enqueue` |
| `TaskHandler` | 消费者侧 | `Pattern() string`、`Decode(payload []byte) (TaskHandler, error)`、`Handle(ctx context.Context, info TaskInfo) error` | `Queue.Handle` 注册、worker 调度 |

- 同一个业务任务通常一个结构体同时实现两个接口（如 `SendEmail`）；只做投递的生产者项目可以只实现 `Task`，只做消费的项目实现 `TaskHandler`，互不强制。
- 不提供 `TaskBase`/`TaskMeta` 之类的内嵌基类（与 11 节决策 2 同一命名）：任务自己实现 `Pattern()` 即可（通常返回常量），减少需要理解的概念；运行期路由名由 `TaskInfo.Pattern` 提供，不依赖 receiver 是否保存了 pattern 字段。
- 方法名采用 Go 风格 `Pattern()`/`Encode()`/`Decode()`/`Handle()`，不用 `Get` 前缀。

### 3.2 序列化与反序列化由任务自己负责

框架只保存任务记录中的 **pattern + payload 原始字节**，不解析、不改写 `payload`：

- **生产者**：`Enqueue` 调用 `task.Pattern()` 取路由名、`task.Encode()` 取字节；`Pattern()` 为空、`task == nil`、`Encode` 返回 error 时，在写 Redis 前直接返回 error，不写入任何 key。这里的 `task == nil` 指接口 nil；typed nil 指针（如 `var t *SendEmail; q.Enqueue(ctx, t)`）不另行反射判空，调用方不要传入 typed nil。
- **消费者**：worker 按 `pattern` 从注册表取出 `TaskHandler` 原型，先调用原型 `Decode(payload)` 得到**新的任务实例**，再在这个新实例上调用 `Handle(ctx, info)`（receiver 即本次任务的业务数据）；原型本身不承载业务数据、不被反序列化，避免多 goroutine 并发写 receiver。
- **`Decode(payload)` 要求**：
  - 返回新的 `TaskHandler` 实例（通常是指针），**成功时必须非 nil**；不要返回原型自身；框架把 `Decode` 返回 `(nil, nil)` 视为解码失败；
  - **`Decode` 阶段返回的任何 error 都按不可恢复错误处理**：直接进入死信、不进入退避重试（与 `Handle` 阶段区分）；`DecodeJSON` 会自动把解码错误包装为 `Permanent(err)`，自定义 `Decode` 也建议包 `Permanent(err)` 以统一错误标记（但不包也会在 `Decode` 阶段被判为不可恢复）。
- **JSON helper（可选，减少样板）**：

```text
func EncodeJSON(v any) ([]byte, error)

func DecodeJSON[T any, PT interface {
	*T
	TaskHandler
}](payload []byte) (TaskHandler, error)
```

`DecodeJSON` 内部 `json.Unmarshal` 到 `new(T)` 并返回 `PT(v)`；失败自动包装 `Permanent(err)`；调用时通常写 `zctask.DecodeJSON[SendEmail](payload)`（`PT` 由约束推断）。任务也可以完全不用 JSON helper，自行选择 gob/protobuf/自定义编码，框架不感知。

`DecodeJSON` 不额外拒绝 JSON `null`：`json.Unmarshal([]byte("null"), new(T))` 会按 `encoding/json` 语义成功返回零值 `*T`，handler 收到零值任务；若任务要求字段必填，应在 `Handle` 开头校验（或在自定义 `Decode` 中显式拒绝）。

使用 `EncodeJSON`/`DecodeJSON` 时的 payload 类型约束（即 `encoding/json` 的规则）：

| 类型类别 | 示例 | 说明 |
|---|---|---|
| 基础类型 | `string`、`int`、`int64`、`float64`、`bool` | 原生 JSON 标量；未标注类型的常量 `42` 推断为 `int`，要 `int64` 写 `int64(42)` |
| 结构体 | `SendEmail` | 最常用；只有导出字段参与编解码，字段语义由 `json` 标签决定 |
| 切片 / 数组 / map | `[]int64`、`map[string]string` | 原生 JSON 数组与对象 |
| 指针 | `*SendEmail` | `nil` 序列化为 `null`，解回为 `nil`，handler 需自行判空 |
| 原始 JSON | `json.RawMessage` | 原样透传，不二次转义；适合通用转发类任务 |
| 接口 / 泛型容器 | `any`、`map[string]any` | 语法允许，但数字统一解成 `float64`，大整数有精度风险，不建议作为跨进程契约 |

- `T` 含不可 JSON 编码类型（`chan`、`func`、`math.NaN()`、`math.Inf`）时 `EncodeJSON` 返回 error，`Enqueue` 不写 Redis。
- `[]byte` 会被编码成 base64 字符串；要原样透传 JSON 用 `json.RawMessage`。
- `json.Unmarshal` 的 `null` 解到非指针基础类型/字段时标准库不报错、保持零值；缺失字段得到零值、未知字段默认忽略，必填校验由业务在 `Handle` 开头自己完成。
- **跨进程边界**：生产与消费只约定 `Pattern` 字符串与 payload 格式（默认 JSON 字段），两端各自定义自己的结构体即可，字段不兼容在 `Decode` 阶段暴露并进死信；建议用显式 `json` tag，不依赖字段名大小写匹配。
- payload 体积不设可配置上限，但 `Enqueue` 按固定软上限 `maxPayloadBytes = 1MB` 校验 `Encode()` 结果，超限在写 Redis 前返回 error（归入 4.3 的「参数非法」类，不定义哨兵）：大 payload 会撑大 `reserve` 单次 `EVAL` 的返回值与 Lua ARGV，与 `batch` 上限控制单脚本开销的意图相悖，也受 Redis 单值大小与内存约束。建议只放小型必要字段，大对象存外部存储并传引用 ID。

### 3.3 运行期元数据 `TaskInfo`

`TaskInfo` 在 `Handle` 中以显式参数传入，不参与 payload 序列化，也不放进内嵌字段：

| 字段 | 语义 |
|---|---|
| `ID TaskID` | 任务唯一标识，重试期间保持不变，用于日志关联；业务幂等键仍建议用业务唯一键 |
| `Pattern string` | 本次任务的路由名，来自队列信封字段（`Enqueue` 时由 `task.Pattern()` 写入），不依赖 payload 内容 |
| `Attempt int` | 当前是第几次尝试，**从 1 开始**；每次 `reserve` 执行 +1。被回收的那次尝试已在该次 `reserve` 计入，**回收动作本身不增加次数**，回收后的重新投递由下一次 `reserve` 计一次（对应已重试次数为 `Attempt - 1`；见 11 节决策 9） |
| `MaxAttempts int` | 最大尝试次数（含首次执行），与 `Attempt == MaxAttempts` 配合判断最后一次尝试 |
| `EnqueuedAt time.Time` | 入队时刻（Redis 服务端时间换算） |
| `RunAt time.Time` | 最近一次计划执行时刻（延迟/重试时更新） |

这些字段与 Redis 任务记录字段的映射见 5.2；`DeadTask` 中的 `CreatedAt`/`Attempts` 与本表的 `EnqueuedAt`/`Attempt` 同源、语义等价，只是骨架沿用了不同命名。

- `ctx` 只负责取消、超时、失租约（`ErrLeaseLost`）与停机超时（`ErrShutdownTimeout`），不承载业务元数据；需要重试次数、路由名等一律从 `TaskInfo` 取。
- 任务不内嵌基类也能取到 pattern：handler 使用 `info.Pattern` 即可；`Pattern()` 只用于入队/注册阶段的路由提取（实现为返回常量最省事）。

### 3.4 错误语义与 `Permanent`

| handler/Decode 返回 | 队列处理 |
|---|---|
| `nil` | 成功确认（`ack`），删除任务记录 |
| `Permanent(err)` / 包装 `ErrPermanent` 的错误 | 不可恢复：直接进死信、不重试，`last_error` 记录原因 |
| 其他非 nil error | 可重试：按 `min(base × 2^(attempts-1), cap)` 退避重试；尝试次数耗尽进死信 |
| panic（`Decode` / `Handle` 阶段） | worker 在「原型 `Decode` 分发 + `Handle`」整段捕获 recover，记录 Error 日志（含任务 ID、Pattern、堆栈），按可重试错误处理 |
| `Decode` 返回 error（含 `(nil, nil)`） | 不可恢复错误：直接进死信不重试（`DecodeJSON` 已自动包装为 `Permanent`）；与 `Handle` 阶段是否包 `Permanent` 无关 |

- 上述 `permanent` 判定、日志级别与 `last_error` 文本来源在实现上由 `errors.go` 的**纯函数 `classify(stage, err) -> (permanent, level, text)`** 统一裁决（见 10 节）；3.4、6.4、7 节第 3 点与 8 节的表格都是它的规格说明，不再散落自然语言判定。`classify` 由 `errors_test.go` 表驱动覆盖，尤其锁死「`Decode` 阶段任一 error → `permanent=1`；`Handle` 阶段当且仅当 `errors.Is(err, ErrPermanent)`」这一分阶段口径。**`classify` 只裁决「错误本身」的 `permanent`、级别与文本**；「是否进死信」还取决于尝试次数是否耗尽（`attempts >= max_attempts`，由 `fail` 脚本判定），这一层与「任务进入死信」提升为 ERROR 的分级由 `finalize.go` 依据本次 `reserve` 回传的 `attempts`/`max_attempts` 决定（`classify` 的签名不含尝试次数），并由 `finalize_test.go` 锁死。
- `Permanent(nil)` 返回 `nil`；`Permanent(err)` 的错误链同时保留原错误（`errors.Is(err, 原错误)` 与 `errors.Is(err, ErrPermanent)` 均成立）。
- **panic 边界**：worker 的执行 goroutine 对「原型 `Decode` + 新实例 `Handle`」整段统一 recover（自定义 `Decode` 的类型断言、索引越界等与 `Handle` 同样可能 panic，未捕获的 goroutine panic 会终止进程而非让单任务失败）；`Handle` 注册期调用 `Pattern()`、`Enqueue` 调用 `Encode()` 属于同步 API 的调用方代码，其 panic 不捕获、直接向调用方暴露，typed nil 入参也不反射判空（见 3.2、3.5）。
- `WithMaxAttempts(1)` 可让普通业务错误首次失败即进死信，适合“不重试、人工处理”的任务。

### 3.5 路由名与 handler 注册

- `Pattern` 由任务显式给出，建议稳定、命名空间化（如 `"send:email"`、`"order.close"`）；为空时 `Enqueue` 与 `Handle` 返回 error。
- 同一 `*Queue` 上重复注册同一 `Pattern`、先 `Run` 后 `Handle` 一律返回 error；`Handle` 必须在 `Run` 之前完成全部注册（运行期注册不支持，避免注册表并发竞争；滚动发布窗口的版本差异由退避重试兜底，见 6.4）。**生命周期同步**：`Queue` 内部用原子状态位（`new` → `running` → `stopped`）+ 注册期互斥锁；`Run` 启动时原子切换为只读并释放注册期写入，与并发 `Handle` 竞争时后者返回 error，保证 9.3 的 `go test -race` 下注册表无数据竞争（骨架 `Handle` 注释里的「Run 启动后只读、无需并发锁」仅指切换完成后的稳态）。**该状态机由 `lifecycle.go` 单一持有**（见 10 节），避免状态位、`Handle` 注册期锁与停机「已停机」标志散落多处：切换顺序固定为 `queue.go` 的 `Run` 启动置 `running` → 稳态注册表只读 → `shutdown.go` 在排空完成或 W 到点时置「已停机」→ 返回前 `Run` 置 `stopped`；`handler.go`/`executor.go`/`finalize.go` 只向它查询「是否允许注册 / 是否允许发起确认」，不自行写状态。状态机不依赖 Redis，由 `lifecycle_test.go` 做无 Redis 单测与并发竞争用例。
- **同一 `keyPrefix` 的消费者推荐注册同一套 handler，但短期不一致不会立即丢任务**：某实例若缺少任务的 `Pattern`，不会直接进死信，而是以 `fail(permanent=0)` 计入尝试次数并按退避重试，等待同前缀下已注册该 handler 的消费者在重试中取走；只有始终没有消费者支持该类型、尝试耗尽后才进入死信。需要**长期**不同处理器集合的作业请使用不同的 `keyPrefix`（见 5.3）。
- **滚动发布建议顺序**：新增任务类型时仍推荐先完成全部消费者升级、再开放新类型投递，以缩短任务滞留；默认重试窗口约 15s（`max_attempts=3`，退避 5s/10s），发布耗时更长时可对新类型任务用任务级 `WithMaxAttempts` 放宽，或在构造 `*Queue` 时用队列级 `WithRetryBackoff(base, cap)` 整体放宽退避窗口（后者对该队列全部任务生效）。发布顺序是推荐实践而非正确性硬前提，但 payload 结构变更另需向前兼容（见 3.2 跨进程边界）。

## 4. 配置项、默认值与错误

### 4.1 队列级 `Option`

| Option | 默认值 | 校验 | 说明 |
|---|---|---|---|
| `WithConcurrency(n int)` | `10` | `n > 0` | 单实例同时执行中的 handler 上限；达到上限后暂停取任务；槽位在 handler 返回即释放，确认 goroutine 不占槽位（见 7 节第 2 点） |
| `WithPollInterval(d time.Duration)` | `1s` | `d > 0` | 轮询节拍：延迟任务晋级、过期租约回收、空闲拉取都按它进行；延迟/重试精度约一个节拍。有就绪任务时连续取任务不等待节拍，但每轮循环先检查节拍是否到期并执行晋级/回收，不因 `ready` 非空而饿死（见 7 节第 1 点） |
| `WithLease(d time.Duration)` | `30s` | `d >= MinLease` | 任务可见性超时（租约时长）；看门狗按 `Lease/3` 续期；消费者崩溃后最多约 `Lease` 可被其他消费者回收 |
| `WithShutdownTimeout(d time.Duration)` | `10s` | `d > 0` | `Run` 的 ctx 取消后等待在途 handler 返回的预算；超时后强制取消 handler ctx 并停止看门狗，再进入两段内部收尾：内部常量 `W = 1s` 等 handler 退出、`C = 5s` 等已发起确认完成（固定值，不新增公开 Option）；正常排空路径同样要在 C 内等已发起确认退出，上界 `ShutdownTimeout + C`；超时路径及停机总上界为 `ShutdownTimeout + W + C`（见 7 节第 4 点） |
| `WithDefaultMaxAttempts(n int)` | `3` | `n >= 1` | 任务的默认最大尝试次数；单个任务可用 `EnqueueOption` 的 `WithMaxAttempts` 覆盖 |
| `WithRetryBackoff(base, cap time.Duration)` | `5s`, `5m` | `base > 0` 且 `cap >= base` | 第 k 次尝试失败后延迟 `min(base × 2^(k-1), cap)` 再试（k 为已尝试次数）；默认基数取 `5s`（3 次尝试下总重试窗口约 15s）；倍增与乘法按饱和运算实现，达到 `cap` 即截断，避免大 `maxAttempts` 下整数溢出；初版不做随机抖动 |
| `WithDeadLetterMaxLen(n int)` | `1000` | `n >= 0` | 死信队列最大条数；超出时淘汰最旧死信并同步删除其任务记录；`0` 表示不限 |

**配置项命名约定**：表中 `WithXxx` 是导出的 Option 构造函数；正文用 PascalCase 概念名（`Concurrency`/`PollInterval`/`Lease`/`ShutdownTimeout` 等）指代该配置项的当前取值，它们不是导出常量或独立 API。骨架 `queueConfig` 字段名、正文概念名与 Lua ARGV 名的对应关系固定如下（**实现以骨架字段名为准，不要按「概念名首字母小写」反推**）：

| Option | 正文概念名 | `queueConfig` 字段 | 相关 Lua ARGV |
|---|---|---|---|
| `WithConcurrency` | `Concurrency` | `concurrency` | 无 |
| `WithPollInterval` | `PollInterval` | `pollInterval` | 无 |
| `WithLease` | `Lease` | `lease` | `leaseMs` |
| `WithShutdownTimeout` | `ShutdownTimeout` | `shutdownTimeout` | 无 |
| `WithDefaultMaxAttempts` | `DefaultMaxAttempts` | `maxAttempts` | `maxAttempts`（`enqueue`）/ 可缺省（`replayDead`） |
| `WithRetryBackoff` | `RetryBackoff`（正文按 `base`/`cap` 两个值引用） | `backoffBase`、`backoffCap` | `baseMs`、`capMs` |
| `WithDeadLetterMaxLen` | `DeadLetterMaxLen`（正文多用 ARGV 名 `deadMaxLen`） | `deadMaxLen` | `deadMaxLen` |

`MaxAttempts` 单独出现时是 `TaskInfo.MaxAttempts` / `DeadTask.MaxAttempts` 的**导出字段名**（本次任务的最大尝试次数），不是队列级配置项概念名；后者写 `DefaultMaxAttempts` / `WithDefaultMaxAttempts`。任务级 `WithMaxAttempts` 覆盖的是单个任务的 `max_attempts`（见 4.2），与队列默认值分开。配置字段换算为 Lua ARGV 时按 5.2 的时长口径（`lease` → `leaseMs`、`backoffBase`/`backoffCap` → `baseMs`/`capMs`，毫秒数值）。与配置无关的固定内部常量还有停机收尾窗口 `W`/`C`、批量上限 `batch`/`maxBatchesPerTick`、payload 软上限 `maxPayloadBytes`、6.3 的 `renewMaxFailures` 与 `renewTimeoutFor(Lease)` 预算公式等，均不可通过 Option 调整。

构造期校验失败（`client == nil`、`keyPrefix == ""`、任一 Option 取值非法）时 `New` 返回 `error`，不返回半成品的 `*Queue`：`keyPrefix` 缺失会让所有队列挤在同一组 key 上；非法值直接决定租约/重试口径，静默兜底只会把错误推迟到运行期。

### 4.2 任务级 `EnqueueOption`

| Option | 默认值 | 校验 | 说明 |
|---|---|---|---|
| `WithDelay(d time.Duration)` | 无（立即执行） | `d >= 0` | 延迟 `d` 后到期；`0` 等价立即执行；负数在 `Enqueue` 返回 error；**正延迟按毫秒向上取整**（亚毫秒延迟取 1ms），保证 6.5 的「不早于 `runAt`」 |
| `WithMaxAttempts(n int)` | 队列默认值 | `n >= 1` | 覆盖该任务的最大尝试次数；`1` 表示失败即进死信 |

`ReplayDead` 复用同一组 `EnqueueOption`，语义与校验规则一致：`WithDelay` 决定重放后的到期时刻，`WithMaxAttempts` 覆盖并同步更新任务记录的 `max_attempts`；非法选项在调用 Lua 前返回 error。选项内部须记录「是否显式传入 `WithMaxAttempts`」，以区分未传（沿用队列默认 / 死信原值）与显式传入 `0` 等非法值，避免两者都表现为零值。

### 4.3 导出常量、错误与工具

| 名称 | 含义 |
|---|---|
| `MinLease` | `300ms`，允许的最小租约时长（与 `zclock.MinTTL` 同口径）；生产用途应取秒级 |
| `ErrLeaseLost` | handler ctx 因租约失效被取消时的 `context.Cause`，用 `errors.Is(context.Cause(ctx), zctask.ErrLeaseLost)` 判断 |
| `ErrShutdownTimeout` | `Run` 等待在途任务超过 `ShutdownTimeout` 时：handler ctx 的强制取消原因，同时作为 `Run` 的返回值 |
| `ErrPermanent` / `Permanent(err)` | 不可恢复错误哨兵与包装函数；`errors.Is(err, zctask.ErrPermanent)` 为真时直接死信不重试；`Permanent(nil)` 返回 `nil` |
| `EncodeJSON` / `DecodeJSON` | 可选的 JSON 编解码 helper；框架自身不调用它们（由任务的 `Encode`/`Decode` 转调） |

其余错误（参数非法、Redis 故障、序列化失败等）携带上下文信息（如任务 ID、Pattern、阶段），不额外定义哨兵；`ReplayDead` / `DeleteDead` 用 `(bool, error)` 表示「是否命中死信」，不引入 NotFound 哨兵。

### 4.4 生命周期与 `Run`

- `New` 之后即可 `Enqueue`；`Run` 每个 `*Queue` 只能**成功**调用一次（运行中或已停止时再次调用返回 `error`）。**失败调用不消耗这一次性生命周期**：`ctx` 为 nil 或未注册任何 handler 时 `Run` 直接返回 error，队列仍停留在 `new` 状态，调用方补齐 handler 后可再次 `Run`；只有成功切换到 `running` 并返回后才置 `stopped`、不可重启。
- `Run` 启动前若未注册任何 handler，返回 `error`（空消费者没有意义，应尽早暴露配置错误）。
- `Handle` 只能在 `Run` 启动前调用；`Run` 返回后但进程未退出时，`Enqueue` 仍可用（生产者可复用同一实例），但消费者不能重启（需要重启时重新 `New`）。
- `Run` 正常排空后返回 `nil`；等待超时返回 `ErrShutdownTimeout`（并记一条 Error 日志）。「排空完成」指所有在途 handler 已返回且已发起确认，**不等于可以立即返回**：还须置「已停机」并在确认收口窗口 C（`5s`）内等已发起的确认 goroutine 全部退出，之后才返回 `nil`；两种返回路径都保证库自有的轮询、看门狗、确认 goroutine 已全部退出，`Run` 返回后**不再发起任何后台 Redis 调用**；这里限定的是库自有后台 goroutine，`Enqueue` / `DeadTasks` / `ReplayDead` / `DeleteDead` 等由调用方显式触发的同步 API 不受此约束（见 7 节第 4 点核心不变量）。Redis 临时故障不使 `Run` 退出（按轮询节拍重试并收敛日志），只有调用方 ctx 取消才停机。

## 5. Redis 数据模型与显式前缀隔离

### 5.1 Key 布局

所有 key 都以前缀开头：`<keyPrefix>:tq:<槽位>`，每个队列固定 5 个 key：

| Key | 类型 | 内容 |
|---|---|---|
| `<prefix>:tq:ready` | LIST | 待执行任务 ID；所有进入 ready 的路径（入队/晋级/重放等）都用 `RPUSH` 入尾，取任务用 `LPOP` 出队头（FIFO，见 6.5） |
| `<prefix>:tq:delayed` | ZSET | 延迟/重试任务 ID，member = 任务 ID，score = 到期时刻（Unix 毫秒，来自 Redis 服务端时间） |
| `<prefix>:tq:processing` | ZSET | 已租用任务 ID，member = 任务 ID，score = 租约到期时刻（Unix 毫秒，来自 Redis 服务端时间） |
| `<prefix>:tq:dead` | LIST | 死信任务 ID；`LPUSH` 新失败任务入头，超上限时在同一脚本内有界循环 `RPOP` 淘汰队尾最旧条目并逐一 `HDEL` 其任务记录（见 6.2 死信淘汰统一规则） |
| `<prefix>:tq:tasks` | HASH | 任务记录，field 为 `<taskID>:<字段名>`，见下表 |

`<prefix>:tq:tasks` 的字段（都带 `<taskID>:` 前缀，删除/淘汰时统一 `HDEL`）。**字段后缀集合固定为下表 9 项**：所有脚本的 `HDEL` 一律由 `keys.go` 按这 9 个后缀拼 `<id>:<field>` 后一次性传入，**禁止** `HKEYS`/`HSCAN` 按前缀过滤全表（活跃任务上万时每次 ack 都会 O(N) 扫整个 HASH，抵消固定字段与 `batch` 上限的设计意图）：

| 字段后缀 | 示例值 | 说明 |
|---|---|---|
| `type` | `send:email` | 任务路由名，来自 `task.Pattern()`，与消费者注册的 `TaskHandler.Pattern()` 对应 |
| `payload` | `{"email":"a@example.com"}` | `Enqueue` 调用 `task.Encode()` 得到的原始字节（默认 JSON 文本），之后任何 Lua 脚本都不改写它 |
| `attempts` | `0` | 已尝试次数；每次 `reserve` 原子加 1 |
| `max_attempts` | `3` | 该任务的最大尝试次数（入队时固化） |
| `created_at` | `1767225600000` | 入队时刻，Unix 毫秒 |
| `run_at` | `1767225605000` | 最近一次计划执行时刻（延迟/重试时更新），Unix 毫秒 |
| `token` | `019a...` | 当前租约 token（UUID v7），仅在 processing 期间非空；`reserve` 是唯一写入路径，`ack`/`fail`/`reclaim` 离开 processing 时清空，`replayDead` 从 dead 重入队时也清空残留 `token`；用于续期/确认时校验归属 |
| `last_error` | `...` | 最近一次失败原因，由 Go 侧在传 ARGV 前按 UTF-8 rune 边界截断到不超过 1024 字节（不切开多字节字符），Lua 只做 `HSET`；进入死信后保留 |
| `failed_at` | `1767225610000` | 进入死信的时刻；重试/重放时清空 |

统一存在一个 HASH 里，而不是每个任务一个 `task:<id>` key，是为了让所有 Lua 脚本只操作**固定的 5 个 key**、不动态构造 key：这样脚本的 key 集合在构造期即可确定（不会在运行期出现 CROSSSLOT 的动态 key），也避免大量小 key 的元数据开销。**但「固定 key」不等于「天然同槽」**：不带 hash tag 时这 5 个 key 会散落到不同 slot、EVAL 直接报 CROSSSLOT；集群部署必须由 `keyPrefix` 带 hash tag 保证同槽（见 5.3 第 5 点）。`payload` 原始字节由任务的 `Encode`/`Decode` 处理，Lua 只读写字段，不解析内容，不存在重序列化导致的数字精度/转义变化。Redis 记录里的字段名保留 `type`，其语义等同于 API 中的 `Pattern`（`TaskHandler.Pattern()` / `TaskInfo.Pattern`）。

**规模约束**：活跃任务没有数量上限，且每次入队、取任务、续期、确认、晋级与回收都落在同一 `<prefix>:tq:tasks` HASH 及同槽固定 key 上；单个 HASH 的字段数、payload 总量与单 key 吞吐即该队列的容量上限，Cluster 下还会集中于单个 hash slot。初版不做自动分片：应按业务吞吐评估单队列积压规模，payload 只放小型必要字段（大对象外置存引用，且受 3.2 的 `maxPayloadBytes` 软上限约束，避免撑大 `reserve` 的 EVAL 返回值），需要水平分散时使用不同 `keyPrefix`（Cluster 下配不同 hash tag）拆成多个队列。

### 5.2 时间口径：以 Redis 服务端时间（TIME）为准

所有到期时刻（延迟/重试的 `run_at`、租约到期的 `processing` score 即 `now+leaseMs`、死信 `failed_at`、创建时刻 `created_at`）都在 Lua 脚本内通过 `redis.call("TIME")` 计算，**每个脚本只在开头取一次 `now` 并全脚本复用**（多次调用会产生微秒级差异，使 `created_at`/`run_at`/`processing` score 与 `failed_at` 相差 1ms）：**时间值只传时长**（`delayMs`、`leaseMs`、`baseMs`/`capMs`），不传绝对时间戳；`id`/`token`/`type`/`payload`/`lastError`/`permanent`/`deadMaxLen`/`reclaimReason` 等非时间 ARGV 照常传入（完整清单见 6.2「ARGV 契约」）。时长换算口径：`delayMs` **向上取整**（保证不早于 `runAt`，亚毫秒延迟取 1ms），`leaseMs`/`baseMs`/`capMs` 按毫秒**截断**（与 6.3 看门狗 `leaseBudget` 的截断口径一致）。这样多台业务机与 Redis 之间存在时钟漂移时，延迟、租约过期与回收的判断仍以 Redis 时间为唯一基准，不会出现「消费者本机时钟慢导致租约提前被回收」或「生产者本机时钟快导致延迟任务长期不到期」。Lua 局部变量 `runAt`（入队延迟到期，见 6.2 `enqueue`）与 `retryAt`（重试/回收到期，见 6.2 `fail`/`reclaim` 及 `reclaim` 脚本规格）都写入 `run_at` 字段与 `delayed` 的 score；1 节、6.5、9.2 场景 2 的「不早于 `runAt`」即指 `run_at` 表达的计划执行时刻，不另设符号。

日志、`DeadTask` 与 `TaskInfo` 对外暴露的时间由这些毫秒时间戳转换为 `time.Time`（UTC）。任务记录字段与导出结构体的映射固定为：`created_at` → `TaskInfo.EnqueuedAt` / `DeadTask.CreatedAt`、`run_at` → `TaskInfo.RunAt`、`failed_at` → `DeadTask.FailedAt`、`type` → `Pattern`、`attempts` → `TaskInfo.Attempt` / `DeadTask.Attempts`、`max_attempts` → `MaxAttempts`。同一 Redis 字段在两个结构体里沿用 `zctask.go` 骨架已定的名字（不改名），语义等价：`EnqueuedAt` 与 `CreatedAt` 同为入队时刻，`Attempt` 与 `Attempts` 同为已尝试次数（`Attempt` 在 `Handle` 中读作「第几次尝试」）。

### 5.3 前缀隔离规则

1. `keyPrefix` 必填、非空；两个使用不同 `keyPrefix` 的 `*Queue` 在同一 Redis、同一 DB 下**没有任何共享 key**，可各自独立做生产者/消费者，互不竞争、互不可见。
2. 所有 key 都由 `<prefix>:tq:<固定槽位>` 派生（任务 ID 只作为 list/zset 成员和 HASH field 出现，不参与 key 名），不同前缀的 key 集合不会重合。
3. `keyPrefix` 一旦投入使用应保持稳定：改名等于换成一个全新的空队列，旧前缀下的 ready/delayed/processing/dead/tasks 全部成为无人消费的孤儿（滚动发布期间新旧版本前缀不一致会出现「投递了没人消费」或「同一任务被两套队列各跑一遍」）。
4. 建议 `keyPrefix` 使用可读的 ASCII 标识（如 `"myapp:orders"`、`"order-worker"`），不要使用会被其他业务代码手工删改的 key 空间；手工删除这些 key 等价于丢弃队列状态。
5. **Redis Cluster 部署**：所有 Lua 脚本在一次调用中访问同一队列的多个 key，要求这些 key 落在同一 hash slot。请在 `keyPrefix` 中包含 hash tag，例如 `"{myapp}:orders"`（派生出的 key 形如 `{myapp}:orders:tq:ready`，全部同槽）；单机/Sentinel 部署无此要求。**`New` 只校验 `keyPrefix` 非空，不校验也不自动补 hash tag**：集群下漏配会到首个 EVAL 才以 CROSSSLOT 报错，属部署方责任。`redis.Ring` 等客户端侧分片实现同样要求这 5 个 key 落到同一节点，初版不保证其可用性、不纳入支持范围；需要分散时用不同 `keyPrefix`（不同 hash tag）拆成多个队列。
6. 同一个 `redis.UniversalClient` 可被多个 `*Queue` 与多个 goroutine 共享（客户端本身并发安全，与 `zclock` 约定一致）。
7. **Redis 服务端版本**：需 Redis **5.0+**（推荐 7.x）。5.2 的时间口径要求脚本内 `redis.call("TIME")` 后继续写 `HSET`/`ZADD` 等命令，这依赖 effects replication：Redis 5 起脚本复制默认按效果传播，允许非确定性命令后跟写命令；Redis 3.2–4 需在脚本开头显式 `redis.replicate_commands()`，更低版本会直接报 `Write commands not allowed after non deterministic commands`。`New` 不探测服务端版本，属部署方前置条件；9.1 的集成测试用 Redis 7 覆盖该口径。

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
                       │ 未注册 Pattern（本实例无 handler）       │
                       └─────────────────────────────────────────┤
                                                                  │
                      Ack(成功) ─────▶ 删除任务记录（完成）        │
                                                                  │
                      Fail/Reclaim(attempts >= max) ────────┐    │
                      Decode 失败 / Permanent 错误（立即）    │    │
                                                             ▼    ▼
                                                           dead(死信)
                                                             │
                                    ReplayDead ──▶ attempts=0 回到 ready/delayed
                                    DeleteDead ──▶ 删除死信与任务记录
```

- `attempts` 在每次 `Reserve` 时原子加 1（首次执行时为 1）。失败路径（`fail` 脚本）判断 `permanent=1` 或 `attempts >= max_attempts` 决定直接进死信还是退避重试；未注册 `Pattern` 以 `permanent=0` 走退避重试；`reclaim` 路径无 `permanent` 标志，仅按 `attempts >= max_attempts` 判断。
- 延迟任务到期后进入 `ready` **队尾**，不抢占已在 ready 中的任务；重试任务与租约过期回收任务同样走 `delayed` 再晋级。
- 资源类型定义之外没有任何隐式状态：是否在 ready/delayed/processing/dead 完全由索引结构与任务记录共同表达，且每次迁移都在单个 Lua 脚本内原子完成。**离开 processing 的三条路径（`ack`/`fail`/`reclaim`）都必须同时 `ZREM processing` 与清空 `token`**，再写目标索引；否则 `processing` 残留会让同一 ID 被反复回收、旧 token 的 `renew` 误判为仍持租约、迟到 `ack` 删掉重试中的记录（见 6.2 `reclaim` 脚本规格）。

### 6.2 Lua 脚本清单（一次 `EVAL` 完成全部状态校验与写入）

**命名映射**：6.1 状态机图与正文用 PascalCase 表示状态迁移动作（`Enqueue`/`Promote`/`Reserve`/`Reclaim`/`Ack`/`Fail`/`ReplayDead`/`DeleteDead`）；下表第一列是 Lua 脚本名，规则为「对应动作或公开方法名首字母小写」（`Reserve` → `reserve`、`ReplayDead` → `replayDead`、`DeleteDead` → `deleteDead`），文件名再拼 `Script.lua`（`reserve` → `reserveScript.lua`、`replayDead` → `replayDeadScript.lua`，与 10 节 `*Script.lua` 及 `zclock` 的 `lockScript.lua` 一致）。正文里 PascalCase 指动作/公开 API，小写名指脚本，两者指同一状态迁移的不同层次，不视为两个符号。

| 脚本 | 操作 | 原子动作与关键约束 |
|---|---|---|
| `enqueue` | 投递 | 取 Redis TIME 计算 `created_at`/`run_at`；`HSET` 任务记录；`delayMs > 0` 则 `ZADD delayed runAt id`，否则 `RPUSH ready id` |
| `promote` | 延迟晋级 | `ZRANGEBYSCORE delayed -inf now LIMIT 0 batch`（`batch` 固定 `100`，限制单次 EVAL 写入量），逐条 `ZREM delayed` + `RPUSH ready`；一个节拍内可连续调用直至返回不足 `batch` **或达到 `maxBatchesPerTick`（`10`）次**（每节拍最多推进 1000 条），余量留给下一节拍，避免积压时每节拍只推进 100 条也避免连续 EVAL 独占 Redis；并发消费者不会重复晋级 |
| `reserve` | 取任务建租约 | 循环 `LPOP ready`：若任务记录缺失（异常孤儿 ID）则 `ZREM delayed id`、`ZREM processing id` 清理该 ID 可能残留的索引，并按 5.1 固定 9 个后缀 `HDEL` 该 ID 残留的全部字段（与 9.2 场景 5「所有 `HDEL` 分支后 `<id>:*` 字段无一残留」一致），再继续取下一条，直到取到有效记录或 `ready` 为空；**单次 EVAL 内最多 `LPOP` 扫描 `batch`（100）个 ID**，达到上限即返回空、不建租约，剩余孤儿留给下一次调用（防止 ready 中大量孤儿时单个脚本长时间占用 Redis）；取到有效记录后**先查 `ZSCORE processing id` 与 `ZSCORE delayed id`**：该 ID 已在其他索引中说明索引出现重复（手工干预、旧版本数据等），则只清理本次 `ready` 副本并继续取下一条、不建租约（避免覆盖 `token` 让两个 handler 并发跑同一任务、先完成的 `ack` 删掉另一份记录）；否则 `HINCRBY attempts 1`、`HSET token=<新 token>`、`ZADD processing now+leaseMs id`，返回 `id/type/payload/attempts/max_attempts/created_at/run_at`（**`id` 必须回传**：它是后续 `renew`/`ack`/`fail` 的 ARGV 首项，也是 `TaskInfo.ID` 与日志 `task_id` 的唯一来源） |
| `renew` | 看门狗续期 | 先校验 `HGET token == 当前 token` 且 `ZSCORE processing id` 存在，才 `ZADD processing now+leaseMs id`；**绝不创建**缺失的任务记录或 processing 成员；不匹配返回 0 由 Go 侧判定失租约 |
| `ack` | 成功确认 | 校验 token 归属与 processing 成员身份；匹配则 `ZREM processing` + `HDEL` 该任务全部字段（按 5.1 固定 9 个后缀拼接、一次传入；即同时清空 `token`，与 6.1 三条离开 processing 路径的不变量一致）；不匹配返回 0，不做任何修改（旧持有者不能删除新持有者的任务） |
| `fail` | 失败确认 | 先校验 token 归属与 processing 成员身份（不匹配返回 0，不做任何修改）；两分支共同先 `ZREM processing` + 清空 `token`；`permanent=1` 或 `attempts >= max_attempts` 则写 `last_error`/`failed_at`、`LPUSH dead`（超上限时有界循环淘汰最旧条目并逐一 `HDEL` 其任务记录）；否则按 `baseMs`/`capMs` 计算退避时长、写 `last_error` 与 `run_at=retryAt`、`ZADD delayed retryAt` |
| `reclaim` | 过期租约回收 | `ZRANGEBYSCORE processing -inf now LIMIT 0 batch`（`batch` 固定 `100`，同一节拍内可连续调用直至返回不足 `batch` 或达到 `maxBatchesPerTick`（`10`）次，每节拍最多回收 1000 条，余量留给下一节拍）；**每条都先 `ZREM processing` + 清空 `token`，再按 `attempts >= max_attempts` 进死信（写 `last_error` 为回收原因、`failed_at`、`LPUSH dead`、超上限有界循环淘汰最旧并逐一 `HDEL` 其记录）或按退避更新 `last_error`/`run_at` + `ZADD delayed`；任务记录缺失（异常孤儿）则只清索引与该 ID 残留字段**；全程原子，不依赖原 token 存在，旧持有者的 `renew`/`ack`/`fail` 在回收后必然返回 0。完整步骤见下方脚本规格 |
| `replayDead` | 死信重放 | Go 侧先校验 `EnqueueOption`（非法直接返回 error，不碰 Redis）；再 `LREM dead 1 id` 命中才继续（未命中返回 0，绝不动活跃任务）；命中则重置 `attempts=0`、清空 `token`/`last_error`/`failed_at`，传了 `WithMaxAttempts` 则同步 `HSET max_attempts=新值`，按 `delayMs` 进 `delayed`（`run_at=now+delayMs`）或 `RPUSH ready` 入尾（`run_at=now`，即重放时刻），保留原 TaskID |
| `deleteDead` | 删除死信 | 先 `LREM dead 1 id`，命中才 `HDEL` 任务记录；未命中返回 0（绝不动活跃任务） |

**返回值契约**（每个脚本的注释、调用方与测试都按下表对齐，无脚本返回 `2`）：本表与下方「ARGV 契约」表共同构成 `scripts.go` 中 9 个 typed wrapper 的签名，是脚本契约的**单一事实来源**；各调用文件（`enqueue.go`/`scheduler.go`/`executor.go`/`lease.go`/`finalize.go`/`dead.go`）只调用 wrapper，不重复拼 `KEYS`/`ARGV` 或解释返回值。

| 脚本 | 返回值 | Go 侧含义 |
|---|---|---|
| `enqueue` | 无 `return`（nil） | 脚本不产生失败分支，Redis 命令错误由 go-redis 返回 error；任务 ID 由 Go 侧生成后作 ARGV 传入（见 10 节） |
| `promote` | 本次晋级条数（整数，`0` ~ `batch`） | `< batch` 或本节拍累计 `maxBatchesPerTick` 次即停止连续调用 |
| `reserve` | 命中时 `id/type/payload/attempts/max_attempts/created_at/run_at` 数组（顺序固定，第一项为任务 ID）；空数组或 nil 表示本次未取到有效任务 | Go 侧从第一项取 `TaskID`，供 `TaskInfo.ID`、日志 `task_id` 与 `renew`/`ack`/`fail` 的 `id` ARGV 使用；空则等待下一节拍/槽位通知，达到孤儿扫描上限同样返回空、不建租约。token 不在此返回值中（见下） |
| `renew` | `1` 续期成功 / `0` token 不匹配或 processing 成员缺失 | `0` 判失租约；任务已结束时静默退出（见 6.3 竞态说明） |
| `ack` / `fail` | `1` 确认生效 / `0` token 或 processing 成员校验未通过 | `0` 只记日志，不改任务状态 |
| `reclaim` | 本次扫描（含孤儿清理）条数（整数，`0` ~ `batch`） | 同 `promote` 的停止条件；脚本不逐条回传「进死信还是重试」的分支结果，Go 侧只按条数决定是否继续调用（见 8 节关于租约过期死信不逐条记 ERROR 的说明） |
| `replayDead` / `deleteDead` | `1` 命中 / `0` 未命中 | `0` 对应 Go API 返回 `(false, nil)` |

**ARGV 契约**（除五个固定 `KEYS` 外；各脚本注释、调用方与测试按下表对齐，时间值只传时长、不传绝对时间戳，见 5.2）：`now` 一律由脚本开头 `redis.call("TIME")` 取一次后复用（见 5.2）、`batch` 一律为脚本常量（`100`），**所有脚本都不传这两项、也不由调用方覆盖**；表中「无」表示只有 `KEYS`、没有 ARGV。

| 脚本 | ARGV |
|---|---|
| `enqueue` | `id`、`type`、`payload`、`delayMs`、`maxAttempts` |
| `promote` | 无 |
| `reserve` | `token`、`leaseMs` |
| `renew` | `id`、`token`、`leaseMs` |
| `ack` | `id`、`token` |
| `fail` | `id`、`token`、`permanent`、`lastError`、`baseMs`、`capMs`、`deadMaxLen` |
| `reclaim` | `baseMs`、`capMs`、`deadMaxLen`、`reclaimReason` |
| `replayDead` | `id`、`delayMs`、`maxAttempts`（可选；未传表示不覆盖 `max_attempts`） |
| `deleteDead` | `id` |

Go 侧 ARGV 名统一用 lowerCamelCase，写入任务记录后对应的 Redis 字段名见 5.1（如 `lastError` → `last_error`、`maxAttempts` → `max_attempts`）；因 Redis key 固定，`id` 只用于拼 `<id>:<field>` 形式的 HASH 字段，不用于构造 key。

租约 token 的数据流：Go 侧在每次 `reserve` 调用前生成新的 UUID v7，作为 ARGV 传入脚本写入 `token` 字段并自行持有；**脚本不生成、也不返回 token**，续期与确认时再由 Go 侧把该 token 作 ARGV 传入做归属校验（与 5.2「时间值只传时长、不传绝对时间戳」不冲突：token 不是时间值）。

**`reclaim` 脚本完整步骤**（可直接翻译为 `reclaimScript.lua`；`KEYS` 与其他脚本一致，为 `ready`/`delayed`/`processing`/`dead`/`tasks` 五个固定 key）：

```text
ARGV: baseMs, capMs, deadMaxLen, reclaimReason
  - 脚本开头 now = redis.call("TIME") 换算为 Unix 毫秒，全脚本复用；Go 侧不传绝对时间戳、时间值只传时长（见 5.2）
  - reclaimReason 由 Go 侧按 UTF-8 rune 边界截断到 <= 1024 字节后传入，脚本只做 HSET
  - batch 固定 100，作为脚本常量（与 promote 同值同名），不由调用方覆盖

ids = ZRANGEBYSCORE processing -inf now LIMIT 0 100
for _, id in ipairs(ids) do
    -- 先断租约：无论后续走哪个分支，索引与 token 必须先清干净
    ZREM processing id
    HDEL tasks id..":token"
    if not HEXISTS tasks id..":type" then          -- 异常孤儿 ID
        ZREM delayed id
        HDEL tasks 按 5.1 固定 9 个后缀拼出的该 id 全部字段
        -- 不写 dead / delayed，也不写 last_error
    else
        attempts    = tonumber(HGET tasks id..":attempts") or 0
        maxAttempts = tonumber(HGET tasks id..":max_attempts") or 0
        HSET tasks id..":last_error" reclaimReason
        if attempts >= maxAttempts then
            HSET tasks id..":failed_at" now
            LPUSH dead id
            evicted = 0
            while deadMaxLen > 0 and LLEN dead > deadMaxLen and evicted < batch do  -- 有界收敛：单次 EVAL 最多淘汰 batch 条
                oldest = RPOP dead
                HDEL tasks 按 5.1 固定 9 个后缀拼出的 oldest 全部字段
                evicted = evicted + 1
            end
        else
            retryAt = now + min(baseMs * 2^(attempts-1), capMs)  -- 饱和运算，达到 cap 即截断
            HSET tasks id..":run_at" retryAt
            ZADD delayed retryAt id
        end
    end
end
return #ids   -- 本次扫描（含孤儿清理）的条数；Go 侧以 < batch 或本节拍累计调用达 maxBatchesPerTick 次作为停止条件
```

回收是 `processing → delayed/dead` 的**完整迁移**：先 `ZREM processing` + 清空 `token`，再写目标索引与字段，全过程在单次 `EVAL` 内完成，不依赖原 token 存在。这保证三点：① 同一 ID 不在 `processing` 中残留而被下一节拍反复回收，也不会因此在 `delayed`/`ready` 中出现多份导致双跑；② 旧持有者迟到的 `renew` 因 `token` 已空且 `ZSCORE processing` 不存在而返回 0（判失租约），迟到的 `ack`/`fail` 因 processing 成员身份校验失败返回 0，不会删除新持有者或已重排的任务记录；③ 5.1「`token` 仅在 processing 期间非空」在 `ack`/`fail`/`reclaim` 三条离开 processing 的路径上都成立；`replayDead` 是第四条清空 `token` 的路径，但它从 `dead` 重入队、起点不是 processing，只重置残留字段，不做 `ZREM processing` 也不校验 processing 成员身份。因此 `reserve` 是唯一写入 `token` 的路径。

所有脚本的 `KEYS` 只包含 `<prefix>:tq:` 下的固定槽位 key（`ready`/`delayed`/`processing`/`dead`/`tasks`）；token 由 Go 侧每次 `Reserve` 生成新的 UUID v7 并作 ARGV 传入（见上方「租约 token 的数据流」段），续期、确认都在 Lua 内先校验 token 再写入，杜绝「先读后写」竞态与误确认。`fail` 与 `reclaim` 的退避时长按饱和运算计算 `min(base × 2^(attempts-1), cap)`：倍增一旦达到或超过 `cap` 即截断，避免大 `attempts` 下整数溢出；写入 `last_error` 的文本统一由 **Go 侧在传 ARGV 前**经 `textutil.go` 的纯函数按 UTF-8 rune 边界截断到不超过 1024 字节（不切开多字节字符），Lua 只做 `HSET`、不做 UTF-8 处理（Redis Lua 5.1 无 UTF-8 库）：来源包括 handler 返回的 error / `Permanent` / `Decode` 失败 / 未注册 `Pattern` 提示（走 `fail`）与租约过期回收原因（走 `reclaim` 的 `reclaimReason`）。

**死信淘汰统一规则**：`fail` 与 `reclaim` 进死信时都在同一 `EVAL` 内 `LPUSH dead` 后按 `deadMaxLen` 循环 `RPOP`，每弹出一个最旧 ID 就 `HDEL` 该 ID 的全部字段，直到 `LLEN dead <= deadMaxLen` 或本次淘汰数达到 `batch`（100 条）；`deadMaxLen = 0` 表示不限、不淘汰。用**有界循环**而非单次弹出或 `LTRIM`：正常路径每次 `LPUSH` 只多 1 条，循环最多执行 1 次；历史列表超限或运维调小 `deadMaxLen` 时由后续进死信的脚本逐次收敛，既避免单次 EVAL 淘汰成百上千条而长时间独占 Redis（与下方批量上限同一意图），也保证列表与任务记录始终在同一次原子操作内同步清理。**运维侧把 `deadMaxLen` 调小且现存列表远超新上限时，应先 `LTRIM dead 0 newMax-1` 并清理被裁 ID 的任务记录**，或接受其在后续失败中逐步收敛。这也是 5.1 `dead` 行与 6.2 `fail`/`reclaim` 行所指的同一动作。

**节拍批量与扫描上限**（内部常量，不新增公开 Option）：`batch = 100` 同时是 `promote`/`reclaim` 单次 EVAL 的条数上限、`reserve` 单次 EVAL 的孤儿扫描上限与死信淘汰循环的单次淘汰上限；`maxBatchesPerTick = 10` 是每节拍、每类脚本的连续调用次数上限（即 `promote` 与 `reclaim` 每节拍各最多推进/回收 1000 条）。任一上限到达即停止本节拍该类脚本并把余量留到下一节拍，随后仍照常执行另一类脚本与 `reserve`。这样既不会在积压时每节拍只推进 100 条，也不会让单轮询 goroutine 用无界 EVAL 序列长时间独占 Redis 而饿死取任务、过期回收与看门狗心跳；节拍检查不因 `ready` 非空而跳过（见 7 节第 1 点）。**口径提醒**：脚本内的 `batch` 是 Lua 常量（`100`）、按 ARGV 契约不由调用方覆盖；Go 侧同名包内 `var batch` 只用于「连续调用停止条件（`n < batch`）」与 `DeadTasks` 的 pipeline 分批大小（见 6.4），因此 9.1 的测试替身若替换 `batch`，必须保证与脚本常量一致，否则停止条件会与脚本实际批量脱节。

### 6.3 租约、续期与失联

Reserve 成功后，worker 为该任务启动看门狗（策略与 `zclock` 同源）：

| 项目 | 取值/规则 |
|---|---|
| 续期间隔 | `Lease / 3` |
| 单次续期命令预算 | `renewTimeoutFor(Lease) = min(5s, Lease / 6)`（与 `zclock.renewTimeoutFor(ttl)` 同名的函数式口径，库自己掐表，不完全依赖客户端 ctx 行为） |
| 租约安全截止时间 | 先取安全余量 `leaseBudget = Lease.Truncate(ms) - renewTimeoutFor(Lease)`（与 `zclock.leaseBudget()` 同口径，Redis 会把过期时间截断到毫秒，这里同样截断以免高估）；`safeUntil = 上次续期发令时刻 + leaseBudget`，用本机单调时钟推进；**首次以 `reserve` 发令时刻为起点**（看门狗启动时还没有「上次续期」，取零值会让首次租约立刻被判失租约）；到点说明再续期成功也来不及在过期前停下任务 |
| 判定失租约 | ① 续期返回 0（token 不匹配、processing 成员不存在），立即判定，但**任务已结束（含已发起确认）时不判**（见下文竞态说明）；`reclaim` 已清空 `token` 并 `ZREM processing`，故被回收任务的旧持有者首次续期即判失租约；② Redis 命令出错或超时连续 2 次（`renewMaxFailures = 2`，单次抖动不中止任务）；③ 到达上述 `safeUntil` |
| 失租约动作 | 停止看门狗，以 `ErrLeaseLost` 作为取消原因取消 handler ctx，并记一条 Error 日志 |
| 停机超时动作 | 停止所有在途任务的看门狗，以 `ErrShutdownTimeout` 作为取消原因取消其 handler ctx，进入两段有界收尾阶段（见第 7 节第 4 点） |
| 最长运行时长 | 不设上限（与 `zclock` 的 24h 兜底不同）：任务执行多久就续期多久，由 handler 自行响应 ctx 与停机预算约束 |

与 `zclock` 不同，这里不直接复用 `zclock.RedisLock`：任务的「出队 + 建租约」必须与状态变更在同一个 Lua 脚本内原子完成，而 `zclock` 的锁是独立的 key 与独立的取锁协议，两步执行会在中间留下崩溃丢任务的窗口。因此 `zctask` 自带基于 `processing` ZSET + token 字段的轻量租约，但沿用相同的 token 校验与看门狗策略（含上表已定义的 `leaseBudget`/`safeUntil`、`renewTimeoutFor(Lease)` 与 `renewMaxFailures = 2`）。

**时间口径与竞态**：5.2 的 Redis `TIME` 只决定服务端写入的到期时刻（`delayed`/`processing` 的 score），看门狗的 `safeUntil` 基于本机单调时钟做保守估计，不拿本机墙钟与 Redis 时间直接相减；判失租约的权威信号是 `renew` 返回 0。worker 在 handler 返回后会先置「任务已结束」标志再停看门狗、发起确认，因此看门狗与 `ack`/`fail` 并发时若因记录已被删除而拿到 0，应静默退出，既不取消已完成任务的 ctx，也不记 ERROR。

handler ctx 的取消规则：

- handler ctx **不由** `zcquit.GetCtx()` 直接派生：库不向任务注入退出信号，退出信号只取消 `Run` 的 ctx；
- 正常返回、优雅停机排空期间**不会**取消 handler ctx；
- 只有失租约（`ErrLeaseLost`）或停机等待超过 `ShutdownTimeout` 强制取消（`ErrShutdownTimeout`）才会取消；
- 任务内部是否自行监听 `zcquit.GetCtx()`、是否尊重 handler ctx、因响应退出而提前返回什么值，由任务自己决定，zctask 不干预也不做特殊豁免：handler 返回 `nil` 照常确认，返回非 `nil` 照常按重试/死信处理；
- 任务完成后（无论成功或失败）一律先置「任务已结束」标志、停看门狗，再用**独立的 5 秒预算 ctx** 调 `ack`/`fail`（不受停机 ctx 影响）；若此时 token 已不属于自己（例如已失租约并被回收），脚本返回 0，worker 只记日志不再写任务状态，由回收流程决定后续重试/死信；**仅当尚未置「已停机」时才发起确认**（超时路径即收尾窗口 W 尚未结束；正常排空路径在排空完成时才置），置「已停机」后迟到的 handler 跳过 `ack`/`fail` 并记 WARN，任务由租约到期回收；置「已停机」前已发起的确认在窗口 C 内等待完成（见第 7 节第 4 点）。正常排空路径没有 W，但同样在排空完成时置「已停机」并在 C 内等待已发起的确认退出后才返回，避免 `Run` 返回 `nil` 时仍有库侧 Redis 调用在飞。

### 6.4 重试、死信与不可恢复错误

- **可重试错误**：`Handle` 返回普通非 `nil` error（包括 panic，见下）以及未注册 `Pattern`（见下），worker 以 `fail(permanent=0)` 确认；`attempts < max_attempts` 时进入 `delayed`，延迟 `min(base × 2^(attempts-1), cap)`；`attempts >= max_attempts` 进入死信。
- **未注册 `Pattern`（路由未就绪）**：`reserve` 得到的 `Pattern` 在本实例注册表无对应 handler 时，不是任务损坏，而是消费者版本/部署暂时不匹配：worker 调用 `fail(permanent=0, last_error="未注册的任务类型: <pattern>")`，计入 `attempts` 并按退避重试，不直接进死信；同前缀下已升级/已注册该 handler 的消费者可在重试中取走执行。若始终没有消费者支持该类型，则在 `attempts >= max_attempts` 后进死信（`last_error` 仍保留该原因，便于区分投错前缀与业务失败）。默认重试窗口约 15s，滚动发布更长时可对新类型任务用任务级 `WithMaxAttempts` 放宽，或在构造 `*Queue` 时用队列级 `WithRetryBackoff(base, cap)` 整体放宽退避窗口（后者对该队列全部任务生效，与 3.5 同口径）；长期不同处理器集合仍应使用不同 `keyPrefix`。
- **租约过期（Reclaim）**：消费者崩溃或卡死超过租约未续期，任务被回收；这次尝试已经计过数（Reserve 时 +1），`attempts >= max_attempts` 则进死信，否则按同一退避公式重新延迟；进死信时 `last_error` 记为租约过期回收原因。回收在单次 `EVAL` 内先 `ZREM processing` 并清空 `token` 再写 `delayed`/`dead`（完整步骤见 6.2），因此旧持有者迟到的 `renew`/`ack`/`fail` 一律返回 0，只记日志不改任务状态。
- **不可恢复错误**（不重试，首次即进死信，`last_error` 记录原因）：
  - `Decode(payload)` 返回 error（如 `DecodeJSON` 反序列化失败，自动包装为 `Permanent(err)`）；
  - `Handle` 返回 `Permanent(err)` 或包装了 `ErrPermanent` 的错误。
  - 两类错误统一走 `fail(permanent=1)` 写入死信，因此**不受 `max_attempts` 限制**，且同样受 token 归属校验保护：`Decode` 失败发生在 `reserve` 之后，worker 以本次 `reserve` 得到的 token 调用 `fail`；若脚本返回 0（说明租约已过期并被其他消费者回收），worker 只记日志、不再写任务状态，由 `reclaim` 按当前 `attempts` 决定后续重试或死信。
- **panic**：worker 的执行 goroutine 在「原型 `Decode` 分发 + 新实例 `Handle`」整段捕获 recover，记录 Error 日志（含任务 ID、Pattern 与堆栈），按可重试错误处理（计入尝试次数，走 `fail(permanent=0)` 重试/死信）；`Decode` 阶段 panic 时以本次 `reserve` 的 token 确认，若脚本返回 0 则只记日志、由 `reclaim` 决定后续。不得只包住 `Handle` 调用——未捕获的 `Decode` panic 会终止整个进程，与 9.2 场景 7「进程不崩溃」冲突。
- **死信记录**：`DeadTasks` 返回 `DeadTask` 列表（最新在前）：

```text
type DeadTask struct {
	ID          TaskID
	Pattern     string
	Payload     []byte // task.Encode 得到的原始字节，格式由任务自行解释
	Attempts    int
	MaxAttempts int
	LastError   string
	CreatedAt   time.Time
	FailedAt    time.Time
}
```

`DeadTask` 字段与 Redis 任务记录的映射及与 `TaskInfo` 的同义关系见 5.2（`CreatedAt` ≡ `EnqueuedAt`、`Attempts` ≡ `Attempt`）。

- 死信上限：超过 `WithDeadLetterMaxLen` 时有界循环淘汰最旧死信及其任务记录（与 `LPUSH dead` 在同一脚本内完成，规则见 6.2 死信淘汰统一规则），被淘汰的死信不可恢复；`0` 表示不限。
- `DeadTasks(ctx, limit)` 按最新在前返回最多 `limit` 条；`limit <= 0` 返回 error（与构造期/入队参数校验一致，避免把误传的 0 解释成「没有死信」）；列表为空时返回空切片。实现先 `LRANGE dead 0 limit-1`，再按内部常量 `batch`（100）**分批 `PIPELINE` 批量 `HMGET`** 按 ID 读取任务记录（不得逐 ID 往返：`limit` 可达 1000，最坏 1000 次 RTT；也不得把 `limit` 条塞进单次 pipeline，避免单次回包过大），每批一次 RTT；若期间因并发 `ReplayDead` / `DeleteDead` / 死信上限淘汰导致某 ID 的记录缺失，跳过该条（不报错、不补零值），因此返回值可能少于 `limit`。
- `ReplayDead` 默认立即重新入队（`attempts` 重置为 0，保留原 TaskID），可传 `WithDelay` / `WithMaxAttempts` 覆盖；`EnqueueOption` 在调用 Lua 前校验，非法（负延迟或 `WithMaxAttempts < 1`）直接返回 error 且**不会**先把死信从 `dead` 列表移除；传了 `WithMaxAttempts` 时同步更新任务记录的 `max_attempts` 字段，未传则沿用原值；未命中返回 `(false, nil)`。

### 6.5 语义与使用约束

| 主题 | 承诺 |
|---|---|
| 投递语义 | at-least-once：可能重复执行（handler 执行完但 ack 未到达、ack 回包丢失、租约过期被回收、进程崩溃等）；handler 必须幂等，建议用业务唯一键/幂等表 |
| 顺序 | 同一队列内 ready 为 FIFO，但延迟任务/重试任务到期后进入队尾；多消费者并发下不保证全局执行顺序 |
| 延迟与重试精度 | 不早于 `runAt`；实际执行时间受轮询节拍与在途并发影响，典型误差约一个 `PollInterval` |
| 消费者一致性 | 同一 `keyPrefix` 的多实例共享同一套队列数据，任务只会被一个 `reserve` 成功；`reserve` 另以 `ZSCORE processing`/`ZSCORE delayed` 防御索引重复副本（见 6.2），使「不在 `delayed`/`ready` 出现多份」不只依赖各写入脚本自洽；推荐各实例注册同一套 Pattern，短期版本差异由未注册 Pattern 的退避重试容忍，长期不一致则任务会在重试耗尽后进死信 |
| 生产者重试 | `Enqueue` 返回错误时无法区分「未写入」与「写入成功但回包丢失」，调用方重放投递同样需要业务幂等（或依赖业务键去重） |
| 手动操作安全 | `ReplayDead` / `DeleteDead` 只作用于 `dead` 列表内的 ID，不会影响执行中或待执行任务；库不提供按前缀清空等破坏性接口 |
| 停机收口 | `Run` 返回时库自有后台 goroutine 全退出、此后不再发起后台 Redis 调用（同步 API 不受限）；超时后残留 handler 由业务幂等兜底，库不为其发起确认（见第 7 节第 4 点） |

## 7. 消费者运行模型

`Run(ctx)` 内部由**轮询循环 + 并发槽位 + 每任务看门狗**组成，按 10 节分层落地：第 1 点归 `scheduler.go`、第 2、3 点归 `executor.go`（看门狗归 `lease.go`）、第 4 点归 `shutdown.go`（状态裁决归 `lifecycle.go`），`queue.go` 只做装配，避免调度、执行编排与停机状态机挤在单一文件：

1. **轮询循环**（单 goroutine）：每轮循环**先检查节拍是否到期**，到期则依次执行 `promote`（把到期 delayed 晋级 ready）与 `reclaim`（回收过期租约），每类可连续调用直至单次返回不足 `batch`（固定 `100`）或本节拍达到 `maxBatchesPerTick`（`10`）次（每类每节拍最多 1000 条），**上限到达后仍继续执行下一类脚本与 `reserve`**；随后只要有空闲并发槽位就连续 `reserve` 取任务，取到后为任务起一个执行 goroutine；`ready` 为空或槽位占满时等待下一个节拍或槽位释放通知。节拍检查不因 `ready` 非空而跳过，保证晋级与回收不被持续出队饿死。
2. **并发控制**：同时执行中的 handler 数不超过 `Concurrency`（与 4.1 定义一致）；**槽位在 handler 返回并置「任务已结束」后即释放**，确认 goroutine（独立 5 秒预算 ctx）不占槽位，单独由停机确认收口窗口 C 统一等待，因此确认延迟既不会减少可用并发，也不会吃掉 `ShutdownTimeout` 的排空预算。handler 忽略 ctx 一直不返回时槽位不会释放（库无法强行终止 goroutine，这是使用方责任）。
3. **单任务执行**：`reserve` 得到任务记录（含脚本回传的 `id`；token 由 Go 侧生成并持有，不由脚本返回，见 6.2 返回值契约）→ 用该 `id` 与 token 启动看门狗 → 按记录中的 `Pattern` 查注册表：
   - 未注册 → 以当前 token 调用 `fail(permanent=0, last_error="未注册的任务类型: <pattern>")` 按退避重试（返回 0 表示租约已被回收，只记日志不再写状态）；
   - 已注册 → **在 recover 边界内**调用原型 `Decode(payload)` 得到新的 `TaskHandler` 实例（`Decode` 返回 error 或 `(nil, nil)` 走 `fail(permanent=1)` 直接进死信，返回 0 同上），再以派生 ctx 与新实例调用 `Handle(ctx, TaskInfo)`（ctx 取消规则见 6.3）；`Decode` 与 `Handle` 的 panic 统一捕获、按可重试错误处理；
   - `Handle` 返回 → 置「任务已结束」→ 停看门狗 → `ack`（成功）或 `fail`（失败；`permanent` 判定分阶段：`Decode` 阶段返回的任一 error（含 `(nil, nil)`）一律 `permanent=1`，`Handle` 阶段 `permanent=1` 当且仅当 `errors.Is(err, ErrPermanent)`，否则 `permanent=0`；附退避计算所需的 `baseMs/capMs` 与死信上限参数）；确认用独立 5 秒预算 ctx，不受停机 ctx 影响（见 6.3）；尝试次数耗尽（`attempts >= max_attempts`）时 `fail` 同样进死信，日志按 8 节提升为 ERROR（见 3.4 末段）。
4. **优雅停机（与 `zcquit` 组合）**：`Run` 的 ctx 取消（通常来自 `zcquit.GetCtx()`）后按两阶段收尾：
   - **阶段 ① 排空（至 `ShutdownTimeout`）**：未开始的动作立即停止——不再 `reserve` 取新任务、不再 `promote` 延迟晋级、不再 `reclaim` 过期回收、不再启动任何新 handler；`ready`/`delayed` 中的任务保持原样，留给其他消费者或下次启动继续消费。已在跑的任务不取消 handler ctx，等待其正常返回并照常发起 `ack`/`fail`（确认在 C 内等待退出），上限 `ShutdownTimeout`；**排空完成不等于 `Run` 立即返回**：先置「已停机」禁止发起新确认，再进入与阶段 ② 共用的确认收口窗口 C（`5s`），等已发起的确认 goroutine 全部退出后才返回 `nil`（正常排空上界 `ShutdownTimeout + C`）。确认用独立 5 秒预算 ctx、不受停机 ctx 影响，故不能把「确认已发起」当成收口完成。
   - **阶段 ② 强制取消与两段有界收尾**：超时则以 `ErrShutdownTimeout` 取消所有在途 handler ctx、**停止其看门狗**并记 Error 日志，随后进入两段内部收尾（`W = 1s`、`C = 5s` 为固定内部常量，不新增公开 Option，测试可直接按精确上界断言）：
     - **窗口 `W = 1s`**（内部常量，固定值）：等待响应 ctx 的 handler 返回；W 内返回的 handler 照常走「置任务已结束 → 停看门狗 → 独立 5s 预算 `ack`/`fail`」，允许发起确认。
     - **窗口 `C = 5s`（两条停机路径共用的确认收口）**：W 到点即置「已停机」标志（正常排空路径在排空完成时即置），此后禁止发起任何新确认；C 用于等待此前已发起的确认 goroutine 全部退出（单次确认预算不超过 5s，故最迟在 C 内完成；阶段 ① 正常排空上界 `ShutdownTimeout + C`，阶段 ② 超时路径上界为 `ShutdownTimeout + W + C`）。**确认准入、确认计数与独立预算 ctx 的登记必须在 `lifecycle.go` 的同一把锁内原子完成**，确保已准入但尚未被调度执行的确认也一定在 C 的取消集合中，不能因 goroutine 调度延迟漏取消。**C 到点仍有在飞确认时，取消其独立预算 ctx（`lifecycle.go` 统一登记与取消）并等确认 goroutine 退出后才返回**：go-redis 尊重 ctx 取消、确认 goroutine 随即退出，被取消的确认由租约到期回收兜底（at-least-once），由此保证「`Run` 返回后不再发起后台 Redis 调用」在 C 到点这一边界上同样成立，而不只是「通常成立」。
     - W 结束后迟到的 handler 跳过 `ack`/`fail` 并记 WARN；`Run` 等库自有的轮询/看门狗/确认 goroutine 全部退出后返回 `ErrShutdownTimeout`（handler goroutine 无法被强制终止，是否响应 ctx 由 handler 自己决定）。停机总上界为 `ShutdownTimeout + W + C`。
   - **核心不变量**：`Run` 返回 ⇒ 库自有后台 goroutine 全退出，此后库不再发起任何**后台** Redis 调用（不含调用方显式触发的 `Enqueue`/死信管理等同步 API，见 4.4）；9.2 场景 9 的「返回后无后台 Redis 调用」断言同样只针对后台调用，可用命令计数或 `CLIENT PAUSE` 验证；超时后迟到的 handler 跳过确认，未确认任务留在 `processing`，租约自然到期后由任意消费者回收——**不会在停机时主动把任务放回 ready**（handler 可能尚未真正停止，立即放回会造成更短窗口的双跑）。看门狗与 handler ctx 必须在调度 goroutine 内、启动 handler goroutine **之前**同步登记到 `leaseSet`（`executor.go`），保证停机超时 `cancelAll` / `wait` 不会漏取消已启动但尚未获得调度的 handler，也不会与 `WaitGroup.Add` 并发。
   - 任务内部是否尊重 `zcquit.GetCtx()` 或 handler ctx，不属于 zctask 的管理范围：zctask 不向 handler 注入退出信号，只按 handler 的返回值走确认/重试，也不因任务提前返回或忽略 ctx 做特殊处理。
5. **Redis 故障**：轮询/晋级/回收/确认阶段遇到 Redis 错误时记录收敛日志（同一阶段首次 Error，持续故障不刷屏，恢复后一条 Info），按节拍重试；不退出 `Run`。确认阶段的失败（如 `ack` 超时）记日志后留给租约回收，体现 at-least-once 语义。

### 7.1 与 `zcquit` 的接线约定

1. `q.Run(zcquit.GetCtx())` 放在独立 goroutine，`defer close(runDone)` 标记 `Run` 已返回（正常排空或有界收尾完成，库自有 goroutine 已全部退出）。
2. 用 `zcquit.AddSigHandler` 的级别表达资源依赖：level 0 等 `<-runDone`，level 1 再关闭 Redis 客户端等下游资源。
3. 最后调用 `zcquit.Listen()` 阻塞等待全部 handler 完成；`zcquit` 取消全局 ctx → `Run` 停止未开始动作 → 等在途任务排空（含 C 收口，上界 `ShutdownTimeout + 5s`）或两段有界收尾（上界 `ShutdownTimeout + 1s + 5s`）→ `runDone` 关闭 → level 1 关资源 → `Listen` 返回。
4. zctask 不注册信号处理、不读取 `zcquit.TriggeredSignal()`；完整可编译示例见 [usage.md](usage.md)。
5. **调用方契约**：`ShutdownTimeout` 应大于 handler 响应取消信号并收尾所需时间；由于 Go 无法强制终止 goroutine，超时后仍可能有极少数不响应 ctx 的 handler 在运行并访问业务下游（DB/HTTP 等），level 1 关闭 Redis 客户端及业务资源时必须容忍，并由业务幂等兜底重复执行；handler 应检查 `errors.Is(context.Cause(ctx), zctask.ErrShutdownTimeout)` 尽快退出。zctask 在收尾窗口 W 结束后不再为迟到 handler 发起确认，`Run` 返回后库侧不会有任何 Redis 调用。

## 8. 日志与可观测性

统一以 `slog.Default()` 作为默认 logger（`Queue` 内部用包内可注入 `*slog.Logger` 字段持有、默认取 `slog.Default()`，见 9.1「测试 seam 约定」；不新增公开 Option，测试不用全局 `slog.SetDefault` 捕获以免与 `t.Parallel()` 冲突），框架自身日志携带 `"zckg", "zctask"` 属性，任务相关日志附带 `task_id`、`pattern`、`attempt` 等字段（避开 `level`/`msg`/`time`/`source` 等保留键）：

| 级别 | 场景 |
|---|---|
| ERROR | 任务进入死信（含原因：重试耗尽 / Decode 失败 / Permanent 错误 / 未注册 `Pattern` 耗尽）、任务执行 panic（`Decode` / `Handle`）、失租约判定、停机等待超时、确认命令失败（回包丢失/Redis 故障）。**租约过期耗尽进死信由 `reclaim` 在 Lua 内完成，脚本只回传扫描条数、不逐条回传分支结果，Go 侧无法逐条判定，故该路径不逐条记 ERROR**，由调用方用 `DeadTasks` 巡检发现（见 6.2 返回值契约与 `docs/maintainers.md` 巡检命令） |
| WARN | handler 返回错误但将重试、本实例未注册任务 `Pattern` 而按退避重试（含具体 pattern）、单次续期失败（未达连续阈值）、确认时发现租约已不归自己（旧持有者迟到确认被拒）、停机超时后迟到完成的 handler 跳过确认 |
| INFO | Redis 轮询故障恢复（收敛后的恢复日志）；死信相关操作不强制打日志，由调用方按需记录 |

## 9. 测试计划与验收

### 9.1 测试分层（遵循 AGENTS.md 测试文件命名约定）

| 层次 | 内容 | 环境 |
|---|---|---|
| 包内纯单元测试 | Option 校验、key 派生/前缀隔离（`keys_test.go`）、退避公式、`Enqueue` 的 Encode/Pattern 校验失败与 payload 软上限、`Handle` 注册校验（含并发注册的 race 用例）、`Permanent`/`EncodeJSON`/`DecodeJSON` helper 行为 | 无 Redis |
| 包内 Redis 集成测试（`{源码模块}_test.go` 内门控） | 默认 `127.0.0.1:6379`，`ZCTASK_TEST_REDIS_ADDR` 可覆盖；TCP 不可达 `t.Skip`（消息含 Redis 与原始错误），连通后的错误一律视为真实失败 | 本机 Redis 7（与 zclock/zccorn 同款容器；覆盖 5.3 第 7 点的 Redis ≥ 5 / effects replication 口径） |
| 并发/多实例场景测试 | 同一进程构造多个 `*Queue` 共享同一客户端与前缀，验证只有一个消费者拿到同一任务 | 本机 Redis |
| 独立 `integration/` 包 | `zcquit.GetCtx()` 端到端退出接线验证（9.2 场景 9 末项）、跨实例场景与**故障注入脚手架**：本地 TCP 故障代理或 `CLIENT PAUSE` 按命令类型制造确认回包延迟、租约失联现场，供 9.2 场景 5/9 使用（对齐 `zccorn/integration` 的 faultproxy 做法，隔离策略见下方「故障注入隔离」）；真 Redis 守卫与共享脚手架集中在该包内 | 本机 Redis（独占实例，`CLIENT PAUSE` 用例要求） |
| Lua 脚本差分 fuzz | **以 Redis 命令语义与 6.1 不变量为权威断言**（如「同一 ID 在 ready/delayed/processing/dead 中至多一处」「`token` 仅在 processing 期间非空」），进程内参考状态机只作第二 oracle 做差分；模型与实现同源，报错须先分流「实现错」还是「oracle 错」再补定向回归（遵循 AGENTS.md 差分测试要求）。`ZCTASK_ENGINE_FUZZ=1` 仅用于开启 fuzz 目标内的 Redis 差分执行，未设置时该差分部分按 Redis 门控跳过，普通 `go test` 跑种子与已存语料、不主动探索（探索需单独 `-fuzz`）；失败语料落 `testdata/fuzz`，参考模型放 `*_fuzz_test.go` 同文件，不另立与脚本同步演化的独立实现 | 本机 Redis（仅设门控时） |
| 文档编译校验 | 已落地 `docs_examples_compile_test.go`：`usage.md` 的 go 块必须是完整程序并用 overlay 编译，索引/维护者文档片段用 text 块 | 无 Redis |

**文件命名映射**（遵循 AGENTS.md「测试文件与其内的测试用例按被测源码模块划分」，禁止按批次/覆盖率聚合的跨模块文件）：

- 包内单测与 Redis 集成用例按 10 节落地文件一一对应：`queue_test.go`、`lifecycle_test.go`、`task_test.go`、`config_test.go`、`keys_test.go`、`scripts_test.go`、`enqueue_test.go`、`handler_test.go`、`scheduler_test.go`、`executor_test.go`、`shutdown_test.go`、`lease_test.go`、`finalize_test.go`、`textutil_test.go`、`dead_test.go`、`errors_test.go`（顺序与 10 节落地文件一致；`doc.go` 仅包注释，不设测试文件）；其中 `lifecycle_test.go`（纯状态机，无 Redis）、`scripts_test.go`（契约表 ↔ wrapper 签名）、`textutil_test.go`（rune 边界）与 `errors_test.go`（`classify` 分类表）是主要无 Redis 单测落点。同一被测模块的扩展/边界用例用 `{模块}_extra_test.go` / `{模块}_extra_unit_test.go`，回归锁死用 `*_regression_test.go`。
- 共享 Redis 门控、收尾释放与**测试 seam 替身**放 `testhelpers_test.go`：替身替换的是 9.1「测试 seam 约定」里的包内 `clock` / 脚本执行器 / `logger` 字段，而非直接 mock 庞大的 `redis.UniversalClient`；日志捕获基于可注入 `*slog.Logger`，不使用全局 `slog.SetDefault`，避免与 `t.Parallel()` 冲突（见 8 节、9.2 场景 12）。Lua 差分 fuzz 按脚本拆为 `*_fuzz_test.go`，种子、不变量与探索命令写在同文件注释，失败语料落 `testdata/fuzz`。
- 文档编译校验固定 `docs_examples_compile_test.go`（已落地）；**文档-代码偏离审查已落地 `docs_deviation_review_test.go`**（对齐 zcdb/zchttp 做法），用 AST 比对 `docs/README.md` 的 `text` 块签名与骨架/实现符号、结构校验 6.2「ARGV 契约」表与 `scripts.go` 的 embed 文件名及 wrapper 入参，防止 610 行设计稿的 `text` 块在骨架改动后静默漂移。
- `zctask/integration/` 是独立测试包（不是 `zctask` 包内文件），承载 `zcquit.GetCtx()` 端到端退出验证与跨实例场景；默认 `127.0.0.1:6379`、`ZCTASK_TEST_REDIS_ADDR` 可覆盖，不可达 `t.Skip`。该包对 `zcquit` 的引用属于**测试依赖**，不改变 1 节「`zctask` 包不依赖其他 `zckg` 模块」的边界。包内按主题拆 `harness_test.go`（真 Redis 守卫、`zcquit` 接线与退出脚手架）、`faultproxy_test.go`（按命令类型注入挂起/延迟）与场景文件；命令计数或 `MONITOR` 替换用于场景 9「返回后无后台 Redis 调用」的断言。

**测试 seam 约定**（仅包内实现细节，不新增公开 Option、不改变 2 节 API）：
9.2 的 14 个场景与 9.3 的逐行覆盖不能全部依赖「真 Redis + 真实时间」，否则停机窗口、`safeUntil` 到点、连续 2 次续期失败等分支无法稳定覆盖，套件也会变慢且 flaky。

- 4.1 列举的固定内部常量（`W`/`C`/`batch`/`maxBatchesPerTick`/`maxPayloadBytes`/`renewMaxFailures`、`renewTimeoutFor(Lease)` 等）定义为**包内 `var` 而非 `const`**：对调用方仍「不可通过 Option 调整」，但对同包 `_test.go` 可替换，并支持仓库既有的 `go test -overlay` 注入单点变异；默认值与全部语义口径不变，9.2 场景 9/14 的精确上界断言仍按默认值书写。**例外**：Lua 脚本内的 `batch`（`promote`/`reclaim`/`reserve`/死信淘汰）只能是脚本常量，Go 侧 `var batch` 仅驱动停止条件与 `DeadTasks` 分批，替换它时必须与脚本常量保持一致（见 6.2 末段）。
- `Queue` 内部以**包内接口字段**持有 `clock`（单调时钟与定时器，覆盖 `PollInterval`、停机 `W`/`C`、`safeUntil` 等时间分支）、脚本执行器（`scripts.go` 的 wrapper 集合）与 `logger`（`*slog.Logger`，默认 `slog.Default()`）。生产路径取真实实现，测试在同包替换字段即可确定性驱动场景 5/9/14 与场景 12 的日志收敛断言；`New` 的入参与 2 节公开 API 不变。

**故障注入隔离**：9.2 场景 5/9 的 `CLIENT PAUSE` 类用例必须独占 Redis 实例、禁用 `t.Parallel()`、使用独立 `keyPrefix`；与 `zclock`/`zccorn` 共用默认 `127.0.0.1:6379` 容器时不得执行全局 PAUSE（遵循 AGENTS.md 测试独立性）。优先用 `faultproxy_test.go` 的本地 TCP 故障代理按命令类型注入挂起/延迟（对齐 `zccorn/integration`），只对目标连接生效。场景 9「返回后无后台 Redis 调用」用命令计数（go-redis hook）或 `MONITOR` 替换判定，观测窗口至少覆盖 `Run` 返回后的一个完整 `PollInterval + C`，期间不得出现库自有的后台 Redis 命令（调用方显式触发的同步 API 不受此约束，见 7 节第 4 点核心不变量）。

### 9.2 必测场景

1. 立即任务：投递 → 消费 → `reserve` 返回值第一项的 `id` 与 `Enqueue` 返回的 `TaskID` 一致 → 原型 `Decode` 得到新实例、`Handle` 的 receiver 收到业务字段且 `TaskInfo` 字段正确（ID/Pattern/Attempt/MaxAttempts/时间）→ 任务记录与索引全部清理。
2. 延迟任务：`WithDelay` 到期前不可被取走；到期后晋级并执行；不早于 `runAt`；多消费者并发晋级不重复。
3. 重试：handler 连续失败按退避延迟重试，第 `max_attempts` 次失败后进入死信；`WithMaxAttempts(1)` 首次失败即死信；重试期间 `Attempt` 递增且 `ID` 不变。
4. 死信管理：`DeadTasks` 字段与顺序（`Pattern`/`Payload` 保留原始字节）、`limit` 上限生效且 `limit <= 0` 返回 error；`ReplayDead` 重置 `attempts` 并保留 TaskID，重放后可成功执行，`WithMaxAttempts` 覆盖同步更新 `max_attempts`，非法 `EnqueueOption` 返回 error 且死信仍留在列表中；`DeleteDead` 移除记录；超过 `WithDeadLetterMaxLen` 上限（Lua ARGV `deadMaxLen`）时有界循环淘汰最旧死信并逐一清理其任务记录（含上限调小或历史已超限时单次 EVAL 最多淘汰 `batch` 条、余量由后续进死信的脚本收敛，且被淘汰记录不残留）；对非死信 ID 的 `ReplayDead`/`DeleteDead` 返回 `false` 且不影响活跃任务。
5. 租约：handler 正常执行超过 `Lease` 仍持续续期不被回收；模拟消费者失联（停止续期/直接改 Redis）后租约到期被回收并重试/进死信；失租约时 handler ctx 以 `ErrLeaseLost` 取消；**回收必须是完整迁移**——断言回收后 `processing` 已无该 ID、`token` 字段已清空、旧 token 的 `renew`/`ack`/`fail` 均被拒绝且旧 `ack` 不删除已重排的任务记录、连续多个节拍不会重复回收同一 ID 或在 `delayed`/`ready` 中出现同一 ID 多份；`attempts >= max_attempts` 的回收分支验证进死信与超上限淘汰；`processing` 中孤儿 ID（记录被手工删除）验证只清索引不留残余；另人为在 `ready` 塞入重复 ID（或让同一 ID 同时存在于 `processing`/`delayed`），验证 `reserve` 的 `ZSCORE` 防御只跳过重复副本、不覆盖 `token` 也不产生两份租约与两个并发 handler；断言所有 `HDEL` 分支后该 ID 的 `<id>:*` 字段无一残留（含按 5.1 固定 9 个后缀逐项检查）；handler 返回并确认的同时看门狗续期拿到 0 时不误判失租约、不记 ERROR。
6. 不可恢复错误：`Decode` 失败（含返回 `(nil, nil)`）、`Handle` 返回 `Permanent(err)` 均以 `fail(permanent=1)` 直接进死信且 `last_error` 可读，不重试、不受 `max_attempts` 限制；含中文长错误的 `last_error` 截断后仍为合法 UTF-8 且不超过 1024 字节，并覆盖全部来源（handler error / `Permanent` / `Decode` 失败 / 未注册 `Pattern` 提示走 `fail`，租约过期回收原因走 `reclaim` 的 `reclaimReason`），截断统一由 `textutil.go` 纯函数在 Go 侧完成、Lua 不做 UTF-8 处理（`textutil_test.go` 覆盖 rune 边界与全部来源，`errors_test.go` 表驱动覆盖 `classify` 的分阶段判定）；租约已被回收时 `fail` 返回 0、不覆盖新持有者状态；`Permanent(nil)` 视为成功。
7. panic：分别验证自定义 `Decode` 阶段与 `Handle` 阶段 panic 都被捕获、记 Error 日志（含任务 ID、Pattern）、按 `fail(permanent=0)` 计入尝试次数并走重试/死信，且进程不崩溃、后续任务仍可正常消费；注册期 `Pattern()` 与入队期 `Encode()` 的用户代码 panic 按调用方错误直接暴露（不吞）。
8. 并发与在途限制：`Concurrency` 上限生效；多消费者（同前缀多个实例）并发取任务无重复执行（在租约有效期内）。
9. 优雅停机：ctx 取消后未开始的动作（取新任务、延迟晋级、过期回收）立即停止；在途任务在 `ShutdownTimeout` 内完成并正常确认，且正常排空返回 `nil` 前已发起的确认全部退出、返回后无后台 Redis 调用（同步 API 不受限；正常排空上界 `ShutdownTimeout + C`；可构造「确认在最后一刻发起且回包延迟」的用例验证不会提前返回或被 level 1 关闭的客户端打断）；**另构造「确认在飞且永不返回」的用例，验证窗口 C 到点时取消其预算 ctx 并等其退出，`Run` 返回后不残留确认 goroutine**；超时路径验证 handler ctx 以 `ErrShutdownTimeout` 取消、看门狗已停止（`processing` 中的 score 不再推进，Redis 时间超过该 score 后任务可被其他消费者回收）、响应 ctx 的 handler 在窗口 W 内返回并发起确认、W 内已发起的确认在窗口 C 内等其完成、顽固 handler 在 W 结束后迟到返回时不发起 `ack`/`fail` 并记 WARN、`Run` 在精确上界 `ShutdownTimeout + 1s + 5s`（`W = 1s`、`C = 5s` 为内部常量）内返回 `ErrShutdownTimeout` 且此后无后台 Redis 调用；另用 `zcquit.GetCtx()` 接线做一次端到端退出验证（落在 `zctask/integration/`，见 9.1；level 0 等 `Run` 返回、level 1 关资源后无库侧 Redis 错误日志；「返回后无后台 Redis 调用」的观测窗口见 9.1「故障注入隔离」）。
10. 前缀隔离：同一 Redis DB 上两个不同前缀队列互不可见、互不阻塞；同前缀不同客户端共享队列。
11. 语义要求：原始 payload 字节在整条链路（写入/读取/重放）中不被改写；`EncodeJSON`/`DecodeJSON` 的 `null`/`[]byte` base64/`json.RawMessage` 行为与 `encoding/json` 一致；自定义非 JSON 编解码任务不经过 helper 也能正常工作；`Encode` 结果超过 `maxPayloadBytes`（1MB）时 `Enqueue` 在写 Redis 前返回 error 且不产生任何 key 写入。
12. 日志收敛：Redis 故障持续期间不按轮询节拍刷屏，恢复后输出一条 Info（基于 9.1「测试 seam 约定」的可注入 logger 捕获，不用全局 `slog.SetDefault`），并覆盖 `classify` 判定的 ERROR/WARN 分级。
13. 滚动发布 / 未注册 `Pattern`：同前缀两个 `*Queue` 实例，A 未注册新 `Pattern`、B 已注册；A 先 `reserve` 到新类型任务后以 `fail(permanent=0)` 退避重试（不立即死信、`last_error` 含具体 pattern、日志为 WARN），重试窗口内由 B 成功消费；另验证始终无实例注册时任务在尝试耗尽后进死信（ERROR），且任务级 `WithMaxAttempts` / 队列级 `WithRetryBackoff` 可延长等待窗口。
14. 节拍批量上界与公平性：构造 `delayed` 到期与 `processing` 过期各超过 1000 条的积压，验证单个节拍 `promote`/`reclaim` 各最多推进/回收 1000 条（各 10 次 EVAL）、余量在后续节拍继续推进且最终全部处理完，期间 `reserve` 仍能取到任务、看门狗续期不被饿死；另构造 `ready` 中连续超过 100 个孤儿 ID，验证 `reserve` 单次 EVAL 最多扫描 100 个、达到上限即返回空且不长时间占用 Redis。

### 9.3 质量要求

- 新增 **Go 代码**的每个可执行行映射到 `go tool cover` 的 block，确认无 `count=0` 的未验证分支；关键分支用仓库既有的 `go test -overlay` 做一次变异自检（如把 `classify` 的 `Decode` 阶段判定改反、把 `lifecycle.go` 的确认准入判定去掉、把槽位释放时机改到确认后），确认对应用例失败。**Lua 脚本不在 `go tool cover` 的 profile 内**：token 校验、`attempts >= max` 等分支由 9.1 差分 fuzz 的权威不变量与 9.2 场景 5/6 的定向回归覆盖，两套机制分开统计、不可互相替代（配合 9.1「测试 seam 约定」缩短时间常量）。
- 6.1 的状态机不变量（三条离开 processing 的路径必须同时 `ZREM processing` 与清空 `token`、`reserve` 是唯一写 `token` 的路径、同一 ID 在四个索引中至多一处等）写成**表驱动可执行断言**，与 9.1 差分 fuzz 的权威不变量共用同一份表；6.1 的 ASCII 图降级为说明性材料，不变量以该表为准，避免图、脚本清单与 11 节决策 9 三处同步演化。
- `gofmt -l .` 无输出，`go vet ./...` 通过，`go test -race ./zctask/...` 通过（`go test -race ./...` 会在本机无 Redis 时被 `zccorn/integration` 的「必跑不 Skip」守卫打断，全量 race 需先起 Redis，参见 AGENTS.md 集成测试环境）。
- Lua 脚本契约的注释与测试按 6.2「返回值契约」表同步说明每个返回值含义（`0/1` 命中与否、条数、字段数组或空/nil；无脚本返回 `2`），按「ARGV 契约」表核对每个脚本的入参清单（时间值只传时长、非时间 ARGV 齐全），核对点集中在 `scripts.go` 的 wrapper 签名与 `docs_deviation_review_test.go` 的结构校验两处，并覆盖 `promote`/`reclaim` 的停止条件与 `renew` 返回 0 的竞态屏蔽。

## 10. 落地文件规划

设计阶段的代码：

| 文件 | 内容 |
|---|---|
| `zctask.go` | 原 API 骨架；实现时已按职责拆分到下列文件，公开签名不变 |
| `docs/README.md` | 本设计稿与模块总览（片段统一用 `text` 块） |
| `docs/usage.md` | 使用者文档：完整可编译示例（`SendEmail` + `Permanent` + 死信巡检 + `zcquit` 接线）与接入要点 |
| `docs_examples_compile_test.go` | `usage.md` 示例编译级校验与 `text` 块约定锁死 |

已落地的文件（模块文档结构对齐 `zclock`/`zccorn`）：

| 文件 | 职责 |
|---|---|
| `doc.go` | 包注释与文件职责索引（仅注释，不设对应测试文件） |
| `queue.go` | `Queue` 类型、`New`、`Run` 装配：只组装并转发到下列各子系统，不承载调度、执行或停机逻辑 |
| `lifecycle.go` | **生命周期状态机的唯一 owner**：原子状态位 `new` → `running` → `stopped`、注册期互斥/只读切换、「已停机」标志与「是否允许发起确认」的准入判定、确认计数与独立预算 ctx 的原子登记及统一取消（窗口 C 到点的收口，见 7 节第 4 点）（见 3.5、7 节第 4 点）。做成不依赖 Redis 的纯状态机，可无 Redis 单测；`queue.go` 负责置 `running`，`shutdown.go` 负责置「已停机」，`handler.go` 只向它查询 |
| `task.go` | `Task`/`TaskHandler`/`TaskInfo`、`Permanent`/`ErrPermanent`、`EncodeJSON`/`DecodeJSON` |
| `config.go` | `Option`/`EnqueueOption`、默认值与构造期校验 |
| `keys.go` | 前缀派生 5 个固定 key、`<id>:<field>` 字段名拼接与 9 个固定字段后缀清单（供各脚本一次性 `HDEL`） |
| `scripts.go` | **Lua 执行层（脚本契约的单一事实来源）**：9 个脚本的 `//go:embed` + 每个脚本一个 typed wrapper，统一拼 `KEYS`/`ARGV`、执行 `EVAL`、解析返回值；6.2「返回值契约」「ARGV 契约」两表即这组 wrapper 的签名，调用方不重复拼装、测试按表核对一处即可（见 9.3） |
| `enqueue.go` | `Enqueue`、任务 ID 生成、`Encode` 结果的 `maxPayloadBytes` 软上限校验，调用 `scripts.go` 的 `enqueue` wrapper |
| `handler.go` | `Handle` 注册表与原型 `Decode` 分发；注册期状态裁决交给 `lifecycle.go`，执行边界交给 `executor.go` |
| `scheduler.go` | 轮询循环、节拍检查、`promote`/`reclaim`/`reserve` 调度与 `batch`/`maxBatchesPerTick` 上限（7 节第 1 点） |
| `executor.go` | 单任务执行编排与并发槽位：`Decode` 分发 + `Handle` 整段 recover、置「任务已结束」、停看门狗、按 `classify` 结果发起确认（7 节第 2、3 点）；在途 handler 计数与单次关闭的完成通道（不用 `WaitGroup` + 等待者 goroutine，避免顽固 handler 永不返回时等待者随 `Run` 返回一起泄漏） |
| `shutdown.go` | 优雅停机状态机：阶段 ① 排空、阶段 ② 强制取消与 `W`/`C` 两段收尾、已发起确认的收口（7 节第 4 点）；与 `lifecycle.go` 的「已停机」标志单一写入方对接 |
| `lease.go` | 看门狗续期、租约安全截止时间与失租约判定（含「任务已结束」竞态屏蔽）、在途看门狗集合（任务结束即移出，避免长跑进程内集合无界增长）、停机超时停止看门狗、`ErrLeaseLost` |
| `finalize.go` | `ack`/`fail` 确认路径，使用 `lifecycle.go` 在确认准入时原子登记的独立 5 秒预算 ctx；按本次 `reserve` 回传的 `attempts`/`max_attempts` 判定「是否进死信」并据此分级日志（见 3.4、8 节） |
| `textutil.go` | `last_error` 文本的 UTF-8 rune 边界截断纯函数（≤1024 字节），供 `finalize.go` 与各 `fail` 来源、`scheduler.go` 的 `reclaimReason` 共用；无依赖基础层，调度层不反向依赖确认层 |
| `dead.go` | `DeadTasks`、`ReplayDead`、`DeleteDead` 与 `DeadTask` 类型 |
| `errors.go` | `ErrLeaseLost`、`ErrShutdownTimeout`、`MinLease` 等，以及**错误分类纯函数 `classify(stage, err) -> (permanent, level, text)`**：把 3.4、6.4、7 节第 3 点、8 节散落的 `permanent` 判定、日志级别与 `last_error` 来源收敛到单一判定点，天然可单测 |
| `*Script.lua` | 每个 Lua 脚本独立文件，由 `scripts.go` `//go:embed`；按 6.2 命名映射由脚本名拼 `Script.lua`（如 `reserveScript.lua`、`reclaimScript.lua`、`replayDeadScript.lua`），与 `zclock` 一致 |
| `docs/maintainers.md` | 已补齐（文件职责索引、契约改动检查清单、测试运行方式与推荐巡检命令）；含推荐巡检命令：`LLEN <prefix>:tq:ready`、`ZCARD <prefix>:tq:delayed` / `:processing` / `LLEN :dead` 观察积压与滞后，配合 `DeadTasks` 查死信原因。初版不提供 metrics 接口，队列深度与执行耗时由此类命令与 `slog` 日志覆盖（见 1 节可观测性边界） |
| `integration/`（独立测试包） | `zcquit.GetCtx()` 端到端退出接线、跨实例场景与真 Redis 守卫/共享脚手架（见 9.1） |

实现落地时还需同步：根 `README.md` 的模块总览表、`AGENTS.md` 中的模块清单/构建测试说明/关键行为不变量，以及按 9.1「文件命名映射」落地的全套测试文件。

**开工前冻结的 4 项结构决策**（按职责单一性 / 可测试性 / 可维护性审查补齐，均不改动 2 节公开 API、不新增公开 Option）：① `scripts.go` 作为 Lua 执行层与脚本契约的单一事实来源；② `lifecycle.go` 单一持有生命周期状态机，原 `worker.go` 按调度 / 执行编排 / 停机拆为 `scheduler.go`/`executor.go`/`shutdown.go`；③ 9.1「测试 seam 约定」（内部常量用包内 `var`、`clock`/脚本执行器/`logger` 可注入）与「故障注入隔离」；④ `docs_deviation_review_test.go` 列为必落地，配合 `errors.go` 的 `classify` 纯函数与 6.1 表驱动状态机不变量。10 节落地文件与 9.1 文件命名映射**一一对应**，任一新增源码文件必须同步补对应的 `*_test.go`，不得出现跨模块聚合文件。

## 11. 已定决策

1. **默认值**：并发 `10`、轮询 `1s`、租约 `30s`（最小 `MinLease` `300ms`）、停机 `10s`、默认最大尝试次数 `3`、重试退避 `5s ~ 5m`（×2）、死信上限 `1000`。其中退避基数取 `5s` 而非 `1s`：3 次尝试下总重试窗口约 15s，给偶发依赖抖动留出余地。
2. **任务模型与 API 形态**：任务结构体自封装内容、路由、编解码与处理逻辑；对外只暴露 `Task`（生产者：`Pattern`+`Encode`）与 `TaskHandler`（消费者：`Pattern`+`Decode`+`Handle`）两个接口，不提供 `TaskBase`/`TaskMeta` 基类；`q.Enqueue(task Task)` / `q.Handle(task TaskHandler)` + 阻塞式 `Run(ctx)`，不提供 `Start`/`Stop` 两段式生命周期，后台运行用 `go q.Run(ctx)`。
3. **序列化与反序列化归任务所有**：框架不做 JSON/格式处理；消费者先调用注册原型的 `Decode(payload)` 得到新实例，再在新实例上调用 `Handle(ctx, TaskInfo)`（receiver 即业务数据，避免类型断言与并发原型污染）；JSON 仅作为可选 helper（`EncodeJSON`/`DecodeJSON`）提供。
4. **不可恢复错误策略**：提供 `ErrPermanent` 哨兵与 `Permanent(err)` 包装；`Decode` 失败、`Handle` 返回 `Permanent(err)` 直接进死信不重试；普通 handler 错误按退避重试至上限；`WithMaxAttempts(1)` 可用于单任务失败即死信；**未注册 `Pattern` 不视为不可恢复**，按可重试错误走退避，以容忍滚动发布窗口（见 6.4）。
5. **运行期信息**：重试次数、路由名、任务 ID 等通过 `TaskInfo` 显式传入 `Handle`，不藏进 `ctx` 也不参与 payload 序列化；`Pattern` 的权威来源是队列信封（`TaskInfo.Pattern`），不依赖 receiver 保存 pattern 字段。
6. **停机超时返回值与收口**：`Run` 等待在途任务超过 `ShutdownTimeout` 时以 `ErrShutdownTimeout` 取消在途 handler ctx、停止其看门狗，经两段有界收尾（内部常量 `W = 1s` 等 handler 退出并允许发起确认，随后置「已停机」，`C = 5s` 等已发起确认完成）后返回 `ErrShutdownTimeout`；正常排空同样先置「已停机」并在窗口 C 内等已发起确认退出后返回 `nil`（上界 `ShutdownTimeout + C`），不得把「确认已发起」当成收口完成。**C 到点仍未退出的确认，取消其独立预算 ctx 并等其退出后才返回**（被取消的确认由租约到期回收兜底），保证不变量在 C 到点这一边界上同样成立。两种路径均保证 `Run` 返回时库自有后台 goroutine 全退出、此后不再发起后台 Redis 调用（调用方显式触发的同步 API 不受限），W 结束后迟到的 handler 跳过确认（见第 7 节第 4 点）。验收断言里 `ShutdownTimeout + 5s` 即 `ShutdownTimeout + C`、`ShutdownTimeout + 1s + 5s` 即 `ShutdownTimeout + W + C`，数值形式便于直接断言（见 9.2 场景 9 与 usage.md 接入要点）。
7. **死信重放**：`ReplayDead` 默认重置 `attempts=0`、保留原 `TaskID`，支持 `WithDelay` / `WithMaxAttempts` 覆盖（后者同步更新 `max_attempts`），选项在写 Redis 前校验，非法不误删死信。
8. **死信确认与限制**：不可恢复错误（`Decode` 失败 / `Permanent`）与重试耗尽（含未注册 `Pattern`）统一走 `fail` 脚本的 `permanent` 分支/次数判断，并校验 token 归属；**租约过期耗尽**（消费者失联被 `reclaim` 回收时 `attempts >= max_attempts`）由 `reclaim` 在同一脚本内先清空 token 再写 `failed_at` + `LPUSH dead`，不经 `fail`、也不做 token 归属校验（对应 1 节能力边界的「租约过期耗尽」）；`last_error` 由 Go 侧按 UTF-8 rune 边界截断到不超过 1024 字节后作为 ARGV 传入（Lua 只做 `HSET`，Redis Lua 5.1 无 UTF-8 库）；`DeadTasks(limit <= 0)` 返回 error。
9. **回收必须完整迁移索引与 token**：`reclaim` 与 `ack`/`fail` 一样在单个 Lua 脚本内先 `ZREM processing` + 清空 `token` 再写 `delayed`/`dead`，`reserve` 是唯一写 `token` 的路径；`reclaim` 不增加 `attempts`（Reserve 时已计过），回收原因文本由 Go 侧按 rune 边界截断后作为 ARGV 传入。缺这一步会因 `processing` 残留与旧 token 存活，造成同一 ID 反复回收/`ready` 出现多份、旧持有者 `renew` 误判仍持租约、迟到 `ack` 删除重试中的记录（见 6.2 脚本规格与 9.2 场景 5）。
10. **节拍批量与扫描上限**：内部常量 `batch = 100`（单次 EVAL 的批量/孤儿扫描上限与死信淘汰循环的单次淘汰上限）与 `maxBatchesPerTick = 10`（每节拍每类脚本的连续调用上限，即每类每节拍最多 1000 条），不新增公开 Option。上限到达即把余量留到下一节拍并继续执行其他阶段，兼顾积压推进速度与不独占 Redis（见 6.2 末尾与 9.2 场景 14）。
