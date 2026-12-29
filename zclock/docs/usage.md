# zclock 使用指南

面向使用者：如何正确地取锁、续期、感知失锁与释放，以及哪些用法会破坏保证。
模块提供两种 `Locker` 实现：`*RedisLock`（基于 Redis 的跨进程分布式锁）与 `*LocalLock`（单机单进程内的进程内锁）。

## 1. 安装与依赖

```bash
go get github.com/buexplain/zckg
```

- `RedisLock` 的客户端类型为 go-redis v9 的 `redis.UniversalClient`（如 `*redis.Client`、`*redis.ClusterClient`，Sentinel 模式可用 `NewFailoverClient` 返回的 `*redis.Client`）；`LocalLock` 不依赖 Redis。
- Go 版本要求 1.27.0+（token 使用标准库 `uuid` 的 `NewV7`）。

## 2. 快速上手

```go
package main

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/buexplain/zckg/zclock"
	"github.com/redis/go-redis/v9"
)

func main() {
	client := redis.NewClient(&redis.Options{
		Addr:                  "127.0.0.1:6379",
		ContextTimeoutEnabled: true, // 建议开启；即使不开启，库自身也会掐表
	})
	defer client.Close()

	ctx := context.Background()
	lock := zclock.NewRedisLock(client, "job:daily-report", 30*time.Second)

	if !lock.Acquire(ctx, 5*time.Second) {
		slog.Default().Warn("未取得锁，跳过本次任务")
		return
	}

	// 释放用独立 ctx：父 ctx 可能已取消，已取消的 ctx 不会发出删除命令
	releaseCtx, releaseCancel := context.WithTimeout(context.Background(), zclock.ReleaseTimeout)
	defer releaseCancel()
	defer lock.Release(releaseCtx)

	taskCtx, cancel := lock.Context(ctx)
	defer cancel()

	if err := runJob(taskCtx); err != nil {
		if errors.Is(context.Cause(taskCtx), zclock.ErrLockLost) {
			slog.Default().Error("已失去锁，停止写入")
			return
		}
		slog.Default().Error("任务失败", "error", err)
	}
}

func runJob(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
			slog.Default().Info("执行中")
		}
	}
}
```

## 3. API 参考

### `type Locker interface`

锁的完整公开契约，由 `*RedisLock`（跨进程）与 `*LocalLock`（单机单进程）实现（编译期断言保证）。
两者的核心方法语义一致；实现差异如下：`LocalLock` 不产生 Redis 故障、`PTTL` 不产生“key 无过期时间”
错误且为纳秒精度（`RedisLock` 为毫秒精度）、`Release` 等待看门狗退出无超时上限、阻塞取锁在租约释放
或自然过期时由通知唤醒而非 130~169ms 随机间隔轮询、失锁判定为三种而非五种。除这些差异外，
方法签名与语义同下列方法一致：

```text
Acquire(ctx context.Context, blocking time.Duration) bool
AcquireWithError(ctx context.Context, blocking time.Duration) (bool, error)
Context(parent context.Context) (context.Context, context.CancelFunc)
PTTL(ctx context.Context) (time.Duration, error)
Release(ctx context.Context) bool
```

调用方依赖 `Locker` 可在测试中替换为替身，或切换锁实现；并发约定（取锁与释放不得并发调用等）同样适用。

### `func NewRedisLock(redis redis.UniversalClient, key string, ttl time.Duration) *RedisLock`

构造一份租约，**可并发调用**。竞争同一 key 的各方应各自 `NewRedisLock`，可以共享同一个并发安全的 Redis 客户端。

以下情况直接 `panic`（静默兜底只会把问题推迟成更难查的双跑）：

| 条件 | panic 原因 |
|---|---|
| `redis == nil`（含 typed nil，如 `var c *redis.Client`） | `zclock.NewRedisLock: redis client must not be nil` |
| `key == ""` | `zclock.NewRedisLock: key must not be empty` |
| `ttl < MinTTL` | `zclock.NewRedisLock: ttl %v is less than MinTTL %v` |

### `func (rl *RedisLock) Acquire(ctx context.Context, blocking time.Duration) bool`

`AcquireWithError` 的 bool 包装：Redis 故障会记一条错误日志后吞掉，调用方只看到 `false`。
需要区分「竞争失败」与「Redis 故障」时用 `AcquireWithError`。

