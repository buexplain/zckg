# AGENTS.md

面向在本仓库工作的 AI 编码代理（及新加入开发者）：模块结构、构建测试与必须遵守的开发约定。

## 项目概述

`zckg`（`github.com/buexplain/zckg`）是 Go 1.27.0 的工具库集合，八个模块无循环依赖，可按需组合：

| 模块 | 职责 |
|---|---|
| `zcconfig` | `.env` 文件（Env 通道）+ 业务配置树（Config 通道）泛型读取，`DBConfig` DSN 生成 |
| `zcdb` | Builder 查询构造器（MySQL / PostgreSQL / SQLite 三方言）、主从连接池与读写分离、事务、Schema 元数据 |
| `zchttp` | 基数树路由（静态/参数/通配尾段同树）、反射式参数绑定与校验、中间件、OpenAPI 生成 |
| `zcmodel` | 输入表结构生成 Entity/DO 结构体与 `ToDO` 转换方法，支持 AST 增量再生成 |
| `zcquit` | 全局可取消上下文 + 信号监听 + 分级清理 handler |
| `zclock` | 租约锁：`RedisLock`（Lua 原子校验 token）与 `LocalLock`，看门狗按 TTL/3 续期，失锁以 `ErrLockLost` 取消任务 ctx |
| `zccorn` | 基于 `robfig/cron` 的多实例周期幂等调度：任务级单飞锁（`zclock`）+ 周期幂等标记两道闸门 |
| `zctask` | Redis 异步任务队列：固定 5 key + 单 HASH，9 个 Lua 脚本原子状态迁移，延迟/重试/死信/租约/优雅停机 |

Go 1.27.0，Go Modules（新增依赖后 `go mod tidy`），Apache-2.0。

## 构建与测试命令

```shell
go build ./...
go test -p 1 ./...         # 串行跑全部测试，避免共享 Redis 干扰；外部资源不可达时按门控 Skip
go test -race -p 1 ./...   # 发布前竞态检查
go test ./zcdb/...         # 只跑某模块
go vet ./... && gofmt -l . # gofmt 输出应为空
```

### 集成测试环境

- **门控原则**：外部数据库/Redis 不可达时 `t.Skip`，连通后的错误一律视为真实失败；SQLite 用纯 Go 驱动 `modernc.org/sqlite`，无需外部环境。
- **环境变量**：`ZCDB_TEST_MYSQL_DSN` / `ZCDB_TEST_PG_DSN` / `ZCDB_REQUIRE_DB=1`、`REDIS_LOCK_TEST_ADDR` / `REDIS_LOCK_RESTART_IMAGE`、`ZCCORN_TEST_REDIS_ADDR`、`ZCTASK_TEST_REDIS_ADDR` / `ZCTASK_TEST_REDIS_CLUSTER_ADDR` / `ZCTASK_ENGINE_FUZZ`、`ZCLOCK_ENGINE_FUZZ`。完整门控、Skip/Fatal 差异、子进程与故障代理约定见各模块 `docs/` 与根 `README.md` 测试章节。
- **例外**：`zccorn/integration` 要求 Redis 可达，不可达直接 `Fatal`；zclock `CLIENT PAUSE` 用例要求独占测试 Redis；并行跑全量建议 `-p 1` 避免共享 Redis 干扰。
- **本地容器**：`mysql:8.4`（3306）、`postgres:15`（5432）、`redis:7-alpine`（6379）；zctask 需 Redis 5.0+（推荐 7.x）。

## 编码约定

