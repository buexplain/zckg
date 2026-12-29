# zclock 维护指南

面向维护者：代码地图、状态与并发模型、时序预算、`eval` 掐表协议、Lua 脚本契约、测试布局与门控、fuzz 目标、
覆盖率与变异自检、变更清单与关键不变量。

## 1. 代码地图

| 文件 | 内容 |
|---|---|
| `redisLock.go` | `RedisLock` 的全部 Go 实现，按「包注释 → 嵌入脚本 → 常量 → 错误 → `RedisLock` 结构 → 公开方法 → 内部实现 → 工具函数」分段 |
| `localLock.go` | `LocalLock` 单机单进程实现：进程内注册表、token 校验续期/删除、看门狗与失锁通道 |
| `locker.go` | `Locker` 接口与编译期断言（`RedisLock`、`LocalLock` 均满足） |
| `lockScript.lua` | 取锁脚本：新周期抢锁与重复取锁刷新共用，按 `ARGV[3]` 区分 |
| `renewScript.lua` | 续期脚本：只续期、绝不创建 |
| `delScript.lua` | 释放/清理脚本：只在值仍等于 token 时删除 |
| `testhelpers_test.go` | 共享测试基础设施（建连门控、断言 helper、脚本替身、日志捕获、收尾释放） |
| `redisLock_test.go` | 取锁主流程、预算、重复取锁语义、迟到回包清理 |
| `localLock_test.go` | LocalLock 主流程、阻塞重试与通知唤醒、PTTL、释放重试、Context、maxHold/外部失锁、过期条目清理、分片隔离与构造校验 |
| `localLock_business_test.go` | 单机进程内业务语义（单飞、高竞争、长任务续期、优雅停机、panic 释放、父 ctx 取消释放重试、非重入、释放失败重试、滚动发布兼容、多 key 隔离、exactly-once 边界、嵌套死锁有界、租约丢失接管、丢弃租约过期接管、可观测性），不依赖 Redis 与子进程；进程崩溃与跨进程接管由 `redisLock_business_test.go` 覆盖 |
| `locker_test.go` | `*RedisLock` 满足 `Locker` 与经接口值的主流程 |
| `redisLock_eval_test.go` | `eval` 的 ctx 掐表分支（用调用计数的假 ctx 确定性命中） |
| `redisLock_hold_test.go` | 最长持锁时间与租约安全截止时间 |
| `redisLock_renew_test.go` | 看门狗持续续期、五种失锁判定、重复取锁刷新、`Context` 派生 |
| `redisLock_release_test.go` | 释放预算、幂等（未持锁/已过期）、并发释放、看门狗停止、迟到命令不影响新周期 |
| `redisLock_pttl_test.go` | `PTTL` 返回值归一（不存在/无过期时间）、取消与 Redis 故障路径 |
| `redisLock_deadlock_test.go` | 挂死有界返回、发命令 goroutine 回收、同实例并发取锁只保留一个周期 |
| `redisLock_business_test.go` | 跨进程业务语义（单飞、续期、崩溃接管、Redis 暂停、优雅停机、panic、忘记释放、父 ctx 取消、非重入、释放失败重试、丢弃租约过期接管、滚动发布、高竞争、淘汰/重启、多租户、exactly-once 边界、嵌套死锁、可观测性） |
| `redisLock_fuzz_test.go` | RedisLock 与共享预算函数的 4 个 fuzz 目标 |
| `localLock_fuzz_test.go` | LocalLock 的 2 个 fuzz 目标：构造校验、进程内租约存储差分模型（均无需 Redis／门控） |

## 2. 状态与并发模型

`RedisLock` 的字段分两类：

- 构造期固定：`redis`、`key`、`ttl`、`maxHold`（24h）、`stopTimeout`（6s）。
- 由实例互斥锁 `mu` 保护的周期状态（含义见下）。

