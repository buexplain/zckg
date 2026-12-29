// 本文件为 SQLite 集成测试——写操作执行（Insert/Update/Delete/Upsert/Truncate 等）。
// 测试需真实数据库连接，连接与建表 helper 见 testhelpers_sqlite_test.go。
package zcdb

import (
	"context"
	"errors"
	"fmt"
	_ "modernc.org/sqlite"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestSQLiteInteg_SQLCommentTruncateSequenceStates 验证 sqlite_sequence 存在/不存在时仅主 DELETE 自动注释，辅助查询/清理保持原文。
// 每个子测试独立纯 Go SQLite 共享内存库（DSN 见 openSQLiteCommentDAO），无外部服务，不 Skip；真实验证 ID 重置。
func TestSQLiteInteg_SQLCommentTruncateSequenceStates(t *testing.T) {
	for _, tc := range []struct {
		name, identity string
		sequence       int
	}{
		{"without_sequence", "INTEGER PRIMARY KEY", 0},
		{"with_sequence", "INTEGER PRIMARY KEY AUTOINCREMENT", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := &commentSQLLog{}
			dao := openSQLiteCommentDAO(t, integrationSQLComment, log.collect)
			ctx := context.Background()
			const table = "comment_sqlite_identity"
			setupCommentTable(t, dao, table, "id "+tc.identity+", name TEXT, num INTEGER NOT NULL DEFAULT 0")
			mustExec(t, dao, "INSERT INTO "+table+" (id, name) VALUES (41, 'seed')")
			b := dao.Builder().Table(table)
			log.calls = nil
			data := crossDialectUUpd{Name: "identity"}
			insert := commentSQLCall{sql: `INSERT INTO "comment_sqlite_identity" ("name") VALUES (?) /* app:comment */`, args: []any{"identity"}}
			if id, err := b.InsertGetId(ctx, data); err != nil || id != 42 {
				t.Fatalf("InsertGetId: id=%d err=%v", id, err)
			}
			log.check(t, insert)
			assertCommentRows(t, dao, table, []crossDialectItemRow{{41, "seed", 0}, {42, "identity", 0}})
			const sequenceQuery = "SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='sqlite_sequence'"
			rows, err := dao.Query(ctx, sequenceQuery)
			if err != nil {
				t.Fatalf("sequence precondition: %v", err)
			}
			assertCommentScalarRows(t, rows, tc.sequence)
			log.calls = nil
			if err := b.Truncate(ctx); err != nil {
				t.Fatalf("Truncate: %v", err)
			}
			want := []commentSQLCall{{sql: `DELETE FROM "comment_sqlite_identity" /* app:comment */`}, {sql: sequenceQuery}}
			if tc.sequence == 1 {
				want = append(want, commentSQLCall{sql: "DELETE FROM sqlite_sequence WHERE name = ?", args: []any{table}})
			}
			if len(log.calls) > 0 {
				tx := log.calls[0].tx
				if tx == nil {
					t.Fatal("Truncate not transactional")
				}
				for i, call := range log.calls {
					if call.tx != tx {
						t.Errorf("Truncate call %d lost transaction", i)
					}
				}
			}
			log.check(t, want...)
			if count, err := b.Count(ctx); err != nil || count != 0 {
				t.Fatalf("Truncate count=%d err=%v", count, err)
			}
			if tc.sequence == 1 {
				rows, err := dao.Query(ctx, "SELECT COUNT(*) FROM sqlite_sequence WHERE name = ?", table)
				if err != nil {
					t.Fatalf("sequence cleanup readback: %v", err)
				}
				assertCommentScalarRows(t, rows, 0)
			}
			log.calls = nil
			if id, err := b.InsertGetId(ctx, data); err != nil || id != 1 {
				t.Fatalf("reset InsertGetId: id=%d err=%v", id, err)
			}
			log.check(t, insert)
			assertCommentRows(t, dao, table, []crossDialectItemRow{{1, "identity", 0}})
		})
	}
}

// TestSQLiteInteg_InsertSingle 验证单条结构体插入：传入单个结构体，生成并执行 INSERT，确认数据正确写入。
func TestSQLiteInteg_InsertSingle(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)

	type insertData struct {
		Name  string `db:"name"`
		Age   int    `db:"age"`
		Email string `db:"email"`
	}
	_, err := db.Builder().Table("users").Insert(context.Background(), insertData{Name: "frank", Age: 40, Email: "frank@test.com"})
	if err != nil {
		t.Fatalf("Insert error: %v", err)
	}
	count, err := db.Builder().Table("users").Where("name", "=", "frank").Count(context.Background())
	assertNoError(t, err)
	if count != 1 {
		t.Errorf("expected 1 row for frank, got %d", count)
	}
}

// TestSQLiteInteg_InsertBatch 验证批量插入：传入结构体切片，生成并执行单条 INSERT 多 VALUES，确认所有行正确写入。
func TestSQLiteInteg_InsertBatch(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)

	type insertData struct {
		Name  string `db:"name"`
		Age   int    `db:"age"`
		Email string `db:"email"`
	}
	data := []insertData{
		{Name: "frank", Age: 40, Email: "frank@test.com"},
		{Name: "grace", Age: 22, Email: "grace@test.com"},
	}
	_, err := db.Builder().Table("users").Insert(context.Background(), data)
	if err != nil {
		t.Fatalf("Insert error: %v", err)
	}

	count, err := db.Builder().Table("users").WhereIn("name", []any{"frank", "grace"}).Count(context.Background())
	assertNoError(t, err)
	if count != 2 {
		t.Errorf("expected 2 rows, got %d", count)
	}
}

// TestSQLiteInteg_InsertPtrPartial 验证指针字段 nil 跳过：nil 指针字段不参与 INSERT，对应列应为数据库默认值（NULL）。
func TestSQLiteInteg_InsertPtrPartial(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)

	type insertPtrData struct {
		Name  *string `db:"name"`
		Age   *int    `db:"age"`
		Email *string `db:"email"`
	}
	name := "frank"
	email := "frank@test.com"
	_, err := db.Builder().Table("users").Insert(context.Background(), insertPtrData{Name: &name, Email: &email})
	if err != nil {
		t.Fatalf("Insert error: %v", err)
	}

	var age *int
	err = db.Builder().Table("users").Select("age").Where("name", "=", "frank").Value(context.Background(), &age)
	if err != nil {
		t.Fatalf("query error: %v", err)
	}
	if age != nil {
		t.Errorf("expected NULL age, got %d", *age)
	}
}

// TestSQLiteInteg_InsertPtrAllNil 验证全 nil 指针插入：所有指针字段均为 nil 时返回错误。
func TestSQLiteInteg_InsertPtrAllNil(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)

	type insertPtrData struct {
		Name  *string `db:"name"`
		Age   *int    `db:"age"`
		Email *string `db:"email"`
	}
	_, err := db.Builder().Table("users").Insert(context.Background(), insertPtrData{})
	if err == nil {
		t.Fatalf("expected error for all-nil insert, got nil")
	}
}

// TestSQLiteInteg_InsertBatchPtr 验证批量指针插入：部分行含 nil 指针字段，对应列应为 NULL。
func TestSQLiteInteg_InsertBatchPtr(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)

	type insertPtrData struct {
		Name  *string `db:"name"`
		Age   *int    `db:"age"`
		Email *string `db:"email"`
	}
	n1, e1 := "frank", "frank@test.com"
	a1 := 40
	n2 := "grace"
	a2 := 22
	data := []insertPtrData{
		{Name: &n1, Age: &a1, Email: &e1},
		{Name: &n2, Age: &a2},
	}
	_, err := db.Builder().Table("users").Insert(context.Background(), data)
	if err != nil {
		t.Fatalf("Insert error: %v", err)
	}

	// grace 的 email 应为 NULL
	var email *string
	err = db.Builder().Table("users").Select("email").Where("name", "=", "grace").Value(context.Background(), &email)
	if err != nil {
		t.Fatalf("query error: %v", err)
	}
	if email != nil {
		t.Errorf("expected NULL email for grace, got %s", *email)
	}
}

// TestSQLiteInteg_InsertOrIgnore 验证冲突忽略插入：当 UNIQUE 约束冲突时不报错且不插入新行，原有数据不受影响。
func TestSQLiteInteg_InsertOrIgnore(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)

	type insertData struct {
		Name  string `db:"name"`
		Age   int    `db:"age"`
		Email string `db:"email"`
	}
	_, err := db.Builder().Table("users").InsertOrIgnore(context.Background(), insertData{Name: "alice_dup", Age: 99, Email: "alice@test.com"})
	if err != nil {
		t.Fatalf("InsertOrIgnore error: %v", err)
	}

	count, err := db.Builder().Table("users").Where("name", "=", "alice_dup").Count(context.Background())
	assertNoError(t, err)
	if count != 0 {
		t.Errorf("expected 0 rows for alice_dup (ignored), got %d", count)
	}
	total, err := db.Builder().Table("users").Count(context.Background())
	assertNoError(t, err)
	if total != 5 {
		t.Errorf("expected 5 total users, got %d", total)
	}
}