1. **gofmt 强制**：`gofmt -l .` 无输出；Go 文档注释编号列表用双空格前缀 `//  1.`；新代码用 `any` 而非 `interface{}`。
2. **契约与可测性 seam**：路由、状态切换、数据库读写、类型转换等核心路径须单元 + 集成双重验证并保留防回归用例；`clock`/脚本执行器/文件操作等外部依赖在需要时以包内窄接口（1–3 个方法）作 seam 供测试注入，构造期注入、生产路径零成本默认实现；禁止把 seam 暴露到公开 API 或参与序列化；注入点超过 2 个或仅服务单个测试时，改为包级函数变量或拆出纯函数。日志按第 4 条走 `slog.Default()`，确需隔离时以包内 `*slog.Logger` 字段注入。
3. **错误处理**：可导出错误定义为 `errors` 变量供 `errors.Is` 匹配，新增哨兵统一 `ErrXxx` 命名且错误文本带模块名前缀（已发布错误文本按各模块文档契约保持稳定，不因本条改动）；包装底层 error 必须用 `%w` 保留错误链，禁止用 `%v` 拼接（刻意不暴露底层错误时须注释说明）；错误包装携带上下文（如 `file_path: %s: %w`）。
4. **日志统一 slog**：一律 `slog.Default()`，禁用标准库 `log`；属性键避开 `level`/`msg`/`time`/`source`；框架自身日志统一带 `"zckg", "<模块名>"`，用户回调与文档示例不加；不封装 logger helper，调用点内联。
5. **并发生命周期**：库启动的每个 goroutine 须有明确退出路径（`context` 取消 / `done` 信号），公开停止路径须等待其退出后再返回；锁外执行网络 I/O 与用户回调，锁内不调用用户代码，`defer Unlock()`，不复制含锁结构体。有状态公开组件须显式声明生命周期状态与非法状态行为：非法调用返回含当前状态的 error，不 panic 不静默；`Stop` 幂等、`Start` 不可重入。
6. **context 传递**：请求路径逐层透传调用方 `ctx`；仅看门狗、停机收尾等刻意脱离调用方的后台链路可用 `context.Background()`，且须自带超时或受控退出；`WithCancel` / `WithTimeout` 必须 `defer cancel()`（zcdb 内部另有禁止 `Background()` 的专项约定，以模块文档为准）。
7. **资源释放**：`resp.Body`、`sql.Rows`、文件、连接等 `io.Closer` 获取后立即 `defer Close()`；定时器、临时目录与订阅在退出路径一并释放。
8. **文件与函数单一职责**：一个文件只承载一个内聚职责，与测试文件「按被测源码模块划分」保持同粒度；新增行为优先扩展既有文件，不向巨型文件追加。建议单文件 ≤ 600 行、函数非零逻辑 ≤ 80 行或圈复杂度 ≤ 15、嵌套 ≤ 3 层；超出时拆为「编排函数 + 纯函数」，不靠增加布尔参数叠加分支。跨方言/跨后端的共有骨架抽公共实现，差异用钩子表达，禁止整段复制。
9. **API 与配置入口**：公开构造函数参数 ≥ 4 个时必须用 Option 或 Config 结构体；默认包内私有，仅对外承诺的能力导出。区分扩展点接口（文档化完整契约）与消费者接口（调用方定义、方法尽量窄）；公开接口与导出字段属 semver 契约，变更按破坏性变更评估。
10. **包级可变状态**：仅允许只读常量/表、有界或有淘汰策略的进程级缓存、`sync.Pool`；其余状态一律挂在实例上。进程内共享单例须在测试中可隔离，全局缓存须防无界增长。
11. **注释与命名**：GoDoc 注释解释「为什么 / 约束 / 权衡」，不重复「是什么」，导出 API 首句以标识符开头；魔法数字提为命名常量并写明取值理由；标识符与错误文本避免易过时信息，命名与模块文档术语保持一致。

## 测试约定：文件命名

**核心原则（必须遵守）**：测试文件与用例按**被测源码模块**划分（`binding_test.go` 只测 `binding.go`），新用例归入既有文件；**禁止**按覆盖率批次/历史目的新建跨模块聚合文件（如 `cov2_*`、`coverage_extra_*`）。

