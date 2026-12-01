package zcdb

// 本文件包含 Builder 的写入执行方法（终端方法）：
// Insert/Upsert/Update/Increment/Decrement/Delete/DeleteJoin/Truncate 系列，
// 以及无 WHERE 条件的破坏性操作保护（hasEffectiveWhere/hasEffectiveJoin）。
// SELECT 查询执行方法见 builder_query.go。

import (
	"context"
	"fmt"
	"reflect"
	"strings"
)

// Insert 插入数据，返回受影响行数。
// data 支持以下类型：
//
//   - 单个结构体：struct{}
//
//   - 结构体指针：*struct{}
//
//   - 结构体切片：[]struct{}
//
//   - 结构体指针切片：[]*struct{}
//
// 字段映射与值处理规则见 ToInsert（db 标签/nil 跳过/指针解引用）。
//
//	affected, err := db.Builder().Table("users").Insert(ctx, &user)
//	// SQL: INSERT INTO `users` (`name`, `age`) VALUES (?, ?)
func (b *Builder) Insert(ctx context.Context, data any) (int64, error) {
	sqlStr, args, err := b.ToInsert(data)
	if err != nil {
		return 0, err
	}

	result, err := b.dao.Exec(ctx, sqlStr, args...)
	if err != nil {
		return 0, err
	}

	return result.RowsAffected()
}

// InsertGetId 插入数据并返回自增 ID。
// data 必须是单个结构体（struct{}）或结构体指针（*struct{}），不支持切片。
// 不支持 PostgreSQL 方言：lib/pq 不支持 LastInsertId（PG 需 RETURNING 子句），
// 为避免「插入成功但返回错误」的半成功状态，PG 下在执行前直接返回错误。
//
//	id, err := db.Builder().Table("users").InsertGetId(ctx, &user)
//	// SQL: INSERT INTO `users` (`name`, `age`) VALUES (?, ?)
func (b *Builder) InsertGetId(ctx context.Context, data any) (int64, error) {
	// 仅支持单个结构体/结构体指针：非空切片会插入多行，LastInsertId 语义不明确，直接拒绝；
	// 空切片仍交给 ToInsert 统一返回 ErrEmptyData。
	if v := reflect.ValueOf(data); v.IsValid() && v.Kind() == reflect.Slice && v.Len() > 0 {
		return 0, ErrInvalidStruct
	}
	// 先做数据校验与编译（参数错误优先于方言限制返回）
	sqlStr, args, err := b.ToInsert(data)
	if err != nil {
		return 0, err
	}

	// lib/pq 不支持 LastInsertId：在执行前返回错误，避免「插入成功但返回错误」的半成功状态
	if _, ok := b.grammar.(*PostgresGrammar); ok {
		return 0, fmt.Errorf("%w (lib/pq does not support LastInsertId); use Insert or raw SQL with RETURNING instead", ErrInsertGetIdUnsupported)
	}

	result, err := b.dao.Exec(ctx, sqlStr, args...)
	if err != nil {
		return 0, err
	}

	return result.LastInsertId()
}

// InsertUsing 将 SELECT 子查询的结果插入目标表，返回受影响行数。
// columns 为目标表的列名列表，callback 用于构建 SELECT 子查询。
//
//	affected, err := db.Builder().Table("users_archive").
//	    InsertUsing(ctx, []string{"name", "age"}, func(sub *Builder) {
//	        sub.Table("users").Select("name", "age").Where("status", "=", "active")
//	    })
//	// SQL: INSERT INTO `users_archive` (`name`, `age`) SELECT `name`, `age` FROM `users` WHERE `status` = ?
func (b *Builder) InsertUsing(ctx context.Context, columns []string, callback func(*Builder)) (int64, error) {
	sqlStr, args, err := b.ToInsertUsing(columns, callback)
	if err != nil {
		return 0, err
	}

	result, err := b.dao.Exec(ctx, sqlStr, args...)
	if err != nil {
		return 0, err
	}

	return result.RowsAffected()
}

