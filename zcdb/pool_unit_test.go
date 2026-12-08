// 本文件为 Pool 的单元测试——AddSlave 锁粒度：
// 验证 sql.Open + Ping（网络往返）在写锁之外执行，不阻塞 PickReadDB 的读锁。
package zcdb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"sync"
	"testing"
	"time"
)

// blockingPingDriver 测试专用驱动：Open 返回的连接在 Ping 时阻塞，直到外部 close(release)。
// 用于在单元测试中模拟 AddSlave 的慢网络往返，验证其不持有写锁。
type blockingPingDriver struct {
	mu          sync.Mutex
	release     chan struct{}
	pingStarted chan struct{}
	pingOnce    sync.Once
}

func (d *blockingPingDriver) reset(release, pingStarted chan struct{}) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.release = release
	d.pingStarted = pingStarted
	d.pingOnce = sync.Once{}
}

func (d *blockingPingDriver) Open(name string) (driver.Conn, error) {
	return &blockingPingConn{driver: d}, nil
}

type blockingPingConn struct {
	driver *blockingPingDriver
}

func (c *blockingPingConn) Prepare(query string) (driver.Stmt, error) {
	return nil, errors.New("blockingPingConn: Prepare not supported")
}

func (c *blockingPingConn) Close() error { return nil }

func (c *blockingPingConn) Begin() (driver.Tx, error) {
	return nil, errors.New("blockingPingConn: Begin not supported")
}