| 模式 | 含义 |
|---|---|
| `{源码模块}_test.go` / `{模块}_extra_test.go` | 与源码一一对应的标准测试及同模块扩展/边界用例 |
| `*_unit_test.go` | 纯单元测试，无外部依赖 |
| `*_mysql_integration_test.go` / `*_postgres_integration_test.go` / `*_sqlite_integration_test.go` | 按方言拆分的数据库集成测试 |
| `*_regression_test.go` | 回归锁死测试 |
| `{源码模块}_fuzz_test.go` / `{功能}_fuzz_test.go` | 模糊测试；种子、不变量与探索命令写在文件头注释 |
| `docs_examples_compile_test.go` / `docs_deviation_review_test.go` | 文档示例编译校验（各模块）/ 文档偏离审查回归锁死（zcdb、zchttp） |

各模块布局：zcdb Builder 按「功能 × 方言 × 类型」命名 `builder_{功能}_{方言}_{类型}_test.go`，跨方言共享用例放 `cross_dialect*`，SchemaInspector 用例独立归 `schema_inspector*`；其余模块按源码一一对应，共享 helper 放 `testhelpers_test.go`，独立集成包放 `integration/`（详细清单见各模块 `docs/`）。文档示例约定：`usage.md` 的 `go` 块须为完整可编译程序，索引/维护者文档片段用 `text` / `shell` 块。

## 测试约定：用例质量

元规则：先判断用例所属维度再对照执行；与既有测试写法冲突时**以既有写法为准**，并在提交说明中注明冲突点与理由。

1. **独立性**：产出文件用 `t.TempDir()`，权限变更用 `t.Cleanup` 恢复；数据库集成测试各自独立建连（统一 `open*TestDB(t)` / `open*DAO(t)`）、建表前 `DROP TABLE IF EXISTS`、并行用唯一库/表名；包级全局状态模块（如 zcquit）禁 `t.Parallel()`；共享 Redis 用例用唯一 `keyPrefix` 并在 `t.Cleanup` 清理；包级 map/slice 只读，helper 每次返回全新值。
2. **有效验证**：断言精度匹配语义（结构体字段/类型/完整 tag 的行级正则、方法完整签名、import 用 AST，避免宽松子串误命中）；验证主流程与完整方法体、每个字段转换及增量再生成时用户代码保留；原子写入失败后上下文完整；新增代码无 `count=0`，关键分支用 `go test -overlay` 变异自检；框架代码优先用独立权威 oracle，fuzz 配差分 oracle 或明确不变量、失败语料留 `testdata/fuzz`，新增回归用例须能因实现退化而失败。
3. **断言与错误处理**：错误路径验证关键信息或 `errors.Is` 哨兵；测试中所有 I/O error 显式处理，禁止 `_ =` 忽略；动态正则用 `regexp.QuoteMeta`，`(bool, error)` API 必须检查 error；区分 `go/parser`、`go/format`、编译通过三层，声称"可编译"须在独立临时 package 编译验证。
4. **代码复用**：重复 setup/断言抽 helper 并调 `t.Helper()`，失败信息含缺失片段与实际内容；集中建连；同质用例 table-driven + `t.Run`，**长流程回归测试保留独立函数**；不为复用放宽断言精度。
5. **注释与实现同步**：每个 `Test*` 有说明验证行为的注释；边界/回归/跨平台用例注明触发条件与锁死语义，注释描述与实际断言、错误分支、平台条件严格一致；集成测试注释含环境依赖、默认 DSN、跳过行为与启动命令；避免易过时标识与"代表性覆盖"误写为"全覆盖"。
6. **注释注入（zcdb 专项约定）**：通过 Builder 构造 SQL 的测试必须携带统一测试注释——DAO 路径由 `open*TestDB` 第五参数注入，语法路径用 `newTestBuilder` 而非 `NewBuilder`；非注释专项用例无须断言注释（`assertSQL` 容忍固定后缀，本地比较先 `stripTestComment`）；注释专项用例（`TestNormalizeSQLComment`、`TestBuilder_Comment*`、`*Compile_SQLComment*`、`crossDialectComment*`）不得走上述 helper，断言精确相等。