`LocalLock` 复用同一组周期状态字段（`id`、`status`、`stopWatchdog`/`watchdogDone`、`lost`/`markLost`、`releasedByCaller`），
构造期固定字段为 `key`、`ttl`、`maxHold`（24h）；租约存放在包级 `localLeaseStore`（按 FNV-1a 哈希分成 64 个分片的
`map[key]*localLeaseEntry`，条目含 `token`、`expiresAt`、`notify` 与过期清理定时器 `cleanup`），按 key 跨实例共享，
续期/删除/查询都在本地分片锁内完成，看门狗只有 maxHold 到期与续期返回 0 两种失锁来源。
竞争同一 key 的阻塞取锁等待条目的 `notify` 通道（释放或自然过期时关闭并立即重试），不再按随机间隔轮询；
清理定时器在 TTL 到期时移除无人访问的过期条目，避免注册表残留。
`LocalLock` 的看门狗退出时先关闭 `watchdogDone` 再写失锁日志（与 `RedisLock` 相反：后者先写日志再关闭、
且 `Release` 有 `stopTimeout` 上限）；`Release` 等待看门狗退出只覆盖进程内停止续期路径，不需要超时上限，
也不会被阻塞的 slog handler 拖住。

周期状态字段：

- `id`：当前周期或待确认释放的 token；清理/删除失败时保留以便重试。
- `status`：当前是否持锁；**判定失锁后仍为 true**，直到释放或下一次取锁。
- `stopWatchdog` / `watchdogDone`：取消当前看门狗的 ctx，以及它退出时关闭的通道。
- `lost` / `markLost`：本周期失去独占时关闭的通道，以及只关闭一次的关闭函数（返回是否真的由本次调用关闭）。
- `releasedByCaller`：释放已开始时置位，使此后的「失锁」不再关闭 `lost`。

并发约定：

- **取锁与释放整段持有 `mu`**（含其中的 Redis I/O），因此同实例的取锁与释放天然串行；这也是
  `Context`/`Acquire` 在释放卡住时「排队但有界返回」的原因（见 `redisLock_deadlock_test.go`）。
- 看门狗续期不持有 `mu`。
- `Context` 只在读快照时短暂持锁。
- `Release` 可与同实例 `Release` 并发（内部串行），但不得与取锁并发。

## 3. 时序与预算

常量（`redisLock.go` 常量块）：

| 常量 | 值 | 用途 |
|---|---|---|
| `renewTimeout` | 5s | 单次 Redis 命令的默认预算 |
| `acquireAttemptTimeout` | `renewTimeout` | 单次取锁尝试上限 |
| `watchdogStopTimeout` | `renewTimeout + 1s` | `Release` 等看门狗退出的上限 |
| `renewMaxFailures` | 2 | 判定失锁前允许的连续续期失败次数 |
| `maxHoldTimeout` | 24h | 忘记 `Release` 的兜底 |
| `ReleaseTimeout`（导出） | `watchdogStopTimeout + renewTimeout` | `Release` 的 ctx 预算建议值 |
| `MinTTL`（导出） | 300ms | TTL 下限，保证续期间隔 ≥100ms |

派生量：

- `renewTimeoutFor(ttl) = min(renewTimeout, ttl/6)`：单次续期预算，保证续期挂住时能在过期前判定失锁。
- `leaseBudget() = ttl.Truncate(time.Millisecond) - renewTimeoutFor(ttl)`：从写入时刻算起、仍能保证「任务来得及在过期前停下」的安全余量；
  Redis 会把过期时间截断到毫秒，这里同样截断以免高估。

取锁单次尝试预算 = `min(acquireAttemptTimeout, leaseBudget, maxHold（仅新周期）, 调用方 blocking 截止)`。

看门狗循环（`watchdog`）：

1. `limit = min(safeUntil, holdUntil)`，`wakeAt = min(nextRenew, limit)`，定时器唤醒；
2. 被唤醒后 ctx 已取消 → 直接退出、不再续期（释放流程靠这一点保证「停止续期」之后不再发出续期）；
3. `sentAt < limit` 才发续期，单次预算 `min(sentAt + renewTimeoutFor(ttl), limit)`；
4. 判定顺序：`maxHold` 到期 → 到达 `safeUntil` → 续期出错（累计失败，达阈值失锁，否则 WARN）→ 回包 0（锁已不属于本实例）→ 成功（清零失败计数、`safeUntil = sentAt + budget`）；
5. `nextRenew = sentAt + interval`（从发出时刻起算，避免续期耗时挤占间隔）。

