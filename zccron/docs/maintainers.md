# zccron 维护指南

面向维护者：代码地图、状态与并发模型、单次触发的执行与取消分类、周期键与锁 TTL 推导、日志收敛状态机、
测试布局与门控、变更清单与关键不变量。

## 1. 代码地图

| 源码文件 | 内容 |
|---|---|
| `doc.go` | 包注释：两道闸门、周期幂等适用范围、生命周期与文件职责 |
| `scheduler.go` | `Job` 声明、`Scheduler` 类型、生命周期状态机（`idle → started → stopped`）、`HasJobs` / `StartScheduling` / `StopScheduling` / `Stop` |
| `new.go` | `New` / `NewLocal` 构造与后端装配（含 typed nil 客户端校验）、Option 应用与校验入口、`cronLogAdapter`（per-job cron.Recover 的日志适配） |
| `config.go` | `config` 字段语义、`Option` 构造器（`WithOwner` / `WithLockTTL` / `WithStuckPTTLDivisor` / `WithStopTimeout` / `WithGateTimeout`）与 `validate` |
| `register.go` | `JobID`、`NewJobID`、`Register` / `Unregister`、同名任务锁 TTL 对齐（`realignLocked`）、固定 TTL 冲突检查、按归一 `schedKey` 去重的共享锁告警、per-job panic 恢复包装 |
| `expression.go` | 表达式归一/解析（`cronParser`）、`scheduleKey` 位图归一、`newJob` 构造运行期任务与校验 |
| `run.go` | 一次触发的执行（先锁后标记）、闸门取消分类、任务 ctx 与停止解耦、任务体错误处理 |
| `lock.go` | `ErrLockLost` 别名、释放预算 `lockReleaseTimeout`（取 zclock 导出值）、`sampleLockPTTL` |
| `ttl.go` | `lockTTLCell`（同名共享 TTL 单元格）、`cronLockPeriodWindow` / `cronLockTTLReference`、`lockTTL` / `lockPeriod` |
| `period.go` | 周期桶宽 `cronPeriod`、标记 key（`periodMarkerKey`）、`markerKey` 与 `lastTick` |
| `skip.go` | 跳过成因/描述表、`skipState` / `skipTable`、`escalatesToAlarm`、`logCronSkip` |
| `failure.go` | Redis 故障态表 `failureTable`、`logRedisFailure` / `clearRedisFailure` |
| `store.go` | `marker` 接口契约 |
| `store_local.go` | `localMarker` 进程内实现与包级共享 `localMarks` |
| `store_redis.go` | `redisMarker`（`SETNX` + TTL） |

| 测试文件 | 内容 |
|---|---|
| `testhelpers_test.go` | 共享测试脚手架：Redis 跳过守卫、调度器/任务构造、`stalledLocker`、日志捕获 `logCapture`、跳过/故障态重置 |
| `config_test.go` | 构造参数校验（Option 非法值逐一报错） |
| `expression_test.go` | 表达式解析、`scheduleKey` 归一、`newJob` 派生锁 key/TTL/校验 |
| `new_test.go` | `New` / `NewLocal` 校验与装配、`@every` 后端契约、`NewLocal` 周期触发 |
| `scheduler_test.go` | 注册不触发、`StartScheduling` 一次性、停止不可恢复、`HasJobs` |
| `scheduler_stop_test.go` | `StopScheduling` 不等待在跑任务、两段式停止、停止掐闸门触发、`Stop` 不取消任务 |
| `register_test.go` | 注册/移除、判重与自定义 ID、同名多表达式 TTL 对齐、固定 TTL、并发生命周期、日志走 slog |
| `run_test.go` | 闸门顺序、跨实例单飞/周期幂等、跳过与故障态、闸门取消分类、任务错误/panic、锁释放失败 |
| `ttl_test.go` | 默认/覆盖 TTL 公式、与起点无关、触发簇（含时区参考）覆盖 |
| `period_test.go` | 周期桶、等价表达式归一、执行延迟不换桶、不等间隔 tick 独立 |
| `skip_test.go` | 跳过状态机、成因隔离、描述文案、上升沿告警、首跳即濒死、PTTL 采样 |
| `failure_test.go` | 故障表语义、首次告警与恢复日志 |
| `lock_test.go` | PTTL 采样口径、释放 ctx 预算覆盖 zclock 等待上限 |
| `store_local_test.go` | 单机锁互斥/释放、进程内标记过期/并发/共享、等待锁期间 ctx 取消 |
| `integration/` | 独立集成测试包，见第 6 节 |
| `docs_examples_compile_test.go` | 文档示例校验：`usage.md` 的 go 块必须是完整程序；索引/维护者文档片段用 text 块 |

