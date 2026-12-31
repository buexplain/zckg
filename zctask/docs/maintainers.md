# zctask 维护者文档

面向修改 `zctask` 实现的维护者。使用者文档见 [usage.md](usage.md)。

## 文件职责索引

按职责拆分，与 `doc.go` 包注释保持一致：

```text
queue.go      Queue 类型、New 与 Run 装配（只转发到各子系统）、故障日志收敛与 metrics 转发
lifecycle.go  生命周期状态机唯一 owner（new → running → stopped、注册期锁、确认准入与预算 ctx 原子登记）
task.go       Task/TaskHandler/TaskInfo、Permanent、EncodeJSON/DecodeJSON
config.go     Option/EnqueueOption、默认值与校验、时长→毫秒换算
keys.go       5 个固定 key、9 个固定字段后缀、<id>:<field> 拼接
scripts.go    9 个 Lua 的 go:embed 与 typed wrapper（脚本契约单一事实来源）
metrics.go    Metrics 扩展点契约、Event 与事件/label 常量、record 转发（默认零成本）
queue_metrics.go 按轮询节拍采集队列深度与滞后仪表
enqueue.go    Enqueue、任务 ID 生成、payload 软上限校验
handler.go    Handle 注册表与原型查表
scheduler.go  轮询循环、节拍、batch/maxBatchesPerTick 上限、clock seam
executor.go   单任务执行编排、并发槽位、Decode+Handle 整段 recover
shutdown.go   阶段 ① 排空、阶段 ② 强制取消与 W/C 收口
lease.go      看门狗续期、safeUntil、失租约判定、leaseSet
finalize.go   ack/fail 确认路径，使用 lifecycle 原子登记的独立 5s 预算 ctx
textutil.go   last_error 的 UTF-8 rune 边界截断纯函数
dead.go       DeadTask 类型、DeadTasks/ReplayDead/DeleteDead
errors.go     导出错误、MinLease、classify(stage, err) 分类纯函数、failureStage.String
*Script.lua   9 个独立脚本，按脚本名拼 Script.lua
```

包内测试按被测源码一一对应命名（`queue_test.go`、`lifecycle_test.go`、`scripts_test.go`、`metrics_test.go`、`queue_metrics_test.go` 等），`testhelpers_test.go` 放 Redis 门控与 seam 替身（含 `fakeMetrics`），`scripts_fuzz_test.go` 放 Lua 差分 fuzz 与进程内参考状态机，`docs_examples_compile_test.go` 校验 `usage.md` 示例编译；`integration/` 是独立测试包。

## Redis 数据模型

所有 key 由 `<keyPrefix>:tq:<槽位>` 派生，每个队列固定 5 个 key，且顺序即所有 Lua 脚本的 `KEYS` 顺序：

| Key | 类型 | 内容 |
|---|---|---|
| `<prefix>:tq:ready` | LIST | 待执行任务 ID；入队/晋级/重放均 `RPUSH` 入尾，取任务 `LPOP` 出队头（FIFO） |
| `<prefix>:tq:delayed` | ZSET | 延迟/重试任务 ID，score = 到期时刻（Unix 毫秒，Redis 服务端时间） |
| `<prefix>:tq:processing` | ZSET | 已租用任务 ID，score = 租约到期时刻（Unix 毫秒） |
| `<prefix>:tq:dead` | LIST | 死信任务 ID；新失败 `LPUSH` 入头，超上限时有界循环 `RPOP` 淘汰最旧并逐一 `HDEL` 其任务记录 |
| `<prefix>:tq:tasks` | HASH | 任务记录，field 为 `<taskID>:<字段名>` |

`<prefix>:tq:tasks` 的字段后缀集合固定为 9 项，与 `keys.go` 的 `taskFieldSuffixes` 及 Lua 脚本的 `FIELDS` 同序一致：