// TestSQLiteInteg_UpdateBasic 验证基础 UPDATE：通过结构体指定更新字段，WHERE 定位单行，确认字段值变更。
func TestSQLiteInteg_UpdateBasic(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)

	type updateData struct {
		Name string `db:"name"`
		Age  int    `db:"age"`
	}
	_, err := db.Builder().Table("users").Where("id", "=", 1).Update(context.Background(), updateData{Name: "alice_updated", Age: 26})
	if err != nil {
		t.Fatalf("Update error: %v", err)
	}

	type verifyRow struct {
		Name string `db:"name"`
		Age  int    `db:"age"`
	}
	var rows []verifyRow
	assertNoError(t, db.Builder().Table("users").Select("name", "age").Where("id", "=", 1).Find(context.Background(), &rows))
	if len(rows) != 1 || rows[0].Name != "alice_updated" || rows[0].Age != 26 {
		t.Errorf("expected alice_updated/26, got %v", rows)
	}
}

// TestSQLiteInteg_UpdatePtrPartial 验证指针字段部分更新：nil 指针字段不参与 SET，对应列保持原值不变。
func TestSQLiteInteg_UpdatePtrPartial(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)

	type updatePtrData struct {
		Name   *string `db:"name"`
		Age    *int    `db:"age"`
		Status *string `db:"status"`
	}
	newName := "alice_ptr"
	_, err := db.Builder().Table("users").Where("id", "=", 1).Update(context.Background(), updatePtrData{Name: &newName})
	if err != nil {
		t.Fatalf("Update error: %v", err)
	}

	type verifyRow struct {
		Name   string `db:"name"`
		Age    int    `db:"age"`
		Status string `db:"status"`
	}
	var rows []verifyRow
	assertNoError(t, db.Builder().Table("users").Select("name", "age", "status").Where("id", "=", 1).Find(context.Background(), &rows))
	if len(rows) != 1 {
		t.Fatalf("expected 1 row, got %d", len(rows))
	}
	if rows[0].Name != "alice_ptr" {
		t.Errorf("expected alice_ptr, got %s", rows[0].Name)
	}
	if rows[0].Age != 25 {
		t.Errorf("expected age still 25, got %d", rows[0].Age)
	}
	if rows[0].Status != "active" {
		t.Errorf("expected status still active, got %s", rows[0].Status)
	}
}

// TestSQLiteInteg_UpdateWithRaw 验证 NewExpression 表达式更新：字段值为 NewExpression("age" + 10) 时生成原始 SQL 而非占位符。
func TestSQLiteInteg_UpdateWithRaw(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)

	type updateRaw struct {
		Age any `db:"age"`
	}
	_, err := db.Builder().Table("users").Where("id", "=", 1).Update(context.Background(), updateRaw{Age: NewExpression("\"age\" + 10")})
	if err != nil {
		t.Fatalf("Update error: %v", err)
	}

	var age int
	assertNoError(t, db.Builder().Table("users").Select("age").Where("id", "=", 1).Value(context.Background(), &age))
	if age != 35 {
		t.Errorf("expected age=35, got %d", age)
	}
}

// TestSQLiteInteg_UpdatePtrAllNil 验证全 nil 指针更新：所有指针字段均为 nil 时返回错误。
func TestSQLiteInteg_UpdatePtrAllNil(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)

	type updatePtrData struct {
		Name   *string `db:"name"`
		Age    *int    `db:"age"`
		Status *string `db:"status"`
	}
	_, err := db.Builder().Table("users").Where("id", "=", 1).Update(context.Background(), updatePtrData{})
	if err == nil {
		t.Fatalf("expected error for all-nil update, got nil")
	}
}

// TestSQLiteInteg_UpdateWithJoin 验证 SQLite 多表更新：使用 FROM 子句实现 JOIN 更新。
func TestSQLiteInteg_UpdateWithJoin(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)
	setupSQLiteOrdersTable(t, db)

	type updateData struct {
		Status string `db:"status"`
	}
	// 将有订单金额 > 100 的用户状态改为 'vip'
	_, err := db.Builder().Table("users").
		Join("orders", "users.id", "=", "orders.user_id").
		Where("orders.amount", ">", 100).
		Update(context.Background(), updateData{Status: "vip"})
	if err != nil {
		t.Fatalf("Update error: %v", err)
	}

	// alice(Laptop=120), bob(TV=200), diana(Camera=150) → 3 users updated to 'vip'
	count, err := db.Builder().Table("users").Where("status", "=", "vip").Count(context.Background())
	assertNoError(t, err)
	if count != 3 {
		t.Errorf("expected 3 vip users, got %d", count)
	}
}

// TestSQLiteInteg_Bug_UpdateJoinSubEmptyFrom 审查复现用例（SQLite 方言）：
// CompileUpdate FROM 子句直接取 join.Table，JoinSub 时 Table 为空导致无效 SQL。
// 与 TestPgInteg_Bug_UpdateJoinSubEmptyFrom 同因，修复后 FROM 应编译为派生表。
func TestSQLiteInteg_Bug_UpdateJoinSubEmptyFrom(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)
	setupSQLiteProfilesTable(t, db)

	// user_id=2 的 active=0，只有 user 1/3 的 active=99
	mustExec(t, db, `UPDATE profiles SET active = 0 WHERE user_id = 2`)

	type updateData struct {
		Name string `db:"name"`
	}
	sub := db.Builder().Table("profiles").Select("user_id").Where("active", "=", 99)

	// 编译层面：FROM 应为派生表而非空表名
	sqlStr, args, err := db.Builder().Table("users").
		JoinSub(sub, "p", func(jb *JoinBuilder) {
			jb.On("users.id", "=", "p.user_id")
		}).
		ToUpdate(updateData{Name: "updated"})
	assertNoError(t, err)
	assertSQL(t,
		`UPDATE "users" SET "name" = ? FROM (SELECT "user_id" FROM "profiles" WHERE "active" = ?) AS "p" WHERE "users"."id" = "p"."user_id"`,
		sqlStr)
	assertArgs(t, []any{"updated", 99}, args)

	// 执行层面：仅 user 1/3 被更新，user 2 不受影响
	_, err = db.Builder().Table("users").
		JoinSub(sub, "p", func(jb *JoinBuilder) {
			jb.On("users.id", "=", "p.user_id")
		}).
		Update(context.Background(), updateData{Name: "updated"})
	if err != nil {
		t.Fatalf("Update error: %v", err)
	}

	type row struct {
		Name string `db:"name"`
	}
	var r2 row
	assertNoError(t, db.Builder().Table("users").Select("name").Where("id", "=", 2).First(context.Background(), &r2))
	if r2.Name == "updated" {
		t.Errorf("user 2 (bob) should NOT be updated (profiles.active=0)")
	}
	var r1 row
	assertNoError(t, db.Builder().Table("users").Select("name").Where("id", "=", 1).First(context.Background(), &r1))
	if r1.Name != "updated" {
		t.Errorf("expected user 1 name 'updated', got %q", r1.Name)
	}
}

// TestSQLiteInteg_DeleteAll 验证 Force() 允许无条件全表删除。
func TestSQLiteInteg_DeleteAll(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)

	_, err := db.Builder().Table("users").Force().Delete(context.Background())
	if err != nil {
		t.Fatalf("Delete error: %v", err)
	}

	count, err := db.Builder().Table("users").Count(context.Background())
	assertNoError(t, err)
	if count != 0 {
		t.Errorf("expected 0 users after delete all, got %d", count)
	}
}

// TestSQLiteInteg_Upsert 验证 UPSERT（INSERT ... ON CONFLICT DO UPDATE）：新行正常插入，冲突行触发更新指定列。
func TestSQLiteInteg_Upsert(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)

	type upsertData struct {
		Name  string `db:"name"`
		Age   int    `db:"age"`
		Email string `db:"email"`
	}

	// 插入新行
	_, err := db.Builder().Table("users").Upsert(context.Background(),
		upsertData{Name: "frank", Age: 40, Email: "frank@test.com"},
		[]string{"email"},
		[]string{"name", "age"},
	)
	if err != nil {
		t.Fatalf("Upsert error: %v", err)
	}

	count, err := db.Builder().Table("users").Where("name", "=", "frank").Count(context.Background())
	assertNoError(t, err)
	if count != 1 {
		t.Errorf("expected frank inserted, got count=%d", count)
	}

	// 冲突更新（email 已存在）
	_, err = db.Builder().Table("users").Upsert(context.Background(),
		upsertData{Name: "alice_upserted", Age: 99, Email: "alice@test.com"},
		[]string{"email"},
		[]string{"name", "age"},
	)
	if err != nil {
		t.Fatalf("Upsert error: %v", err)
	}

	type verifyRow struct {
		Name string `db:"name"`
		Age  int    `db:"age"`
	}
	var rows []verifyRow
	assertNoError(t, db.Builder().Table("users").Select("name", "age").Where("email", "=", "alice@test.com").Find(context.Background(), &rows))
	if len(rows) != 1 || rows[0].Name != "alice_upserted" || rows[0].Age != 99 {
		t.Errorf("expected alice_upserted/99, got %v", rows)
	}
}

// TestSQLiteInteg_UpsertBatch 验证批量 UPSERT：切片中新增行与冲突行同时处理。
func TestSQLiteInteg_UpsertBatch(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)

	type upsertData struct {
		Name  string `db:"name"`
		Age   int    `db:"age"`
		Email string `db:"email"`
	}
	data := []upsertData{
		{Name: "frank", Age: 40, Email: "frank@test.com"},
		{Name: "alice_upserted", Age: 99, Email: "alice@test.com"},
	}
	_, err := db.Builder().Table("users").Upsert(context.Background(), data,
		[]string{"email"}, []string{"name", "age"})
	if err != nil {
		t.Fatalf("Upsert error: %v", err)
	}

	// frank 新增
	count, err := db.Builder().Table("users").Where("name", "=", "frank").Count(context.Background())
	assertNoError(t, err)
	if count != 1 {
		t.Errorf("expected frank inserted, got count=%d", count)
	}
	// alice 冲突更新
	type verifyRow struct {
		Name string `db:"name"`
		Age  int    `db:"age"`
	}
	var rows []verifyRow
	assertNoError(t, db.Builder().Table("users").Select("name", "age").Where("email", "=", "alice@test.com").Find(context.Background(), &rows))
	if len(rows) != 1 || rows[0].Name != "alice_upserted" || rows[0].Age != 99 {
		t.Errorf("expected alice_upserted/99, got %v", rows)
	}
}

