// 本文件为 PostgreSQL 集成测试共享的公共基础设施：
// 连接建立（可配置 DSN、不可达时门控跳过）、每进程唯一测试库与动态清表 helper。

package zcdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"github.com/lib/pq"
	"log/slog"
	"net"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// defaultPgTestBaseDSN 不带 dbname，仅用于探测 PostgreSQL 与创建测试库。
const defaultPgTestBaseDSN = "host=127.0.0.1 port=5432 user=postgres password=root sslmode=disable"

// pgTestBaseDSN 返回无 dbname 的 PostgreSQL 连接串，可由 ZCDB_TEST_PG_DSN 覆盖。
func pgTestBaseDSN() string {
	return testDSNFromEnv("ZCDB_TEST_PG_DSN", defaultPgTestBaseDSN)
}

// pgTestDatabaseName 返回本进程独占的 PostgreSQL 测试库名。
func pgTestDatabaseName() string {
	return "zckg_test_integ_" + testDBSuffix
}

// parsePgTestDSN 兼容 lib/pq 的 key=value 与 postgres:// URL 两种形式。
func parsePgTestDSNError(dsn string) (map[string]string, string, error) {
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		u, err := url.Parse(dsn)
		if err != nil {
			return nil, "", fmt.Errorf("解析 PostgreSQL URL DSN 失败: %w", err)
		}
		kv := map[string]string{}
		if u.User != nil {
			kv["user"] = u.User.Username()
			if pass, ok := u.User.Password(); ok {
				kv["password"] = pass
			}
		}
		host, port, err := net.SplitHostPort(u.Host)
		if err != nil {
			host, port = u.Host, "5432"
		}
		if host != "" {
			kv["host"] = host
		}
		if port != "" {
			kv["port"] = port
		}
		for k, vals := range u.Query() {
			if len(vals) > 0 {
				kv[k] = vals[0]
			}
		}
		dbName := strings.TrimPrefix(u.Path, "/")
		return kv, dbName, nil
	}
	kv := map[string]string{}
	dbName := ""
	for i := 0; i < len(dsn); {
		for i < len(dsn) && (dsn[i] == ' ' || dsn[i] == '\t' || dsn[i] == '\n') {
			i++
		}
		if i >= len(dsn) {
			break
		}
		start := i
		for i < len(dsn) && dsn[i] != '=' && dsn[i] != ' ' && dsn[i] != '\t' && dsn[i] != '\n' {
			i++
		}
		if i >= len(dsn) || dsn[i] != '=' {
			return nil, "", fmt.Errorf("PostgreSQL DSN 缺少 '=': %q", dsn[start:])
		}
		key := strings.ToLower(dsn[start:i])
		i++
		var val string
		if i < len(dsn) && dsn[i] == '\'' {
			i++
			start = i
			for i < len(dsn) && dsn[i] != '\'' {
				i++
			}
			if i >= len(dsn) {
				return nil, "", fmt.Errorf("PostgreSQL DSN 引号未闭合: %q", key)
			}
			val = dsn[start:i]
			i++
		} else {
			start = i
			for i < len(dsn) && dsn[i] != ' ' && dsn[i] != '\t' && dsn[i] != '\n' {
				i++
			}
			val = dsn[start:i]
		}
		if key == "dbname" {
			dbName = val
		} else {
			kv[key] = val
		}
	}
	return kv, dbName, nil
}

func parsePgTestDSN(t testing.TB, dsn string) (map[string]string, string) {
	t.Helper()
	kv, dbName, err := parsePgTestDSNError(dsn)
	if err != nil {
		t.Fatalf("解析 ZCDB_TEST_PG_DSN 失败: %v", err)
	}
	return kv, dbName
}

// formatPgTestDSN 按 key=value 形式输出 DSN；键排序保证确定性。
func formatPgTestDSN(kv map[string]string, dbName string) string {
	keys := make([]string, 0, len(kv))
	for k := range kv {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys)+1)
	for _, k := range keys {
		v := kv[k]
		if strings.ContainsAny(v, " \t\n'\\") {
			v = "'" + strings.ReplaceAll(v, "'", "\\'") + "'"
		}
		parts = append(parts, k+"="+v)
	}
	if dbName != "" {
		parts = append(parts, "dbname='"+dbName+"'")
	}
	return strings.Join(parts, " ")
}

