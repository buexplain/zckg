// 本文件为 MySQL 集成测试——游标分批读取（Cursor/CursorBy，含 desc 倒序参数）。
// 测试需真实数据库连接，连接与建表 helper 见 testhelpers_mysql_test.go。
package zcdb

import (
	"context"
	"errors"
	_ "github.com/go-sql-driver/mysql"
	"sync/atomic"
	"testing"
	"time"
)

// TestMySQLInteg_SQLCommentLockedCursors 验证 MySQL 带锁流式/分批游标保留注释并绕过从库路由，每批只有一个注释。
// DSN: 默认见 mysqlTestMasterDSN()，可由 ZCDB_TEST_MYSQL_DSN 覆盖，自动创建本进程唯一库 zckg_test_integ_*；不可达 Skip（ZCDB_REQUIRE_DB=1 时 Fatal）。
// docker run -d -p 3306:3306 -e MYSQL_ROOT_PASSWORD=root --name zcdb_test_mysql mysql:8.4
func TestMySQLInteg_SQLCommentLockedCursors(t *testing.T) {
	log := &commentSQLLog{}
	dao := openMySQLCommentDAO(t, integrationSQLComment, log.collect)
	setupCommentTable(t, dao, "comment_mysql_cursor_lock")
	mustExec(t, dao, "INSERT INTO comment_mysql_cursor_lock (id, name, num) VALUES (1, 'one', 10), (2, 'two', 20)")
	log.calls = nil
	strategy := &RoundRobinStrategy{}
	dao.pool.slaveStrategy = strategy
	b := dao.Builder().Table("comment_mysql_cursor_lock").Where("num", ">", 0).OrderBy("id").LockForUpdate()
	var row crossDialectItemRow
	wantRows := []crossDialectItemRow{{1, "one", 10}, {2, "two", 20}}
	count := 0
	for err := range b.Cursor(context.Background(), &row) {
		if err != nil {
			t.Fatalf("locked Cursor: %v", err)
		}
		count++
		if count > len(wantRows) || row != wantRows[count-1] {
			t.Fatalf("Cursor row=%#v", row)
		}
	}
	if count != 2 || strategy.counter.Load() != 0 {
		t.Fatalf("Cursor count=%d replica picks=%d", count, strategy.counter.Load())
	}
	log.check(t, commentSQLCall{sql: "SELECT * FROM `comment_mysql_cursor_lock` WHERE `num` > ? ORDER BY `id` ASC FOR UPDATE /* app:comment */", args: []any{0}})
	count = 0
	for err := range b.CursorBy(context.Background(), &row, 1, "id") {
		if err != nil {
			t.Fatalf("locked CursorBy: %v", err)
		}
		count++
		if count > len(wantRows) || row != wantRows[count-1] {
			t.Fatalf("CursorBy row=%#v", row)
		}
	}
	if count != 2 || strategy.counter.Load() != 0 {
		t.Fatalf("CursorBy count=%d replica picks=%d", count, strategy.counter.Load())
	}
	log.check(t,
		commentSQLCall{sql: "SELECT * FROM `comment_mysql_cursor_lock` WHERE `num` > ? ORDER BY `id` ASC LIMIT 2 FOR UPDATE /* app:comment */", args: []any{0}},
		commentSQLCall{sql: "SELECT * FROM `comment_mysql_cursor_lock` WHERE `num` > ? AND `id` > ? ORDER BY `id` ASC LIMIT 2 FOR UPDATE /* app:comment */", args: []any{0, int64(1)}},
	)
}

