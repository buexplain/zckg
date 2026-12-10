// 本文件为 MySQL 集成测试——Pool。
// 测试需真实数据库连接，连接与建表 helper 见 testhelpers_mysql_test.go。
package zcdb

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"
)

// TestMySQLInteg_AddSlave_Success 验证 AddSlave 成功添加从库后，PickReadDB 返回从库连接而非主库。
func TestMySQLInteg_AddSlave_Success(t *testing.T) {
	db := openMySQLTestDB(t)
	setupMySQLUsersTable(t, db)

	pool := db.Pool()
	// 添加前：无从库，PickReadDB 应返回主库
	if readDB := pool.PickReadDB(context.Background()); readDB != pool.PickWriteDB() {
		t.Fatalf("expected PickReadDB to return master before AddSlave")
	}

	// 使用相同 DSN 作为从库（测试机制，非真实复制）
	slaveDSN := "root:root@tcp(127.0.0.1:3306)/zckg_test_integ?charset=utf8mb4&parseTime=true&loc=Local"
	if err := pool.AddSlave(context.Background(), slaveDSN); err != nil {
		t.Fatalf("AddSlave error: %v", err)
	}

	// 添加后：PickReadDB 应返回从库（非主库）
	readDB := pool.PickReadDB(context.Background())
	if readDB == pool.PickWriteDB() {
		t.Errorf("expected PickReadDB to return slave after AddSlave, got master")
	}

	// 验证 Ping 主库 + 从库均正常
	if err := pool.Ping(context.Background()); err != nil {
		t.Errorf("Ping error after AddSlave: %v", err)
	}

	// 验证通过从库可以正常查询
	type row struct {
		Name string `db:"name"`
	}
	var rows []row
	err := db.Builder().Table("users").Select("name").OrderBy("id", "ASC").Find(context.Background(), &rows)
	if err != nil {
		t.Fatalf("query via slave error: %v", err)
	}
	if len(rows) != 5 {
		t.Errorf("expected 5 rows from slave, got %d", len(rows))
	}
}

// TestMySQLInteg_AddSlave_InvalidDSN 验证 AddSlave 使用无效 DSN 时返回错误且不破坏连接池状态。
func TestMySQLInteg_AddSlave_InvalidDSN(t *testing.T) {
	db := openMySQLTestDB(t)
	pool := db.Pool()

	// 无效 DSN：连接不可达
	badDSN := "root:wrongpassword@tcp(127.0.0.1:33999)/nonexistent?charset=utf8mb4&parseTime=true&loc=Local"
	err := pool.AddSlave(context.Background(), badDSN)
	if err == nil {
		t.Fatalf("expected error for invalid slave DSN, got nil")
	}

	// 添加失败后，PickReadDB 应仍返回主库（无从库）
	readDB := pool.PickReadDB(context.Background())
	if readDB != pool.PickWriteDB() {
		t.Errorf("expected PickReadDB to return master after failed AddSlave")
	}

	// 主库仍正常工作
	if err := pool.Ping(context.Background()); err != nil {
		t.Errorf("Ping error after failed AddSlave: %v", err)
	}
}

// TestMySQLInteg_AddSlave_Multiple 验证添加多个从库后，PickReadDB 始终返回从库之一。
func TestMySQLInteg_AddSlave_Multiple(t *testing.T) {
	db := openMySQLTestDB(t)
	pool := db.Pool()

	slaveDSN := "root:root@tcp(127.0.0.1:3306)/zckg_test_integ?charset=utf8mb4&parseTime=true&loc=Local"
	// 添加 3 个从库（同一 DSN，测试机制）
	for i := 0; i < 3; i++ {
		if err := pool.AddSlave(context.Background(), slaveDSN); err != nil {
			t.Fatalf("AddSlave #%d error: %v", i, err)
		}
	}

	// 多次调用 PickReadDB，应始终返回从库
	masterDB := pool.PickWriteDB()
	for i := 0; i < 10; i++ {
		if readDB := pool.PickReadDB(context.Background()); readDB == masterDB {
			t.Errorf("PickReadDB returned master on iteration %d, expected slave", i)
			break
		}
	}

	// Ping 应正常（主库 + 3 个从库）
	if err := pool.Ping(context.Background()); err != nil {
		t.Errorf("Ping error with multiple slaves: %v", err)
	}
}

// TestMySQLInteg_TestPoolDefaultDatabase 验证池内每个物理连接都通过 DSN 选中默认数据库，而非依赖单次 USE。
func TestMySQLInteg_TestPoolDefaultDatabase(t *testing.T) {
	db := openMySQLTestDB(t)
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
	for i, conn := range connections {
		var database sql.NullString
		if err := conn.QueryRowContext(ctx, "SELECT DATABASE()").Scan(&database); err != nil {
			t.Fatalf("第 %d 个连接查询 DATABASE() 失败: %v", i+1, err)
		}
		if !database.Valid || database.String != "zckg_test_integ" {
			t.Errorf("第 %d 个连接默认数据库 = %v，want zckg_test_integ", i+1, database)
		}
	}
}