// InsertOrIgnoreUsing 将 SELECT 子查询的结果插入目标表（冲突时静默跳过），返回受影响行数。
// 参数与语义同 InsertUsing，仅冲突处理不同（方言差异见 ToInsertOrIgnoreUsing）。
//
//	affected, err := db.Builder().Table("users_archive").
//	    InsertOrIgnoreUsing(ctx, []string{"name", "age"}, func(sub *Builder) {
//	        sub.Table("users").Select("name", "age")
//	    })
//	// MySQL SQL: INSERT IGNORE INTO `users_archive` (`name`, `age`) SELECT `name`, `age` FROM `users`
func (b *Builder) InsertOrIgnoreUsing(ctx context.Context, columns []string, callback func(*Builder)) (int64, error) {
	sqlStr, args, err := b.ToInsertOrIgnoreUsing(columns, callback)
	if err != nil {
		return 0, err
	}

	result, err := b.dao.Exec(ctx, sqlStr, args...)
	if err != nil {
		return 0, err
	}

	return result.RowsAffected()
}

// InsertOrIgnore 插入数据（忽略冲突），返回受影响行数。
// data 支持类型同 Insert：struct{}、*struct{}、[]struct{}、[]*struct{}。
// 方言差异见 ToInsertOrIgnore（MySQL INSERT IGNORE/PG ON CONFLICT DO NOTHING/SQLite INSERT OR IGNORE）。
//
//	affected, err := db.Builder().Table("users").InsertOrIgnore(ctx, &user)
//	// MySQL SQL: INSERT IGNORE INTO `users` (`name`, `age`) VALUES (?, ?)
func (b *Builder) InsertOrIgnore(ctx context.Context, data any) (int64, error) {
	sqlStr, args, err := b.ToInsertOrIgnore(data)
	if err != nil {
		return 0, err
	}

	result, err := b.dao.Exec(ctx, sqlStr, args...)
	if err != nil {
		return 0, err
	}

	return result.RowsAffected()
}

// Upsert 插入或更新数据。
// data 支持类型同 Insert：struct{}、*struct{}、[]struct{}、[]*struct{}。
// uniqueBy 为唯一索引列名，updateColumns 为冲突时要更新的列名（为空时更新全部插入列，排除 uniqueBy 列）。
// 方言差异见 ToUpsert；PostgreSQL/SQLite 下 uniqueBy 为空报错。
//
//	affected, err := db.Builder().Table("users").Upsert(ctx, &user, []string{"email"}, []string{"name", "age"})
//	// MySQL SQL: INSERT INTO `users` (`name`, `age`, `email`) VALUES (?, ?, ?)
//	//            ON DUPLICATE KEY UPDATE `name` = VALUES(`name`), `age` = VALUES(`age`)
func (b *Builder) Upsert(ctx context.Context, data any, uniqueBy []string, updateColumns []string) (int64, error) {
	sqlStr, args, err := b.ToUpsert(data, uniqueBy, updateColumns)
	if err != nil {
		return 0, err
	}

	result, err := b.dao.Exec(ctx, sqlStr, args...)
	if err != nil {
		return 0, err
	}

	return result.RowsAffected()
}

// Update 更新数据，返回受影响行数。
// data 必须是单个结构体（struct{}）或结构体指针（*struct{}），不支持切片。
// 无 WHERE 条件时默认拒绝执行（防误操作全表更新），
// 确需全表更新请显式调用 Force()。
//
//	affected, err := db.Builder().Table("users").Where("id", "=", 1).Update(ctx, &user)
//	// SQL: UPDATE `users` SET `name` = ?, `age` = ? WHERE `id` = ?
func (b *Builder) Update(ctx context.Context, data any) (int64, error) {
	if err := b.validateWriteBuilder(); err != nil {
		return 0, err
	}
	// 破坏性操作保护：无有效 WHERE/JOIN 限定条件时拒绝执行，需显式 Force()
	if !b.force && !b.hasEffectiveWhere() && !b.hasEffectiveJoin() {
		return 0, ErrUpdateWithoutWhere
	}

	sqlStr, args, err := b.ToUpdate(data)
	if err != nil {
		return 0, err
	}

	result, err := b.dao.Exec(ctx, sqlStr, args...)
	if err != nil {
		return 0, err
	}

	return result.RowsAffected()
}