// TestMySQLInteg_Cursor_Stream 验证 Cursor 流式迭代：逐行读取所有数据。
func TestMySQLInteg_Cursor_Stream(t *testing.T) {
	db := openMySQLTestDB(t)
	setupMySQLUsersTable(t, db)

	type row struct {
		Name string `db:"name"`
		Age  int    `db:"age"` // 非指针类型，NULL 时保留零值
	}
	var user row
	var names []string
	var ages []int
	for err := range db.Builder().Table("users").Select("name", "age").OrderBy("id", "ASC").Cursor(context.Background(), &user) {
		if err != nil {
			t.Fatalf("Cursor error: %v", err)
		}
		names = append(names, user.Name)
		ages = append(ages, user.Age)
	}
	if len(names) != 5 {
		t.Errorf("expected 5 names, got %d: %v", len(names), names)
	}
	if names[0] != "alice" {
		t.Errorf("expected first name alice, got %s", names[0])
	}
	// eve 的 age 为 NULL，应该是零值 0
	if ages[4] != 0 {
		t.Errorf("expected eve's age=0 (NULL), got %d", ages[4])
	}
}

// TestMySQLInteg_Cursor_Break 验证 Cursor 迭代中 break 能正常释放资源。
func TestMySQLInteg_Cursor_Break(t *testing.T) {
	db := openMySQLTestDB(t)
	setupMySQLUsersTable(t, db)

	type row struct {
		Name string `db:"name"`
	}
	var user row
	count := 0
	for err := range db.Builder().Table("users").Select("name").OrderBy("id", "ASC").Cursor(context.Background(), &user) {
		if err != nil {
			t.Fatalf("Cursor error: %v", err)
		}
		count++
		if count == 2 {
			break // 只取前 2 条
		}
	}
	if count != 2 {
		t.Errorf("expected 2 iterations, got %d", count)
	}
}

// TestMySQLInteg_CursorBy_Keyset 验证 CursorBy 游标分页迭代：分批获取全部数据。
func TestMySQLInteg_CursorBy_Keyset(t *testing.T) {
	db := openMySQLTestDB(t)
	setupMySQLUsersTable(t, db)

	type row struct {
		ID   int    `db:"id"`
		Name string `db:"name"`
	}
	var user row
	var names []string
	var lastID int
	for err := range db.Builder().Table("users").Select("id", "name").CursorBy(context.Background(), &user, 2, "id") {
		if err != nil {
			t.Fatalf("CursorBy error: %v", err)
		}
		names = append(names, user.Name)
		lastID = user.ID
	}
	if len(names) != 5 {
		t.Errorf("expected 5 names, got %d: %v", len(names), names)
	}
	if names[0] != "alice" || names[4] != "eve" {
		t.Errorf("expected alice...eve, got %v", names)
	}
	if lastID != 5 {
		t.Errorf("expected last id=5, got %d", lastID)
	}
}

// TestMySQLInteg_CursorBy_Break 验证 CursorBy 迭代中 break 能正常停止。
func TestMySQLInteg_CursorBy_Break(t *testing.T) {
	db := openMySQLTestDB(t)
	setupMySQLUsersTable(t, db)

	type row struct {
		ID   int    `db:"id"`
		Name string `db:"name"`
	}
	var user row
	count := 0
	for err := range db.Builder().Table("users").Select("id", "name").CursorBy(context.Background(), &user, 2, "id") {
		if err != nil {
			t.Fatalf("CursorBy error: %v", err)
		}
		count++
		if count == 3 {
			break
		}
	}
	if count != 3 {
		t.Errorf("expected 3 iterations, got %d", count)
	}
	assertCursorConnectionReleased(t, db, "users")
}