// TestSQLiteInteg_InsertUsing 验证 INSERT ... SELECT 子查询插入：从源表查询数据直接插入目标表。
func TestSQLiteInteg_InsertUsing(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)

	// 创建归档表
	mustExec(t, db, `CREATE TABLE users_archive (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		name TEXT,
		age INTEGER
	)`)

	// INSERT INTO users_archive (name, age) SELECT name, age FROM users WHERE status = 'active'
	sqlStr, args, err := db.Builder().
		Table("users_archive").
		ToInsertUsing([]string{"name", "age"}, func(sub *Builder) {
			sub.Table("users").Select("name", "age").Where("status", "=", "active")
		})
	if err != nil {
		t.Fatalf("ToInsertUsing error: %v", err)
	}

	mustExec(t, db, sqlStr, args...)

	count, err := db.Builder().Table("users_archive").Count(context.Background())
	assertNoError(t, err)
	if count != 3 {
		t.Errorf("expected 3 archived users, got %d", count)
	}
}

// TestSQLiteInteg_InsertUsingExec 验证 InsertUsing 执行封装：INSERT ... SELECT 并返回受影响行数。
func TestSQLiteInteg_InsertUsingExec(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)

	// 创建归档表
	mustExec(t, db, `CREATE TABLE users_archive (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		name TEXT,
		age INTEGER
	)`)

	// INSERT INTO users_archive (name, age) SELECT name, age FROM users WHERE status = 'active'
	affected, err := db.Builder().
		Table("users_archive").
		InsertUsing(context.Background(), []string{"name", "age"}, func(sub *Builder) {
			sub.Table("users").Select("name", "age").Where("status", "=", "active")
		})
	if err != nil {
		t.Fatalf("InsertUsing error: %v", err)
	}
	if affected != 3 {
		t.Errorf("expected 3 affected rows, got %d", affected)
	}

	count, err := db.Builder().Table("users_archive").Count(context.Background())
	assertNoError(t, err)
	if count != 3 {
		t.Errorf("expected 3 archived users, got %d", count)
	}
}

// TestSQLiteInteg_InsertGetId 验证 InsertGetId 插入并返回自增 ID。
func TestSQLiteInteg_InsertGetId(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)

	type insertData struct {
		Name  string `db:"name"`
		Age   int    `db:"age"`
		Email string `db:"email"`
	}
	id, err := db.Builder().Table("users").InsertGetId(context.Background(), insertData{Name: "frank", Age: 40, Email: "frank@test.com"})
	if err != nil {
		t.Fatalf("InsertGetId error: %v", err)
	}
	if id != 6 {
		t.Errorf("expected id=6, got %d", id)
	}
}

// TestSQLiteInteg_Truncate 验证 TRUNCATE 清空表：执行后表中行数归零。
func TestSQLiteInteg_Truncate(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)

	err := db.Builder().Table("users").Truncate(context.Background())
	if err != nil {
		t.Fatalf("Truncate error: %v", err)
	}

	count, err := db.Builder().Table("users").Count(context.Background())
	assertNoError(t, err)
	if count != 0 {
		t.Errorf("expected 0 users after truncate, got %d", count)
	}
}

// TestSQLiteInteg_InsertInvalidData 验证 Insert 传入非法类型（int、string、nil）时返回错误。
func TestSQLiteInteg_InsertInvalidData(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)

	_, err := db.Builder().Table("users").Insert(context.Background(), 123)
	if err == nil {
		t.Errorf("expected error for int data, got nil")
	}

	_, err = db.Builder().Table("users").Insert(context.Background(), "hello")
	if err == nil {
		t.Errorf("expected error for string data, got nil")
	}

	_, err = db.Builder().Table("users").Insert(context.Background(), nil)
	if err == nil {
		t.Errorf("expected error for nil data, got nil")
	}

	_, err = db.Builder().Table("users").Insert(context.Background(), map[string]any{"name": "test"})
	if err == nil {
		t.Errorf("expected error for map data, got nil")
	}
}

// TestSQLiteInteg_InsertEmptySlice 验证 Insert 传入空切片时返回错误。
func TestSQLiteInteg_InsertEmptySlice(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)

	type insertData struct {
		Name string `db:"name"`
	}
	_, err := db.Builder().Table("users").Insert(context.Background(), []insertData{})
	if err == nil {
		t.Fatalf("expected error for empty slice, got nil")
	}
}

// TestSQLiteInteg_InsertOrIgnoreInvalidData 验证 InsertOrIgnore 传入非法类型时返回错误。
func TestSQLiteInteg_InsertOrIgnoreInvalidData(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)

	_, err := db.Builder().Table("users").InsertOrIgnore(context.Background(), 123)
	if err == nil {
		t.Errorf("expected error for int data, got nil")
	}

	_, err = db.Builder().Table("users").InsertOrIgnore(context.Background(), nil)
	if err == nil {
		t.Errorf("expected error for nil data, got nil")
	}
}

// TestSQLiteInteg_UpsertInvalidData 验证 Upsert 传入非法类型时返回错误。
func TestSQLiteInteg_UpsertInvalidData(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)

	_, err := db.Builder().Table("users").Upsert(context.Background(), 123, []string{"email"}, []string{"name"})
	if err == nil {
		t.Errorf("expected error for int data, got nil")
	}

	_, err = db.Builder().Table("users").Upsert(context.Background(), nil, []string{"email"}, []string{"name"})
	if err == nil {
		t.Errorf("expected error for nil data, got nil")
	}
}

// TestSQLiteInteg_UpdateInvalidData 验证 Update 传入非法类型（切片、int、nil）时返回错误。
func TestSQLiteInteg_UpdateInvalidData(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)

	type updateData struct {
		Name string `db:"name"`
	}

	_, err := db.Builder().Table("users").Where("id", "=", 1).Update(context.Background(), []updateData{{Name: "test"}})
	if err == nil {
		t.Errorf("expected error for slice data in Update, got nil")
	}

	_, err = db.Builder().Table("users").Where("id", "=", 1).Update(context.Background(), 123)
	if err == nil {
		t.Errorf("expected error for int data in Update, got nil")
	}

	_, err = db.Builder().Table("users").Where("id", "=", 1).Update(context.Background(), nil)
	if err == nil {
		t.Errorf("expected error for nil data in Update, got nil")
	}
}

// TestSQLiteInteg_Bug_UpdateJoinDropsValueCondition 验证 SQLite UPDATE + JOIN 含 value 条件时
// 条件被静默丢弃：更新影响了不应被影响的行。
func TestSQLiteInteg_Bug_UpdateJoinDropsValueCondition(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)
	setupSQLiteProfilesTable(t, db)

	// profiles: user_id=1 active=99, user_id=2 active=99, user_id=3 active=99
	// 先将 user_id=2 的 active 设为 0，这样只有 user_id=1 和 3 的 active=99
	mustExec(t, db, `UPDATE profiles SET active = 0 WHERE user_id = 2`)

	type updateData struct {
		Name string `db:"name"`
	}
	// 意图：只更新 profiles.active=99 的用户（user 1 和 3）
	_, err := db.Builder().Table("users").
		JoinOn("profiles", func(jb *JoinBuilder) {
			jb.On("users.id", "=", "profiles.user_id")
			jb.Where("profiles.active", "=", 99)
		}).
		Update(context.Background(), updateData{Name: "updated"})
	if err != nil {
		t.Fatalf("Update error: %v", err)
	}

	// 检查 user 2 (bob) 是否被错误更新（bob 的 profiles.active=0，不应被更新）
	type row struct {
		Name string `db:"name"`
	}
	var r row
	assertNoError(t, db.Builder().Table("users").Select("name").Where("id", "=", 2).First(context.Background(), &r))
	if r.Name == "updated" {
		t.Errorf("BUG: user 2 (bob) should NOT be updated (profiles.active=0), but was updated due to dropped value condition")
	}
}

// TestSQLiteInteg_Bug_InsertNilPtrInSlice 验证指针切片含 nil 元素时 Insert 返回错误而非 panic。
func TestSQLiteInteg_Bug_InsertNilPtrInSlice(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)

	type insertData struct {
		Name  string `db:"name"`
		Age   int    `db:"age"`
		Email string `db:"email"`
	}
	data := []*insertData{
		{Name: "frank", Age: 40, Email: "frank@test.com"},
		nil,
		{Name: "grace", Age: 22, Email: "grace@test.com"},
	}
	_, err := db.Builder().Table("users").Insert(context.Background(), data)
	if err == nil {
		t.Fatalf("expected error for nil element in pointer slice, got nil")
	}
}