## 2. 状态与并发模型

`Scheduler` 字段：

- 构造期固定：`cfg config`（Option 校验后的不可变配置，含 `newLock` / `marker` 工厂与全部默认值）、`cron *cron.Cron`（`robfig/cron`，并发安全）、`stopCtx` / `stopCancel`（调度停止信号）。
- `mu sync.Mutex` 保护 `state`、`entries map[JobID]*registeredJob`、`cells map[string]*lockTTLCell`：
  `Register`、`Unregister`、`StartScheduling`、`StopScheduling`、`Stop`（仅状态切换段）全部串行。
- 触发路径不碰 `s.mu`：cron 为每次触发单起 goroutine，触发只读取不可变配置与原子化的 `lockTTLCell`；因此注册/移除不会被在跑任务卡住，`Stop` 等待在跑任务时也不持锁、不会挡住 `Unregister`。
- `skips skipTable`（`sync.Map`）与 `failures failureTable`（自带 `mu`）各自保护：同一任务多条表达式可能并发触发，跳过/故障收敛状态必须独立加锁。

生命周期：

- `idle → started → stopped` 单向推进。`StartScheduling` 抢 `idle → started`；`markStopped` 幂等置 `stopped` 并取消 `stopCtx`；`Register` 在 `stopped` 后拒绝；`Unregister` 始终允许（只删进程内条目与 cron 条目）。
- `StopScheduling` 与 `Stop` 都把 `markStopped()` 与 `s.cron.Stop()` 分开执行：`markStopped` 在 `s.mu` 内，`cron.Stop()` 在锁外，避免 `Register` / `Unregister` 被在跑任务拖住。
- `Stop` 拿到 `s.cron.Stop().Done()` 后在 `stopTimeout` 内等待；超时只记 Error 并返回，不取消任务体。

运行期任务 `job`：

- 在 `newJob` 中一次性构造，执行期间不再读调度器的可变状态（除 `cell` 的原子读取）。
- `lockKey = <keyPrefix>:cjLock:<jobName>`，`lockTTL` 为本条表达式推导值，`fixedTTL` 为 `Job.LockTTL`，`cell` 指向同名共享的 `lockTTLCell`；`run` 入口把 `j.lockTTL = j.alignedLockTTL()` 定格为本触发快照。
- 每次触发由 `cfg.newLock(lockKey, ttl)` 构造**全新**锁实例（`config.go` 中锁调用约定：实例不跨触发复用；取锁成功后本次触发内串行调用 `Context` / `Release`）。

后端作用域：

- `New`：`zclock.RedisLock`（锁）+ `redisMarker`（周期标记）。锁与标记都落在同一个 Redis；互斥与幂等跨进程生效。
- `NewLocal`：`zclock.LocalLock`（锁，包级分片注册表）+ `localMarker`（包级 `localMarks`）。两者都是进程级共享：同进程内同 `keyPrefix` + 同任务名的调度器共享锁与标记；不同前置 key 互不相干；进程重启后全部丢失。

## 3. 单次触发的执行流程与取消分类

`job.run(ctx, now)`（`now` 来自触发 goroutine 内的 `time.Now()`，用于周期桶定位）：

1. 若 `ctx.Err() != nil` 或 `stopCtx.Err() != nil`：直接返回（未开始即停止：不告警、不动故障态）。
2. 定格 `j.lockTTL = j.alignedLockTTL()`；派生 `gateCtx := WithTimeout(ctx, gateTimeout)`，并用 `context.AfterFunc(stopCtx, cancelGate)` 让调度停止取消它；defer 停止 AfterFunc 并 cancel。
3. `lock := cfg.newLock(lockKey, lockTTL)`；`AcquireWithError(gateCtx, 0)`（只试一次，不等待锁）。
   - `err != nil` → `gateAborted`；未取消则 `logRedisFailure(stageLock, lockKey, err)`，返回。
   - `!acquired` → `gateAborted`；未取消则 `clearRedisFailure()` + `logCronSkip(gateCtx, skipLockBusy)`，返回。