// TestMySQLInteg_CursorBy_IgnoresOrderBy 验证 CursorBy 会忽略已设置的 ORDER BY。
func TestMySQLInteg_CursorBy_IgnoresOrderBy(t *testing.T) {
	db := openMySQLTestDB(t)
	setupMySQLUsersTable(t, db)

	type row struct {
		ID   int    `db:"id"`
		Name string `db:"name"`
	}
	var user row
	var ids []int
	// 用户先设置了 ORDER BY name DESC，但 CursorBy 应该忽略它，强制按 id ASC
	for err := range db.Builder().Table("users").Select("id", "name").OrderBy("name", "DESC").CursorBy(context.Background(), &user, 10, "id") {
		if err != nil {
			t.Fatalf("CursorBy error: %v", err)
		}
		ids = append(ids, user.ID)
	}
	// 验证结果是按 id 升序，而非 name 降序
	expected := []int{1, 2, 3, 4, 5}
	if len(ids) != len(expected) {
		t.Errorf("expected %d ids, got %d: %v", len(expected), len(ids), ids)
	}
	for i, id := range ids {
		if id != expected[i] {
			t.Errorf("ids[%d]: expected %d, got %d", i, expected[i], id)
		}
	}
}

// TestMySQLInteg_CursorByZeroSize
// chunkSize 为 0 时直接返回，不执行任何查询。
func TestMySQLInteg_CursorByZeroSize(t *testing.T) {
	db := openMySQLTestDB(t)
	setupMySQLUsersTable(t, db)

	type row struct {
		ID   int    `db:"id"`
		Name string `db:"name"`
	}
	var user row
	n := 0
	for err := range db.Builder().Table("users").Select("id", "name").CursorBy(context.Background(), &user, 0, "id") {
		if err != nil {
			t.Fatalf("CursorBy error: %v", err)
		}
		n++
	}
	if n != 0 {
		t.Errorf("expected no iterations for chunkSize=0, got %d", n)
	}
}

// TestMySQLInteg_CursorByQualifiedColumn
// CursorBy 键列支持 table.column 限定形式。
func TestMySQLInteg_CursorByQualifiedColumn(t *testing.T) {
	db := openMySQLTestDB(t)
	setupMySQLUsersTable(t, db)

	type row struct {
		ID   int    `db:"id"`
		Name string `db:"name"`
	}
	var user row
	var names []string
	for err := range db.Builder().Table("users").Select("id", "name").CursorBy(context.Background(), &user, 2, "users.id") {
		if err != nil {
			t.Fatalf("CursorBy error: %v", err)
		}
		names = append(names, user.Name)
	}
	expected := []string{"alice", "bob", "charlie", "diana", "eve"}
	if len(names) != len(expected) {
		t.Fatalf("expected %d names, got %d", len(expected), len(names))
	}
	for i, exp := range expected {
		if names[i] != exp {
			t.Errorf("names[%d]: expected %q, got %q", i, exp, names[i])
		}
	}
}

// TestMySQLInteg_CursorBy_Desc
// CursorBy 传 desc=true 按游标列倒序分块。
func TestMySQLInteg_CursorBy_Desc(t *testing.T) {
	db := openMySQLTestDB(t)
	setupMySQLUsersTable(t, db)

	type row struct {
		ID   int    `db:"id"`
		Name string `db:"name"`
	}
	var user row
	var names []string
	for err := range db.Builder().Table("users").Select("id", "name").CursorBy(context.Background(), &user, 2, "id", true) {
		if err != nil {
			t.Fatalf("CursorBy(desc) error: %v", err)
		}
		names = append(names, user.Name)
	}
	expected := []string{"eve", "diana", "charlie", "bob", "alice"}
	if len(names) != len(expected) {
		t.Fatalf("expected %d names, got %d", len(expected), len(names))
	}
	for i, exp := range expected {
		if names[i] != exp {
			t.Errorf("names[%d]: expected %q, got %q", i, exp, names[i])
		}
	}
}

