# zccorn 使用指南

面向使用者：如何构造调度器、注册任务、控制生命周期，以及两道闸门、锁 TTL、周期幂等与日志分别保证什么、不保证什么。

## 1. 安装与依赖

```bash
go get github.com/buexplain/zckg
```

- Go 版本要求 1.27.0+。
- `New` 后端需要 go-redis v9 的 `redis.UniversalClient`（`*redis.Client`、`*redis.ClusterClient`，Sentinel 用 `NewFailoverClient` 返回的 `*redis.Client`）；
  `NewLocal` 后端不依赖 Redis，仅用于「确定只有一个进程在跑」的部署。
- 任务锁复用 `zckg/zclock`：Redis 后端用 `zclock.RedisLock`，单机后端用 `zclock.LocalLock`；锁的底层语义（看门狗续期、失锁判定、释放预算）见 [zclock/docs/usage.md](../../zclock/docs/usage.md)。

## 2. 快速上手

以下程序使用 Redis 后端注册一条每天 09:30 执行的任务，收到中断信号后两段式停止：

```go
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"time"

	"github.com/buexplain/zckg/zccorn"
	"github.com/redis/go-redis/v9"
)

func main() {
	client := redis.NewClient(&redis.Options{
		Addr:                  "127.0.0.1:6379",
		ContextTimeoutEnabled: true, // 建议开启：闸门阶段的周期标记 / PTTL 能及时响应取消
	})
	defer client.Close()

	scheduler, err := zccorn.New(client, "myapp") // keyPrefix 派生任务锁与周期标记 key
	if err != nil {
		slog.Default().Error("构造调度器失败", "error", err)
		os.Exit(1)
	}

	if _, err := scheduler.Register(zccorn.Job{
		Name:       "daily-report",
		Expression: "0 30 9 * * *", // 秒 分 时 日 月 周；5 字段与 @daily 等描述符同样支持
		Run: func(ctx context.Context) error {
			// 正常释放与调度停止不会取消此 ctx；只有失锁/持锁超限才以 ErrLockLost 取消
			select {
			case <-ctx.Done():
				return context.Cause(ctx)
			case <-time.After(100 * time.Millisecond):
				return nil
			}
		},
	}); err != nil {
		slog.Default().Error("注册任务失败", "error", err)
		os.Exit(1)
	}

	if err := scheduler.StartScheduling(); err != nil {
		slog.Default().Error("启动调度失败", "error", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	<-ctx.Done()

	scheduler.StopScheduling() // 立即返回：停止后续触发，不等待在跑任务
	scheduler.Stop()           // 等待在跑任务退出，最多 stopTimeout（默认 10s）
}
```

单进程部署改用进程内后端（无需 Redis）：

```text
scheduler, err := zccorn.NewLocal("myapp")
```

`NewLocal` 同样允许 `@every` 表达式；`New` 会在 `Register` 阶段拒绝 `@every`（见第 4.1 节）。

## 3. API 参考

### `func New(client redis.UniversalClient, keyPrefix string, opts ...Option) (*Scheduler, error)`

构造多实例部署用的调度器：任务锁走 `zclock.NewRedisLock`，周期幂等标记走 Redis `SETNX`。

- `client == nil`（含 typed nil，如 `var c *redis.Client`）返回 `error`（`zccorn: Redis 客户端为空`）；`keyPrefix == ""` 返回 `error`；Option 取值非法返回对应 `error`。
- 出错时不返回调度器，不做兜底：没有 `keyPrefix` 会让不同应用抢同一把锁。
- `keyPrefix` 同时派生任务锁 key 与周期标记 key：改名等于换了一把锁，滚动发布期间新旧实例互不互斥。
- 只接受触发点按绝对时间对齐的 cron 表达式（含 `@daily` 等描述符）；`@every` 在 `Register` 时被拒绝。

### `func NewLocal(keyPrefix string, opts ...Option) (*Scheduler, error)`

构造单机单进程部署用的调度器：任务锁用 `zclock.NewLocalLock`，周期幂等标记用进程内 map，不依赖 Redis。

