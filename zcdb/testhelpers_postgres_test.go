// 本文件为 PostgreSQL 集成测试共享的公共基础设施：
// 连接建立（不可达时门控跳过）、建表/清表 helper。

package zcdb

import (
	"context"
	"database/sql"
	_ "github.com/lib/pq"
	"log/slog"
	"testing"
	"time"
)

// requirePgAvailable 仅把 TCP 不可达视为环境缺失并跳过；
// 端口可达后的 sql.Open/Ping 失败说明驱动、DSN、认证或服务异常，必须 Fatal。
func requirePgAvailable(t testing.TB) {
	t.Helper()
	requireTCPService(t, "postgres", "127.0.0.1:5432")
	db, err := sql.Open("postgres", "host=127.0.0.1 port=5432 user=postgres password=root sslmode=disable")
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

// openPgCommentDAO 在 postgres 库建立独立主从池，不触碰既有基线表。
// DSN: host=127.0.0.1 port=5432 user=postgres password=root sslmode=disable dbname=postgres。
// 外部数据库不可达时 Skip，成功建连后的错误均失败。
// docker run -d --name zcdb_test_postgres -e POSTGRES_PASSWORD=root -p 5432:5432 postgres:15
func openPgCommentDAO(t testing.TB, comment string, callback SlowSQLCallback) *DBDao {
	t.Helper()
	requirePgAvailable(t)
	const dsn = "host=127.0.0.1 port=5432 user=postgres password=root sslmode=disable dbname=postgres"
	pool, err := NewPool(context.Background(), PoolConfig{DriverName: "postgres", DSN: dsn, MaxOpenConns: 1})
	if err != nil {
		t.Fatalf("open postgres comment pool after reachability check: %v", err)
	}
	t.Cleanup(func() {
		if err := pool.Close(); err != nil {
			t.Errorf("close postgres comment pool: %v", err)
		}
	})
	if err := pool.AddSlave(context.Background(), dsn); err != nil {
		t.Fatalf("add postgres read connection after successful probe: %v", err)
	}
	dao, err := NewDBDao(pool, "postgres", callback, "", comment)
	if err != nil {
		t.Fatalf("create postgres comment DAO: %v", err)
	}
	return dao
}

// openPgTestDB 打开 PostgreSQL 连接，自动创建测试数据库（若不存在），然后清理并重建 users/orders 相关表，保证测试隔离。
// docker run -d --name zcdb_test_postgres -e POSTGRES_PASSWORD=root -p 5432:5432 postgres:15
func openPgTestDB(t *testing.T) *DBDao {
	t.Helper()
	requirePgAvailable(t)

	pool, err := NewPool(context.Background(), PoolConfig{
		DriverName: "postgres",
		DSN:        "host=127.0.0.1 port=5432 user=postgres password=root sslmode=disable",
	})
	if err != nil {
		t.Fatalf("open postgres bootstrap after reachability check: %v", err)
	}
	dao, err := NewDBDao(pool, "postgres", func(ctx context.Context, _ Grammar, elapsed time.Duration, sqlStr string, args []any) {
		slog.Default().Info("slow sql", "sql", sqlStr, "args", args)
	}, "", testComment)
	if err != nil {
		t.Fatalf("failed to open postgres: %v", err)
	}
	if err := dao.Pool().Ping(context.Background()); err != nil {
		t.Fatalf("failed to ping postgres: %v", err)
	}
	// 创建测试数据库（若不存在）
	exists, err := dao.Builder().Table("pg_database").Where("datname", "=", "zckg_test_integ").Exists(context.Background())
	if err != nil {
		t.Fatalf("failed to check database existence: %v", err)
	}
	if !exists {
		_, err = dao.Exec(context.Background(), "CREATE DATABASE zckg_test_integ")
		if err != nil {
			t.Fatalf("failed to create database: %v", err)
		}
	}
	closeTestResource(t, "bootstrap postgres DAO", dao.Close)

	// 重新连接到测试数据库
	pool, err = NewPool(context.Background(), PoolConfig{
		DriverName: "postgres",
		DSN:        "host=127.0.0.1 port=5432 user=postgres password=root sslmode=disable dbname=zckg_test_integ",
	})
	if err != nil {
		t.Fatalf("failed to open postgres: %v", err)
	}
	dao, err = NewDBDao(pool, "postgres", func(ctx context.Context, _ Grammar, elapsed time.Duration, sqlStr string, args []any) {
		slog.Default().Info("slow sql", "sql", sqlStr, "args", args)
	}, "", testComment)
	if err != nil {
		t.Fatalf("failed to open postgres: %v", err)
	}
	if err := dao.Pool().Ping(context.Background()); err != nil {
		t.Fatalf("failed to ping postgres: %v", err)
	}
	cleanupTestResource(t, "postgres DAO", dao.Close)

	// 清理旧表
	dropPgTables(t, dao)
	return dao
}

// dropPgTables 清除所有测试用表。
// 表名清单必须覆盖所有集成测试建过的表（含 setupPgNewApiTables 的
// events/wallets/archive/colors/names_cs/empty_t）：新 API 测试虽在自身开头清理，
// 但用例中途崩溃时清理不会执行，只有这里的开场清理能消除残留表。
// DROP 错误刻意忽略：DROP TABLE IF EXISTS 在表不存在时不报错，其余异常
// （连接断开、权限不足）会在紧随其后的建表或查询处以更明确的错误暴露，
// 在此 Fatal 只会掩盖真实失败点。
func dropPgTables(t *testing.T, db *DBDao) {
	t.Helper()
	tables := []string{"users_archive", "orders", "profiles", "users",
		"numeric_test", "string_test", "bool_test", "datetime_test",
		"binary_test", "json_test", "uuid_test", "network_test",
		"array_test", "money_test", "json_conv_test",
		"byte_num_test", "byte_bool_test", "ptr_test", "json_err_test",
		"articles", "bit_test", "json_date_test",
		"events", "wallets", "archive", "colors", "names_cs", "empty_t"}
	for _, table := range tables {
		_, _ = db.Exec(context.Background(), "DROP TABLE IF EXISTS "+table+" CASCADE")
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