| 字段后缀 | 说明 |
|---|---|
| `type` | 任务路由名，来自 `task.Pattern()`，语义等同 API 的 `Pattern` |
| `payload` | `task.Encode()` 得到的原始字节，Lua 只读写不解析 |
| `attempts` | 已尝试次数；每次 `reserve` 原子 +1，`reclaim` 不增加 |
| `max_attempts` | 最大尝试次数，入队时固化；`replayDead` 可覆盖 |
| `created_at` | 入队时刻（Unix 毫秒）→ `TaskInfo.EnqueuedAt` / `DeadTask.CreatedAt` |
| `run_at` | 最近一次计划执行时刻（Unix 毫秒）→ `TaskInfo.RunAt` |
| `token` | 当前租约 token（UUID v7）；仅 `reserve` 写入，`ack`/`fail`/`reclaim`/`replayDead` 清空 |
| `last_error` | 最近失败原因，Go 侧按 UTF-8 rune 边界截断到 ≤1024 字节后传入，Lua 只 `HSET` |
| `failed_at` | 进入死信的时刻；重试/重放时清空 → `DeadTask.FailedAt` |

所有 `HDEL` 都按这 9 个后缀拼 `<id>:<field>` 一次传入，**禁止 `HKEYS`/`HSCAN` 全表过滤**（活跃任务上万时全表扫描会抵消固定字段与 `batch` 上限的意图）。脚本只操作固定 5 个 key，不动态构造 key；但「固定 key」不等于天然同槽，Cluster 部署必须由调用方在 `keyPrefix` 中带 hash tag（如 `"{myapp}:orders"`），`New` 不校验也不自动补 tag。

**时间口径**：所有到期时刻都在 Lua 内由脚本开头 `redis.call("TIME")` 取一次 `now` 并全脚本复用；Go 侧时间值只传时长（`delayMs`/`leaseMs`/`baseMs`/`capMs`），不传绝对时间戳。`delayMs` 向上取整（保证不早于 `runAt`），`leaseMs`/`baseMs`/`capMs` 截断到毫秒。Redis 5.0+ 的 effects replication 是「`TIME` 后继续写命令」的前置条件。看门狗的 `safeUntil` 基于本机单调时钟做保守估计，不拿本机墙钟与 Redis 时间相减；权威失租约信号是 `renew` 返回 0。

## 状态机与 Lua 脚本契约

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

**离开 `processing` 的三条路径**（`ack`/`fail`/`reclaim`）都必须在同一脚本内 `ZREM processing` + 清空 `token` 后再写目标索引；`reserve` 是唯一写 `token` 的路径。`replayDead` 从 `dead` 重入队只重置残留字段，起点不是 processing。`reserve` 另以 `ZSCORE processing`/`ZSCORE delayed` 防御索引重复副本，不覆盖已存在租约的 token。

`scripts.go` 的 9 个 typed wrapper 是脚本契约的单一事实来源，调用方只调 wrapper，不重复拼 `KEYS`/`ARGV` 或解释返回值：

| 脚本 | ARGV（除 5 个固定 KEYS） | 返回值 |
|---|---|---|
| `enqueue` | `id`、`type`、`payload`、`delayMs`、`maxAttempts` | 无（nil，`redis.Nil` 视为成功） |
| `promote` | 无 | 本次晋级条数 `0 ~ batch` |
| `reserve` | `token`、`leaseMs` | 命中时 7 项数组 `id/type/payload/attempts/max_attempts/created_at/run_at`，空数组或 `redis.Nil` 表示未取到；其余 Redis 错误原样返回，不得当作空队列静默吞掉 |
| `renew` | `id`、`token`、`leaseMs` | `1` 续期成功 / `0` 不匹配 |
| `ack` | `id`、`token` | `1` 确认生效 / `0` 校验未通过 |
| `fail` | `id`、`token`、`permanent`、`lastError`、`baseMs`、`capMs`、`deadMaxLen` | `1` 确认生效 / `0` 校验未通过 |
| `reclaim` | `baseMs`、`capMs`、`deadMaxLen`、`reclaimReason` | 本次扫描（含孤儿清理）条数 `0 ~ batch` |
| `replayDead` | `id`、`delayMs`、`maxAttempts`（可选） | `1` 命中 / `0` 未命中 |
| `deleteDead` | `id` | `1` 命中 / `0` 未命中 |

