package zcdb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"time"
)

// ctxTxKey 事务在 context 中的存储键
type ctxTxKey struct{}

// ctxTx 事务及其所属连接池：所有权用于拒绝其它连接池的 DAO 复用该事务
type ctxTx struct {
	tx   *sql.Tx
	pool *Pool
}

// txFromCtx 从 context 中提取事务对象（不校验所属连接池），不存在时返回 nil
func txFromCtx(ctx context.Context) *sql.Tx {
	if v, ok := ctx.Value(ctxTxKey{}).(ctxTx); ok {
		return v.tx
	}
	return nil
}

// txFor 返回 ctx 中属于当前 DAO 连接池的事务；无事务时返回 nil，
// 事务属于其它连接池时返回 ErrTxOwnerMismatch，避免 SQL 被执行到另一个数据库。
func (d *DBDao) txFor(ctx context.Context) (*sql.Tx, error) {
	v, ok := ctx.Value(ctxTxKey{}).(ctxTx)
	if !ok {
		return nil, nil
	}
	if v.pool != d.pool {
		return nil, ErrTxOwnerMismatch
	}
	return v.tx, nil
}

// dialectGrammar 根据方言名称推导对应的 Grammar 编译器
func dialectGrammar(dialect string) (Grammar, error) {
	if dialect == "" {
		return nil, ErrDialectRequired
	}
	switch dialect {
	case "mysql":
		return &MySQLGrammar{}, nil
	case "postgresql", "postgres", "pgsql":
		return &PostgresGrammar{}, nil
	case "sqlite", "sqlite3":
		return &SQLiteGrammar{}, nil
	default:
		return nil, fmt.Errorf("%w: %s", ErrUnknownDialect, dialect)
	}
}

// SlowSQLCallback 慢 SQL 回调函数类型。
// 参数依次为：ctx 上下文、grammar SQL 编译器、elapsed 耗时、sqlStr SQL 语句、args 绑定参数。
// grammar 就是 DAO 持有的那个编译器（与 DBDao.Grammar 返回同一实例），供回调判断方言或自行编译；
// 它与 DAO 共用实例、只读使用。
type SlowSQLCallback func(ctx context.Context, grammar Grammar, elapsed time.Duration, sqlStr string, args []any)

// DBDao 数据库访问对象，是面向用户的唯一入口。
type DBDao struct {
	pool    *Pool           // 连接池（提供 *sql.DB 和读写路由）
	grammar Grammar         // SQL 编译器（由 dialect 推导）
	onSQL   SlowSQLCallback // SQL 回调函数
	tagName string          // 列映射结构体标签名，创建时确定、不可变更，空值使用默认的 db 标签
	comment string
}

// scanLocation 返回本 DAO 扫描「无时区时间文本」时使用的时区（包内使用）：
// 由连接池按主库 DSN 推导（MySQL 取 loc 参数，其余驱动为 UTC）。
// 需要自定义时区的调用方可绕过 Builder，直接 Query 后以 ScanStruct 显式传入。
func (d *DBDao) scanLocation() *time.Location {
	return d.pool.scanLocation()
}

// DBDaoConfig 是 NewDBDao 的配置参数，字段含义见 NewDBDao。
type DBDaoConfig struct {
	Pool    *Pool           // 连接池，必填
	Dialect string          // 方言名，必填："mysql" / "postgresql"/"postgres"/"pgsql" / "sqlite"/"sqlite3"
	OnSQL   SlowSQLCallback // SQL 回调，可选；非 nil 时每条经 DAO 执行的 SQL 都会回调，为 nil 时不计时（零开销），回调内 panic 会被 recover 隔离
	TagName string          // 不可变的列映射标签名，空串使用 db
	Comment string          // 仅为 Builder 提供不可变的默认短业务标识，按 Comment 规则有损规范化（星号/斜杠/反斜杠/控制字符替换空格、上限 255 rune）；空值无注释，禁止透传外部输入、请求体或密钥，不负责脱敏
}

// NewDBDao 创建数据库访问对象。
// cfg.Dialect 用于推导 Grammar 编译器：
//
//	"mysql"                          → MySQLGrammar
//	"postgresql"/"postgres"/"pgsql"  → PostgresGrammar
//	"sqlite"/"sqlite3"               → SQLiteGrammar
//
// cfg.OnSQL 为 SQL 回调（常用于慢 SQL 检测）：非 nil 时每条经 DAO 执行的 SQL 都会回调，
// 传入 DAO 的 SQL 编译器、执行耗时、SQL 文本与绑定参数，阈值判断由回调内部自行决定；
// 为 nil 时不计时（零开销）。回调内 panic 会被 recover 隔离，不影响主流程。
//
// cfg.TagName 指定不可变的列映射标签名，空串使用 db。
// cfg.Comment 仅为 Builder 提供不可变的默认短业务标识，按 Comment 规则有损规范化；
// 空值无注释，禁止透传外部输入、请求体或密钥，不负责脱敏。
func NewDBDao(cfg DBDaoConfig) (*DBDao, error) {
	grammar, err := dialectGrammar(cfg.Dialect)
	if err != nil {
		return nil, err
	}
	if cfg.Pool == nil {
		return nil, ErrPoolRequired
	}
	if cfg.TagName == "" {
		cfg.TagName = defaultTagName
	}
	return &DBDao{
		pool:    cfg.Pool,
		grammar: grammar,
		onSQL:   cfg.OnSQL,
		tagName: cfg.TagName,
		comment: normalizeSQLComment(cfg.Comment),
	}, nil
}