- 互斥与周期幂等的作用域都是**整个进程**：同进程内同 `keyPrefix` 的两个调度器共享锁与标记（同一周期只执行一次）；不同 `keyPrefix` 互不相干。
- 进程重启后锁与标记一起失效；不跨进程互斥，多实例部署必须用 `New`。
- 允许 `@every`：单进程只有一个实例，每周期天然只执行一次。注意 `@every` 的周期桶号按执行时刻墙钟秒截断：同进程内两个注册时刻不同的 `NewLocal` 调度器虽共享同一套锁与标记命名空间，但不会共享 `@every` 的周期标记桶（任务锁仍互斥）。
- 不校验 Redis 客户端；`keyPrefix` 为空或 Option 非法时返回 `error`。

### `type Job struct`

| 字段 | 类型 | 说明 |
|---|---|---|
| `Name` | `string` | 任务名：派生任务锁 key 与日志字段。为空时 `Register` 返回 `error`。同一任务名下的多条表达式共用一把任务级锁 |
| `ID` | `JobID` | 自定义句柄，覆盖默认派生值；为空时用 `任务名\|归一schedKey`。判重以 `JobID` 为唯一条件，撞车返回 `ErrDuplicateJob` |
| `Expression` | `string` | cron 表达式：6 字段（秒起步）或 5 字段（分钟起步），支持 `@daily` 等描述符与 `TZ=` / `CRON_TZ=` 前缀。两侧空格会归一；为空返回 `zccorn: 定时表达式为空`；非法表达式返回解析错误 |
| `Run` | `func(ctx context.Context) error` | 执行体；为 `nil` 时 `Register` 返回 `error`。`ctx` 只随任务锁失锁或持锁超限以 `ErrLockLost` 取消；返回非 `nil` error 会记一条 Error 日志（因失锁中止时不再重复记「执行失败」） |
| `LockTTL` | `time.Duration` | 钉死该任务名的任务锁 TTL；`0` 表示按周期推导。非零时必须 `≥ zclock.MinTTL`（300ms），否则 `Register` 返回 `error`。同名任务任意一条指定即整名生效，指定了不同值则返回 `error` 且一条都不注册 |

`@every` 说明：它从注册时刻起算，各实例触发点错开、周期桶无法跨实例对齐；`New` 会在 `Register` 时返回 `error`，请改用等价 cron 表达式（如 `*/5 * * * * *`），或确认单进程后使用 `NewLocal`。

### `type JobID string` 与 `func NewJobID(name, expression string) (JobID, error)`

默认句柄由 `任务名 + "|" + 归一 schedKey` 派生：等价写法（5/6 字段、前导零、多余空格、`?` 与 `*`、别名/描述符、`MON`/`1`、`TZ=`/`CRON_TZ=`）得到同一个值，跨实例、跨重启一致。

- `NewJobID` 未注册时即可预先算出默认句柄，派生口径与 `Register` 同源。
- 任务名为空、表达式为空或非法时返回 `error`（与 `Register` 校验一致）。
- 不校验 `@every`：句柄派生与后端无关；`New` 仍会在 `Register` 时拒绝它。
- 默认句柄按任务身份确定，不是所有权凭证：移除后重新注册同一任务会拿回同一个值。自定义 `Job.ID` 的唯一性与世代由调用方管理。

### `func (s *Scheduler) Register(j Job) (JobID, error)`

注册一条定时任务并返回句柄。

- 停止（`StopScheduling` / `Stop`）之后返回 `error`（调度不可恢复，不能把任务挂进已停的调度器）。
- 任务名为空、执行体为 `nil`、表达式为空/非法、`Job.LockTTL` 非法、`JobID` 已被占用（`errors.Is(err, ErrDuplicateJob)`）、同名任务固定 TTL 冲突时返回 `error`，**此时一条都不注册**。
- 注册只挂条目、不触发：`StartScheduling` 之前不会执行；启动之后注册的任务立即按表达式调度。
- 同一任务名可有多条表达式：它们共用任务级锁，同时到点时竞争执行；新增使同名**不同调度**数增加的条目会记一条 Warn（等价写法归一后不算不同调度）。
- 同名任务的锁 TTL 取各条推导值的最小值，新增/移除条目时会对同名**全部**条目重新对齐；任意一条指定 `Job.LockTTL` 时整名改用该值。
- 并发：可与触发、其它 `Register` / `Unregister`、`StartScheduling` / `Stop` / `StopScheduling` 并发调用，内部串行。