// TestMySQLInteg_Bug_CursorByCtxCancel 锁定 M1 修复：
// CursorBy 多批迭代中 ctx 取消时，错误必须 yield 给调用方（rows.Err() 检查 +
// 下一批 query 层报错双通道），不得静默截断——否则调用方会把出错当作正常结束而丢数据。
func TestMySQLInteg_Bug_CursorByCtxCancel(t *testing.T) {
	db := openMySQLTestDB(t)
	setupMySQLUsersTable(t, db)

	type row struct {
		ID   int    `db:"id"`
		Name string `db:"name"`
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var user row
	var lastErr error
	count := 0
	// chunkSize=2：users 共 5 行 → 3 批；首批迭代完后取消，后续批次必须报错
	for err := range db.Builder().Table("users").Select("id", "name").CursorBy(ctx, &user, 2, "id") {
		if err != nil {
			lastErr = err
			break
		}
		count++
		if count == 2 {
			cancel()
		}
	}
	if lastErr == nil {
		t.Fatalf("ctx 取消后 CursorBy 静默结束（收到 %d 行），预期 yield 错误", count)
	}
	// 取消路径不得被游标状态类错误掩盖：仅判非 nil 时，
	// 把取消误报成 ErrCursorColumnNull / 字段缺失等也会通过。
	for _, sentinel := range []error{ErrCursorColumnNull, ErrCursorFieldNotFound, ErrCursorFieldUnavailable} {
		if errors.Is(lastErr, sentinel) {
			t.Fatalf("ctx 取消应 yield 查询/扫描错误，实际被 %v 掩盖", sentinel)
		}
	}
}

// TestMySQLInteg_CursorBy_ExactPageBoundary 验证 MySQL 下数据量恰为 chunkSize 整数倍时，
// 末批通过多取一条探测判断结束（探测行不丢、不重），不再执行一次返回 0 行的空查询。
func TestMySQLInteg_CursorBy_ExactPageBoundary(t *testing.T) {
	openMySQLTestDB(t) // 确保测试库存在并完成清理

	var sqlCount int32
	pool, err := NewPool(context.Background(), PoolConfig{
		DriverName: "mysql",
		DSN:        mysqlTestDatabaseDSN(t, true, ""),
	})
	if err != nil {
		t.Fatalf("failed to open mysql: %v", err)
	}
	dao, err := NewDBDao(DBDaoConfig{Pool: pool, Dialect: "mysql", OnSQL: func(ctx context.Context, _ Grammar, elapsed time.Duration, sqlStr string, args []any) {
		atomic.AddInt32(&sqlCount, 1)
	}, TagName: "", Comment: ""})
	if err != nil {
		t.Fatalf("failed to create dao: %v", err)
	}
	cleanupTestResource(t, "cursor DAO", dao.Close)

	// 6 行数据（6 = 2 × 3，整页边界场景）
	mustExec(t, dao, `DROP TABLE IF EXISTS cursor_items`)
	mustExec(t, dao, `CREATE TABLE cursor_items (
		id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY,
		name VARCHAR(64) NOT NULL
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`)
	mustExec(t, dao, `INSERT INTO cursor_items (name) VALUES ('a'), ('b'), ('c'), ('d'), ('e'), ('f')`)
	atomic.StoreInt32(&sqlCount, 0)

	type row struct {
		ID   int    `db:"id"`
		Name string `db:"name"`
	}
	var item row
	var names []string
	for err := range dao.Builder().Table("cursor_items").Select("id", "name").CursorBy(context.Background(), &item, 3, "id") {
		if err != nil {
			t.Fatalf("CursorBy error: %v", err)
		}
		names = append(names, item.Name)
	}
	if len(names) != 6 {
		t.Fatalf("expected 6 rows, got %d: %v", len(names), names)
	}
	want := []string{"a", "b", "c", "d", "e", "f"}
	for i := range want {
		if names[i] != want[i] {
			t.Errorf("names[%d]: expected %q, got %q", i, want[i], names[i])
		}
	}
	// 旧实现：3+3+0 共 3 次查询（末尾一次空查询）；修复后：每批多取一条探测，共 2 次查询
	if got := atomic.LoadInt32(&sqlCount); got != 2 {
		t.Errorf("expected 2 queries for exact page boundary, got %d", got)
	}
}