// Ping 阻塞直到 release 关闭或 ctx 取消；首次调用时通知 pingStarted。
func (c *blockingPingConn) Ping(ctx context.Context) error {
	d := c.driver
	d.mu.Lock()
	release := d.release
	pingStarted := d.pingStarted
	d.mu.Unlock()

	d.pingOnce.Do(func() { close(pingStarted) })
	select {
	case <-release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

var (
	testBlockingPingDriver         = &blockingPingDriver{}
	registerBlockingPingDriverOnce sync.Once
)

// registerBlockingPingDriver 注册测试驱动（进程内仅一次，避免重复注册 panic）。
func registerBlockingPingDriver() {
	registerBlockingPingDriverOnce.Do(func() {
		sql.Register("zcdb_test_blocking_ping_driver", testBlockingPingDriver)
	})
}

// TestPool_AddSlaveDoesNotBlockPickReadDB 验证 AddSlave 的 Ping 阻塞期间 PickReadDB 不被写锁阻塞：
// 旧实现将 sql.Open + Ping 置于写锁内，慢网络下所有读路由停顿；修复后锁外建连，
// 仅在连接验证成功后短暂持锁追加。
func TestPool_AddSlaveDoesNotBlockPickReadDB(t *testing.T) {
	registerBlockingPingDriver()
	release := make(chan struct{})
	pingStarted := make(chan struct{})
	testBlockingPingDriver.reset(release, pingStarted)

	master, err := sql.Open("zcdb_test_blocking_ping_driver", "master")
	if err != nil {
		t.Fatalf("open master failed: %v", err)
	}
	cleanupTestResource(t, "master", master.Close)
	pool := &Pool{
		master:                master,
		driverName:            "zcdb_test_blocking_ping_driver",
		slaveStrategy:         &RandomStrategy{},
		maxOpenConns:          50,
		maxIdleConns:          50,
		connMaxLifetimeSecond: 600,
	}

	// AddSlave 将阻塞在 Ping（模拟慢网络）
	addDone := make(chan error, 1)
	go func() {
		addDone <- pool.AddSlave("slave1")
	}()

	// 等待 Ping 实际开始（旧实现此刻已持有写锁）
	select {
	case <-pingStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("AddSlave did not reach Ping in time")
	}

	// AddSlave 仍阻塞期间，PickReadDB 必须立即返回（旧实现在此阻塞直至 AddSlave 完成）
	pickDone := make(chan struct{})
	go func() {
		_ = pool.PickReadDB()
		close(pickDone)
	}()
	select {
	case <-pickDone:
		// 锁外 Open+Ping：读路由不被阻塞
	case <-time.After(200 * time.Millisecond):
		t.Fatal("PickReadDB blocked while AddSlave is pinging (write lock held during network IO)")
	}

	// 释放 Ping，AddSlave 正常完成并追加从库
	close(release)
	select {
	case err := <-addDone:
		if err != nil {
			t.Fatalf("AddSlave error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("AddSlave did not complete after release")
	}
	if got := pool.PickReadDB(); got == pool.master {
		t.Errorf("expected PickReadDB to return the newly added slave")
	}
}

// TestPool_NewPoolConnectTimeout 验证 NewPool 的主库 Ping 受 ConnectTimeout 限时（ZCDB-03 回归锁定：
// 修复前 Ping 无超时，不可达主机静默丢包时启动长时间挂起）。
// 采用单元测试的原因：超时行为依赖“阻塞式 Ping”模拟（静默丢包主机在集成环境无法稳定复现），
// 复用包内 blockingPingDriver 可确定性验证。
func TestPool_NewPoolConnectTimeout(t *testing.T) {
	registerBlockingPingDriver()
	release := make(chan struct{}) // 永不关闭：模拟不可达主机的静默丢包
	pingStarted := make(chan struct{})
	testBlockingPingDriver.reset(release, pingStarted)

	start := time.Now()
	_, err := NewPool(PoolConfig{
		DriverName:     "zcdb_test_blocking_ping_driver",
		DSN:            "master",
		ConnectTimeout: 100 * time.Millisecond,
	})
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("Ping 超时时 NewPool 应返回错误")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("NewPool 错误应保留 context.DeadlineExceeded，实际 %v", err)
	}
	if elapsed < 50*time.Millisecond || elapsed > 800*time.Millisecond {
		t.Fatalf("NewPool 耗时 %v 不在 100ms 配置的合理窗口 [50ms,800ms] 内", elapsed)
	}
}

// TestPool_AddSlaveConnectTimeout 验证 AddSlave 的 Ping 受池的 connectTimeout 限时（ZCDB-03），
// 且超时失败后不追加从库、读路由回退主库。
func TestPool_AddSlaveConnectTimeout(t *testing.T) {
	registerBlockingPingDriver()
	release := make(chan struct{}) // 永不关闭：模拟不可达从库
	pingStarted := make(chan struct{})
	testBlockingPingDriver.reset(release, pingStarted)

	master, err := sql.Open("zcdb_test_blocking_ping_driver", "master")
	if err != nil {
		t.Fatalf("open master failed: %v", err)
	}
	cleanupTestResource(t, "master", master.Close)
	pool := &Pool{
		master:                master,
		driverName:            "zcdb_test_blocking_ping_driver",
		slaveStrategy:         &RandomStrategy{},
		maxOpenConns:          50,
		maxIdleConns:          50,
		connMaxLifetimeSecond: 600,
		connectTimeout:        100 * time.Millisecond,
	}

	start := time.Now()
	err = pool.AddSlave("slave1")
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("Ping 超时时 AddSlave 应返回错误")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("AddSlave 错误应保留 context.DeadlineExceeded，实际 %v", err)
	}
	if elapsed < 50*time.Millisecond || elapsed > 800*time.Millisecond {
		t.Fatalf("AddSlave 耗时 %v 不在 100ms 配置的合理窗口 [50ms,800ms] 内", elapsed)
	}
	if got := pool.PickReadDB(); got != pool.master {
		t.Errorf("超时失败后无从库，PickReadDB 应回退主库")
	}
}

// TestPool_CloseIdempotentAndAddSlaveAfterClose 验证 Close 幂等与关闭后拒绝新增从库
// （ZCDB-04 回归锁定：修复前 Close 非幂等语义未定义，关闭后 AddSlave 仍能成功追加从库）。
func TestPool_CloseIdempotentAndAddSlaveAfterClose(t *testing.T) {
	registerBlockingPingDriver()
	release := make(chan struct{})
	close(release) // Ping 立即通过
	pingStarted := make(chan struct{})
	testBlockingPingDriver.reset(release, pingStarted)

	master, err := sql.Open("zcdb_test_blocking_ping_driver", "master")
	if err != nil {
		t.Fatalf("open master failed: %v", err)
	}
	pool := &Pool{
		master:                master,
		driverName:            "zcdb_test_blocking_ping_driver",
		slaveStrategy:         &RandomStrategy{},
		maxOpenConns:          50,
		maxIdleConns:          50,
		connMaxLifetimeSecond: 600,
		connectTimeout:        time.Second,
	}

	// 首次 Close 执行实际清理
	if err := pool.Close(); err != nil {
		t.Fatalf("首次 Close 不应报错: %v", err)
	}
	// 重复 Close 幂等返回 nil
	if err := pool.Close(); err != nil {
		t.Errorf("重复 Close 应幂等返回 nil，实际: %v", err)
	}
	// Close 后 AddSlave 快速失败，不形成“池已关闭但持有活从库”的不一致状态
	if err := pool.AddSlave("slave1"); !errors.Is(err, ErrPoolClosed) {
		t.Errorf("Close 后 AddSlave 应返回 ErrPoolClosed，实际: %v", err)
	}
}

// TestPool_AddSlaveCloseRace 验证 AddSlave 的 Ping 网络往返期间 Close 完成时，
// AddSlave 在锁内复检 closed 并关闭新从库、返回 errPoolClosed（修复前：新从库被
// 追加进已关闭的池，此后永不被 Close，造成连接泄漏）。
func TestPool_AddSlaveCloseRace(t *testing.T) {
	registerBlockingPingDriver()
	release := make(chan struct{})
	pingStarted := make(chan struct{})
	testBlockingPingDriver.reset(release, pingStarted)

	master, err := sql.Open("zcdb_test_blocking_ping_driver", "master")
	if err != nil {
		t.Fatalf("open master failed: %v", err)
	}
	cleanupTestResource(t, "master", master.Close)
	pool := &Pool{
		master:                master,
		driverName:            "zcdb_test_blocking_ping_driver",
		slaveStrategy:         &RandomStrategy{},
		maxOpenConns:          50,
		maxIdleConns:          50,
		connMaxLifetimeSecond: 600,
		connectTimeout:        time.Second,
	}

	// AddSlave 阻塞在 Ping（模拟慢网络，已通过入口处的 closed 快速检查）
	addDone := make(chan error, 1)
	go func() {
		addDone <- pool.AddSlave("slave1")
	}()

	select {
	case <-pingStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("AddSlave did not reach Ping in time")
	}

	// Ping 阻塞期间 Close 完成（置 closed、清空 slaves）
	if err := pool.Close(); err != nil {
		t.Fatalf("Close error: %v", err)
	}

	// 释放 Ping：AddSlave 锁内复检 closed，应关闭新从库并返回 errPoolClosed
	close(release)
	select {
	case err := <-addDone:
		if !errors.Is(err, ErrPoolClosed) {
			t.Fatalf("AddSlave 在 Ping 期间遭遇 Close 应返回 ErrPoolClosed，实际: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("AddSlave did not complete after release")
	}

	// 已关闭的池不应持有任何从库
	if got := pool.PickReadDB(); got != pool.master {
		t.Errorf("关闭后 PickReadDB 应回退主库，实际返回从库")
	}
}

// TestPool_AddSlaveUnknownDriver 验证 AddSlave 在驱动未注册时经 sql.Open 失败返回错误，
// 且不把从库写入池。
func TestPool_AddSlaveUnknownDriver(t *testing.T) {
	master, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open master failed: %v", err)
	}
	cleanupTestResource(t, "master", master.Close)

	pool := &Pool{
		master:     master,
		driverName: "zcdb_test_driver_never_registered",
	}
	if err := pool.AddSlave("slave1"); err == nil {
		t.Fatal("未知驱动时 AddSlave 应返回 sql.Open 错误")
	}
	if got := pool.PickReadDB(); got != pool.master {
		t.Error("AddSlave 失败后不应把从库写入池")
	}
}

// closeErrConn 测试专用驱动连接：Close 恒返回 errForcedConnClose，
// 用于验证 Pool.Close 把主库/从库关闭失败的原始错误上报调用方。
type closeErrConn struct{}

// errForcedConnClose 是 closeErrConn.Close 返回的哨兵错误。
var errForcedConnClose = errors.New("forced conn close error")

func (closeErrConn) Prepare(query string) (driver.Stmt, error) {
	return nil, errors.New("closeErrConn: Prepare not supported")
}

func (closeErrConn) Close() error { return errForcedConnClose }

func (closeErrConn) Begin() (driver.Tx, error) {
	return nil, errors.New("closeErrConn: Begin not supported")
}

// closeErrDriver 测试专用驱动：Open 返回 Close 恒失败的连接。
type closeErrDriver struct{}

func (closeErrDriver) Open(name string) (driver.Conn, error) { return closeErrConn{}, nil }

var (
	registerCloseErrDriverOnce sync.Once
)

// registerCloseErrDriver 注册测试驱动（进程内仅一次）。
func registerCloseErrDriver() {
	registerCloseErrDriverOnce.Do(func() {
		sql.Register("zcdb_test_close_err_driver", closeErrDriver{})
	})
}

// openCloseErrDB 打开一个使用 closeErrDriver 的 *sql.DB，并通过一次 Ping 让连接进入空闲池
// （database/sql 惰性建连：真实连接必须先被使用，Close 时才有连接可关）。
func openCloseErrDB(t *testing.T, name string) *sql.DB {
	t.Helper()
	registerCloseErrDriver()
	db, err := sql.Open("zcdb_test_close_err_driver", name)
	if err != nil {
		t.Fatalf("open %s failed: %v", name, err)
	}
	if err := db.PingContext(context.Background()); err != nil {
		t.Fatalf("ping %s failed: %v", name, err)
	}
	return db
}

// TestPool_CloseReportsConnCloseError 验证 Pool.Close 如实上报主库与从库的连接关闭错误：
// 主库关闭失败写入 firstErr；主库正常而从库关闭失败时同样上报（两个分支分别覆盖）。
func TestPool_CloseReportsConnCloseError(t *testing.T) {
	t.Run("master_close_error", func(t *testing.T) {
		pool := &Pool{master: openCloseErrDB(t, "master")}
		if err := pool.Close(); !errors.Is(err, errForcedConnClose) {
			t.Fatalf("主库关闭失败应上报原始错误，实际 %v", err)
		}
	})
	t.Run("slave_close_error", func(t *testing.T) {
		master, err := sql.Open("sqlite", ":memory:")
		if err != nil {
			t.Fatalf("open master failed: %v", err)
		}
		if err := master.PingContext(context.Background()); err != nil {
			t.Fatalf("ping master failed: %v", err)
		}
		pool := &Pool{master: master, slaves: []*sql.DB{openCloseErrDB(t, "slave")}}
		if err := pool.Close(); !errors.Is(err, errForcedConnClose) {
			t.Fatalf("从库关闭失败应上报原始错误，实际 %v", err)
		}
	})
}

// errForcedPingFailure 是 failingPingDriver 注入的 Ping 失败原因。
var errForcedPingFailure = errors.New("zcdb test: forced ping failure")

// failingPingDriver 测试专用驱动：Open 成功、Ping 固定失败，用于验证 ErrPoolConnect 的包装：
// 错误信息应同时可 errors.Is 到 ErrPoolConnect 与底层驱动错误。
type failingPingDriver struct{}

func (failingPingDriver) Open(string) (driver.Conn, error) { return failingPingConn{}, nil }

type failingPingConn struct{}

func (failingPingConn) Prepare(string) (driver.Stmt, error) { return nil, errForcedPingFailure }
func (failingPingConn) Close() error                        { return nil }
func (failingPingConn) Begin() (driver.Tx, error)           { return nil, errForcedPingFailure }
func (failingPingConn) Ping(context.Context) error          { return errForcedPingFailure }

var registerFailingPingDriverOnce sync.Once

// registerFailingPingDriver 注册强制 Ping 失败的测试驱动（进程内仅一次）。
func registerFailingPingDriver() {
	registerFailingPingDriverOnce.Do(func() {
		sql.Register("zcdb_test_ping_fail_driver", failingPingDriver{})
	})
}

// TestPool_ErrorSentinels 验证连接池自身的错误均为可导出哨兵，且底层错误仍可 errors.Is：
// 配置缺失（ErrDriverNameRequired/ErrDSNRequired）、连接失败（ErrPoolConnect + 驱动错误）、
// 池已关闭（ErrPoolClosed）。AddSlave 的 Ping 失败同样包装为 ErrPoolConnect。
func TestPool_ErrorSentinels(t *testing.T) {
	registerFailingPingDriver()

	t.Run("driver_name_required", func(t *testing.T) {
		if _, err := NewPool(PoolConfig{}); !errors.Is(err, ErrDriverNameRequired) {
			t.Fatalf("缺 DriverName 应返回 ErrDriverNameRequired，实际 %v", err)
		}
	})
	t.Run("dsn_required", func(t *testing.T) {
		if _, err := NewPool(PoolConfig{DriverName: "sqlite"}); !errors.Is(err, ErrDSNRequired) {
			t.Fatalf("缺 DSN 应返回 ErrDSNRequired，实际 %v", err)
		}
	})
	t.Run("master_ping_failed", func(t *testing.T) {
		_, err := NewPool(PoolConfig{DriverName: "zcdb_test_ping_fail_driver", DSN: "dsn"})
		if !errors.Is(err, ErrPoolConnect) || !errors.Is(err, errForcedPingFailure) {
			t.Fatalf("主库 Ping 失败应同时匹配 ErrPoolConnect 与驱动错误，实际 %v", err)
		}
	})
	t.Run("add_slave_ping_failed", func(t *testing.T) {
		master, err := sql.Open("sqlite", ":memory:")
		if err != nil {
			t.Fatalf("open master failed: %v", err)
		}
		cleanupTestResource(t, "master", master.Close)
		pool := &Pool{
			master:                master,
			driverName:            "zcdb_test_ping_fail_driver",
			maxOpenConns:          1,
			maxIdleConns:          1,
			connMaxLifetimeSecond: 1,
			connectTimeout:        time.Second,
		}
		if err := pool.AddSlave("dsn"); !errors.Is(err, ErrPoolConnect) || !errors.Is(err, errForcedPingFailure) {
			t.Fatalf("从库 Ping 失败应同时匹配 ErrPoolConnect 与驱动错误，实际 %v", err)
		}
	})
	t.Run("pool_closed", func(t *testing.T) {
		pool, err := NewPool(PoolConfig{DriverName: "sqlite", DSN: ":memory:"})
		if err != nil {
			t.Fatalf("NewPool 失败: %v", err)
		}
		if err := pool.Close(); err != nil {
			t.Fatalf("Close 失败: %v", err)
		}
		if err := pool.AddSlave(":memory:"); !errors.Is(err, ErrPoolClosed) {
			t.Fatalf("Close 后 AddSlave 应返回 ErrPoolClosed，实际 %v", err)
		}
	})
}
