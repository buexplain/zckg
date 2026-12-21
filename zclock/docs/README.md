# zclock

`zclock` 是**租约锁**模块：取锁时写入一个本周期唯一的 token，持锁期间由后台看门狗按 `TTL/3` 续期，
调用方通过 `Context` 派生的任务 ctx 感知「失去锁」。提供两种实现：`*RedisLock`（基于 Redis 的跨进程锁）与
`*LocalLock`（单机单进程内的进程内锁），二者共同实现 `Locker` 接口。

- 模块路径：`github.com/buexplain/zckg/zclock`
- 依赖：`github.com/redis/go-redis/v9`（`v9.24.1`），token 由 Go 1.27 标准库 `uuid` 的 `NewV7` 生成
- 与仓库其他模块无依赖关系，可单独使用

## 能力边界

| 做 | 不做 |
|---|---|
| 互斥：同一 key 同一时刻只有一个持有者（`RedisLock` 跨进程 / `LocalLock` 同进程） | 可重入：重复 `Acquire` 只刷新当前租约，不计数，一次 `Release` 即释放 |
| 续期：长任务超过 TTL 仍持有锁 | 公平性/排队：`RedisLock` 竞争失败后按随机间隔重试，`LocalLock` 等待条目通知唤醒；均不保证先来先得 |
| 失锁感知：无法再确认独占时以 `ErrLockLost` 取消任务 ctx | exactly-once：持锁进程崩溃后接管者会再次执行副作用，需业务侧幂等 |
| 安全：`RedisLock` 在 Redis 端、`LocalLock` 在进程注册表内先校验 token 再续期/删除 | 持久化/选主：不依赖持久化；`RedisLock` 的锁随 Redis 重启消失，`LocalLock` 仅限单进程 |

## 文档地图

| 文档 | 读者 | 内容 |
|---|---|---|
| [usage.md](usage.md) | 使用者 | 安装、快速上手、API 参考、语义（周期/重复取锁/五种失锁判定/释放重试）、正确用法与反模式、客户端配置、日志、FAQ |
| [maintainers.md](maintainers.md) | 维护者 | 代码地图、状态与并发模型、时序与预算、`eval` 掐表协议、Lua 脚本契约、测试布局与门控、fuzz 目标、覆盖率与变异自检、变更清单、关键不变量 |

## 最小示例

```text
lock := zclock.NewRedisLock(redisClient, "job:daily-report", 30*time.Second)
if !lock.Acquire(ctx, 5*time.Second) { // blocking 为含首次尝试的预算，0 表示只试一次
	return                                 // 竞争失败或 Redis 故障（故障会记错误日志）
}
releaseCtx, releaseCancel := context.WithTimeout(context.Background(), zclock.ReleaseTimeout)
defer releaseCancel()
defer lock.Release(releaseCtx)             // 独立 ctx 释放；失败返回 false 且保留 token 可重试

taskCtx, cancel := lock.Context(ctx)       // 失锁时以 zclock.ErrLockLost 取消，正常释放不取消
defer cancel()
if err := runJob(taskCtx); err != nil {
	if errors.Is(context.Cause(taskCtx), zclock.ErrLockLost) {
		// 已无法确认独占：必须尽快停止写入
	}
}
```

完整可运行示例见 [usage.md](usage.md)。

## 测试概览

- 集成测试默认连接 `127.0.0.1:6379`，可用 `REDIS_LOCK_TEST_ADDR` 覆盖；TCP 不可达时 `t.Skip`，建连后的失败一律视为真实错误。
- `TestBusinessRedisEvictionAndRestart/restart` 额外依赖本地 docker 与本地已有的 Redis 镜像（`REDIS_LOCK_RESTART_IMAGE` 指定，未设置时依次探测 `redis:latest`、`redis:7-alpine`，不自动拉取），缺失时 `Skip`。
- `CLIENT PAUSE` 用例要求独占的测试 Redis 实例。
- fuzz 目标见 [maintainers.md](maintainers.md#7-fuzz-目标)；普通 `go test` 运行纯函数目标的种子与 `testdata/fuzz` 已存语料，`FuzzLockScriptsAgainstModel` 需设置 `ZCLOCK_ENGINE_FUZZ=1` 才运行（其种子同样受该门控）。

```bash
docker run -d -p 6379:6379 --name zclock_test_redis redis:7-alpine
go test ./zclock/...
```

> 文档与实现必须保持一致：修改 `redisLock.go`、`localLock.go`、`locker.go`、三个 Lua 脚本或测试约定时，同步更新本目录（见 [maintainers.md](maintainers.md#9-变更清单)）。
