// 本文件为 MySQL 集成测试共享的公共基础设施：
// 连接建立（不可达时门控跳过）、建表/清表 helper。

package zcdb

import (
	"context"
	"database/sql"
	_ "github.com/go-sql-driver/mysql"
	"log/slog"
	"testing"
	"time"
)

// mysqlTestMasterDSN 不指定默认数据库，仅用于探测 MySQL 与创建测试库。
const mysqlTestMasterDSN = "root:root@tcp(127.0.0.1:3306)/?charset=utf8mb4&parseTime=true&loc=Local"

// mysqlTestDatabaseDSN 让测试池的每个物理连接都默认选中 zckg_test_integ。
const mysqlTestDatabaseDSN = "root:root@tcp(127.0.0.1:3306)/zckg_test_integ?charset=utf8mb4&parseTime=true&loc=Local"

// openMySQLCommentDAO 独立建连，不清理既有基线表；主从池连接同一测试库，供路由观测。
// 默认探测 DSN 为 mysqlTestMasterDSN，不可达时 Skip；建连后的 DDL/构造错误均失败。
// docker run -d -p 3306:3306 -e MYSQL_ROOT_PASSWORD=root --name zcdb_test_mysql mysql:8.4
func openMySQLCommentDAO(t testing.TB, comment string, callback SlowSQLCallback) *DBDao {
	t.Helper()
	requireMySQLAvailable(t)
	probe, err := NewPool(context.Background(), PoolConfig{DriverName: "mysql", DSN: mysqlTestMasterDSN})
	if err != nil {
		t.Fatalf("open mysql probe after reachability check: %v", err)
	}
	t.Cleanup(func() {
		if err := probe.Close(); err != nil {
			t.Errorf("close mysql probe: %v", err)
		}
	})
	if _, err := probe.PickWriteDB().ExecContext(context.Background(), "CREATE DATABASE IF NOT EXISTS zckg_test_integ DEFAULT CHARACTER SET utf8mb4"); err != nil {
		t.Fatalf("create mysql test database: %v", err)
	}
	const dsn = "root:root@tcp(127.0.0.1:3306)/zckg_test_integ?charset=utf8mb4&parseTime=true&loc=Local"
	pool, err := NewPool(context.Background(), PoolConfig{DriverName: "mysql", DSN: dsn, SlaveDSNs: []string{dsn}, MaxOpenConns: 1})
	if err != nil {
		t.Fatalf("open mysql comment pool after successful probe: %v", err)
	}
	t.Cleanup(func() {
		if err := pool.Close(); err != nil {
			t.Errorf("close mysql comment pool: %v", err)
		}
	})
	dao, err := NewDBDao(pool, "mysql", callback, "", comment)
	if err != nil {
		t.Fatalf("create mysql comment DAO: %v", err)
	}
	return dao
}

// requireMySQLAvailable 仅把 TCP 不可达视为环境缺失并跳过；
// 端口可达后的 sql.Open/Ping 失败说明驱动、DSN、认证或服务异常，必须 Fatal。
func requireMySQLAvailable(t testing.TB) {
	t.Helper()
	requireTCPService(t, "mysql", "127.0.0.1:3306")
	db, err := sql.Open("mysql", mysqlTestMasterDSN)
	if err != nil {
		t.Fatalf("open mysql probe after reachability check: %v", err)
	}
	defer closeTestResource(t, "mysql probe DB", db.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		t.Fatalf("mysql reachable but ping failed: %v", err)
	}
}