## 4. `eval` 掐表协议

客户端可能不按 ctx 截止返回（默认 `ContextTimeoutEnabled=false` 时按 `ReadTimeout` 走并重发），而「停止等待」并不能撤回已经发出的写入，
所以时序由 `eval` 自己掌握：

- 发出前查两次 ctx：外层一次、发命令的 goroutine 里一次，两次之间已取消就不碰 Redis；
- 回包到达后再查一次 ctx 与截止时间：迟到的回包一律不采信，但仍把 `cmd` 返回给调用方，调用方据此判断「命令已经发出」并清理未确认的取锁写入；
- 等待被 ctx 打断时，发命令的 goroutine 在客户端 `Eval` 返回后自行退出：它要么把结果交给外层，要么发现 ctx 已取消后自行退出；
  此时若回包不是 `redis.Nil`（什么都没写入），就回调 `onAbandonedAcquire` 按 token 清理；若客户端 `Eval` 永不返回，该 goroutine 会随该调用滞留（库无法强制作废不遵守 ctx 的底层调用）。

`cleanupAcquire` 用 `context.Background()` + `renewTimeout` 按 token 删除一次，失败只记 WARN（锁会按 TTL 自然过期）。

## 5. Lua 脚本契约

三个脚本都把「校验 token + 写入」放在 Redis 端一次完成，避免先读后写的竞态。

| 脚本 | 参数 | 语义 |
|---|---|---|
| `lockScript.lua` | `KEYS[1]`=key，`ARGV[1]`=token，`ARGV[2]`=ttl(ms)，`ARGV[3]`=`"1"` 表示刷新 | 刷新分支：值等于 token 才 `PEXPIRE` 并回 `OK`，否则回 nil，**绝不 `SET`**；新取锁分支：值已等于同一 token 时直接回 `OK` 且**不重置 TTL**；否则 `SET NX PX`（成功 `OK`，已被他人持有回 nil） |
| `renewScript.lua` | `KEYS[1]`=key，`ARGV[1]`=token，`ARGV[2]`=ttl(ms) | 值等于 token 才 `SET PX` 并回 1，否则回 0，**绝不创建** |
| `delScript.lua` | `KEYS[1]`=key，`ARGV[1]`=token | 值等于 token 才 `DEL` 并回 1，否则回 0 |

为什么不能改成 `SET NX`：释放删锁或锁过期之后迟到的刷新/续期会把锁重新建出来，而那时没有任何人会再释放它。
为什么同 token 重发不能重置 TTL：续期与失锁判定都以首次发出时刻为基准，顺延过期时间会让租约活得比 Go 层算好的安全余量更久。

## 6. 测试布局与门控

- **建连门控**（`testhelpers_test.go` 的 `redisForTest` / `downRedisClient`）：`redisForTest` 默认 `127.0.0.1:6379`，可用 `REDIS_LOCK_TEST_ADDR` 覆盖；
  TCP 不可达时 `t.Skip`（消息含地址、原始错误与 Docker 启动命令），端口可达后的建连/Ping 失败一律 `Fatal`。
  每个用例分配唯一 key 并注册删除 cleanup；`downRedisClient` 提供指向必定拒绝连接端口的独立客户端并统一注册关闭 cleanup。
- **替身**：`stubRedis`（可挂起取锁/续期、注入续期与删除行为、计数）与 `evalRedis`（包装真实客户端，只改写 `Eval`）。
- **日志断言**：`captureRedisLockBusinessLogs` + `requireWatchdogLossLogOnly`（必须命中指定失锁分支，且不出现其它分支）。
- **清理与收尾释放**：`cleanupRedisKeys` 批量注册业务副作用 key 的收尾删除；`releaseOnCleanup` / `releaseOnDefer` / `releaseNow`（`RedisLock`）与 `releaseLocalOnCleanup`（`LocalLock`）统一报告释放失败，避免静默吞掉。
- **互斥锁阻塞探测**：`waitForCallerBlockedOnInstanceMutex` 用 `runtime.Stack` 确认调用方确实阻塞在实例互斥锁上，
  让「未返回 / 之后返回」断言落在该路径而不是偶发延迟。