// TestSQLiteInteg_Complex_InsertUsingJoinGroupHaving 验证 INSERT USING 复杂 SELECT（JOIN + WHERE + GROUP BY + HAVING）。
// 预期归档：alice(25), bob(30)
func TestSQLiteInteg_Complex_InsertUsingJoinGroupHaving(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)
	setupSQLiteOrdersTable(t, db)

	mustExec(t, db, `CREATE TABLE users_archive (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		name TEXT,
		age INTEGER
	)`)

	sqlStr, args, err := db.Builder().
		Table("users_archive").
		ToInsertUsing([]string{"name", "age"}, func(sub *Builder) {
			sub.Table("users").
				Select("users.name", "users.age").
				JoinOn("orders", func(j *JoinBuilder) {
					j.On("users.id", "=", "orders.user_id")
				}).
				Where("orders.amount", ">", 30).
				GroupBy("users.id", "users.name", "users.age").
				Having("COUNT(*)", ">=", 2)
		})
	if err != nil {
		t.Fatalf("ToInsertUsing error: %v", err)
	}
	mustExec(t, db, sqlStr, args...)

	count, err := db.Builder().Table("users_archive").Count(context.Background())
	assertNoError(t, err)
	if count != 2 {
		t.Errorf("expected 2 archived users, got %d", count)
	}
}

// TestSQLiteInteg_InsertNilPointer 验证 Insert 传入 nil 结构体指针返回 ErrInvalidStruct 而非 panic。
func TestSQLiteInteg_InsertNilPointer(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)

	type user struct {
		Name string `db:"name"`
	}
	var u *user
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("Insert panicked on nil pointer: %v", r)
		}
	}()
	_, err := db.Builder().Table("users").Insert(context.Background(), u)
	if !errors.Is(err, ErrInvalidStruct) {
		t.Fatalf("expected ErrInvalidStruct, got %v", err)
	}
}

// TestSQLiteInteg_InsertUsingInvalidSubquery
// InsertUsing 子查询缺少数据源或带非法运算符时直接返回错误，不生成非法 SQL。
func TestSQLiteInteg_InsertUsingInvalidSubquery(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)

	mustExec(t, db, `CREATE TABLE users_archive (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		name TEXT
	)`)

	// 子查询缺少数据源 → ErrEmptyTable
	_, _, err := db.Builder().Table("users_archive").
		ToInsertUsing([]string{"name"}, func(sub *Builder) {})
	if !errors.Is(err, ErrEmptyTable) {
		t.Errorf("expected ErrEmptyTable, got %v", err)
	}

	// 子查询带非法运算符 → ErrInvalidOperator
	_, _, err = db.Builder().Table("users_archive").
		ToInsertUsing([]string{"name"}, func(sub *Builder) {
			sub.Table("users").Select("name").Where("id", "EVIL", 1)
		})
	if !errors.Is(err, ErrInvalidOperator) {
		t.Errorf("expected ErrInvalidOperator, got %v", err)
	}
}

// TestSQLiteInteg_InsertOrIgnoreConflictZero
// 冲突未插入任何行时受影响行数为 0。
func TestSQLiteInteg_InsertOrIgnoreConflictZero(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)

	type insertData struct {
		Name  string `db:"name"`
		Age   int    `db:"age"`
		Email string `db:"email"`
	}
	// email 已存在（alice@test.com）：未插入任何行，受影响行数为 0
	affected, err := db.Builder().Table("users").InsertOrIgnore(context.Background(),
		insertData{Name: "duplicate", Age: 99, Email: "alice@test.com"})
	if err != nil {
		t.Fatalf("InsertOrIgnore error: %v", err)
	}
	if affected != 0 {
		t.Errorf("expected 0 affected rows on conflict, got %d", affected)
	}
	// 新 email：正常插入 1 行
	affected, err = db.Builder().Table("users").InsertOrIgnore(context.Background(),
		insertData{Name: "frank", Age: 40, Email: "frank@test.com"})
	if err != nil {
		t.Fatalf("InsertOrIgnore error: %v", err)
	}
	if affected != 1 {
		t.Errorf("expected 1 affected row, got %d", affected)
	}
}

// TestSQLiteInteg_InsertGetIdExpression
// InsertGetId 的 Expression 值内联进 SQL，不产生绑定参数。
func TestSQLiteInteg_InsertGetIdExpression(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)

	type insertData struct {
		Name  string `db:"name"`
		Age   any    `db:"age"`
		Email string `db:"email"`
	}
	// any 字段放 Expression：age = 40 直接内联
	id, err := db.Builder().Table("users").InsertGetId(context.Background(),
		insertData{Name: "frank", Age: NewExpression("40"), Email: "frank@test.com"})
	if err != nil {
		t.Fatalf("InsertGetId error: %v", err)
	}
	if id != 6 {
		t.Errorf("expected id=6, got %d", id)
	}
	var age int
	err = db.Builder().Table("users").Select("age").Where("id", "=", 6).Value(context.Background(), &age)
	if err != nil {
		t.Fatalf("Value error: %v", err)
	}
	if age != 40 {
		t.Errorf("expected age=40, got %d", age)
	}
}

// TestSQLiteInteg_InsertGetIdEmptyData
// 空结构体/空切片插入被拒绝（zcdb 不支持 default values 空插入）。
func TestSQLiteInteg_InsertGetIdEmptyData(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)

	// 空结构体（无 db 字段）：ErrNoFields
	_, err := db.Builder().Table("users").InsertGetId(context.Background(), struct{}{})
	if !errors.Is(err, ErrNoFields) {
		t.Errorf("expected ErrNoFields, got %v", err)
	}
	// 空切片：ErrEmptyData
	type insertData struct {
		Name string `db:"name"`
	}
	_, err = db.Builder().Table("users").InsertGetId(context.Background(), []insertData{})
	if !errors.Is(err, ErrEmptyData) {
		t.Errorf("expected ErrEmptyData, got %v", err)
	}
}

// TestSQLiteInteg_UpsertEmptyUniqueBy
// SQLite 需要 uniqueBy 生成 ON CONFLICT 目标，空值直接拒绝。
func TestSQLiteInteg_UpsertEmptyUniqueBy(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)

	type upsertData struct {
		Name  string `db:"name"`
		Email string `db:"email"`
	}
	_, err := db.Builder().Table("users").Upsert(context.Background(),
		upsertData{Name: "frank", Email: "frank@test.com"},
		nil, []string{"name"})
	if !errors.Is(err, ErrUpsertUniqueByRequired) {
		t.Errorf("expected ErrUpsertUniqueByRequired, got %v", err)
	}
}

// TestSQLiteInteg_TruncateResetSequence
// SQLite truncate 清空数据并重置 AUTOINCREMENT 序列，自增主键从头开始。
func TestSQLiteInteg_TruncateResetSequence(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)

	// 先插入一条使序列推进到 6
	_, err := db.Builder().Table("users").Insert(context.Background(), struct {
		Name  string `db:"name"`
		Email string `db:"email"`
	}{Name: "frank", Email: "frank@test.com"})
	if err != nil {
		t.Fatalf("Insert error: %v", err)
	}
	// Truncate：清空数据并重置自增序列
	if err := db.Builder().Table("users").Truncate(context.Background()); err != nil {
		t.Fatalf("Truncate error: %v", err)
	}
	// 插入后 id 从头开始（1），证明 sqlite_sequence 已重置
	id, err := db.Builder().Table("users").InsertGetId(context.Background(), struct {
		Name  string `db:"name"`
		Email string `db:"email"`
	}{Name: "after_truncate", Email: "after@test.com"})
	if err != nil {
		t.Fatalf("InsertGetId error: %v", err)
	}
	if id != 1 {
		t.Errorf("expected id=1 after truncate (sequence reset), got %d", id)
	}
}

// TestSQLiteInteg_Truncate_NoSequenceTable 验证表从未使用 AUTOINCREMENT 时
// （sqlite_sequence 不存在）Truncate 通过 sqlite_master 预查询跳过序列清理、正常完成。
func TestSQLiteInteg_Truncate_NoSequenceTable(t *testing.T) {
	db := openSQLiteTestDB(t)
	// 无 AUTOINCREMENT 的普通表：写入数据不会创建 sqlite_sequence
	mustExec(t, db, `CREATE TABLE plain (
		id INTEGER PRIMARY KEY,
		name TEXT
	)`)
	mustExec(t, db, `INSERT INTO plain (id, name) VALUES (1, 'a'), (2, 'b')`)

	// 前置条件：确认 sqlite_sequence 确实不存在，保证测试场景成立
	var cnt int
	rows, err := db.Query(context.Background(), "SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='sqlite_sequence'")
	if err != nil {
		t.Fatalf("query sqlite_master failed: %v", err)
	}
	if !rows.Next() {
		t.Fatalf("sqlite_master query returned no row")
	}
	if err := rows.Scan(&cnt); err != nil {
		t.Fatalf("scan sqlite_master count failed: %v", err)
	}
	_ = rows.Close()
	if cnt != 0 {
		t.Fatalf("precondition violated: sqlite_sequence exists (count=%d)", cnt)
	}

	if err := db.Builder().Table("plain").Truncate(context.Background()); err != nil {
		t.Fatalf("Truncate error: %v", err)
	}
	count, err := db.Builder().Table("plain").Count(context.Background())
	if err != nil {
		t.Fatalf("Count error: %v", err)
	}
	if count != 0 {
		t.Errorf("expected 0 rows after truncate, got %d", count)
	}
}

