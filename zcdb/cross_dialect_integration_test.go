// 本文件为跨方言集成测试公共主体：
// 各方言入口文件（cross_dialect_{sqlite,mysql,postgres}_integration_test.go）负责
// 建连与门控，测试逻辑集中于此，三方言复用同一套断言。
// 覆盖目标：终端方法的执行期错误分支、Pluck/PluckMap/KeyBy/Cursor 扫描错误、
// Increment/Decrement、InsertUsing/InsertOrIgnoreUsing、批量插入、
// Upsert 退化分支、NOT IN 系列、空安全表达式、嵌套 Join 删除、事务开启失败、
// CompileRaw 内联产物的无参执行与字面量往返、值内联的方言差异、
// 扫描器占位符判定与引擎的一致性等。
// 环境依赖与默认 DSN 见各方言入口文件；外部数据库不可达时由入口文件各自 Skip。
package zcdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

const crossDialectMissingTable = "cross_dialect_missing_table_xyz"

const integrationSQLComment = "app:comment"

type commentDAOOpener func(testing.TB, string, SlowSQLCallback) *DBDao

type commentSQLCall struct {
	sql  string
	args []any
	tx   *sql.Tx
}

type commentSQLLog struct {
	calls []commentSQLCall
}

// collect 仅复制观测值，不在 DAO 会 recover 的回调内断言。
func (l *commentSQLLog) collect(ctx context.Context, _ Grammar, _ time.Duration, query string, args []any) {
	l.calls = append(l.calls, commentSQLCall{query, append([]any(nil), args...), txFromCtx(ctx)})
}

// check 比较完整执行 SQL、参数值与类型以及调用次数，然后清空观测窗口。
func (l *commentSQLLog) check(t *testing.T, want ...commentSQLCall) {
	t.Helper()
	defer func() { l.calls = nil }()
	if len(l.calls) != len(want) {
		t.Fatalf("SQL callback count: got %d, want %d; calls=%#v", len(l.calls), len(want), l.calls)
	}
	for i, call := range l.calls {
		if call.sql != want[i].sql || !reflect.DeepEqual(call.args, append([]any(nil), want[i].args...)) {
			t.Errorf("callback[%d]: got SQL %q args %#v; want SQL %q args %#v", i, call.sql, call.args, want[i].sql, want[i].args)
		}
	}
}

// commentCompiledCall 以显式清空注释的编译产物为精确基线；参数还须独立匹配用例常量。
// 执行入口必须只添加一次最终后缀；默认/覆盖/清空的生命周期由调用者选择 suffix。
func commentCompiledCall(t *testing.T, b *Builder, suffix string, compile func(*Builder) (string, []any, error), args ...any) commentSQLCall {
	t.Helper()
	query, bindings, err := compile(b.Clone().Comment(""))
	if err != nil {
		t.Fatalf("compile uncommented baseline: %v", err)
	}
	if !reflect.DeepEqual(append([]any(nil), bindings...), append([]any(nil), args...)) {
		t.Fatalf("baseline bindings: got %#v, want %#v", bindings, args)
	}
	if suffix != "" {
		query += " /* " + suffix + " */"
	}
	return commentSQLCall{sql: query, args: args}
}

// runCrossDialectSQLComment 将 opener 交给各子组，每个独立用例自行创建 DAO、日志和所需隔离表。
// 连续写入和 Raw/Schema 各为一个完整流程；所有用例串行执行，不争用持久库表。
func runCrossDialectSQLComment(t *testing.T, open commentDAOOpener) {
	t.Helper()
	for _, tc := range []struct {
		name string
		run  func(*testing.T, commentDAOOpener)
	}{
		{"Writes", crossDialectCommentWrites},
		{"QueriesAndDerived", crossDialectCommentQueries},
		{"Cursors", crossDialectCommentCursors},
		{"ErrorsAndGuards", crossDialectCommentErrors},
		{"RawAndSchema", crossDialectCommentRawAndSchema},
		{"ConstantSelectSafety", crossDialectCommentSafety},
		{"PrimaryAndTransactions", crossDialectCommentTransactions},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.run(t, open)
		})
	}
}

// crossDialectCommentWrites 覆盖共享写终端、完整回调和真实读回，忽略冲突不得改写原行。
func crossDialectCommentWrites(t *testing.T, open commentDAOOpener) {
	t.Helper()
	log := &commentSQLLog{}
	dao := open(t, integrationSQLComment, log.collect)
	ctx := context.Background()
	const table = "comment_exec_items"
	setupCommentTable(t, dao, table)
	setupCommentTable(t, dao, "comment_exec_copy")
	log.calls = nil
	rows := []crossDialectItemRow{{ID: 1, Name: "one", Num: 10}, {ID: 2, Name: "two", Num: 20}}
	b := dao.Builder().Table(table)
	want := commentCompiledCall(t, b, integrationSQLComment, func(q *Builder) (string, []any, error) { return q.ToInsert(rows) }, int64(1), "one", int64(10), int64(2), "two", int64(20))
	if n, err := b.Insert(ctx, rows); err != nil || n != 2 {
		t.Fatalf("Insert: affected=%d err=%v", n, err)
	}
	log.check(t, want)
	assertCommentRows(t, dao, table, rows)
	log.calls = nil

	duplicate := crossDialectItemRow{ID: 1, Name: "ignored", Num: 99}
	want = commentCompiledCall(t, b, integrationSQLComment, func(q *Builder) (string, []any, error) { return q.ToInsertOrIgnore(duplicate) }, int64(1), "ignored", int64(99))
	if n, err := b.InsertOrIgnore(ctx, duplicate); err != nil || n != 0 {
		t.Fatalf("InsertOrIgnore: affected=%d err=%v", n, err)
	}
	log.check(t, want)
	assertCommentRows(t, dao, table, rows)
	log.calls = nil

	updated := crossDialectItemRow{ID: 1, Name: "upserted", Num: 30}
	want = commentCompiledCall(t, b, integrationSQLComment, func(q *Builder) (string, []any, error) {
		return q.ToUpsert(updated, []string{"id"}, []string{"name", "num"})
	}, int64(1), "upserted", int64(30))
	wantAffected := int64(1)
	if _, mysql := dao.grammar.(*MySQLGrammar); mysql {
		wantAffected = 2 // MySQL 冲突更新计为两行，不能断言跨方言一致。
	}
	if n, err := b.Upsert(ctx, updated, []string{"id"}, []string{"name", "num"}); err != nil || n != wantAffected {
		t.Fatalf("Upsert: affected=%d want=%d err=%v", n, wantAffected, err)
	}
	log.check(t, want)
	rows[0] = updated
	assertCommentRows(t, dao, table, rows)
	log.calls = nil

	b = dao.Builder().Table(table).Where("id", "=", 1)
	patch := crossDialectUUpd{Name: "updated"}
	want = commentCompiledCall(t, b, integrationSQLComment, func(q *Builder) (string, []any, error) { return q.ToUpdate(patch) }, "updated", 1)
	if n, err := b.Update(ctx, patch); err != nil || n != 1 {
		t.Fatalf("Update: affected=%d err=%v", n, err)
	}
	log.check(t, want)
	rows[0].Name = "updated"
	assertCommentRows(t, dao, table, rows)
	log.calls = nil
	for _, tc := range []struct {
		name    string
		sign    int64
		compile func(*Builder) (string, []any, error)
		exec    func() (int64, error)
	}{
		{"Increment", 1, func(q *Builder) (string, []any, error) { return q.ToIncrement([]string{"num"}, []any{5}) }, func() (int64, error) { return b.Increment(ctx, "num", 5) }},
		{"Decrement", -1, func(q *Builder) (string, []any, error) { return q.ToDecrement([]string{"num"}, []any{5}) }, func() (int64, error) { return b.Decrement(ctx, "num", 5) }},
	} {
		want = commentCompiledCall(t, b, integrationSQLComment, tc.compile, 5, 1)
		if n, err := tc.exec(); err != nil || n != 1 {
			t.Fatalf("%s: affected=%d err=%v", tc.name, n, err)
		}
		log.check(t, want)
		rows[0].Num += tc.sign * 5
		assertCommentRows(t, dao, table, rows)
		log.calls = nil
	}

	copyBuilder := dao.Builder().Table("comment_exec_copy")
	source := func(q *Builder) {
		q.Table(table).Select("id", "name", "num").Where("id", ">", 0).Comment("inner:must-not-appear")
	}
	columns := []string{"id", "name", "num"}
	want = commentCompiledCall(t, copyBuilder, integrationSQLComment, func(q *Builder) (string, []any, error) { return q.ToInsertUsing(columns, source) }, 0)
	if n, err := copyBuilder.InsertUsing(ctx, columns, source); err != nil || n != 2 {
		t.Fatalf("InsertUsing: affected=%d err=%v", n, err)
	}
	log.check(t, want)
	assertCommentRows(t, dao, "comment_exec_copy", rows)
	log.calls = nil
	want = commentCompiledCall(t, copyBuilder, integrationSQLComment, func(q *Builder) (string, []any, error) { return q.ToInsertOrIgnoreUsing(columns, source) }, 0)
	if n, err := copyBuilder.InsertOrIgnoreUsing(ctx, columns, source); err != nil || n != 0 {
		t.Fatalf("InsertOrIgnoreUsing: affected=%d err=%v", n, err)
	}
	log.check(t, want)
	assertCommentRows(t, dao, "comment_exec_copy", rows)
	log.calls = nil

	join := copyBuilder.Join(table, table+".id", "=", "comment_exec_copy.id").Where(table+".id", "=", 1)
	want = commentCompiledCall(t, join, integrationSQLComment, (*Builder).ToDeleteJoin, 1)
	if n, err := join.DeleteJoin(ctx); err != nil || n != 1 {
		t.Fatalf("DeleteJoin: affected=%d err=%v", n, err)
	}
	log.check(t, want)
	assertCommentRows(t, dao, "comment_exec_copy", rows[1:])
	log.calls = nil
	want = commentCompiledCall(t, b, integrationSQLComment, (*Builder).ToDelete, 1)
	if n, err := b.Delete(ctx); err != nil || n != 1 {
		t.Fatalf("Delete: affected=%d err=%v", n, err)
	}
	log.check(t, want)
	assertCommentRows(t, dao, table, rows[1:])
}