4. 取锁成功：立即 defer 释放（独立 `context.Background()` + `lockReleaseTimeout`，预算等于 `zclock.ReleaseTimeout`，覆盖 zclock 内部「等看门狗退出 + 删除」两段；返回 false 只记 Warn 不重试）。
5. `key, ttl := markerKey(now)`；`marker.claim(gateCtx, key, owner, ttl)`：
   - 出错 → `gateAborted`；未取消则 `logRedisFailure(stageMarker, key, err)`，返回（defer 释放锁）。
   - `claimed == false` → 先 `gateAborted`（与取锁、claimErr 两处同口径：停止/取消静默、预算到期按 Redis 故障告警），未取消才 `clearRedisFailure()` + `logCronSkip(gateCtx, skipPeriodClaimed, "periodKey", key)`，返回。
6. 认领成功：`clearRedisFailure()`；调用 `stopWatch()`（停止取消回调）；任务 ctx 取 `lock.Context(context.WithoutCancel(gateCtx))`（剥离闸门截止与停止信号，保留 values），defer cancel；执行任务体：
   - `fn` 返回 error 且 `context.Cause(ctx)` 不是 `ErrLockLost` → 记 Error「执行失败」；
   - 执行结束后 `context.Cause(ctx)` 是 `ErrLockLost` → 补一条带任务名的 Error「不再保证独占任务锁」；
   - `fn` panic → 由 `schedule` 内 per-job 的 `cron.Recover(cronLogAdapter{jobName, lockKey})` 捕获并记 Error（附 `jobName` / `lockKey`、panic 值与栈），之后周期照常触发。

`gateAborted(gateCtx, parent, stage, key)` 的分类规则：

| 条件 | 处置 |
|---|---|
| `gateCtx.Err() == nil` | 不算放弃，调用方继续按故障/跳过处理 |
| `gateCtx.Err() != nil` 且 `parent.Err() == nil` 且 `stopCtx.Err() == nil` | 只有闸门预算（`gateTimeout`）到期：按 Redis 故障记一次 Error（`failureTable` 去重） |
| `parent.Err() != nil` 或 `stopCtx.Err() != nil` | 调用方取消或调度停止：静默返回，不告警、不打跳过日志、不清故障态 |

注意：`stopCtx` 通过 `context.AfterFunc` 异步取消 `gateCtx`，回包瞬间可能还没执行到 `cancelGate`；`gateAborted` 因此同时检查 `gateCtx` / `parent` / `stopCtx` 的 `Err()`，避免把停止/取消误判成正常跳过或故障。周期标记 `SETNX` 与采样 `PTTL` 直接走客户端，`gateTimeout` 能否及时截断在途调用取决于客户端配置（如 `ContextTimeoutEnabled`）；返回后仍按上表分类。锁获取由 zclock 按 ctx 掐表，通常立即返回。停止发生时若标记已成功返回 `claimed=true`，本周期已认领，任务体按第 4.5 节语义跑完（不再看 `stopCtx`）。

## 4. 周期键、调度归一与锁 TTL 推导

### 4.1 表达式解析与 `scheduleKey`

- `cronParser = cron.NewParser(cron.SecondOptional | cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)`：支持 5 字段（分钟起步，秒默认 0）、6 字段（秒起步）与 `@daily` 等描述符；`@every` 解析为 `cron.ConstantDelaySchedule`。
- `scheduleKey` 从解析后的位图归一，不依赖表达式原文：
  - 秒/分/时/月清掉星标位（`*/1` 与 `*` 归一）；
  - `dom`/`dow` 的星标位决定 cron 的 AND/OR 匹配，必须保留；`dom` 与 `dow` 双方星标归为「dom 取满+星标、dow 取满」；OR 下任一侧取满归为同一每日形态；
  - `Location` 参与 key（`time.Local` 记为 `Local`；`TZ=` 与 `CRON_TZ=` 解析到同一 Location 时归一；无前缀与显式时区不归一）；
  - `ConstantDelaySchedule` 返回 `every-<delay>`（`New` 在 `newJob` 已拒绝）。
- `newJob` 校验链：表达式去空格非空 → 解析 → `@every` 是否允许 → `Job.LockTTL` 合法性 → `scheduleKey`；锁 key 与 TTL 同源计算，保证运行期与注册日志/NewJobID 口径一致。

### 4.2 锁 TTL 推导（`ttl.go`）