### `func (rl *RedisLock) AcquireWithError(ctx context.Context, blocking time.Duration) (bool, error)`

- `blocking` 是**含首次尝试**的预算，`0` 表示只试一次。
- 竞争失败或调用方 ctx 取消返回 `(false, nil)`；Redis 故障返回 `error`。
- 竞争失败后按 130~169ms 的随机间隔重试直到预算耗尽（打散同时等待的各方）。
- 已取消的 ctx 不会向 Redis 发出任何命令。
- **不应与同实例的取锁或释放并发调用**。

### `func (rl *RedisLock) Context(parent context.Context) (context.Context, context.CancelFunc)`

返回随锁失效而取消的任务 ctx：

- 失锁时以 `zclock.ErrLockLost` 作为取消原因（`context.Cause` 可取）。
- **正常释放不会取消**任务 ctx，`Release` 只停止续期并按 token 删除。
- 未持锁时原样返回 `parent` 并记一条 WARN 日志，返回的 ctx 不具备「失去锁即取消」的能力。
- 可并发调用（包括与取锁或释放交错），但只读取当时的租约；应在取锁成功后、释放前调用。
- 调用方仍需调用返回的 `cancel`。

### `func (rl *RedisLock) PTTL(ctx context.Context) (time.Duration, error)`

直接查询 Redis 中锁 key 的剩余有效期（毫秒精度），不校验 token 归属与本地持锁状态：
锁失锁后若 key 已被他人持有，返回的是他人租约的剩余时间。

- 正常：返回剩余有效期（`>= 0`）。
- key 不存在（已过期、已释放或从未取锁成功）：返回 `(0, nil)`。
- key 存在但没有过期时间（违反租约约定）：返回 `error`，不把 Redis 的 `-1` 哨兵当剩余有效期。
- Redis 故障或 ctx 取消：返回 `error`；已取消的 ctx 不向 Redis 发出命令。

### `func (rl *RedisLock) Release(ctx context.Context) bool`

- 未持锁（无 token）时幂等返回 `true`，且不发送删除命令。
- 先置「释放已开始」再停看门狗：此后看门狗即使判定失锁也不会中止任务。
- 等待看门狗退出有上限（6s），超时只记日志并继续删除。
- 按 token 删除，**不会误删他人的锁**；删除未获确认时返回 `false` 并保留 token，换一个新的 ctx 可重试。
- 已取消的 ctx 不会发出删除命令。
- 可与同实例的 `Release` 并发（内部串行），但不得与取锁并发。

### 单机单进程实现：`func NewLocalLock(key string, ttl time.Duration) *LocalLock`

构造一份进程内租约，实现同一套 `Locker` 契约，不依赖 Redis：

- 竞争同一 key 的各方共享包内进程注册表，因此同一进程内的多个实例互斥；**不跨进程**，不同进程各自持有同名 `LocalLock` 互不阻塞。
- 周期、重复取锁刷新、`ErrLockLost`、`Context` 派生与 `maxHold`（默认 24h）语义与 `RedisLock` 一致；看门狗按 `TTL/3` 在进程内续期。
- 注册表按 key 分片，不同 key 互不阻塞；阻塞取锁在持有者释放或租约自然过期时通过通知立即唤醒重试。
- 租约到期后由清理定时器自动移除注册表条目，不会因忘记释放或失锁而残留。
- `PTTL` 返回注册表中该 key 的剩余租约时间；key 不存在或已过期返回 `(0, nil)`，已取消的 ctx 直接返回 ctx 错误。
- `Release` 已取消的 ctx 同样返回 `false` 并保留 token，换新的 ctx 可重试。
- `Release` 等待看门狗退出没有超时上限：看门狗退出只包含进程内操作，失锁日志在发出退出信号之后写入，即使 slog handler 阻塞也不会拖住 `Release`。
- `key == ""` 时 panic `zclock.NewLocalLock: key must not be empty`；`ttl < MinTTL` 时 panic `zclock.NewLocalLock: ttl %v is less than MinTTL %v`。

### 导出常量与错误