// assertCommentRows 独立读回全部字段，不仅验证 affected 或行数。
func assertCommentRows(t *testing.T, dao *DBDao, table string, want []crossDialectItemRow) {
	t.Helper()
	var got []crossDialectItemRow
	if err := dao.Builder().Table(table).OrderBy("id").Find(context.Background(), &got); err != nil {
		t.Fatalf("read back %s: %v", table, err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("read back %s: got %#v, want %#v", table, got, want)
	}
}

// crossDialectCommentQueries 每种注释状态独立建连，验证派生查询保留默认、覆盖和显式清空；空分页只有 COUNT。
// 聚合查询使用独立夹具执行完整流程，不依赖任一注释状态用例。
func crossDialectCommentQueries(t *testing.T, open commentDAOOpener) {
	t.Helper()
	ctx := context.Background()
	const table = "comment_query_items"
	for _, state := range []struct{ name, text string }{{"default", integrationSQLComment}, {"override", "query:override"}, {"clear", ""}} {
		t.Run(state.name, func(t *testing.T) {
			log := &commentSQLLog{}
			dao := open(t, integrationSQLComment, log.collect)
			setupCommentTable(t, dao, table)
			mustExec(t, dao, "INSERT INTO "+table+" (id, name, num) VALUES (1, 'one', 10), (2, 'two', 20), (3, 'three', 30)")
			log.calls = nil
			base := dao.Builder().Table(table).Where("id", ">", 0).OrderBy("id")
			if state.name != "default" {
				base.Comment(state.text)
			}
			b := base.Clone()
			want := commentCompiledCall(t, b, state.text, func(q *Builder) (string, []any, error) { return q.Limit(1).ToSelect() }, 0)
			var first crossDialectItemRow
			if err := b.First(ctx, &first); err != nil || first != (crossDialectItemRow{1, "one", 10}) {
				t.Fatalf("First: row=%#v err=%v", first, err)
			}
			log.check(t, want)
			if b.limit != 0 {
				t.Fatalf("First modified original limit: %d", b.limit)
			}
			b = base.Clone().Select("name")
			want = commentCompiledCall(t, b, state.text, func(q *Builder) (string, []any, error) { return q.Limit(1).ToSelect() }, 0)
			var value string
			if err := b.Value(ctx, &value); err != nil || value != "one" {
				t.Fatalf("Value: value=%q err=%v", value, err)
			}
			log.check(t, want)
			if b.limit != 0 {
				t.Fatalf("Value modified original limit: %d", b.limit)
			}
			b = base.Clone()
			want = commentCompiledCall(t, b, state.text, func(q *Builder) (string, []any, error) { return q.Select("name").ToSelect() }, 0)
			var names []string
			if err := b.Pluck(ctx, &names, "name"); err != nil || !reflect.DeepEqual(names, []string{"one", "two", "three"}) {
				t.Fatalf("Pluck: names=%#v err=%v", names, err)
			}
			log.check(t, want)
			b = base.Clone()
			want = commentCompiledCall(t, b, state.text, func(q *Builder) (string, []any, error) { return q.Select("id", "name").ToSelect() }, 0)
			var pairs map[int64]string
			if err := b.PluckMap(ctx, &pairs, "id", "name"); err != nil || !reflect.DeepEqual(pairs, map[int64]string{1: "one", 2: "two", 3: "three"}) {
				t.Fatalf("PluckMap: pairs=%#v err=%v", pairs, err)
			}
			log.check(t, want)
			b = base.Clone()
			want = commentCompiledCall(t, b, state.text, func(q *Builder) (string, []any, error) { return q.Select("id", "name", "num").ToSelect() }, 0)
			var keyed map[int64]crossDialectItemRow
			if err := b.KeyBy(ctx, &keyed, "id"); err != nil || !reflect.DeepEqual(keyed, map[int64]crossDialectItemRow{1: {1, "one", 10}, 2: {2, "two", 20}, 3: {3, "three", 30}}) {
				t.Fatalf("KeyBy: rows=%#v err=%v", keyed, err)
			}
			log.check(t, want)
			b = base.Clone().ForPage(2, 2)
			countSQL := commentCompiledCall(t, b, state.text, (*Builder).ToCount, 0)
			dataSQL := commentCompiledCall(t, b, state.text, (*Builder).ToSelect, 0)
			var page []crossDialectItemRow
			if total, err := b.Paginate(ctx, &page); err != nil || total != 3 || !reflect.DeepEqual(page, []crossDialectItemRow{{3, "three", 30}}) {
				t.Fatalf("Paginate: total=%d rows=%#v err=%v", total, page, err)
			}
			log.check(t, countSQL, dataSQL)
			// 重复执行不消费或叠加注释，COUNT 临时状态恢复后仍保持分页 SQL。
			page = nil
			if err := b.Find(ctx, &page); err != nil || !reflect.DeepEqual(page, []crossDialectItemRow{{3, "three", 30}}) {
				t.Fatalf("Find after Paginate: rows=%#v err=%v", page, err)
			}
			log.check(t, dataSQL)
			b = base.Clone().Where("id", "<", 0).ForPage(1, 2)
			want = commentCompiledCall(t, b, state.text, (*Builder).ToCount, 0, 0)
			page = nil
			if total, err := b.Paginate(ctx, &page); err != nil || total != 0 || len(page) != 0 {
				t.Fatalf("empty Paginate: total=%d rows=%#v err=%v", total, page, err)
			}
			log.check(t, want)
		})
	}
	t.Run("Aggregates", func(t *testing.T) {
		log := &commentSQLLog{}
		dao := open(t, integrationSQLComment, log.collect)
		setupCommentTable(t, dao, table)
		mustExec(t, dao, "INSERT INTO "+table+" (id, name, num) VALUES (1, 'one', 10), (2, 'two', 20), (3, 'three', 30)")
		log.calls = nil
		b := dao.Builder().Table(table).Where("id", ">", 0)
		want := commentCompiledCall(t, b, integrationSQLComment, (*Builder).ToCount, 0)
		if n, err := b.Count(ctx); err != nil || n != 3 {
			t.Fatalf("Count: n=%d err=%v", n, err)
		}
		log.check(t, want)
		want = commentCompiledCall(t, b, integrationSQLComment, (*Builder).ToExists, 0)
		if exists, err := b.Exists(ctx); err != nil || !exists {
			t.Fatalf("Exists: exists=%v err=%v", exists, err)
		}
		log.check(t, want)
		for _, tc := range []struct {
			fn   string
			run  func(context.Context, string) (float64, error)
			want float64
		}{{"MAX", b.Max, 30}, {"MIN", b.Min, 10}, {"SUM", b.Sum, 60}, {"AVG", b.Avg, 20}} {
			want = commentCompiledCall(t, b, integrationSQLComment, func(q *Builder) (string, []any, error) { return q.ToAggregate(tc.fn, "num") }, 0)
			if n, err := tc.run(ctx, "num"); err != nil || n != tc.want {
				t.Fatalf("%s: value=%v want=%v err=%v", tc.fn, n, tc.want, err)
			}
			log.check(t, want)
		}
	})
}

// crossDialectCommentCursors 每种注释状态独立建连，验证流式游标与分批 Clone 保留注释，整批边界不多发空查询。
// 同一状态内的流式读取、升/降序分批、提前退出及读回组成同一 Builder 的完整游标流程。
func crossDialectCommentCursors(t *testing.T, open commentDAOOpener) {
	t.Helper()
	ctx := context.Background()
	const table = "comment_cursor_items"
	for _, state := range []struct{ name, text string }{{"default", integrationSQLComment}, {"override", "cursor:override"}, {"clear", ""}} {
		t.Run(state.name, func(t *testing.T) {
			log := &commentSQLLog{}
			dao := open(t, integrationSQLComment, log.collect)
			setupCommentTable(t, dao, table)
			mustExec(t, dao, "INSERT INTO "+table+" (id, name, num) VALUES (1, 'one', 10), (2, 'two', 20), (3, 'three', 30), (4, 'four', 40)")
			log.calls = nil
			b := dao.Builder().Table(table).Where("num", ">", 0).OrderBy("id")
			if state.name != "default" {
				b.Comment(state.text)
			}
			want := commentCompiledCall(t, b, state.text, (*Builder).ToSelect, 0)
			var row crossDialectItemRow
			var ids []int64
			for err := range b.Cursor(ctx, &row) {
				if err != nil {
					t.Fatalf("Cursor: %v", err)
				}
				ids = append(ids, row.ID)
			}
			if !reflect.DeepEqual(ids, []int64{1, 2, 3, 4}) {
				t.Fatalf("Cursor IDs: %#v", ids)
			}
			log.check(t, want)
			for _, desc := range []bool{false, true} {
				direction, operator, last := "ASC", ">", int64(2)
				wantIDs := []int64{1, 2, 3, 4}
				if desc {
					direction, operator, last = "DESC", "<", 3
					wantIDs = []int64{4, 3, 2, 1}
				}
				first := commentCompiledCall(t, b, state.text, func(q *Builder) (string, []any, error) {
					q.orders = nil
					return q.OrderBy("id", direction).Limit(3).ToSelect()
				}, 0)
				second := commentCompiledCall(t, b, state.text, func(q *Builder) (string, []any, error) {
					q.orders = nil
					return q.WhereRaw(q.grammar.WrapColumn("id")+" "+operator+" ?", last).OrderBy("id", direction).Limit(3).ToSelect()
				}, 0, last)
				ids = nil
				for err := range b.CursorBy(ctx, &row, 2, "id", desc) {
					if err != nil {
						t.Fatalf("CursorBy: %v", err)
					}
					ids = append(ids, row.ID)
				}
				if !reflect.DeepEqual(ids, wantIDs) {
					t.Fatalf("CursorBy IDs: got %#v want %#v", ids, wantIDs)
				}
				log.check(t, first, second)
			}
			// helper 的唯一从库 MaxOpenConns=1；提前 break 后在同一读池限时执行完整读取，
			// 验证 rows 已释放连接且原 Builder 没有残留游标条件，不能仅靠 ToSelect 证明。
			readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			var earlyRow crossDialectItemRow
			for err := range b.Cursor(readCtx, &earlyRow) {
				if err != nil {
					t.Fatalf("Cursor early break: %v", err)
				}
				break
			}
			if earlyRow != (crossDialectItemRow{1, "one", 10}) {
				t.Fatalf("Cursor did not yield the first row before break: %#v", earlyRow)
			}
			log.check(t, want)
			var rows []crossDialectItemRow
			wantRows := []crossDialectItemRow{{1, "one", 10}, {2, "two", 20}, {3, "three", 30}, {4, "four", 40}}
			if err := b.Find(readCtx, &rows); err != nil || !reflect.DeepEqual(rows, wantRows) {
				t.Fatalf("Find after Cursor early break: rows=%#v want=%#v err=%v", rows, wantRows, err)
			}
			log.check(t, want)
			for err := range b.CursorBy(ctx, &row, 0, "id") {
				t.Fatalf("zero chunk unexpectedly yielded: %v", err)
			}
			log.check(t)
			actual, args, err := b.ToSelect()
			if err != nil || actual != want.sql || !reflect.DeepEqual(args, want.args) {
				t.Fatalf("cursor mutated base: SQL=%q args=%#v err=%v", actual, args, err)
			}
		})
	}
}

// crossDialectCommentErrors 各错误/保护用例独立建连，编译/输入错误不得执行；注释不能授权全表写。
// 非法输入与 Force 各自使用完整夹具，Force 流程连续更新、删除并确认空表查询行为。
func crossDialectCommentErrors(t *testing.T, open commentDAOOpener) {
	t.Helper()
	ctx := context.Background()
	const table = "comment_guard_items"
	patch := crossDialectUUpd{Name: "forced"}
	for _, tc := range []struct {
		name    string
		compile func(*DBDao) (string, []any, error)
		run     func(*DBDao) error
		want    error
	}{
		{"empty table", func(dao *DBDao) (string, []any, error) { return dao.Builder().ToSelect() }, func(dao *DBDao) error {
			var dest []crossDialectItemRow
			return dao.Builder().Find(ctx, &dest)
		}, ErrEmptyTable},
		{"invalid operator", func(dao *DBDao) (string, []any, error) {
			return dao.Builder().Table(table).Where("id", "INVALID", 1).ToSelect()
		}, func(dao *DBDao) error {
			var dest []crossDialectItemRow
			return dao.Builder().Table(table).Where("id", "INVALID", 1).Find(ctx, &dest)
		}, ErrInvalidOperator},
		{"cyclic clone", func(dao *DBDao) (string, []any, error) {
			cyclic := dao.Builder().Table(table)
			cyclic.Union(cyclic)
			return cyclic.Clone().ToSelect()
		}, func(dao *DBDao) error {
			cyclic := dao.Builder().Table(table)
			cyclic.Union(cyclic)
			var dest []crossDialectItemRow
			return cyclic.Find(ctx, &dest)
		}, ErrCyclicQuery},
		{"invalid insert", func(dao *DBDao) (string, []any, error) { return dao.Builder().Table(table).ToInsert(123) }, func(dao *DBDao) error {
			_, err := dao.Builder().Table(table).Insert(ctx, 123)
			return err
		}, ErrInvalidStruct},
		{"empty insert", func(dao *DBDao) (string, []any, error) {
			return dao.Builder().Table(table).ToInsert([]crossDialectItemRow{})
		}, func(dao *DBDao) error {
			_, err := dao.Builder().Table(table).Insert(ctx, []crossDialectItemRow{})
			return err
		}, ErrEmptyData},
		{"missing delete join", func(dao *DBDao) (string, []any, error) {
			return dao.Builder().Table(table).Where("id", 1).ToDeleteJoin()
		}, func(dao *DBDao) error {
			_, err := dao.Builder().Table(table).Where("id", 1).DeleteJoin(ctx)
			return err
		}, ErrDeleteJoinNoJoin},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := &commentSQLLog{}
			dao := open(t, integrationSQLComment, log.collect)
			setupCommentTable(t, dao, table)
			mustExec(t, dao, "INSERT INTO "+table+" (id, name, num) VALUES (1, 'one', 10)")
			log.calls = nil
			query, args, err := tc.compile(dao)
			if !errors.Is(err, tc.want) || query != "" || args != nil {
				t.Fatalf("compile error: SQL=%q args=%#v err=%v want=%v", query, args, err, tc.want)
			}
			if err := tc.run(dao); !errors.Is(err, tc.want) {
				t.Fatalf("execution error: got %v want %v", err, tc.want)
			}
			log.check(t)
		})
	}
	for _, tc := range []struct {
		name string
		run  func(*DBDao) (int64, error)
		want error
	}{
		{"Update", func(dao *DBDao) (int64, error) {
			return dao.Builder().Table(table).Comment("not:authorization").Update(ctx, patch)
		}, ErrUpdateWithoutWhere},
		{"Delete", func(dao *DBDao) (int64, error) {
			return dao.Builder().Table(table).Comment("not:authorization").Delete(ctx)
		}, ErrDeleteWithoutWhere},
		{"DeleteJoin", func(dao *DBDao) (int64, error) {
			return dao.Builder().Table(table).Comment("not:authorization").DeleteJoin(ctx)
		}, ErrDeleteJoinNoJoin},
		{"Increment", func(dao *DBDao) (int64, error) {
			return dao.Builder().Table(table).Comment("not:authorization").Increment(ctx, "num", 1)
		}, ErrUpdateWithoutWhere},
		{"Decrement", func(dao *DBDao) (int64, error) {
			return dao.Builder().Table(table).Comment("not:authorization").Decrement(ctx, "num", 1)
		}, ErrUpdateWithoutWhere},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := &commentSQLLog{}
			dao := open(t, integrationSQLComment, log.collect)
			setupCommentTable(t, dao, table)
			mustExec(t, dao, "INSERT INTO "+table+" (id, name, num) VALUES (1, 'one', 10)")
			log.calls = nil
			if n, err := tc.run(dao); n != 0 || !errors.Is(err, tc.want) {
				t.Fatalf("guard: affected=%d err=%v want=%v", n, err, tc.want)
			}
			log.check(t)
		})
	}
	t.Run("InvalidDestAndInput", func(t *testing.T) {
		log := &commentSQLLog{}
		dao := open(t, integrationSQLComment, log.collect)
		setupCommentTable(t, dao, table)
		mustExec(t, dao, "INSERT INTO "+table+" (id, name, num) VALUES (1, 'one', 10)")
		log.calls = nil
		b := dao.Builder().Table(table)
		if err := b.Pluck(ctx, 1, "name"); !errors.Is(err, ErrPluckDest) {
			t.Fatalf("Pluck invalid dest: %v", err)
		}
		var row crossDialectItemRow
		cursorErrors := 0
		for err := range b.Cursor(ctx, 1) {
			cursorErrors++
			if !errors.Is(err, ErrNotPointer) {
				t.Fatalf("Cursor invalid dest: %v", err)
			}
		}
		if cursorErrors != 1 {
			t.Fatalf("Cursor invalid dest error count: %d", cursorErrors)
		}
		cursorErrors = 0
		for err := range b.CursorBy(ctx, &row, 2, "missing") {
			cursorErrors++
			if !errors.Is(err, ErrCursorFieldNotFound) {
				t.Fatalf("CursorBy invalid field: %v", err)
			}
		}
		if cursorErrors != 1 {
			t.Fatalf("CursorBy invalid field error count: %d", cursorErrors)
		}
		if _, err := b.Increment(ctx, "num", 1, "unpaired"); !errors.Is(err, ErrIncrementColumns) {
			t.Fatalf("Increment error priority: %v", err)
		}
		log.check(t)
		assertCommentRows(t, dao, table, []crossDialectItemRow{{1, "one", 10}})
	})
	t.Run("Force", func(t *testing.T) {
		log := &commentSQLLog{}
		dao := open(t, integrationSQLComment, log.collect)
		setupCommentTable(t, dao, table)
		mustExec(t, dao, "INSERT INTO "+table+" (id, name, num) VALUES (1, 'one', 10)")
		log.calls = nil
		b := dao.Builder().Table(table).Force()
		want := commentCompiledCall(t, b, integrationSQLComment, func(q *Builder) (string, []any, error) { return q.ToUpdate(patch) }, "forced")
		if n, err := b.Update(ctx, patch); err != nil || n != 1 {
			t.Fatalf("Force Update: affected=%d err=%v", n, err)
		}
		log.check(t, want)
		assertCommentRows(t, dao, table, []crossDialectItemRow{{1, "forced", 10}})
		log.calls = nil
		want = commentCompiledCall(t, b, integrationSQLComment, (*Builder).ToDelete)
		if n, err := b.Delete(ctx); err != nil || n != 1 {
			t.Fatalf("Force Delete: affected=%d err=%v", n, err)
		}
		log.check(t, want)
		want = commentCompiledCall(t, b, integrationSQLComment, func(q *Builder) (string, []any, error) { return q.Limit(1).ToSelect() })
		var row crossDialectItemRow
		if err := b.First(ctx, &row); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("empty First: %v", err)
		}
		log.check(t, want) // 已执行但无行与编译错误不同，仍应回调。
		want = commentCompiledCall(t, b, integrationSQLComment, (*Builder).ToExists)
		if exists, err := b.Exists(ctx); err != nil || exists {
			t.Fatalf("empty Exists: %v %v", exists, err)
		}
		log.check(t, want)
	})
}

