// 本文件为 MySQL 集成测试共享的公共基础设施：
// 连接建立（可配置 DSN、不可达时门控跳过）、每进程唯一测试库与动态清表 helper。

package zcdb

import (
	"context"
	"database/sql"
	"fmt"
	"github.com/go-sql-driver/mysql"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// defaultMySQLTestMasterDSN 不指定默认数据库，仅用于探测 MySQL 与创建测试库。
const defaultMySQLTestMasterDSN = "root:root@tcp(127.0.0.1:3306)/?charset=utf8mb4&parseTime=true&loc=Local"

// mysqlTestMasterDSN 返回无库名的 MySQL 连接串，可由 ZCDB_TEST_MYSQL_DSN 覆盖。
func mysqlTestMasterDSN() string {
	return testDSNFromEnv("ZCDB_TEST_MYSQL_DSN", defaultMySQLTestMasterDSN)
}

// mysqlTestDatabaseName 返回本进程独占的 MySQL 测试库名。
// 固定前缀保证清理时只会触碰 zckg_test_integ_*，进程唯一后缀保证并发安全。
func mysqlTestDatabaseName() string {
	return "zckg_test_integ_" + testDBSuffix
}

// parseMySQLTestDSNError 解析 MySQL DSN 并补齐默认地址；允许省略结尾的 "/"。
func parseMySQLTestDSNError(dsn string) (*mysql.Config, error) {
	if !strings.Contains(dsn, ")/") && !strings.HasSuffix(dsn, "/") {
		if i := strings.IndexByte(dsn, '?'); i >= 0 {
			dsn = dsn[:i] + "/" + dsn[i:]
		} else {
			dsn += "/"
		}
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		return nil, err
	}
	if cfg.Addr == "" {
		cfg.Addr = "127.0.0.1:3306"
	}
	return cfg, nil
}

func parseMySQLTestDSN(t testing.TB, dsn string) *mysql.Config {
	t.Helper()
	cfg, err := parseMySQLTestDSNError(dsn)
	if err != nil {
		t.Fatalf("解析 ZCDB_TEST_MYSQL_DSN 失败: %v", err)
	}
	return cfg
}

// mysqlTestDatabaseDSN 构造指向本进程唯一测试库的 DSN。
// parseTime 控制驱动是否主动解析时间列；loc 为空时沿用基础 DSN 的 loc 配置。
func mysqlTestDatabaseDSN(t testing.TB, parseTime bool, loc string) string {
	t.Helper()
	cfg := parseMySQLTestDSN(t, mysqlTestMasterDSN())
	cfg.DBName = mysqlTestDatabaseName()
	cfg.ParseTime = parseTime
	if loc != "" {
		l, err := time.LoadLocation(loc)
		if err != nil {
			t.Fatalf("加载 MySQL 时区 %q 失败: %v", loc, err)
		}
		cfg.Loc = l
	}
	return cfg.FormatDSN()
}

var (
	mysqlTestDBOnce  sync.Once
	mysqlTestDBErr   error
	mysqlTestDBReady atomic.Bool
)

// ensureMySQLTestDatabase 每进程只创建一次唯一测试库。
// 所有错误通过 mysqlTestDBErr 返回，不在 Once.Do 内调用 t.Fatalf（Goexit 会让 Once 误判成功）。
func ensureMySQLTestDatabase(t testing.TB) {
	t.Helper()
	mysqlTestDBOnce.Do(func() {
		cfg, err := parseMySQLTestDSNError(mysqlTestMasterDSN())
		if err != nil {
			mysqlTestDBErr = fmt.Errorf("解析 ZCDB_TEST_MYSQL_DSN 失败: %w", err)
			return
		}
		cfg.DBName = ""
		db, err := sql.Open("mysql", cfg.FormatDSN())
		if err != nil {
			mysqlTestDBErr = fmt.Errorf("打开 mysql bootstrap 失败: %w", err)
			return
		}
		defer func() {
			if closeErr := db.Close(); closeErr != nil && mysqlTestDBErr == nil {
				mysqlTestDBErr = fmt.Errorf("关闭 mysql bootstrap 失败: %w", closeErr)
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := db.PingContext(ctx); err != nil {
			mysqlTestDBErr = fmt.Errorf("ping mysql bootstrap 失败: %w", err)
			return
		}
		if _, err := db.ExecContext(ctx, "CREATE DATABASE IF NOT EXISTS `"+mysqlTestDatabaseName()+"` DEFAULT CHARACTER SET utf8mb4"); err != nil {
			mysqlTestDBErr = fmt.Errorf("创建 mysql 测试库失败: %w", err)
			return
		}
		mysqlTestDBReady.Store(true)
	})
	if mysqlTestDBErr != nil {
		t.Fatalf("%v", mysqlTestDBErr)
	}
}

// cleanupMySQLTestDatabase 在 TestMain 结束时销毁本进程创建的唯一测试库。
func cleanupMySQLTestDatabase() {
	if !mysqlTestDBReady.Load() {
		return
	}
	cfg, err := parseMySQLTestDSNError(mysqlTestMasterDSN())
	if err != nil {
		fmt.Fprintf(os.Stderr, "cleanup mysql test database: parse DSN: %v\n", err)
		return
	}
	cfg.DBName = ""
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		fmt.Fprintf(os.Stderr, "cleanup mysql test database: open: %v\n", err)
		return
	}
	defer func() { _ = db.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := db.ExecContext(ctx, "DROP DATABASE IF EXISTS `"+mysqlTestDatabaseName()+"`"); err != nil {
		fmt.Fprintf(os.Stderr, "cleanup mysql test database %s: %v\n", mysqlTestDatabaseName(), err)
	}
}

// openMySQLCommentDAO 独立建连，不清理既有基线表；主从池连接本进程唯一测试库，供路由观测。
// 默认探测 DSN 由 mysqlTestMasterDSN() 提供（可用 ZCDB_TEST_MYSQL_DSN 覆盖），不可达时 Skip；
// 建连后的 DDL/构造错误均失败。
// docker run -d -p 3306:3306 -e MYSQL_ROOT_PASSWORD=root --name zcdb_test_mysql mysql:8.4
func openMySQLCommentDAO(t testing.TB, comment string, callback SlowSQLCallback) *DBDao {
	t.Helper()
	requireMySQLAvailable(t)
	ensureMySQLTestDatabase(t)
	dsn := mysqlTestDatabaseDSN(t, true, "")
	pool, err := NewPool(context.Background(), PoolConfig{DriverName: "mysql", DSN: dsn, SlaveDSNs: []string{dsn}, MaxOpenConns: 1})
	if err != nil {
		t.Fatalf("open mysql comment pool after reachability check: %v", err)
	}
	cleanupTestResource(t, "mysql comment pool", pool.Close)
	dao, err := NewDBDao(DBDaoConfig{Pool: pool, Dialect: "mysql", OnSQL: callback, TagName: "", Comment: comment})
	if err != nil {
		t.Fatalf("create mysql comment DAO: %v", err)
	}
	return dao
}

// requireMySQLAvailable 仅把 TCP 不可达视为环境缺失并跳过（ZCDB_REQUIRE_DB=1 时 Fatal）；
// 端口可达后的 sql.Open/Ping 失败说明驱动、DSN、认证或服务异常，必须 Fatal。
func requireMySQLAvailable(t testing.TB) {
	t.Helper()
	cfg := parseMySQLTestDSN(t, mysqlTestMasterDSN())
	cfg.DBName = ""
	requireTCPService(t, "mysql", cfg.Addr)
	db, err := sql.Open("mysql", cfg.FormatDSN())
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

// openMySQLTestDB 连接到本进程唯一测试库并清理其中所有旧表。
// docker run -d -p 3306:3306 -e MYSQL_ROOT_PASSWORD=root --name zcdb_test_mysql mysql:8.4
func openMySQLTestDB(t *testing.T) *DBDao {
	t.Helper()
	requireMySQLAvailable(t)
	ensureMySQLTestDatabase(t)
	pool, err := NewPool(context.Background(), PoolConfig{
		DriverName: "mysql",
		DSN:        mysqlTestDatabaseDSN(t, true, ""),
	})
	if err != nil {
		t.Fatalf("failed to open mysql test database after successful probe: %v", err)
	}
	cleanupTestResource(t, "mysql test pool", pool.Close)
	dao, err := NewDBDao(DBDaoConfig{Pool: pool, Dialect: "mysql", OnSQL: func(ctx context.Context, _ Grammar, elapsed time.Duration, sqlStr string, args []any) {
		slog.Default().Info("slow sql", "sql", sqlStr, "args", args)
	}, TagName: "", Comment: testComment})
	if err != nil {
		t.Fatalf("failed to open mysql: %v", err)
	}
	dropMySQLTables(t, dao)
	return dao
}

// dropMySQLTables 从 information_schema 动态枚举并清除当前测试库中的全部基表。
// 动态枚举保证不会漏掉任何集成测试建过的表；每创建/打开一个资源立即注册 cleanup，
// 避免任何中间失败导致连接泄漏。
func dropMySQLTables(t *testing.T, db *DBDao) {
	t.Helper()
	ctx := context.Background()
	rows, err := db.QueryPrimary(ctx, "SELECT table_name FROM information_schema.tables WHERE table_schema = DATABASE() AND table_type = 'BASE TABLE'")
	if err != nil {
		t.Fatalf("枚举 MySQL 测试表失败: %v", err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			t.Fatalf("读取 MySQL 表名失败: %v", err)
		}
		if !reSafeIdentifier.MatchString(name) {
			_ = rows.Close()
			t.Fatalf("非法的 MySQL 表名: %q", name)
		}
		tables = append(tables, name)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		t.Fatalf("枚举 MySQL 测试表迭代失败: %v", err)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("关闭 MySQL 表名结果集失败: %v", err)
	}
	for _, table := range tables {
		if _, err := db.Exec(ctx, "DROP TABLE IF EXISTS `"+table+"`"); err != nil {
			t.Errorf("清理 MySQL 表 %s 失败: %v", table, err)
		}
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
