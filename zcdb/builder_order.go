package zcdb

import "math"

// 本文件包含 Builder 的排序、分页、UNION、锁构造方法：
// OrderBy 系列、Limit/Offset/ForPage、Union/UnionAll、LockForUpdate/SharedLock。

// ==================== ORDER BY ====================

// OrderBy 添加一个 ORDER BY 子句，多次调用按顺序累积多个排序列。
// 可选参数 direction 大小写不敏感，仅 "DESC"（忽略大小写）为降序，其余任何值（含空串）均归一为 ASC；
// 省略时默认升序 ASC。
//
//	sql, _, _ := db.Builder().Table("users").OrderBy("age", "DESC").OrderBy("name").ToSelect()
//	// SQL: SELECT * FROM `users` ORDER BY `age` DESC, `name` ASC
func (b *Builder) OrderBy(column string, direction ...string) *Builder {
	dir := "ASC"
	if len(direction) > 0 && toUpperASCII(direction[0]) == "DESC" {
		dir = "DESC"
	}
	b.orders = append(b.orders, OrderClause{Column: column, Direction: dir})
	return b
}

// OrderByRaw 添加一个原始 SQL ORDER BY 子句，不做标识符包裹、不支持绑定（需自行内联值）。
// 注意：内容原样拼接进 SQL，存在注入风险时请勿拼入用户输入（防注入责任归调用方）。
//
//	sql, _, _ := db.Builder().Table("users").OrderByRaw("FIELD(status, 'active', 'frozen')").ToSelect()
//	// SQL: SELECT * FROM `users` ORDER BY FIELD(status, 'active', 'frozen')
func (b *Builder) OrderByRaw(sql string) *Builder {
	b.orders = append(b.orders, OrderClause{Raw: sql})
	return b
}

// InRandomOrder 按随机顺序排序，随机函数由方言决定：
// MySQL 为 RAND()，PostgreSQL/SQLite 为 RANDOM()。
//
//	sql, _, _ := db.Builder().Table("users").InRandomOrder().ToSelect()
//	// MySQL SQL: SELECT * FROM `users` ORDER BY RAND()
//	// PG/SQLite SQL: SELECT * FROM "users" ORDER BY RANDOM()
func (b *Builder) InRandomOrder() *Builder {
	b.orders = append(b.orders, OrderClause{Raw: b.grammar.CompileRandom()})
	return b
}

// ==================== LIMIT / OFFSET ====================

// Limit 设置查询结果数量限制（编译为 LIMIT n，n<=0 时不输出 LIMIT）。
//
//	sql, _, _ := db.Builder().Table("users").Limit(10).ToSelect()
//	// SQL: SELECT * FROM `users` LIMIT 10
func (b *Builder) Limit(n int) *Builder {
	b.limit = n
	return b
}

// Offset 设置查询结果偏移量。n<=0 时不输出；n>0 且 Limit 未设置或 <=0（两者都不输出 LIMIT）时，
// MySQL 自动补 LIMIT 18446744073709551615、SQLite 自动补 LIMIT -1（两方言要求 OFFSET
// 与 LIMIT 同时出现），PostgreSQL 直接输出 OFFSET。
//
//	sql, _, _ := db.Builder().Table("users").Limit(10).Offset(20).ToSelect()
//	// SQL: SELECT * FROM `users` LIMIT 10 OFFSET 20
func (b *Builder) Offset(n int) *Builder {
	b.offset = n
	return b
}

// ForPage 设置分页（page 从 1 开始，page<1 时修正为 1），
// 等价 Limit(perPage).Offset((page-1)*perPage)；
// perPage<=0 时 limit/offset 均显式清零，编译时不输出 LIMIT 与 OFFSET（等同不分页）。
// (page-1)*perPage 超出 int 范围时 offset 饱和为 math.MaxInt（不回绕成负数），
// 该页必然越过数据末尾，查询返回空结果。
//
//	sql, _, _ := db.Builder().Table("users").ForPage(2, 20).ToSelect()
//	// SQL: SELECT * FROM `users` LIMIT 20 OFFSET 20
func (b *Builder) ForPage(page, perPage int) *Builder {
	if perPage <= 0 {
		b.limit, b.offset = 0, 0
		return b
	}
	if page < 1 {
		page = 1
	}
	b.limit = perPage
	if page-1 > math.MaxInt/perPage {
		b.offset = math.MaxInt
	} else {
		b.offset = (page - 1) * perPage
	}
	return b
}

// ==================== UNION ====================

// Union 添加一个 UNION 查询（去重合并），可链式多次调用追加。
// 编译时各查询加括号包裹（SQLite 方言不加括号），绑定按主查询 → 各 UNION 查询顺序合并。
//
//	admins := db.Builder().Table("admins").Select("name")
//	sql, _, _ := db.Builder().Table("users").Select("name").Union(admins).ToSelect()
//	// SQL: (SELECT `name` FROM `users`) UNION (SELECT `name` FROM `admins`)
func (b *Builder) Union(query *Builder) *Builder {
	b.unions = append(b.unions, UnionClause{Query: query, All: false})
	return b
}

// UnionAll 添加一个 UNION ALL 查询（不去重合并）。规则同 Union。
//
//	sql, _, _ := db.Builder().Table("users").Select("name").UnionAll(admins).ToSelect()
//	// SQL: (SELECT `name` FROM `users`) UNION ALL (SELECT `name` FROM `admins`)
func (b *Builder) UnionAll(query *Builder) *Builder {
	b.unions = append(b.unions, UnionClause{Query: query, All: true})
	return b
}

// ==================== LOCK ====================

// LockForUpdate 设置排他锁 (FOR UPDATE)，需在事务中使用。
// 执行时带锁查询会强制走写（主库）连接，避免读写分离下锁不生效。
//
//	sql, args, _ := db.Builder().Table("users").Where("id", "=", 1).LockForUpdate().ToSelect()
//	// SQL:  SELECT * FROM `users` WHERE `id` = ? FOR UPDATE
//	// args: [1]
func (b *Builder) LockForUpdate() *Builder {
	b.lockClause = "FOR UPDATE"
	return b
}

// SharedLock 设置共享锁，需在事务中使用，不同方言编译结果不同：
//   - MySQL:      LOCK IN SHARE MODE
//   - PostgreSQL: FOR SHARE（自动转换）
//   - SQLite:     不支持，编译时返回错误 zcdb: SQLite does not support LOCK clauses
//
// 执行时带锁查询会强制走写（主库）连接。
//
//	sql, args, _ := db.Builder().Table("users").Where("id", "=", 1).SharedLock().ToSelect()
//	// MySQL SQL: SELECT * FROM `users` WHERE `id` = ? LOCK IN SHARE MODE
//	// PG SQL:    SELECT * FROM "users" WHERE "id" = $1 FOR SHARE
//	// args: [1]
func (b *Builder) SharedLock() *Builder {
	b.lockClause = "LOCK IN SHARE MODE"
	return b
}