### `func (s *Scheduler) Unregister(id JobID) bool`

移除一条由 `Register` 注册的任务，返回是否真的移除了。

- 句柄不存在或已被移除过返回 `false`，不改动任何条目。
- 只阻止后续触发：已经触发、正在执行的那一次不会被取消，也不会被等待；任务锁与周期标记照旧。
- 移除后同一任务名下的锁 TTL 按剩余条目重新对齐；一条都不剩时删除共享单元格，不影响已经在跑的触发。
- 并发：可与触发、其它 `Register` / `Unregister`、`StartScheduling` / `Stop` / `StopScheduling` 并发调用。

### `func (s *Scheduler) StartScheduling() error`

开始按表达式触发已注册任务。

- 只能调用一次：重复调用、停止之后调用一律返回 `error`，不会重复启动或复活已停止的调度。
- 不接管进程信号；调用方自行在退出编排中调用 `StopScheduling` / `Stop`。
- 并发：与 `Register` / `Unregister` / `Stop` 互斥；返回后调度器处于已启动状态。

### `func (s *Scheduler) StopScheduling()`

停止调度循环、不再触发新任务，**立即返回**。

- 在跑任务继续执行；需要等待它们收尾时再调用 `Stop`。
- 幂等；停止后调度不可恢复：再调用 `StartScheduling` 返回 `error`，`Register` 一律被拒绝。`StartScheduling` 之前调用同样把调度器置为已停止。
- 只掐「还没开始的调度」：cron 停止触发，卡在闸门阶段（取锁、认领周期标记、采样 PTTL）的触发放弃本次触发；取锁立刻返回，周期标记与 PTTL 的在途调用可能等到客户端自身超时才返回，返回后按停止分类（静默、不告警）。
- 已经在跑的任务不被取消：任务 ctx 只随失锁（或持锁超限）取消。

### `func (s *Scheduler) Stop()`

停止调度循环并等待在跑任务退出。

- 幂等：调度循环已停时只等在跑任务退出。等待受 `stopTimeout` 约束（默认 10s）：超时记一条 Error 并放弃等待，被放弃的任务锁由 TTL 过期自然释放。
- 不取消在跑任务：任务体是否尊重 ctx 是任务自己的事；库只保证不主动打断它，只有看门狗判失锁（或持锁超过最长时限）才中止任务。
- 并发：状态切换与 `Register` / `Unregister` 互斥；等待在跑任务期间不持调度器互斥锁，`Unregister` 不会被在跑任务拖住。

### `func (s *Scheduler) HasJobs() bool`

报告是否注册了定时任务（已注册条目数是否大于 0），供启动序列判断是否需要探测 Redis。被拒绝的注册不留痕迹；开始触发后已注册条目仍在，保持 `true`。

### Option

| Option | 默认值 | 说明 |
|---|---|---|
| `WithOwner(owner string)` | `<keyPrefix>/<pid>` | 写进周期幂等标记的值，只用于在 `redis-cli` 里看出「这个周期被谁认领了」，不参与互斥与幂等判定；`NewLocal` 的进程内标记不保留它。为空时构造返回 `error` |
| `WithLockTTL(min, max time.Duration, divisor int)` | `30s / 10min / 6` | 任务锁 TTL 推导口径：`clamp(周期/divisor, min, max)`。校验：`min > 0`、`max >= min`、`min >= zclock.MinTTL`、`divisor > 0` |
| `WithStuckPTTLDivisor(divisor int)` | `3` | 「持锁者已停止续期」判据：未抢到锁时采样 `lockPTTL < lockTTL/divisor` 才告警；必须 `> 0` |
| `WithStopTimeout(timeout time.Duration)` | `10s` | `Stop` 等待在跑任务退出的预算；必须 `> 0` |
| `WithGateTimeout(timeout time.Duration)` | `10s` | 闸门阶段（取锁、认领周期标记、采样 PTTL）的 ctx 预算；必须 `> 0`。任务体不受它约束 |