// TestMySQLInteg_NewPoolErrors 验证 NewPool 对空 DriverName、空 DSN、无效驱动的校验。
func TestMySQLInteg_NewPoolErrors(t *testing.T) {
	// 空 DriverName
	_, err := NewPool(context.Background(), PoolConfig{DSN: "root:root@tcp(127.0.0.1:3306)/"})
	if err == nil {
		t.Error("expected error for empty DriverName, got nil")
	} else if !errors.Is(err, ErrDriverNameRequired) {
		t.Errorf("expected ErrDriverNameRequired, got %v", err)
	}

	// 空 DSN
	_, err = NewPool(context.Background(), PoolConfig{DriverName: "mysql"})
	if err == nil {
		t.Error("expected error for empty DSN, got nil")
	} else if !errors.Is(err, ErrDSNRequired) {
		t.Errorf("expected ErrDSNRequired, got %v", err)
	}

	// 无效驱动
	_, err = NewPool(context.Background(), PoolConfig{DriverName: "invalid_driver", DSN: "test"})
	if err == nil {
		t.Error("expected error for invalid driver, got nil")
	} else if !errors.Is(err, ErrPoolConnect) {
		t.Errorf("expected ErrPoolConnect, got %v", err)
	}
}

// TestMySQLInteg_NewPoolPingFail 验证 NewPool 连接失败时返回错误。
func TestMySQLInteg_NewPoolPingFail(t *testing.T) {
	_, err := NewPool(context.Background(), PoolConfig{
		DriverName: "mysql",
		DSN:        "root:wrong_password@tcp(127.0.0.1:33306)/?charset=utf8mb4",
	})
	if err == nil {
		t.Error("expected error for unreachable server, got nil")
	} else if !errors.Is(err, ErrPoolConnect) {
		t.Errorf("expected ErrPoolConnect, got %v", err)
	}
}

// TestMySQLInteg_PoolPingNoSlaves 验证 Pool.Ping 无从库时仅 Ping 主库。
func TestMySQLInteg_PoolPingNoSlaves(t *testing.T) {
	db := openMySQLTestDB(t)
	err := db.Pool().Ping(context.Background())
	if err != nil {
		t.Errorf("Ping with no slaves error: %v", err)
	}
}

// TestMySQLInteg_PoolPickReadDBNoSlaves 验证 Pool.PickReadDB 无从库时降级返回主库。
func TestMySQLInteg_PoolPickReadDBNoSlaves(t *testing.T) {
	db := openMySQLTestDB(t)
	readDB := db.Pool().PickReadDB(context.Background())
	masterDB := db.Pool().PickWriteDB()
	if readDB != masterDB {
		t.Error("expected PickReadDB to return master when no slaves configured")
	}
}

// TestMySQLInteg_PoolCloseAndPing 验证 Pool 创建后 Close 再 Ping 返回错误。
func TestMySQLInteg_PoolCloseAndPing(t *testing.T) {
	requireMySQLAvailable(t)
	pool, err := NewPool(context.Background(), PoolConfig{
		DriverName: "mysql",
		DSN:        mysqlTestMasterDSN,
	})
	if err != nil {
		t.Fatalf("NewPool error: %v", err)
	}

	// 关闭连接池
	if err := pool.Close(); err != nil {
		t.Fatalf("Close error: %v", err)
	}

	// 关闭后 Ping 应返回错误
	if err := pool.Ping(context.Background()); err == nil {
		t.Error("expected error after Close, got nil")
	}
}

// TestMySQLInteg_NewPoolWithSlaveFail 验证 NewPool 从库连接失败时整体返回错误。
// 需先探测主库可达：若主库不可达则跳过（避免因主库失败而静默通过），
// 主库可达、从库不可达时才断言 NewPool 返回错误。
func TestMySQLInteg_NewPoolWithSlaveFail(t *testing.T) {
	requireMySQLAvailable(t)
	_, err := NewPool(context.Background(), PoolConfig{
		DriverName: "mysql",
		DSN:        mysqlTestMasterDSN,
		SlaveDSNs:  []string{"root:wrong_password@tcp(127.0.0.1:33306)/?charset=utf8mb4"},
	})
	if err == nil {
		t.Error("expected error for unreachable slave, got nil")
	}
}

// TestMySQLInteg_PoolPingSlaveError 覆盖 Pool.Ping 在从库失联时报错的分支：
// 直接向池内注入一个指向不可达地址的从库连接（绕过 AddSlave 的建连校验），
// 使 Ping 的从库遍历命中错误路径。
// （原 crossDialect 方言特有用例归位。）
func TestMySQLInteg_PoolPingSlaveError(t *testing.T) {
	requireMySQLAvailable(t)
	pool, err := NewPool(context.Background(), PoolConfig{
		DriverName: "mysql",
		DSN:        mysqlTestMasterDSN,
	})
	if err != nil {
		t.Fatalf("open mysql pool after reachability check: %v", err)
	}
	defer func() { _ = pool.Close() }()

	badDB, err := sql.Open("mysql", "root:root@tcp(127.0.0.1:3999)/none?timeout=1s")
	if err != nil {
		t.Fatalf("构造失联从库失败: %v", err)
	}
	pool.slaves = append(pool.slaves, badDB)

	if err := pool.Ping(context.Background()); err == nil {
		t.Fatal("从库失联时 Ping 应报错")
	}
}