// TestSQLiteInteg_TruncateInOuterTransactionRollback 验证 SQLite Truncate 已并入
// 调用方外层事务（ZCDB-05 回归锁定：修复前 DELETE 与清 sqlite_sequence 两步独立执行，
// 存在“数据已删但序列未重置”的中间窗口；事务化后外层回滚时数据应完整保留）。
func TestSQLiteInteg_TruncateInOuterTransactionRollback(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)

	rollbackErr := errors.New("force rollback")
	err := db.Transaction(context.Background(), func(txCtx context.Context) error {
		// Truncate 应经嵌套传播并入当前事务（而非另开新事务）
		if err := db.Builder().Table("users").Truncate(txCtx); err != nil {
			return err
		}
		// 事务内确认数据已清空
		count, err := db.Builder().Table("users").Count(txCtx)
		if err != nil {
			return err
		}
		if count != 0 {
			t.Fatalf("事务内 Truncate 后应为 0 行，实际 %d", count)
		}
		return rollbackErr
	})
	if !errors.Is(err, rollbackErr) {
		t.Fatalf("expected rollbackErr, got %v", err)
	}

	// 外层回滚后数据应完整保留（事务原子性：DELETE 与序列清理一同回滚）
	count, err := db.Builder().Table("users").Count(context.Background())
	if err != nil {
		t.Fatalf("Count error: %v", err)
	}
	if count != 5 {
		t.Errorf("回滚后数据应保留: expected 5 rows, got %d", count)
	}
}

// TestSQLiteInteg_Truncate_NoSequenceSkipsDelete 验证 sqlite_sequence 不存在时
// Truncate 通过 sqlite_master 预查询跳过序列清理：不执行注定失败的 DELETE FROM sqlite_sequence。
// 旧实现直接执行该 DELETE 并依赖错误文案 "no such table" 吞错（驱动文案变化或其它真实错误
// 恰好含相同子串即误判），本测试通过 SQL 回调捕获断言不再发出这条语句。
func TestSQLiteInteg_Truncate_NoSequenceSkipsDelete(t *testing.T) {
	var mu sync.Mutex
	var executed []string
	pool, err := NewPool(context.Background(), PoolConfig{DriverName: "sqlite", DSN: ":memory:"})
	if err != nil {
		t.Fatalf("failed to open sqlite: %v", err)
	}
	dao, err := NewDBDao(DBDaoConfig{Pool: pool, Dialect: "sqlite", OnSQL: func(ctx context.Context, _ Grammar, elapsed time.Duration, sqlStr string, args []any) {
		mu.Lock()
		executed = append(executed, sqlStr)
		mu.Unlock()
	}, TagName: "", Comment: ""})
	if err != nil {
		t.Fatalf("failed to create dao: %v", err)
	}
	t.Cleanup(func() { _ = dao.Close() })

	// 无 AUTOINCREMENT 表：sqlite_sequence 不存在
	mustExec(t, dao, `CREATE TABLE plain (
		id INTEGER PRIMARY KEY,
		name TEXT
	)`)
	mustExec(t, dao, `INSERT INTO plain (id, name) VALUES (1, 'a')`)
	mu.Lock()
	executed = executed[:0]
	mu.Unlock()

	if err := dao.Builder().Table("plain").Truncate(context.Background()); err != nil {
		t.Fatalf("Truncate error: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	// 不得发出序列清理 DELETE（旧实现会执行并吞掉 "no such table" 错误）
	for _, s := range executed {
		if strings.Contains(s, "DELETE FROM sqlite_sequence") {
			t.Errorf("sqlite_sequence 不存在时不应执行序列清理 DELETE，实际执行: %s", s)
		}
	}
	// 预查询 sqlite_master 必须发生（新路径的判定依据）
	found := false
	for _, s := range executed {
		if strings.Contains(s, "sqlite_master") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected sqlite_master pre-check, executed: %v", executed)
	}
}

// TestSQLiteInteg_Truncate_ReadOnlyDB 验证只读库上 Truncate 的真实错误如实上报（不被吞掉）。
func TestSQLiteInteg_Truncate_ReadOnlyDB(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "readonly.db")

	// 先以读写方式建库并写入数据
	pool, err := NewPool(context.Background(), PoolConfig{DriverName: "sqlite", DSN: "file:" + path})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	dao, err := NewDBDao(DBDaoConfig{Pool: pool, Dialect: "sqlite", OnSQL: nil, TagName: "", Comment: ""})
	if err != nil {
		t.Fatalf("create dao failed: %v", err)
	}
	mustExec(t, dao, `CREATE TABLE users (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT)`)
	mustExec(t, dao, `INSERT INTO users (name) VALUES ('alice')`)
	_ = dao.Close()

	// 以只读模式重新打开：主语句 DELETE 即失败，Truncate 必须返回该真实错误
	roPool, err := NewPool(context.Background(), PoolConfig{DriverName: "sqlite", DSN: "file:" + path + "?mode=ro"})
	if err != nil {
		t.Fatalf("open readonly sqlite failed: %v", err)
	}
	roDAO, err := NewDBDao(DBDaoConfig{Pool: roPool, Dialect: "sqlite", OnSQL: nil, TagName: "", Comment: ""})
	if err != nil {
		t.Fatalf("create readonly dao failed: %v", err)
	}
	t.Cleanup(func() { _ = roDAO.Close() })

	err = roDAO.Builder().Table("users").Truncate(context.Background())
	if err == nil {
		t.Fatalf("expected readonly database error, got nil")
	}
}

// TestSQLiteInteg_JsonUpdate 验证 JSON 更新用 Update 值传 Expression
// （json_patch 合并），覆盖基本/嵌套/数组替换。
func TestSQLiteInteg_JsonUpdate(t *testing.T) {
	db := openSQLiteTestDB(t)

	mustExec(t, db, `CREATE TABLE json_conv_test (
		id       INTEGER PRIMARY KEY AUTOINCREMENT,
		json_val TEXT NOT NULL
	)`)
	mustExec(t, db, `INSERT INTO json_conv_test (json_val) VALUES
		('{"name":"alice","age":25,"address":{"city":"Shanghai"}}'),
		('["red","green"]')`)

	type jsonUpdate struct {
		JsonVal any `db:"json_val"`
	}

	// 基本：json_patch 合并顶层字段
	_, err := db.Builder().Table("json_conv_test").Where("id", "=", 1).
		Update(context.Background(), jsonUpdate{JsonVal: NewExpression(`json_patch(ifnull(json_val, '{}'), '{"age":26}')`)})
	if err != nil {
		t.Fatalf("Update basic error: %v", err)
	}
	var val string
	err = db.Builder().Table("json_conv_test").Select("json_val").Where("id", "=", 1).
		Value(context.Background(), &val)
	if err != nil {
		t.Fatalf("Value basic error: %v", err)
	}
	if !strings.Contains(val, `"age":26`) {
		t.Errorf("basic update: expected age=26 in %s", val)
	}

	// 嵌套：json_patch 合并嵌套对象
	_, err = db.Builder().Table("json_conv_test").Where("id", "=", 1).
		Update(context.Background(), jsonUpdate{JsonVal: NewExpression(`json_patch(ifnull(json_val, '{}'), '{"address":{"city":"Guangzhou"}}')`)})
	if err != nil {
		t.Fatalf("Update nested error: %v", err)
	}
	err = db.Builder().Table("json_conv_test").Select("json_val").Where("id", "=", 1).
		Value(context.Background(), &val)
	if err != nil {
		t.Fatalf("Value nested error: %v", err)
	}
	if !strings.Contains(val, `"city":"Guangzhou"`) {
		t.Errorf("nested update: expected city=Guangzhou in %s", val)
	}

	// 数组：json_patch 整体替换数组
	_, err = db.Builder().Table("json_conv_test").Where("id", "=", 2).
		Update(context.Background(), jsonUpdate{JsonVal: NewExpression(`json_patch(ifnull(json_val, '{}'), '["blue","yellow"]')`)})
	if err != nil {
		t.Fatalf("Update array error: %v", err)
	}
	err = db.Builder().Table("json_conv_test").Select("json_val").Where("id", "=", 2).
		Value(context.Background(), &val)
	if err != nil {
		t.Fatalf("Value array error: %v", err)
	}
	if !strings.Contains(val, `"blue"`) || !strings.Contains(val, `"yellow"`) || strings.Contains(val, "red") {
		t.Errorf("array update: expected [blue,yellow] in %s", val)
	}
}

// TestSQLiteInteg_NewApi_IncrementDecrement 验证原子自增/自减（含多列、保护机制）。
func TestSQLiteInteg_NewApi_IncrementDecrement(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteWalletsTable(t, db)

	ctx := context.Background()

	// 单列自增
	affected, err := db.Builder().Table("wallets").Where("id", "=", 1).Increment(ctx, "balance", 50)
	assertNoError(t, err)
	if affected != 1 {
		t.Errorf("Increment affected: expected 1, got %d", affected)
	}
	var balance int
	err = db.Builder().Table("wallets").Where("id", "=", 1).Select("balance").Value(ctx, &balance)
	assertNoError(t, err)
	if balance != 150 {
		t.Errorf("balance after increment: expected 150, got %d", balance)
	}

	// 多列自增（extra 成对传参）
	_, err = db.Builder().Table("wallets").Where("id", "=", 1).Increment(ctx, "balance", 10, "points", 5)
	assertNoError(t, err)
	type wallet struct {
		Balance int `db:"balance"`
		Points  int `db:"points"`
	}
	var w wallet
	err = db.Builder().Table("wallets").Where("id", "=", 1).Select("balance", "points").First(ctx, &w)
	assertNoError(t, err)
	if w.Balance != 160 || w.Points != 15 {
		t.Errorf("multi-column increment: expected {160 15}, got %+v", w)
	}

	// 自减
	_, err = db.Builder().Table("wallets").Where("id", "=", 1).Decrement(ctx, "balance", 30)
	assertNoError(t, err)
	err = db.Builder().Table("wallets").Where("id", "=", 1).Select("balance").Value(ctx, &balance)
	assertNoError(t, err)
	if balance != 130 {
		t.Errorf("balance after decrement: expected 130, got %d", balance)
	}

	// 保护机制：无 WHERE 拒绝
	_, err = db.Builder().Table("wallets").Increment(ctx, "balance", 1)
	if !errors.Is(err, ErrUpdateWithoutWhere) {
		t.Errorf("expected ErrUpdateWithoutWhere, got %v", err)
	}
	_, err = db.Builder().Table("wallets").Decrement(ctx, "balance", 1)
	if !errors.Is(err, ErrUpdateWithoutWhere) {
		t.Errorf("expected ErrUpdateWithoutWhere, got %v", err)
	}

	// Force 放行全表
	_, err = db.Builder().Table("wallets").Force().Increment(ctx, "points", 1)
	assertNoError(t, err)
	var points []int
	err = db.Builder().Table("wallets").OrderBy("id", "ASC").Pluck(ctx, &points, "points")
	assertNoError(t, err)
	if len(points) != 2 || points[0] != 16 || points[1] != 21 {
		t.Errorf("Force increment: expected [16 21], got %v", points)
	}

	// extra 参数非成对 → ErrIncrementColumns
	_, err = db.Builder().Table("wallets").Where("id", "=", 1).Increment(ctx, "balance", 1, "points")
	if !errors.Is(err, ErrIncrementColumns) {
		t.Errorf("expected ErrIncrementColumns, got %v", err)
	}
	// extra 列名非 string → ErrIncrementColumns
	_, err = db.Builder().Table("wallets").Where("id", "=", 1).Increment(ctx, "balance", 1, 123, 5)
	if !errors.Is(err, ErrIncrementColumns) {
		t.Errorf("expected ErrIncrementColumns, got %v", err)
	}
}

// TestSQLiteInteg_NewApi_InsertOrIgnoreUsing 验证 INSERT OR IGNORE INTO ... SELECT 冲突忽略。
func TestSQLiteInteg_NewApi_InsertOrIgnoreUsing(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)
	setupSQLiteArchiveTable(t, db)

	// users 中 active：alice/bob/diana；alice 与 archive 冲突 → 忽略，bob/diana 插入
	affected, err := db.Builder().Table("archive").InsertOrIgnoreUsing(
		context.Background(),
		[]string{"name", "email"},
		func(q *Builder) {
			q.Table("users").Select("name", "email").Where("status", "=", "active")
		},
	)
	assertNoError(t, err)
	if affected != 2 {
		t.Errorf("InsertOrIgnoreUsing affected: expected 2, got %d", affected)
	}

	count, err := db.Builder().Table("archive").Count(context.Background())
	assertNoError(t, err)
	if count != 4 { // 原 2 + 新 2
		t.Errorf("archive count: expected 4, got %d", count)
	}
}