### 导出错误

| 名称 | 含义 |
|---|---|
| `ErrDuplicateJob` | `Register` 因 `JobID` 已被占用拒绝时返回的哨兵（经 `%w` 包裹，用 `errors.Is` 判断） |
| `ErrLockLost` | `zclock.ErrLockLost` 的别名；任务 ctx 因失锁或持锁超限被取消时，`context.Cause(ctx)` 返回它 |

## 4. 语义

### 4.1 两道闸门与单次触发

一次触发按固定顺序执行：

1. **闸门阶段**：检查调度停止信号；以 `gateTimeout` 为预算派生 `gateCtx`（调度停止会取消它）；每次触发构造一把全新的任务锁（`<keyPrefix>:cjLock:<jobName>`），调用 `AcquireWithError(gateCtx, 0)` 只试一次。
2. **取锁失败**：锁在别人手里（`false, nil`）说明 Redis 正常，清故障态并按 `lock_busy` 收敛跳过日志；Redis 故障（`err != nil`）按 `取锁` 阶段告警；若 `gateCtx` 因调度停止/预算到期被取消，按第 4.5 节分类。
3. **认领周期幂等标记**：取锁成功后立即挂上释放 defer（独立 ctx，预算 `zclock.ReleaseTimeout` = 11s，失败只记 Warn）；计算本周期标记 key，调用 `SETNX`（或进程内 map）认领。标记写入失败按 `周期标记` 阶段告警；标记已被认领则按 `period_claimed` 跳过。
4. **执行任务体**：锁与标记都成功后，任务 ctx 与闸门解耦，调用任务体；任务体返回 error 或失锁分别记录（见第 4.6 节）；结束后释放任务锁。

先锁后标记是硬约束：标记一旦写入就代表本周期已认领，若放在锁之前，抢不到锁的触发会白白消耗本周期，把本该由别的实例执行的 tick 吞掉。

周期幂等只对按绝对时间对齐的 cron 表达式成立；`New` 拒绝 `@every`，仅 `NewLocal` 允许。

### 4.2 JobID、判重与同名多表达式

- 判重以 `JobID` 为唯一条件，默认派生为 `任务名|归一schedKey`；等价表达式归一后命中同一 `JobID` 而返回 `ErrDuplicateJob`。
- 指定不同的自定义 `Job.ID` 可绕过按调度判重，注册同名同调度的多条条目；它们仍共用同一把任务锁与周期标记。
- 同一任务名下的多条不同调度共用一把任务级锁，同时到点时竞争执行——只保证不重叠，不保证都执行；新增一条不同调度会记一条共享锁 Warn（等价写法归一后不重复提示）。
- 同名任务的锁 TTL 统一对齐：各条按周期推导，取最小值（见第 4.3 节）；任意一条 `Job.LockTTL` 非零时整名改用钉死值；同名多个钉死值冲突时 `Register` 返回 `error` 且一条都不注册。

### 4.3 任务锁 TTL 推导与对齐

默认口径：`TTL = clamp(周期 / 6, 30s, 10min)`，周期取相邻两次触发的最短间隔。

- 周期推导从固定 UTC 参考时刻（2001-01-01 00:00 UTC）向前后各扫一个 8 天窗口（共 16 天），覆盖按星期/日期聚簇的短间隔，保证所有实例、每次重启与主机本地时区都算出同一个 TTL。
- 算不出触发点的表达式（如 2 月 31 日）周期退化为 1 分钟，默认 TTL 取下限 30 秒。
- 直觉示例：1 秒/1 分钟周期 → 30s（下限）；4 分钟周期 → 40s；10 分钟周期 → 1m40s；1 小时及以上 → 10min（上限）。
- 任务锁 TTL 不是任务最长运行时间（持锁期间 zclock 看门狗按 TTL/3 续期）；它同时决定崩溃后的停摆窗口与 Redis 抖动容忍度（连续 2 次续期失败即判失锁，能扛住的中断约 TTL/3）。
- 多实例下若同名任务在各实例注册的表达式集合不一致，推导出的 TTL 可能不同，会导致「持锁者已死」判据误报/漏报与停摆窗口不一致；用 `Job.LockTTL` 给任务名钉死统一值可消除该差异，但各实例仍须给同一个值（库无从校验跨实例一致性）。
- `Job.LockTTL` 与 `WithLockTTL` 的校验在构造/注册期完成（`≥ zclock.MinTTL`），避免把 zclock 的 TTL 下限 panic 推迟到第一次触发被 cron Recover 吞掉。

