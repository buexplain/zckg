package zcdb

func appendValueBindings(args, values []any) []any {
	for _, value := range values {
		if _, ok := value.(Expression); !ok {
			args = append(args, value)
		}
	}
	return args
}

func collectInsertBindings(rows [][]any) []any {
	var args []any
	for _, row := range rows {
		args = appendValueBindings(args, row)
	}
	return args
}

// collectSelectBindings 收集 SELECT 查询的所有绑定参数。
// 顺序与 CompileSelect 生成占位符的顺序一致：
// SELECT_SUB → FROM_SUB → JOIN → WHERE → GROUP BY → HAVING → UNION
func (b *Builder) collectSelectBindings() []any {
	var args []any
	// SELECT sub 的绑定参数（编译时先于 FROM 出现）
	for _, ss := range b.selectSubs {
		args = append(args, ss.Query.collectSelectBindings()...)
	}
	// FROM sub 的绑定参数
	if b.tableSub != nil {
		args = append(args, b.tableSub.collectSelectBindings()...)
	}
	// JOIN 绑定参数
	for _, j := range b.joins {
		args = append(args, collectJoinClauseBindings(j)...)
	}
	// WHERE
	args = append(args, b.collectWhereBindings()...)
	// GROUP BY（绑定顺序规则：where → groupBy → having）
	for _, g := range b.groups {
		args = appendValueBindings(args, g.Bindings)
	}
	// HAVING
	args = append(args, collectHavingBindings(b.havings)...)
	// UNION
	for _, u := range b.unions {
		args = append(args, u.Query.collectSelectBindings()...)
	}
	return args
}

// collectHavingBindings 递归收集 HAVING 子句的绑定参数（含嵌套分组）。
func collectHavingBindings(havings []HavingClause) []any {
	var args []any
	for _, h := range havings {
		switch h.Type {
		case "basic":
			// nil 特判：= / != / <> 遇 nil 编译为 IS [NOT] NULL，无绑定参数（与 compileHavings 对称）
			if h.Value == nil && (h.Operator == "=" || h.Operator == "!=" || h.Operator == "<>") {
				continue
			}
			// Expression 已直接内嵌到 SQL，不作为绑定参数
			if _, ok := h.Value.(Expression); !ok {
				args = append(args, h.Value)
			}
		case "raw":
			args = appendValueBindings(args, h.Bindings)
		case "between":
			args = append(args, h.Min, h.Max)
		case "nested":
			if h.Nested != nil {
				args = append(args, collectHavingBindings(h.Nested.havings)...)
			}
		case "null", "notNull":
			// 无绑定参数
		}
	}
	return args
}

// collectJoinTableBindings 按 PG/SQLite UPDATE ... FROM / DELETE ... USING 的编译文本顺序
// 收集 join 目标表（派生表子查询）的绑定参数：与 grammar 的 flatten 顺序一致
// （每个 join 的自身目标表先于其嵌套 join 组，递归展开）。
func collectJoinTableBindings(joins []JoinClause) []any {
	var args []any
	for _, j := range joins {
		if j.Sub != nil {
			args = append(args, j.Sub.collectSelectBindings()...)
		}
		args = append(args, collectJoinTableBindings(j.Joins)...)
	}
	return args
}

// collectJoinOnBindings 按 compileJoinWheres 的展平顺序收集全部 ON 条件的绑定参数：
// 每个 join 的嵌套 join 组条件在前、自身条件在后（PG/SQLite 将 ON 并入 WHERE 前部时的编译顺序）。
func collectJoinOnBindings(joins []JoinClause) []any {
	var args []any
	for _, j := range joins {
		args = append(args, collectJoinOnBindings(j.Joins)...)
		args = append(args, collectJoinConditionBindings(j.Conditions)...)
	}
	return args
}

// collectJoinBindings 收集逐 JOIN 直译的绑定参数：派生表子查询 → 嵌套 join 组 → ON 条件。
func (b *Builder) collectJoinBindings() []any {
	var args []any
	for _, j := range b.joins {
		args = append(args, collectJoinClauseBindings(j)...)
	}
	return args
}

// collectJoinClauseBindings 收集单个 JOIN 子句的绑定参数。
// 顺序与编译顺序一致：派生表子查询 → 嵌套 join 组 → ON 条件。
func collectJoinClauseBindings(join JoinClause) []any {
	var args []any
	if join.Sub != nil {
		args = append(args, join.Sub.collectSelectBindings()...)
	}
	for _, inner := range join.Joins {
		args = append(args, collectJoinClauseBindings(inner)...)
	}
	args = append(args, collectJoinConditionBindings(join.Conditions)...)
	return args
}

// collectJoinConditionBindings 递归收集 ON 条件列表的绑定参数。
func collectJoinConditionBindings(conditions []JoinCondition) []any {
	var args []any
	for _, c := range conditions {
		switch c.Type {
		case "value":
			// nil 特判：= / != / <> 遇 nil 编译为 IS [NOT] NULL，无绑定参数（与 collectWhereBindings 对称）
			if c.Value == nil && (c.Operator == "=" || c.Operator == "!=" || c.Operator == "<>") {
				continue
			}
			if _, ok := c.Value.(Expression); !ok {
				args = append(args, c.Value)
			}
		case "raw":
			args = appendValueBindings(args, c.Bindings)
		case "in":
			args = append(args, c.Values...)
		case "inSub", "exists", "subValue":
			if c.Sub != nil {
				args = append(args, c.Sub.collectSelectBindings()...)
			}
		case "nested":
			if c.Nested != nil {
				args = append(args, collectJoinConditionBindings(c.Nested.Conditions)...)
			}
		case "column", "null":
			// 无绑定参数
		}
	}
	return args
}

// collectWhereBindings 收集 WHERE 子句的所有绑定参数。
func (b *Builder) collectWhereBindings() []any {
	var args []any
	for _, w := range b.wheres {
		switch w.Type {
		case WhereTypeBasic:
			// nil 特判：= nil / != nil 编译为 IS NULL / IS NOT NULL，无绑定参数
			if w.Value == nil && (w.Operator == "=" || w.Operator == "!=" || w.Operator == "<>") {
				continue
			}
			if _, ok := w.Value.(Expression); !ok {
				args = append(args, w.Value)
			}
		case WhereTypeIn, WhereTypeNotIn:
			args = appendValueBindings(args, w.Values)
		case WhereTypeBetween, WhereTypeNotBetween:
			args = append(args, w.Min, w.Max)
		case WhereTypeRaw:
			args = appendValueBindings(args, w.Bindings)
		case WhereTypeNested:
			if w.Nested != nil {
				args = append(args, w.Nested.collectWhereBindings()...)
			}
		case WhereTypeExists, WhereTypeNotExists:
			if w.Nested != nil {
				args = append(args, w.Nested.collectSelectBindings()...)
			}
		case WhereTypeSub, WhereTypeInSub, WhereTypeNotInSub:
			if w.Sub != nil {
				args = append(args, w.Sub.collectSelectBindings()...)
			}
		case WhereTypeLike, WhereTypeNotLike, WhereTypeNullSafe, WhereTypeNullSafeNot:
			if _, ok := w.Value.(Expression); !ok {
				args = append(args, w.Value)
			}
		case WhereTypeNull, WhereTypeNotNull, WhereTypeColumn:
			// 无绑定参数
		default:
			panic("unhandled default case")
		}
	}
	return args
}