// openMySQLTestDB 用无库名 DSN 探测并创建测试库，再以含库名 DSN 重建连接池，最后清理旧表。
// docker run -d -p 3306:3306 -e MYSQL_ROOT_PASSWORD=root --name zcdb_test_mysql mysql:8.4
func openMySQLTestDB(t *testing.T) *DBDao {
	t.Helper()
	requireMySQLAvailable(t)
	bootstrap, err := NewPool(context.Background(), PoolConfig{
		DriverName: "mysql",
		DSN:        mysqlTestMasterDSN,
	})
	if err != nil {
		t.Fatalf("failed to open mysql bootstrap after successful probe: %v", err)
	}
	if _, err := bootstrap.PickWriteDB().ExecContext(context.Background(), "CREATE DATABASE IF NOT EXISTS `zckg_test_integ` DEFAULT CHARACTER SET utf8mb4"); err != nil {
		if closeErr := bootstrap.Close(); closeErr != nil {
			t.Errorf("close mysql bootstrap pool after create failure: %v", closeErr)
		}
		t.Fatalf("failed to create database: %v", err)
	}
	if err := bootstrap.Close(); err != nil {
		t.Fatalf("failed to close mysql bootstrap pool: %v", err)
	}

	pool, err := NewPool(context.Background(), PoolConfig{
		DriverName: "mysql",
		DSN:        mysqlTestDatabaseDSN,
	})
	if err != nil {
		t.Fatalf("failed to open mysql test database after successful probe: %v", err)
	}
	t.Cleanup(func() {
		if err := pool.Close(); err != nil {
			t.Errorf("close mysql test pool: %v", err)
		}
	})
	dao, err := NewDBDao(pool, "mysql", func(ctx context.Context, _ Grammar, elapsed time.Duration, sqlStr string, args []any) {
		slog.Default().Info("slow sql", "sql", sqlStr, "args", args)
	}, "", testComment)
	if err != nil {
		t.Fatalf("failed to open mysql: %v", err)
	}

	// 清理旧表
	dropMySQLTables(t, dao)
	return dao
}

// dropMySQLTables 清除所有测试用表。
// 表名清单必须覆盖所有集成测试建过的表（含 setupMySQLNewApiTables 的
// events/wallets/archive/colors/names_cs）：新 API 测试虽在自身开头清理，
// 但用例中途崩溃时清理不会执行，只有这里的开场清理能消除残留表。
// DROP 错误刻意忽略：DROP TABLE IF EXISTS 在表不存在时不报错，其余异常
// （连接断开、权限不足）会在紧随其后的建表或查询处以更明确的错误暴露，
// 在此 Fatal 只会掩盖真实失败点。
func dropMySQLTables(t *testing.T, db *DBDao) {
	t.Helper()
	tables := []string{"users_archive", "profiles", "orders", "users",
		"numeric_test", "datetime_test", "string_test", "binary_test", "bool_test",
		"json_conv_test", "articles", "bit_test", "text_time_test", "zero_date_test",
		"events", "wallets", "archive", "colors", "names_cs", "empty_t"}
	for _, table := range tables {
		_, _ = db.Exec(context.Background(), "DROP TABLE IF EXISTS `"+table+"`")
	}
}

// setupMySQLUsersTable 创建 MySQL 版 users 表并预填 5 条数据。
func setupMySQLUsersTable(t *testing.T, db *DBDao) {
	t.Helper()
	mustExec(t, db, `CREATE TABLE users (
		id     BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY,
		name   VARCHAR(64) NOT NULL,
		age    INT NULL,
		email  VARCHAR(128) NULL,
		status VARCHAR(16) NOT NULL DEFAULT 'active',
		UNIQUE KEY uk_email (email)
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`)
	mustExec(t, db, `INSERT INTO users (name, age, email, status) VALUES
		('alice', 25, 'alice@test.com', 'active'),
		('bob', 30, 'bob@test.com', 'active'),
		('charlie', 35, 'charlie@test.com', 'inactive'),
		('diana', 28, 'diana@test.com', 'active'),
		('eve', NULL, 'eve@test.com', 'inactive')`)
}

// setupMySQLOrdersTable 创建 MySQL 版 orders 表并预填数据。
func setupMySQLOrdersTable(t *testing.T, db *DBDao) {
	t.Helper()
	mustExec(t, db, `CREATE TABLE orders (
		id      BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY,
		user_id BIGINT UNSIGNED NOT NULL,
		amount  DECIMAL(10,2) NOT NULL,
		product VARCHAR(64) NULL,
		KEY idx_user (user_id)
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`)
	mustExec(t, db, `INSERT INTO orders (user_id, amount, product) VALUES
		(1, 50.00, 'Book'),
		(1, 120.00, 'Laptop'),
		(2, 80.00, 'Phone'),
		(2, 200.00, 'TV'),
		(3, 30.00, 'Pen'),
		(4, 150.00, 'Camera')`)
}