### 4.4 周期幂等标记

- 标记 key：`<keyPrefix>:cjLock:<jobName>:ran:<归一schedKey>:<桶号Unix>`。
- `<归一schedKey>` 由解析后的调度位图算出：等价写法归一（5/6 字段、前导零、空格、`?` 与 `*`、`MON`/`1`、描述符与等价 cron、`dom`/`dow` 星标与取满的 AND/OR 等价形态；时区参与 key，`TZ=` 与 `CRON_TZ=` 等价但无前缀的 `Local` 与显式时区不归一）。
- 桶号取 `(now - 桶宽, now]` 内最后一个 tick 的 Unix 秒（`lastTick`），而不是执行时刻的墙钟截断：同一 tick 的两个实例即使执行延迟、时钟有轻微偏斜，也命中同一个标记；延迟跨过墙钟桶终点不会误判为新周期。延迟超过一个完整桶宽后，窗口内已是下一个 tick，桶号随之归属到该 tick（避免把下一次执行误判成重复）；算不出 tick 时（如永不触发的表达式）退回 `now.Truncate(桶宽)`。
- 桶宽 `cronPeriod` 取未来 3 个触发间隔的最小值并 clamp 到 `[1s, 24h]`，算不出触发点时退化为 1 分钟；标记 TTL 取 `2 × 桶宽`，覆盖同一周期实例晚到（桶号本身已带 tick，跨 tick 不会误合并）。
- Redis 后端用 `SETNX key owner ttl` 原子认领，key 到期由 Redis 自动删除；单机后端用进程内 map，每次认领顺手清理过期 key，等锁期间 ctx 被取消时会在拿到锁后复查并返回错误、不写入标记。
- 单机后端的 owner 不保留（进程内无处可查），作用域为整个进程（同 `keyPrefix` 的 `NewLocal` 调度器共享）。
- 周期幂等不能替代任务内业务幂等：崩溃/停机/释放失败后，同一周期可能由其他实例补上。

### 4.5 生命周期与停止

调度器状态单向推进：`idle → started → stopped`。

- `Register` 只挂条目、不触发；`StartScheduling` 开始触发且只能成功一次；停止（`StopScheduling` / `Stop`，或启动前调用）后状态为 `stopped`，此后 `StartScheduling` 与 `Register` 一律返回 `error`；`Unregister` 仍可调用。
- `StopScheduling` 停止 cron 触发并立即返回；`Stop` 在停止后等待在跑任务退出，最多 `stopTimeout`，超时记 Error 并放弃等待（任务锁由 TTL 自然过期）。
- 停止只掐「还没开始的调度」：闸门阶段（取锁、认领周期标记、采样 PTTL）的触发放弃本次触发，不告警、不打跳过日志；取锁由 zclock 按 ctx 立刻掐断，周期标记与 PTTL 的在途调用可能等待客户端自身超时（取决于 `ContextTimeoutEnabled` 等客户端配置），返回后仍按停止分类为静默。
- 一旦周期被认领进入任务体，任务 ctx 与闸门/停止解耦：`StopScheduling`、`Stop`、闸门预算到期、调用方取消都不打断任务，只有任务锁失锁（含持锁超过 zclock 最长时限 24h）才以 `ErrLockLost` 取消。
- `Unregister` 只阻止后续触发，不取消也不等待已经在跑的触发；被移除条目的锁 TTL 会按剩余条目重新对齐。

### 4.6 日志与收敛