- **业务用例**（`redisLock_business_test.go`）：用测试二进制自身作为 helper 子进程（`-test.run=^TestRedisLockBusinessHelperProcess$`）模拟崩溃、忘记释放、滚动发布等场景；
  `CLIENT PAUSE` 用例要求独占的测试 Redis 实例；`restart` 子测试依赖本地 docker 与本地已有的 Redis 镜像（`REDIS_LOCK_RESTART_IMAGE` 指定，未设置时依次探测 `redis:latest`、`redis:7-alpine`，不自动拉取），缺失时 `Skip`。
  单机业务语义用例（`localLock_business_test.go`）全部在进程内用多个 `LocalLock` 实例模拟并发任务，不依赖 Redis、helper 子进程或外部环境。
- **合成时钟**：需要精确时序的用例（预算、maxHold、迟到回包、并发单周期）在 `synctest.Test` 内运行；进入气泡前调用 `initClockTestLogger()`。

```bash
docker run -d -p 6379:6379 --name zclock_test_redis redis:7-alpine
go test ./zclock/...                 # 全量
go test -race ./zclock/...           # 竞态
go test ./zclock/... -coverprofile=/tmp/zclock.cover && go tool cover -func=/tmp/zclock.cover
```

## 7. fuzz 目标

按源码拆分为 `redisLock_fuzz_test.go`（RedisLock 与共享预算函数）与 `localLock_fuzz_test.go`（LocalLock 构造校验与进程内租约存储差分），
种子、不变量与探索命令写在同文件注释中。普通 `go test` 会运行纯函数与进程内目标的种子及 `testdata/fuzz` 已存语料；`FuzzLockScriptsAgainstModel` 受 `ZCLOCK_ENGINE_FUZZ=1` 门控，未设置该环境变量时整体 `Skip`（不跑种子）。

| 目标 | 文件 | 类型 | 校验内容 |
|---|---|---|---|
| `FuzzRenewTimeoutFor` | `redisLock_fuzz_test.go` | 纯函数 | 预算不超过固定上限与 `ttl/6`、足够大时恒等于上限、对 TTL 单调不减 |
| `FuzzLeaseBudget` | `redisLock_fuzz_test.go` | 纯函数 | `0 < budget < ttl`、`budget+renew` 不超过 Redis 截断到毫秒后的过期时间、截断损失 < 1ms |
| `FuzzNewRedisLockValidation` | `redisLock_fuzz_test.go` | 契约 | 非法参数必须 panic 且原因带关键字；合法参数不得 panic、不启动任何周期 |
| `FuzzLockScriptsAgainstModel` | `redisLock_fuzz_test.go` | 真实 Redis 差分（`ZCLOCK_ENGINE_FUZZ=1` 门控） | Go 参考模型逐步比对三个脚本的回包、key 归属与 TTL；输入上限：≤32 次操作、token 非空且 ≤64 字节、两 token 必须不同 |
| `FuzzNewLocalLockValidation` | `localLock_fuzz_test.go` | 契约（进程内） | 空 key 或 `ttl < MinTTL` 必须 panic 且原因带关键字；合法参数原样保存 key/ttl、默认 maxHold、不创建租约条目 |
| `FuzzLocalLeaseStoreAgainstModel` | `localLock_fuzz_test.go` | 进程内模型差分 | Go 参考模型逐步比对 `tryCreate`/`renew`/`delete`/`pttl`/强制过期后的 key 归属、token 校验、通知通道开关与清理残留；输入上限：≤64 次操作、固定 2 个 key、TTL 固定 1h 以消除真实计时不确定性 |

TTL 类目标把输入取模映射到 `[MinTTL, 24h)` 的可信边界内；脚本差分目标需设置 `ZCLOCK_ENGINE_FUZZ=1` 才运行，未设置门控或 Redis 不可达时 `Skip`；
LocalLock 两个目标在进程内执行，不受环境变量门控，也不受 Redis 可达性影响。

探索命令（示例）：

