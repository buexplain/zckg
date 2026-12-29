// 本文件为 PostgreSQL 集成测试——Pool（与 pool_mysql_integration_test.go 镜像）。
// 测试需真实数据库连接，连接与建表 helper 见 testhelpers_postgres_test.go。
package zcdb

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"
)

func pgTestBaseNoDB(t testing.TB) string {
	t.Helper()
	kv, _ := parsePgTestDSN(t, pgTestBaseDSN())
	return formatPgTestDSN(kv, "")
}

// TestPgInteg_AddSlave_Success 验证 AddSlave 成功添加从库后，PickReadDB 返回从库连接而非主库。
func TestPgInteg_AddSlave_Success(t *testing.T) {
	db := openPgTestDB(t)
	setupPgUsersTable(t, db)

	pool := db.Pool()
	if readDB := pool.PickReadDB(context.Background()); readDB != pool.PickWriteDB() {
		t.Fatalf("expected PickReadDB to return master before AddSlave")
	}

	slaveDSN := pgTestDatabaseDSN(t)
	if err := pool.AddSlave(context.Background(), slaveDSN); err != nil {
		t.Fatalf("AddSlave error: %v", err)
	}

	readDB := pool.PickReadDB(context.Background())
	if readDB == pool.PickWriteDB() {
		t.Errorf("expected PickReadDB to return slave after AddSlave, got master")
	}
	if err := pool.Ping(context.Background()); err != nil {
		t.Errorf("Ping error after AddSlave: %v", err)
	}
	type row struct {
		Name string `db:"name"`
	}
	var rows []row
	err := db.Builder().Table("users").Select("name").OrderBy("id", "ASC").Find(context.Background(), &rows)
	assertNoError(t, err)
	if len(rows) != 5 {
		t.Errorf("expected 5 rows from slave, got %d", len(rows))
	}
}

// TestPgInteg_AddSlave_InvalidDSN 验证 AddSlave 使用无效 DSN 时返回错误且不破坏连接池状态。
func TestPgInteg_AddSlave_InvalidDSN(t *testing.T) {
	db := openPgTestDB(t)
	pool := db.Pool()

	badDSN := "host=127.0.0.1 port=54329 user=postgres password=wrong sslmode=disable dbname=nonexistent"
	if err := pool.AddSlave(context.Background(), badDSN); err == nil {
		t.Fatalf("expected error for invalid slave DSN, got nil")
	}
	if readDB := pool.PickReadDB(context.Background()); readDB != pool.PickWriteDB() {
		t.Errorf("expected PickReadDB to return master after failed AddSlave")
	}
	if err := pool.Ping(context.Background()); err != nil {
		t.Errorf("Ping error after failed AddSlave: %v", err)
	}
}

// TestPgInteg_AddSlave_Multiple 验证添加多个从库后，PickReadDB 始终返回从库之一。
func TestPgInteg_AddSlave_Multiple(t *testing.T) {
	db := openPgTestDB(t)
	pool := db.Pool()

	slaveDSN := pgTestDatabaseDSN(t)
	for i := 0; i < 3; i++ {
		if err := pool.AddSlave(context.Background(), slaveDSN); err != nil {
			t.Fatalf("AddSlave #%d error: %v", i, err)
		}
	}
	masterDB := pool.PickWriteDB()
	for i := 0; i < 10; i++ {
		if readDB := pool.PickReadDB(context.Background()); readDB == masterDB {
			t.Errorf("PickReadDB returned master on iteration %d, expected slave", i)
			break
		}
	}
	if err := pool.Ping(context.Background()); err != nil {
		t.Errorf("Ping error with multiple slaves: %v", err)
	}
}

// TestPgInteg_TestPoolDefaultDatabase 验证池内每个物理连接都通过 DSN 选中默认数据库。
func TestPgInteg_TestPoolDefaultDatabase(t *testing.T) {
	db := openPgTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	connections := make([]*sql.Conn, 2)
	for i := range connections {
		conn, err := db.Pool().PickWriteDB().Conn(ctx)
		if err != nil {
			t.Fatalf("获取第 %d 个连接失败: %v", i+1, err)
		}
		connections[i] = conn
		connection := conn
		t.Cleanup(func() {
			if err := connection.Close(); err != nil {
				t.Errorf("关闭第 %d 个连接失败: %v", i+1, err)
			}
		})
	}
	wantDB := pgTestDatabaseName()
	for i, conn := range connections {
		var database sql.NullString
		if err := conn.QueryRowContext(ctx, "SELECT current_database()").Scan(&database); err != nil {
			t.Fatalf("第 %d 个连接查询 current_database() 失败: %v", i+1, err)
		}
		if !database.Valid || database.String != wantDB {
			t.Errorf("第 %d 个连接默认数据库 = %v，want %s", i+1, database, wantDB)
		}
	}
}

