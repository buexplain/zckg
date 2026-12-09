// 本文件为 builder_bindings.go 的绑定收集单元测试。
// 覆盖 collectSelectBindings 的子查询顺序与 JOIN Raw 绑定，
// 仅验证编译期绑定收集逻辑，不依赖数据库连接。
package zcdb

import (
	"testing"
)

// TestBug_CollectSelectBindings_SubqueryOrder 验证 SELECT 子查询与 FROM 子查询的绑定参数顺序。
// SQL 编译顺序：SELECT 子查询先出现，FROM 子查询后出现。
// 绑定收集顺序应与之匹配。
func TestBug_CollectSelectBindings_SubqueryOrder(t *testing.T) {
	g := NewMySQLGrammar()

	// SELECT 子查询（绑定 "active"）
	selectSub := newTestBuilder(g, nil).Table("orders").Select("amount").Where("status", "=", "active")
	// FROM 子查询（绑定 25）
	tableSub := newTestBuilder(g, nil).Table("users").Where("age", ">", 25)

	b := newTestBuilder(g, nil).
		SelectSub(selectSub, "sub_amount").
		TableSub(tableSub, "u")

	sql, args, err := b.ToSelect()
	assertNoError(t, err)

	// SQL 中 SELECT 子查询的 ? 在前，FROM 子查询的 ? 在后
	expected := "SELECT (SELECT `amount` FROM `orders` WHERE `status` = ?) AS `sub_amount` FROM (SELECT * FROM `users` WHERE `age` > ?) AS `u`"
	assertSQL(t, expected, sql)
	// 绑定顺序应为 ["active", 25]（与 SQL 中 ? 出现顺序一致）
	assertArgs(t, []any{"active", 25}, args)
}

// TestBuilder_CollectJoinBindings_Raw 验证 collectSelectBindings 包含 JOIN Raw 绑定。
func TestBuilder_CollectJoinBindings_Raw(t *testing.T) {
	g := NewMySQLGrammar()
	sql, args, err := newTestBuilder(g, nil).
		Table("users").
		JoinOn("orders", func(jb *JoinBuilder) {
			jb.Raw("orders.amount > ?", 100)
		}).
		ToSelect()
	assertNoError(t, err)
	assertSQL(t, "SELECT * FROM `users` INNER JOIN `orders` ON orders.amount > ?", sql)
	assertArgs(t, []any{100}, args)
}