**批量与扫描上限**（内部常量，不可通过 Option 调整）：`batch = 100` 同时是 `promote`/`reclaim` 单次 EVAL 条数上限、`reserve` 单次孤儿扫描上限与死信淘汰循环的单次淘汰上限；`maxBatchesPerTick = 10` 是每节拍每类脚本的连续调用上限（每类每节拍最多 1000 条）。Go 侧 `var batch` 只用于停止条件与 `DeadTasks` 的 pipeline 分批，测试替身修改它时必须与 Lua 常量保持一致。

**死信淘汰统一规则**：`fail` 与 `reclaim` 进死信时在同一 EVAL 内 `LPUSH dead` 后按 `deadMaxLen` 有界循环 `RPOP`，每弹出一个最旧 ID 就 `HDEL` 该 ID 的全部字段，直到 `LLEN dead <= deadMaxLen` 或本次淘汰达到 `batch`；`deadMaxLen = 0` 表示不限。用有界循环而非 `LTRIM`，避免单次 EVAL 淘汰过多条目独占 Redis。

**退避与错误文本**：`fail`/`reclaim` 按 `min(baseMs × 2^(attempts-1), capMs)` 计算退避并饱和截断；`last_error` 与 `reclaimReason` 统一由 Go 侧 `textutil.go` 按 UTF-8 rune 边界截断到 ≤1024 字节（Lua 5.1 无 UTF-8 库），Lua 只 `HSET`。`errors.go` 的纯函数 `classify(stage, err) -> (permanent, level, text)` 是唯一错误裁决点：`Decode` 阶段任一 error（含 `(nil, nil)`）一律 `permanent=1`；`Handle` 阶段当且仅当 `errors.Is(err, ErrPermanent)`；panic 按可重试错误处理，未注册 `Pattern` 以 `permanent=0` 走退避重试。

## 消费者运行模型与停机时序

`queue.go` 只做装配，状态 `new → running → stopped` 与确认准入由 `lifecycle.go` 单一持有：

1. **轮询**（`scheduler.go`，单 goroutine）：每轮先检查节拍，到期依次执行 `promote`、`reclaim`（各受 `maxBatchesPerTick` 上限），随后只要有空闲并发槽位就连续 `reserve`；节拍检查不因 `ready` 非空而跳过。
2. **执行**（`executor.go` + `lease.go`）：在调度 goroutine 内先创建 `taskCtx` 与 watchdog 并**同步登记到 `leaseSet`**，再启动 handler goroutine（保证停机超时 `cancelAll` / `wait` 不漏取消已启动但未调度的 handler，也不与 `WaitGroup.Add` 并发）。槽位在 handler 返回后即释放，确认 goroutine 不占槽位。handler 返回后先置「任务已结束」并 `wd.stop()` 屏蔽 `renew` 返回 0 的竞态，再通过 `lifecycle.tryBeginConfirm()` 原子完成「确认准入 + 计数 + 独立 5s 预算 ctx 登记」，由 `finalize.go` 发起 `ack`/`fail` 并注销登记。
3. **看门狗**（`lease.go`）：续期间隔 `Lease/3`，单次续期预算 `renewTimeoutFor(Lease) = min(5s, Lease/6)`，`leaseBudget = Lease.Truncate(ms) - renewTimeoutFor(Lease)`，`safeUntil = 上次续期发令时刻 + leaseBudget`（首次以 `reserve` 发令时刻为起点）；失租约条件为 `renew` 返回 0（任务已结束时静默退出）、连续 2 次 Redis 命令失败、或到达 `safeUntil`。失租约以 `ErrLeaseLost` 取消 handler ctx；不设最长运行时长。
4. **停机**（`shutdown.go`）：ctx 取消后 `schedDone` 先退出；阶段 ① 排空至 `ShutdownTimeout`，正常排空后置「已停机」并在窗口 `C = 5s` 内等已发起确认退出，返回 `nil`（上界 `ShutdownTimeout + C`）。阶段 ② 超时则以 `ErrShutdownTimeout` 取消在途 handler ctx 并停看门狗，窗口 `W = 1s` 等 handler 退出（W 内允许发起确认），W 到点置「已停机」，窗口 `C = 5s` 等已发起确认退出（C 到点统一取消其预算 ctx 并等 goroutine 退出），返回 `ErrShutdownTimeout`（总上界 `ShutdownTimeout + W + C`）。W 结束后迟到 handler 跳过确认并记 WARN。