| 名称 | 值 | 含义 |
|---|---|---|
| `MinTTL` | `300ms` | 允许的最小 TTL：保证每 `TTL/3` 续期的间隔至少 100ms。生产用途应取秒级 |
| `ReleaseTimeout` | `11s` | 覆盖「等看门狗退出（≤6s）+ 发送删除命令（≤5s）」两段预算，用作 `Release` 的 ctx 预算 |
| `ErrLockLost` | `errors.New("zclock: 已失去锁")` | 任务 ctx 的失锁取消原因，用 `errors.Is(context.Cause(ctx), zclock.ErrLockLost)` 判断 |

`LocalLock` 的失锁判定有三种：持锁超过最长时限；看门狗续期时发现注册表中的租约已过期或已被他人持有；
重复取锁刷新现有租约时发现租约已过期或已被他人持有（对应 `RedisLock` 五种判定中的前两种与第五种，
不含网络抖动带来的连续续期失败与租约安全截止时间）。

## 4. 语义

### 4.1 周期与 token

一次成功取锁称为一个**周期**，锁值是该周期唯一的 token（uuid v7）。
续期与删除都先校验 token 再动手：`RedisLock` 在 Redis 端由 Lua 脚本校验，`LocalLock` 在进程注册表内校验；所以租约过期后被他人拿走的锁，不会被旧持有者误续或误删。

重复取锁沿用当前周期的那组通道；失锁或释放后重新取锁才换新的一组。

### 4.2 重复取锁

按调用开始时的状态划分：

- **仍持有未失锁租约**：本次调用只续现有租约，不增加持有计数、不新建看门狗、不更换 token。
  - 续约发现锁已不属于本实例：立即判定失锁并返回 `(false, nil)`，即使预算未用完也不重试、不转成新周期。
  - 续约遇到其它错误：在预算内按重试间隔重试；重试期间当前周期失锁或被释放，同样直接返回 `(false, nil)`。
- **未持锁或当前周期已判定失锁**：按新的取锁处理（新 token、新周期），预算内对竞争失败或 Redis 故障照常重试。
  已断开的租约本身不会被恢复，要重新取锁必须发起新的调用。

### 4.3 五种失锁判定

持锁期间一旦无法再确认独占，就关闭本周期的 lost 通道，任务 ctx 以 `ErrLockLost` 取消，任务必须尽快停止写入：

1. 续期发现锁已不属于本实例（键不存在、已过期或已被他人持有）；
2. 重复取锁刷新现有租约时发现锁已不属于本实例；
3. 连续 2 次续期失败（单次抖动不中止任务）；
4. 已到租约安全截止时间，即再续期成功也来不及在过期前停下任务；
5. 持锁超过最长时限（默认 24h，忘记 `Release` 的兜底，之后锁按 TTL 自然过期）。

失锁**只关闭 lost、不主动删除锁**：任务可能还在写数据，删锁等于主动开放双跑。

### 4.4 时间预算

| 项目 | 取值 |
|---|---|
| 看门狗续期间隔 | `TTL / 3` |
| 单次续期预算 | `min(5s, TTL/6)` |
| 单次取锁尝试预算 | `min(5s, 租约安全余量, 最长持锁时间（仅新周期）, 调用方 blocking 截止)` |
| 租约安全余量 | `TTL` 截断到毫秒 − 单次续期预算（Redis 会把过期时间截断到毫秒） |
| 连续续期失败阈值 | 2 次 |
| 最长持锁时间 | 24h（不对外暴露配置） |
| 等看门狗退出上限 | 6s |
| 删除命令预算 | 5s |

所有 Redis 写操作都不依赖客户端是否遵守 ctx：`eval` 自己掐表，迟到的回包不会被采信；
已发出但未确认的取锁写入会尽力按 token 清理，清理失败会记 WARN 并等待 TTL 过期。
但「调用方有界返回」不等于「底层调用立刻结束」：若客户端不遵守 ctx（如 `ContextTimeoutEnabled=false`
且未设置 `ReadTimeout`）且永不回包，发命令的 goroutine 会滞留到客户端返回为止。生产环境建议同时
开启 `ContextTimeoutEnabled: true` 并设置合理的 `ReadTimeout`。

## 5. 正确用法与反模式