// crossDialectCommentRawAndSchema 锁死原始 DAO 三入口与 Schema（Tables/Columns/Indexes）的原文边界；Grammar 不读取注释。
func crossDialectCommentRawAndSchema(t *testing.T, open commentDAOOpener) {
	t.Helper()
	log := &commentSQLLog{}
	dao := open(t, integrationSQLComment, log.collect)
	ctx := context.Background()
	const table = "comment_raw_items"
	setupCommentTable(t, dao, table)
	log.calls = nil
	placeholder := "?"
	if _, pg := dao.grammar.(*PostgresGrammar); pg {
		placeholder = "$1"
	}
	query := "INSERT INTO " + table + " (id, name, num) VALUES (" + placeholder + ", 'manual', 7) /* caller:exec ? $1 */"
	result, err := dao.Exec(ctx, query, 1)
	if err != nil {
		t.Fatalf("raw Exec: %v", err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		t.Fatalf("raw affected=%d err=%v", n, err)
	}
	log.check(t, commentSQLCall{sql: query, args: []any{1}})
	for _, run := range []func(context.Context, string, ...any) (*sql.Rows, error){dao.Query, dao.QueryPrimary} {
		query = "SELECT num FROM " + table + " WHERE id = " + placeholder + " /* caller:query ? $1 */"
		rows, err := run(ctx, query, 1)
		if err != nil {
			t.Fatalf("raw query: %v", err)
		}
		assertCommentScalarRows(t, rows, 7)
		log.check(t, commentSQLCall{sql: query, args: []any{1}})
	}
	b := dao.Builder().Table(table).Where("id", "=", 1)
	plain, _, err := b.Clone().Comment("").ToSelect()
	if err != nil {
		t.Fatalf("plain compile: %v", err)
	}
	if got := dao.grammar.CompileSelect(b, b.columns); got != plain {
		t.Fatalf("direct Grammar: got %q want %q", got, plain)
	}
	log.check(t)
	inspector, err := dao.Schema()
	if err != nil {
		t.Fatalf("Schema: %v", err)
	}
	var tableSQL string
	var columnsCalls []commentSQLCall
	var indexesCalls []commentSQLCall
	switch dao.grammar.(type) {
	case *MySQLGrammar:
		tableSQL = "SELECT TABLE_NAME, IFNULL(TABLE_COMMENT, '') FROM information_schema.TABLES WHERE TABLE_SCHEMA = DATABASE() AND TABLE_TYPE = 'BASE TABLE' ORDER BY TABLE_NAME"
		columnsCalls = []commentSQLCall{{sql: "SELECT COLUMN_NAME, COLUMN_TYPE, IFNULL(COLUMN_COMMENT, ''), IS_NULLABLE, COLUMN_DEFAULT, IFNULL(COLUMN_KEY, ''), IFNULL(EXTRA, '') FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ? ORDER BY ORDINAL_POSITION", args: []any{table}}}
		indexesCalls = []commentSQLCall{{sql: "SELECT INDEX_NAME, COLUMN_NAME, SUB_PART, NON_UNIQUE FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ? ORDER BY INDEX_NAME, SEQ_IN_INDEX", args: []any{table}}}
	case *PostgresGrammar:
		tableSQL = "SELECT c.relname, COALESCE(obj_description(c.oid, 'pg_class'), '') FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace WHERE c.relkind = 'r' AND n.nspname = 'public' ORDER BY c.relname"
		columnsCalls = []commentSQLCall{{sql: "SELECT a.attname, format_type(a.atttypid, a.atttypmod), COALESCE(col_description(c.oid, a.attnum), ''), NOT (a.attnotnull OR (t.typtype = 'd' AND t.typnotnull)), pg_get_expr(d.adbin, d.adrelid), EXISTS (SELECT 1 FROM pg_catalog.pg_index ix WHERE ix.indrelid = c.oid AND ix.indisprimary AND a.attnum = ANY(ix.indkey)) FROM pg_catalog.pg_attribute a JOIN pg_catalog.pg_class c ON c.oid = a.attrelid JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace JOIN pg_catalog.pg_type t ON t.oid = a.atttypid LEFT JOIN pg_catalog.pg_attrdef d ON d.adrelid = c.oid AND d.adnum = a.attnum WHERE c.relname = $1 AND n.nspname = 'public' AND a.attnum > 0 AND NOT a.attisdropped ORDER BY a.attnum", args: []any{table}}}
		indexesCalls = []commentSQLCall{{sql: "SELECT i.relname, ix.indisunique, ix.indisprimary, a.attname, k.ord FROM pg_catalog.pg_index ix JOIN pg_catalog.pg_class c ON c.oid = ix.indrelid JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace JOIN pg_catalog.pg_class i ON i.oid = ix.indexrelid CROSS JOIN LATERAL unnest(ix.indkey) WITH ORDINALITY AS k(attnum, ord) LEFT JOIN pg_catalog.pg_attribute a ON a.attrelid = c.oid AND a.attnum = k.attnum WHERE n.nspname = 'public' AND c.relname = $1 AND k.ord <= ix.indnkeyatts ORDER BY i.relname, k.ord", args: []any{table}}}
	case *SQLiteGrammar:
		tableSQL = `SELECT "name", '' FROM "sqlite_master" WHERE "type" = 'table' AND lower(substr("name", 1, 7)) <> 'sqlite_' ORDER BY "name"`
		// 两段式：先 table_info，再为 rowid 别名判定发一次 index_list
		columnsCalls = []commentSQLCall{
			{sql: `PRAGMA table_info("comment_raw_items")`},
			{sql: `PRAGMA index_list("comment_raw_items")`},
		}
		// 两段式：先 table_info 合成主键行，再 index_list；该表无二级索引故不再发 index_info
		indexesCalls = []commentSQLCall{
			{sql: `PRAGMA table_info("comment_raw_items")`},
			{sql: `PRAGMA index_list("comment_raw_items")`},
		}
	}
	tables, err := inspector.Tables(ctx)
	if err != nil {
		t.Fatalf("Schema.Tables: %v", err)
	}
	found := false
	for _, item := range tables {
		if item.Name == table {
			found = true
		}
	}
	if !found {
		t.Fatalf("Schema.Tables omitted isolated table: %#v", tables)
	}
	log.check(t, commentSQLCall{sql: tableSQL})
	columns, err := inspector.Columns(ctx, table)
	if err != nil {
		t.Fatalf("Schema.Columns: %v", err)
	}
	var names []string
	for _, column := range columns {
		names = append(names, column.Name)
	}
	if !reflect.DeepEqual(names, []string{"id", "name", "num"}) {
		t.Fatalf("Schema.Columns names: %#v", names)
	}
	log.check(t, columnsCalls...)
	// Indexes 同样走原始 DAO 查询，不追加注释：此处锁死其实际执行的 SQL 与调用次数
	indexes, err := inspector.Indexes(ctx, table)
	if err != nil {
		t.Fatalf("Schema.Indexes: %v", err)
	}
	if len(indexes) == 0 {
		t.Fatalf("Schema.Indexes 应至少返回主键索引: %#v", indexes)
	}
	log.check(t, indexesCalls...)
}

// assertCommentScalarRows 处理所有 rows I/O 错误，验证恰好一行一个常量。
// crossDialectTestCompileRawExec 验证「自产自销」不变量：本方言 Builder 编译出的 SQL + args
// 交给本方言的 CompileRaw，产物不再残留本方言占位符、可直接无参执行，
// 且含引号、反斜杠与多字节的值经字面量往返无损。
func crossDialectTestCompileRawExec(t *testing.T, dao *DBDao) {
	ctx := context.Background()
	const table = "cross_dialect_compile_raw"
	crossDialectDrop(t, dao, table)
	crossDialectExec(t, dao, `CREATE TABLE cross_dialect_compile_raw (id INTEGER PRIMARY KEY, num INTEGER, label VARCHAR(64))`)

	const label = `O'Brien \ 中文`
	type row struct {
		ID    int    `db:"id"`
		Num   int    `db:"num"`
		Label string `db:"label"`
	}
	insertSQL, insertArgs, err := dao.Builder().Table(table).ToInsert(row{ID: 1, Num: 2, Label: label})
	if err != nil {
		t.Fatalf("ToInsert: %v", err)
	}
	completeInsert, err := dao.Grammar().CompileRaw(insertSQL, insertArgs)
	if err != nil {
		t.Fatalf("CompileRaw 编译自己的产物失败: sql=%s args=%#v err=%v", insertSQL, insertArgs, err)
	}
	assertNoOwnPlaceholder(t, dao, completeInsert)
	// 目标用法：拿着这一条 SQL 直接执行，不传任何参数。
	result, err := dao.Exec(ctx, completeInsert)
	if err != nil {
		t.Fatalf("无参执行内联产物失败: sql=%s err=%v", completeInsert, err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		t.Fatalf("affected=%d err=%v，应为 1", n, err)
	}

	selectSQL, selectArgs, err := dao.Builder().Table(table).Select("num", "label").Where("id", "=", 1).ToSelect()
	if err != nil {
		t.Fatalf("ToSelect: %v", err)
	}
	completeSelect, err := dao.Grammar().CompileRaw(selectSQL, selectArgs)
	if err != nil {
		t.Fatalf("CompileRaw 编译自己的产物失败: sql=%s args=%#v err=%v", selectSQL, selectArgs, err)
	}
	assertNoOwnPlaceholder(t, dao, completeSelect)
	rows, err := dao.Query(ctx, completeSelect)
	if err != nil {
		t.Fatalf("无参执行内联产物失败: sql=%s err=%v", completeSelect, err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			t.Errorf("close rows: %v", err)
		}
	}()
	if !rows.Next() {
		t.Fatalf("未读到写入行: %v", rows.Err())
	}
	var num int
	var gotLabel string
	if err := rows.Scan(&num, &gotLabel); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if num != 2 {
		t.Errorf("num 应为 2，实际 %d", num)
	}
	if gotLabel != label {
		t.Errorf("label 往返不一致：got %q，want %q", gotLabel, label)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows 迭代错误: %v", err)
	}
}

// TestScanParityCorpusDialectKeys 防止语料里的方言键写错导致用例静默不跑：
// dialectSQL/byDialect 的键必须是已知方言名（键写错时该用例会在所有方言下被跳过，覆盖率凭空消失）。
func TestScanParityCorpusDialectKeys(t *testing.T) {
	valid := map[string]bool{"MySQL": true, "PostgreSQL": true, "SQLite": true}
	for _, tc := range scanParityCases() {
		for dialect := range tc.dialectSQL {
			if !valid[dialect] {
				t.Errorf("一致性语料 %q 的 dialectSQL 含未知方言键 %q", tc.name, dialect)
			}
		}
	}
	for _, tc := range rawLiteralExecCases() {
		for dialect := range tc.byDialect {
			if !valid[dialect] {
				t.Errorf("内联语料 %q 的 byDialect 含未知方言键 %q", tc.name, dialect)
			}
		}
	}
}

// assertNoOwnPlaceholder 断言内联产物不再残留本方言的占位符形态：
// PostgreSQL 为 $N（按编号边界判定），MySQL/SQLite 为 ?。
// 前提：调用方内联的值不含 "?"——含 ? 的值与残留占位符无法区分，这类用例不能走本断言。
func assertNoOwnPlaceholder(t *testing.T, dao *DBDao, sqlStr string) {
	t.Helper()
	if _, pg := dao.grammar.(*PostgresGrammar); pg {
		if containsNumberedPlaceholder(sqlStr) {
			t.Errorf("PostgreSQL 内联产物不应残留 $N 占位符: %s", sqlStr)
		}
		return
	}
	if strings.Contains(sqlStr, "?") {
		t.Errorf("%T 内联产物不应残留 ? 占位符: %s", dao.grammar, sqlStr)
	}
}

func assertCommentScalarRows(t *testing.T, rows *sql.Rows, want int) {
	t.Helper()
	defer func() {
		if err := rows.Close(); err != nil {
			t.Errorf("close rows: %v", err)
		}
	}()
	if !rows.Next() {
		t.Fatalf("missing scalar row: %v", rows.Err())
	}
	var got int
	if err := rows.Scan(&got); err != nil {
		t.Fatalf("scan scalar: %v", err)
	}
	if got != want {
		t.Fatalf("scalar: got %d want %d", got, want)
	}
	if rows.Next() {
		t.Fatal("unexpected extra scalar row")
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate scalar: %v", err)
	}
}

// crossDialectCommentSafety 每个输入独立建连，只运行常量 SELECT；同一输入的直接/预编译执行为完整流程。
// 两种执行方式均保留真实绑定，禁止触碰业务表。
func crossDialectCommentSafety(t *testing.T, open commentDAOOpener) {
	t.Helper()
	ctx := context.Background()
	for _, tc := range []struct{ name, input, cleaned string }{
		{"overlap", "**// + 41 -- ", "+ 41 --"},
		{"nested", "a /* b", "a    b"},
		{"executable", "/*! + 41 */", "! + 41"},
		{"hint", "/*+ hint */", "+ hint"},
		{"controls", "a\x00b\r\nc\t\x1b\x7f\u0085d", "a b  c    d"},
		{"bindings", "普通中文 trace:? $1 ' \" ; / \\", "普通中文 trace:? $1 ' \" ;"},
		{"slash path", "svc:/api/v1 'q'", "svc: api v1 'q'"},
		{"backslash path", "C:\\svc\\api 'q'", "C: svc api 'q'"},
		{"invalid UTF8", "a\xffb", "a\ufffdb"},
		{"bounded", strings.Repeat("界", 300), strings.Repeat("界", 255)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := &commentSQLLog{}
			dao := open(t, integrationSQLComment, log.collect)
			placeholder := "?"
			if _, pg := dao.grammar.(*PostgresGrammar); pg {
				placeholder = "$1"
			}
			base := "SELECT " + placeholder + " + 0"
			// 与 Builder 最终编译出口共用追加函数，但执行的 SQL 仅含常量，避免用表证明安全性。
			query := dao.Builder().Comment(tc.input).appendSQLComment(base)
			want := base + " /* " + tc.cleaned + " */"
			if query != want {
				t.Fatalf("safe SQL: got %q want %q", query, want)
			}
			args := []any{1}
			rows, err := dao.Query(ctx, query, args...)
			if err != nil {
				t.Fatalf("direct constant SELECT: %v", err)
			}
			assertCommentScalarRows(t, rows, 1)
			log.check(t, commentSQLCall{sql: want, args: args})
			stmt, err := dao.Pool().PickWriteDB().PrepareContext(ctx, query)
			if err != nil {
				t.Fatalf("prepare constant SELECT: %v", err)
			}
			defer func() {
				if err := stmt.Close(); err != nil {
					t.Errorf("close statement: %v", err)
				}
			}()
			rows, err = stmt.QueryContext(ctx, args...)
			if err != nil {
				t.Fatalf("prepared constant SELECT: %v", err)
			}
			assertCommentScalarRows(t, rows, 1)
			if !reflect.DeepEqual(args, []any{1}) {
				t.Fatalf("mutated binding: %#v", args)
			}
			log.check(t) // 直接 sql.Stmt 不经过 DAO 回调。
		})
	}
}

// crossDialectCommentTransactions 回滚/提交各自独立建连建表，执行完整的读路由→事务→读回流程。
// 从库选择计数证明 Primary/事务绕过读路由；每次读取使用新的零值接收变量并比较完整行，避免旧值掩盖未扫描。
func crossDialectCommentTransactions(t *testing.T, open commentDAOOpener) {
	t.Helper()
	ctx := context.Background()
	const table = "comment_tx_items"
	for _, tc := range []struct {
		name   string
		commit bool
	}{{"rollback", false}, {"commit", true}} {
		t.Run(tc.name, func(t *testing.T) {
			log := &commentSQLLog{}
			dao := open(t, integrationSQLComment, log.collect)
			setupCommentTable(t, dao, table)
			mustExec(t, dao, "INSERT INTO "+table+" (id, name, num) VALUES (1, 'one', 10)")
			strategy := &RoundRobinStrategy{}
			dao.pool.slaveStrategy = strategy
			log.calls = nil
			base := dao.Builder().Table(table).Where("id", 1)
			original := crossDialectItemRow{1, "one", 10}
			updated := crossDialectItemRow{1, "transaction", 10}
			var readRow crossDialectItemRow
			want := commentCompiledCall(t, base, integrationSQLComment, func(q *Builder) (string, []any, error) { return q.Limit(1).ToSelect() }, 1)
			if err := base.First(ctx, &readRow); err != nil || readRow != original {
				t.Fatalf("read route: row=%#v want=%#v err=%v", readRow, original, err)
			}
			if strategy.counter.Load() != 1 {
				t.Fatal("unmarked read did not select replica")
			}
			log.check(t, want)
			var primaryRow crossDialectItemRow
			if err := base.Clone().Primary().First(ctx, &primaryRow); err != nil || primaryRow != original {
				t.Fatalf("primary route: row=%#v want=%#v err=%v", primaryRow, original, err)
			}
			if strategy.counter.Load() != 1 {
				t.Fatal("Primary selected replica")
			}
			log.check(t, want)
			rollback := errors.New("comment transaction rollback")
			var tx *sql.Tx
			err := dao.Transaction(ctx, func(txCtx context.Context) error {
				tx = txFromCtx(txCtx)
				n, err := base.Update(txCtx, crossDialectUUpd{Name: "transaction"})
				if err != nil || n != 1 {
					return fmt.Errorf("transaction Update: n=%d err=%v", n, err)
				}
				return dao.Transaction(txCtx, func(nested context.Context) error {
					if txFromCtx(nested) != tx {
						return errors.New("nested transaction lost original tx")
					}
					var txRow crossDialectItemRow
					if err := base.First(nested, &txRow); err != nil {
						return err
					}
					if txRow != updated {
						return fmt.Errorf("transaction read own write: row=%#v want=%#v", txRow, updated)
					}
					if !tc.commit {
						return rollback
					}
					return nil
				})
			})
			if (!tc.commit && !errors.Is(err, rollback)) || (tc.commit && err != nil) {
				t.Fatalf("transaction commit=%v err=%v", tc.commit, err)
			}
			if tx == nil {
				t.Fatal("missing transaction")
			}
			for i, call := range log.calls {
				if call.tx != tx {
					t.Errorf("callback %d lost transaction context", i)
				}
			}
			if strategy.counter.Load() != 1 {
				t.Fatal("transaction selected replica")
			}
			update := commentCompiledCall(t, base, integrationSQLComment, func(q *Builder) (string, []any, error) { return q.ToUpdate(crossDialectUUpd{Name: "transaction"}) }, "transaction", 1)
			log.check(t, update, want)
			var postRow crossDialectItemRow
			if err := base.Clone().Primary().First(ctx, &postRow); err != nil {
				t.Fatalf("post transaction read: %v", err)
			}
			expected := original
			if tc.commit {
				expected = updated
			}
			if postRow != expected {
				t.Fatalf("commit=%v read=%#v want=%#v", tc.commit, postRow, expected)
			}
			log.check(t, want)
		})
	}
}

// crossDialectExec 执行 DDL/DML，失败则 Fatal。
func crossDialectExec(t *testing.T, dao *DBDao, query string, args ...any) {
	t.Helper()
	if _, err := dao.Exec(context.Background(), query, args...); err != nil {
		t.Fatalf("exec failed: %s\nerror: %v", query, err)
	}
}

// crossDialectDrop 清理上一轮运行残留的表（MySQL/PostgreSQL 为持久库），三方言通用。
func crossDialectDrop(t *testing.T, dao *DBDao, tables ...string) {
	t.Helper()
	for _, tb := range tables {
		if _, err := dao.Exec(context.Background(), "DROP TABLE IF EXISTS "+tb); err != nil {
			t.Fatalf("drop table %s failed: %v", tb, err)
		}
	}
}

type crossDialectRow struct {
	ID int64 `db:"id"`
}

type crossDialectItemRow struct {
	ID   int64  `db:"id"`
	Name string `db:"name"`
	Num  int64  `db:"num"`
}

// crossDialectSetupScanTable 创建 cross_dialect_scan 表并插入两行（name 为文本列，用于类型不匹配扫描错误）。
func crossDialectSetupScanTable(t *testing.T, dao *DBDao) {
	t.Helper()
	crossDialectDrop(t, dao, "cross_dialect_scan")
	crossDialectExec(t, dao, `CREATE TABLE cross_dialect_scan (id INTEGER PRIMARY KEY, name TEXT, num INTEGER)`)
	crossDialectExec(t, dao, `INSERT INTO cross_dialect_scan (id, name, num) VALUES (1, 'abc', 10), (2, 'def', 20)`)
}

// crossDialectTestQueryErrorsOnMissingTable 覆盖各终端方法在执行期遇到不存在表时
// 把数据库错误上报给调用方的分支（query/exec 错误路径）。
func crossDialectTestQueryErrorsOnMissingTable(t *testing.T, dao *DBDao) {
	ctx := context.Background()

	var r crossDialectRow
	if err := dao.Builder().Table(crossDialectMissingTable).First(ctx, &r); err == nil {
		t.Fatal("First 查询不存在的表应报错")
	}
	var rows []crossDialectRow
	if err := dao.Builder().Table(crossDialectMissingTable).Find(ctx, &rows); err == nil {
		t.Fatal("Find 查询不存在的表应报错")
	}
	var ids []int64
	if err := dao.Builder().Table(crossDialectMissingTable).Pluck(ctx, &ids, "id"); err == nil {
		t.Fatal("Pluck 查询不存在的表应报错")
	}
	pairs := map[int64]string{}
	if err := dao.Builder().Table(crossDialectMissingTable).PluckMap(ctx, &pairs, "id", "name"); err == nil {
		t.Fatal("PluckMap 查询不存在的表应报错")
	}
	keyBy := map[int64]crossDialectRow{}
	if err := dao.Builder().Table(crossDialectMissingTable).KeyBy(ctx, &keyBy, "id"); err == nil {
		t.Fatal("KeyBy 查询不存在的表应报错")
	}
	if _, err := dao.Builder().Table(crossDialectMissingTable).Count(ctx); err == nil {
		t.Fatal("Count 查询不存在的表应报错")
	}
	if _, err := dao.Builder().Table(crossDialectMissingTable).Paginate(ctx, &rows); err == nil {
		t.Fatal("Paginate 查询不存在的表应报错")
	}
	if _, err := dao.Builder().Table(crossDialectMissingTable).Exists(ctx); err == nil {
		t.Fatal("Exists 查询不存在的表应报错")
	}
	if _, err := dao.Builder().Table(crossDialectMissingTable).Max(ctx, "id"); err == nil {
		t.Fatal("Max 查询不存在的表应报错")
	}
	var v int64
	if err := dao.Builder().Table(crossDialectMissingTable).Select("id").Value(ctx, &v); err == nil {
		t.Fatal("Value 查询不存在的表应报错")
	}
	var curErr error
	for err := range dao.Builder().Table(crossDialectMissingTable).Cursor(ctx, &r) {
		curErr = err
	}
	if curErr == nil {
		t.Fatal("Cursor 查询不存在的表应报错")
	}
	curErr = nil
	for err := range dao.Builder().Table(crossDialectMissingTable).CursorBy(ctx, &r, 10, "id") {
		curErr = err
	}
	if curErr == nil {
		t.Fatal("CursorBy 查询不存在的表应报错")
	}
}

// crossDialectTestPluckScanErrors 覆盖 Pluck/PluckMap/KeyBy 三种 map/切片目标下
// 扫描类型不匹配的错误分支。
func crossDialectTestPluckScanErrors(t *testing.T, dao *DBDao) {
	ctx := context.Background()
	crossDialectSetupScanTable(t, dao)

	// Pluck：文本列 'abc' 扫描进 int64 失败
	var ids []int64
	if err := dao.Builder().Table("cross_dialect_scan").Pluck(ctx, &ids, "name"); !errors.Is(err, ErrScanConvert) {
		t.Fatalf("Pluck 扫描文本列到 int64 应报 ErrScanConvert，实际 %v", err)
	}

	// PluckMap：键列类型不匹配（文本列 'abc' 扫描进 int64 键）
	m := map[int64]int64{}
	if err := dao.Builder().Table("cross_dialect_scan").PluckMap(ctx, &m, "name", "id"); !errors.Is(err, ErrScanConvert) {
		t.Fatalf("PluckMap 扫描文本列到 int64 键应报 ErrScanConvert，实际 %v", err)
	}

	// KeyBy：结构体字段类型与列类型不匹配
	type badKeyBy struct {
		Name int64 `db:"name"`
	}
	kb := map[int64]badKeyBy{}
	if err := dao.Builder().Table("cross_dialect_scan").KeyBy(ctx, &kb, "id"); !errors.Is(err, ErrScanConvert) {
		t.Fatalf("KeyBy 扫描文本列到 int64 应报 ErrScanConvert，实际 %v", err)
	}
}

type crossDialectBadScanRow struct {
	ID   int64 `db:"id"`
	Name int64 `db:"name"`
}

// crossDialectTestPaginateErrorContract 锁定 DOC-14 的返回值契约：只有 `(total, nil)` 时
// total 与 dest 才有效。COUNT 失败、数据 SQL 执行失败、扫描失败三类错误路径只断言错误本身，
// 不断言 total/dest——实现可能带回 0，也可能带回已算出的总数，那是实现细节而非契约。
// 数据 SQL 编译失败只有部分方言存在可达触发点（SQLite 锁、PG UNION+锁），见各方言查询测试文件。
func crossDialectTestPaginateErrorContract(t *testing.T, dao *DBDao) {
	ctx := context.Background()
	crossDialectSetupScanTable(t, dao)

	// COUNT 失败：表不存在
	var rows []crossDialectItemRow
	if _, err := dao.Builder().Table(crossDialectMissingTable).Paginate(ctx, &rows); err == nil {
		t.Fatal("COUNT 失败应上报错误")
	}

	// 数据 SQL 执行失败：ToCount 把投影换成 COUNT(*)，非法 Raw 投影只在数据查询时才报语法错误
	if _, err := dao.Builder().Table("cross_dialect_scan").SelectRaw("missing(").Paginate(ctx, &rows); err == nil {
		t.Fatal("数据 SQL 执行失败应上报错误")
	}

	// 扫描失败：文本列 'abc' 扫入 int64 字段
	var bad []crossDialectBadScanRow
	if _, err := dao.Builder().Table("cross_dialect_scan").Paginate(ctx, &bad); !errors.Is(err, ErrScanConvert) {
		t.Fatalf("扫描失败应报 ErrScanConvert，实际 %v", err)
	}

	// 对照：成功路径 total 与 dest 均有效
	var ok []crossDialectItemRow
	total, err := dao.Builder().Table("cross_dialect_scan").ForPage(1, 1).Paginate(ctx, &ok)
	if err != nil {
		t.Fatalf("Paginate 成功路径报错: %v", err)
	}
	if total != 2 || len(ok) != 1 || ok[0].ID != 1 {
		t.Fatalf("成功路径: total=%d rows=%+v，want total=2 且首行 id=1", total, ok)
	}
}

// crossDialectTestCursorScanErrors 覆盖 Cursor 与 CursorBy 的行扫描错误分支。
func crossDialectTestCursorScanErrors(t *testing.T, dao *DBDao) {
	ctx := context.Background()
	crossDialectSetupScanTable(t, dao)

	var r crossDialectBadScanRow
	var got error
	for err := range dao.Builder().Table("cross_dialect_scan").OrderBy("id", "ASC").Cursor(ctx, &r) {
		got = err
	}
	if !errors.Is(got, ErrScanConvert) {
		t.Fatalf("Cursor 扫描类型不匹配应报 ErrScanConvert，实际 %v", got)
	}

	got = nil
	for err := range dao.Builder().Table("cross_dialect_scan").CursorBy(ctx, &r, 10, "id") {
		got = err
	}
	if !errors.Is(got, ErrScanConvert) {
		t.Fatalf("CursorBy 扫描类型不匹配应报 ErrScanConvert，实际 %v", got)
	}
}

// crossDialectTestCursorByFieldNameFallback 覆盖 CursorBy 游标列按字段名兜底的匹配与安全边界：
// 导出且未被 db:"-" 排除的字段仍可兜底；未导出或 db:"-" 字段必须在执行查询前返回
// ErrCursorFieldNotFound，不能 panic 或用零值游标反复读取同一批。
func crossDialectTestCursorByFieldNameFallback(t *testing.T, dao *DBDao) {
	crossDialectSetupScanTable(t, dao)

	t.Run("exported_fallback", func(t *testing.T) {
		// RowID 的 db 标签为 id：toSnakeCase("RowID")="row_id" 查不到，
		// 字段名兜底匹配成功。SQLite 的 "RowID" 是 rowid 别名，查询成功；
		// MySQL/PostgreSQL 没有该列，必须报各自方言的缺列错误。
		type fbRow struct {
			RowID int64 `db:"id"`
		}
		var r fbRow
		var got error
		count := 0
		for err := range dao.Builder().Table("cross_dialect_scan").CursorBy(context.Background(), &r, 10, "RowID") {
			got = err
			count++
		}
		if count == 0 {
			t.Fatal("字段名兜底匹配后应继续执行查询")
		}
		if errors.Is(got, ErrCursorFieldNotFound) {
			t.Fatalf("导出字段的兜底匹配不应报 ErrCursorFieldNotFound: %v", got)
		}
		var wantSubstring string
		switch dialectNameOf(t, dao) {
		case "SQLite":
			if got != nil {
				t.Fatalf("SQLite 的 RowID 查询应成功，实际 %v", got)
			}
			return
		case "MySQL":
			wantSubstring = "unknown column"
		case "PostgreSQL":
			wantSubstring = "does not exist"
		default:
			t.Fatalf("未覆盖的方言: %s", dialectNameOf(t, dao))
		}
		if got == nil || !strings.Contains(strings.ToLower(got.Error()), wantSubstring) {
			t.Fatalf("字段名兜底错误应包含 %q，实际 %v", wantSubstring, got)
		}
	})

	t.Run("unexported_rejected", func(t *testing.T) {
		type hiddenRow struct {
			id   int64  `db:"id"`
			Name string `db:"name"`
		}
		var r hiddenRow
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		var got error
		for err := range dao.Builder().Table("cross_dialect_scan").CursorBy(ctx, &r, 10, "id") {
			got = err
		}
		if !errors.Is(got, ErrCursorFieldNotFound) {
			t.Fatalf("未导出字段作为游标应报 ErrCursorFieldNotFound，实际 %v", got)
		}
	})

	t.Run("db_tag_skipped_rejected", func(t *testing.T) {
		type skippedRow struct {
			ID   int64  `db:"-"`
			Name string `db:"name"`
		}
		var r skippedRow
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		var got error
		for err := range dao.Builder().Table("cross_dialect_scan").CursorBy(ctx, &r, 10, "ID") {
			got = err
		}
		if !errors.Is(got, ErrCursorFieldNotFound) {
			t.Fatalf("db:\"-\" 字段作为游标应报 ErrCursorFieldNotFound，实际 %v", got)
		}
	})
}

// crossDialectTestCursorByOrGrouping 锁定 DOC-08：CursorBy 追加游标条件前必须把顶层 OR 整体括号化。
// 不分组时 "kind = ? OR keep = ? AND id > ?" 的游标条件只约束最后一个 OR 分支，
// 首批之前的行会被反复取回（实测无限重复同一行）。这里覆盖顶层 OR、嵌套 OR、
// OR+AND 混合与 AND-only 四种形态 × 升降序，断言每行只产出一次且迭代能终止。
func crossDialectTestCursorByOrGrouping(t *testing.T, dao *DBDao) {
	ctx := context.Background()
	crossDialectDrop(t, dao, "cross_dialect_cursor_or")
	crossDialectExec(t, dao, `CREATE TABLE cross_dialect_cursor_or (id INTEGER PRIMARY KEY, kind TEXT, keep INTEGER)`)
	crossDialectExec(t, dao, `INSERT INTO cross_dialect_cursor_or (id, kind, keep) VALUES
		(1, 'a', 1), (2, 'b', 1), (3, 'c', 1), (4, 'a', 0), (5, 'b', 0), (6, 'c', 0)`)

	cases := []struct {
		name    string
		setup   func(*Builder) *Builder
		wantAsc []int64
	}{
		{
			name:    "TopLevelOr",
			setup:   func(b *Builder) *Builder { return b.Where("kind", "=", "a").OrWhere("kind", "=", "b") },
			wantAsc: []int64{1, 2, 4, 5},
		},
		{
			name: "NestedOr",
			setup: func(b *Builder) *Builder {
				return b.Where("keep", "=", 1).WhereNested(func(q *Builder) {
					q.Where("kind", "=", "a").OrWhere("kind", "=", "b")
				})
			},
			wantAsc: []int64{1, 2},
		},
		{
			// SQL 优先级：kind='a' OR (kind='b' AND keep=1)；分组只加外层括号，不改变原优先级
			name: "OrAndMixed",
			setup: func(b *Builder) *Builder {
				return b.Where("kind", "=", "a").OrWhere("kind", "=", "b").Where("keep", "=", 1)
			},
			wantAsc: []int64{1, 2, 4},
		},
		{
			name:    "AndOnly",
			setup:   func(b *Builder) *Builder { return b.Where("keep", "=", 1).Where("id", "<", 6) },
			wantAsc: []int64{1, 2, 3},
		},
	}
	for _, tc := range cases {
		for _, desc := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s_desc%v", tc.name, desc), func(t *testing.T) {
				want := make([]int64, len(tc.wantAsc))
				for i, id := range tc.wantAsc {
					if desc {
						want[len(want)-1-i] = id
					} else {
						want[i] = id
					}
				}
				var row crossDialectRow
				var got []int64
				b := tc.setup(dao.Builder().Table("cross_dialect_cursor_or").Select("id"))
				for err := range b.CursorBy(ctx, &row, 2, "id", desc) {
					if err != nil {
						t.Fatalf("CursorBy error: %v", err)
					}
					got = append(got, row.ID)
					if len(got) > 100 {
						t.Fatalf("CursorBy 未终止（游标条件被 OR 旁路），已取回 %v", got)
					}
				}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("ids = %v, want %v（每行只产出一次）", got, want)
				}
			})
		}
	}
}