// Increment 原子自增指定列，返回受影响行数。
// extra 可交替传入更多列与增量（IncrementEach 语义）：
//
//	Increment(ctx, "wallet", 100, "level", 1)
//	// SQL: UPDATE `users` SET `wallet` = `wallet` + ?, `level` = `level` + ? WHERE ...
//
// 无 WHERE 条件时默认拒绝执行（同 Update），确需全表自增请显式 Force()。
func (b *Builder) Increment(ctx context.Context, column string, amount any, extra ...any) (int64, error) {
	columns, amounts, err := parseIncDecArgs(column, amount, extra)
	if err != nil {
		return 0, err
	}
	if err := b.validateWriteBuilder(); err != nil {
		return 0, err
	}
	// 破坏性操作保护：复用 Update 的无 WHERE 拒绝机制
	if !b.force && !b.hasEffectiveWhere() && !b.hasEffectiveJoin() {
		return 0, ErrUpdateWithoutWhere
	}

	sqlStr, args, err := b.ToIncrement(columns, amounts)
	if err != nil {
		return 0, err
	}

	result, err := b.dao.Exec(ctx, sqlStr, args...)
	if err != nil {
		return 0, err
	}

	return result.RowsAffected()
}

// Decrement 原子自减指定列，返回受影响行数。参数规则与保护机制同 Increment。
//
//	affected, err := db.Builder().Table("users").Where("id", "=", 1).Decrement(ctx, "wallet", 50)
//	// SQL: UPDATE `users` SET `wallet` = `wallet` - ? WHERE `id` = ?
func (b *Builder) Decrement(ctx context.Context, column string, amount any, extra ...any) (int64, error) {
	columns, amounts, err := parseIncDecArgs(column, amount, extra)
	if err != nil {
		return 0, err
	}
	if err := b.validateWriteBuilder(); err != nil {
		return 0, err
	}
	// 破坏性操作保护：复用 Update 的无 WHERE 拒绝机制
	if !b.force && !b.hasEffectiveWhere() && !b.hasEffectiveJoin() {
		return 0, ErrUpdateWithoutWhere
	}

	sqlStr, args, err := b.ToDecrement(columns, amounts)
	if err != nil {
		return 0, err
	}

	result, err := b.dao.Exec(ctx, sqlStr, args...)
	if err != nil {
		return 0, err
	}

	return result.RowsAffected()
}

// parseIncDecArgs 解析 Increment/Decrement 参数：
// 首个 (column, amount) 加上 extra 交替传入的 (column, amount) 对，
// extra 长度为奇数（不成对）或 extra 中列名位置元素非 string 类型时返回 ErrIncrementColumns。
func parseIncDecArgs(column string, amount any, extra []any) ([]string, []any, error) {
	if len(extra)%2 != 0 {
		return nil, nil, ErrIncrementColumns
	}
	columns := make([]string, 0, 1+len(extra)/2)
	amounts := make([]any, 0, 1+len(extra)/2)
	columns = append(columns, column)
	amounts = append(amounts, amount)
	for i := 0; i < len(extra); i += 2 {
		col, ok := extra[i].(string)
		if !ok {
			return nil, nil, ErrIncrementColumns
		}
		columns = append(columns, col)
		amounts = append(amounts, extra[i+1])
	}
	return columns, amounts, nil
}

// Delete 删除数据，返回受影响行数。
// 无有效 WHERE 条件时默认拒绝执行（防误操作全表删除），确需全表删除请显式调用 Force()。
// 普通 Delete 不编译 JOIN，存在 JOIN 时返回 ErrDeleteWithJoin（Force 也不放行），按关联删除请用 DeleteJoin。
//
//	affected, err := db.Builder().Table("users").Where("id", "=", 1).Delete(ctx)
//	// SQL: DELETE FROM `users` WHERE `id` = ?
func (b *Builder) Delete(ctx context.Context) (int64, error) {
	if err := b.validateWriteBuilder(); err != nil {
		return 0, err
	}
	if len(b.joins) > 0 {
		return 0, ErrDeleteWithJoin
	}
	// 破坏性操作保护：无有效 WHERE 限定条件时拒绝执行，需显式 Force()
	if !b.force && !b.hasEffectiveWhere() {
		return 0, ErrDeleteWithoutWhere
	}

	sqlStr, args, err := b.ToDelete()
	if err != nil {
		return 0, err
	}

	result, err := b.dao.Exec(ctx, sqlStr, args...)
	if err != nil {
		return 0, err
	}

	return result.RowsAffected()
}