- 目标：所有实例、每次重启对同一表达式得到同一个 TTL，避免「持锁者已死」判据不一致。
- `lockPeriod(sched, from)`：从 `from - cronLockPeriodWindow - 1ns` 起枚举 tick，跨度 `2 * cronLockPeriodWindow`（8+8=16 天），取相邻 tick 的最小间隔；一旦最短间隔 `<= lockTTLMin × lockTTLDivisor` 提前结束（后续不可能改变 TTL 下限结果）；无 tick 返回 `cronPeriodFallback`（1 分钟）。
  - 这样扫描是为了覆盖触发簇（如每月 1 号 00:00 与 00:00:01）：若只从 `from` 之后第一个 tick 起扫，`from` 落在簇中间时会漏掉簇内更短的间隔，TTL 随起点漂移。
  - `cronLockTTLReference` 固定为 UTC 参考时刻（2001-01-01 00:00:00 UTC），使显式 `TZ=` 表达式不随主机本地时区漂移；无前缀表达式使用各实例 `time.Local`，跨时区部署要求统一写 `TZ=`。
- `lockTTL(sched) = clamp(lockPeriod/divisor, min, max)`，默认 min 30s、max 10min、divisor 6；canonical 推导值被写入注册日志、用于 `lockTTLCell`。
- 同名共享：`Scheduler.cells[jobName]` 存 `lockTTLCell`（原子 Int64）。`registerLocked` 首次建 cell（固定值优先），随后 `realignLocked(name)` 遍历同名条目：
  - 任意条目 `fixedTTL > 0` → 整名使用该固定值（同名多个不同固定值在 `Register` 前由 `conflictingFixedTTL` 拒绝，原子失败）；
  - 否则取所有推导值的最小值；写入 cell 时若值变化记 Info（「已按最短周期重新对齐」/「已按 Job.LockTTL 钉死」）；
  - 同名条目清零时删除 cell，不影响已在跑的触发（它们持有旧 cell 指针与快照 TTL）。

### 4.3 周期桶与标记 key（`period.go`）

- `cronPeriod(sched, now)`：从 `now` 起探测未来 3 个相邻间隔的最小值，clamp 到 `[1s, 24h]`；无未来 tick（如 2 月 31 日）返回 `cronPeriodFallback = 1min`。桶宽是「标记租约时长」的函数，不等同真实周期（周/月/年任务按 24h 截断）。
- `markerKey(now)`：
  1. 取 `width = cronPeriod(sched, now)`；
  2. `lastTick(now, width)` 找 `(now-width, now]` 内**最后一个** tick（不能取最早：不等间隔表达式下窗口内可能有多个 tick，取最早会把本次触发的 tick 认成上一次）；找不到时退回 `now.Truncate(width)`；
  3. bucket 取 `tick.Unix()`（秒），key = `<lockKey>:ran:<schedKey>:<bucketUnix>`，TTL = `2 × width`。
- 为什么用 tick 而非执行时刻截断：cron tick 按绝对时间对齐，同 tick 的两个实例即使执行延迟或墙钟跨桶终点仍命中同一 key；桶号带 tick 后跨 tick 不会误合并（即使 `width` 取最小间隔而非真实周期）。延迟超过一个完整 `width` 时，`(now-width, now]` 里最后一个 tick 已是下一周期，桶号随之归属到该 tick，不会把下一次执行误判为重复；`markerKey` 与 `docs/usage.md` 4.4 对这一边界口径一致。
- 标记认领契约（`store.go`）：原子「不存在才写入」、带 TTL、owner 原样写入（仅排查用）；Redis 实现为 `client.SetNX(ctx, key, owner, ttl)`；进程内实现为 `localMarker`：`ctx` 取消在入锁前与拿到锁后各检查一次，先清理已过期 key 再判断占用并写入 `now+ttl`。

## 5. 日志收敛状态机

### 5.1 Redis 故障态（`failure.go`）

- `failureTable.state map[jobName]failure{since, stage}`，`begin(jobName, stage, now)`：不存在则记录起点与首次阶段并返回 `first=true`；已存在返回原状态且 `first=false`（持续故障不刷新起点、不重复告警）；`end` 删除并返回是否结束过故障。
- `logRedisFailure(stage, key, err)`：仅 `first=true` 输出一条 Error（`定时任务<stage>失败，本次未执行（Redis 不可用？）`），字段 `jobName` / `stage` / `expression` / `lockKey` / `since` / `error`；取锁与周期标记两阶段共享同一份任务级故障态。
- `clearRedisFailure`：由「锁在别人手里」「标记已被认领（且闸门未取消）」「取锁与标记都成功」等证明 Redis 可达的路径调用；若此前在故障态则输出一条 Info（`定时任务执行已恢复`，字段 `stage` 为首次失败阶段、`outage` 为停摆时长）。`gateAborted` 的静默分支与跳过/故障路径不误清故障态。