统一使用 `slog.Default()`，框架自身日志携带 `"zckg", "zccorn"` 属性；日志 message 不再重复 `zccorn: ` 模块前缀（模块由属性辨识），返回值里的 error 字符串仍以 `zccorn: ` 开头。设计目标是避免多实例稳态与 Redis 故障时刷屏：

**跳过日志**（每任务每成因独立状态，首次 Info 一次，进程重启才重置）：

| 场景 | 级别 | 行为 |
|---|---|---|
| 未抢到任务锁（`lock_busy`） | INFO | 每任务首次记一条「跳过本次触发」；之后静默 |
| 未抢到任务锁且持锁者疑似已停止续期 | ERROR | 采样 `lockPTTL` 低于 `lockTTL / stuckDivisor` 时，在「健康 → 濒死」上升沿告警一次；首次跳过即濒死时只报 Error；拿不到 PTTL 不更新状态、不告警；恢复或换手后可再次告警 |
| 本周期已被认领（`period_claimed`） | INFO | 每任务首次记一条「跳过本次触发」；永不告警，也不采样 PTTL |

**Redis 故障日志**（每任务共用一份故障态，取锁与周期标记两个入口共用）：

| 场景 | 级别 | 行为 |
|---|---|---|
| 首次进入故障态（取锁或周期标记阶段） | ERROR | 记录任务名、阶段、表达式、key、起始时间与原始错误；持续故障不重复告警、不刷新起点 |
| 恢复正常 | INFO | 取锁成功且周期标记成功，或锁在别人手里/标记已被认领（都证明 Redis 可达）时补一条恢复日志，带首次失败阶段与停摆时长 |

**其他日志**：

| 级别 | 场景 |
|---|---|
| INFO | 任务注册/移除、同名任务共享锁提示后的 TTL 对齐（最短周期或 `Job.LockTTL` 钉死）、调度启动/停止、`Stop` 正常结束 |
| WARN | 同一任务挂有多条不同调度（等价写法归一后不算）、释放任务锁未获确认（锁将在 TTL 后自然释放） |
| ERROR | 任务体返回 error（非失锁原因）、任务体 panic 被 cron Recover 捕获（附 `jobName`/`lockKey`/panic 值与栈）、任务锁失锁/持锁超限导致执行中止、`Stop` 等待超时 |

### 4.7 时间预算

| 项目 | 默认值 / 口径 |
|---|---|
| 任务锁 TTL | `clamp(最短触发间隔/6, 30s, 10min)`；`Job.LockTTL` 或 `WithLockTTL` 可覆盖 |
| 任务锁 TTL 推导扫描 | 固定 UTC 参考时刻向前后各 8 天（共 16 天）；算不出触发点退化为 1 分钟周期 |
| 闸门阶段预算 `gateTimeout` | 10s（取锁 + 周期标记 + 采样 PTTL 共用） |
| 停机等待预算 `stopTimeout` | 10s（`Stop` 等待在跑任务） |
| 释放任务锁 ctx 预算 | `zclock.ReleaseTimeout`（11s = 等看门狗退出 ≤6s + 删除 ≤5s） |
| 周期标记桶宽 | 未来 3 个间隔最小值，clamp 到 `[1s, 24h]`；无触发点退化为 1 分钟 |
| 周期标记 TTL | `2 × 桶宽` |
| 任务锁续期 / 失锁判定 | 由 zclock 负责：TTL/3 续期、最长持锁 24h、连续 2 次续期失败失锁 |

### 4.8 正确用法与反模式