// pgTestDatabaseDSN 返回指向本进程唯一测试库的 PostgreSQL DSN。
func pgTestDatabaseDSN(t testing.TB) string {
	t.Helper()
	kv, _ := parsePgTestDSN(t, pgTestBaseDSN())
	return formatPgTestDSN(kv, pgTestDatabaseName())
}

// pgTestAddr 从 DSN 中解析 TCP 地址，供端口可达性门控使用。
func pgTestAddr(kv map[string]string) string {
	host := kv["host"]
	if host == "" {
		host = "127.0.0.1"
	}
	if i := strings.IndexByte(host, ','); i >= 0 {
		host = host[:i]
	}
	port := kv["port"]
	if port == "" {
		port = "5432"
	}
	return net.JoinHostPort(host, port)
}

// requirePgAvailable 仅把 TCP 不可达视为环境缺失并跳过（ZCDB_REQUIRE_DB=1 时 Fatal）；
// 端口可达后的 sql.Open/Ping 失败说明驱动、DSN、认证或服务异常，必须 Fatal。
func requirePgAvailable(t testing.TB) {
	t.Helper()
	kv, _ := parsePgTestDSN(t, pgTestBaseDSN())
	requireTCPService(t, "postgres", pgTestAddr(kv))
	db, err := sql.Open("postgres", formatPgTestDSN(kv, ""))
	if err != nil {
		t.Fatalf("open postgres probe after reachability check: %v", err)
	}
	defer closeTestResource(t, "postgres probe DB", db.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		t.Fatalf("postgres reachable but ping failed: %v", err)
	}
}

var (
	pgTestDBOnce  sync.Once
	pgTestDBErr   error
	pgTestDBReady atomic.Bool
)

