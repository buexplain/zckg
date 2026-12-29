# AGENTS.md

本文件面向在本仓库工作的 AI 编码代理（及新加入的开发者），说明项目结构、构建测试方式与必须遵守的开发约定。

## 项目概述

`zckg`（模块路径 `github.com/buexplain/zckg`）是一个 Go 工具库集合，采用**模块化架构**，八个模块相互独立、无循环依赖：

| 模块 | 职责 | 核心文件 |
|---|---|---|
| `zcconfig` | 配置加载与读取：`.env` 文件（Env 通道，值按解析后的文本存储、类型由读取方决定）+ 业务配置树（Config 通道），泛型读取，另提供 `DBConfig` DSN 生成 | `config.go`、`cast.go`、`env.go`、`dbConfig.go` |
| `zcdb` | 数据库访问：Builder 查询构造器（MySQL / PostgreSQL / SQLite 三方言）、主从连接池、读写分离、事务、Schema 元数据 | `builder_*.go`、`grammar.go`、`{mysql,postgres,sqlite}_grammar.go`、`{mysql,postgres,sqlite}_schema.go`、`pool.go`、`db_dao.go`、`schema_inspector.go` |
| `zchttp` | HTTP 框架：路由（基数树，静态段 + 参数段 + 通配尾段同树）、反射式参数绑定与校验、中间件、OpenAPI 生成 | `httpEngine.go`、`router.go`、`router_trie.go`、`binding.go`、`validate.go`、`meta.go`、`openapi.go` |
| `zcmodel` | 数据库模型代码生成：输入表结构，输出 Entity/DO 结构体与互转方法的 Go 源码，支持 AST 增量再生成 | `generate.go`、`build.go`、`columnTypeToGoType.go` |
| `zcquit` | 优雅退出：全局可取消上下文 + 信号监听 + 分级清理 handler | `quit.go` |
| `zclock` | 租约锁：`RedisLock` 基于 Redis 的 Lua 脚本原子校验 token，另有单机单进程实现 `LocalLock`；看门狗按 TTL/3 续期，失锁以 `ErrLockLost` 取消任务 ctx | `redisLock.go`、`localLock.go`、`locker.go`、`lockScript.lua`、`renewScript.lua`、`delScript.lua` |
| `zccorn` | 定时任务调度：基于 `robfig/cron` 表达式的多实例周期幂等调度，任务级单飞任务锁（`zclock`）与周期幂等标记（Redis `SETNX` / 进程内 map）两道闸门，失锁以 `ErrLockLost` 取消任务 ctx，支持运行期注册/移除与两段式停止 | `scheduler.go`、`register.go`、`expression.go`、`run.go`、`ttl.go`、`period.go`、`config.go` |
| `zctask` | 异步任务队列：固定 5 个 key + 单 HASH，9 个 Lua 脚本原子完成状态迁移，延迟/重试/死信/租约看门狗/优雅停机 | `queue.go`、`lifecycle.go`、`scripts.go`、`scheduler.go`、`executor.go`、`shutdown.go`、`lease.go`、`finalize.go`、`dead.go`、`*Script.lua` |

- Go 版本：**1.27.0**（见 `go.mod`）
- 依赖管理：Go Modules，添加依赖后运行 `go mod tidy`
- 许可证：Apache-2.0

## 构建与测试命令

```shell
# 构建全部包
go build ./...

# 运行全部测试（集成测试在数据库或 Redis 不可达时自动 Skip，不会失败）
go test ./...

# 只跑某个模块
go test ./zcdb/...

# 静态检查
go vet ./...
gofmt -l .   # 输出应为空
```

### 集成测试环境

- 集成测试**内置门控**：目标数据库不可达时 `t.Skip`，保证无数据库环境下 `go test ./...` 不误报。
- SQLite 集成测试使用纯 Go 驱动 `modernc.org/sqlite`，无需外部环境。
- 需要真实 MySQL / PostgreSQL 时（DSN 硬编码于测试文件中）：

```shell
docker run -d -p 3306:3306 -e MYSQL_ROOT_PASSWORD=root --name zcdb_test_mysql mysql:8.4
docker run -d --name zcdb_test_postgres -e POSTGRES_PASSWORD=root -p 5432:5432 postgres:15
```

