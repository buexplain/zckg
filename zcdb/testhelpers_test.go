// 本文件为三方言共享的测试基础设施：方言名与扫描器语法映射、驱动返回值归一、
// 占位符模板渲染，以及"引擎参数个数 oracle"相关断言（与具体用例无关，供多个测试文件复用）。

package zcdb

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/lib/pq"
)

// testDBSuffix 为每个测试进程生成唯一后缀，使不同 go test 进程使用互不重叠的测试库，
// 从根本上消除并发运行 / CI 多 job 共享固定库导致的 DROP/CREATE 竞态。
var testDBSuffix = newTestDBSuffix()

func newTestDBSuffix() string {
	var buf [4]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return fmt.Sprintf("%d_%d", os.Getpid(), time.Now().UnixNano())
	}
	return fmt.Sprintf("%d_%x", os.Getpid(), buf)
}

// TestMain 在全部测试结束后销毁本进程创建的唯一测试库，避免残留。
func TestMain(m *testing.M) {
	code := m.Run()
	cleanupMySQLTestDatabase()
	cleanupPgTestDatabase()
	os.Exit(code)
}

// dbRequiredByEnv 报告是否通过 ZCDB_REQUIRE_DB 要求数据库必须可用（CI 门禁用）。
func dbRequiredByEnv() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("ZCDB_REQUIRE_DB"))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// testDSNFromEnv 读取可覆盖的测试 DSN 环境变量；未设置时回退默认值。
func testDSNFromEnv(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

// assertTableNotFound 断言执行期错误确由「表不存在」引起，而非连接失败或语法/编译错误。
// MySQL 用 1146（ER_NO_SUCH_TABLE）、PostgreSQL 用 42P01（undefined_table），SQLite 匹配文本。
func assertTableNotFound(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("期望查询不存在的表返回错误，实际 nil")
	}
	var myErr *mysql.MySQLError
	if errors.As(err, &myErr) && myErr.Number == 1146 {
		return
	}
	var pgErr *pq.Error
	if errors.As(err, &pgErr) && string(pgErr.Code) == "42P01" {
		return
	}
	if strings.Contains(err.Error(), "no such table") {
		return
	}
	t.Errorf("期望表不存在错误（MySQL 1146 / PostgreSQL 42P01），实际: %v", err)
}