// DeleteJoin 按关联条件删除主表行，返回受影响行数。
// 通过 JoinOn/Join 等链式调用指定关联，可配合 Where 追加过滤条件：
//
//	affected, err := db.Builder().Table("users").
//	    JoinOn("orders", func(j *zcdb.JoinBuilder) { j.On("orders.user_id", "=", "users.id") }).
//	    Where("orders.status", "=", "cancelled").
//	    DeleteJoin(ctx)
//	// MySQL SQL:  DELETE `users` FROM `users` INNER JOIN `orders` ON ... WHERE `orders`.`status` = ?
//	// PG SQL:     DELETE FROM "users" USING "orders" WHERE ...
//	// SQLite SQL: DELETE FROM "users" WHERE "id" IN (SELECT ...)
//
// 无有效 WHERE 或可限定主表行的 JOIN 时默认拒绝执行（同 Delete）；LEFT JOIN 子树不计入。
func (b *Builder) DeleteJoin(ctx context.Context) (int64, error) {
	if err := b.validateWriteBuilder(); err != nil {
		return 0, err
	}
	// 无 JOIN 是 DeleteJoin 自身的参数错误，优先于无 WHERE 保护返回
	if len(b.joins) == 0 {
		return 0, ErrDeleteJoinNoJoin
	}
	// 破坏性操作保护：DeleteJoin 真实编译 JOIN，非 LEFT JOIN 子树的有效 ON 计为有效限定
	if !b.force && !b.hasEffectiveWhere() && !b.hasEffectiveJoin() {
		return 0, ErrDeleteWithoutWhere
	}

	sqlStr, args, err := b.ToDeleteJoin()
	if err != nil {
		return 0, err
	}

	result, err := b.dao.Exec(ctx, sqlStr, args...)
	if err != nil {
		return 0, err
	}

	return result.RowsAffected()
}

// validateWriteBuilder 在破坏性操作保护前返回 Builder 图中的既有错误，避免被安全守卫掩盖。
func (b *Builder) validateWriteBuilder() error {
	if b.err != nil {
		return b.err
	}
	return b.validateAcyclic()
}

// hasEffectiveWhere 判断 WHERE 是否实际收窄了操作范围：
// 按 SQL 优先级（AND 先于 OR）把条件静态归约为恒真/恒假/未知，仅「未知」与「恒假」计为有效限定。
// 空嵌套组与空字符串 WhereRaw 不计入；纯空白 WhereRaw 在保护判定中同样不计入，
// 但它在 WHERE 编译阶段仍会输出空白条件（SQL 非法），不要依赖保护判定「跳过」它；空 WhereNotIn（编译为 1 = 1）与
// 子查询无有效条件的 EXISTS/NOT EXISTS 不按行收窄，计为恒真；空 WhereIn（0 = 1）计为恒假。
// EXISTS 内层恒假时子查询必然零行，整体计为恒假；NOT EXISTS 只有内层未知才计为未知，
// 其余（含内层恒假）都计为恒真——子查询表为空时 NOT EXISTS 对每行成立，仍可能全表命中。
// 因此普通条件与空 WhereNotIn 形成的 OR 恒真组合同样被拒绝。
func (b *Builder) hasEffectiveWhere() bool {
	t := evalWhereTruth(b.wheres)
	return t == truthUnknown || t == truthFalse
}

type whereTruth int

const (
	truthAbsent  whereTruth = iota // 编译后不产生任何条件
	truthTrue                      // 静态恒真，不收窄范围
	truthFalse                     // 静态恒假
	truthUnknown                   // 依赖行数据，视为有效限定
)

