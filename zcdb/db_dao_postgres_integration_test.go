// 本文件为 PostgreSQL 集成测试——db_dao.go 事务。
// 测试需真实数据库连接，连接与建表 helper 见 testhelpers_postgres_test.go。
package zcdb

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// TestPgInteg_TransactionCommit 验证事务提交：回调返回 nil 时，修改持久化。
func TestPgInteg_TransactionCommit(t *testing.T) {
	db := openPgTestDB(t)
	setupPgUsersTable(t, db)

	err := db.Transaction(context.Background(), func(ctx context.Context) error {
		type updateData struct {
			Name string `db:"name"`
		}
		_, err := db.Builder().Table("users").Where("id", "=", 1).Update(ctx, updateData{Name: "alice_tx"})
		return err
	})
	if err != nil {
		t.Fatalf("Transaction error: %v", err)
	}

	// 提交后数据应持久化
	type row struct {
		Name string `db:"name"`
	}
	var r row
	err = db.Builder().Table("users").Select("name").Where("id", "=", 1).First(context.Background(), &r)
	if err != nil {
		t.Fatalf("First error: %v", err)
	}
	if r.Name != "alice_tx" {
		t.Errorf("expected alice_tx after commit, got %s", r.Name)
	}
}

// TestPgInteg_TransactionRollback 验证事务回滚：回调返回 error 时，修改被撤销。
func TestPgInteg_TransactionRollback(t *testing.T) {
	db := openPgTestDB(t)
	setupPgUsersTable(t, db)

	err := db.Transaction(context.Background(), func(ctx context.Context) error {
		type updateData struct {
			Name string `db:"name"`
		}
		_, err := db.Builder().Table("users").Where("id", "=", 1).Update(ctx, updateData{Name: "alice_rolled_back"})
		if err != nil {
			return err
		}
		// 主动返回错误触发回滚
		return fmt.Errorf("intentional error")
	})
	if err == nil {
		t.Fatalf("expected error from Transaction, got nil")
	}

	// 回滚后数据应保持不变
	type row struct {
		Name string `db:"name"`
	}
	var r row
	err = db.Builder().Table("users").Select("name").Where("id", "=", 1).First(context.Background(), &r)
	if err != nil {
		t.Fatalf("First error: %v", err)
	}
	if r.Name != "alice" {
		t.Errorf("expected alice after rollback, got %s", r.Name)
	}
}

// TestPgInteg_TransactionNested 验证嵌套事务传播：内层事务复用外层事务，提交后整体生效。
func TestPgInteg_TransactionNested(t *testing.T) {
	db := openPgTestDB(t)
	setupPgUsersTable(t, db)

	err := db.Transaction(context.Background(), func(outerCtx context.Context) error {
		type updateData struct {
			Name string `db:"name"`
		}
		_, err := db.Builder().Table("users").Where("id", "=", 1).Update(outerCtx, updateData{Name: "alice_nested"})
		if err != nil {
			return err
		}
		// 嵌套调用：应复用外层事务
		return db.Transaction(outerCtx, func(innerCtx context.Context) error {
			_, err := db.Builder().Table("users").Where("id", "=", 2).Update(innerCtx, updateData{Name: "bob_nested"})
			return err
		})
	})
	if err != nil {
		t.Fatalf("Transaction error: %v", err)
	}

	// 两次修改都应生效
	type row struct {
		Name string `db:"name"`
	}
	var r1, r2 row
	_ = db.Builder().Table("users").Select("name").Where("id", "=", 1).First(context.Background(), &r1)
	if r1.Name != "alice_nested" {
		t.Errorf("expected alice_nested, got %s", r1.Name)
	}
	_ = db.Builder().Table("users").Select("name").Where("id", "=", 2).First(context.Background(), &r2)
	if r2.Name != "bob_nested" {
		t.Errorf("expected bob_nested, got %s", r2.Name)
	}
}

// TestPgInteg_TransactionPanicRollback 验证事务回调 panic 时自动回滚：
// UPDATE 必须成功且影响 1 行、panic 原样传播、回滚后字段精确恢复。
func TestPgInteg_TransactionPanicRollback(t *testing.T) {
	db := openPgTestDB(t)
	setupPgUsersTable(t, db)
	assertTransactionPanicRollback(t, db)
}

// TestPgInteg_Bug_TransactionCommitError 验证 Commit 失败时返回提交错误本身，
// 而非因再次 Rollback 产生的误导性 ErrTxDone 错误。
func TestPgInteg_Bug_TransactionCommitError(t *testing.T) {
	db := openPgTestDB(t)
	setupPgUsersTable(t, db)

	err := db.Transaction(context.Background(), func(ctx context.Context) error {
		type insertData struct {
			Name  string `db:"name"`
			Email string `db:"email"`
		}
		// 故意违反唯一约束使事务进入 aborted 状态，但忽略该错误
		_, _ = db.Builder().Table("users").Insert(ctx, insertData{Name: "dup", Email: "alice@test.com"})
		// 回调返回 nil，触发 Commit；此时 PG 事务已 aborted，Commit 必然失败
		return nil
	})
	if err == nil {
		t.Fatalf("expected commit failure, got nil")
	}
	// 修复后应返回 commit 错误，而非 "transaction has already been committed or rolled back"
	if strings.Contains(err.Error(), "already been committed or rolled back") {
		t.Errorf("BUG: got misleading ErrTxDone error instead of commit error: %v", err)
	}
	if !strings.Contains(err.Error(), "commit failed") {
		t.Errorf("expected error to mention commit failure, got: %v", err)
	}
}
