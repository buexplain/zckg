// 本文件为确定性故障注入测试：
// 用测试专有 database/sql driver 包装 SQLite，注入 Prepare/Query/Exec/Begin/Commit
// 与 rows.Next/Scan 失败，验证 Cursor、CursorBy、ScanStruct、Exec/Update、Transaction
// 的错误传播与“不静默截断数据”。不使用随机 fuzz，避免故障点不可定位。

package zcdb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"modernc.org/sqlite"
)

var errInjectedFault = errors.New("zcdb test: injected fault")

type faultConfig struct {
	mu            sync.Mutex
	failPrepare   bool
	failQuery     bool
	failExec      bool
	failBegin     bool
	failCommit    bool
	failRollback  bool
	failScan      bool
	failNextAfter int  // <0 关闭；否则 rowsSeen >= 该值时 Next 返回错误
	commitBadConn bool // failCommit 时返回 driver.ErrBadConn（连接被 database/sql 丢弃）而非普通错误
}

var testFaultConfig = &faultConfig{failNextAfter: -1}

// faultConnStats 观测驱动连接的开闭次数：提交失败补偿后脏连接是否被丢弃由此判定
// （归还池的连接不会调用 driver.Conn.Close）。
var faultConnStats struct {
	opened atomic.Int64
	closed atomic.Int64
}

func (c *faultConfig) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.failPrepare = false
	c.failQuery = false
	c.failExec = false
	c.failBegin = false
	c.failCommit = false
	c.failRollback = false
	c.failScan = false
	c.failNextAfter = -1
	c.commitBadConn = false
}

func (c *faultConfig) configure(fn func(*faultConfig)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	fn(c)
}

type faultSnapshot struct {
	failPrepare   bool
	failQuery     bool
	failExec      bool
	failBegin     bool
	failCommit    bool
	failRollback  bool
	failScan      bool
	failNextAfter int
	commitBadConn bool
}

func (c *faultConfig) snapshot() faultSnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	return faultSnapshot{
		failPrepare: c.failPrepare, failQuery: c.failQuery, failExec: c.failExec,
		failBegin: c.failBegin, failCommit: c.failCommit, failRollback: c.failRollback,
		failScan: c.failScan, failNextAfter: c.failNextAfter, commitBadConn: c.commitBadConn,
	}
}

type faultDriver struct{ inner driver.Driver }

func (d *faultDriver) Open(name string) (driver.Conn, error) {
	conn, err := d.inner.Open(name)
	if err != nil {
		return nil, err
	}
	faultConnStats.opened.Add(1)
	return &faultConn{conn: conn}, nil
}

type faultConn struct{ conn driver.Conn }

func (c *faultConn) Prepare(query string) (driver.Stmt, error) {
	if testFaultConfig.snapshot().failPrepare {
		return nil, errInjectedFault
	}
	stmt, err := c.conn.Prepare(query)
	if err != nil {
		return nil, err
	}
	return &faultStmt{stmt: stmt}, nil
}

func (c *faultConn) Close() error {
	faultConnStats.closed.Add(1)
	return c.conn.Close()
}

func (c *faultConn) Begin() (driver.Tx, error) {
	return c.begin(context.Background(), driver.TxOptions{})
}

func (c *faultConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	return c.begin(ctx, opts)
}

func (c *faultConn) begin(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if testFaultConfig.snapshot().failBegin {
		return nil, errInjectedFault
	}
	var tx driver.Tx
	var err error
	if beginTx, ok := c.conn.(driver.ConnBeginTx); ok {
		tx, err = beginTx.BeginTx(ctx, opts)
	} else {
		tx, err = c.conn.Begin()
	}
	if err != nil {
		return nil, err
	}
	return &faultTx{tx: tx}, nil
}

func (c *faultConn) Ping(ctx context.Context) error {
	if pinger, ok := c.conn.(driver.Pinger); ok {
		return pinger.Ping(ctx)
	}
	return nil
}

type faultStmt struct{ stmt driver.Stmt }

func (s *faultStmt) Close() error  { return s.stmt.Close() }
func (s *faultStmt) NumInput() int { return s.stmt.NumInput() }

func (s *faultStmt) Exec(args []driver.Value) (driver.Result, error) {
	if testFaultConfig.snapshot().failExec {
		return nil, errInjectedFault
	}
	return s.stmt.Exec(args)
}

func (s *faultStmt) Query(args []driver.Value) (driver.Rows, error) {
	snapshot := testFaultConfig.snapshot()
	if snapshot.failQuery {
		return nil, errInjectedFault
	}
	rows, err := s.stmt.Query(args)
	if err != nil {
		return nil, err
	}
	return &faultRows{rows: rows, config: snapshot}, nil
}