// evalWhereTruth 按编译输出的平铺形式 w1 AND w2 OR w3 归约：先求各 AND 链，再对链取 OR。
func evalWhereTruth(wheres []WhereClause) whereTruth {
	result, chain := truthAbsent, truthAbsent
	for _, w := range wheres {
		t := evalWhereClauseTruth(w)
		if t == truthAbsent {
			continue
		}
		if chain != truthAbsent && w.Boolean == "OR" {
			result = orTruth(result, chain)
			chain = truthAbsent
		}
		chain = andTruth(chain, t)
	}
	return orTruth(result, chain)
}

func evalWhereClauseTruth(w WhereClause) whereTruth {
	switch w.Type {
	case WhereTypeNested:
		if w.Nested == nil {
			return truthAbsent
		}
		t := evalWhereTruth(w.Nested.wheres)
		if w.Not {
			switch t {
			case truthTrue:
				return truthFalse
			case truthFalse:
				return truthTrue
			}
		}
		return t
	case WhereTypeExists:
		if w.Nested == nil {
			return truthAbsent
		}
		switch evalWhereTruth(w.Nested.wheres) {
		case truthFalse:
			// 内层恒假（如空 WhereIn 编译为 0 = 1）→ 子查询必然零行 → EXISTS 恒假，
			// 外层零行命中，写保护应放行而不是误判为恒真后拒绝
			return truthFalse
		case truthUnknown:
			return truthUnknown
		default:
			// absent/true：子查询是否有行取决于表数据，不按行收窄
			return truthTrue
		}
	case WhereTypeNotExists:
		if w.Nested == nil {
			return truthAbsent
		}
		if evalWhereTruth(w.Nested.wheres) == truthUnknown {
			return truthUnknown
		}
		// 内层 absent/true/false 都不保证子查询有行：表为空时 NOT EXISTS 对每行都成立，
		// 仍可能全表命中，故一律计为恒真。不能对 true/absent 取反成恒假——那会放行全表写。
		return truthTrue
	case WhereTypeRaw:
		if strings.TrimSpace(w.SQL) == "" {
			return truthAbsent
		}
	case WhereTypeIn:
		if len(w.Values) == 0 {
			return truthFalse
		}
	case WhereTypeNotIn:
		if len(w.Values) == 0 {
			return truthTrue
		}
	}
	return truthUnknown
}

func andTruth(a, b whereTruth) whereTruth {
	switch {
	case a == truthAbsent:
		return b
	case b == truthAbsent:
		return a
	case a == truthFalse || b == truthFalse:
		return truthFalse
	case a == truthUnknown || b == truthUnknown:
		return truthUnknown
	}
	return truthTrue
}

func orTruth(a, b whereTruth) whereTruth {
	switch {
	case a == truthAbsent:
		return b
	case b == truthAbsent:
		return a
	case a == truthTrue || b == truthTrue:
		return truthTrue
	case a == truthUnknown || b == truthUnknown:
		return truthUnknown
	}
	return truthFalse
}

// hasEffectiveJoin 判断是否存在编译后能产生实际限定条件的 JOIN（含任意深度的嵌套 join 组）。
// Update 系列与 DeleteJoin 会真实编译 JOIN，非 LEFT JOIN 的有效 ON 条件视为有效限定；
// LEFT JOIN 会保留主表无匹配行，其自身 ON 与嵌套 JOIN 条件都不能保证排除这些行，整个子树不计入。
// 无条件 JOIN 产生笛卡尔积，不视为限定。空 Raw（含纯空白）编译时不产生任何条件，不能计入；
// 空列表 NOT IN 编译为 1 = 1，同样不收窄范围。普通 Delete 不编译 JOIN，不使用本判定。
func (b *Builder) hasEffectiveJoin() bool {
	return hasEffectiveJoinClauses(b.joins)
}

// hasEffectiveJoinClauses 递归检查 join 列表；LEFT JOIN 子树整体跳过，其它 JOIN 的有效 ON 条件计入。
func hasEffectiveJoinClauses(joins []JoinClause) bool {
	for _, j := range joins {
		if j.Type == JoinTypeLeft {
			continue
		}
		if hasEffectiveJoinConditions(j.Conditions) || hasEffectiveJoinClauses(j.Joins) {
			return true
		}
	}
	return false
}