## 文档约定

每个模块有 `docs/` 目录，主入口：`zcconfig/docs/README.md`、`zcdb/docs/README.md`、`zchttp/docs/README.md`、`zcmodel/docs/README.md`、`zcquit/docs/zcquit.md`、`zclock/docs/README.md`、`zccorn/docs/README.md`、`zctask/docs/README.md`（`zcconfig.md`、`zcmodel.md` 为兼容入口）。

**四者一致性原则（必须遵守）**：任何修复或功能变更涉及代码、注释、文档、测试的，必须同步修改对应部分，禁止只改其一。

**核心语义改动前**：须先读对应模块文档中的不变量/契约章节；各模块关键行为不变量以模块文档为唯一权威来源，不在本文件重复维护。

## 代码审查方法论

审查的目标不是「跑脚本报 bug」，而是**「判断力」+「给出正确方案」**：判断哪些问题真重要、为什么会产生，并直接给出能照抄的完整改法。适用于 PR/MR diff 审查、模块自审与发版前复审。

### 1. 审查前置：先建立上下文，禁止盲审

- 明确审查目标（文件/目录/仓库）、范围（全量 / 仅 diff）、技术栈与业务场景、并发/安全/兼容性硬性要求。
- **核心语义改动前先读契约**：对照对应模块 `docs/` 的不变量/契约章节与本文件相关约定；各模块关键行为不变量以模块文档为唯一权威来源。
- 代码意图、调用方假设或环境依赖不明确时，先向作者提问，不靠猜测下结论。

### 2. 客观扫描：只收集事实，不直接下结论

- 静态粗筛用审查工具自带的 `analyze.sh <目标路径> [--diff]`（收集文件分布、超大文件、TODO/FIXME、疑似硬编码凭据、SQL 拼接、危险命令执行）；`analyze.py` 是基于 Python AST 的分析器，不适用于本仓库 Go 源码，仅用于辅助脚本。
- 结合本仓库工具链做客观校验：`go build ./...`、`go vet ./...`、`gofmt -l .`、`go test -race -p 1 ./...`；依赖变更检查 `go mod tidy` 是否漂移；关键分支用 `go test -overlay` 变异自检，确认测试能因实现退化而失败。
- **脚本输出仅是事实线索**：正则粗筛必有误报，必须逐条读源码确认；禁止把脚本命中直接写成审查结论，也禁止用「脚本没报」代替人工判断。

### 3. 架构与契约核对

- 模块边界与依赖方向：八模块无循环依赖、可按需组合；跨模块调用是否符合职责划分，是否引入反向依赖。
- 核心语义对照模块不变量：如 `zclock` 失锁以 `ErrLockLost` 取消任务 ctx、`zctask` 固定 5 key + 单 HASH 与 9 个 Lua 原子迁移、`zccorn` 单飞锁 + 周期幂等标记两道闸门、`zcdb` 三方言 SQL 语义、`zchttp` 基数树同树匹配。
- **四者一致性**：代码、注释、文档、测试是否同步修改；`usage.md` 的 `go` 块是否完整可编译（`docs_examples_compile_test.go` 校验）；测试归属是否符合「按被测源码模块划分」的命名约定。
- **编码约定核对**：逐条对照「编码约定」1–11 条——`gofmt`/`any`、seam 窄接口、错误 `%w` 链与哨兵命名、slog 统一与 `"zckg", "<模块名>"` 属性、goroutine 退出路径与锁外 I/O、组件生命周期状态、ctx 逐层透传与 `defer cancel()`、`io.Closer` 及时释放、文件与函数职责边界、API 与配置入口、包级可变状态、注释与魔法数字。

### 4. 五维深度审查

