# zctask 维护者文档

面向修改 `zctask` 实现的维护者。使用者文档见 [usage.md](usage.md)，完整设计与决策见 [README.md](README.md)。

## 文件职责索引

按 `README.md` 第 10 节落地，`doc.go` 内有同一份索引注释：

```text
queue.go      Queue 类型、New 与 Run 装配（只转发到各子系统）
lifecycle.go  生命周期状态机唯一 owner（new → running → stopped、注册期锁、确认准入与预算 ctx 原子登记）
task.go       Task/TaskHandler/TaskInfo、Permanent、EncodeJSON/DecodeJSON
config.go     Option/EnqueueOption、默认值与校验、时长→毫秒换算
keys.go       5 个固定 key、9 个固定字段后缀、<id>:<field> 拼接
scripts.go    9 个 Lua 的 go:embed 与 typed wrapper（脚本契约单一事实来源）
enqueue.go    Enqueue、任务 ID 生成、payload 软上限校验
handler.go    Handle 注册表与原型查表
scheduler.go  轮询循环、节拍、batch/maxBatchesPerTick 上限、clock seam
executor.go   单任务执行编排、并发槽位、Decode+Handle 整段 recover
shutdown.go   阶段 ① 排空、阶段 ② 强制取消与 W/C 收口
lease.go      看门狗续期、safeUntil、失租约判定、leaseSet
finalize.go   ack/fail 确认路径，使用 lifecycle 原子登记的独立 5s 预算 ctx
textutil.go   last_error 的 UTF-8 rune 边界截断纯函数
dead.go       DeadTask 类型、DeadTasks/ReplayDead/DeleteDead
errors.go     导出错误、MinLease、classify(stage, err) 分类纯函数
*Script.lua   9 个独立脚本，按脚本名拼 Script.lua
```

测试按 9.1「文件命名映射」一一对应；`scripts_fuzz_test.go` 放 Lua 差分 fuzz 与参考状态机，`testhelpers_test.go` 放 Redis 门控与 seam 替身，`docs_deviation_review_test.go` 锁死文档-代码一致性；`integration/` 是独立测试包。

## 改动脚本契约时的检查清单

1. `scripts.go` 的 wrapper 签名 ↔ `README.md` 6.2「返回值契约」「ARGV 契约」两表 ↔ 各 `*Script.lua` 的注释与命令参数，三者必须同时改。
2. `scripts_test.go` 的 `scriptContracts` 是两份表的可执行副本；`docs_deviation_review_test.go` 会读设计稿的 `text` 块、ARGV 契约表与 `go:embed` 文件名做结构校验，漏改会直接失败。
3. `keys.go` 的 `taskFieldSuffixes` 与 Lua 脚本内的 `FIELDS` 必须一致（9 项、同顺序）；`HDEL` 只按固定后缀拼 `<id>:<field>` 一次传入，禁止 `HKEYS`/`HSCAN`。
4. 需要 `now` 的脚本只在开头 `redis.call("TIME")` 取一次并全脚本复用；Go 侧时间值只传时长，不传绝对时间戳。
5. 新增源码文件必须同步补同名 `*_test.go`，不得出现按批次/覆盖率聚合的跨模块测试文件。

## 测试与验收

```shell
# 包内单测、Redis 门控集成、文档编译校验与偏离审查
go test -count=1 ./zctask/...

# 竞态检查（范围限定为 zctask，全量 -race 需先起 Redis 容器）
go test -race -count=1 ./zctask/...

# Lua 差分 fuzz 的 Redis 差分执行（默认只跑种子）
ZCTASK_ENGINE_FUZZ=1 go test ./zctask -run '^$' -fuzz '^FuzzScriptInvariants$' -fuzztime 30s

# 起测试用 Redis（服务端需 5.0+，推荐 7.x）
docker run -d -p 6379:6379 --name zclock_test_redis redis:7-alpine
```

`ZCTASK_TEST_REDIS_ADDR` 可覆盖默认 `127.0.0.1:6379`。`integration/` 的故障注入用例禁用 `t.Parallel()`、使用独立 `keyPrefix`，优先用本地 TCP 故障代理按命令类型注入，不对共用实例执行全局 `CLIENT PAUSE`。

端到端套件覆盖立即/延迟任务、退避重试、死信重放、错误分类、租约回收、并发上限、前缀隔离、跨进程消费，以及正常/超时停机和 ack/fail 确认超时；故障代理可按 EVAL 脚本内容定向挂起。真实 Redis Cluster 用例通过 `ZCTASK_TEST_REDIS_CLUSTER_ADDR`（逗号分隔节点地址）开启，未设置时跳过；`TestRedisServerVersionSupported` 会校验并记录当前服务端版本，Redis 5.x/7.x 兼容性矩阵需分别在对应版本环境运行本套件。

## 推荐巡检命令

初版不提供 metrics 接口，队列深度与滞后用下列命令观察，`keyPrefix` 需替换为实际前缀：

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
