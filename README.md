# zckg

`zckg` 是一个 Go 语言应用开发工具库，提供配置管理、数据库访问、HTTP 服务、模型代码生成、优雅退出、Redis 租约锁、定时任务调度与异步任务队列八个相互独立的模块，可按需组合使用，构建完整的
Web 应用开发链路。

- 模块路径：`github.com/buexplain/zckg`
- Go 版本要求：**1.27.0+**
- 许可证：[Apache-2.0](LICENSE)

## 模块总览

| 模块                   | 说明                                                                                                     | 文档                                       |
|----------------------|--------------------------------------------------------------------------------------------------------|------------------------------------------|
| [zcconfig](zcconfig) | 配置加载与泛型读取：`.env` 文件通道（支持 OS 环境变量回退）+ 业务配置树通道（`.` 分隔路径递归查找），另提供 `DBConfig` DSN 生成                       | [zcconfig/docs](zcconfig/docs/README.md) |
| [zcdb](zcdb)         | 基于 `database/sql` 的数据库访问层：Builder 查询构造器（MySQL / PostgreSQL / SQLite 三方言）、主从连接池与读写分离、事务、结构体自动映射、破坏性操作保护 | [zcdb/docs](zcdb/docs/README.md)         |
| [zchttp](zchttp)     | HTTP 服务框架：基数树路由（静态段优先）、反射式参数绑定与校验、中间件链、可定制回调（响应/错误/panic/404）、OpenAPI 生成                               | [zchttp/docs](zchttp/docs)               |
| [zcmodel](zcmodel)   | 数据库模型代码生成：输入表结构，输出 Entity/DO 结构体与 `ToDO` 转换方法的 Go 源码，支持 AST 增量再生成（保留用户自定义代码）                                   | [zcmodel/docs](zcmodel/docs/README.md)    |
| [zcquit](zcquit)     | 优雅退出：全局可取消上下文 + 信号监听（SIGTERM/SIGINT/SIGQUIT）+ 分级清理 handler，支持 `Shutdown()` 主动触发                        | [zcquit.md](zcquit/docs/zcquit.md)       |
| [zclock](zclock)     | 租约锁：`RedisLock` 基于 Redis（Lua 脚本在服务端原子校验 token），另有单机单进程实现 `LocalLock`；看门狗按 TTL/3 续期，失锁以 `ErrLockLost` 取消任务 ctx，支持重复取锁刷新租约 | [zclock/docs](zclock/docs/README.md)   |
| [zccron](zccron) | 定时任务调度：基于 `robfig/cron` 表达式的多实例周期幂等调度，任务级单飞任务锁（`zclock`）与周期幂等标记双重闸门，失锁以 `ErrLockLost` 取消任务 ctx，支持运行期注册/移除与两段式停止 | [zccron/docs](zccron/docs/README.md) |
| [zctask](zctask) | 基于 Redis 的异步任务队列：固定 5 个 key + 单 HASH、Lua 原子状态迁移，延迟任务、指数退避重试、死信管理、租约续期、优雅停机与可选 metrics 扩展点，投递语义 at-least-once | [zctask/docs](zctask/docs/README.md) |

## 安装

```bash
go get github.com/buexplain/zckg
```

## 运行环境与依赖

- Go 版本要求 **1.27.0+**；模块路径 `github.com/buexplain/zckg`，依赖按需编译。
- 无需外部服务：`zcconfig`、`zchttp`、`zcmodel`、`zcquit`，以及 `zclock.LocalLock`、`zccron.NewLocal`（单机单进程后端）。
- 需要 SQL 驱动：`zcdb` 通过 `database/sql` 访问 MySQL / PostgreSQL / SQLite，需引入对应驱动（下方示例使用纯 Go 的 `modernc.org/sqlite`，无需 CGO）；`zcmodel` 只生成代码，不直接连库。
- 需要 Redis：`zclock.RedisLock`、`zccron.New`、`zctask` 的客户端均为 go-redis v9 的 `redis.UniversalClient`。`zctask` 要求 **Redis 5.0+（推荐 7.x）**，脚本在 `TIME` 后继续写命令依赖 effects replication；Cluster / `redis.Ring` 需调用方自行保证同一队列的 5 个固定 key 同槽或同节点。

## 快速上手

以下示例展示 zcdb + zchttp + zcquit 组合成一个最小可运行的 HTTP + 数据库应用（以 SQLite 为例）：