### 5.2 跳过状态（`skip.go`）

- 两种成因：`lock_busy`（未抢到锁，稳态多实例正常现象）与 `period_claimed`（抢到锁但本周期标记已被认领）；两者状态独立，避免一方的「首次已说过」吞掉另一方。
- `skipTable` 按 `reason|jobName` 存 `skipState{noted, stuck}`（`sync.Map`，每条状态自带 `sync.Mutex`）：`noted` 进程级只置一次，成功执行也不重置；`reset` 仅供测试。
- `logCronSkip`：
  - `markNoted()` 返回是否首次；`desc.withLockPTTL` 仅 `lock_busy` 为 true，用 `sampleLockPTTL(gateCtx)` 读锁剩余时间（`err != nil` 或 `pttl <= 0` 视为没采到，不更新状态）；
  - `escalatesToAlarm(reason, pttl)`：仅 `lock_busy` 且 `pttl > 0` 且 `pttl < lockTTL/stuckDivisor`；`markStuck(stuckNow, sampled)` 仅在「上次不滞留 → 本次滞留」返回上升沿 `rising`；
  - 首次与上升沿同时成立时只输出 Error（告警优先于「本机参与了竞争」的 Info）；否则首次输出 Info；文案由 `skipDescriptors` 按实际 `stuckDivisor` 生成，字段含 `jobName` / `reason` / `expression` / `lockKey` / `lockTTL` / 可选 `lockPTTL` / `periodKey` / `hint`。
- 所有框架日志统一 `slog.Default()` 且自带 `"zckg", "zccron"`；`cronLogAdapter` 仅用于 `schedule` 里 per-job 的 `cron.Recover(cronLogAdapter{jobName, lockKey})` 的 panic 恢复日志，同样附带该属性与 `jobName` / `lockKey`（cron 自行调度的 Info 日志由 cron 默认 logger 丢弃，不会泄漏到标准库输出）。

## 6. 测试布局与门控

### 6.1 包内单测（`go test ./zccron`）

- 全部测试在 `package zccron` 内，可按需直接驱动未导出函数；共享脚手架集中在 `testhelpers_test.go`（`testRedisAddr` / `testRedis` / `newTestScheduler` / `newTestLocalScheduler` / `newTestJob` / `stalledLocker` / `logCapture` / `resetSkipState` / `resetFailure`）。
- 本地后端用例（`NewLocal`、`localMarker`、`zclock.LocalLock`）完全不碰 Redis；使用真实 Redis 的用例通过 `testRedis(t)` 建连，Redis 不可达时 `t.Skipf`，可用 `ZCCRON_TEST_REDIS_ADDR` 覆盖（默认 `127.0.0.1:6379`）。`testClient()` 构造客户端不做网络 IO，因此不依赖 Redis 的用例也可安全构造 `Scheduler`。
- `logger` 断言用 `captureLogs(t)` 替换 `slog.Default()`，在 `t.Cleanup` 恢复；断言按「恰好 N 条 + 级别 + 字段」检查，避免日志收敛状态被弱断言掩盖。
- 并发/时序相关用例（`TestRegisterConcurrentWithTriggers`、`TestStopAbortsTriggerStillInGate`、`TestTaskPanicIsRecovered` 等）使用真实定时或注入替身；需要精确等待阻塞位置的用例（如等待标记表互斥锁）用 `runtime.Stack` 确认 goroutine 阻塞点，不靠固定睡眠。

### 6.2 集成测试（`go test ./zccron/integration`，必须 Redis 可达）