| 维度 | 本仓库重点检查点 |
|---|---|
| 正确性 | 边界/零值、错误传递与 `errors.Is`、并发竞态与锁时序、Lua 原子性、SQL 方言差异、context 取消、资源释放与 goroutine 泄漏 |
| 安全性 | SQL/模板/命令注入（Builder 参数绑定是否被绕过）、硬编码凭据与日志泄露（含 slog 属性键）、锁 token 校验、反序列化与依赖漏洞 |
| 性能 | N+1 查询、全表扫描与缺失索引、锁内网络 I/O、无界缓存/连接与 goroutine、重复计算、超时与连接池配置 |
| 可维护性 | 测试命名与归属、断言精度、注释与实现同步、helper 复用不降精度、编码约定 8/10/11 条（文件与函数职责边界、包级可变状态、注释与魔法数字）、死代码 |
| 架构 | 职责单一与编码约定 2/9 条（窄 seam、API 与配置入口）、依赖方向、公开 API 兼容性与 semver 影响 |

### 5. 判断纪律与报告输出

- **零臆造**：每条发现必须有 `文件:行` 依据或脚本/测试证据；没有依据的问题一律不报。
- **事实与判断分离**：脚本与源码给出的是事实，严重性、根因推断、权衡建议是判断，须明确标注为推断并说明依据与前提。
- **宁可误报，不可漏报**：不确定问题是否成立时，先报出并标注「待确认」，绝不写「可以忽略」；已确认成立但严重级别存疑时按下表降一级，**安全类不适用降级规则，从严定级**。
- **条件式风险判断**：结合使用场景给出影响判断（如「单实例低并发内部使用风险较低；多实例部署下会导致重复执行，必须修复」），把是否忽略的决定权交给作者。

**分级标准**：

| 级别 | 含义 | 处理要求 |
|---|---|---|
| Critical | 安全漏洞、数据丢失/损坏、可导致生产事故 | 必须修复后才能合并/上线 |
| Major | 明显 bug、严重性能问题、违反核心架构原则 | 应在本次迭代内修复 |
| Minor | 代码异味、可维护性问题、轻微性能问题、边界处理不足 | 建议修复，可排期 |
| Nit | 命名、注释、格式、风格等非功能性建议 | 可选，不强制 |

- 同类问题归并为一条并注明「共 N 处」；某维度无问题明确写「未发现明显问题」，不留空。
- **每条 Critical/Major 必须含四要素**：位置、问题（现象 + 触发条件 + 潜在后果）、根因推断、**正确方案**（完整的、能照抄的代码或架构设计，并解释为什么这样是对的）。禁止只写「建议优化」这类半句；Minor 可逐条列出，Nit 可合并从简。
- 报告结尾给出总体评分（1-10）、合并建议（可合并 / 修改后可合并 / 不建议合并）、风险摘要与「最该先修什么」的优先级排序。
- 发现模式性问题（同类错误在多处重复出现）时，指出模式并给出系统性整改方案，而不是逐点打补丁。

### 6. 闭环复审

- 作者修复后复审：确认问题确实解决、是否引入新问题、四者是否同步、相关测试与 `go vet`/`gofmt` 是否通过。
- 涉及核心语义或回归锁死的修复，确认对应用例能因实现退化而失败（必要时 `go test -overlay` 变异自检）。
- 发版前复审对照「发版约定」检查 semver 级别、破坏性变更置顶说明与旧/新调用迁移对照。

## 发版约定

- **semver**：兼容新增 → MINOR；破坏性变更 → MAJOR；修 bug / 升依赖 / 注释格式 → PATCH。v1.x 阶段破坏性变更可选 MINOR，但 Release 说明须置顶「⚠️ 破坏性变更」及旧/新调用迁移对照。
- **tag**：自 v1.2.0 起用 annotated tag；**已发布 tag 绝不重指**（Go 模块代理缓存不可变，重指会导致 checksum mismatch），内容不完整就发新补丁版本。发布说明范围为「上一个 tag → HEAD」，且这些提交须已推送。