// hasEffectiveJoinConditions 判断 ON 条件列表是否至少有一条编译后能收窄范围。
// 判定与 collectJoinConditionBindings/各 Grammar 的 compileJoinConditions 对齐：
// 空 Raw 不产生 SQL；空 NOT IN 产生 1 = 1（恒真）；嵌套组递归判断。
func hasEffectiveJoinConditions(conditions []JoinCondition) bool {
	for _, c := range conditions {
		switch c.Type {
		case "raw":
			if strings.TrimSpace(c.SQL) != "" {
				return true
			}
		case "in":
			// 空列表 IN 编译为 0 = 1（恒假，仍能限定）；空列表 NOT IN 为 1 = 1（恒真，不限定了）
			if len(c.Values) == 0 && c.Not {
				continue
			}
			return true
		case "nested":
			if c.Nested != nil &&
				(hasEffectiveJoinConditions(c.Nested.Conditions) || hasEffectiveJoinClauses(c.Nested.Joins)) {
				return true
			}
		case "inSub", "exists", "subValue":
			if c.Sub != nil {
				return true
			}
		case "column", "value", "null":
			return true
		}
	}
	return false
}

// Truncate 清空表。
// MySQL/PostgreSQL 编译为 TRUNCATE TABLE，SQLite 转为 DELETE FROM 并额外清空
// sqlite_sequence（使自增主键从头开始；表从未使用 AUTOINCREMENT 时该表不存在，
// 经 sqlite_master 预查询确认后跳过清理）。
//
//	err := db.Builder().Table("users").Truncate(ctx)
//	// MySQL SQL: TRUNCATE TABLE `users`
//	// PG SQL:    TRUNCATE TABLE "users" RESTART IDENTITY
//	// SQLite SQL: DELETE FROM "users"
func (b *Builder) Truncate(ctx context.Context) error {
	sqlStr, err := b.ToTruncate()
	if err != nil {
		return err
	}

	// SQLite 方言：DELETE FROM 不会重置 AUTOINCREMENT 序列，需额外清空 sqlite_sequence。
	// 两步（含预查询共三步）包进同一事务，避免“数据已删但序列未重置”的中间状态；
	// 调用方 ctx 已携带事务时经 Transaction 嵌套传播自动并入外层事务。
	// 顺序不可颠倒：先清序列则主语句失败时序列已丢、状态不一致；
	// 清理前先查 sqlite_master 确认 sqlite_sequence 存在：表从未使用 AUTOINCREMENT 时
	// 该表不存在，直接跳过清理——不依赖驱动错误文案（错误文案随驱动版本变化，
	// 且其它真实错误可能恰好含相同子串而被误吞）；清理失败是真实错误，必须如实上报。
	if _, ok := b.grammar.(*SQLiteGrammar); ok {
		return b.dao.Transaction(ctx, func(txCtx context.Context) error {
			if _, err := b.dao.Exec(txCtx, sqlStr); err != nil {
				return err
			}
			exists, err := b.sqliteSequenceExists(txCtx)
			if err != nil {
				return err
			}
			if exists {
				if _, err := b.dao.Exec(txCtx, "DELETE FROM sqlite_sequence WHERE name = ?", b.table); err != nil {
					return err
				}
			}
			return nil
		})
	}

	_, err = b.dao.Exec(ctx, sqlStr)
	return err
}

// sqliteSequenceExists 查询 sqlite_master 判断 sqlite_sequence 表是否存在。
// SQLite 仅在含 AUTOINCREMENT 列的表被写入后才创建 sqlite_sequence 表。
func (b *Builder) sqliteSequenceExists(ctx context.Context) (bool, error) {
	rows, err := b.dao.Query(ctx, "SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='sqlite_sequence'")
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()

	var count int
	if rows.Next() {
		if err := rows.Scan(&count); err != nil {
			return false, err
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	return count > 0, nil
}