type faultRows struct {
	rows     driver.Rows
	config   faultSnapshot
	rowsSeen int
}

func (r *faultRows) Columns() []string { return r.rows.Columns() }
func (r *faultRows) Close() error      { return r.rows.Close() }

func (r *faultRows) Next(dest []driver.Value) error {
	if r.config.failNextAfter >= 0 && r.rowsSeen >= r.config.failNextAfter {
		return errInjectedFault
	}
	if err := r.rows.Next(dest); err != nil {
		return err
	}
	r.rowsSeen++
	if r.config.failScan {
		for i := range dest {
			dest[i] = "not-a-number"
		}
	}
	return nil
}

type faultTx struct{ tx driver.Tx }

func (t *faultTx) Commit() error {
	snapshot := testFaultConfig.snapshot()
	if snapshot.failCommit {
		// 刻意不调用底层 Commit/Rollback：模拟「驱动提交失败但事务仍活动」
		if snapshot.commitBadConn {
			return driver.ErrBadConn
		}
		return errInjectedFault
	}
	return t.tx.Commit()
}

func (t *faultTx) Rollback() error {
	if testFaultConfig.snapshot().failRollback {
		return errInjectedFault
	}
	return t.tx.Rollback()
}

var registerFaultDriverOnce sync.Once

// openFaultDAO 注册/打开测试故障驱动并建表；每个测试独立 DAO，避免 prepared statement 缓存
// 绕过 Prepare 故障注入。
func openFaultDAO(t *testing.T) *DBDao {
	t.Helper()
	registerFaultDriverOnce.Do(func() {
		sql.Register("zcdb_fault_sqlite", &faultDriver{inner: &sqlite.Driver{}})
	})
	testFaultConfig.reset()
	faultConnStats.opened.Store(0)
	faultConnStats.closed.Store(0)
	pool, err := NewPool(context.Background(), PoolConfig{
		DriverName:   "zcdb_fault_sqlite",
		DSN:          ":memory:",
		MaxOpenConns: 1,
	})
	if err != nil {
		t.Fatalf("open fault pool: %v", err)
	}
	dao, err := NewDBDao(DBDaoConfig{Pool: pool, Dialect: "sqlite", OnSQL: nil, TagName: "", Comment: ""})
	if err != nil {
		t.Fatalf("create fault dao: %v", err)
	}
	t.Cleanup(func() {
		testFaultConfig.reset()
		_ = dao.Close()
	})
	ctx := context.Background()
	if _, err := dao.Exec(ctx, `CREATE TABLE fault_t (id INTEGER PRIMARY KEY, name TEXT)`); err != nil {
		t.Fatalf("create fault table: %v", err)
	}
	for id := 1; id <= 3; id++ {
		if _, err := dao.Exec(ctx, `INSERT INTO fault_t (id, name) VALUES (?, ?)`, id, "row"); err != nil {
			t.Fatalf("insert fault row: %v", err)
		}
	}
	return dao
}