// setupMySQLProfilesTable 创建 MySQL 版 profiles 表并预填数据。
func setupMySQLProfilesTable(t *testing.T, db *DBDao) {
	t.Helper()
	mustExec(t, db, `CREATE TABLE profiles (
		id      BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY,
		user_id BIGINT UNSIGNED NOT NULL,
		bio     TEXT,
		active  BIGINT UNSIGNED DEFAULT 1,
		KEY idx_user (user_id)
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`)
	mustExec(t, db, `INSERT INTO profiles (user_id, bio, active) VALUES
		(1, 'Alice bio', 99),
		(2, 'Bob bio', 99),
		(3, 'Charlie bio', 99)`)
}

// setupMySQLNewApiTables 清理并创建 MySQL 新增 API 测试专用表。
func setupMySQLNewApiTables(t *testing.T, db *DBDao) {
	t.Helper()
	for _, table := range []string{"events", "wallets", "archive", "colors", "names_cs"} {
		mustExec(t, db, "DROP TABLE IF EXISTS `"+table+"`")
	}
}

// setupMySQLEventsTable 创建 events 表（WhereDate 测试用）。
func setupMySQLEventsTable(t *testing.T, db *DBDao) {
	t.Helper()
	mustExec(t, db, `CREATE TABLE events (
		id          BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY,
		happened_at DATETIME NOT NULL
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`)
	mustExec(t, db, `INSERT INTO events (happened_at) VALUES
		('2024-06-15 10:00:00'),
		('2024-06-16 08:30:00'),
		('2024-06-15 23:59:59')`)
}

// setupMySQLWalletsTable 创建 wallets 表（Increment/Decrement 测试用）。
func setupMySQLWalletsTable(t *testing.T, db *DBDao) {
	t.Helper()
	mustExec(t, db, `CREATE TABLE wallets (
		id      BIGINT UNSIGNED NOT NULL PRIMARY KEY,
		balance BIGINT NOT NULL,
		points  BIGINT NOT NULL
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`)
	mustExec(t, db, `INSERT INTO wallets (id, balance, points) VALUES (1, 100, 10), (2, 200, 20)`)
}

// setupMySQLArchiveTable 创建 archive 表（InsertOrIgnoreUsing 测试用）。
func setupMySQLArchiveTable(t *testing.T, db *DBDao) {
	t.Helper()
	mustExec(t, db, `CREATE TABLE archive (
		id    BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY,
		name  VARCHAR(64) NOT NULL,
		email VARCHAR(128) NULL,
		UNIQUE KEY uk_email (email)
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`)
	mustExec(t, db, `INSERT INTO archive (name, email) VALUES
		('alice', 'alice@test.com'),
		('zoe', 'zoe@test.com')`)
}

// setupMySQLColorsTable 创建 colors 表（CrossJoinOn 测试用）。
func setupMySQLColorsTable(t *testing.T, db *DBDao) {
	t.Helper()
	mustExec(t, db, `CREATE TABLE colors (
		id   BIGINT UNSIGNED NOT NULL PRIMARY KEY,
		name VARCHAR(16) NOT NULL
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`)
	mustExec(t, db, `INSERT INTO colors (id, name) VALUES (1, 'red'), (2, 'blue')`)
}

// setupMySQLNamesCsTable 创建大小写混合的名字表（Like caseSensitive 测试用）。
func setupMySQLNamesCsTable(t *testing.T, db *DBDao) {
	t.Helper()
	mustExec(t, db, `CREATE TABLE names_cs (
		id   BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY,
		name VARCHAR(64) NOT NULL
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`)
	mustExec(t, db, `INSERT INTO names_cs (name) VALUES ('alice'), ('Alice'), ('BOB')`)
}