```go
package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/buexplain/zckg/zcdb"
	"github.com/buexplain/zckg/zchttp"
	"github.com/buexplain/zckg/zcquit"
	_ "modernc.org/sqlite" // 注册 sqlite 驱动（纯 Go 实现，无需 CGO）
)

type User struct {
	Id   int64  `db:"id" json:"id"`
	Name string `db:"name" json:"name"`
	Age  int    `db:"age" json:"age"`
}

func main() {
	// 1. 数据库：内存 SQLite。":memory:" 的每个连接是独立的内存库，
	// 连接池限制为单连接，保证所有查询共享同一份数据
	pool, err := zcdb.NewPool(context.Background(), zcdb.PoolConfig{
		DriverName:   "sqlite",
		DSN:          ":memory:",
		MaxOpenConns: 1,
	})
	if err != nil {
		panic(err)
	}
	// TagName 为列映射标签名（空串使用 db），Comment 为 SQL 注释（空串禁用）
	db, err := zcdb.NewDBDao(zcdb.DBDaoConfig{Pool: pool, Dialect: "sqlite", OnSQL: func(ctx context.Context, grammar zcdb.Grammar, elapsed time.Duration, sqlStr string, args []any) {
		slog.Default().Info(sqlStr, "args", args)
	}, TagName: "", Comment: ""})
	if err != nil {
		panic(err)
	}
	zcquit.AddSigHandler(10, func(sig os.Signal) { _ = db.Close() }) // 退出时关闭连接池

	// 2. 初始化：建表 + 写入示例数据
	if _, err := db.Exec(context.Background(), `
CREATE TABLE users (
    id   INTEGER PRIMARY KEY AUTOINCREMENT,
    name TEXT NOT NULL,
    age  INTEGER NOT NULL
)`); err != nil {
		panic(err)
	}
	if _, err := db.Builder().Table("users").Insert(context.Background(), []User{
		{Id: 1, Name: "张三", Age: 16},
		{Id: 2, Name: "alice", Age: 20},
		{Id: 3, Name: "bob", Age: 25},
		{Id: 4, Name: "carol", Age: 30},
	}); err != nil {
		panic(err)
	}

	// 3. HTTP：路由 + 参数绑定 + 统一响应
	type ListReq struct {
		zchttp.OpenAPIMeta `tags:"用户" summary:"用户列表" description:"按最小年龄查询用户列表"`
		MinAge             int `form:"min_age" description:"最小年龄" example:"18"`
	}
	type ListRes struct {
		Users []User `json:"users"`
	}
	router := zchttp.NewRouter()
	router.GET("/users", func(ctx context.Context, req ListReq) (ListRes, error) {
		var res ListRes
		query := db.Builder().Table("users")
		if req.MinAge > 0 {
			query.Where("age", ">=", req.MinAge)
		}
		err := query.Find(ctx, &res.Users)
		return res, err
	})

	// 4. /doc 接口：业务路由注册完成后生成一次 OpenAPI 3.0 文档（/doc 自身不参与生成）
	doc := zchttp.GenerateOpenAPI(router, zchttp.OpenAPIInfo{
		Title:       "testGo API",
		Description: "示例服务接口文档",
		Version:     "1.0.0",
		Servers:     []zchttp.OpenAPIServer{{URL: "http://127.0.0.1:8080"}},
	})
	openapiJSON, err := json.Marshal(doc)
	if err != nil {
		panic(err)
	}
	type DocReq struct{}
	type DocRes struct{}
	router.GET("/doc", func(ctx context.Context, req DocReq) (DocRes, error) {
		// 直接写原始 JSON（框架检测到响应已写入会跳过默认的 Response 包装）
		w, _ := zchttp.ResponseWriterFromContext(ctx)
		if r, ok := zchttp.RequestFromContext(ctx); ok && r.URL.Query().Has("download") {
			// 带 download 参数时以附件形式返回，便于导出成 openapi.json 文件
			w.Header().Set("Content-Disposition", `attachment; filename="openapi.json"`)
		}
		w.Header().Set("Content-Type", "application/json")
		_, err := w.Write(openapiJSON)
		return DocRes{}, err
	})

	engine := zchttp.NewEngine()
	engine.Router = router

	// 5. 启动服务（Run 不含优雅关闭，可改为自行管理 *http.Server）
	go func() {
		if err := engine.Run(&http.Server{Addr: ":8080"}); err != nil && !errors.Is(err, http.ErrServerClosed) {
			zcquit.Shutdown() // 启动失败主动触发退出
		}
	}()

	// 6. 阻塞等待退出信号（SIGTERM/SIGINT/SIGQUIT），按级别执行清理 handler
	zcquit.Listen()
}
```