- zclock 集成测试默认连接 `127.0.0.1:6379`（`REDIS_LOCK_TEST_ADDR` 可覆盖），TCP 不可达时 `t.Skip`，端口可达后的建连/Ping 失败一律 `Fatal`；`TestBusinessRedisEvictionAndRestart/restart` 额外依赖本地 docker 与本地已有的 Redis 镜像（`REDIS_LOCK_RESTART_IMAGE` 指定，未设置时依次探测 `redis:latest`、`redis:7-alpine`，不自动拉取），缺失时 `Skip`；`CLIENT PAUSE` 用例要求独占的测试 Redis 实例。
- zccorn 包内单测（`zccorn/`）中依赖真实 Redis 的用例不可达时 `t.Skip`，统一用 `ZCCORN_TEST_REDIS_ADDR`（默认 `127.0.0.1:6379`）；`zccorn/integration` 集成测试**必须 Redis 可达，不可达直接 `Fatal` 不跳过**，跨进程用例用测试二进制自身作 helper 子进程（`ZCCORN_IT_WORKER` / `ZCCORN_IT_RESULT`），并用本地 TCP 故障代理按命令类型注入挂起。
- zctask 包内 Redis 集成用例与 `zctask/integration` 均用 `ZCTASK_TEST_REDIS_ADDR`（默认 `127.0.0.1:6379`），TCP 不可达 `t.Skip`、连通后的错误一律视为真实失败；要求 **Redis 5.0+（推荐 7.x）**，因 Lua 脚本在 `TIME` 后继续写命令依赖 effects replication。Lua 差分 fuzz 的 Redis 差分执行由 `ZCTASK_ENGINE_FUZZ=1` 开启，普通 `go test` 只跑种子；`zctask/integration/faultproxy_test.go` 按命令类型注入延迟，故障注入用例禁 `t.Parallel()` 且用独立 `keyPrefix`，不对共用实例执行全局 `CLIENT PAUSE`。

```shell
docker run -d -p 6379:6379 --name zclock_test_redis redis:7-alpine
```

### 测试文件命名约定

**核心原则（必须遵守）**：测试文件与其内的测试用例必须按**被测源码模块**划分——`zchttp/binding_test.go` 只测 `binding.go`，`zcdb/builder_where_mysql_integration_test.go` 只测 `where` 功能在 MySQL 方言下的行为。新测试用例直接归入对应模块的既有测试文件，**禁止新建按覆盖率批次/历史目的聚合的跨模块测试文件**（如 `cov2_*`、`coverage_extra_*`——此类历史遗留文件已全部归位到各模块，新增用例不得重犯）。

| 文件名模式 | 含义 |
|---|---|
| `{源码模块}_test.go` | 标准测试：文件名与被测源码文件同名前缀（如 `binding_test.go` ↔ `binding.go`） |
| `*_unit_test.go` | 纯单元测试，不依赖外部资源 |
| `*_mysql_integration_test.go` / `*_postgres_integration_test.go` / `*_sqlite_integration_test.go` | 按数据库方言拆分的集成测试 |
| `{模块}_extra_test.go` / `{模块}_extra_unit_test.go` | 同一被测模块内的扩展/边界用例（允许；不得跨模块聚合） |
| `*_regression_test.go` | 回归锁死测试（如 zchttp `recursion_regression_test.go`） |
| `{源码模块}_fuzz_test.go` / `{功能}_fuzz_test.go` | 模糊测试：zcdb 按被测源码/功能独立成文件（如 `builder_compile_fuzz_test.go`）；zclock 按源码拆分为 `redisLock_fuzz_test.go`（RedisLock 与共享预算函数）与 `localLock_fuzz_test.go`（LocalLock）；zchttp、zcmodel 的 `Fuzz*` 就近放入对应模块测试文件。种子、不变量与探索命令写在同文件注释中 |
| `docs_examples_compile_test.go` | 文档示例代码的编译级校验（各模块均有） |
| `docs_deviation_review_test.go` | 文档-代码偏离审查的回归锁死测试（zcdb、zchttp） |

**各模块布局**：