- 独立包 `integration`，只经 `zccron` 导出 API 驱动真实调度器；文件职责见 `integration/doc.go`：
  - `harness_test.go`：真 Redis 守卫 `mustRedis`（不可达直接 `t.Fatal`，不跳过）、实例子进程配置/结果回收、`newPrefix`/`cleanPrefix`、日志收集、四种场景（`run` / `stop` / `outage` / `dynamic`）与 `TestInstanceWorker`。
  - `faultproxy_test.go`：本地 TCP 代理 `faultProxy`，按 RESP 命令类型（`lock` / `renew` / `delete` / `marker` / `pttl`）选择「转发」或「既不转发也不回包」，制造某一步 Redis 卡住的确定性现场。
  - `lifecycle_test.go`、`cross_process_test.go`、`dynamic_test.go`、`stop_test.go`、`failure_test.go`、`gate_test.go`、`ttl_test.go`、`skip_test.go`、`concurrency_test.go` 分别证明对外契约。
- 环境变量：
  - `ZCCRON_TEST_REDIS_ADDR`：Redis 地址，默认 `127.0.0.1:6379`；
  - `ZCCRON_IT_WORKER` / `ZCCRON_IT_RESULT`：测试二进制自身作为 helper 子进程（`-test.run=^TestInstanceWorker$`）的场景配置与结果标记；每个跨进程用例使用唯一 `newPrefix` 隔离 key 并在收尾清理。
- 集成测试**默认随 `go test ./...` 运行，Redis 不可达即失败而非跳过**：跳过会让「部署前没跑过集成测试」看起来像通过。跨进程场景包含真实耗时（秒级窗口与多进程启动），全量约 4 分钟。
- 端到端造不出/不外露的边界（见 `integration/doc.go`）：zclock `maxHold` 24h 硬编码无导出入口（与失锁共用 `ErrLockLost` 分支，由 `failure_test.go` 证明共用部分）；对外 API 无调用方取消触发 ctx 的入口（单测覆盖）。

### 6.3 文档示例校验（`docs_examples_compile_test.go`）

- 与 zclock 同一约定：`usage.md` 中的每个 `go` 代码块必须是自带 `package main`、`import`、`func main` 的完整程序，测试用 AST 检查全部块，再在仓库模块内用 `go build -overlay` 编译（临时目录产物，不落盘仓库）。
- `README.md`、`maintainers.md` 不允许出现 `go` 代码块；代码片段统一用 `text` 或 `shell` 块。`docs/README.md` 的最小示例同样使用 `text` 块。

```shell
docker run -d -p 6379:6379 --name zccron_test_redis redis:7-alpine
go test ./zccron -count=1                  # 包内单测（Redis 不可达时相关用例 Skip）
go test ./zccron/... -count=1              # 包内单测 + 集成测试（必须 Redis 可达）
go test -race ./zccron -count=1            # 竞态
go test ./zccron -coverprofile=/tmp/zccron.cover && go tool cover -func=/tmp/zccron.cover
```

当前无 fuzz 目标。包内单测 2026-12-29 实测语句覆盖率 94.7%（`integration` 为独立包，不计入该口径；以仓库 `README.md` 覆盖率表为准）。

## 7. 覆盖率与验证约定

- 修改 `zccron` 实现后重跑包内单测与 `go test ./zccron/...`；新增/修改的可执行分支必须被用例真实覆盖，不接受只验证「不报错」的弱断言。
- 关键分支用单点变异自检：例如把 `run.go` 的「先锁后标记」改成先标记后锁、把 `gateAborted` 的停止静默分支改成告警、把 `scheduleKey` 的 dom/dow 星标归一去掉、把 `lockPeriod` 扫描起点改回 `from`、把 `localMarker.claim` 的等锁后 ctx 复查删除，对应用例必须失败。
- 修改测试文件命名/门控/集成环境变量时同步更新本节与 `AGENTS.md`、`README.md`。

## 8. 变更清单