// Builder 创建独立构造器并复制 DBDaoConfig.Comment 的规范化短业务标识（星号/斜杠/反斜杠/控制字符替换空格、上限 255 rune，禁止透传外部输入/密钥）；可用 Comment 覆盖或清空。
func (d *DBDao) Builder() *Builder {
	return NewBuilder(d.grammar, d)
}

// Schema 创建数据库元数据查询器，用于查询表列表、字段信息等。
func (d *DBDao) Schema() (SchemaInspector, error) {
	return NewSchemaInspector(d)
}

// Pool 返回 DAO 持有的底层连接池，供调用方直接管理生命周期或获取 *sql.DB。
func (d *DBDao) Pool() *Pool {
	return d.pool
}

// Grammar 返回 DAO 按 dialect 推导出的 SQL 编译器，供调用方在 Builder 之外自行编译 SQL
// （如独立生成 SQL 文本、拼装自定义子查询）。
// 返回值与 DAO 内部是同一实例，只读使用：内置三方言实现均无对外可写状态
// （MySQL/SQLite 无字段；PostgreSQL 的参数计数器只在单次编译的克隆副本上累加），
// 因此调用它不会改变 DAO 后续编译与执行行为，并发调用亦安全。
// 注意：直接调用 Grammar 编译不追加 DAO 默认注释（与 Builder 编译路径不同）。
func (d *DBDao) Grammar() Grammar {
	return d.grammar
}

// Exec 执行原始 SQL（含慢 SQL 检测 + 读写路由），返回 sql.Result。
// args 为 SQL 中占位符的绑定值，支持基本类型（int、string、float、bool、time.Time 等）。
// ctx 携带其它连接池的事务时返回 ErrTxOwnerMismatch，SQL 不执行、不触发回调。
func (d *DBDao) Exec(ctx context.Context, sqlStr string, args ...any) (sql.Result, error) {
	tx, err := d.txFor(ctx)
	if err != nil {
		return nil, err
	}
	// 慢 SQL 检测：仅在配置回调时计时，避免热路径上无谓的 time.Now 开销
	var start time.Time
	if d.onSQL != nil {
		start = time.Now()
	}

	var result sql.Result

	// 事务检测：有事务走事务连接，否则走写库
	if tx != nil {
		result, err = tx.ExecContext(ctx, sqlStr, args...)
	} else {
		db := d.pool.PickWriteDB()
		result, err = db.ExecContext(ctx, sqlStr, args...)
	}

	// 慢 SQL 检测（recover 隔离：回调 panic 不影响主流程）
	if d.onSQL != nil {
		func() {
			defer func() { _ = recover() }()
			d.onSQL(ctx, d.grammar, time.Since(start), sqlStr, args)
		}()
	}

	return result, err
}

// Query 执行原始查询，返回 *sql.Rows 调用方负责 Close。
// args 类型规则同 Exec。
func (d *DBDao) Query(ctx context.Context, sqlStr string, args ...any) (*sql.Rows, error) {
	return d.query(ctx, sqlStr, false, args...)
}

// QueryPrimary 执行原始查询并强制走写（主库）连接，返回 *sql.Rows 调用方负责 Close。
// 用于带锁查询（FOR UPDATE / FOR SHARE）：读写分离下锁查询必须命中主库，
// 否则从库执行会报错或锁不生效。
func (d *DBDao) QueryPrimary(ctx context.Context, sqlStr string, args ...any) (*sql.Rows, error) {
	return d.query(ctx, sqlStr, true, args...)
}

// query Query/QueryPrimary 共用实现：primary 为 true 时强制写连接。
// ctx 携带其它连接池的事务时返回 ErrTxOwnerMismatch，SQL 不执行、不触发回调。
func (d *DBDao) query(ctx context.Context, sqlStr string, primary bool, args ...any) (*sql.Rows, error) {
	tx, err := d.txFor(ctx)
	if err != nil {
		return nil, err
	}
	// 慢 SQL 检测：仅在配置回调时计时，避免热路径上无谓的 time.Now 开销
	var start time.Time
	if d.onSQL != nil {
		start = time.Now()
	}

	var rows *sql.Rows

	// 事务检测：有事务走事务连接；否则按 primary 路由读/写库
	if tx != nil {
		rows, err = tx.QueryContext(ctx, sqlStr, args...)
	} else {
		var db *sql.DB
		if primary {
			db = d.pool.PickWriteDB()
		} else {
			db = d.pool.PickReadDB(ctx)
		}
		rows, err = db.QueryContext(ctx, sqlStr, args...)
	}

	// 慢 SQL 检测（recover 隔离：回调 panic 不影响主流程）
	if d.onSQL != nil {
		func() {
			defer func() { _ = recover() }()
			d.onSQL(ctx, d.grammar, time.Since(start), sqlStr, args)
		}()
	}

	return rows, err
}