> 示例中的 `zcdb.NewDBDao` 接收 `zcdb.DBDaoConfig`：`TagName` 为列映射标签名（空串使用 `db`），`Comment` 为默认 SQL **短业务标识**（空串禁用）。默认值由新 Builder 复制，`Comment` 可覆盖/清空，`Clone` 保留当前值；DAO 原始 SQL 与 Schema 不自动追加。控制字符（`unicode.IsControl`）、`*`、`/` 与 `\` 会替换为空格、去首尾空白并按 255 rune 截断，不得透传外部输入、请求体或秘密。
>
> handler 的签名固定为 `func(ctx context.Context, req Req) (Res, error)`，其中 Req/Res 必须是**结构体或结构体指针**
> ，注册时校验不通过会 panic（见 [routing.md](zchttp/docs/routing.md)）；生产代码中建议使用 [zcmodel](zcmodel/docs/README.md)
> 生成的 Entity/DO 作为请求与响应类型。

### 各模块独立示例

- **zcconfig**：`.env` 加载与泛型读取 → [zcconfig/docs](zcconfig/docs/README.md)
- **zcdb**：Builder 查询、写入、事务、读写分离 → [zcdb/docs/README.md](zcdb/docs/README.md)
- **zchttp**：路由注册、参数绑定、中间件、OpenAPI → [zchttp/docs](zchttp/docs)
- **zcmodel**：从表结构生成模型代码 → [zcmodel/docs](zcmodel/docs/README.md)
- **zcquit**：信号监听与分级清理 → [zcquit.md](zcquit/docs/zcquit.md)
- **zclock**：租约锁（`Locker` 接口由 `RedisLock` 与 `LocalLock` 实现；`redisClient` 为 go-redis v9 的 `redis.UniversalClient`；`NewRedisLock` / `NewLocalLock` / `Acquire` / `AcquireWithError` / `Context` / `PTTL` / `Release`，以及 `MinTTL`、`ReleaseTimeout`、`ErrLockLost` 详见 [zclock/docs/usage.md](zclock/docs/usage.md)）：

```go
lock := zclock.NewRedisLock(redisClient, "job:daily-report", 30*time.Second) // ttl < zclock.MinTTL 时 panic
if !lock.Acquire(ctx, 5*time.Second) {                              // blocking 为含首次尝试的预算，0 表示只试一次
    return                                                          // 竞争失败返回 false；Redis 故障记错误日志后同样返回 false
}
releaseCtx, releaseCancel := context.WithTimeout(context.Background(), zclock.ReleaseTimeout)
defer releaseCancel()
defer lock.Release(releaseCtx)                                      // 独立 ctx 按 token 删除，失败返回 false 且保留 token 可重试

taskCtx, cancel := lock.Context(ctx)                                // 失锁时以 zclock.ErrLockLost 取消，正常释放不取消
defer cancel()
if err := runJob(taskCtx); err != nil {
    if errors.Is(context.Cause(taskCtx), zclock.ErrLockLost) {
        // 已无法确认独占：必须尽快停止写入
    }
    return err
}
```

- **zccron**：定时任务调度（`New` / `NewLocal` / `Register` / `Unregister` / `NewJobID` / `StartScheduling` / `StopScheduling` / `Stop` / `HasJobs`，以及 `Job`、`Option`、`ErrDuplicateJob`、`ErrLockLost` 详见 [zccron/docs/usage.md](zccron/docs/usage.md)）：

```go
scheduler, err := zccron.New(redisClient, "myapp") // keyPrefix 派生任务锁与周期标记 key
if err != nil {
    return err
}
_, err = scheduler.Register(zccron.Job{
    Name:       "daily-report", // 同名任务共用一把任务级锁
    Expression: "0 30 9 * * *", // 6 字段（秒起步）；5 字段与 @daily 等描述符同样支持
    Run: func(ctx context.Context) error {
        return runJob(ctx) // 只有失锁/持锁超限才以 zccron.ErrLockLost 取消
    },
})
if err != nil {
    return err // 表达式非法、重复 JobID、锁 TTL 冲突等：失败时一条都不注册
}
if err := scheduler.StartScheduling(); err != nil {
    return err
}
defer scheduler.Stop()           // 等待在跑任务退出，最多 stopTimeout（默认 10s）
defer scheduler.StopScheduling() // 立即停止后续触发，不等待在跑任务
```

- **zctask**：异步任务队列（`New` / `Enqueue` / `Handle` / `Run` / `DeadTasks` / `ReplayDead` / `DeleteDead`，以及 `Task`、`TaskHandler`、`TaskInfo`、`Permanent`、`WithMetrics`、`Metrics`、`Event`、`ErrLeaseLost`、`ErrShutdownTimeout` 详见 [zctask/docs/usage.md](zctask/docs/usage.md)）：

```go
type SendEmail struct {
	Email   string `json:"email"`
	Subject string `json:"subject"`
}

