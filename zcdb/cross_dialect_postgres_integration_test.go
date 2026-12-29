// 本文件为跨方言集成测试的 PostgreSQL 执行入口（不可达时自动 Skip）：
// 以统一 subtests 表运行 cross_dialect_integration_test.go 的共享用例。
// 原 PG 方言特有分支（SELECT 行锁 FOR UPDATE/FOR SHARE）已按功能归位至
// builder_order_postgres_integration_test.go。
package zcdb

import (
	"testing"
)

// TestCrossDialect_PostgreSQL_SQLComment 注册 C07–C10 共享执行不变量。
// DSN: 默认见 pgTestBaseDSN()，可由 ZCDB_TEST_PG_DSN 覆盖，自动创建本进程唯一库 zckg_test_integ_*；不可达 Skip（ZCDB_REQUIRE_DB=1 时 Fatal）。
// docker run -d --name zcdb_test_postgres -e POSTGRES_PASSWORD=root -p 5432:5432 postgres:15
func TestCrossDialect_PostgreSQL_SQLComment(t *testing.T) {
	runCrossDialectSQLComment(t, openPgCommentDAO)
}

// TestCrossDialect_PostgreSQL_Integration 在 PostgreSQL 上执行 cross_dialect_integration_test.go 的共享用例子测试表。
// DSN: 默认见 pgTestBaseDSN()，可由 ZCDB_TEST_PG_DSN 覆盖，自动创建本进程唯一库 zckg_test_integ_*；不可达 Skip（ZCDB_REQUIRE_DB=1 时 Fatal）。
// docker run -d --name zcdb_test_postgres -e POSTGRES_PASSWORD=root -p 5432:5432 postgres:15
func TestCrossDialect_PostgreSQL_Integration(t *testing.T) {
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
	// 顶层建库一次，子测试串行复用并各自清表，避免每个子用例重复建库放大竞态窗口。
	db := openPgTestDB(t)
	for _, st := range subtests {
		t.Run(st.name, func(t *testing.T) {
			dropPgTables(t, db)
			st.fn(t, db)
		})
	}

	t.Run("SchemaQueryErrors", func(t *testing.T) {
		dropPgTables(t, db)
		crossDialectTestSchemaQueryErrors(t, db)
	})
}