**核心不变量**：`Run` 返回 ⇒ 库自有后台 goroutine（轮询、看门狗、确认）全部退出，此后不再发起后台 Redis 调用（调用方显式触发的同步 API 不受此约束）；未确认任务留在 `processing`，由租约到期回收兜底，停机时不会主动放回 `ready`。

## 日志分级

统一使用 `slog.Default()`（包内可注入 `*slog.Logger` seam，测试不用全局 `slog.SetDefault`），携带 `"zckg", "zctask"` 属性，任务相关日志附 `task_id`、`pattern`、`attempt`：

| 级别 | 场景 |
|---|---|
| ERROR | 任务进入死信（重试耗尽 / Decode 失败 / Permanent / 未注册 Pattern 耗尽）、执行 panic、失租约判定、停机等待超时、确认命令失败。**租约过期耗尽进死信由 `reclaim` 在 Lua 内完成，脚本只回传扫描条数，Go 侧无法逐条判定，该路径不逐条记 ERROR**，由 `DeadTasks` 巡检发现 |
| WARN | handler 错误但将重试、未注册 Pattern 退避重试、单次续期失败、旧持有者迟到确认被拒、停机超时后迟到 handler 跳过确认 |
| INFO | Redis 轮询故障恢复（收敛后的恢复日志） |

Redis 故障按阶段收敛（同阶段首次 ERROR，持续故障不刷屏，恢复后一条 INFO），不退出 `Run`。metrics 与日志分工：日志用于单任务排错细节，metrics 用于规模、比率与告警；故障事件 `EventStorageFailure` 在收敛判断之前逐次发出，不受日志收敛影响。

## metrics 埋点与不变量

`metrics.go` 的 `Metrics` 是公开扩展点接口（非测试 seam）：由 `WithMetrics` 注入，默认 nil 时 `q.record` 直接返回，热路径零堆分配。事件名、label 键与取值的完整契约见 `usage.md`「可观测性与 metrics」，后续版本只增不改。