// TestFaultInjection_QueryExecPrepareBegin 验证故障注入下查询/执行/事务各阶段的失败路径：
// prepare/query/exec 返回注入错误；begin 失败包装 ErrTxBegin 且事务回调不执行；commit/rollback 失败返回对应包装错误。
func TestFaultInjection_QueryExecPrepareBegin(t *testing.T) {
	ctx := context.Background()

	t.Run("prepare", func(t *testing.T) {
		dao := openFaultDAO(t)
		testFaultConfig.configure(func(c *faultConfig) { c.failPrepare = true })
		if _, err := dao.Query(ctx, `SELECT id FROM fault_t`); !errors.Is(err, errInjectedFault) {
			t.Fatalf("query err=%v, want injected fault", err)
		}
	})

	t.Run("query", func(t *testing.T) {
		dao := openFaultDAO(t)
		testFaultConfig.configure(func(c *faultConfig) { c.failQuery = true })
		if _, err := dao.Query(ctx, `SELECT id FROM fault_t`); !errors.Is(err, errInjectedFault) {
			t.Fatalf("query err=%v, want injected fault", err)
		}
	})

	t.Run("exec", func(t *testing.T) {
		dao := openFaultDAO(t)
		testFaultConfig.configure(func(c *faultConfig) { c.failExec = true })
		_, err := dao.Builder().Table("fault_t").Where("id", "=", 1).Update(ctx, struct {
			Name string `db:"name"`
		}{Name: "x"})
		if !errors.Is(err, errInjectedFault) {
			t.Fatalf("update err=%v, want injected fault", err)
		}
	})

	t.Run("begin", func(t *testing.T) {
		dao := openFaultDAO(t)
		testFaultConfig.configure(func(c *faultConfig) { c.failBegin = true })
		called := false
		err := dao.Transaction(ctx, func(context.Context) error {
			called = true
			return nil
		})
		if !errors.Is(err, errInjectedFault) || !errors.Is(err, ErrTxBegin) || called {
			t.Fatalf("transaction err=%v called=%v, want injected fault + ErrTxBegin and callback not called", err, called)
		}
	})

	t.Run("commit", func(t *testing.T) {
		dao := openFaultDAO(t)
		testFaultConfig.configure(func(c *faultConfig) { c.failCommit = true })
		err := dao.Transaction(ctx, func(context.Context) error { return nil })
		if !errors.Is(err, errInjectedFault) || !errors.Is(err, ErrTxCommit) {
			t.Fatalf("commit err=%v, want injected fault + ErrTxCommit", err)
		}
	})

	t.Run("rollback", func(t *testing.T) {
		dao := openFaultDAO(t)
		testFaultConfig.configure(func(c *faultConfig) { c.failRollback = true })
		original := errors.New("forced rollback callback error")
		err := dao.Transaction(ctx, func(context.Context) error { return original })
		if !errors.Is(err, errInjectedFault) || !errors.Is(err, ErrTxRollback) || !errors.Is(err, original) {
			t.Fatalf("rollback err=%v, want injected fault + ErrTxRollback + original error", err)
		}
	})
}

// TestFaultInjection_CommitFailureRollsBack 锁定 DOC-10：Commit 失败后必须在同一条连接上补 ROLLBACK。
// 故障驱动的 Commit 直接返回错误、既不提交也不回滚（模拟驱动未自行回滚），
// 事务内写入的 name="pending" 必须在事务外不可见，且补偿成功时连接不被丢弃、可继续复用。
// 另覆盖两条边界：Commit 返回 driver.ErrBadConn（连接已被 database/sql 丢弃，不再补偿）、
// 补偿 ROLLBACK 自身失败（必须丢弃脏连接，错误同时携带提交错误与回滚错误）。
func TestFaultInjection_CommitFailureRollsBack(t *testing.T) {
	ctx := context.Background()
	readName := func(t *testing.T, dao *DBDao) string {
		t.Helper()
		var row struct {
			Name string `db:"name"`
		}
		if err := dao.Builder().Table("fault_t").Where("id", "=", 1).First(ctx, &row); err != nil {
			t.Fatalf("read fault_t after transaction: %v", err)
		}
		return row.Name
	}
	writePending := func(dao *DBDao) func(context.Context) error {
		return func(txCtx context.Context) error {
			_, err := dao.Exec(txCtx, `UPDATE fault_t SET name = ? WHERE id = ?`, "pending", 1)
			return err
		}
	}

	t.Run("驱动未自行回滚", func(t *testing.T) {
		dao := openFaultDAO(t)
		testFaultConfig.configure(func(c *faultConfig) { c.failCommit = true })
		err := dao.Transaction(ctx, writePending(dao))
		if !errors.Is(err, ErrTxCommit) || !errors.Is(err, errInjectedFault) {
			t.Fatalf("transaction err=%v, want ErrTxCommit + injected fault", err)
		}
		testFaultConfig.reset()
		if got := readName(t, dao); got != "row" {
			t.Fatalf("提交失败后未回滚：name=%q, want %q", got, "row")
		}
		if n := faultConnStats.closed.Load(); n != 0 {
			t.Fatalf("补偿成功却丢弃了连接：closed=%d, want 0", n)
		}
		// 连接仍可复用：后续事务正常提交并生效
		if err := dao.Transaction(ctx, func(txCtx context.Context) error {
			_, err := dao.Exec(txCtx, `UPDATE fault_t SET name = ? WHERE id = ?`, "committed", 1)
			return err
		}); err != nil {
			t.Fatalf("后续事务提交失败: %v", err)
		}
		if got := readName(t, dao); got != "committed" {
			t.Fatalf("后续事务未生效：name=%q, want %q", got, "committed")
		}
	})

	t.Run("提交返回坏连接", func(t *testing.T) {
		dao := openFaultDAO(t)
		testFaultConfig.configure(func(c *faultConfig) { c.failCommit = true; c.commitBadConn = true })
		err := dao.Transaction(ctx, writePending(dao))
		if !errors.Is(err, ErrTxCommit) || !errors.Is(err, driver.ErrBadConn) {
			t.Fatalf("transaction err=%v, want ErrTxCommit + driver.ErrBadConn", err)
		}
		if strings.Contains(err.Error(), "rollback after commit failure") {
			t.Fatalf("连接已被丢弃不应再补偿: %v", err)
		}
		if faultConnStats.closed.Load() == 0 {
			t.Fatal("坏连接未被丢弃")
		}
	})

	t.Run("补偿回滚失败丢弃连接", func(t *testing.T) {
		dao := openFaultDAO(t)
		testFaultConfig.configure(func(c *faultConfig) { c.failCommit = true })
		err := dao.Transaction(ctx, func(txCtx context.Context) error {
			if err := writePending(dao)(txCtx); err != nil {
				return err
			}
			// 写入成功后才注入 Exec 故障，使补偿 ROLLBACK 的执行阶段失败
			testFaultConfig.configure(func(c *faultConfig) { c.failExec = true })
			return nil
		})
		if !errors.Is(err, ErrTxCommit) || !errors.Is(err, errInjectedFault) {
			t.Fatalf("transaction err=%v, want ErrTxCommit + injected fault", err)
		}
		if !strings.Contains(err.Error(), "rollback after commit failure") {
			t.Fatalf("补偿失败未上报: %v", err)
		}
		if faultConnStats.closed.Load() == 0 {
			t.Fatal("补偿失败后脏连接未被丢弃")
		}
	})
}

