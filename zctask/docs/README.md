# zctask

`zctask` 是**异步任务队列**模块：生产者用 `Pattern` + `Encode` 投递任务，消费者实现 `TaskHandler`
（`Pattern` + `Decode` + `Handle`）并调用 `Run(ctx)` 消费。队列以固定 5 个 Redis key + 单 HASH 存储，
9 个 Lua 脚本原子完成状态迁移，投递语义为 **at-least-once**，handler 必须自带幂等。
可选通过 `WithMetrics` 注入零依赖的观测扩展点，输出任务事件、失败计数、耗时与队列深度仪表。

- 模块路径：`github.com/buexplain/zckg/zctask`
- 依赖：`github.com/redis/go-redis/v9`（`v9.24.1`）与 Go 1.27 标准库 `uuid`；与其他 `zckg` 模块无依赖关系，可与 `zcquit` 组合使用
- 运行环境：Redis 5.0+（推荐 7.x，脚本在 `TIME` 后继续写命令依赖 effects replication）

## 能力边界

| 做 | 不做 |
|---|---|
| 异步投递与消费：同一 `keyPrefix` 可被多个消费者实例（同进程或跨进程）共同消费 | exactly-once：进程崩溃、租约过期回收、确认回包丢失都会导致任务再次执行，业务副作用必须自带幂等键 |
| 延迟任务、指数退避重试与死信管理（列出、重放、删除） | 精确到点执行与优先级调度；延迟/重试只保证「不早于 `runAt`」，精度约一个轮询节拍 |
| 租约与看门狗续期，失租约以 `ErrLeaseLost` 取消 handler ctx | 非 Redis 存储后端、自动分片（Cluster / `redis.Ring` 需调用方自行保证 5 个固定 key 同槽/同节点） |
| 优雅停机：两阶段排空与 W/C 有界收尾，`Run` 返回后库自有后台 goroutine 全退出 | 进程信号接管（由调用方把取消后的 ctx 交给 `Run`）；任务去重/取消/结果回传、工作流编排、内置指标导出器与管理 UI（通过 `WithMetrics` 自行对接 Prometheus / OTel） |

## 文档地图

| 文档 | 读者 | 内容 |
|---|---|---|
| [usage.md](usage.md) | 使用者 | 能力边界、快速开始（生产者 + 消费者 + `zcquit`）、任务契约与 `TaskInfo`、API / Option 参考、错误语义与重试、死信管理、租约与并发、优雅停机接线、可观测性与 metrics、接入要点与常见问题 |
| [maintainers.md](maintainers.md) | 维护者 | 文件职责索引、Redis 数据模型（5 key + 9 字段）、状态机与 Lua 脚本契约、消费者运行模型与停机时序、日志分级、metrics 埋点与不变量、测试布局与门控、改动脚本契约检查清单、无 metrics 时的巡检命令 |

## 最小示例

```text
type SendEmail struct {
    Email   string `json:"email"`
    Subject string `json:"subject"`
}
func (r *SendEmail) Pattern() string               { return "send:email" }
func (r *SendEmail) Encode() ([]byte, error)        { return zctask.EncodeJSON(r) }
func (r *SendEmail) Decode(payload []byte) (zctask.TaskHandler, error) {
    return zctask.DecodeJSON[SendEmail](payload)
}
func (r *SendEmail) Handle(ctx context.Context, info zctask.TaskInfo) error {
    return sendEmail(ctx, r.Email, r.Subject) // 投递语义 at-least-once：必须自带业务幂等
}

q, err := zctask.New(redisClient, "myapp:orders", zctask.WithConcurrency(10))
if err != nil {
    return err
}
if err := q.Handle(&SendEmail{}); err != nil { // 必须在 Run 之前注册
    return err
}
if _, err := q.Enqueue(ctx, &SendEmail{Email: "a@example.com", Subject: "hello"},
    zctask.WithDelay(5*time.Second)); err != nil {
    return err
}
go func() { _ = q.Run(zcquit.GetCtx()) }() // 每个 *Queue 只能成功调用一次
```

完整可运行示例（含与 `zcquit` 的分级清理接线）见 [usage.md](usage.md)。

## 测试概览

- 包内单元 / Redis 集成用例与 `zctask/integration` 默认连接 `127.0.0.1:6379`，可用 `ZCTASK_TEST_REDIS_ADDR` 覆盖；TCP 不可达时 `t.Skip`，连通后的错误一律视为真实失败。
- `zctask/integration` 用本地 TCP 故障代理按命令名或 EVAL 脚本内容注入延迟 / 挂起；故障注入用例禁 `t.Parallel()` 且使用独立 `keyPrefix`，不对共用实例执行 `CLIENT PAUSE`。真实 Redis Cluster 用例通过 `ZCTASK_TEST_REDIS_CLUSTER_ADDR` 开启，未设置时跳过。
- 脚本契约静态校验在 `scripts_test.go`；`scripts_fuzz_test.go` 以 Redis 命令语义与状态机不变量为权威 oracle，普通 `go test` 只跑种子，`ZCTASK_ENGINE_FUZZ=1` 才开启 Redis 差分执行（详见 [maintainers.md](maintainers.md#测试布局与门控)）。
- metrics 契约与各埋点事件在各对应模块测试中断言（fake metrics 位于 `testhelpers_test.go`），深度采集 `queue_metrics_test.go` 除纯函数单测外含 Redis 门控集成用例。

```bash
docker run -d -p 6379:6379 --name zctask_test_redis redis:7-alpine
go test ./zctask/...
```

> 文档与实现必须保持一致：修改 `scripts.go`、9 个 `*Script.lua`、状态机与停机不变量或测试约定时，同步更新本目录（见 [maintainers.md](maintainers.md#改动脚本契约时的检查清单)）。