// crossDialectTestIncrementDecrement 覆盖 Increment/Decrement 的正常路径
// （含多列 IncrementEach）与执行期错误分支。
func crossDialectTestIncrementDecrement(t *testing.T, dao *DBDao) {
	ctx := context.Background()
	crossDialectDrop(t, dao, "cross_dialect_counter")
	crossDialectExec(t, dao, `CREATE TABLE cross_dialect_counter (id INTEGER PRIMARY KEY, wallet INTEGER, level INTEGER)`)
	crossDialectExec(t, dao, `INSERT INTO cross_dialect_counter (id, wallet, level) VALUES (1, 100, 1)`)

	affected, err := dao.Builder().Table("cross_dialect_counter").Where("id", "=", 1).
		Increment(ctx, "wallet", 50, "level", 2)
	if err != nil || affected != 1 {
		t.Fatalf("Increment 多列自增失败: affected=%d err=%v", affected, err)
	}
	var wallet int64
	if err := dao.Builder().Table("cross_dialect_counter").Select("wallet").Where("id", "=", 1).Value(ctx, &wallet); err != nil {
		t.Fatalf("查询自增结果失败: %v", err)
	}
	if wallet != 150 {
		t.Fatalf("wallet 应为 150，实际 %d", wallet)
	}
	// 多列自增的第二列必须一并验证，否则只自增首列的缺陷不会被发现。
	var level int64
	if err := dao.Builder().Table("cross_dialect_counter").Select("level").Where("id", "=", 1).Value(ctx, &level); err != nil {
		t.Fatalf("查询多列自增的 level 失败: %v", err)
	}
	if level != 3 {
		t.Fatalf("level 应为 3（1+2），实际 %d", level)
	}

	affected, err = dao.Builder().Table("cross_dialect_counter").Where("id", "=", 1).Decrement(ctx, "wallet", 30)
	if err != nil || affected != 1 {
		t.Fatalf("Decrement 失败: affected=%d err=%v", affected, err)
	}
	if err := dao.Builder().Table("cross_dialect_counter").Select("wallet").Where("id", "=", 1).Value(ctx, &wallet); err != nil {
		t.Fatalf("查询自减结果失败: %v", err)
	}
	if wallet != 120 {
		t.Fatalf("wallet 应为 120，实际 %d", wallet)
	}

	if _, err := dao.Builder().Table(crossDialectMissingTable).Where("id", "=", 1).Increment(ctx, "wallet", 1); err == nil {
		t.Fatal("Increment 不存在的表应报错")
	}
	if _, err := dao.Builder().Table(crossDialectMissingTable).Where("id", "=", 1).Decrement(ctx, "wallet", 1); err == nil {
		t.Fatal("Decrement 不存在的表应报错")
	}
}