// TestPgInteg_NewPoolErrors 验证 NewPool 对空 DriverName、空 DSN、无效驱动的校验。
func TestPgInteg_NewPoolErrors(t *testing.T) {
	_, err := NewPool(context.Background(), PoolConfig{DSN: pgTestBaseNoDB(t)})
	if !errors.Is(err, ErrDriverNameRequired) {
		t.Errorf("expected ErrDriverNameRequired, got %v", err)
	}
	_, err = NewPool(context.Background(), PoolConfig{DriverName: "postgres"})
	if !errors.Is(err, ErrDSNRequired) {
		t.Errorf("expected ErrDSNRequired, got %v", err)
	}
	_, err = NewPool(context.Background(), PoolConfig{DriverName: "invalid_driver", DSN: "test"})
	if !errors.Is(err, ErrPoolConnect) {
		t.Errorf("expected ErrPoolConnect, got %v", err)
	}
}

// TestPgInteg_NewPoolPingFail 验证 NewPool 连接失败时返回错误。
func TestPgInteg_NewPoolPingFail(t *testing.T) {
	_, err := NewPool(context.Background(), PoolConfig{
		DriverName: "postgres",
		DSN:        "host=127.0.0.1 port=54329 user=postgres password=wrong sslmode=disable",
	})
	if !errors.Is(err, ErrPoolConnect) {
		t.Errorf("expected ErrPoolConnect for unreachable server, got %v", err)
	}
}

// TestPgInteg_PoolPingNoSlaves 验证 Pool.Ping 无从库时仅 Ping 主库。
func TestPgInteg_PoolPingNoSlaves(t *testing.T) {
	db := openPgTestDB(t)
	if err := db.Pool().Ping(context.Background()); err != nil {
		t.Errorf("Ping with no slaves error: %v", err)
	}
}

// TestPgInteg_PoolPickReadDBNoSlaves 验证 Pool.PickReadDB 无从库时降级返回主库。
func TestPgInteg_PoolPickReadDBNoSlaves(t *testing.T) {
	db := openPgTestDB(t)
	if readDB := db.Pool().PickReadDB(context.Background()); readDB != db.Pool().PickWriteDB() {
		t.Error("expected PickReadDB to return master when no slaves configured")
	}
}

// TestPgInteg_PoolCloseAndPing 验证 Pool 创建后 Close 再 Ping 返回错误。
func TestPgInteg_PoolCloseAndPing(t *testing.T) {
	requirePgAvailable(t)
	pool, err := NewPool(context.Background(), PoolConfig{DriverName: "postgres", DSN: pgTestBaseNoDB(t)})
	if err != nil {
		t.Fatalf("NewPool error: %v", err)
	}
	if err := pool.Close(); err != nil {
		t.Fatalf("Close error: %v", err)
	}
	if err := pool.Ping(context.Background()); err == nil {
		t.Error("expected error after Close, got nil")
	}
}

// TestPgInteg_NewPoolWithSlaveFail 验证主库可达、从库不可达时 NewPool 返回错误。
func TestPgInteg_NewPoolWithSlaveFail(t *testing.T) {
	requirePgAvailable(t)
	_, err := NewPool(context.Background(), PoolConfig{
		DriverName: "postgres",
		DSN:        pgTestBaseNoDB(t),
		SlaveDSNs:  []string{"host=127.0.0.1 port=54329 user=postgres password=wrong sslmode=disable"},
	})
	if err == nil {
		t.Error("expected error for unreachable slave, got nil")
	}
}

// TestPgInteg_PoolPingSlaveError 覆盖 Pool.Ping 在从库失联时报错的分支。
func TestPgInteg_PoolPingSlaveError(t *testing.T) {
	requirePgAvailable(t)
	pool, err := NewPool(context.Background(), PoolConfig{DriverName: "postgres", DSN: pgTestBaseNoDB(t)})
	if err != nil {
		t.Fatalf("open postgres pool after reachability check: %v", err)
	}
	cleanupTestResource(t, "postgres ping slave pool", pool.Close)

	badDB, err := sql.Open("postgres", "host=127.0.0.1 port=3999 user=postgres sslmode=disable dbname=none")
	if err != nil {
		t.Fatalf("构造失联从库失败: %v", err)
	}
	cleanupTestResource(t, "bad postgres slave DB", badDB.Close)
	pool.slaves = append(pool.slaves, badDB)

	if err := pool.Ping(context.Background()); err == nil {
		t.Fatal("从库失联时 Ping 应报错")
	}
}
