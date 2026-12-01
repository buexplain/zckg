// 本文件为 MySQL 方言单元测试——OrderBy/Limit/Offset/Union/锁等排序分页与集合操作。
// 仅验证 Grammar 编译结果，不依赖数据库连接。
package zcdb

import (
	"math"
	"testing"
)

// TestMySQLGrammar_LockSQL 验证 MySQL 方言的锁子句生成：LockForUpdate → FOR UPDATE，SharedLock → LOCK IN SHARE MODE。
func TestMySQLGrammar_LockSQL(t *testing.T) {
	g := &MySQLGrammar{}

	tests := []struct {
		name     string
		builder  *Builder
		expected string
	}{
		{
			name:     "LockForUpdate",
			builder:  newTestBuilder(g, nil).Table("users").Where("id", "=", 1).LockForUpdate(),
			expected: "SELECT * FROM `users` WHERE `id` = ? FOR UPDATE",
		},
		{
			name:     "SharedLock",
			builder:  newTestBuilder(g, nil).Table("users").Where("id", "=", 1).SharedLock(),
			expected: "SELECT * FROM `users` WHERE `id` = ? LOCK IN SHARE MODE",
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

// TestMySQLGrammar_OffsetWithoutLimit 锁死「只有 OFFSET、没有有效 LIMIT」时补最大行数 LIMIT：
// Limit 未调用、Limit(0)、Limit(负数) 三种情形都不输出 LIMIT 子句（见 Limit 约定），
// 而 MySQL 要求 OFFSET 必须与 LIMIT 同时出现，缺补位会得到 Error 1064。
func TestMySQLGrammar_OffsetWithoutLimit(t *testing.T) {
	g := &MySQLGrammar{}
	cases := []struct {
		name    string
		builder *Builder
	}{
		{"limit_unset", newTestBuilder(g, nil).Table("users").Offset(20)},
		{"limit_zero", newTestBuilder(g, nil).Table("users").Limit(0).Offset(20)},
		{"limit_negative", newTestBuilder(g, nil).Table("users").Limit(-5).Offset(20)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sql, _, err := c.builder.ToSelect()
			assertNoError(t, err)
			assertSQL(t, "SELECT * FROM `users` LIMIT 18446744073709551615 OFFSET 20", sql)
		})
	}
}

// TestMySQLGrammar_ForPageExtremes 锁定 DOC-15：ForPage 的 int 极值语义。
// perPage<=0（含 0、负数、math.MinInt）显式清零 limit/offset，不输出 LIMIT/OFFSET；
// page<1（含 0、负数、math.MinInt）修正为第 1 页；(page-1)*perPage 溢出时 offset
// 饱和为 math.MaxInt 而不是回绕成负数（回绕会让 MySQL 输出巨大无符号 LIMIT、
// PostgreSQL 只剩 OFFSET、SQLite 输出 LIMIT -1，分页语义被破坏）。
func TestMySQLGrammar_ForPageExtremes(t *testing.T) {
	g := &MySQLGrammar{}
	cases := []struct {
		name     string
		page     int
		perPage  int
		expected string
	}{
		{"normal", 2, 20, "SELECT * FROM `users` LIMIT 20 OFFSET 20"},
		{"first_page", 1, 3, "SELECT * FROM `users` LIMIT 3"},
		{"page_zero", 0, 5, "SELECT * FROM `users` LIMIT 5"},
		{"page_negative", -7, 5, "SELECT * FROM `users` LIMIT 5"},
		{"page_min_int", math.MinInt, 5, "SELECT * FROM `users` LIMIT 5"},
		{"per_page_zero", 3, 0, "SELECT * FROM `users`"},
		{"per_page_negative", math.MaxInt, -2, "SELECT * FROM `users`"},
		{"per_page_min_int", 2, math.MinInt, "SELECT * FROM `users`"},
		{"offset_overflow", math.MaxInt, 2, "SELECT * FROM `users` LIMIT 2 OFFSET 9223372036854775807"},
		{"offset_max_int_boundary", math.MaxInt, 1, "SELECT * FROM `users` LIMIT 1 OFFSET 9223372036854775806"},
		{"per_page_max_int", 2, math.MaxInt, "SELECT * FROM `users` LIMIT 9223372036854775807 OFFSET 9223372036854775807"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sql, _, err := newTestBuilder(g, nil).Table("users").ForPage(c.page, c.perPage).ToSelect()
			assertNoError(t, err)
			assertSQL(t, c.expected, sql)
		})
	}
}