// crossDialectTestLeftJoinWriteGuard 验证 LEFT JOIN 不能授权全表写，INNER JOIN 仍只影响匹配行。
func crossDialectTestLeftJoinWriteGuard(t *testing.T, dao *DBDao) {
	t.Helper()
	ctx := context.Background()
	const usersTable = "cross_dialect_left_guard_users"
	const matchesTable = "cross_dialect_left_guard_matches"
	crossDialectDrop(t, dao, matchesTable, usersTable)
	t.Cleanup(func() { crossDialectDrop(t, dao, matchesTable, usersTable) })
	setup := func(t *testing.T) {
		t.Helper()
		crossDialectDrop(t, dao, matchesTable, usersTable)
		crossDialectExec(t, dao, `CREATE TABLE `+usersTable+` (id INTEGER PRIMARY KEY, name TEXT, num INTEGER)`)
		crossDialectExec(t, dao, `INSERT INTO `+usersTable+` (id, name, num) VALUES (1, 'matched', 10), (2, 'unmatched', 20)`)
		crossDialectExec(t, dao, `CREATE TABLE `+matchesTable+` (id INTEGER PRIMARY KEY, user_id INTEGER)`)
		crossDialectExec(t, dao, `INSERT INTO `+matchesTable+` (id, user_id) VALUES (1, 1)`)
	}
	leftJoin := func() *Builder {
		return dao.Builder().Table(usersTable).
			LeftJoin(matchesTable, usersTable+".id", "=", matchesTable+".user_id")
	}
	patch := crossDialectUUpd{Name: "changed"}
	type guardCase struct {
		name string
		run  func() (int64, error)
		want error
	}
	tests := []guardCase{
		{"update", func() (int64, error) { return leftJoin().Update(ctx, patch) }, ErrUpdateWithoutWhere},
		{"delete_join", func() (int64, error) { return leftJoin().DeleteJoin(ctx) }, ErrDeleteWithoutWhere},
	}
	if _, ok := dao.grammar.(*MySQLGrammar); ok {
		tests = append(tests,
			guardCase{"increment", func() (int64, error) { return leftJoin().Increment(ctx, "num", 1) }, ErrUpdateWithoutWhere},
			guardCase{"decrement", func() (int64, error) { return leftJoin().Decrement(ctx, "num", 1) }, ErrUpdateWithoutWhere},
		)
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			setup(t)
			affected, err := tc.run()
			if affected != 0 || !errors.Is(err, tc.want) {
				t.Fatalf("LEFT JOIN 写保护: affected=%d err=%v want=%v", affected, err, tc.want)
			}
			assertCommentRows(t, dao, usersTable, []crossDialectItemRow{{1, "matched", 10}, {2, "unmatched", 20}})
		})
	}

	setup(t)
	innerJoin := func() *Builder {
		return dao.Builder().Table(usersTable).
			Join(matchesTable, usersTable+".id", "=", matchesTable+".user_id")
	}
	if affected, err := innerJoin().Update(ctx, patch); err != nil || affected != 1 {
		t.Fatalf("INNER JOIN Update: affected=%d err=%v", affected, err)
	}
	assertCommentRows(t, dao, usersTable, []crossDialectItemRow{{1, "changed", 10}, {2, "unmatched", 20}})
	if affected, err := innerJoin().DeleteJoin(ctx); err != nil || affected != 1 {
		t.Fatalf("INNER JOIN DeleteJoin: affected=%d err=%v", affected, err)
	}
	assertCommentRows(t, dao, usersTable, []crossDialectItemRow{{2, "unmatched", 20}})
}

// crossDialectTestInsertUsing 覆盖 InsertUsing/InsertOrIgnoreUsing 的正常路径与执行期错误分支。
func crossDialectTestInsertUsing(t *testing.T, dao *DBDao) {
	ctx := context.Background()
	crossDialectDrop(t, dao, "cross_dialect_dst", "cross_dialect_src")
	crossDialectExec(t, dao, `CREATE TABLE cross_dialect_src (id INTEGER PRIMARY KEY, name TEXT)`)
	crossDialectExec(t, dao, `INSERT INTO cross_dialect_src (id, name) VALUES (1, 'a'), (2, 'b')`)
	crossDialectExec(t, dao, `CREATE TABLE cross_dialect_dst (name TEXT)`)

	affected, err := dao.Builder().Table("cross_dialect_dst").InsertUsing(ctx, []string{"name"}, func(sub *Builder) {
		sub.Table("cross_dialect_src").Select("name")
	})
	if err != nil || affected != 2 {
		t.Fatalf("InsertUsing 失败: affected=%d err=%v", affected, err)
	}
	n, err := dao.Builder().Table("cross_dialect_dst").Count(ctx)
	if err != nil || n != 2 {
		t.Fatalf("InsertUsing 后行数应为 2，实际 %d, err=%v", n, err)
	}
	// 仅比对行数无法发现列映射错误或写入空值，需回查具体值。
	var names []string
	if err := dao.Builder().Table("cross_dialect_dst").OrderBy("name").Pluck(ctx, &names, "name"); err != nil {
		t.Fatalf("回查 InsertUsing 写入值失败: %v", err)
	}
	if len(names) != 2 || names[0] != "a" || names[1] != "b" {
		t.Fatalf("InsertUsing 写入值应为 [a b]，实际 %v", names)
	}

	affected, err = dao.Builder().Table("cross_dialect_dst").InsertOrIgnoreUsing(ctx, []string{"name"}, func(sub *Builder) {
		sub.Table("cross_dialect_src").Select("name")
	})
	if err != nil || affected != 2 {
		t.Fatalf("InsertOrIgnoreUsing 失败: affected=%d err=%v", affected, err)
	}

	if _, err := dao.Builder().Table(crossDialectMissingTable).InsertUsing(ctx, []string{"name"}, func(sub *Builder) {
		sub.Table("cross_dialect_src").Select("name")
	}); err == nil {
		t.Fatal("InsertUsing 目标表不存在应报错")
	}
	if _, err := dao.Builder().Table(crossDialectMissingTable).InsertOrIgnoreUsing(ctx, []string{"name"}, func(sub *Builder) {
		sub.Table("cross_dialect_src").Select("name")
	}); err == nil {
		t.Fatal("InsertOrIgnoreUsing 目标表不存在应报错")
	}
}