// TestSQLiteInteg_NewApi_DeleteJoin 验证按关联条件删除（SQLite 编译为主键 IN 子查询）。
func TestSQLiteInteg_NewApi_DeleteJoin(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)
	setupSQLiteOrdersTable(t, db)
	setupSQLiteProfilesTable(t, db)

	ctx := context.Background()

	// 删除存在金额 > 100 订单的用户：alice/bob/diana
	affected, err := db.Builder().Table("users").
		Join("orders", "users.id", "=", "orders.user_id").
		Where("orders.amount", ">", 100).
		DeleteJoin(ctx)
	assertNoError(t, err)
	if affected != 3 {
		t.Errorf("DeleteJoin affected: expected 3, got %d", affected)
	}
	count, err := db.Builder().Table("users").Count(ctx)
	assertNoError(t, err)
	if count != 2 { // charlie、eve
		t.Errorf("users after DeleteJoin: expected 2, got %d", count)
	}

	// 有 join 无 where：保护机制放行（join 本身限定了删除范围）
	affected, err = db.Builder().Table("users").
		Join("profiles", "users.id", "=", "profiles.user_id").
		DeleteJoin(ctx)
	assertNoError(t, err)
	if affected != 1 { // charlie（profiles 中有 user_id=3）
		t.Errorf("DeleteJoin join-only affected: expected 1, got %d", affected)
	}

	// 无 join 无 where：DeleteJoin 自身的参数错误优先返回
	_, err = db.Builder().Table("users").DeleteJoin(ctx)
	if !errors.Is(err, ErrDeleteJoinNoJoin) {
		t.Errorf("expected ErrDeleteJoinNoJoin, got %v", err)
	}

	// Force 绕过保护但无 join：ErrDeleteJoinNoJoin
	_, err = db.Builder().Table("users").Force().DeleteJoin(ctx)
	if !errors.Is(err, ErrDeleteJoinNoJoin) {
		t.Errorf("expected ErrDeleteJoinNoJoin, got %v", err)
	}
}

// TestSQLiteInteg_Bug_EmptyWhereRawProtection 锁定 B1 修复：
// 空串/纯空白 WhereRaw 编译后无任何条件，不得计为有效 WHERE——
// 修复前 WhereRaw("").Delete 会绕过保护删除全表（实测 affected=2）。
func TestSQLiteInteg_Bug_EmptyWhereRawProtection(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)
	ctx := context.Background()

	for _, raw := range []string{"", "   "} {
		_, err := db.Builder().Table("users").WhereRaw(raw).Delete(ctx)
		if !errors.Is(err, ErrDeleteWithoutWhere) {
			t.Errorf("Delete with WhereRaw(%q): expected ErrDeleteWithoutWhere, got %v", raw, err)
		}
		_, err = db.Builder().Table("users").WhereRaw(raw).Update(ctx, struct {
			Status string `db:"status"`
		}{Status: "x"})
		if !errors.Is(err, ErrUpdateWithoutWhere) {
			t.Errorf("Update with WhereRaw(%q): expected ErrUpdateWithoutWhere, got %v", raw, err)
		}
		_, err = db.Builder().Table("users").WhereRaw(raw).Increment(ctx, "age", 1)
		if !errors.Is(err, ErrUpdateWithoutWhere) {
			t.Errorf("Increment with WhereRaw(%q): expected ErrUpdateWithoutWhere, got %v", raw, err)
		}
	}

	// 数据未被破坏
	count, err := db.Builder().Table("users").Count(ctx)
	assertNoError(t, err)
	if count != 5 {
		t.Fatalf("users count after rejected ops: expected 5, got %d", count)
	}

	// 对照：非空 Raw 仍是有效限定/逃生口，保护逻辑不误伤
	affected, err := db.Builder().Table("users").WhereRaw("1 = 1").Delete(ctx)
	assertNoError(t, err)
	if affected != 5 {
		t.Errorf("Delete with WhereRaw(\"1 = 1\"): expected 5, got %d", affected)
	}
}

// TestSQLiteInteg_Bug_ExistsTruthProtection 锁定 DOC-13：EXISTS 内层恒假时子查询必然零行，
// 整体恒假，写保护应放行并执行零行写；修复前它被误判为恒真而返回 ErrDeleteWithoutWhere。
// 同时锁定刻意保留的保守规则：NOT EXISTS 不对内层真值取反——内层恒真/恒假仍计恒真并拒绝，
// 因为子查询表为空时 NOT EXISTS 对每行都成立，取反会放行全表删除（本用例用 Force 实测该风险）。
func TestSQLiteInteg_Bug_ExistsTruthProtection(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)
	mustExec(t, db, `DROP TABLE IF EXISTS guard_flags`)
	mustExec(t, db, `CREATE TABLE guard_flags (id INTEGER PRIMARY KEY, name TEXT)`)
	defer mustExec(t, db, `DROP TABLE IF EXISTS guard_flags`)
	ctx := context.Background()

	// 内层恒假（空 WhereIn → 0 = 1）：EXISTS 恒假 → 放行，零行写，数据不动
	affected, err := db.Builder().Table("users").
		WhereExists(func(q *Builder) { q.Table("guard_flags").WhereIn("id", []any{}) }).
		Delete(ctx)
	assertNoError(t, err)
	if affected != 0 {
		t.Errorf("EXISTS 内层恒假的 Delete: expected 0 affected, got %d", affected)
	}
	affected, err = db.Builder().Table("users").
		WhereExists(func(q *Builder) { q.Table("guard_flags").WhereIn("id", []any{}) }).
		Update(ctx, struct {
			Status string `db:"status"`
		}{Status: "x"})
	assertNoError(t, err)
	if affected != 0 {
		t.Errorf("EXISTS 内层恒假的 Update: expected 0 affected, got %d", affected)
	}
	count, err := db.Builder().Table("users").Count(ctx)
	assertNoError(t, err)
	if count != 5 {
		t.Fatalf("零行写后 users 应保持 5 行，实际 %d", count)
	}

	// NOT EXISTS 内层恒真（空 WhereNotIn → 1 = 1）与内层恒假：均按恒真拒绝
	for _, inner := range []func(*Builder){
		func(q *Builder) { q.Table("guard_flags").WhereNotIn("id", []any{}) },
		func(q *Builder) { q.Table("guard_flags").WhereIn("id", []any{}) },
	} {
		_, err := db.Builder().Table("users").WhereNotExists(inner).Delete(ctx)
		if !errors.Is(err, ErrDeleteWithoutWhere) {
			t.Errorf("NOT EXISTS 内层非未知应拒绝，实际 err=%v", err)
		}
	}

	// 风险实证：guard_flags 为空表时 NOT EXISTS 对每行成立，Force 会删光 users
	affected, err = db.Builder().Table("users").
		WhereNotExists(func(q *Builder) { q.Table("guard_flags").WhereNotIn("id", []any{}) }).
		Force().Delete(ctx)
	assertNoError(t, err)
	if affected != 5 {
		t.Errorf("空表 NOT EXISTS + Force 应删光 5 行（证明取反不安全），实际 %d", affected)
	}
}