- **zcdb**：Builder 相关按「功能 × 方言 × 类型」镜像组织，命名 `builder_{功能}_{方言}_{类型}_test.go`（功能 = select / where / join / order / group / exec / query / cursor / compile；方言 = mysql / postgres / sqlite；类型 = unit / integration）。三方言缺失的 unit 占位文件（仅含 package 声明与说明注释）是刻意预留的骨架，保持不动。跨方言共享用例集中在 `cross_dialect_integration_test.go`（共享主体）+ `cross_dialect_{mysql,postgres,sqlite}_integration_test.go`（方言执行入口）；方言特有用例必须放回对应 `builder_{功能}_{方言}_integration_test.go`，不得留在入口文件。建连/建表等共享基础设施放 `testhelpers_{mysql,postgres,sqlite}_test.go`。
- **zcdb（SchemaInspector 例外族）**：非 Builder 功能族的用例按被测源码归集——`schema_inspector_test.go` 放单元/接口契约用例，`schema_inspector_{mysql,postgres,sqlite}_integration_test.go` 放三方言集成用例（`schema_inspector.go` + `{mysql,postgres,sqlite}_schema.go`），**不混入** `builder_*_test.go`。
- **zcdb（fuzz）**：fuzz 目标按被测源码/功能命名 `*_fuzz_test.go`；种子、不变量与探索命令写在同文件注释中。
- **zchttp / zcconfig / zcmodel / zcquit**：按被测源码文件一一对应命名（如 `binding_test.go`、`validate_test.go`、`openapi_test.go`、`httpEngine_test.go`、`cast_test.go`、`quit_test.go`），新用例就近加入对应文件。跨测试文件共享的请求执行/建连等 helper 放 `testhelpers_test.go`。
- **zclock**：被测源码为 `redisLock.go`、`localLock.go` 与 `locker.go`，按功能拆分为 `redisLock_test.go`（取锁主流程与重复取锁）、`redisLock_{eval,hold,renew,release,deadlock,pttl}_test.go`、`redisLock_business_test.go`（跨进程业务语义）、`localLock_test.go`（单机单进程实现）、`localLock_business_test.go`（单机进程内业务语义，不依赖 Redis 与子进程）与 `locker_test.go`（`Locker` 接口），fuzz 目标按源码拆分集中放 `redisLock_fuzz_test.go` 与 `localLock_fuzz_test.go`；建连门控、脚本替身、日志捕获与收尾释放等共享基础设施放 `testhelpers_test.go`。文档示例的编译级校验放 `docs_examples_compile_test.go`（`usage.md` 的 go 块必须是完整程序，索引与维护者文档的片段用 text 块）。
- **zctask**：按 10 节落地文件一一对应命名（`queue_test.go`、`lifecycle_test.go`、`task_test.go`、`config_test.go`、`keys_test.go`、`scripts_test.go`、`enqueue_test.go`、`handler_test.go`、`scheduler_test.go`、`executor_test.go`、`shutdown_test.go`、`lease_test.go`、`finalize_test.go`、`textutil_test.go`、`dead_test.go`、`errors_test.go`），`scripts_fuzz_test.go` 放 Lua 差分 fuzz 与进程内参考状态机，共享门控/seam 替身放 `testhelpers_test.go`，`scripts_test.go` 的 `scriptContracts` 做脚本契约静态校验；集成测试是独立包 `integration/`，`harness_test.go` 放真 Redis 守卫与命令计数、`faultproxy_test.go` 按命令类型注入延迟，其余按主题拆分（`zcquit` 引用属测试依赖）。
- **zccorn**：按被测源码一一对应命名（`config_test.go`、`expression_test.go`、`failure_test.go`、`lock_test.go`、`new_test.go`、`period_test.go`、`register_test.go`、`run_test.go`、`scheduler_test.go`、`scheduler_stop_test.go`、`skip_test.go`、`store_local_test.go`、`ttl_test.go`），共享脚手架放 `testhelpers_test.go`；集成测试是独立包 `integration/`，`harness_test.go` 放真 Redis 守卫、子进程与四种场景脚手架，`faultproxy_test.go` 按命令类型制造挂起现场，其余按主题拆分；文档示例的编译级校验放 `docs_examples_compile_test.go`（`usage.md` 的 go 块必须是完整程序，索引/维护者文档片段用 text/shell 块）。

## 测试用例质量要求

**元规则**：新增或修改测试前，先判断用例属于以下哪个维度，再对照对应条目执行；若与既有测试文件的写法冲突，**以既有写法为准**，违反时必须在提交说明（commit message 或 PR 描述）中注明冲突点与理由。

以下六点适用于全部模块的测试编写与审查（第 6 点为 zcdb 专项）：