// TestFaultInjection_RowsNext 验证 Rows.Next 注入故障后 Cursor/CursorBy 返回注入错误并释放连接，
// 以及 ScanStructClose 扫描全量行时上报注入错误。
func TestFaultInjection_RowsNext(t *testing.T) {
	ctx := context.Background()

	t.Run("cursor", func(t *testing.T) {
		dao := openFaultDAO(t)
		testFaultConfig.configure(func(c *faultConfig) { c.failNextAfter = 1 })
		var row struct {
			ID int `db:"id"`
		}
		count := 0
		var gotErr error
		for err := range dao.Builder().Table("fault_t").Select("id").OrderBy("id", "ASC").Cursor(ctx, &row) {
			if err != nil {
				gotErr = err
				break
			}
			count++
		}
		if !errors.Is(gotErr, errInjectedFault) || count != 1 {
			t.Fatalf("cursor err=%v count=%d, want injected fault after 1 row", gotErr, count)
		}
		assertCursorConnectionReleased(t, dao, "fault_t")
	})

	t.Run("cursor_by", func(t *testing.T) {
		dao := openFaultDAO(t)
		testFaultConfig.configure(func(c *faultConfig) { c.failNextAfter = 1 })
		var row struct {
			ID int `db:"id"`
		}
		count := 0
		var gotErr error
		for err := range dao.Builder().Table("fault_t").Select("id").CursorBy(ctx, &row, 2, "id") {
			if err != nil {
				gotErr = err
				break
			}
			count++
		}
		if !errors.Is(gotErr, errInjectedFault) || count != 1 {
			t.Fatalf("cursorBy err=%v count=%d, want injected fault after 1 row", gotErr, count)
		}
		assertCursorConnectionReleased(t, dao, "fault_t")
	})

	t.Run("scan_all_rows", func(t *testing.T) {
		dao := openFaultDAO(t)
		testFaultConfig.configure(func(c *faultConfig) { c.failNextAfter = 1 })
		rows, err := dao.Query(ctx, `SELECT id FROM fault_t ORDER BY id`)
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		var dest []struct {
			ID int `db:"id"`
		}
		if err := ScanStructClose(rows, &dest, nil); !errors.Is(err, errInjectedFault) {
			t.Fatalf("scan all rows err=%v, want injected fault (rows=%d)", err, len(dest))
		}
	})
}

// TestFaultInjection_ScanConversion 验证 ScanStructClose 扫描转换失败时返回 ErrScanConvert。
func TestFaultInjection_ScanConversion(t *testing.T) {
	dao := openFaultDAO(t)
	testFaultConfig.configure(func(c *faultConfig) { c.failScan = true })
	rows, err := dao.Query(context.Background(), `SELECT id FROM fault_t ORDER BY id`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	var dest struct {
		ID int `db:"id"`
	}
	if err := ScanStructClose(rows, &dest, nil); !errors.Is(err, ErrScanConvert) {
		t.Fatalf("scan err=%v, want ErrScanConvert", err)
	}
}