// TestSQLiteInteg_Bug_DanglingBoolean 锁定 M3 修复：
// 首条子句编译为空（空 Raw/空嵌套组）时，后续子句不得带悬挂连接词——
// 修复前产出 "WHERE AND ..." / "ON AND ..." / "HAVING AND ..." 语法错误。
func TestSQLiteInteg_Bug_DanglingBoolean(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)
	setupSQLiteProfilesTable(t, db)
	ctx := context.Background()

	// ON 侧：JoinBuilder 首条件为空 Raw（修复前 "ON AND ..." 语法错误）
	count, err := db.Builder().Table("users").
		JoinOn("profiles", func(j *JoinBuilder) {
			j.Raw("").On("profiles.user_id", "=", "users.id").Where("profiles.active", "=", 99)
		}).Count(ctx)
	assertNoError(t, err)
	if count != 3 { // profiles 覆盖 user 1,2,3
		t.Errorf("Join with leading empty Raw: expected 3, got %d", count)
	}

	// HAVING 侧：首条 HavingRaw 为空（修复前 "HAVING AND ..." 语法错误）
	var statuses []string
	err = db.Builder().Table("users").Select("status").GroupBy("status").
		HavingRaw("").Having("status", "=", "inactive").
		Pluck(ctx, &statuses, "status")
	assertNoError(t, err)
	if len(statuses) != 1 || statuses[0] != "inactive" {
		t.Errorf("Having after empty HavingRaw: expected [inactive], got %v", statuses)
	}

	// WHERE 侧：空 Raw 后的有效条件正常生效（修复前 "WHERE AND `id` = ?" 语法错误）
	affected, err := db.Builder().Table("users").WhereRaw("").Where("id", "=", 1).Delete(ctx)
	assertNoError(t, err)
	if affected != 1 {
		t.Errorf("Delete after empty WhereRaw: expected 1, got %d", affected)
	}
}

// TestSQLiteInteg_Bug_UpdateMixedJoinBindings 锁定 B2 修复（Update 与 toIncDec 路径）：
// 靠前 join 带 ON 值绑定 + 靠后 join 为带绑定的派生表时，
// 修复前占位符顺序（FROM 派生表先于 ON 条件）与绑定数组顺序（per-join 收集）错位，
// profiles.active 会被绑成子查询的 100 → 0 行命中。
func TestSQLiteInteg_Bug_UpdateMixedJoinBindings(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)
	setupSQLiteProfilesTable(t, db)
	setupSQLiteOrdersTable(t, db)
	ctx := context.Background()

	// profiles.active=99 → user 1,2,3；orders amount>100 → user 1,2,4；
	// 交集 1,2 且 status='active' → alice/bob 2 行
	buildChain := func() *Builder {
		sub := db.Builder().Table("orders").Select("user_id").Where("amount", ">", 100)
		return db.Builder().Table("users").
			JoinOn("profiles", func(j *JoinBuilder) {
				j.On("profiles.user_id", "=", "users.id").Where("profiles.active", "=", 99)
			}).
			JoinSub(sub, "o", func(j *JoinBuilder) { j.On("o.user_id", "=", "users.id") }).
			Where("users.status", "=", "active")
	}

	affected, err := buildChain().Update(ctx, struct {
		Status string `db:"status"`
	}{Status: "vip"})
	assertNoError(t, err)
	if affected != 2 {
		t.Fatalf("Update mixed-join affected: expected 2, got %d", affected)
	}
	vipCount, err := db.Builder().Table("users").Where("status", "=", "vip").Count(ctx)
	assertNoError(t, err)
	if vipCount != 2 {
		t.Errorf("vip count: expected 2, got %d", vipCount)
	}

	// toIncDec 路径（同样的混合 join 绑定顺序）：alice 25→26, bob 30→31
	sub := db.Builder().Table("orders").Select("user_id").Where("amount", ">", 100)
	affected, err = db.Builder().Table("users").
		JoinOn("profiles", func(j *JoinBuilder) {
			j.On("profiles.user_id", "=", "users.id").Where("profiles.active", "=", 99)
		}).
		JoinSub(sub, "o", func(j *JoinBuilder) { j.On("o.user_id", "=", "users.id") }).
		Where("users.status", "=", "vip").
		Increment(ctx, "age", 1)
	assertNoError(t, err)
	if affected != 2 {
		t.Fatalf("Increment mixed-join affected: expected 2, got %d", affected)
	}
	var age int
	err = db.Builder().Table("users").Select("age").Where("id", "=", 1).Value(ctx, &age)
	assertNoError(t, err)
	if age != 26 {
		t.Errorf("alice age after increment: expected 26, got %d", age)
	}
	err = db.Builder().Table("users").Select("age").Where("id", "=", 2).Value(ctx, &age)
	assertNoError(t, err)
	if age != 31 {
		t.Errorf("bob age after increment: expected 31, got %d", age)
	}
}

// TestSQLiteInteg_Bug_DeleteJoinMixedBindings 锁定 B2 修复（DeleteJoin 路径）：
// SQLite 走主键 IN 子查询直译 JOIN（绑定顺序天然一致，本用例防回归）；
// 错位敏感方言为 PG（USING 形态），见 TestPgInteg_Bug_DeleteJoinMixedBindings。
func TestSQLiteInteg_Bug_DeleteJoinMixedBindings(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)
	setupSQLiteProfilesTable(t, db)
	setupSQLiteOrdersTable(t, db)
	ctx := context.Background()

	sub := db.Builder().Table("orders").Select("user_id").Where("amount", ">", 100)
	affected, err := db.Builder().Table("users").
		JoinOn("profiles", func(j *JoinBuilder) {
			j.On("profiles.user_id", "=", "users.id").Where("profiles.active", "=", 99)
		}).
		JoinSub(sub, "o", func(j *JoinBuilder) { j.On("o.user_id", "=", "users.id") }).
		Where("users.status", "=", "active").
		DeleteJoin(ctx)
	assertNoError(t, err)
	if affected != 2 { // alice/bob
		t.Fatalf("DeleteJoin mixed-join affected: expected 2, got %d", affected)
	}
	count, err := db.Builder().Table("users").Count(ctx)
	assertNoError(t, err)
	if count != 3 { // charlie/diana/eve
		t.Errorf("users after DeleteJoin: expected 3, got %d", count)
	}
}

// TestSQLiteInteg_Bug_UpsertDefaultExcludeUniqueBy 锁定 m1 修复：
// updateColumns 为空时默认更新所有插入列并排除 uniqueBy 列；
// 全部插入列均为 uniqueBy 时退化为「冲突时不更新」（修复前生成空 SET → 语法错误）。
func TestSQLiteInteg_Bug_UpsertDefaultExcludeUniqueBy(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)
	ctx := context.Background()

	// 默认 updateColumns（nil）：冲突时更新 name/age（uniqueBy 的 email 不参与 SET）
	_, err := db.Builder().Table("users").Upsert(ctx, struct {
		Name  string `db:"name"`
		Age   int    `db:"age"`
		Email string `db:"email"`
	}{Name: "alice_new", Age: 99, Email: "alice@test.com"}, []string{"email"}, nil)
	assertNoError(t, err)
	var name string
	var age int
	err = db.Builder().Table("users").Select("name").Where("email", "=", "alice@test.com").Value(ctx, &name)
	assertNoError(t, err)
	err = db.Builder().Table("users").Select("age").Where("email", "=", "alice@test.com").Value(ctx, &age)
	assertNoError(t, err)
	if name != "alice_new" || age != 99 {
		t.Errorf("default upsert columns: expected alice_new/99, got %s/%d", name, age)
	}

	// 全部插入列均为 uniqueBy（自建表，避免 users.name 的 NOT NULL 约束干扰）：
	// 冲突时 DO NOTHING，不报错、不更新（修复前生成空 SET → 语法错误）
	mustExec(t, db, `CREATE TABLE tokens (id INTEGER PRIMARY KEY AUTOINCREMENT, token TEXT UNIQUE, hits INTEGER DEFAULT 0)`)
	mustExec(t, db, `INSERT INTO tokens (token, hits) VALUES ('tok1', 5)`)
	_, err = db.Builder().Table("tokens").Upsert(ctx, struct {
		Token string `db:"token"`
	}{Token: "tok1"}, []string{"token"}, nil)
	assertNoError(t, err)
	var hits int
	err = db.Builder().Table("tokens").Select("hits").Where("token", "=", "tok1").Value(ctx, &hits)
	assertNoError(t, err)
	if hits != 5 {
		t.Errorf("upsert all-uniqueBy should not update, got hits=%d", hits)
	}

	// 全部列为 uniqueBy 且 key 不存在：正常插入新行（默认值生效）
	_, err = db.Builder().Table("tokens").Upsert(ctx, struct {
		Token string `db:"token"`
	}{Token: "tok2"}, []string{"token"}, nil)
	assertNoError(t, err)
	exists, err := db.Builder().Table("tokens").Where("token", "=", "tok2").Exists(ctx)
	assertNoError(t, err)
	if !exists {
		t.Errorf("upsert all-uniqueBy new row should be inserted")
	}
}