| 改动 | 同步项 |
|---|---|
| 公开 API、默认参数、Option、校验错误 | 对应源码注释、`docs/usage.md`（第 3 节与时间预算表）、`docs/maintainers.md`、对应单测、`README.md` / `AGENTS.md` |
| 闸门顺序、取消分类、任务 ctx 解耦、停止语义 | `doc.go` 与 `run.go` / `scheduler.go` 注释、`docs/usage.md` 4.1/4.5、`docs/maintainers.md` 第 3 节、`run_test.go` / `scheduler_stop_test.go` / `integration/gate_test.go` / `integration/stop_test.go` |
| `scheduleKey` 归一、周期桶/标记 key/TTL | `expression.go` / `period.go` 注释、`docs/usage.md` 4.2/4.4、`docs/maintainers.md` 第 4 节、`expression_test.go` / `period_test.go` / `run_test.go` / `integration/cross_process_test.go` |
| 锁 TTL 推导、参考时刻、扫描窗口、同名对齐/钉死 | `ttl.go` / `register.go` 注释、`docs/usage.md` 4.3、`docs/maintainers.md` 4.2、`ttl_test.go` / `register_test.go` / `integration/ttl_test.go` |
| 日志文案、字段、收敛状态机 | `skip.go` / `failure.go` / 各日志调用点、`docs/usage.md` 4.6、`docs/maintainers.md` 第 5 节、`skip_test.go` / `failure_test.go` / `run_test.go` / `integration/skip_test.go` / `integration/failure_test.go` |
| 测试门控、环境变量、文件布局 | `docs/maintainers.md` 第 6 节、`README.md` 测试章节、`AGENTS.md` 测试约定与集成环境 |
| 文档示例 | `docs/usage.md` 示例代码、`docs_examples_compile_test.go` |
| 覆盖率变化 | `README.md` 覆盖率表与实测日期 |

## 9. 关键不变量（改动前务必确认）

- 一次触发必须**先取任务锁（zclock）再写周期幂等标记**；未取到锁或取锁失败绝不能写标记；标记未认领或已存在绝不能执行任务体。
- 已认领周期的任务体 `ctx` 与闸门/调度停止解耦：只有失锁或持锁超限（`ErrLockLost`）才取消它；`StopScheduling` / `Stop` / 闸门预算到期 / 调用方取消都不得打断在跑任务。`Stop` 只等待在跑任务且在 `stopTimeout` 内有界返回。
- 停止只掐「还没开始的调度」：闸门阶段的取锁由 zclock 立刻掐断，周期标记/PTTL 在途调用可能等客户端超时；返回后停止/调用方取消一律静默（含 `claimed == false` 分支），预算到期才按 Redis 故障告警；不误清故障态。`gateAborted` 同时检查 `stopCtx` / `parent`，不依赖 `AfterFunc` 的异步取消时序。
- `StartScheduling` 只能成功一次，状态单向 `idle → started → stopped`；停止不可恢复，停止后 `Register` 与 `StartScheduling` 一律返回 `error`；`Unregister` 只阻止后续触发，不取消/不等待在飞任务。
- `New` 必须拒绝 `@every`（仅 `NewLocal` 允许）；`New` 必填非 nil Redis 客户端（含 typed nil）与 `keyPrefix`，`NewLocal` 必填 `keyPrefix`；构造/注册校验失败时不返回可用调度器、不注册任何条目。
- 判重以 `JobID` 为唯一条件；默认派生 `任务名|归一schedKey` 且跨实例/重启一致；不同自定义 `Job.ID` 可注册同名同调度条目，它们共享任务锁与周期标记。
- 同名任务共享任务锁 `<keyPrefix>:cjLock:<jobName>` 与锁 TTL 单元格；推导值取最短周期，`Job.LockTTL > 0` 整名钉死，同名多个不同固定值必须 `Register` 报错且一条不注册；增删条目时对同名全部条目重新对齐。
- 周期标记 key 用归一 `schedKey` 与 tick 桶号；等价表达式必须落到同一标记（`dom`/`dow` 星标与取满归一、时区参与 key）；`@every` 桶无法跨实例对齐。
- 锁 TTL 推导必须与启动时刻、主机本地时区无关：固定 UTC 参考时刻、前后窗口覆盖触发簇，推导值再 clamp 到 `[min,max]`；`Job.LockTTL` 与 `WithLockTTL` 的校验保证 TTL 不低于 `zclock.MinTTL`，不得把 panic 推迟到运行期。
- 单机后端 `zclock.LocalLock` 与 `localMarker` 都是进程级共享（按 keyPrefix/jobName 隔离）；`localMarker` 在等锁前后都要检查 ctx，TTL 到期清理不能遗漏。
- 日志统一 `slog.Default()` 并带 `"zckg", "zccron"`；panic 恢复日志额外带 `jobName` / `lockKey`；共享锁 Warn 按归一 `schedKey` 去重（等价写法不误报竞争）；跳过/故障状态按任务/成因隔离，首次与恢复各一条，稳态不得逐周期刷屏。
- 锁释放预算取 `zclock.ReleaseTimeout`（不写死更小值）；释放未确认只记 Warn 不重试，锁由 TTL 自然过期。
