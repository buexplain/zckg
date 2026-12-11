package zcdb

import (
	"context"
	"database/sql"
	"fmt"
	"iter"
	"math"
	"reflect"
	"strings"
)

// Cursor 返回流式迭代器，通过 *sql.Rows 逐行扫描（一次查询、服务端游标式读取）。
// 适用于中小表或需要精确排序的场景。
// 迭代过程中持有数据库连接，break 时自动释放。
//
// dest 参数要求：
//
//   - 必须是结构体指针（如 *User）
//
//   - 结构体字段通过列映射标签（默认 db，可由 NewDBDao 的 tagName 参数自定义）匹配列名，未匹配的列会被忽略
//
//   - 每次迭代都会覆盖写入同一个 dest，无需在循环内重新声明
//
//     var user User
//     for err := range db.Builder().Table("users").OrderBy("id", "ASC").Cursor(ctx, &user) {
//     if err != nil { slog.Default().Error(err.Error()); os.Exit(1) }
//     fmt.Println(user.Name)
//     }
//     // SQL: SELECT * FROM `users` ORDER BY `id` ASC（一次执行，逐行扫描）
func (b *Builder) Cursor(ctx context.Context, dest any) iter.Seq[error] {
	return func(yield func(error) bool) {
		sqlStr, args, err := b.ToSelect()
		if err != nil {
			yield(err)
			return
		}

		// dest 类型校验放在查询执行之前（与 CursorBy 对齐）：
		// 非法 dest 直接报错，不浪费一次完整查询
		destVal := reflect.ValueOf(dest)
		if destVal.Kind() != reflect.Ptr {
			yield(ErrNotPointer)
			return
		}
		destElem := destVal.Elem()
		if destElem.Kind() != reflect.Struct {
			yield(ErrNotStruct)
			return
		}

		rows, err := b.query(ctx, sqlStr, args...)
		if err != nil {
			yield(err)
			return
		}
		defer func(rows *sql.Rows) {
			_ = rows.Close()
		}(rows)

		columns, err := rows.Columns()
		if err != nil {
			yield(err)
			return
		}

		fieldInfo := getScanFieldInfo(destElem.Type(), b.tagName())
		for rows.Next() {
			values := makeScanValues(columns, fieldInfo, destElem, b.scanLocation())
			if err := rows.Scan(values...); err != nil {
				yield(fmt.Errorf("zcdb: cursor scan failed: %w", err))
				return
			}
			if !yield(nil) {
				return
			}
		}
		if err := rows.Err(); err != nil {
			yield(err)
		}
	}
}