1. **锁外与非阻塞**：`Metrics.Record` 是用户回调，所有埋点位于 `e.mu`、`l.confirm.mu`、`l.regMu` 之外；`reportRedis` 先发 `EventStorageFailure` 再加 `q.failures.mu`，避免把回调带进锁内。`Record` 不得阻塞，否则会拖长停机窗口 C 与确认预算 ctx。
2. **故障计数与日志收敛分离**：`reportRedis` 对同一阶段只记第一条 ERROR，但 `EventStorageFailure` 每次失败都计数；`queue_test.go` 的 `TestReportRedisConvergenceWithMetrics` 锁死该分离。
3. **耗时口径**：`EventTaskFinished.Duration` 由 `executor.go` 在 `runTask` 前后用可注入 `clockFace` 测得，与 `finalize` 的确认结果合并发出；`LabelStage` 取 `failureStage.String()`，`deadLetter` 判定与日志级别共用 `finalize.go` 的同一布尔值。
4. **深度采集**：`queue_metrics.go` 的 `collectDepth` 仅在注入 Metrics 且轮询节拍到期时由 `scheduler.go` 调用，随 `schedDone` 退出，不破坏「Run 返回后无后台 Redis 调用」不变量。`now` 统一取 Redis `TIME`，与 delayed/processing 的 score 同源；单项命令失败按 `metrics:<stage>` 收敛日志并跳过该仪表，成功则清除该阶段收敛状态。
5. **收敛状态必须可恢复**：`reportRedis` 靠 `q.failures.active[stage]` 收敛，因此每个上报阶段**必须在成功路径也调 `reportRedis(stage, nil)`**——只在失败路径上报会让标记永久驻留，该阶段后续故障不再记 ERROR、恢复 INFO 永不触发。`deadTasks` 按整操作粒度收敛（任一命令失败即上报并返回，整操作成功才清除），避免「LRange 成功、pipeline 失败」交替输出 INFO/ERROR 破坏收敛；`reserve` 是单条 EVAL，按单次命令粒度收敛，`empty` 与 `hit` 两个成功分支都必须清除标记。`dead_test.go` 的 `TestDeadTasksStageRecovery`、`queue_metrics_test.go` 的 `TestDepthSampleStageRecovery` 与 `scheduler_test.go` 的 `TestReserveStageRecovery` 锁死该语义。`renew` 由看门狗逐轮上报、成功即清除，但看门狗退出（失租约或任务结束）后该阶段可能再无流量：退出时若最近一次上报为失败，必须经 `clearRedisStage` 静默清除标记（不记恢复 INFO，故障并未恢复而是不再有该阶段的调用），否则队列空闲后标记滞留、后续任务的首次续期失败被静默；`lease_test.go` 的 `TestWatchdogExitClearsRenewStage` 锁死该语义。
6. **高基数与多实例**：`task_id`、`last_error` 不进 label；同一 `keyPrefix` 多实例采集的是同一全局 key 的 gauge，告警按队列聚合而非按实例累加。

## 测试布局与门控

| 层次 | 位置与门控 |
|---|---|
| 包内单元 / Redis 集成 | `zctask/*_test.go`，按被测源码一一对应；共享门控与 seam 替身在 `testhelpers_test.go`。默认 `127.0.0.1:6379`，`ZCTASK_TEST_REDIS_ADDR` 可覆盖；TCP 不可达 `t.Skip`，连通后的错误一律视为真实失败 |
| metrics 契约与埋点 | `metrics_test.go` 校验 Option 装配、Event 字段与阶段名；`queue_metrics_test.go` 校验深度采集（含 Redis 门控集成）；各埋点所在模块的既有 `*_test.go` 补事件断言，`fakeMetrics` 放 `testhelpers_test.go` |
| 文档编译校验 | `docs_examples_compile_test.go`：`usage.md` 的 `go` 块必须是完整可编译程序；`maintainers.md` 只使用 `text`/`shell` 片段块 |
| 脚本契约静态校验与 fuzz | `scripts_test.go` 的 `scriptContracts` 是上表 ARGV/返回值契约的可执行副本，并用 AST 校验 `scripts.go` wrapper 入参与 embed 文件；`scripts_fuzz_test.go` 以 Redis 命令语义与状态机不变量为权威 oracle，`ZCTASK_ENGINE_FUZZ=1` 开启 Redis 差分执行，普通 `go test` 只跑种子 |
| 端到端与故障注入 | 独立包 `zctask/integration/`：`harness_test.go` 真 Redis 守卫与命令计数，`faultproxy_test.go` 本地 TCP 故障代理按命令名或 EVAL 脚本内容注入延迟/挂起，其余按主题拆分（`zcquit` 引用属测试依赖）。故障注入用例禁 `t.Parallel()`、使用独立 `keyPrefix`，不对共用实例执行全局 `CLIENT PAUSE` |