1. **测试独立性**
  - **文件隔离**：产出文件的测试使用 `t.TempDir()`，禁止依赖仓库固定目录或其他测试的副作用；每个子测试自行写入完整初始内容，单独运行时具备完整前置条件。权限类测试用 `t.Cleanup` 恢复，平台不支持时明确 `t.Skip`。
  - **数据库隔离**：集成测试各自独立建连（统一通过 `open*DAO(t)` helper），不共享 `DBDao`、事务或连接状态；建表前先 `DROP TABLE IF EXISTS`；启用 `t.Parallel()` 时采用唯一数据库/schema/表名。外部数据库不可达时 `t.Skip`（消息含数据库类型和原始错误），连接成功后的失败一律视为真实错误，纯 Go 驱动（SQLite）的代码缺陷不得降级跳过。
  - **共享数据只读**：包级 map/slice 在测试中仅查找与遍历；helper（如 `testColumns()`）每次返回全新值，不复用包级可变数据。若结构体未来新增 map/slice/指针字段，应重新审查是否需要深拷贝。

2. **测试有效验证**
  - **断言精度匹配语义**：对结构体字段使用字段名+类型+完整 tag 的行级正则（含 `\s+` 边界），对方法使用完整签名，对 import 使用 `ast.ImportSpec` 或完整 import 行。避免 `strings.Contains` 短串在错误位置误命中（如 `"ID"` 命中 `"UserID"`、`"int"` 命中 `"int64"`）。"不得出现"类断言同样需要边界精度。
  - **主流程与增量再生成完整验证**：不仅验证"调用不报错"，还验证目标文件存在、包名、必要 import、全部字段及 tag、方法签名与**完整方法体**（不只签名）、每个字段的转换语句。增量再生成需确认用户手写方法体保留、旧结构被替换、新字段位置正确、转换方法同步更新、生成声明各只有一份；结果至少经 `parser.ParseFile`，含别名 import 的场景应排除编译级错误。
  - **映射完整性**：类型映射测试覆盖当前映射表的全部方言键（含多词类型、长度/精度、大小写、`unsigned`、时区后缀），对照 DDL、期望 map、源码映射表确认键集合一致；按 Go 结果类别覆盖主要类型（整型/浮点/布尔/字符串/时间/字节/未知）。
  - **原子写入验证**：失败阶段准确，且失败后上下文完整——目标目录/文件未被改变、无临时文件残留、不存在的目录未被隐式创建、语法校验失败时目标文件不落盘。
  - **覆盖率真实性**：包级覆盖率数字高不等于新增代码被验证。功能提交后把非测试文件新增/修改的每一行映射到 `go tool cover` profile 的 block，确认没有 `count=0` 的可执行行；关键分支用 `go test -overlay` 注入单点变异，确认对应用例真的失败。测试重排/搬迁后必须重跑覆盖率并逐函数比对，下降要归因到具体分支再决定补不补。
  - **差分与契约测试**：框架代码优先用独立权威做 oracle（`encoding/json`/`net/url`/`mime/multipart`、线性参考路由匹配器、`kin-openapi`、真实数据库引擎），不要手写与实现同源的期望；oracle 自身也会出错，fuzz/差分报错先分流「实现错」还是「oracle 错」，再补定向回归。
  - **模糊测试**：fuzz 目标必须配差分 oracle 或明确不变量，不能只断言不 panic；输入空间不得越过文档声明的可信边界；发现的失败语料留在 `testdata/fuzz` 作永久回归种子；普通 `go test` 只跑种子与已存语料，探索需单独 `-fuzz`。优先纯函数目标，文件 I/O 与外部引擎目标要设输入上限或门控。
  - **断言必须能失败**：新增回归用例要用变异或反向实现自检「实现退化 → 用例必失败」；避免空转断言（断言全在循环内却不先校验条数）和弱于声明的断言。