// Transaction 开启事务，通过 context 传播。
// 回调返回 nil → Commit；返回 error → Rollback。
// 回调 panic → defer Rollback 兜底，确保事务始终回滚。
// Commit 失败时在同一条连接上补一次 ROLLBACK：database/sql 的 Tx.Commit 失败只结束 Tx，
// 不保证调用驱动 Rollback，事务可能仍活动并把未提交数据留给复用该连接的下一个使用者。
// 补偿 ROLLBACK 也失败时强制丢弃该连接（脏连接不回池），错误一并上报。
// 嵌套调用时检测到 ctx 中已有同一连接池的事务，直接传播（不再开新事务）；
// 共享同一 Pool 的不同 DAO 也复用该事务。ctx 中的事务属于其它连接池时返回 ErrTxOwnerMismatch，
// 不执行回调，也不开启第二个独立事务（不存在跨库原子事务）。
func (d *DBDao) Transaction(ctx context.Context, fn func(ctx context.Context) error) error {
	// 嵌套事务检测：ctx 中已有本连接池的事务则直接传播
	tx, err := d.txFor(ctx)
	if err != nil {
		return err
	}
	if tx != nil {
		return fn(ctx)
	}

	// 开启事务（始终走主库）。用专用连接而非 master.BeginTx：
	// 后者在 Commit 失败后已把连接归还池，无法再定位到那条连接补 ROLLBACK。
	conn, tx, err := d.beginTxConn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()

	// 将事务绑定到 ctx
	txCtx := context.WithValue(ctx, ctxTxKey{}, ctxTx{tx: tx, pool: d.pool})

	// 标记事务是否已终结（提交或回滚完成）
	settled := false
	// defer Rollback 兜底：如果回调 panic，确保事务回滚
	defer func() {
		if !settled {
			_ = tx.Rollback()
		}
	}()

	// 执行回调
	if err := fn(txCtx); err != nil {
		// 回滚
		if rbErr := tx.Rollback(); rbErr != nil {
			// 回滚错误与回调原始错误都用 %w 包装，两者均可 errors.Is 匹配
			return fmt.Errorf("%w: %w, original error: %w", ErrTxRollback, rbErr, err)
		}
		settled = true // 已终结（回滚完成），defer 不再重复 Rollback
		return err
	}

	// 提交
	if err := tx.Commit(); err != nil {
		settled = true // Tx 已结束，defer 的 tx.Rollback 只会返回 ErrTxDone
		if rbErr := rollbackCommitFailure(ctx, conn); rbErr != nil {
			return fmt.Errorf("%w: %w, rollback after commit failure: %w", ErrTxCommit, err, rbErr)
		}
		return fmt.Errorf("%w: %w", ErrTxCommit, err)
	}
	settled = true
	return nil
}

// beginTxConn 取一条主库专用连接并在其上开启事务。
// 缓存连接可能在取出后失效，Begin 报 driver.ErrBadConn 时换连接重试一次
// （对齐 database/sql.DB.BeginTx 的坏连接重试语义）。
func (d *DBDao) beginTxConn(ctx context.Context) (*sql.Conn, *sql.Tx, error) {
	for attempt := 0; ; attempt++ {
		conn, err := d.pool.master.Conn(ctx)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: %w", ErrTxBegin, err)
		}
		tx, err := conn.BeginTx(ctx, nil)
		if err == nil {
			return conn, tx, nil
		}
		_ = conn.Close()
		if attempt >= 1 || !errors.Is(err, driver.ErrBadConn) {
			return nil, nil, fmt.Errorf("%w: %w", ErrTxBegin, err)
		}
	}
}

// txRollbackTimeout 提交失败后补偿 ROLLBACK 的超时：原 ctx 可能已取消或超时，
// 派生独立超时避免连接卡死时 Transaction 永久挂起。
const txRollbackTimeout = 5 * time.Second

// rollbackCommitFailure 在提交失败的同一连接上补 ROLLBACK（三方言语句一致）。
// 连接已被 database/sql 判为坏连接（sql.ErrConnDone）时无需补偿：连接已丢弃，
// 服务端会在断开时回滚。补偿失败则强制丢弃连接，绝不把可能仍活动的事务交还连接池。
func rollbackCommitFailure(ctx context.Context, conn *sql.Conn) error {
	rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), txRollbackTimeout)
	defer cancel()
	_, err := conn.ExecContext(rbCtx, "ROLLBACK")
	if err == nil || errors.Is(err, sql.ErrConnDone) {
		return nil
	}
	// Raw 返回 driver.ErrBadConn 时 database/sql 关闭该连接而非归还池
	_ = conn.Raw(func(any) error { return driver.ErrBadConn })
	return err
}

// Close 关闭底层连接池。
func (d *DBDao) Close() error {
	if d.pool != nil {
		return d.pool.Close()
	}
	return nil
}