端到端套件覆盖立即/延迟任务、退避重试、死信重放、错误分类、未注册 Pattern 滚动发布、租约回收、并发上限、前缀隔离、跨进程消费、正常/超时停机及 ack/fail 确认超时。真实 Redis Cluster 用例通过 `ZCTASK_TEST_REDIS_CLUSTER_ADDR`（逗号分隔节点地址）开启，未设置时跳过；`TestRedisServerVersionSupported` 校验并记录服务端版本，Redis 5.x/7.x 兼容矩阵需分别在对应版本环境运行。

```shell
# 包内单测、Redis 门控集成、文档编译校验与脚本契约校验
go test -count=1 ./zctask/...

# 竞态检查（含真实 Redis 端到端套件）
go test -race -count=1 ./zctask/...

# Lua 差分 fuzz 的 Redis 差分执行（默认只跑种子）
ZCTASK_ENGINE_FUZZ=1 go test ./zctask -run '^$' -fuzz '^FuzzScriptInvariants$' -fuzztime 30s

# 起测试用 Redis（服务端需 5.0+，推荐 7.x）
docker run -d -p 6379:6379 --name zclock_test_redis redis:7-alpine
```

## 改动脚本契约时的检查清单

1. `scripts.go` 的 wrapper 签名 ↔ 本文「返回值契约」「ARGV 契约」表 ↔ 各 `*Script.lua` 的注释与命令参数，三者必须同时改。
2. `scripts_test.go` 的 `scriptContracts` 是上述两表的可执行副本，`TestScriptSourcesMatchContract`、`TestScriptFieldsMatchLua`、`TestScriptWrappersMatchContract` 会校验 embed 文件、Lua 命令结构与 wrapper 入参；漏改会直接失败。
3. `keys.go` 的 `taskFieldSuffixes` 与 Lua 脚本内的 `FIELDS` 必须一致（9 项、同顺序）；`HDEL` 只按固定后缀拼 `<id>:<field>` 一次传入，禁止 `HKEYS`/`HSCAN`。
4. Lua 中 `HEXISTS` 返回整数 `0/1`，而 `0` 在 Lua 中为真值：判断字段缺失必须显式写 `== 0`，不得写 `not redis.call("HEXISTS", ...)`。
5. 需要 `now` 的脚本只在开头 `redis.call("TIME")` 取一次并全脚本复用；Go 侧时间值只传时长，不传绝对时间戳。
6. 修改公开 API、默认值、错误分类、停机窗口或新增源码文件时，同步更新 `usage.md`、`doc.go`、对应测试文件与根 `README.md`。
7. 新增或修改存储阶段、错误分类阶段、埋点事件时，同步更新 `metrics.go` 的事件/label 常量、`usage.md`「可观测性与 metrics」事件表、本文「metrics 埋点与不变量」及对应测试断言（四者一致性）。

## 无 metrics 时的巡检命令

未注入 `WithMetrics` 时，队列深度与滞后可用下列命令临时观察，`keyPrefix` 需替换为实际前缀；生产监控与告警应改用 metrics 事件：

```shell
LLEN <prefix>:tq:ready               # 待执行积压
ZCARD <prefix>:tq:delayed            # 延迟/重试待晋级条数
ZRANGEBYSCORE <prefix>:tq:delayed -inf +inf LIMIT 0 10 WITHSCORES  # 最近到期时刻
ZCARD <prefix>:tq:processing         # 在途租约条数
ZRANGEBYSCORE <prefix>:tq:processing -inf <now-ms> LIMIT 0 10      # 已过期未回收
LLEN <prefix>:tq:dead                # 死信条数
HLEN <prefix>:tq:tasks               # 任务记录字段总量（约 9 项/任务）
```

死信原因用 `DeadTasks(ctx, limit)` 读取 `LastError`；重放/删除用 `ReplayDead`/`DeleteDead`。把 `deadMaxLen` 调小且现存列表远超新上限时，先 `LTRIM <prefix>:tq:dead 0 <newMax-1>` 并清理被裁 ID 的任务记录，或接受其在后续失败中逐步收敛（单次 EVAL 最多淘汰 `batch` 条）。