```bash
go test ./zclock -run '^$' -fuzz '^FuzzRenewTimeoutFor$' -fuzztime=10s
go test ./zclock -run '^$' -fuzz '^FuzzNewLocalLockValidation$' -fuzztime=10s
go test ./zclock -run '^$' -fuzz '^FuzzLocalLeaseStoreAgainstModel$' -fuzztime=10s
ZCLOCK_ENGINE_FUZZ=1 go test ./zclock -run '^$' -fuzz '^FuzzLockScriptsAgainstModel$' -fuzztime=10s
```

## 8. 覆盖率与变异自检

- 语句覆盖率：`zclock` 100.0%（2026-12-29 实测，Redis 可达时）。新增或修改 `redisLock.go` / `localLock.go` 后必须重跑 coverprofile，
  确认没有 `count=0` 的可执行块。
- 变异自检（`go test -overlay` 注入单点变异，确认对应用例真的失败）已覆盖：
  刷新成功后仍接受已失锁周期、`markLost` 忽略 `releasedByCaller`、`renewTimeoutFor` 固定 5s、`leaseBudget` 去掉毫秒截断、
  `NewRedisLock` 把 `< MinTTL` 改成 `<=`、`Release` 删除失败仍清空 token、`Context` 的 done 分支不复查 `lost`、
  删除循环头 ctx 复查，以及 `renewScript.lua` 在键缺失时重建锁、`delScript.lua` 忽略 token 校验。
- 新增回归用例时同样用变异或反向实现自检「实现退化 → 用例必失败」。

## 9. 变更清单

改动以下内容时必须同步：

| 改动 | 同步项 |
|---|---|
| 公开 API、常量、panic 条件 | `redisLock.go` / `localLock.go` / `locker.go` 注释、`docs/usage.md`、`redisLock_test.go` / `localLock_test.go`（`TestNewRedisLockPanics` / `TestNewRedisLockAcceptsMinTTL` / `TestLocalLockNewValidation` 等）、仓库 `README.md` |
| 预算常量或派生公式 | `redisLock.go` 注释、`docs/usage.md` 预算表、`docs/maintainers.md` 第 3 节、`redisLock_test.go` 预算用例、`redisLock_fuzz_test.go` 不变量 |
| Lua 脚本 | 脚本注释、`docs/maintainers.md` 第 5 节、对应脚本用例与 `FuzzLockScriptsAgainstModel` |
| 失锁判定或日志 | `redisLock.go` 包注释、`localLock.go` 类型与看门狗注释、`locker.go` 接口注释、`docs/usage.md` 第 3/4.3/7 节、`requireWatchdogLossLogOnly` 与相关用例，`LocalLock` 保持「先关闭 `watchdogDone` 再写失锁日志」的退出顺序 |
| 测试门控或命名 | `docs/maintainers.md` 第 6 节、仓库 `AGENTS.md` 测试约定、仓库 `README.md` 测试章节 |
| 覆盖率变化 | 仓库 `README.md` 覆盖率表与实测日期 |

## 10. 关键不变量（改动前务必确认）

- 锁值是**本周期唯一的 token**；续期与删除必须在 Redis 端先校验 token 再动手，不得改成先读后写。
- `LocalLock` 同样按 token 校验续期与删除，共享注册表按 key 分片并以 key 隔离；阻塞取锁等待条目通知（释放或自然过期时立即重试）；失锁不主动删锁，租约按 TTL 自然过期并由清理定时器移除条目。
- 续期与刷新脚本**绝不创建 key**；同 token 重发取锁**不重置 TTL**。
- 失锁只关闭 `lost`、**不主动删锁**；正常释放**不取消**任务 ctx。
- `LocalLock` 看门狗先关闭 `watchdogDone` 再写失锁日志，`Release` 等待看门狗退出不得依赖日志写入，也不需要额外超时上限。
- 已取消的 ctx **不向 Redis 发出任何命令**；迟到的回包**不采信**，已发出未确认的取锁写入按 token 清理。
- `MinTTL` 边界：`ttl == MinTTL` 必须被接受，`ttl < MinTTL` 必须 panic。
- 框架日志统一 `slog.Default()` 并携带 `"zckg", "zclock"`。