// crossDialectTestBatchInsertAndExpressionValue 覆盖多行批量插入（VALUES 分隔符分支）
// 与 struct 字段值为 Expression 时的内联编译分支。
func crossDialectTestBatchInsertAndExpressionValue(t *testing.T, dao *DBDao) {
	ctx := context.Background()
	crossDialectDrop(t, dao, "cross_dialect_batch")
	crossDialectExec(t, dao, `CREATE TABLE cross_dialect_batch (id INTEGER PRIMARY KEY, name TEXT, num INTEGER)`)

	affected, err := dao.Builder().Table("cross_dialect_batch").Insert(ctx, []crossDialectItemRow{
		{ID: 1, Name: "x", Num: 1},
		{ID: 2, Name: "y", Num: 2},
	})
	if err != nil || affected != 2 {
		t.Fatalf("批量插入失败: affected=%d err=%v", affected, err)
	}

	// Expression 值内联：name = UPPER('abc')
	type exprRow struct {
		ID   int64 `db:"id"`
		Name any   `db:"name"`
	}
	affected, err = dao.Builder().Table("cross_dialect_batch").Insert(ctx, exprRow{ID: 9, Name: NewExpression("UPPER('abc')")})
	if err != nil || affected != 1 {
		t.Fatalf("Expression 值插入失败: affected=%d err=%v", affected, err)
	}
	var name string
	if err := dao.Builder().Table("cross_dialect_batch").Select("name").Where("id", "=", 9).Value(ctx, &name); err != nil {
		t.Fatalf("查询 Expression 插入结果失败: %v", err)
	}
	if name != "ABC" {
		t.Fatalf("Expression 插入应得到 ABC，实际 %q", name)
	}
}

type crossDialectUp2Row struct {
	A int64  `db:"a"`
	B int64  `db:"b"`
	V string `db:"v"`
}

// crossDialectTestUpsertMultiUniqueBy 覆盖多列 uniqueBy 编译时的分隔符分支。
func crossDialectTestUpsertMultiUniqueBy(t *testing.T, dao *DBDao) {
	ctx := context.Background()
	crossDialectDrop(t, dao, "cross_dialect_up2")
	crossDialectExec(t, dao, `CREATE TABLE cross_dialect_up2 (a INTEGER, b INTEGER, v TEXT)`)
	crossDialectExec(t, dao, `CREATE UNIQUE INDEX cross_dialect_up2_ab ON cross_dialect_up2(a, b)`)

	_, err := dao.Builder().Table("cross_dialect_up2").Upsert(ctx,
		crossDialectUp2Row{A: 1, B: 2, V: "v1"},
		[]string{"a", "b"}, []string{"v"})
	if err != nil {
		t.Fatalf("多列 uniqueBy Upsert 插入不应报错: %v", err)
	}
	_, err = dao.Builder().Table("cross_dialect_up2").Upsert(ctx,
		crossDialectUp2Row{A: 1, B: 2, V: "v2"},
		[]string{"a", "b"}, []string{"v"})
	if err != nil {
		t.Fatalf("多列 uniqueBy Upsert 冲突更新不应报错: %v", err)
	}
	var v string
	if err := dao.Builder().Table("cross_dialect_up2").Select("v").Where("a", "=", 1).Where("b", "=", 2).Value(ctx, &v); err != nil {
		t.Fatalf("查询 Upsert 结果失败: %v", err)
	}
	if v != "v2" {
		t.Fatalf("冲突更新后 v 应为 v2，实际 %q", v)
	}
}

// crossDialectTestWhereNotInVariants 覆盖 NOT IN 列表/空列表/子查询与 NOT 嵌套条件分支。
func crossDialectTestWhereNotInVariants(t *testing.T, dao *DBDao) {
	ctx := context.Background()
	crossDialectSetupScanTable(t, dao)
	crossDialectDrop(t, dao, "cross_dialect_src2")
	crossDialectExec(t, dao, `CREATE TABLE cross_dialect_src2 (id INTEGER PRIMARY KEY)`)
	crossDialectExec(t, dao, `INSERT INTO cross_dialect_src2 (id) VALUES (1)`)

	var ids []int64
	if err := dao.Builder().Table("cross_dialect_scan").OrderBy("id", "ASC").
		WhereNotIn("id", []any{1, 2}).Pluck(ctx, &ids, "id"); err != nil {
		t.Fatalf("NOT IN 列表查询不应报错: %v", err)
	}
	if len(ids) != 0 {
		t.Fatalf("NOT IN (1,2) 应无结果，实际 %v", ids)
	}

	// 空列表 NOT IN 恒真（1=1）：返回全部行
	ids = nil
	if err := dao.Builder().Table("cross_dialect_scan").OrderBy("id", "ASC").
		WhereNotIn("id", []any{}).Pluck(ctx, &ids, "id"); err != nil {
		t.Fatalf("空 NOT IN 查询不应报错: %v", err)
	}
	if len(ids) != 2 {
		t.Fatalf("空 NOT IN 应返回全部 2 行，实际 %v", ids)
	}

	// NOT IN 子查询
	ids = nil
	if err := dao.Builder().Table("cross_dialect_scan").OrderBy("id", "ASC").
		WhereNotInSub("id", func(q *Builder) { q.Table("cross_dialect_src2").Select("id") }).
		Pluck(ctx, &ids, "id"); err != nil {
		t.Fatalf("NOT IN 子查询不应报错: %v", err)
	}
	if len(ids) != 1 || ids[0] != 2 {
		t.Fatalf("NOT IN 子查询应只剩 id=2，实际 %v", ids)
	}

	// NOT 嵌套条件
	ids = nil
	if err := dao.Builder().Table("cross_dialect_scan").OrderBy("id", "ASC").
		WhereNot(func(q *Builder) { q.Where("id", "=", 1) }).
		Pluck(ctx, &ids, "id"); err != nil {
		t.Fatalf("NOT 嵌套条件查询不应报错: %v", err)
	}
	if len(ids) != 1 || ids[0] != 2 {
		t.Fatalf("NOT 嵌套条件应只剩 id=2，实际 %v", ids)
	}
}

// crossDialectTestDeleteWithJoinRejected 验证普通 Delete 不会静默丢弃 JOIN，
// 无 WHERE、有 WHERE、Force 三种入口均拒绝且不改数据；DeleteJoin 仍按关联条件执行。
func crossDialectTestDeleteWithJoinRejected(t *testing.T, dao *DBDao) {
	ctx := context.Background()
	crossDialectDrop(t, dao, "cross_dialect_delete_orders", "cross_dialect_delete_users")
	crossDialectExec(t, dao, `CREATE TABLE cross_dialect_delete_users (id INTEGER PRIMARY KEY, name TEXT)`)
	crossDialectExec(t, dao, `CREATE TABLE cross_dialect_delete_orders (id INTEGER PRIMARY KEY, user_id INTEGER)`)
	crossDialectExec(t, dao, `INSERT INTO cross_dialect_delete_users (id, name) VALUES (1, 'a'), (2, 'b')`)
	crossDialectExec(t, dao, `INSERT INTO cross_dialect_delete_orders (id, user_id) VALUES (10, 1)`)

	join := func() *Builder {
		return dao.Builder().Table("cross_dialect_delete_users").
			Join("cross_dialect_delete_orders", "cross_dialect_delete_orders.user_id", "=", "cross_dialect_delete_users.id")
	}
	for _, tc := range []struct {
		name  string
		build func() *Builder
	}{
		{"without_where", join},
		{"with_where", func() *Builder { return join().Where("cross_dialect_delete_users.id", "=", 1) }},
		{"force", func() *Builder { return join().Force() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if affected, err := tc.build().Delete(ctx); affected != 0 || !errors.Is(err, ErrDeleteWithJoin) {
				t.Fatalf("Delete 带 JOIN: affected=%d err=%v", affected, err)
			}
		})
	}
	if n, err := dao.Builder().Table("cross_dialect_delete_users").Count(ctx); err != nil || n != 2 {
		t.Fatalf("被拒绝的 Delete 不得改数据: count=%d err=%v", n, err)
	}
	if affected, err := join().Where("cross_dialect_delete_users.id", "=", 1).DeleteJoin(ctx); err != nil || affected != 1 {
		t.Fatalf("DeleteJoin 应正常删除关联行: affected=%d err=%v", affected, err)
	}
	if n, err := dao.Builder().Table("cross_dialect_delete_users").Count(ctx); err != nil || n != 1 {
		t.Fatalf("DeleteJoin 后应剩一行: count=%d err=%v", n, err)
	}
}

// crossDialectTestEffectiveWhereGuards 验证恒真 WHERE 组合不能授权破坏性操作，
// 恒假空 IN 仍可安全执行且影响零行，查询端的空 NOT IN 语义保持返回全部行。
func crossDialectTestEffectiveWhereGuards(t *testing.T, dao *DBDao) {
	ctx := context.Background()
	crossDialectSetupScanTable(t, dao)
	patch := crossDialectUUpd{Name: "changed"}
	for _, tc := range []struct {
		name string
		run  func() (int64, error)
		want error
	}{
		{"delete_empty_not_in", func() (int64, error) {
			return dao.Builder().Table("cross_dialect_scan").WhereNotIn("id", []any{}).Delete(ctx)
		}, ErrDeleteWithoutWhere},
		{"update_empty_not_in", func() (int64, error) {
			return dao.Builder().Table("cross_dialect_scan").WhereNotIn("id", []any{}).Update(ctx, patch)
		}, ErrUpdateWithoutWhere},
		{"delete_or_not_empty_in", func() (int64, error) {
			return dao.Builder().Table("cross_dialect_scan").Where("id", "=", 1).OrWhereNot(func(q *Builder) {
				q.WhereIn("id", []any{})
			}).Delete(ctx)
		}, ErrDeleteWithoutWhere},
		{"delete_not_empty_in", func() (int64, error) {
			return dao.Builder().Table("cross_dialect_scan").WhereNot(func(q *Builder) {
				q.WhereIn("id", []any{})
			}).Delete(ctx)
		}, ErrDeleteWithoutWhere},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if affected, err := tc.run(); affected != 0 || !errors.Is(err, tc.want) {
				t.Fatalf("恒真保护: affected=%d err=%v want=%v", affected, err, tc.want)
			}
		})
	}
	if affected, err := dao.Builder().Table("cross_dialect_scan").WhereIn("id", []any{}).Delete(ctx); err != nil || affected != 0 {
		t.Fatalf("恒假空 IN 应安全执行零行: affected=%d err=%v", affected, err)
	}
	var ids []int64
	if err := dao.Builder().Table("cross_dialect_scan").OrderBy("id").WhereNotIn("id", []any{}).Pluck(ctx, &ids, "id"); err != nil {
		t.Fatalf("空 NOT IN 查询失败: %v", err)
	}
	if !reflect.DeepEqual(ids, []int64{1, 2}) {
		t.Fatalf("空 NOT IN 查询应返回全部行: %v", ids)
	}
	assertCommentRows(t, dao, "cross_dialect_scan", []crossDialectItemRow{{1, "abc", 10}, {2, "def", 20}})
}

// crossDialectTestSubBuilderErrorsGuardWrites 验证嵌套回调错误与挂入后产生的子查询错误
// 都会在外层写操作前返回，且不会执行任何删除。
func crossDialectTestSubBuilderErrorsGuardWrites(t *testing.T, dao *DBDao) {
	ctx := context.Background()
	crossDialectSetupScanTable(t, dao)

	if affected, err := dao.Builder().Table("cross_dialect_scan").WhereNested(func(q *Builder) {
		q.Where("id", "INVALID", 1)
	}).Delete(ctx); affected != 0 || !errors.Is(err, ErrInvalidOperator) {
		t.Fatalf("嵌套 WHERE 错误: affected=%d err=%v", affected, err)
	}

	sub := dao.Builder().Table("cross_dialect_scan").Select("id")
	outer := dao.Builder().Table("cross_dialect_scan").WhereExists(sub)
	sub.Where("id", "INVALID", 1)
	if affected, err := outer.Delete(ctx); affected != 0 || !errors.Is(err, ErrInvalidOperator) {
		t.Fatalf("挂入后子查询错误: affected=%d err=%v", affected, err)
	}
	if n, err := dao.Builder().Table("cross_dialect_scan").Count(ctx); err != nil || n != 2 {
		t.Fatalf("子查询错误不得改数据: count=%d err=%v", n, err)
	}
}

type crossDialectAggregateRow struct {
	UserID int64   `db:"user_id"`
	Total  float64 `db:"total"`
}

// crossDialectTestHavingTerminalQueries 验证 Count/Paginate/Exists 保留 HAVING 所需投影并返回正确分组结果。
// MySQL/SQLite 使用 SELECT 别名锁死原缺陷；PostgreSQL 不支持 HAVING 引用同层别名，使用等价聚合表达式执行。
func crossDialectTestHavingTerminalQueries(t *testing.T, dao *DBDao) {
	ctx := context.Background()
	crossDialectDrop(t, dao, "cross_dialect_amounts")
	crossDialectExec(t, dao, `CREATE TABLE cross_dialect_amounts (id INTEGER PRIMARY KEY, user_id INTEGER, amount REAL)`)
	crossDialectExec(t, dao, `INSERT INTO cross_dialect_amounts (id, user_id, amount) VALUES (1, 1, 10), (2, 1, 5), (3, 2, 3)`)

	query := func(threshold int) *Builder {
		b := dao.Builder().Table("cross_dialect_amounts").
			Select("user_id").SelectRaw("SUM(amount) AS total").GroupBy("user_id")
		if _, ok := dao.grammar.(*PostgresGrammar); ok {
			return b.HavingRaw("SUM(amount) > ?", threshold)
		}
		return b.Having("total", ">", threshold)
	}
	if count, err := query(10).Count(ctx); err != nil || count != 1 {
		t.Fatalf("HAVING Count: count=%d err=%v", count, err)
	}
	var rows []crossDialectAggregateRow
	if total, err := query(10).OrderBy("user_id").Limit(10).Paginate(ctx, &rows); err != nil || total != 1 {
		t.Fatalf("HAVING Paginate: total=%d rows=%#v err=%v", total, rows, err)
	}
	if len(rows) != 1 || rows[0].UserID != 1 || rows[0].Total != 15 {
		t.Fatalf("HAVING Paginate 结果错误: %#v", rows)
	}
	if exists, err := query(10).Exists(ctx); err != nil || !exists {
		t.Fatalf("HAVING Exists 命中: exists=%v err=%v", exists, err)
	}
	if exists, err := query(100).Exists(ctx); err != nil || exists {
		t.Fatalf("HAVING Exists 未命中: exists=%v err=%v", exists, err)
	}
}