| 正确 | 反模式 | 后果 |
|---|---|---|
| 任务监听 `Context` 返回的 ctx，失锁后尽快停止写入 | 忽略任务 ctx 继续写 | 双跑：锁可能已被他人持有 |
| `Release` 用独立 ctx（`context.WithTimeout(context.Background(), zclock.ReleaseTimeout)`） | 用可能已取消的父 ctx 释放 | 不发出删除命令，返回 `false` 且保留 token |
| `Release` 返回 `false` 时换新 ctx 重试 `Release` | 释放失败后丢弃 | 锁残留到 TTL 过期 |
| `Release` 返回 `false` 后继续重试 `Release`，不要直接再次 `Acquire` | 释放失败后直接换 token 重新取锁 | 旧 token 仍留在 Redis 中且看门狗已停，新 token 的 `SET NX` 会被挡住直到旧锁 TTL 过期，期间也不会再收到 `ErrLockLost` |
| 需要区分竞争失败与 Redis 故障时用 `AcquireWithError` | 只用 `Acquire` 并把 `false` 当作「别人在跑」 | Redis 故障被当成正常竞争，缺少告警 |
| 业务副作用自带幂等键 | 依赖锁实现 exactly-once | 持锁进程崩溃后接管者会再次执行副作用 |
| 同一实例的取锁与释放串行调用 | 对同一实例并发取锁/释放 | 文档不允许；并发取锁会被实例互斥锁串行为「一个周期 + 一次刷新」，多个调用方均得到 `true` 且共享同一周期，任一 `Release` 会一并释放 |
| 竞争同一 key 的各方各自 `NewRedisLock` | 多个 goroutine 共享同一个 `*RedisLock` 各自取锁 | 只有一个周期，其余调用只刷新当前租约 |
| 生产 TTL 取秒级 | TTL 贴近 `MinTTL`（300ms） | 调度抖动下更容易触及安全截止时间 |
| 多租户使用不同 key | 所有租户共用一个 key | 租户之间互相阻塞 |

## 6. 客户端与 Redis 配置建议

- 建议开启 `ContextTimeoutEnabled: true`；即使客户端不按 ctx 截止返回（按 `ReadTimeout` 走并重发），库自身掐表仍保证时序与清理。
- 客户端可被多个 `RedisLock` 实例共享（并发安全）。
- 锁依赖 Redis 的 `SET NX PX`、`PEXPIRE` 与 Lua `EVAL`；Redis 重启或键被淘汰后，旧持有者会失锁，新实例可接管。
- 不要对锁 key 使用会被业务代码主动删除/覆盖的命名空间；删除 key 等价于让持有者失锁。
- 不要绕过 `zclock` 手动创建或改写锁 key：写入无过期时间的键会破坏租约约定（`PTTL` 会报错，
  重复取锁刷新分支的 `PEXPIRE` 失败仍返回 `OK`，使锁永不过期），写入与持有者相同的 token
  或覆盖他人 token 同样会破坏互斥。

## 7. 日志与可观测性

统一使用 `slog.Default()`，框架自身日志携带 `"zckg", "zclock"` 属性：

| 级别 | 场景 |
|---|---|
| ERROR | `Acquire` 遇到 Redis 故障（`Error on acquiring lock`） |
| ERROR | 看门狗判定失锁（最长时限 / 安全截止 / 连续失败 / 锁已不属于本实例） |
| ERROR | 重复取锁刷新发现锁已不属于本实例 |
| ERROR | `RedisLock.Release` 等看门狗退出超时、`Release` 删除失败（`Error on releasing lock`） |
| WARN | 单次续期失败（未达阈值）、未持锁调用 `Context`、未确认取锁写入的清理失败 |

## 8. FAQ

**为什么 `Acquire` 返回 `false` 但没有报错？**
竞争失败或调用方 ctx 取消属于正常结果；Redis 故障用 `AcquireWithError` 区分。

**重复 `Acquire` 会多一个看门狗或叠加持有计数吗？**
不会：仍持有未失锁租约时只刷新现有租约，一次 `Release` 即释放。

**失锁后锁会被删掉吗？**
不会。失锁只关闭 lost 通道并停止续期，锁按 TTL 自然过期——任务可能还在写数据，主动删锁等于开放双跑。

**`Release` 返回 `false` 怎么办？**
token 已保留，换一个新的 ctx 重试即可。

**任务 ctx 为什么没有被取消？**
正常释放不会取消任务 ctx，只有失锁才以 `ErrLockLost` 取消。

**锁能保证只执行一次吗？**
不能。持锁进程在副作用之后崩溃时，接管者会再次执行副作用，需要业务侧幂等键配合。