// ensurePgTestDatabase 每进程只创建一次唯一测试库。
// 所有错误通过 pgTestDBErr 返回，不在 Once.Do 内调用 t.Fatalf（Goexit 会让 Once 误判成功）。
func ensurePgTestDatabase(t testing.TB) {
	t.Helper()
	pgTestDBOnce.Do(func() {
		kv, _, err := parsePgTestDSNError(pgTestBaseDSN())
		if err != nil {
			pgTestDBErr = err
			return
		}
		db, err := sql.Open("postgres", formatPgTestDSN(kv, ""))
		if err != nil {
			pgTestDBErr = fmt.Errorf("打开 postgres bootstrap 失败: %w", err)
			return
		}
		defer func() {
			if closeErr := db.Close(); closeErr != nil && pgTestDBErr == nil {
				pgTestDBErr = fmt.Errorf("关闭 postgres bootstrap 失败: %w", closeErr)
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := db.PingContext(ctx); err != nil {
			pgTestDBErr = fmt.Errorf("ping postgres bootstrap 失败: %w", err)
			return
		}
		if _, err := db.ExecContext(ctx, "CREATE DATABASE \""+pgTestDatabaseName()+"\""); err != nil {
			var pgErr *pq.Error
			if !(errors.As(err, &pgErr) && string(pgErr.Code) == "42P04") {
				pgTestDBErr = fmt.Errorf("创建 postgres 测试库失败: %w", err)
				return
			}
		}
		pgTestDBReady.Store(true)
	})
	if pgTestDBErr != nil {
		t.Fatalf("%v", pgTestDBErr)
	}
}

// cleanupPgTestDatabase 在 TestMain 结束时销毁本进程创建的唯一测试库。
func cleanupPgTestDatabase() {
	if !pgTestDBReady.Load() {
		return
	}
	kv, _, err := parsePgTestDSNError(pgTestBaseDSN())
	if err != nil {
		fmt.Fprintf(os.Stderr, "cleanup postgres test database: %v\n", err)
		return
	}
	db, err := sql.Open("postgres", formatPgTestDSN(kv, ""))
	if err != nil {
		fmt.Fprintf(os.Stderr, "cleanup postgres test database: open: %v\n", err)
		return
	}
	defer func() { _ = db.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := db.ExecContext(ctx, "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = $1 AND pid <> pg_backend_pid()", pgTestDatabaseName()); err != nil {
		fmt.Fprintf(os.Stderr, "cleanup postgres test database: terminate backends: %v\n", err)
	}
	if _, err := db.ExecContext(ctx, "DROP DATABASE IF EXISTS \""+pgTestDatabaseName()+"\""); err != nil {
		fmt.Fprintf(os.Stderr, "cleanup postgres test database %s: %v\n", pgTestDatabaseName(), err)
	}
}

// openPgCommentDAO 在本进程唯一测试库建立独立主从池，不触碰 postgres 基线库。
// 默认探测 DSN 由 pgTestBaseDSN() 提供（可用 ZCDB_TEST_PG_DSN 覆盖），不可达时 Skip；
// 成功建连后的错误均失败。
// docker run -d --name zcdb_test_postgres -e POSTGRES_PASSWORD=root -p 5432:5432 postgres:15
func openPgCommentDAO(t testing.TB, comment string, callback SlowSQLCallback) *DBDao {
	t.Helper()
	requirePgAvailable(t)
	ensurePgTestDatabase(t)
	dsn := pgTestDatabaseDSN(t)
	pool, err := NewPool(context.Background(), PoolConfig{DriverName: "postgres", DSN: dsn, MaxOpenConns: 1})
	if err != nil {
		t.Fatalf("open postgres comment pool after reachability check: %v", err)
	}
	cleanupTestResource(t, "postgres comment pool", pool.Close)
	if err := pool.AddSlave(context.Background(), dsn); err != nil {
		t.Fatalf("add postgres read connection after successful probe: %v", err)
	}
	dao, err := NewDBDao(DBDaoConfig{Pool: pool, Dialect: "postgres", OnSQL: callback, TagName: "", Comment: comment})
	if err != nil {
		t.Fatalf("create postgres comment DAO: %v", err)
	}
	return dao
}

// openPgTestDB 连接到本进程唯一 PostgreSQL 测试库并清理其中所有旧表与自定义 schema。
// docker run -d --name zcdb_test_postgres -e POSTGRES_PASSWORD=root -p 5432:5432 postgres:15
func openPgTestDB(t *testing.T) *DBDao {
	t.Helper()
	requirePgAvailable(t)
	ensurePgTestDatabase(t)
	pool, err := NewPool(context.Background(), PoolConfig{
		DriverName: "postgres",
		DSN:        pgTestDatabaseDSN(t),
	})
	if err != nil {
		t.Fatalf("failed to open postgres test database after successful probe: %v", err)
	}
	cleanupTestResource(t, "postgres test pool", pool.Close)
	dao, err := NewDBDao(DBDaoConfig{Pool: pool, Dialect: "postgres", OnSQL: func(ctx context.Context, _ Grammar, elapsed time.Duration, sqlStr string, args []any) {
		slog.Default().Info("slow sql", "sql", sqlStr, "args", args)
	}, TagName: "", Comment: testComment})
	if err != nil {
		t.Fatalf("failed to open postgres: %v", err)
	}
	if err := dao.Pool().Ping(context.Background()); err != nil {
		t.Fatalf("failed to ping postgres: %v", err)
	}
	dropPgTables(t, dao)
	return dao
}

// dropPgTables 从系统目录动态枚举并清除当前测试库中的全部表与自定义 schema。
// 动态枚举保证不会漏掉任何集成测试建过的表或临时 schema。
func dropPgTables(t *testing.T, db *DBDao) {
	t.Helper()
	ctx := context.Background()
	rows, err := db.QueryPrimary(ctx, "SELECT schemaname, tablename FROM pg_tables WHERE schemaname NOT LIKE 'pg\\_%' AND schemaname <> 'information_schema'")
	if err != nil {
		t.Fatalf("枚举 PostgreSQL 测试表失败: %v", err)
	}
	type tableRef struct{ schema, name string }
	var tables []tableRef
	for rows.Next() {
		var schema, name string
		if err := rows.Scan(&schema, &name); err != nil {
			_ = rows.Close()
			t.Fatalf("读取 PostgreSQL 表名失败: %v", err)
		}
		if !reSafeIdentifier.MatchString(schema) || !reSafeIdentifier.MatchString(name) {
			_ = rows.Close()
			t.Fatalf("非法的 PostgreSQL 标识符: %q.%q", schema, name)
		}
		tables = append(tables, tableRef{schema: schema, name: name})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		t.Fatalf("枚举 PostgreSQL 测试表迭代失败: %v", err)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("关闭 PostgreSQL 表名结果集失败: %v", err)
	}
	for _, tb := range tables {
		if _, err := db.Exec(ctx, `DROP TABLE IF EXISTS "`+tb.schema+`"."`+tb.name+`" CASCADE`); err != nil {
			t.Errorf("清理 PostgreSQL 表 %s.%s 失败: %v", tb.schema, tb.name, err)
		}
	}
	// 删除测试中创建的自定义 schema（如 schema_inspector 用例）
	schemaRows, err := db.QueryPrimary(ctx, "SELECT schema_name FROM information_schema.schemata WHERE left(schema_name, 3) <> 'pg_' AND schema_name <> 'information_schema' AND schema_name <> 'public'")
	if err != nil {
		t.Fatalf("枚举 PostgreSQL 测试 schema 失败: %v", err)
	}
	var schemas []string
	for schemaRows.Next() {
		var name string
		if err := schemaRows.Scan(&name); err != nil {
			_ = schemaRows.Close()
			t.Fatalf("读取 PostgreSQL schema 名失败: %v", err)
		}
		if !reSafeIdentifier.MatchString(name) {
			_ = schemaRows.Close()
			t.Fatalf("非法的 PostgreSQL schema 名: %q", name)
		}
		schemas = append(schemas, name)
	}
	if err := schemaRows.Err(); err != nil {
		_ = schemaRows.Close()
		t.Fatalf("枚举 PostgreSQL 测试 schema 迭代失败: %v", err)
	}
	if err := schemaRows.Close(); err != nil {
		t.Fatalf("关闭 PostgreSQL schema 结果集失败: %v", err)
	}
	for _, name := range schemas {
		if _, err := db.Exec(ctx, `DROP SCHEMA IF EXISTS "`+name+`" CASCADE`); err != nil {
			t.Errorf("清理 PostgreSQL schema %s 失败: %v", name, err)
		}
	}
}

// setupPgUsersTable 创建 PostgreSQL 版 users 表并预填 5 条数据。
func setupPgUsersTable(t *testing.T, db *DBDao) {
	t.Helper()
	mustExec(t, db, `CREATE TABLE users (
		id     BIGSERIAL PRIMARY KEY,
		name   VARCHAR(64) NOT NULL,
		age    INT NULL,
		email  VARCHAR(128) NULL UNIQUE,
		status VARCHAR(16) NOT NULL DEFAULT 'active'
	)`)
	mustExec(t, db, `INSERT INTO users (name, age, email, status) VALUES
		('alice', 25, 'alice@test.com', 'active'),
		('bob', 30, 'bob@test.com', 'active'),
		('charlie', 35, 'charlie@test.com', 'inactive'),
		('diana', 28, 'diana@test.com', 'active'),
		('eve', NULL, 'eve@test.com', 'inactive')`)
}

// setupPgProfilesTable 创建 PostgreSQL 版 profiles 表并预填数据。
func setupPgProfilesTable(t *testing.T, db *DBDao) {
	t.Helper()
	mustExec(t, db, `CREATE TABLE profiles (
		id      BIGSERIAL PRIMARY KEY,
		user_id BIGINT NOT NULL,
		bio     VARCHAR(255) NULL,
		active  BIGINT DEFAULT 1
	)`)
	mustExec(t, db, `INSERT INTO profiles (user_id, bio, active) VALUES
		(1, 'Alice bio', 99),
		(2, 'Bob bio', 99),
		(3, 'Charlie bio', 99)`)
}

// setupPgOrdersTable 创建 PostgreSQL 版 orders 表并预填数据。
func setupPgOrdersTable(t *testing.T, db *DBDao) {
	t.Helper()
	mustExec(t, db, `CREATE TABLE orders (
		id      BIGSERIAL PRIMARY KEY,
		user_id BIGINT NOT NULL,
		amount  DECIMAL(10,2) NOT NULL,
		product VARCHAR(64) NULL
	)`)
	mustExec(t, db, `INSERT INTO orders (user_id, amount, product) VALUES
		(1, 50.00, 'Book'),
		(1, 120.00, 'Laptop'),
		(2, 80.00, 'Phone'),
		(2, 200.00, 'TV'),
		(3, 30.00, 'Pen'),
		(4, 150.00, 'Camera')`)
}

// setupPgNewApiTables 清理 PG 新增 API 测试专用表。
func setupPgNewApiTables(t *testing.T, db *DBDao) {
	t.Helper()
	for _, table := range []string{"events", "wallets", "archive", "colors", "names_cs", "empty_t"} {
		mustExec(t, db, "DROP TABLE IF EXISTS \""+table+"\"")
	}
}

// setupPgEventsTable 创建 events 表（WhereDate 测试用）。
func setupPgEventsTable(t *testing.T, db *DBDao) {
	t.Helper()
	mustExec(t, db, `CREATE TABLE events (
		id          BIGSERIAL PRIMARY KEY,
		happened_at TIMESTAMP NOT NULL
	)`)
	mustExec(t, db, `INSERT INTO events (happened_at) VALUES
		('2024-06-15 10:00:00'),
		('2024-06-16 08:30:00'),
		('2024-06-15 23:59:59')`)
}

// setupPgWalletsTable 创建 wallets 表（Increment/Decrement 测试用）。
func setupPgWalletsTable(t *testing.T, db *DBDao) {
	t.Helper()
	mustExec(t, db, `CREATE TABLE wallets (
		id      BIGINT PRIMARY KEY,
		balance BIGINT NOT NULL,
		points  BIGINT NOT NULL
	)`)
	mustExec(t, db, `INSERT INTO wallets (id, balance, points) VALUES (1, 100, 10), (2, 200, 20)`)
}

// setupPgArchiveTable 创建 archive 表（InsertOrIgnoreUsing 测试用）。
func setupPgArchiveTable(t *testing.T, db *DBDao) {
	t.Helper()
	mustExec(t, db, `CREATE TABLE archive (
		id    BIGSERIAL PRIMARY KEY,
		name  VARCHAR(64) NOT NULL,
		email VARCHAR(128) UNIQUE
	)`)
	mustExec(t, db, `INSERT INTO archive (name, email) VALUES
		('alice', 'alice@test.com'),
		('zoe', 'zoe@test.com')`)
}

// setupPgColorsTable 创建 colors 表（CrossJoinOn 测试用）。
func setupPgColorsTable(t *testing.T, db *DBDao) {
	t.Helper()
	mustExec(t, db, `CREATE TABLE colors (
		id   BIGINT PRIMARY KEY,
		name VARCHAR(16) NOT NULL
	)`)
	mustExec(t, db, `INSERT INTO colors (id, name) VALUES (1, 'red'), (2, 'blue')`)
}

// setupPgNamesCsTable 创建大小写混合的名字表（Like caseSensitive 测试用）。
func setupPgNamesCsTable(t *testing.T, db *DBDao) {
	t.Helper()
	mustExec(t, db, `CREATE TABLE names_cs (
		id   BIGSERIAL PRIMARY KEY,
		name VARCHAR(64) NOT NULL
	)`)
	mustExec(t, db, `INSERT INTO names_cs (name) VALUES ('alice'), ('Alice'), ('BOB')`)
}