// assertCursorConnectionReleased 断言游标提前结束后连接已归还，且连接池仍可执行限时查询。
// 仅看迭代次数无法发现 Rows.Close 缺失；Stats.InUse 与后续查询共同构成资源收尾 oracle。
func assertCursorConnectionReleased(t *testing.T, dao *DBDao, table string) {
	t.Helper()
	if inUse := dao.Pool().PickWriteDB().Stats().InUse; inUse != 0 {
		t.Errorf("游标结束后仍有 %d 个连接占用", inUse)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := dao.Builder().Table(table).Count(ctx); err != nil {
		t.Errorf("游标结束后限时查询应成功，实际 err=%v", err)
	}
}

// closeTestResource 显式检查测试资源关闭错误；清理阶段统一报告为测试失败。
func closeTestResource(t testing.TB, label string, closeFn func() error) {
	t.Helper()
	if err := closeFn(); err != nil {
		t.Errorf("关闭 %s 失败: %v", label, err)
	}
}

// cleanupTestResource 注册带错误检查的资源清理。
func cleanupTestResource(t testing.TB, label string, closeFn func() error) {
	t.Helper()
	t.Cleanup(func() { closeTestResource(t, label, closeFn) })
}

// tcpServiceAvailable 仅探测地址是否可建立 TCP 连接，用作集成测试环境门的独立 oracle。
// 连接成功不代表认证/协议可用；后续 sql.Open/Ping/NewPool 失败必须作为真实错误上报。
func tcpServiceAvailable(addr string, timeout time.Duration) error {
	conn, err := net.DialTimeout("tcp", addr, timeout)
	if err != nil {
		return err
	}
	return conn.Close()
}

// requireTCPService 仅在目标端口不可连接时跳过集成测试；端口可达后的错误由调用方 Fatal。
// 设置 ZCDB_REQUIRE_DB=1 时（CI 环境）不可达改为 Fatal，防止集成测试静默跳过。
func requireTCPService(t testing.TB, name, addr string) {
	t.Helper()
	if err := tcpServiceAvailable(addr, 2*time.Second); err != nil {
		if dbRequiredByEnv() {
			t.Fatalf("%s required by ZCDB_REQUIRE_DB but unavailable at %s: %v", name, addr, err)
		}
		t.Skipf("%s unavailable at %s, skipping integration test: %v", name, addr, err)
	}
}

// TestTCPServiceAvailable 验证环境门 oracle：监听中的地址可达，关闭监听后不可达。
func TestTCPServiceAvailable(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	if err := tcpServiceAvailable(addr, time.Second); err != nil {
		if closeErr := ln.Close(); closeErr != nil {
			t.Errorf("cleanup listener: %v", closeErr)
		}
		t.Fatalf("监听中的地址应可达: %v", err)
	}
	if err := ln.Close(); err != nil {
		t.Fatalf("close listener: %v", err)
	}
	if err := tcpServiceAvailable(addr, 200*time.Millisecond); err == nil {
		t.Fatalf("关闭监听后地址不应可达: %s", addr)
	}
}

// assertTransactionPanicRollback 验证用户表 id=1 的事务内更新成功后 panic：
// panic 必须原样传播、UPDATE 必须成功且影响 1 行，回滚后字段必须精确恢复为 alice。
// 调用方负责先创建 users 表并写入初始数据。
func assertTransactionPanicRollback(t *testing.T, dao *DBDao) {
	t.Helper()
	const panicValue = "test panic in transaction"
	var updateErr error
	var affected int64
	func() {
		defer func() {
			r := recover()
			if r != panicValue {
				t.Fatalf("事务 panic 未原样传播，recover=%v", r)
			}
			if updateErr != nil {
				t.Fatalf("事务内 UPDATE 失败，无法验证回滚: %v", updateErr)
			}
			if affected != 1 {
				t.Fatalf("事务内 UPDATE 应影响 1 行，实际 %d", affected)
			}
		}()
		_ = dao.Transaction(context.Background(), func(ctx context.Context) error {
			type updateData struct {
				Name string `db:"name"`
			}
			affected, updateErr = dao.Builder().Table("users").Where("id", "=", 1).Update(ctx, updateData{Name: "should_rollback"})
			panic(panicValue)
		})
	}()

	type row struct {
		Name string `db:"name"`
	}
	var r row
	if err := dao.Builder().Table("users").Select("name").Where("id", "=", 1).First(context.Background(), &r); err != nil {
		t.Fatalf("回滚后查询失败: %v", err)
	}
	if r.Name != "alice" {
		t.Fatalf("回滚后字段应精确恢复为 alice，实际 %q", r.Name)
	}
}

var (
	reMySQLExpectedCount = regexp.MustCompile(`expected (\d+) arguments`)
	rePgRequiredCount    = regexp.MustCompile(`requires (\d+)`)
	reSQLiteMissingArg   = regexp.MustCompile(`missing argument with index`)
	reEngineSyntaxError  = regexp.MustCompile(`(?i)(sql syntax|syntax error|SQLSTATE 42601)`)
	reSafeIdentifier     = regexp.MustCompile(`^[A-Za-z0-9_]+$`)
)

// dialectNameOf 返回 DAO 的方言名，供跨方言共享用例按方言取语料与期望值。
func dialectNameOf(t *testing.T, dao *DBDao) string {
	t.Helper()
	switch dao.grammar.(type) {
	case *MySQLGrammar:
		return "MySQL"
	case *PostgresGrammar:
		return "PostgreSQL"
	case *SQLiteGrammar:
		return "SQLite"
	}
	t.Fatalf("未知的 Grammar 类型：%T", dao.grammar)
	return ""
}

// scanSyntaxOf 返回方言对应的扫描器语法配置（与各 Grammar 实际使用的配置一致）。
func scanSyntaxOf(t *testing.T, dialect string) sqlScanSyntax {
	t.Helper()
	switch dialect {
	case "MySQL":
		return mysqlScanSyntax
	case "PostgreSQL":
		return pgScanSyntax
	case "SQLite":
		return sqliteScanSyntax
	}
	t.Fatalf("未知方言：%q", dialect)
	return sqlScanSyntax{}
}

// renderRawPlaceholderTemplate 把 {N} 按方言渲染为占位符：MySQL/SQLite 为 ?，PostgreSQL 为 $N。
func renderRawPlaceholderTemplate(tmpl, dialect string) string {
	for n := 1; strings.Contains(tmpl, fmt.Sprintf("{%d}", n)); n++ {
		placeholder := "?"
		if dialect == "PostgreSQL" {
			placeholder = fmt.Sprintf("$%d", n)
		}
		tmpl = strings.ReplaceAll(tmpl, fmt.Sprintf("{%d}", n), placeholder)
	}
	return tmpl
}

// scanRawRow 读取首行并返回归一后的逐列文本；无行时返回 false 并终止用例。
func scanRawRow(t *testing.T, rows *sql.Rows) ([]string, bool) {
	t.Helper()
	if !rows.Next() {
		t.Fatalf("未读到结果行: %v", rows.Err())
	}
	columns, err := rows.Columns()
	if err != nil {
		t.Fatalf("取列名失败: %v", err)
	}
	values := make([]any, len(columns))
	targets := make([]any, len(columns))
	for i := range values {
		targets[i] = &values[i]
	}
	if err := rows.Scan(targets...); err != nil {
		t.Fatalf("scan 失败: %v", err)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows 迭代错误: %v", err)
	}
	texts := make([]string, len(values))
	for i, value := range values {
		texts[i] = driverValueText(t, value)
	}
	return texts, true
}

// driverValueText 把驱动返回值归一为可比文本：NULL → "NULL"、[]byte/string → 原字符串
// （字节按原始字节比对）、int64 → 十进制、float64 → 最短表示、bool → "true"/"false"。
// 其它类型视为未覆盖并直接失败，避免出现"悄悄比较不到"的假绿。
func driverValueText(t testing.TB, value any) string {
	t.Helper()
	switch v := value.(type) {
	case nil:
		return "NULL"
	case []byte:
		return string(v)
	case string:
		return v
	case int64:
		return strconv.FormatInt(v, 10)
	case float64:
		return strconv.FormatFloat(v, 'g', -1, 64)
	case bool:
		if v {
			return "true"
		}
		return "false"
	}
	t.Fatalf("未预期的驱动返回类型 %T，请补充归一规则", value)
	return ""
}

// containsNumberedPlaceholder 报告文本中是否含 $ 紧跟数字的编号占位符。
func containsNumberedPlaceholder(sqlStr string) bool {
	for i := 0; i+1 < len(sqlStr); i++ {
		if sqlStr[i] == '$' && sqlStr[i+1] >= '0' && sqlStr[i+1] <= '9' {
			return true
		}
	}
	return false
}

// enginePlaceholderCount 返回引擎解析该语句后要求的参数个数；无法判定时终止用例。
func enginePlaceholderCount(t *testing.T, dao *DBDao, dialect, sqlStr string) int {
	t.Helper()
	ctx := context.Background()
	if dialect == "SQLite" {
		// SQLite 忽略多余参数、缺参数报 "missing argument with index K"，故取最小可执行参数个数。
		for k := 0; k <= 32; k++ {
			rows, err := dao.Query(ctx, sqlStr, rawTestArgs(k)...)
			if err != nil {
				if reSQLiteMissingArg.MatchString(err.Error()) {
					continue
				}
				t.Fatalf("引擎报出非计数类错误（无法比较）: sql=%s err=%v", sqlStr, err)
			}
			if err := rows.Close(); err != nil {
				t.Errorf("close rows: %v", err)
			}
			return k
		}
		t.Fatalf("引擎计数超出上限: sql=%s", sqlStr)
		return 0
	}
	// MySQL / PostgreSQL：只传 1 个参数即可判定——通过则计数 1，否则从报错里读出要求个数。
	rows, err := dao.Query(ctx, sqlStr, 1)
	if err == nil {
		if err := rows.Close(); err != nil {
			t.Errorf("close rows: %v", err)
		}
		return 1
	}
	var pattern *regexp.Regexp
	switch dialect {
	case "MySQL":
		pattern = reMySQLExpectedCount
	case "PostgreSQL":
		pattern = rePgRequiredCount
	}
	if match := pattern.FindStringSubmatch(err.Error()); match != nil {
		count, convErr := strconv.Atoi(match[1])
		if convErr != nil {
			t.Fatalf("解析引擎计数失败: err=%v", convErr)
		}
		return count
	}
	t.Fatalf("引擎报出非计数类错误（无法比较）: sql=%s err=%v", sqlStr, err)
	return 0
}

// assertEngineRejects 断言引擎把该语句当语法错误直接拒绝（与参数个数无关）。
func assertEngineRejects(t *testing.T, dao *DBDao, dialect, sqlStr string) {
	t.Helper()
	rows, err := dao.Query(context.Background(), sqlStr, rawTestArgs(2)...)
	if err == nil {
		if closeErr := rows.Close(); closeErr != nil {
			t.Errorf("close rows: %v", closeErr)
		}
		t.Fatalf("引擎本应拒绝该语句（它不是合法占位符形态）: sql=%s", sqlStr)
	}
	if reMySQLExpectedCount.MatchString(err.Error()) || rePgRequiredCount.MatchString(err.Error()) || reSQLiteMissingArg.MatchString(err.Error()) {
		t.Fatalf("引擎的拒绝理由应是语法错误而非参数个数不符: sql=%s err=%v", sqlStr, err)
	}
	if !reEngineSyntaxError.MatchString(err.Error()) {
		t.Fatalf("引擎拒绝理由应匹配方言语法错误，实际: sql=%s err=%v", sqlStr, err)
	}
}

// assertCompileRawArgCount 交叉验证 CompileRaw 的校验与引擎计数一致：
// 按引擎计数传参必须成功；多一个或少一个必须返回 ErrRawPlaceholderMismatch。
func assertCompileRawArgCount(t *testing.T, grammar Grammar, sqlStr string, engineCount int) {
	t.Helper()
	if _, err := grammar.CompileRaw(sqlStr, rawTestArgs(engineCount)); err != nil {
		t.Fatalf("按引擎计数（%d）传参应当编译成功: sql=%s err=%v", engineCount, sqlStr, err)
	}
	if engineCount > 0 {
		if _, err := grammar.CompileRaw(sqlStr, rawTestArgs(engineCount-1)); !isRawPlaceholderMismatch(err) {
			t.Errorf("少传一个参数应报占位符数量不匹配: sql=%s err=%v", sqlStr, err)
		}
	}
	if _, err := grammar.CompileRaw(sqlStr, rawTestArgs(engineCount+1)); !isRawPlaceholderMismatch(err) {
		t.Errorf("多传一个参数应报占位符数量不匹配: sql=%s err=%v", sqlStr, err)
	}
}

// rawTestArgs 生成 n 个占位参数（值不参与断言，只需个数正确）。
func rawTestArgs(n int) []any {
	args := make([]any, n)
	for i := range args {
		args[i] = i + 1
	}
	return args
}

// isRawPlaceholderMismatch 报告错误是否为占位符数量/编号不匹配（哨兵匹配，不依赖错误文案）。
func isRawPlaceholderMismatch(err error) bool {
	return errors.Is(err, ErrRawPlaceholderMismatch)
}

// expressionPlaceholderRow 用于 UPDATE SET 中内嵌 Expression 的测试数据。
type expressionPlaceholderRow struct {
	V any `db:"v"`
}

// expressionPlaceholderInsert 用于 INSERT VALUES 中内嵌 Expression 的测试数据。
type expressionPlaceholderInsert struct {
	Name string `db:"name"`
	V    any    `db:"v"`
}

// exprPlaceholderCase 是「Expression 内嵌 `?`」的编译用例：
// build 返回未编译的 Builder，compile 调用对应终端方法，wantSQL/wantArgs 为人工核对的期望值。
type exprPlaceholderCase struct {
	name     string
	build    func(g Grammar) *Builder
	compile  func(*Builder) (string, []any, error)
	wantSQL  string
	wantArgs []any
}

// runExpressionPlaceholderCases 执行 Expression `?` 边界用例，供三方言的编译单测共用。
// 用例覆盖 reference/builder-compile.md「占位符边界」小节列出的全部路径：WHERE/HAVING/IN/LIKE/NULL 安全比较、
// Raw 绑定（WhereRaw/HavingRaw/GroupByRaw/JoinBuilder.Raw）、JOIN ON 值、UPDATE SET、INSERT VALUES。
func runExpressionPlaceholderCases(t *testing.T, g Grammar, cases []exprPlaceholderCase) {
	t.Helper()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sqlStr, args, err := c.compile(c.build(g))
			assertNoError(t, err)
			assertSQL(t, c.wantSQL, sqlStr)
			assertArgs(t, c.wantArgs, args)
		})
	}
}
