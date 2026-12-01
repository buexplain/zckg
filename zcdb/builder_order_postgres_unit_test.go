// 本文件为 PostgreSQL 方言单元测试——OrderBy/Limit/Offset/Union/锁等排序分页与集合操作。
// 仅验证 Grammar 编译结果，不依赖数据库连接。
package zcdb

import (
	"errors"
	"math"
	"testing"
)

// TestBug_PgUnionLock 验证 PostgreSQL UNION + LOCK 返回错误（PostgreSQL 不支持此组合）。
func TestBug_PgUnionLock(t *testing.T) {
	g := NewPostgresGrammar()
	union := newTestBuilder(g, nil).Table("users").Where("age", ">", 25)
	b := newTestBuilder(g, nil).Table("users").Where("status", "=", "active").Union(union).LockForUpdate()

	_, _, err := b.ToSelect()
	if !errors.Is(err, ErrPgUnionLockNotSupported) {
		t.Errorf("expected ErrPgUnionLockNotSupported, got %v", err)
	}
}

// TestBug_PgUnionSharedLock 验证 PostgreSQL UNION + SharedLock 返回错误。
func TestBug_PgUnionSharedLock(t *testing.T) {
	g := NewPostgresGrammar()
	union := newTestBuilder(g, nil).Table("users").Where("age", ">", 25)
	b := newTestBuilder(g, nil).Table("users").Where("status", "=", "active").Union(union).SharedLock()

	_, _, err := b.ToSelect()
	if !errors.Is(err, ErrPgUnionLockNotSupported) {
		t.Errorf("expected ErrPgUnionLockNotSupported, got %v", err)
	}
}

// TestPostgresGrammar_LockSQL 验证 PostgreSQL 方言的锁子句生成：LockForUpdate → FOR UPDATE，SharedLock → FOR SHARE（自动转换）。
func TestPostgresGrammar_LockSQL(t *testing.T) {
	g := &PostgresGrammar{}

	tests := []struct {
		name     string
		builder  *Builder
		expected string
	}{
		{
			name:     "LockForUpdate",
			builder:  newTestBuilder(g, nil).Table("users").Where("id", "=", 1).LockForUpdate(),
			expected: "SELECT * FROM \"users\" WHERE \"id\" = $1 FOR UPDATE",
		},
		{
			name:     "SharedLock",
			builder:  newTestBuilder(g, nil).Table("users").Where("id", "=", 1).SharedLock(),
			expected: "SELECT * FROM \"users\" WHERE \"id\" = $1 FOR SHARE",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sql, args, err := tt.builder.ToSelect()
			assertNoError(t, err)
			assertSQL(t, tt.expected, sql)
			assertArgs(t, []any{1}, args)
		})
	}
}

// TestPostgresGrammar_ForPageExtremes 锁定 DOC-15：ForPage 的 int 极值语义。
// perPage<=0（含 0、负数、math.MinInt）显式清零 limit/offset，不输出 LIMIT/OFFSET；
// page<1（含 0、负数、math.MinInt）修正为第 1 页；(page-1)*perPage 溢出时 offset
// 饱和为 math.MaxInt 而不是回绕成负数（回绕会让 MySQL 输出巨大无符号 LIMIT、
// PostgreSQL 只剩 OFFSET、SQLite 输出 LIMIT -1，分页语义被破坏）。
func TestPostgresGrammar_ForPageExtremes(t *testing.T) {
	g := &PostgresGrammar{}
	cases := []struct {
		name     string
		page     int
		perPage  int
		expected string
	}{
		{"normal", 2, 20, "SELECT * FROM \"users\" LIMIT 20 OFFSET 20"},
		{"first_page", 1, 3, "SELECT * FROM \"users\" LIMIT 3"},
		{"page_zero", 0, 5, "SELECT * FROM \"users\" LIMIT 5"},
		{"page_negative", -7, 5, "SELECT * FROM \"users\" LIMIT 5"},
		{"page_min_int", math.MinInt, 5, "SELECT * FROM \"users\" LIMIT 5"},
		{"per_page_zero", 3, 0, "SELECT * FROM \"users\""},
		{"per_page_negative", math.MaxInt, -2, "SELECT * FROM \"users\""},
		{"per_page_min_int", 2, math.MinInt, "SELECT * FROM \"users\""},
		{"offset_overflow", math.MaxInt, 2, "SELECT * FROM \"users\" LIMIT 2 OFFSET 9223372036854775807"},
		{"offset_max_int_boundary", math.MaxInt, 1, "SELECT * FROM \"users\" LIMIT 1 OFFSET 9223372036854775806"},
		{"per_page_max_int", 2, math.MaxInt, "SELECT * FROM \"users\" LIMIT 9223372036854775807 OFFSET 9223372036854775807"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sql, _, err := newTestBuilder(g, nil).Table("users").ForPage(c.page, c.perPage).ToSelect()
			assertNoError(t, err)
			assertSQL(t, c.expected, sql)
		})
	}
}

// TestPostgresGrammar_LockClearedByAggregateEntries 锁定 DOC-18 的对照：UNION+锁哨兵只在 ToSelect，
// ToCount/ToExists/ToAggregate 编译前清除锁子句，因此不报 ErrPgUnionLockNotSupported；
// 且清除是临时的（saveTransientState 恢复），聚合编译后 ToSelect 仍报哨兵。
func TestPostgresGrammar_LockClearedByAggregateEntries(t *testing.T) {
	g := &PostgresGrammar{}
	newLocked := func() *Builder {
		other := newTestBuilder(g, nil).Table("admins").Select("id")
		return newTestBuilder(g, nil).Table("users").Select("id").Union(other).LockForUpdate()
	}

	if _, _, err := newLocked().ToSelect(); !errors.Is(err, ErrPgUnionLockNotSupported) {
		t.Fatalf("ToSelect expected ErrPgUnionLockNotSupported, got %v", err)
	}

	b := newLocked()
	entries := []struct {
		name string
		call func(*Builder) error
	}{
		{"ToCount", func(b *Builder) error { _, _, err := b.ToCount(); return err }},
		{"ToExists", func(b *Builder) error { _, _, err := b.ToExists(); return err }},
		{"ToAggregate", func(b *Builder) error { _, _, err := b.ToAggregate("MAX", "id"); return err }},
	}
	for _, e := range entries {
		t.Run(e.name, func(t *testing.T) {
			if err := e.call(b); err != nil {
				t.Fatalf("%s 清锁后应编译成功，实际 %v", e.name, err)
			}
		})
	}
	if _, _, err := b.ToSelect(); !errors.Is(err, ErrPgUnionLockNotSupported) {
		t.Fatalf("聚合编译后锁子句应已恢复，ToSelect got %v", err)
	}
}
