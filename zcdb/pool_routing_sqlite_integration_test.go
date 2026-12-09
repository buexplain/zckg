// 本文件为 SQLite 集成测试——Pool 与 Builder 路由。
// 测试需真实数据库连接，连接与建表 helper 见 testhelpers_sqlite_test.go。
package zcdb

import (
	"context"
	"strings"
	"sync"
	"testing"
)

// TestSQLiteInteg_PoolConcurrentAddSlavePick 验证 AddSlave 与 PickReadDB 的并发安全性：
// 多个 goroutine 并发 PickReadDB，同时主 goroutine 反复 AddSlave，
// 不应 panic 或返回 nil；添加从库后 PickReadDB 应返回从库之一。
// 用 go test -race 运行可验证无数据竞争。
func TestSQLiteInteg_PoolConcurrentAddSlavePick(t *testing.T) {
	pool, err := NewPool(context.Background(), PoolConfig{DriverName: "sqlite", DSN: ":memory:"})
	if err != nil {
		t.Fatalf("failed to open pool: %v", err)
	}
	defer pool.Close()

	master := pool.PickWriteDB()

	const pickers = 8
	var wg sync.WaitGroup
	wg.Add(pickers)
	stop := make(chan struct{})
	for g := 0; g < pickers; g++ {
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					if db := pool.PickReadDB(context.Background()); db == nil {
						t.Errorf("PickReadDB returned nil")
						return
					}
				}
			}
		}()
	}

	// 主 goroutine 反复添加从库（SQLite :memory: 每个连接独立，仅验证路由行为）
	for i := 0; i < 5; i++ {
		if err := pool.AddSlave(context.Background(), ":memory:"); err != nil {
			t.Fatalf("AddSlave error: %v", err)
		}
	}

	close(stop)
	wg.Wait()

	// 添加从库后 PickReadDB 应返回从库之一（随机策略）
	if readDB := pool.PickReadDB(context.Background()); readDB == master {
		t.Errorf("expected PickReadDB to return a slave after AddSlave, got master")
	}
}

// TestSQLiteInteg_QueryRoutingLockToWrite 验证 Builder.query 的读写路由：
// 带锁子句的查询强制走写（主）连接，无锁查询路由读（从）连接。
// SQLite :memory: 每个连接库独立，表仅建在主库：
// 无锁查询打到从库应报 no such table，带锁查询打到主库应成功。
func TestSQLiteInteg_QueryRoutingLockToWrite(t *testing.T) {
	db := openSQLiteTestDB(t)
	if err := db.Pool().AddSlave(context.Background(), ":memory:"); err != nil {
		t.Fatalf("AddSlave error: %v", err)
	}
	// 仅在主（写）库建表，从库无此表
	mustExec(t, db, `CREATE TABLE route_t (id INTEGER)`)
	mustExec(t, db, `INSERT INTO route_t VALUES (1)`)

	ctx := context.Background()

	// 无锁：路由读连接（从库无 route_t → 报错）
	rows, err := db.Builder().Table("route_t").query(ctx, `SELECT "id" FROM "route_t"`)
	if err == nil {
		_ = rows.Close()
		t.Errorf("无锁查询期望打到从库报 no such table，实际无错误")
	}

	// 带锁：强制路由写连接（直接置 lockClause 绕开方言锁子句编译限制，仅验证路由分支）
	b2 := db.Builder().Table("route_t")
	b2.lockClause = " FOR UPDATE"
	rows2, err2 := b2.query(ctx, `SELECT "id" FROM "route_t"`)
	if err2 != nil {
		t.Fatalf("带锁查询期望打到主库成功，实际报错: %v", err2)
	}
	defer func() { _ = rows2.Close() }()
	if !rows2.Next() {
		t.Errorf("带锁查询期望返回 1 行数据")
	}
}

// TestSQLiteInteg_QueryRoutingPrimaryToWrite 验证 Builder.Primary 的强制主库路由（写后读场景）：
// SQLite :memory: 每个连接库独立，表仅建在主库、从库无此表——模拟写后读时从库尚无数据：
// 普通查询打到从库应报 no such table，Primary() 查询打到主库应成功，
// 且 Primary 不改变编译出的 SQL（不引入锁子句）。
func TestSQLiteInteg_QueryRoutingPrimaryToWrite(t *testing.T) {
	db := openSQLiteTestDB(t)
	if err := db.Pool().AddSlave(context.Background(), ":memory:"); err != nil {
		t.Fatalf("AddSlave error: %v", err)
	}
	// 表仅存在于主（写）库，从库无此表
	mustExec(t, db, `CREATE TABLE route_primary_t (id INTEGER PRIMARY KEY, name TEXT)`)

	ctx := context.Background()
	type order struct {
		ID   int64  `db:"id"`
		Name string `db:"name"`
	}

	// 写入（写操作必走主库）后立即回读
	if _, err := db.Builder().Table("route_primary_t").Insert(ctx, order{ID: 1, Name: "a"}); err != nil {
		t.Fatalf("Insert error: %v", err)
	}

	// 无 Primary：路由读连接（从库无表 → 报错）
	var plain order
	if err := db.Builder().Table("route_primary_t").Where("id", "=", 1).First(ctx, &plain); err == nil {
		t.Errorf("无 Primary 查询期望打到从库报 no such table，实际无错误")
	}

	// Primary：强制路由写连接（First 内部克隆，验证标记经 Clone 保留）
	var got order
	if err := db.Builder().Table("route_primary_t").Where("id", "=", 1).Primary().First(ctx, &got); err != nil {
		t.Fatalf("Primary 查询期望打到主库成功，实际报错: %v", err)
	}
	if got.ID != 1 || got.Name != "a" {
		t.Errorf("Primary 查询结果不符，got %+v", got)
	}

	// Count/Exists/Value 同样强制主库
	if n, err := db.Builder().Table("route_primary_t").Primary().Count(ctx); err != nil || n != 1 {
		t.Errorf("Primary Count 期望 (1, nil)，got (%d, %v)", n, err)
	}
	if ok, err := db.Builder().Table("route_primary_t").Primary().Exists(ctx); err != nil || !ok {
		t.Errorf("Primary Exists 期望 (true, nil)，got (%v, %v)", ok, err)
	}
	var name string
	if err := db.Builder().Table("route_primary_t").Select("name").Where("id", "=", 1).Primary().Value(ctx, &name); err != nil || name != "a" {
		t.Errorf("Primary Value 期望 (a, nil)，got (%q, %v)", name, err)
	}

	// Primary 不改变编译 SQL（不引入锁子句）
	sqlStr, _, err := db.Builder().Table("route_primary_t").Primary().ToSelect()
	if err != nil {
		t.Fatalf("ToSelect error: %v", err)
	}
	upper := strings.ToUpper(sqlStr)
	if strings.Contains(upper, "FOR UPDATE") || strings.Contains(upper, "LOCK IN SHARE MODE") {
		t.Errorf("Primary 不应引入锁子句，实际 SQL: %s", sqlStr)
	}
}