| 正确 | 反模式 | 后果 |
|---|---|---|
| 多实例使用相同 `keyPrefix`，并把同一批任务注册到所有实例 | 滚动发布改了 `keyPrefix` | 新旧实例锁与标记都不同，滚动期同一任务会双跑 |
| 任务体尊重 `ctx.Done()` 并把 `ErrLockLost` 视为停止写入信号 | 忽略任务 ctx 继续写 | 失锁后旧实例仍在写，与新持有者双跑 |
| 业务副作用自带幂等键 | 依赖 zccorn 保证 exactly-once | 持锁进程崩溃、TTL 过期或释放失败后接管者会再次执行 |
| 多实例部署用 `New`；`NewLocal` 仅限单进程 | 多实例进程各自 `NewLocal` | 每个进程各跑各的，同一任务同一周期重复执行 |
| 多实例需要每实例各自计时时显式选单机后端或用独立任务 | 用 `New` 注册 `@every` | 注册期返回 error；不要绕过改用错表达式 |
| 各实例注册集合不一致时用 `Job.LockTTL` 钉死该任务名 | 依赖各实例从不同表达式集合对齐出相同 TTL | 锁 TTL 分歧导致「持锁者已死」判据误报/漏报 |
| 优雅退出先 `StopScheduling` 再 `Stop`，给 `Stop` 预留足够预算 | 在任务体内部调用 `Stop` | Stop 等待的任务包含自己，只能等满 `stopTimeout` 并记 Error |
| 跨时区部署在各实例统一使用 `TZ=` 前缀 | 一部分实例用无前缀（`Local`）一部分用显式时区 | 标记 key 不归一，同一周期被各执行一次 |
| 用 `Unregister` 只停止后续触发，按需另行等待在跑任务 | 以为 `Unregister` 会取消在跑任务 | 在跑任务继续执行；需要收尾时用 `Stop` |
| 不手工删除/覆盖锁与标记 key | 业务代码清理相同命名空间 | 删除锁等于让持有者失锁，删除标记会让同一周期重复执行 |

### 4.9 Redis 客户端配置建议

- 建议开启 `ContextTimeoutEnabled: true`：闸门阶段的周期标记 `SETNX` 与 `PTTL` 是直接走客户端的调用，开启后 `gateTimeout` / 停止信号能及时截断在途调用；不开启时在途调用要等客户端自身超时，返回后再按预算到期或停止分类。
- 客户端可被多个调度器/锁实例共享（并发安全）；`New` 只做非 `nil` 校验（含 typed nil），不主动 Ping Redis。
- 任务锁与周期标记都依赖 Redis 的原子写入（Lua 脚本、`SETNX`）；Redis 重启或键被淘汰会导致失锁、当前周期标记丢失，旧持有者会收到 `ErrLockLost`。
- 不要对任务锁与标记 key 使用会被业务代码主动删除/覆盖的命名空间。

### 4.10 FAQ

**为什么任务没有执行？**
多实例稳态下先看跳过日志：`lock_busy` 说明锁在别的实例手里，`period_claimed` 说明本周期已被别的实例/表达式认领；若出现 `本次未执行（Redis 不可用？）` 则检查 Redis 连通性与闸门预算；确认表达式是否永不触发（如 2 月 31 日）。

**任务 ctx 为什么被取消？**
只有任务锁失锁或持锁超过 zclock 最长时限（24h）才以 `ErrLockLost` 取消；正常 `Release`、`StopScheduling`、`Stop` 不取消在跑任务 ctx。

**`Release` 失败会怎样？**
任务结束时的释放若未获确认，调度器只记一条 Warn 不重试，任务锁按 TTL 自然过期；期间同任务其它触发会因 `lock_busy` 跳过。

**`Stop` 超时了怎么办？**
说明有任务卡在不感知 ctx 的调用上；`Stop` 返回后该任务仍在运行，其锁由 TTL 过期自然释放。调用方需要自行缩短任务阻塞调用或接受放弃等待。

**为什么 `@every` 在 `New` 下注册失败？**
`@every` 从各实例注册时刻起算、触发点错开，周期桶无法跨实例对齐；请改用 cron 表达式，或确认单进程后使用 `NewLocal`。

**怎么保证同一周期只执行一次？**
使用 `New` + 所有实例相同的 `keyPrefix` + 绝对时间对齐的 cron 表达式 + 一致的 `Job.LockTTL`（跨实例注册集合不一致时），并接受库只提供 at-most-one 而非跨崩溃的 exactly-once：业务副作用仍需幂等。

**同名任务挂多条表达式会怎样？**
共用一把任务级锁，同时到点时通常只有一条抢到执行；锁 TTL 自动对齐到最短周期（或 `Job.LockTTL` 钉死值），新增一条不同调度会记共享锁 Warn。