3. **断言与错误处理**
  - **错误路径断言**：除 `err != nil` 外，验证错误消息包含关键信息或用 `errors.Is` 匹配哨兵错误；生成失败测试检查目标文件未创建，若从已有文件开始则检查原内容逐字节未变化。
  - **I/O 错误全部处理**：测试中所有 `os.ReadFile`/`os.WriteFile`/`os.OpenFile`/`Close`/`os.Stat`/`os.ReadDir` 返回的 error 必须显式处理，禁止 `_ =` 忽略。读失败属前置失败应用 `t.Fatalf` 终止；`t.Cleanup` 中故意忽略的错误需登记原因。
  - **正则安全**：动态拼接字段名/列名/类型时用 `regexp.QuoteMeta`；静态正则可用 `regexp.MustCompile`；返回 `(bool, error)` 的 API 必须检查 error；正则必须带字段/空白/行边界。
  - **校验层级区分**：区分 `go/parser` 可解析、`go/format` 可格式化、Go 编译通过三个层级。声称"可编译"必须在独立临时 package 中执行编译级验证；特殊字符转义断言应从 AST 提取 tag 并通过语义 API（如 `reflect.StructTag.Get`）验证还原，不能只检查源码字符串片段。

4. **代码复用**
  - **抽取 helper**：重复的 setup/断言模式抽取为辅助函数（如 `assertContains`/`assertNotContains`/`writeAndVerify`），helper 必须调用 `t.Helper()`，失败信息包含缺失片段与截断后的实际内容。权限测试、平台分支等语义特殊场景不强求合并。
  - **集中建连**：集成测试统一通过 `open*DAO(t)` helper 建连，不存在散落的 DSN、`NewPool` 或 `NewDBDao` 重复逻辑；helper 统一调用 `t.Helper()`、注册关闭 cleanup、执行连通性检查。
  - **table-driven + `t.Run`**：同质测试（枚举映射、命名风格、输入校验等）优先使用 table-driven，每个子用例通过 `t.Run` 输出可定位名称；长流程回归测试（AST 混合声明、权限失败等）保留独立函数，避免大表驱动掩盖测试意图与失败阶段。
  - **断言精度优先**：对关键结构、字段和 import，优先使用 AST 或行级正则，不因有 helper 而扩大宽松子串断言的使用范围。

5. **注释与实现同步**
  - **注释覆盖**：每个 `Test*` 函数必须有说明其验证行为的注释。普通枚举表驱动可接受简短注释；AST 保留、路径安全、原子写入、跨平台跳过、历史回归测试的注释必须说明触发条件与锁死语义。
  - **注释-断言一致**：注释所描述的断言范围、错误分支、平台条件必须与实际代码一致（注释声称"保留用户方法体"则断言不能只检查签名；声称"覆盖全部存储类型"则 DDL、期望 map 和映射表键集合必须一致）。注释收窄或断言增强应同步进行。
  - **边界测试注释**：必须指出覆盖的具体错误阶段（如"`os.Stat` 返回非 NotExist 错误时直接上报"、"`CreateTemp` 阶段失败"），不能仅写"测试失败情况"而无法判断覆盖价值；不能声称覆盖实际未进入的分支。
  - **集成测试前置说明**：注释应包含环境依赖（本地数据库/内存 SQLite）、默认 DSN、不可达时的跳过行为、Docker 启动命令；配置变更时同步更新注释。
  - **易过时标识**：引用具体实现细节的注释（gofmt 对齐规则、AST Spec 粒度、别名 import 判重、命名风格转换规则等）应逐项与源码核对；历史回归编号若已无追踪上下文，改写为直接描述回归风险；"代表性覆盖"不得误写为"全覆盖"。

6. **注释注入（zcdb 专项）**
  - 只要测试通过 Builder 构造 SQL，就必须让产物携带统一测试注释：DAO 路径由 `open*TestDB` helper 的第五参数注入，语法路径统一用 `newTestBuilder` 而非 `NewBuilder`。目的是让整套测试顺带验证 `Comment` 不干扰既有行为。
  - 测试目标不是注释本身时**无须断言注释**：`assertSQL` 容忍固定后缀，未走该 helper 的本地比较先 `stripTestComment` 再比对正文。注释被插错位置、重复追加或泄漏进子查询仍会导致正文不一致而失败。
  - 注释专项用例（`TestNormalizeSQLComment`、`TestBuilder_Comment*`、`*Compile_SQLComment*`、`crossDialectComment*` 等）不得使用 `newTestBuilder`，也不得注入 DAO 默认注释，其断言必须精确相等（不走容忍规则），否则会掩盖注释状态缺陷。

## 文档约定

每个模块都有 `docs/` 目录，文档与代码同等重要：

