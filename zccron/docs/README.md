# zccron

`zccron` 是**定时任务调度**模块：基于 `robfig/cron` 表达式，在多实例部署下保证「同一任务、同一表达式、同一周期只执行一次」。
每次触发先取任务级锁（`zclock` 租约锁，负责同一时刻单飞），再认领周期幂等标记（负责同一周期去重），
两道闸门缺一不可；失锁时以 `ErrLockLost` 取消任务 ctx，并把「本周期没跑成」与 Redis 故障收敛成可控的日志。

- 模块路径：`github.com/buexplain/zckg/zccron`
- 依赖：`github.com/robfig/cron/v3`（`v3.0.1`）、`github.com/redis/go-redis/v9`（`v9.24.1`，仅 `New` 的 Redis 后端使用）
- 内部依赖：`github.com/buexplain/zckg/zclock`（任务锁）；`NewLocal` 不依赖 Redis

## 能力边界

| 做 | 不做 |
|---|---|
| 多实例周期幂等：按绝对时间对齐的 cron 表达式，同一任务同一表达式同一周期最多执行一次 | exactly-once：持锁进程崩溃、TTL 过期或释放未确认后，接管者可能再次执行副作用，业务需自带幂等键 |
| 任务级单飞：同一任务名下的多条表达式、多个实例共用一把任务锁 | 公平排队：同时到点的表达式竞争同一把锁，通常只有一条抢到 |
| 动态增删：`Register` / `Unregister` 可在启动后生效，移除只阻止后续触发 | 补跑：重启或停机期间错过的周期不会补执行 |
| 生命周期可控：`StartScheduling` 一次性，`StopScheduling` / `Stop` 两段式停止 | 进程信号接管：库不注册信号处理，调用方自行接入 `zcquit` 等退出编排 |
| 双后端：`New` 用 Redis（跨进程），`NewLocal` 用进程内锁与标记（单进程） | `@every` 跨实例去重：触发点从注册时刻起算，`New` 在注册期拒绝，仅 `NewLocal` 可用 |
| 可观测性：跳过、故障、失锁日志按任务与成因收敛，避免每周期刷屏 | 持久化任务定义与集群选主 |

## 文档地图

| 文档 | 读者 | 内容 |
|---|---|---|
| [usage.md](usage.md) | 使用者 | 安装、快速上手、API 参考、两道闸门与语义、锁 TTL / 周期标记口径、生命周期、日志、正确用法与 FAQ |
| [maintainers.md](maintainers.md) | 维护者 | 代码地图、状态与并发模型、单次触发流程、周期与 TTL 推导、日志收敛状态机、测试布局与门控、变更清单与关键不变量 |

## 最小示例

```text
scheduler, err := zccron.New(redisClient, "myapp") // keyPrefix 派生任务锁与周期标记 key
if err != nil { /* 参数非法：返回 error，不返回调度器 */ }
_, err = scheduler.Register(zccron.Job{
    Name:       "daily-report",     // 同名任务共用一把任务级锁
    Expression: "0 30 9 * * *",     // 6 字段（秒起步）；5 字段与 @daily 等描述符同样支持
    Run: func(ctx context.Context) error {
        return runJob(ctx)          // 只有失锁/持锁超限才以 zccron.ErrLockLost 取消
    },
})
if err != nil { /* 表达式非法、重复 JobID、TTL 冲突等；失败时一条都不注册 */ }
if err := scheduler.StartScheduling(); err != nil { /* 只能启动一次 */ }

defer scheduler.Stop()              // 等待在跑任务退出，最多 stopTimeout（默认 10s）
defer scheduler.StopScheduling()    // 立即停止后续触发，不等待在跑任务
```

完整可运行示例见 [usage.md](usage.md)。

## 测试概览

- 包内单测（`go test ./zccron`）：本地后端用例不碰 Redis；少量用例使用真实 Redis，不可达时 `t.Skip`，可用 `ZCCRON_TEST_REDIS_ADDR` 覆盖（默认 `127.0.0.1:6379`）。
- 集成测试（`go test ./zccron/integration`）：默认连接 `127.0.0.1:6379`，`ZCCRON_TEST_REDIS_ADDR` 可覆盖；**Redis 不可达直接失败，不跳过**。
  集成测试用测试二进制自身作为 helper 子进程模拟多实例，并用本地 TCP 故障代理按命令类型注入挂起；完整方式见 [maintainers.md](maintainers.md#6-测试布局与门控)。
- 当前无 fuzz 目标。

```bash
docker run -d -p 6379:6379 --name zccron_test_redis redis:7-alpine
go test ./zccron -count=1          # 包内单测
go test ./zccron/... -count=1      # 含集成测试（需要 Redis 可达，耗时数分钟）
```

> 文档与实现必须保持一致：修改公开 API、默认值、闸门顺序、周期键/TTL 推导、生命周期或日志约定时，同步更新本目录（见 [maintainers.md](maintainers.md#9-变更清单)）。