// CursorBy 返回基于游标分页的迭代器，通过 WHERE cursorColumn > lastValue 分批获取数据。
// 适用于大表批量处理，每批独立查询，不长时间占用连接。
// cursorColumn 必须是有序且唯一的列（通常为主键）。
// 注意：CursorBy 会忽略已设置的 ORDER BY，强制按 cursorColumn ASC或DESC 排序。
//
// 可选参数 desc 为 true 时按游标列倒序分批：条件为 cursorColumn < lastValue，
// 强制按 cursorColumn DESC 排序，适用于从末尾向前的批量处理；
// 省略或为 false 时默认升序 ASC。
//
// dest 参数要求：
//
//   - 必须是结构体指针（如 *User）
//
//   - 结构体字段通过列映射标签（默认 db，可由 NewDBDao 的 tagName 参数自定义）匹配列名，未匹配的列会被忽略
//
//   - 结构体必须包含 cursorColumn 对应的字段（通过标签或字段名匹配）
//
//   - 每次迭代都会覆盖写入同一个 dest，无需在循环内重新声明
//
//     var user User
//     for err := range db.Builder().Table("users").CursorBy(ctx, &user, 100, "id") {
//     if err != nil { slog.Default().Error(err.Error()); os.Exit(1) }
//     fmt.Println(user.Name)
//     }
//     // 每批 SQL 形如: SELECT * FROM `users` WHERE `id` > ? ORDER BY `id` ASC LIMIT 101（首批无 WHERE 游标条件）
//
// chunkSize 为 0 时直接返回、不执行任何查询；小于 0 时使用默认值 100。
// chunkSize 为 math.MaxInt 时探测用的 LIMIT 饱和为 math.MaxInt（不做 +1，避免溢出丢掉 LIMIT）。
// 游标列值为 NULL 时报 ErrCursorColumnNull 终止（否则条件恒假会无限重复同一批）。
// 每批多取一条（LIMIT chunkSize+1）探测是否还有下一页：探测行不 yield 给调用方，
// 由下一批从本批最后一行的游标值继续取回——避免数据量恰为 chunkSize 整数倍时
// 多执行一次返回 0 行的空查询。
// 已有顶层条件含 OR 时，从第二批起先整体括号化再 AND 游标条件
// （形如 WHERE (`kind` = ? OR `keep` = ?) AND `id` > ?），否则游标条件只约束最后一个 OR 分支；
// 顶层全为 AND 时 SQL 形态不变。
func (b *Builder) CursorBy(ctx context.Context, dest any, chunkSize int, cursorColumn string, desc ...bool) iter.Seq[error] {
	by := len(desc) > 0 && desc[0]
	return func(yield func(error) bool) {
		// chunkSize 为 0 时直接返回，不执行任何查询
		if chunkSize == 0 {
			return
		}
		if chunkSize < 0 {
			chunkSize = 100
		}

		destVal := reflect.ValueOf(dest)
		if destVal.Kind() != reflect.Ptr {
			yield(ErrNotPointer)
			return
		}
		destElem := destVal.Elem()
		if destElem.Kind() != reflect.Struct {
			yield(ErrNotStruct)
			return
		}

		// 查找游标列在结构体中的字段索引
		tagName := b.tagName()
		fieldInfo := getScanFieldInfo(destElem.Type(), tagName)
		cursorIdx, hasCursorField := findCursorFieldIndex(destElem.Type(), fieldInfo, tagName, cursorColumn)
		if !hasCursorField {
			yield(ErrCursorFieldNotFound)
			return
		}

		wrappedCol := b.grammar.WrapColumn(cursorColumn)
		// 倒序分块：条件为 <，排序为 DESC
		cmpOp := ">"
		orderDir := "ASC"
		if by {
			cmpOp = "<"
			orderDir = "DESC"
		}
		var lastCursorValue any

		for {
			// 克隆构造器，避免修改原始状态。
			// 每批多取一条（chunkSize+1）探测是否还有下一页：整页边界（数据量恰为
			// chunkSize 整数倍）时若只取 chunkSize 条无法判断是否结束，会再执行一次
			// 返回 0 行的空查询才收尾；多取的探测行不 yield、不更新游标值，
			// 下一批从本批最后一行的游标值继续取回该行，不丢数据。
			clone := b.Clone()
			clone.limit = chunkSize + 1
			if chunkSize == math.MaxInt {
				// chunkSize+1 溢出为负会让 LIMIT 整个消失，批次退化为无界
				clone.limit = math.MaxInt
			}
			clone.orders = nil // 清空已有排序，确保游标列是唯一排序依据

			// 添加游标条件：cursorColumn > lastValue（倒序为 <）
			if lastCursorValue != nil {
				clone.groupWheresForCursor()
				clone.WhereRaw(wrappedCol+" "+cmpOp+" ?", lastCursorValue)
			}

			// 按游标列排序
			clone.OrderBy(cursorColumn, orderDir)

			sqlStr, args, err := clone.ToSelect()
			if err != nil {
				yield(err)
				return
			}

			more, iterErr := func() (bool, error) {
				rows, err := b.query(ctx, sqlStr, args...)
				if err != nil {
					return false, err
				}
				defer func() { _ = rows.Close() }()

				columns, err := rows.Columns()
				if err != nil {
					return false, err
				}

				count := 0
				more := false
				for rows.Next() {
					// 超出 chunkSize 的探测行：说明还有下一页，不扫描、不 yield
					if count == chunkSize {
						more = true
						break
					}
					values := makeScanValues(columns, fieldInfo, destElem, b.scanLocation())
					if err := rows.Scan(values...); err != nil {
						return false, fmt.Errorf("zcdb: cursor scan failed: %w", err)
					}

					// 提取游标列值：使用安全取值，避免 nil 嵌入指针 panic
					cursorField, ok := fieldByIndexSafe(destElem, cursorIdx)
					if !ok || !cursorField.CanInterface() {
						return false, ErrCursorFieldUnavailable
					}
					cursorValue := cursorField.Interface()
					if isNilValue(cursorValue) {
						// 游标列值为 NULL：无法继续分页（条件 cursorColumn > NULL 恒为假），
						// 且若不终止会无限重复返回同一批数据，故直接报错终止
						return false, ErrCursorColumnNull
					}
					count++
					lastCursorValue = cursorValue

					if !yield(nil) {
						return false, nil
					}
				}
				// 迭代中断（连接错误、ctx 取消等）时 rows.Err() 非 nil，
				// 必须向调用方报告，否则「出错截断」会被误认为「正常迭代完毕」而静默丢数据
				return more, rows.Err()
			}()
			if iterErr != nil {
				yield(iterErr)
				return
			}

			// 本批未取满（未发现探测行），说明已迭代完毕
			if !more {
				return
			}
		}
	}
}