func (r *SendEmail) Pattern() string { return "send:email" }
func (r *SendEmail) Encode() ([]byte, error) {
	return zctask.EncodeJSON(r)
}
func (r *SendEmail) Decode(payload []byte) (zctask.TaskHandler, error) {
	return zctask.DecodeJSON[SendEmail](payload)
}
func (r *SendEmail) Handle(ctx context.Context, info zctask.TaskInfo) error {
	// 投递语义 at-least-once：业务副作用必须自带幂等
	return sendEmail(ctx, r.Email, r.Subject)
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
// 与 zcquit 接线：level 0 等 Run 返回，level 1 再关闭 Redis 客户端，最后 zcquit.Listen()
```

## 测试

```bash
# 构建全部包
go build ./...

# 运行全部测试（-p 1 串行，避免共享 Redis 干扰；数据库、Redis 与操作系统信号集成测试的环境条件见下文）
go test -p 1 ./...

# 发布前竞态检查
go test -race -p 1 ./...

# 静态检查
go vet ./...
gofmt -l .   # 输出应为空；Windows CRLF 工作区需逐文件剥 \r 复判，避免行尾假告警
```

- `*_unit_test.go`：纯单元测试，无外部依赖。
- zcdb 数据库集成测试（`*_integration_test.go`）：MySQL / PostgreSQL 连接 `127.0.0.1:3306` / `127.0.0.1:5432`，不可达时 `t.Skip`；SQLite 使用纯 Go 驱动，无需外部数据库，执行失败不因“环境不可达”跳过。
- zcquit 信号/子进程集成测试（`quit_signal*_test.go`）：向隔离子进程投递真实 OS 信号，不依赖数据库。Windows 控制事件与 Unix 信号用例按平台构建条件选择；环境无法投递信号时明确跳过。helper 的普通父进程入口 Skip 不代表真实信号用例跳过，应结合 `go test -v` 输出判断。
- zclock 集成测试（`zclock/` 中经 `redisForTest` 建连的用例）：默认连接 `127.0.0.1:6379`，可用 `REDIS_LOCK_TEST_ADDR` 覆盖，TCP 不可达时 `t.Skip`，建连后的失败一律视为真实错误；`TestBusinessRedisEvictionAndRestart/restart` 额外依赖本地 docker 与本地已有的 Redis 镜像（可用 `REDIS_LOCK_RESTART_IMAGE` 指定，未设置时依次探测 `redis:latest`、`redis:7-alpine`，不自动拉取），缺失时 Skip；`CLIENT PAUSE` 用例要求独占的测试 Redis 实例。
- zccron 包内单测（`go test ./zccron`）：本地后端（`NewLocal`）用例不碰 Redis；使用真实 Redis 的用例经 `testRedis` 建连，不可达时 `t.Skip`，可用 `ZCCRON_TEST_REDIS_ADDR` 覆盖（默认 `127.0.0.1:6379`）。
- zccron 集成测试（`zccron/integration`）：**必须 Redis 可达，不可达直接失败不跳过**；默认 `127.0.0.1:6379`，可用 `ZCCRON_TEST_REDIS_ADDR` 覆盖。跨进程用例用测试二进制自身作为 helper 子进程（`ZCCRON_IT_WORKER` / `ZCCRON_IT_RESULT`）模拟多实例，并用本地 TCP 故障代理按命令类型注入挂起；全量约需数分钟。
- zctask 包内 Redis 集成用例与 `zctask/integration`：统一用 `ZCTASK_TEST_REDIS_ADDR`（默认 `127.0.0.1:6379`），TCP 不可达时 `t.Skip`、连通后的错误一律视为真实失败；要求 Redis 5.0+（推荐 7.x，脚本在 `TIME` 后继续写命令依赖 effects replication）。`zctask/integration/faultproxy_test.go` 按命令类型注入延迟，故障注入用例禁 `t.Parallel()` 且使用独立 `keyPrefix`，不对共用实例执行全局 `CLIENT PAUSE`；真实 Cluster 用例通过 `ZCTASK_TEST_REDIS_CLUSTER_ADDR`（逗号分隔节点地址）开启，未设置时跳过。
- 模糊测试：普通 `go test` 运行纯函数与进程内目标的种子及 `testdata/fuzz` 已存语料，探索任一目标需额外加 `-fuzz`；zclock（`redisLock_fuzz_test.go`、`localLock_fuzz_test.go`）的 `FuzzLockScriptsAgainstModel` 需 `ZCLOCK_ENGINE_FUZZ=1`，zctask（`scripts_fuzz_test.go` 的 `FuzzScriptInvariants`）的 Redis 差分执行需 `ZCTASK_ENGINE_FUZZ=1`，其余 zcdb / zchttp / zcmodel 也有就近放置的 `Fuzz*` 目标（各目标的种子、不变量与探索命令见文件头注释、[zclock/docs/maintainers.md](zclock/docs/maintainers.md#7-fuzz-目标) 与 [zctask/docs/maintainers.md](zctask/docs/maintainers.md#测试布局与门控)）。

### 测试覆盖率

| 模块       | 覆盖率   |
|----------|-------|
| zcconfig | 99.7% |
| zcdb     | 99.0% |
| zchttp   | 99.9% |
| zcmodel  | 99.1% |
| zcquit   | 98.4% |
| zclock   | 100.0% |
| zccron   | 94.7% |
| zctask   | 93.1% |

> 语句覆盖率：2026-12-30 全环境实测（`go test -p 1 ./... -count=1 -cover`）。zclock 100.0% 需 Redis 可达，zcdb 99.0% 需 MySQL / PostgreSQL 可达；zccron 94.7% 与 zctask 93.1% 均为各自包内 `-cover` 口径，独立包 `zccron/integration`、`zctask/integration` 未计入。复现时 MySQL / PostgreSQL / Redis 均需可达，须加 `-p 1` 串行执行以避免 zclock 的 `CLIENT PAUSE` 用例干扰共用 Redis 上的并发测试（zctask 在并行模式下因共享 Redis 与时序抖动会有 93.1% ~ 93.6% 的浮动，本表以串行口径为准）；尤其 `zccron/integration` 在 Redis 不可达时会直接失败而非跳过。zcconfig 未覆盖语句仅剩 `config.go` 中 1 条不可达的 `return def`（`Config` 循环之后）；数值转换安全子集与 `.env` 解析（dotenv 常用语法、fail-fast、脱敏错误）均已由测试锁死。

本地准备 MySQL / PostgreSQL / Redis 测试环境：

```bash
docker run -d -p 3306:3306 -e MYSQL_ROOT_PASSWORD=root --name zcdb_test_mysql mysql:8.4
docker run -d --name zcdb_test_postgres -e POSTGRES_PASSWORD=root -p 5432:5432 postgres:15
docker run -d -p 6379:6379 --name zclock_test_redis redis:7-alpine
```

## 目录结构

```
zckg/
├── zcconfig/   # 配置模块（含 docs/ 文档）
├── zcdb/       # 数据库访问模块（含 docs/ 文档）
├── zchttp/     # HTTP 框架模块（含 docs/ 文档）
├── zcmodel/    # 模型代码生成模块（含 docs/ 文档）
├── zcquit/     # 优雅退出模块（含 docs/ 文档）
├── zclock/     # 租约锁模块（RedisLock / LocalLock，含 docs/ 文档）
├── zccron/     # 定时任务调度模块（多实例周期幂等调度，含 docs/ 文档）
├── zctask/     # 异步任务队列模块（Redis + Lua 原子状态迁移，含 docs/ 文档）
├── internal/   # 模块间内部共享实现（boundedcache 有界缓存，外部不可导入）
├── AGENTS.md   # 面向 AI 编码代理的仓库工作指南
├── LICENSE     # Apache-2.0
├── NOTICE      # Apache-2.0 归属声明
└── go.mod
```

## 许可证

本项目基于 [Apache License 2.0](LICENSE) 开源，另见 [NOTICE](NOTICE)。