// TestSQLiteInteg_Bug_UpsertExpressionValue 锁定 m2 修复：
// Upsert 的 Expression 字段值内联进 SQL（修复前作为绑定值传给驱动必报错）。
func TestSQLiteInteg_Bug_UpsertExpressionValue(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)
	ctx := context.Background()

	_, err := db.Builder().Table("users").Upsert(ctx, struct {
		Name  string `db:"name"`
		Age   any    `db:"age"`
		Email string `db:"email"`
	}{Name: "frank", Age: NewExpression("40"), Email: "frank@test.com"},
		[]string{"email"}, []string{"name", "age"})
	assertNoError(t, err)

	var age int
	err = db.Builder().Table("users").Select("age").Where("email", "=", "frank@test.com").Value(ctx, &age)
	assertNoError(t, err)
	if age != 40 {
		t.Errorf("upsert expression age: expected 40, got %d", age)
	}
}

// TestSQLiteInteg_Bug_MixedCaseOperatorDirection 锁定 m3 修复：
// 运算符与排序方向的大小写归一化不再仅对首字符小写生效——
// 修复前 "Like" 误报 ErrInvalidOperator、"Desc" 静默归一为 ASC。
func TestSQLiteInteg_Bug_MixedCaseOperatorDirection(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)
	ctx := context.Background()

	var names []string
	err := db.Builder().Table("users").Where("name", "Like", "ali%").Pluck(ctx, &names, "name")
	assertNoError(t, err)
	if len(names) != 1 || names[0] != "alice" {
		t.Errorf("mixed-case Like: expected [alice], got %v", names)
	}

	var ids []int
	err = db.Builder().Table("users").OrderBy("id", "Desc").Pluck(ctx, &ids, "id")
	assertNoError(t, err)
	if len(ids) != 5 || ids[0] != 5 {
		t.Errorf("mixed-case Desc: expected first id=5, got %v", ids)
	}
}

// TestSQLiteInteg_Bug_OnSQLPanicRecovered 锁定 m5 修复：
// 慢 SQL 回调 panic 被 recover 隔离，不影响 Exec/Query 主流程。
func TestSQLiteInteg_Bug_OnSQLPanicRecovered(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)

	panicDao, err := NewDBDao(DBDaoConfig{Pool: db.Pool(), Dialect: "sqlite", OnSQL: func(ctx context.Context, _ Grammar, elapsed time.Duration, sqlStr string, args []any) {
		panic("callback boom")
	}, TagName: "", Comment: ""})
	assertNoError(t, err)
	ctx := context.Background()

	// Exec 路径
	_, err = panicDao.Builder().Table("users").Insert(ctx, struct {
		Name  string `db:"name"`
		Email string `db:"email"`
	}{Name: "frank", Email: "frank@test.com"})
	assertNoError(t, err)

	// Query 路径
	rows, err := panicDao.Query(ctx, `SELECT COUNT(*) AS cnt FROM users`)
	assertNoError(t, err)
	var dest []struct {
		Cnt int `db:"cnt"`
	}
	err = ScanStructClose(rows, &dest, nil)
	assertNoError(t, err)
	if len(dest) != 1 || dest[0].Cnt != 6 {
		t.Errorf("query after panicked callback: expected cnt=6, got %+v", dest)
	}
}

// TestSQLiteInteg_TruncateSequenceStates 覆盖 SQLite Truncate 的两种序列状态：
// 先清无 AUTOINCREMENT 的表（sqlite_sequence 不存在 → 跳过清理），
// 再清有 AUTOINCREMENT 的表（存在 → 删除序列记录，自增从头开始）。
// 顺序不可颠倒：首个用例依赖库内尚未出现 sqlite_sequence。
// （原 crossDialect 方言特有用例归位。）
func TestSQLiteInteg_TruncateSequenceStates(t *testing.T) {
	dao := openSQLiteTestDB(t)
	ctx := context.Background()

	// 状态一：库内尚无 sqlite_sequence（未使用过 AUTOINCREMENT）
	crossDialectExec(t, dao, `CREATE TABLE cross_dialect_plain (id INTEGER PRIMARY KEY, name TEXT)`)
	crossDialectExec(t, dao, `INSERT INTO cross_dialect_plain (id, name) VALUES (1, 'a')`)
	if err := dao.Builder().Table("cross_dialect_plain").Truncate(ctx); err != nil {
		t.Fatalf("Truncate 无 AUTOINCREMENT 表不应报错: %v", err)
	}
	n, err := dao.Builder().Table("cross_dialect_plain").Count(ctx)
	if err != nil || n != 0 {
		t.Fatalf("Truncate 后应为空表，实际 %d, err=%v", n, err)
	}

	// 状态二：AUTOINCREMENT 表 → sqlite_sequence 存在，清理后自增重置
	crossDialectExec(t, dao, `CREATE TABLE cross_dialect_auto (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT)`)
	crossDialectExec(t, dao, `INSERT INTO cross_dialect_auto (name) VALUES ('a'), ('b')`)
	if err := dao.Builder().Table("cross_dialect_auto").Truncate(ctx); err != nil {
		t.Fatalf("Truncate AUTOINCREMENT 表不应报错: %v", err)
	}
	crossDialectExec(t, dao, `INSERT INTO cross_dialect_auto (name) VALUES ('c')`)
	var id int64
	if err := dao.Builder().Table("cross_dialect_auto").Select("id").Value(ctx, &id); err != nil {
		t.Fatalf("查询 Truncate 后自增值失败: %v", err)
	}
	if id != 1 {
		t.Fatalf("Truncate 后自增应重置为 1，实际 %d", id)
	}
}

// TestSQLiteInteg_TransactionPoolOwnership 用两个真实 SQLite 文件验证事务 context 的 Pool 归属：
// 同一 Pool 的不同 DAO 复用事务，另一 Pool 的原始 SQL、Builder 与嵌套 Transaction 均被拒绝且不误写。
func TestSQLiteInteg_TransactionPoolOwnership(t *testing.T) {
	open := func(path string) (*Pool, *DBDao) {
		t.Helper()
		pool, err := NewPool(context.Background(), PoolConfig{DriverName: "sqlite", DSN: path, MaxOpenConns: 1})
		if err != nil {
			t.Fatalf("打开 SQLite Pool 失败: %v", err)
		}
		t.Cleanup(func() {
			if err := pool.Close(); err != nil {
				t.Errorf("关闭 SQLite Pool 失败: %v", err)
			}
		})
		dao, err := NewDBDao(DBDaoConfig{Pool: pool, Dialect: "sqlite", OnSQL: nil, TagName: "", Comment: ""})
		if err != nil {
			t.Fatalf("创建 SQLite DAO 失败: %v", err)
		}
		return pool, dao
	}
	pool1, dao1 := open(filepath.Join(t.TempDir(), "owner.db"))
	_, dao2 := open(filepath.Join(t.TempDir(), "other.db"))
	dao1Peer, err := NewDBDao(DBDaoConfig{Pool: pool1, Dialect: "sqlite", OnSQL: nil, TagName: "", Comment: ""})
	if err != nil {
		t.Fatalf("创建同 Pool DAO 失败: %v", err)
	}
	for _, dao := range []*DBDao{dao1, dao2} {
		crossDialectExec(t, dao, `CREATE TABLE tx_owner_items (id INTEGER PRIMARY KEY, name TEXT)`)
	}

	ctx := context.Background()
	nestedCalled := false
	err = dao1.Transaction(ctx, func(txCtx context.Context) error {
		if _, err := dao1Peer.Exec(txCtx, `INSERT INTO tx_owner_items (id, name) VALUES (?, ?)`, 1, "same-pool"); err != nil {
			return fmt.Errorf("同 Pool DAO 复用事务失败: %w", err)
		}
		if result, err := dao2.Exec(txCtx, `INSERT INTO tx_owner_items (id, name) VALUES (?, ?)`, 2, "wrong-pool"); result != nil || !errors.Is(err, ErrTxOwnerMismatch) {
			t.Fatalf("跨 Pool Exec: result=%v err=%v", result, err)
		}
		if rows, err := dao2.Query(txCtx, `SELECT id FROM tx_owner_items`); rows != nil || !errors.Is(err, ErrTxOwnerMismatch) {
			t.Fatalf("跨 Pool Query: rows=%v err=%v", rows, err)
		}
		if affected, err := dao2.Builder().Table("tx_owner_items").Insert(txCtx, struct {
			ID   int    `db:"id"`
			Name string `db:"name"`
		}{ID: 3, Name: "builder"}); affected != 0 || !errors.Is(err, ErrTxOwnerMismatch) {
			t.Fatalf("跨 Pool Builder: affected=%d err=%v", affected, err)
		}
		if err := dao2.Transaction(txCtx, func(context.Context) error {
			nestedCalled = true
			return nil
		}); !errors.Is(err, ErrTxOwnerMismatch) {
			t.Fatalf("跨 Pool Transaction: %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("外层事务失败: %v", err)
	}
	if nestedCalled {
		t.Fatal("跨 Pool Transaction 不得调用回调")
	}
	for _, tc := range []struct {
		name string
		dao  *DBDao
		want int
	}{
		{"owner", dao1, 1},
		{"other", dao2, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			count, err := tc.dao.Builder().Table("tx_owner_items").Count(ctx)
			if err != nil || count != tc.want {
				t.Fatalf("事务归属数据校验: count=%d want=%d err=%v", count, tc.want, err)
			}
		})
	}
}