// findCursorFieldIndex 依次按列映射、导出字段名、限定列名的末段查找游标字段。
func findCursorFieldIndex(destType reflect.Type, fieldInfo *scanFieldInfo, tagName, cursorColumn string) ([]int, bool) {
	if index, ok := fieldInfo.columnIndex[toSnakeCase(cursorColumn)]; ok {
		return index, true
	}

	// 字段名兜底同样遵守导出与标签排除规则。
	for i := 0; i < destType.NumField(); i++ {
		field := destType.Field(i)
		if !field.IsExported() || field.Tag.Get(tagName) == "-" {
			continue
		}
		if field.Name == cursorColumn {
			return []int{i}, true
		}
	}

	if dot := strings.LastIndex(cursorColumn, "."); dot >= 0 {
		index, ok := fieldInfo.columnIndex[toSnakeCase(cursorColumn[dot+1:])]
		return index, ok
	}
	return nil, false
}

// groupWheresForCursor 在追加游标条件前把顶层 WHERE 整体括号化。
// 仅当顶层出现 OR 连接词时分组：AND 优先级高于 OR，不分组会让
// "a OR b AND id > ?" 的游标条件只约束最后一个分支，同一行被反复取回。
// AND-only 的条件与游标条件同优先级，保持原 SQL 形态不变。
func (b *Builder) groupWheresForCursor() {
	hasOr := false
	// 首条的 Boolean 不参与编译（连接词只出现在第二条起），故从下标 1 开始判定
	for i := 1; i < len(b.wheres); i++ {
		if b.wheres[i].Boolean == "OR" {
			hasOr = true
			break
		}
	}
	if !hasOr {
		return
	}
	nested := NewBuilder(b.grammar, b.dao)
	nested.table = b.table
	nested.wheres = b.wheres
	b.wheres = []WhereClause{{Type: WhereTypeNested, Nested: nested, Boolean: "AND"}}
}

// isNilValue 判断 interface 包裹的值是否为 nil（指针、接口、map、slice、func、chan）。
// 用于识别游标列值为 NULL 的情况：如 *int 字段扫描出 nil 指针后，
// Interface() 返回的类型化 nil 接口，直接与 nil 比较会失真。
func isNilValue(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Ptr, reflect.Interface, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan:
		return rv.IsNil()
	default:
	}
	return false
}
