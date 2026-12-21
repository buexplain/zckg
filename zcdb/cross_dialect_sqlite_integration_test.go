// 本文件为跨方言集成测试的 SQLite 执行入口（纯 Go 驱动，始终可运行）：
// 以统一 subtests 表运行 cross_dialect_integration_test.go 的共享用例。
// 原 SQLite 方言特有分支（Truncate 的 sqlite_sequence 双状态清理、
// 大小写敏感 Like 的 GLOB + Expression、游标列 NULL 终止）已按功能归位至
// builder_exec_sqlite_integration_test.go / builder_where_sqlite_integration_test.go
// / builder_cursor_sqlite_integration_test.go。
package zcdb

import (
	"testing"
)

// TestCrossDialect_SQLite_SQLComment 注册 C07–C10 共享执行不变量。
// 纯 Go SQLite、每例唯一共享内存 DSN（见 openSQLiteCommentDAO），无需 Docker，不跳过。
func TestCrossDialect_SQLite_SQLComment(t *testing.T) {
	runCrossDialectSQLComment(t, openSQLiteCommentDAO)
}

// TestCrossDialect_SQLite_Integration 在纯 Go SQLite 上执行 cross_dialect_integration_test.go 的共享用例子测试表。
// 每例使用独立内存 DSN（见 openSQLiteTestDB），无需 Docker，不跳过。
func TestCrossDialect_SQLite_Integration(t *testing.T) {
	subtests := []struct {
		name string
		fn   func(*testing.T, *DBDao)
	}{
		{"QueryErrorsOnMissingTable", crossDialectTestQueryErrorsOnMissingTable},
		{"PluckScanErrors", crossDialectTestPluckScanErrors},
		{"PaginateErrorContract", crossDialectTestPaginateErrorContract},
		{"CursorScanErrors", crossDialectTestCursorScanErrors},
		{"CursorByFieldNameFallback", crossDialectTestCursorByFieldNameFallback},
		{"CursorByOrGrouping", crossDialectTestCursorByOrGrouping},
		{"IncrementDecrement", crossDialectTestIncrementDecrement},
		{"LeftJoinWriteGuard", crossDialectTestLeftJoinWriteGuard},
		{"InsertUsing", crossDialectTestInsertUsing},
		{"BatchInsertAndExpressionValue", crossDialectTestBatchInsertAndExpressionValue},
		{"BatchInsertNilColumnUnion", crossDialectTestBatchInsertNilColumnUnion},
		{"UpsertMultiUniqueBy", crossDialectTestUpsertMultiUniqueBy},
		{"WhereNotInVariants", crossDialectTestWhereNotInVariants},
		{"EffectiveWhereGuards", crossDialectTestEffectiveWhereGuards},
		{"SubBuilderErrorsGuardWrites", crossDialectTestSubBuilderErrorsGuardWrites},
		{"HavingTerminalQueries", crossDialectTestHavingTerminalQueries},
		{"UnionExistsProjection", crossDialectTestUnionExistsProjection},
		{"ScalarGuards", crossDialectTestScalarGuards},
		{"DeleteJoinSubBindingOrder", crossDialectTestDeleteJoinSubBindingOrder},
		{"NullSafeExpression", crossDialectTestNullSafeExpression},
		{"DeleteWithJoinRejected", crossDialectTestDeleteWithJoinRejected},
		{"DeleteJoinNested", crossDialectTestDeleteJoinNested},
		{"DeleteJoinExecError", crossDialectTestDeleteJoinExecError},
		{"UpdateJoinNested", crossDialectTestUpdateJoinNested},
		{"TransactionBeginError", crossDialectTestTransactionBeginError},
		{"CompileRawLiterals", crossDialectTestCompileRawLiterals},
		{"ScanEngineParity", crossDialectTestScanEngineParity},
		{"CompileRawExec", crossDialectTestCompileRawExec},
	}
	for _, st := range subtests {
		t.Run(st.name, func(t *testing.T) {
			st.fn(t, openSQLiteTestDB(t))
		})
	}

	t.Run("SchemaQueryErrors", func(t *testing.T) {
		crossDialectTestSchemaQueryErrors(t, openSQLiteTestDB(t))
	})
}