// crossDialectTestUnionExistsProjection 验证 Exists 保留 UNION 主查询投影，
// 两列 UNION 不会被改写为一列对两列而产生列数不一致。
func crossDialectTestUnionExistsProjection(t *testing.T, dao *DBDao) {
	ctx := context.Background()
	crossDialectSetupScanTable(t, dao)
	union := dao.Builder().Table("cross_dialect_scan").Select("id", "name").Where("id", "=", 2)
	exists, err := dao.Builder().Table("cross_dialect_scan").Select("id", "name").Where("id", "=", 1).Union(union).Exists(ctx)
	if err != nil || !exists {
		t.Fatalf("两列 UNION Exists: exists=%v err=%v", exists, err)
	}
}

// crossDialectTestScalarGuards 验证基本 Where 拒绝需专用 API 的复合运算符，
// 且标量聚合遇到 GROUP BY/HAVING 时返回明确错误而不执行不确定的首行语义。
func crossDialectTestScalarGuards(t *testing.T, dao *DBDao) {
	ctx := context.Background()
	crossDialectSetupScanTable(t, dao)
	for _, op := range []string{"IN", "NOT IN", "BETWEEN", "NOT BETWEEN"} {
		t.Run(strings.ReplaceAll(op, " ", "_"), func(t *testing.T) {
			var rows []crossDialectItemRow
			err := dao.Builder().Table("cross_dialect_scan").Where("id", op, []any{1, 2}).Find(ctx, &rows)
			if !errors.Is(err, ErrInvalidOperator) {
				t.Fatalf("基本 Where %s: %v", op, err)
			}
		})
	}
	for _, build := range []func() *Builder{
		func() *Builder { return dao.Builder().Table("cross_dialect_scan").GroupBy("name") },
		func() *Builder { return dao.Builder().Table("cross_dialect_scan").HavingRaw("COUNT(*) > 0") },
	} {
		if value, err := build().Max(ctx, "num"); value != 0 || !errors.Is(err, ErrAggregateGrouped) {
			t.Fatalf("分组标量聚合: value=%v err=%v", value, err)
		}
	}
}

// crossDialectTestDeleteJoinSubBindingOrder 用两个带绑定的派生表 JOIN 与两个 ON 值条件
// 真实执行 DeleteJoin，锁死各方言按 SQL 占位符位置重排绑定参数的规则。
func crossDialectTestDeleteJoinSubBindingOrder(t *testing.T, dao *DBDao) {
	ctx := context.Background()
	crossDialectDrop(t, dao, "cross_dialect_bind_src2", "cross_dialect_bind_src1", "cross_dialect_bind_users")
	crossDialectExec(t, dao, `CREATE TABLE cross_dialect_bind_users (id INTEGER PRIMARY KEY, name TEXT)`)
	crossDialectExec(t, dao, `CREATE TABLE cross_dialect_bind_src1 (user_id INTEGER, marker TEXT, filter_value TEXT)`)
	crossDialectExec(t, dao, `CREATE TABLE cross_dialect_bind_src2 (user_id INTEGER, marker TEXT, filter_value TEXT)`)
	crossDialectExec(t, dao, `INSERT INTO cross_dialect_bind_users (id, name) VALUES (1, 'target')`)
	crossDialectExec(t, dao, `INSERT INTO cross_dialect_bind_src1 (user_id, marker, filter_value) VALUES (1, 'on1', 'sub1')`)
	crossDialectExec(t, dao, `INSERT INTO cross_dialect_bind_src2 (user_id, marker, filter_value) VALUES (1, 'on2', 'sub2')`)

	sub1 := dao.Builder().Table("cross_dialect_bind_src1").Select("user_id", "marker").Where("filter_value", "=", "sub1")
	sub2 := dao.Builder().Table("cross_dialect_bind_src2").Select("user_id", "marker").Where("filter_value", "=", "sub2")
	affected, err := dao.Builder().Table("cross_dialect_bind_users").
		JoinSub(sub1, "s1", func(j *JoinBuilder) {
			j.On("s1.user_id", "=", "cross_dialect_bind_users.id").Where("s1.marker", "=", "on1")
		}).
		JoinSub(sub2, "s2", func(j *JoinBuilder) {
			j.On("s2.user_id", "=", "cross_dialect_bind_users.id").Where("s2.marker", "=", "on2")
		}).
		Where("cross_dialect_bind_users.name", "=", "target").
		DeleteJoin(ctx)
	if err != nil || affected != 1 {
		t.Fatalf("多 JoinSub DeleteJoin: affected=%d err=%v", affected, err)
	}
	if count, err := dao.Builder().Table("cross_dialect_bind_users").Count(ctx); err != nil || count != 0 {
		t.Fatalf("多 JoinSub DeleteJoin 后应为空: count=%d err=%v", count, err)
	}
}

// crossDialectTestNullSafeExpression 覆盖空安全比较传入 Expression 值时的内联编译分支。
func crossDialectTestNullSafeExpression(t *testing.T, dao *DBDao) {
	ctx := context.Background()
	crossDialectSetupScanTable(t, dao)

	var n int
	count, err := dao.Builder().Table("cross_dialect_scan").
		WhereNullSafeEquals("name", NewExpression("name")).Count(ctx)
	if err != nil {
		t.Fatalf("空安全相等（Expression）查询不应报错: %v", err)
	}
	n = int(count)
	if n != 2 {
		t.Fatalf("name <=> name 应命中全部 2 行，实际 %d", n)
	}

	count, err = dao.Builder().Table("cross_dialect_scan").
		WhereNullSafeNotEquals("name", NewExpression("name")).Count(ctx)
	if err != nil {
		t.Fatalf("空安全不等（Expression）查询不应报错: %v", err)
	}
	if count != 0 {
		t.Fatalf("name 空安全不等 name 应命中 0 行，实际 %d", count)
	}
}

// crossDialectTestDeleteJoinNested 覆盖嵌套 Join（join 内再 join）的 DeleteJoin：
// 方言编译需展平嵌套 join 表并递归编译嵌套 join 条件。
func crossDialectTestDeleteJoinNested(t *testing.T, dao *DBDao) {
	ctx := context.Background()
	crossDialectDrop(t, dao, "cross_dialect_x", "cross_dialect_o", "cross_dialect_u")
	crossDialectExec(t, dao, `CREATE TABLE cross_dialect_u (id INTEGER PRIMARY KEY, name TEXT)`)
	crossDialectExec(t, dao, `CREATE TABLE cross_dialect_o (id INTEGER PRIMARY KEY, user_id INTEGER, status TEXT)`)
	crossDialectExec(t, dao, `CREATE TABLE cross_dialect_x (o_id INTEGER)`)
	crossDialectExec(t, dao, `INSERT INTO cross_dialect_u (id, name) VALUES (1, 'a'), (2, 'b')`)
	crossDialectExec(t, dao, `INSERT INTO cross_dialect_o (id, user_id, status) VALUES (10, 1, 'cancelled'), (11, 2, 'ok')`)
	crossDialectExec(t, dao, `INSERT INTO cross_dialect_x (o_id) VALUES (10)`)

	affected, err := dao.Builder().Table("cross_dialect_u").
		JoinOn("cross_dialect_o", func(j *JoinBuilder) {
			j.On("cross_dialect_o.user_id", "=", "cross_dialect_u.id").
				JoinOn("cross_dialect_x", func(x *JoinBuilder) {
					x.On("cross_dialect_x.o_id", "=", "cross_dialect_o.id")
				})
		}).
		Where("cross_dialect_o.status", "=", "cancelled").
		DeleteJoin(ctx)
	if err != nil || affected != 1 {
		t.Fatalf("嵌套 Join DeleteJoin 失败: affected=%d err=%v", affected, err)
	}
	n, err := dao.Builder().Table("cross_dialect_u").Count(ctx)
	if err != nil || n != 1 {
		t.Fatalf("DeleteJoin 后应剩 1 行，实际 %d, err=%v", n, err)
	}
}

// crossDialectTestTransactionBeginError 覆盖已取消 ctx 下开启事务失败并上报的分支。
func crossDialectTestTransactionBeginError(t *testing.T, dao *DBDao) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := dao.Transaction(ctx, func(context.Context) error { return nil })
	if err == nil {
		t.Fatal("已取消的 ctx 开启事务应报错")
	}
}

// crossDialectTestSchemaQueryErrors 覆盖 Schema 检查器 Tables/Columns 的查询错误分支：
// 关闭连接后查询必然失败。使用独立连接，避免影响其它测试。
func crossDialectTestSchemaQueryErrors(t *testing.T, dao *DBDao) {
	insp, err := dao.Schema()
	if err != nil {
		t.Fatalf("获取 Schema 检查器失败: %v", err)
	}
	_ = dao.Close()

	ctx := context.Background()
	if _, err := insp.Tables(ctx); err == nil {
		t.Fatal("连接关闭后 Tables 应报错")
	}
	if _, err := insp.Columns(ctx, "users"); err == nil {
		t.Fatal("连接关闭后 Columns 应报错")
	}
}

type crossDialectUUpd struct {
	Name string `db:"name"`
}

// crossDialectTestUpdateJoinNested 覆盖 PG/SQLite 方言 Update 的 FROM 展平递归分支：
// 更新带嵌套 join（join 内再 join）时，FROM 子句需递归展平嵌套 join 组。
// MySQL 不走 FROM 展平（编译为 UPDATE ... JOIN ... SET），本用例同时锁死三方言
// 在该场景下的行为等价性。
func crossDialectTestUpdateJoinNested(t *testing.T, dao *DBDao) {
	ctx := context.Background()
	crossDialectDrop(t, dao, "cross_dialect_x", "cross_dialect_o", "cross_dialect_u")
	crossDialectExec(t, dao, `CREATE TABLE cross_dialect_u (id INTEGER PRIMARY KEY, name TEXT)`)
	crossDialectExec(t, dao, `CREATE TABLE cross_dialect_o (id INTEGER PRIMARY KEY, user_id INTEGER, status TEXT)`)
	crossDialectExec(t, dao, `CREATE TABLE cross_dialect_x (o_id INTEGER)`)
	crossDialectExec(t, dao, `INSERT INTO cross_dialect_u (id, name) VALUES (1, 'a'), (2, 'b')`)
	crossDialectExec(t, dao, `INSERT INTO cross_dialect_o (id, user_id, status) VALUES (10, 1, 'cancelled'), (11, 2, 'ok')`)
	crossDialectExec(t, dao, `INSERT INTO cross_dialect_x (o_id) VALUES (10)`)

	affected, err := dao.Builder().Table("cross_dialect_u").
		JoinOn("cross_dialect_o", func(j *JoinBuilder) {
			j.On("cross_dialect_o.user_id", "=", "cross_dialect_u.id").
				JoinOn("cross_dialect_x", func(x *JoinBuilder) {
					x.On("cross_dialect_x.o_id", "=", "cross_dialect_o.id")
				})
		}).
		Where("cross_dialect_o.status", "=", "cancelled").
		Update(ctx, &crossDialectUUpd{Name: "z"})
	if err != nil || affected != 1 {
		t.Fatalf("Update 带嵌套 join 失败: affected=%d err=%v", affected, err)
	}
	var name string
	if err := dao.Builder().Table("cross_dialect_u").Select("name").Where("id", "=", 1).Value(ctx, &name); err != nil {
		t.Fatalf("查询 Update 结果失败: %v", err)
	}
	if name != "z" {
		t.Fatalf("Update 应命中 user_id=1 的行，实际 name=%q", name)
	}
}

// crossDialectTestDeleteJoinExecError 覆盖 DeleteJoin 执行期错误分支：
// join 与 where 合法（编译通过），但目标表不存在，执行时报错。
func crossDialectTestDeleteJoinExecError(t *testing.T, dao *DBDao) {
	ctx := context.Background()
	crossDialectDrop(t, dao, "cross_dialect_other")
	crossDialectExec(t, dao, `CREATE TABLE cross_dialect_other (id INTEGER PRIMARY KEY, user_id INTEGER)`)
	crossDialectExec(t, dao, `INSERT INTO cross_dialect_other (id, user_id) VALUES (1, 1)`)

	_, err := dao.Builder().Table(crossDialectMissingTable).
		JoinOn("cross_dialect_other", func(j *JoinBuilder) {
			j.On("cross_dialect_other.user_id", "=", crossDialectMissingTable+".id")
		}).
		Where("cross_dialect_other.user_id", "=", 1).
		DeleteJoin(ctx)
	if err == nil {
		t.Fatal("DeleteJoin 目标表不存在应报错")
	}
}

// rawLiteralExecCase 是执行层用例：tmpl 里的 {N} 表示第 N 个占位符（按方言渲染为 ? 或 $N），
// want 是"驱动返回值归一后的文本"逐列期望，byDialect 用于声明方言间的文本差异。
type rawLiteralExecCase struct {
	name      string
	tmpl      string
	args      []any
	want      []string
	byDialect map[string][]string
}