- 模块主文档：
  - `zcconfig/docs/README.md`（索引 + 总览；分主题：`env.md`、`config.md`、`cast.md`、`db-config.md`、`errors.md`、`internals.md`、`conventions.md`；`zcconfig.md` 为兼容入口）
  - `zcdb/docs/README.md`（入口 + 文档地图；分层：`getting-started.md`、`concepts/`、`reference/`、`how-to/`、`migration/`）
  - `zcmodel/docs/README.md`（索引 + 总览；分主题：`quickstart.md`、`api.md`、`generated-code.md`、`tags-ddl-index.md`、`types-and-naming.md`、`regeneration.md`、`architecture.md`、`pipeline.md`、`skeleton-merge.md`、`testing.md`、`glossary.md`、`code-map.md`；`zcmodel.md` 为兼容入口）
  - `zcquit/docs/zcquit.md`
  - `zchttp/docs/README.md`（入口 + 心智模型 + 文档/代码地图；分主题：`architecture.md`、`routing.md`、`request.md`、`parameter-binding.md`、`parameter-validate.md`、`middleware.md`、`http-engine-callback.md`、`openapi.md`、`reference.md`、`internals.md`、`recipes.md`）
  - `zclock/docs/README.md`（索引 + 能力边界 + 文档地图；分主题：`usage.md` 使用者视角、`maintainers.md` 维护者视角）
  - `zccorn/docs/README.md`（索引 + 能力边界 + 文档地图；分主题：`usage.md` 使用者视角、`maintainers.md` 维护者视角）
  - `zctask/docs/usage.md`（使用者视角：能力边界、快速开始、API 参考与语义；维护者视角见 `maintainers.md`，不设 README.md 索引）

**四者一致性原则（必须遵守）**：任何修复或功能变更涉及代码、注释、文档、测试的，必须同步修改对应部分，禁止只改代码不改文档（或反之）。实现逻辑、函数注释、用户文档、回归测试用例必须保持严格一致。

## 编码约定

1. **gofmt 强制**：提交前 `gofmt -l .` 必须无输出。Go 文档注释中的编号列表（步骤/清单）必须用**双空格**前缀格式 `//  1.`，单空格会被 gofmt 标记差异。
2. **核心行为用测试锁死**：修改核心路径（路由、状态切换、数据库读写、类型转换语义）时，必须用单元 + 集成测试双重验证，并新增/保留锁死关键行为的用例防回归。
3. **错误处理**：可导出错误统一定义为 `errors` 变量（如 zcdb 的 `ErrXxx` 系列），调用方可用 `errors.Is` 匹配；错误包装需携带上下文（如 zcconfig 的文件路径格式 `file_path: %s: %w`）。
4. **日志统一 slog**：一律 `slog.Default()`，禁止标准库 `log`（`log.Fatal` 用 `slog.Default().Error(...)` + `os.Exit(1)` 替代）。自定义属性键避开 `level`/`msg`/`time`/`source`；框架自身日志统一带 `"zckg", "<模块名>"`，用户回调与文档示例不加；不封装 logger helper，调用点直接内联。注意 zcdb 集成测试中的 `log := &commentSQLLog{}` 是局部变量，与标准库无关。

## 发版约定

- **版本号严格按 semver**：新增公开 API（向后兼容的功能新增）→ MINOR；破坏性变更 → MAJOR；修 bug、升依赖、注释/格式整理 → PATCH。不要照搬仓库历史的补丁级累加习惯。
- **v1.x 例外**：本仓库处于 v1.x 阶段时，破坏性变更可选择 MINOR，以避免把模块路径迁移到 `/v2` 并迫使消费方改 import。选 MINOR 时，Release 说明必须置顶「⚠️ 破坏性变更」一节，给出旧/新调用对照与迁移写法。
- **tag 类型**：自 v1.2.0 起使用 annotated tag（`git cat-file -t <tag>` 返回 `tag`）；新建 tag 与仓库现状保持一致，不要沿用更早期的轻量 tag。
- **发布说明**：范围以「上一个 tag → HEAD」界定，发版前确认这些提交已推送。**已发布的 tag 绝不重指**——Go 模块代理的版本内容是不可变缓存，重指会造成代理与仓库内容不一致、`GOPROXY=direct` 用户 checksum mismatch；内容不完整就发新的补丁版本。

## 关键行为不变量（改动前务必确认）

这些行为已被测试锁死，修改需极其谨慎：