// rawLiteralExecCases 返回三方言通用的执行用例。期望值均为实测所得（见文件头说明）。
func rawLiteralExecCases() []rawLiteralExecCase {
	return []rawLiteralExecCase{
		{
			name: "字符串", tmpl: "SELECT {1}", args: []any{"abc"}, want: []string{"abc"},
		},
		{
			name: "含引号反斜杠与多字节的字符串", tmpl: "SELECT {1}",
			args: []any{`O'Brien \ 中文`}, want: []string{`O'Brien \ 中文`},
		},
		{
			// 控制字符（换行/回车/Ctrl-Z）：MySQL 走转义写法、PostgreSQL/SQLite 原样保留，
			// 三方言都必须接受并原样回读。NUL 不入本矩阵——PostgreSQL 无法在文本中存储它。
			name: "含换行回车与 Ctrl-Z 的字符串", tmpl: "SELECT {1}",
			args: []any{"a\nb\rc\x1ad"}, want: []string{"a\nb\rc\x1ad"},
		},
		{
			name: "参数值里的问号", tmpl: "SELECT {1}", args: []any{"a?b"}, want: []string{"a?b"},
		},
		{
			name: "nil 为 NULL", tmpl: "SELECT {1}", args: []any{nil}, want: []string{"NULL"},
		},
		{
			name: "类型化 nil 指针为 NULL", tmpl: "SELECT {1}", args: []any{(*int)(nil)}, want: []string{"NULL"},
		},
		{
			name: "nil 字节切片为 NULL", tmpl: "SELECT {1}", args: []any{[]byte(nil)}, want: []string{"NULL"},
		},
		{
			name: "有符号与无符号整数", tmpl: "SELECT {1}, {2}", args: []any{int8(-8), uint32(42)},
			want: []string{"-8", "42"},
		},
		{
			name: "大整数不丢精度", tmpl: "SELECT {1}", args: []any{int64(-9007199254740993)},
			want: []string{"-9007199254740993"},
		},
		{
			name: "小数", tmpl: "SELECT {1}", args: []any{1.5}, want: []string{"1.5"},
		},
		{
			name: "float32 按最短表示", tmpl: "SELECT {1}", args: []any{float32(0.1)}, want: []string{"0.1"},
		},
		{
			name: "科学计数法", tmpl: "SELECT {1}", args: []any{1e21},
			want:      []string{"1e+21"},
			byDialect: map[string][]string{"PostgreSQL": {"1000000000000000000000"}},
		},
		{
			name: "bool", tmpl: "SELECT {1}, {2}", args: []any{true, false},
			want:      []string{"1", "0"},
			byDialect: map[string][]string{"PostgreSQL": {"true", "false"}},
		},
		{
			name: "时间", tmpl: "SELECT {1}", args: []any{rawTestTime},
			want:      []string{"2026-10-16 12:34:56.789"},
			byDialect: map[string][]string{"PostgreSQL": {"2026-10-16 12:34:56.789+08:00"}},
		},
		{
			name: "零小数秒的时间", tmpl: "SELECT {1}",
			args:      []any{time.Date(2026, 10, 16, 12, 34, 56, 0, time.UTC)},
			want:      []string{"2026-10-16 12:34:56"},
			byDialect: map[string][]string{"PostgreSQL": {"2026-10-16 12:34:56+00:00"}},
		},
		{
			name: "字节", tmpl: "SELECT {1}", args: []any{[]byte{0x00, 0xff}},
			want: []string{"\x00\xff"},
		},
		{
			name: "命名字节类型", tmpl: "SELECT {1}", args: []any{rawNamedBytes{0x41, 0x42}},
			want: []string{"AB"},
		},
		{
			name: "命名标量类型", tmpl: "SELECT {1}, {2}", args: []any{rawNamedInt(7), rawNamedString("x")},
			want: []string{"7", "x"},
		},
		{
			name: "Expression 由数据库求值", tmpl: "SELECT {1}", args: []any{NewExpression("1 + 1")},
			want: []string{"2"},
		},
		{
			name: "有值 NullString", tmpl: "SELECT {1}",
			args: []any{sql.NullString{String: "a'b", Valid: true}}, want: []string{"a'b"},
		},
		{
			name: "无值 NullString", tmpl: "SELECT {1}", args: []any{sql.NullString{}}, want: []string{"NULL"},
		},
		{
			name: "有值 NullInt64", tmpl: "SELECT {1}", args: []any{sql.NullInt64{Int64: 3, Valid: true}},
			want: []string{"3"},
		},
		{
			name: "多占位符按位置对应", tmpl: "SELECT {1}, {2}, {3}", args: []any{"x", 2, true},
			want:      []string{"x", "2", "1"},
			byDialect: map[string][]string{"PostgreSQL": {"x", "2", "true"}},
		},
		{
			name: "字符串字面量里的问号不算占位符", tmpl: "SELECT '%?%', {1}", args: []any{"x"},
			want: []string{"%?%", "x"},
		},
		{
			name: "注释里的问号不算占位符", tmpl: "SELECT {1} /* 注释里的 ? */", args: []any{"x"},
			want: []string{"x"},
		},
	}
}

// crossDialectTestCompileRawLiterals 验证 CompileRaw 的内联产物被本方言引擎认可：
// 产物不再带参数、零参数执行成功，且回读值与输入值语义一致
// （含引号/反斜杠/多字节字符串、整数与浮点、bool、时间、字节、NULL、Expression、
// 命名类型、字面量与注释里的 ?、多占位符按位置）。
func crossDialectTestCompileRawLiterals(t *testing.T, dao *DBDao) {
	dialect := dialectNameOf(t, dao)
	for _, tc := range rawLiteralExecCases() {
		t.Run(tc.name, func(t *testing.T) {
			sqlStr := renderRawPlaceholderTemplate(tc.tmpl, dialect)
			compiled, err := dao.grammar.CompileRaw(sqlStr, tc.args)
			if err != nil {
				t.Fatalf("CompileRaw 编译失败: sql=%s args=%#v err=%v", sqlStr, tc.args, err)
			}
			// 关键：产物直接执行，不再传任何参数。
			rows, err := dao.Query(context.Background(), compiled)
			if err != nil {
				t.Fatalf("数据库未接受 CompileRaw 产物: sql=%s err=%v", compiled, err)
			}
			defer func() {
				if err := rows.Close(); err != nil {
					t.Errorf("close rows: %v", err)
				}
			}()
			got, ok := scanRawRow(t, rows)
			if !ok {
				return
			}
			want := tc.want
			if override, ok := tc.byDialect[dialect]; ok {
				want = override
			}
			if len(got) != len(want) {
				t.Fatalf("列数不符：got %d %#v，want %d %#v（sql=%s）", len(got), got, len(want), want, compiled)
			}
			for i := range want {
				if got[i] != want[i] {
					t.Errorf("第 %d 列不符：got %q，want %q（sql=%s）", i+1, got[i], want[i], compiled)
				}
			}
		})
	}
}

// scanParityCase 是一条一致性语料：tmpl 用 {N} 表示第 N 个占位符（按方言渲染），
// dialectSQL 用于方言特有语法（键为方言名，命中时改用该 SQL）。
type scanParityCase struct {
	name       string
	tmpl       string
	dialectSQL map[string]string
	// engineRejects 表示引擎把它当语法错误直接拒绝（没有"参数计数"可比），
	// 此时改为断言引擎确实拒绝、且扫描器仍按其语法计数。
	engineRejects bool
}

func scanParityCases() []scanParityCase {
	return []scanParityCase{
		{name: "单个占位符", tmpl: "SELECT {1}"},
		{name: "两个占位符", tmpl: "SELECT {1}, {2}"},
		{name: "三个占位符", tmpl: "SELECT {1}, {2}, {3}"},
		{name: "无占位符", tmpl: "SELECT 1"},
		{name: "字符串字面量里的问号", tmpl: "SELECT '%?%', {1}"},
		{name: "行注释里的问号", tmpl: "SELECT {1} -- ?\n"},
		{name: "块注释里的问号", tmpl: "SELECT {1} /* ? */"},
		{name: "字面量与注释混合", tmpl: "SELECT {1}, '{1}' -- {1}\n"},
		{
			// MySQL/SQLite：-- 无空白不算注释，故 {1} 是占位符；PostgreSQL/SQLite 的 -- 永远是注释。
			name: "破折号注释的空白要求", tmpl: "SELECT 1--{1}",
		},
		{
			name: "MySQL 双引号是字符串",
			dialectSQL: map[string]string{
				"MySQL":      `SELECT "a?b", {1}`,
				"PostgreSQL": `SELECT 1 AS "a?b", {1}`,
				"SQLite":     `SELECT 1 AS "a?b", {1}`,
			},
		},
		{
			name: "MySQL/SQLite 反引号标识符",
			dialectSQL: map[string]string{
				"MySQL":  "SELECT 1 AS `a?b`, {1}",
				"SQLite": "SELECT 1 AS `a?b`, {1}",
			},
		},
		{
			name:       "MySQL 的 # 行注释",
			dialectSQL: map[string]string{"MySQL": "SELECT 1 # {1}"},
		},
		{
			name:       "PostgreSQL 美元引用",
			dialectSQL: map[string]string{"PostgreSQL": "SELECT $tag$ {1} $tag$, {1}"},
		},
		{
			name:       "PostgreSQL 嵌套块注释",
			dialectSQL: map[string]string{"PostgreSQL": "SELECT 1 /* /* {1} */ {1} */ , {1}"},
		},
		{
			name:       "PostgreSQL E 字符串",
			dialectSQL: map[string]string{"PostgreSQL": `SELECT E'\'' , {1}`},
		},
		{
			name:       "PostgreSQL jsonb 键存在操作符",
			dialectSQL: map[string]string{"PostgreSQL": `SELECT '{"a":1}'::jsonb ? 'a', {1}`},
		},
		{
			name:       "PostgreSQL 编号乱序",
			dialectSQL: map[string]string{"PostgreSQL": "SELECT {2}, {1}"},
		},
		{
			name:       "PostgreSQL 重复引用同一编号",
			dialectSQL: map[string]string{"PostgreSQL": "SELECT {1}, {1}"},
		},
		{
			// 引擎把裸 ?? 当语法错误（不是两个占位符），故无可比计数；扫描器仍按两个 ? 计数。
			name:          "MySQL 的裸 ?? 是语法错误",
			dialectSQL:    map[string]string{"MySQL": "SELECT ??"},
			engineRejects: true,
		},
		{
			name:          "SQLite 的裸 ?? 是语法错误",
			dialectSQL:    map[string]string{"SQLite": "SELECT ??"},
			engineRejects: true,
		},
	}
}

// crossDialectTestScanEngineParity 验证扫描器的占位符判定与数据库引擎一致：
// 逐条语料比对「扫描器计数/最大编号」与「引擎要求的参数个数」，并交叉验证
// CompileRaw 接受的参数个数与引擎一致（多一个/少一个必须拒绝）。
func crossDialectTestScanEngineParity(t *testing.T, dao *DBDao) {
	dialect := dialectNameOf(t, dao)
	syntax := scanSyntaxOf(t, dialect)
	for _, tc := range scanParityCases() {
		sqlStr, applies := scanParitySQL(tc, dialect)
		if !applies {
			continue // 该用例不适用于本方言
		}
		t.Run(tc.name, func(t *testing.T) {
			count, maxIndex := scannerPlaceholderStat(sqlStr, syntax)
			if tc.engineRejects {
				assertEngineRejects(t, dao, dialect, sqlStr)
				if count != 2 {
					t.Errorf("扫描器应把裸 ?? 记为两个占位符：got %d（sql=%s）", count, sqlStr)
				}
				return
			}
			engineCount := enginePlaceholderCount(t, dao, dialect, sqlStr)
			scannerCount := count
			if dialect == "PostgreSQL" {
				scannerCount = maxIndex
			}
			if scannerCount != engineCount {
				t.Fatalf("扫描器与引擎不一致：扫描器=%d，引擎=%d（sql=%s）", scannerCount, engineCount, sqlStr)
			}
			assertCompileRawArgCount(t, dao.grammar, sqlStr, engineCount)
		})
	}
}

// scanParitySQL 按方言渲染用例 SQL；返回 false 表示该用例不适用于此方言。
func scanParitySQL(tc scanParityCase, dialect string) (string, bool) {
	if len(tc.dialectSQL) > 0 {
		sqlStr, ok := tc.dialectSQL[dialect]
		if !ok {
			return "", false
		}
		return renderRawPlaceholderTemplate(sqlStr, dialect), true
	}
	return renderRawPlaceholderTemplate(tc.tmpl, dialect), true
}

// scannerPlaceholderStat 返回扫描器在代码区看到的占位符个数与最大编号（$N）。
func scannerPlaceholderStat(sqlStr string, syntax sqlScanSyntax) (count, maxIndex int) {
	for _, segment := range splitSQLCode(sqlStr, syntax) {
		if !segment.code {
			continue
		}
		text := segment.text
		for i := 0; i < len(text); i++ {
			if digits := numberedDigits(text, i); digits > 0 {
				if index, err := strconv.Atoi(text[i+1 : i+1+digits]); err == nil {
					count++
					if index > maxIndex {
						maxIndex = index
					}
				}
				i += digits
				continue
			}
			if text[i] == '?' {
				count++
			}
		}
	}
	return count, maxIndex
}

// crossDialectTestBatchInsertNilColumnUnion 端到端锁定批量插入的列集合是各行非 nil 字段的并集：
// 首行 nil 不得让后续行的值被静默丢弃（修复前整列从 INSERT 中消失），
// 首行缺失的列必须落库为 SQL NULL。
func crossDialectTestBatchInsertNilColumnUnion(t *testing.T, dao *DBDao) {
	ctx := context.Background()
	crossDialectDrop(t, dao, "cross_dialect_batch_nil")
	crossDialectExec(t, dao, `CREATE TABLE cross_dialect_batch_nil (id INTEGER PRIMARY KEY, name TEXT, note TEXT)`)

	type insertRow struct {
		ID   int64  `db:"id"`
		Name string `db:"name"`
		Note any    `db:"note"`
	}
	affected, err := dao.Builder().Table("cross_dialect_batch_nil").Insert(ctx, []insertRow{
		{ID: 1, Name: "first"},                // 首行 note 为 nil
		{ID: 2, Name: "second", Note: "kept"}, // 次行有值
	})
	if err != nil || affected != 2 {
		t.Fatalf("批量插入失败: affected=%d err=%v", affected, err)
	}

	type readRow struct {
		ID   int64   `db:"id"`
		Note *string `db:"note"`
	}
	var second readRow
	if err := dao.Builder().Table("cross_dialect_batch_nil").Select("id", "note").
		Where("id", "=", 2).First(ctx, &second); err != nil {
		t.Fatalf("回读次行失败: %v", err)
	}
	if second.Note == nil || *second.Note != "kept" {
		t.Fatalf("次行 note 应为 kept（修复前整列被丢弃），实际 %v", second.Note)
	}

	var first readRow
	if err := dao.Builder().Table("cross_dialect_batch_nil").Select("id", "note").
		Where("id", "=", 1).First(ctx, &first); err != nil {
		t.Fatalf("回读首行失败: %v", err)
	}
	if first.Note != nil {
		t.Fatalf("首行 note 应为 NULL，实际 %q", *first.Note)
	}

	// 所有行都为 nil 的列整列跳过：插入后 note 仍为 NULL，且不因缺列而报错。
	affected, err = dao.Builder().Table("cross_dialect_batch_nil").Insert(ctx, []insertRow{
		{ID: 3, Name: "third"},
		{ID: 4, Name: "fourth"},
	})
	if err != nil || affected != 2 {
		t.Fatalf("全 nil 列的批量插入失败: affected=%d err=%v", affected, err)
	}
	var third readRow
	if err := dao.Builder().Table("cross_dialect_batch_nil").Select("id", "note").
		Where("id", "=", 3).First(ctx, &third); err != nil {
		t.Fatalf("回读第三行失败: %v", err)
	}
	if third.Note != nil {
		t.Fatalf("全 nil 列插入后 note 应为 NULL，实际 %q", *third.Note)
	}
}