- **zchttp**：`HttpEngine` 必须通过 `NewEngine()` 构造（自动装配默认回调，`MaxBodyBytes` 与 `MultipartFormMaxMemory` 默认 32 MB），禁止字面量构造；handler 签名固定为 `func(ctx context.Context, req Req) (Res, error)`，注册时校验不通过即 panic。
- **zcquit**：`Shutdown()` 先于 `Listen()` 调用时，`Listen()` 必须立即返回。
- **zcmodel**：`ColumnTagName` 为空时不生成对应标签；生成文件落盘前经 go/format 语法自校验 + 临时文件原子写入，非法产物不落盘。`Input.NullableAsPointer` 默认 false（可空列值类型）、`Input.TimeAsValue` 默认 false（时间列恒 `*time.Time`）；`[]byte` 不加指针，显式 `StructFieldInfo.Type` 不受开关影响；`ToDO` 对指针列解引用赋值、nil 时把 DO 字段置 nil（zcdb 单条 Insert/Update 跳过该列；批量 Insert 的列集合是各行非 nil 字段的并集、nil 行写 SQL NULL），不得把 `*T` 直接放进 `any`。既有文件里 Entity/DO 上的用户方法与待生成字段同名时必须报错且原文件不变（go/format 只校验语法）。
- **zcconfig**：`.env` 装载支持常用 dotenv 语法（BOM / 小写 `export` / `=` 与 `:` 分隔 / 行尾注释 / 单双引号与多行值 / 双引号转义 / `$VAR` 变量展开），非法行、空 key、非法 key 字符 fail-fast 且错误不携带原始行/value，解析后的文本按 `string` 存储，**不在装载侧推断类型**，`Env[T]` 在读取时解析；`Config` 通道的数值转换只允许**静态无损子集**（同族加宽、无符号→更宽有符号、整型→浮点按尾数位），窄化、有符号↔无符号非加宽、浮点→整数、数值→`time.Duration` 一律 panic，不得静默截断/回绕；数值→bool 仍为 C 风格；`.env` 解析首行需剥离 UTF-8 BOM（含 BOM 前有空白）；不写 OS 环境变量、多次加载后加载覆盖；key 不存在（含完整路径缺失）返回默认值；key 存在但值为 nil 时，可空目标返回 nil、不可空目标 panic `*TypeMismatchError`；其他无法转换（含 Config 路径中途非 map）同样 panic（携带 key、期望类型、实际类型），不得静默回退为默认值。
- **zcdb**：无 WHERE 的 Update/Delete 默认拒绝（需 `Force()`）；`Primary()` 标记的查询强制走主库；三方言的标识符包裹与占位符差异由 Grammar 隔离，勿在 Builder 层写死方言细节。
- **zcdb（时间文本扫描）**：`ScanStruct`/`ScanStructClose` 的 `loc` 参数是「无时区时间文本」的解释时区（nil 按 UTC），必须与连接 DSN 的 `loc` 一致，否则文本路径与 `parseTime=true` 的驱动路径得到不同时刻；Builder 终端方法由连接池按**主库** DSN 自动推导（MySQL 取 `loc` 参数、其余驱动 UTC），推导结果不对外暴露。
- **zcdb（ctx 约定）**：连接池建连与路由入口一律接收并透传 ctx——`NewPool(ctx, cfg)`、`AddSlave(ctx, dsn)`、`PickReadDB(ctx)`、`SlaveStrategy.Pick(ctx, slaves)`，内部**禁止** `context.Background()`；`ConnectTimeout` 只是单次 Ping 的上限、与调用方 ctx 取交集，且仅在驱动遵守 `PingContext` 的 ctx 时有效。`PickWriteDB()` 刻意不带 ctx（固定返回主库、不经过策略，无可传播环节）。`Pool.Close()` / `DBDao.Close()` 无 ctx（`sql.DB.Close` 无 ctx 版本），但**网络 I/O 必须在锁外**：`Close` 锁内只摘除 `slaves`、锁外逐个 Close；`Ping` 锁内只快照 `slaves`、锁外逐个 Ping；`AddSlave` 锁内只 append、`sql.Open` + `Ping` 在锁外。回退到锁内 I/O 会让已取消 ctx 的查询卡在读路由上。
- **zclock**：锁值是本周期唯一的 token，续期与删除必须在 Redis 端（Lua 脚本内）先校验 token 再动手，**不得**改成先读后写；续期与刷新脚本**绝不创建 key**，同 token 重发取锁**不重置 TTL**。失锁只关闭 `lost`、**不主动删锁**；正常释放**不取消**任务 ctx。已取消的 ctx 不向 Redis 发出任何命令；迟到的回包不采信，已发出但未确认的取锁写入按 token 清理。`NewRedisLock` 对 nil 客户端、空 key、`ttl < MinTTL` 必须 panic，`ttl == MinTTL` 必须接受。取锁与释放整段持有实例互斥锁（含其中的 Redis I/O），看门狗续期不持锁，`Context` 只在读快照时持锁。`LocalLock` 同样按 token 校验续期与删除，共享注册表按 key 分片并以 key 隔离；阻塞取锁等待条目通知（释放或自然过期时立即重试）；失锁不主动删锁，租约按 TTL 自然过期并由清理定时器移除条目；看门狗先关闭 `watchdogDone` 再写失锁日志，`Release` 等待看门狗退出不依赖日志写入。框架日志统一 `slog.Default()` 并携带 `"zckg", "zclock"`。
- **zccorn**：一次触发必须**先取任务锁（zclock）再认领周期幂等标记**，锁未拿到/取锁失败不得写标记，标记未认领不得执行任务体；已认领周期的任务体 ctx 只随失锁或持锁超限以 `ErrLockLost` 取消，`StopScheduling` / `Stop` / 闸门预算到期 / 调用方取消不得打断在跑任务。`StartScheduling` 只能成功一次，状态单向 `idle → started → stopped`，停止后拒绝 `Register` 与 `StartScheduling`；`Unregister` 只阻止后续触发、不取消/不等待在飞任务。`New` 必须拒绝 `@every`（仅 `NewLocal` 允许），`New`/`NewLocal` 构造参数非法或 `Register` 校验失败时不得返回可用调度器、不得注册任何条目；判重以 `JobID` 为唯一条件。同名任务共享任务锁并取最短推导 TTL，`Job.LockTTL` 整名钉死、同名不同固定值必须报错且一条不注册；周期标记 key 必须由归一 `schedKey` 与 tick 桶号组成，等价表达式落到同一标记。锁 TTL 推导必须与启动时刻和主机本地时区无关（固定 UTC 参考时刻 + 前后窗口覆盖触发簇），且不得把 zclock 的 `MinTTL` panic 推迟到运行期。`NewLocal` 的进程内锁与标记按 keyPrefix/jobName 进程级共享。框架日志统一 `slog.Default()` 并携带 `"zckg", "zccorn"`。
- **zctask**：9 个 Lua 脚本的 `KEYS` 恒为固定 5 个 key；`HDEL` 只能按 `keys.go` 固定 9 个字段后缀拼 `<id>:<field>` 一次传入，禁止 `HKEYS`/`HSCAN` 全表过滤。`reserve` 是唯一写 `token` 的路径，离开 processing 的三条路径（`ack`/`fail`/`reclaim`）必须同时 `ZREM processing` 与清空 `token`；`replayDead` 从 dead 重入队只重置残留字段。`now` 由脚本开头 `TIME` 取一次复用、时间值只传时长；`attempts` 只在 `reserve` 加 1，`reclaim` 不增加。租约 token 由 Go 侧生成并作 ARGV 传入，续期/确认在 Lua 内先校验 token 与 processing 成员身份（不匹配返回 0、不修改）。`reserve` 必须回传 `id` 作为后续确认链路的输入，并用 `ZSCORE` 防御索引重复副本。`Decode` 阶段任一 error 一律 `permanent=1`，`Handle` 阶段当且仅当 `errors.Is(err, ErrPermanent)`；recover 覆盖「原型 `Decode` 分发 + 新实例 `Handle`」整段。停机窗口 `W = 1s`、`C = 5s` 为固定内部常量，`Run` 返回 ⇒ 库自有后台 goroutine 全退出、此后无后台 Redis 调用（同步 API 不受限）；`Run` 每个 `*Queue` 只能成功调用一次，状态 `new → running → stopped` 由 `lifecycle.go` 单一持有。固定内部常量用包内 `var`，`clock`/脚本执行器/`logger` 为包内可注入 seam；框架日志统一 `slog.Default()` 并携带 `"zckg", "zctask"`。
