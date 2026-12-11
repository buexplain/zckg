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
		addDone <- pool.AddSlave(context.Background(), "slave1")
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
		_ = pool.PickReadDB(context.Background())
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
	if got := pool.PickReadDB(context.Background()); got == pool.master {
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
	_, err := NewPool(context.Background(), PoolConfig{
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
	err = pool.AddSlave(context.Background(), "slave1")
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
	if got := pool.PickReadDB(context.Background()); got != pool.master {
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
	if err := pool.AddSlave(context.Background(), "slave1"); !errors.Is(err, ErrPoolClosed) {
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
		addDone <- pool.AddSlave(context.Background(), "slave1")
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
	if got := pool.PickReadDB(context.Background()); got != pool.master {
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
	if err := pool.AddSlave(context.Background(), "slave1"); err == nil {
		t.Fatal("未知驱动时 AddSlave 应返回 sql.Open 错误")
	}
	if got := pool.PickReadDB(context.Background()); got != pool.master {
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
		if _, err := NewPool(context.Background(), PoolConfig{}); !errors.Is(err, ErrDriverNameRequired) {
			t.Fatalf("缺 DriverName 应返回 ErrDriverNameRequired，实际 %v", err)
		}
	})
	t.Run("dsn_required", func(t *testing.T) {
		if _, err := NewPool(context.Background(), PoolConfig{DriverName: "sqlite"}); !errors.Is(err, ErrDSNRequired) {
			t.Fatalf("缺 DSN 应返回 ErrDSNRequired，实际 %v", err)
		}
	})
	t.Run("master_ping_failed", func(t *testing.T) {
		_, err := NewPool(context.Background(), PoolConfig{DriverName: "zcdb_test_ping_fail_driver", DSN: "dsn"})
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
		if err := pool.AddSlave(context.Background(), "dsn"); !errors.Is(err, ErrPoolConnect) || !errors.Is(err, errForcedPingFailure) {
			t.Fatalf("从库 Ping 失败应同时匹配 ErrPoolConnect 与驱动错误，实际 %v", err)
		}
	})
	t.Run("pool_closed", func(t *testing.T) {
		pool, err := NewPool(context.Background(), PoolConfig{DriverName: "sqlite", DSN: ":memory:"})
		if err != nil {
			t.Fatalf("NewPool 失败: %v", err)
		}
		if err := pool.Close(); err != nil {
			t.Fatalf("Close 失败: %v", err)
		}
		if err := pool.AddSlave(context.Background(), ":memory:"); !errors.Is(err, ErrPoolClosed) {
			t.Fatalf("Close 后 AddSlave 应返回 ErrPoolClosed，实际 %v", err)
		}
	})
}

// ==================== ctx 传播与锁粒度 ====================

// TestPool_NewPool_CanceledCtx 验证 NewPool 在 ctx 已取消时立即返回且保留 context.Canceled：
// 旧签名没有 ctx，调用方对不可达主机只能等满 ConnectTimeout。
func TestPool_NewPool_CanceledCtx(t *testing.T) {
	registerBlockingPingDriver()
	release := make(chan struct{})
	pingStarted := make(chan struct{})
	testBlockingPingDriver.reset(release, pingStarted)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	_, err := NewPool(ctx, PoolConfig{
		DriverName: "zcdb_test_blocking_ping_driver",
		DSN:        "master",
		// 远大于断言窗口：证明打断来自 ctx 而非 ConnectTimeout
		ConnectTimeout: 30 * time.Second,
	})
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("ctx 已取消时 NewPool 应返回错误")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("NewPool 错误应保留 context.Canceled，实际 %v", err)
	}
	if elapsed > time.Second {
		t.Fatalf("ctx 已取消应立即返回，实际耗时 %v", elapsed)
	}
}

// TestPool_NewPool_CallerDeadlineWins 验证调用方 deadline 短于 ConnectTimeout 时以来访者为准：
// ConnectTimeout 是单次 Ping 的上限，与 ctx 取交集而不是覆盖它。
func TestPool_NewPool_CallerDeadlineWins(t *testing.T) {
	registerBlockingPingDriver()
	release := make(chan struct{})
	pingStarted := make(chan struct{})
	testBlockingPingDriver.reset(release, pingStarted)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := NewPool(ctx, PoolConfig{
		DriverName:     "zcdb_test_blocking_ping_driver",
		DSN:            "master",
		ConnectTimeout: 30 * time.Second,
	})
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("调用方 deadline 到期后 NewPool 应返回错误")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("NewPool 错误应保留 context.DeadlineExceeded，实际 %v", err)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("应被调用方 100ms deadline 打断，实际耗时 %v", elapsed)
	}
}

// TestPool_AddSlave_CanceledCtx 验证运行期热加载从库同样受 ctx 控制，
// 且失败后不把从库写入池、读路由仍回退主库。
func TestPool_AddSlave_CanceledCtx(t *testing.T) {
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
		master:         master,
		driverName:     "zcdb_test_blocking_ping_driver",
		slaveStrategy:  &RandomStrategy{},
		connectTimeout: 30 * time.Second,
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	err = pool.AddSlave(ctx, "slave1")
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("ctx 已取消时 AddSlave 应返回错误")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("AddSlave 错误应保留 context.Canceled，实际 %v", err)
	}
	if elapsed > time.Second {
		t.Fatalf("ctx 已取消应立即返回，实际耗时 %v", elapsed)
	}
	if got := pool.PickReadDB(context.Background()); got != pool.master {
		t.Error("AddSlave 失败后不应把从库写入池")
	}
}

// slowCloseConnector 测试专用 connector：Close 阻塞直到 release 关闭，
// 用于验证 Pool.Close 在锁外执行驱动 Close，不挡住读路由。
type slowCloseConnector struct {
	release chan struct{}
	started chan struct{}
	once    sync.Once
}

func (c *slowCloseConnector) Connect(context.Context) (driver.Conn, error) {
	return nil, errors.New("slowCloseConnector: Connect not supported")
}

func (c *slowCloseConnector) Driver() driver.Driver { return slowCloseDriver{} }

func (c *slowCloseConnector) Close() error {
	c.once.Do(func() { close(c.started) })
	<-c.release
	return nil
}

type slowCloseDriver struct{}

func (slowCloseDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("slowCloseDriver: Open not supported")
}

// TestPool_CloseDoesNotBlockPickReadDB 验证 Pool.Close 在锁外执行驱动 Close：
// 旧实现在写锁内 Close，驱动 Close 慢时 PickReadDB 卡在读锁上，
// 已取消 ctx 的查询走不到 QueryContext，ctx 取消被路由层吞掉。
func TestPool_CloseDoesNotBlockPickReadDB(t *testing.T) {
	conn := &slowCloseConnector{release: make(chan struct{}), started: make(chan struct{})}
	master := sql.OpenDB(conn)
	t.Cleanup(func() { _ = master.Close() })

	pool := &Pool{
		master:        master,
		slaveStrategy: &RandomStrategy{},
	}

	closeDone := make(chan error, 1)
	go func() { closeDone <- pool.Close() }()

	select {
	case <-conn.started:
	case <-time.After(3 * time.Second):
		t.Fatal("Pool.Close 未进入 connector.Close")
	}

	pickDone := make(chan struct{})
	go func() {
		_ = pool.PickReadDB(context.Background())
		close(pickDone)
	}()
	select {
	case <-pickDone:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Pool.Close 阻塞 connector.Close 期间 PickReadDB 未返回（写锁被持有）")
	}

	close(conn.release)
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close 失败: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("release 后 Close 未完成")
	}
}

// TestPool_PingDoesNotBlockClose 验证 Pool.Ping 在锁外逐个 Ping：
// 旧实现在读锁内 Ping，不可达从库会让 Close/AddSlave 的写锁长时间等待。
func TestPool_PingDoesNotBlockClose(t *testing.T) {
	registerBlockingPingDriver()
	release := make(chan struct{})
	pingStarted := make(chan struct{})
	testBlockingPingDriver.reset(release, pingStarted)

	master, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open master failed: %v", err)
	}
	cleanupTestResource(t, "master", master.Close)
	slowSlave, err := sql.Open("zcdb_test_blocking_ping_driver", "slow")
	if err != nil {
		t.Fatalf("open slow slave failed: %v", err)
	}
	cleanupTestResource(t, "slowSlave", slowSlave.Close)

	pool := &Pool{
		master:        master,
		slaves:        []*sql.DB{slowSlave},
		slaveStrategy: &RandomStrategy{},
	}

	pingCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pingDone := make(chan error, 1)
	go func() { pingDone <- pool.Ping(pingCtx) }()

	select {
	case <-pingStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("Pool.Ping 未进入慢从库")
	}

	closeDone := make(chan error, 1)
	go func() { closeDone <- pool.Close() }()

	select {
	case <-closeDone:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Pool.Ping 持读锁期间 Pool.Close 被写锁挡住")
	}

	cancel()
	<-pingDone
}

// ctxRecordingStrategy 测试专用策略：记录 Pick 收到的 ctx，用于验证透传。
type ctxRecordingStrategy struct {
	mu     sync.Mutex
	gotCtx context.Context
	calls  int
}

func (s *ctxRecordingStrategy) Pick(ctx context.Context, slaves []*sql.DB) *sql.DB {
	s.mu.Lock()
	s.gotCtx = ctx
	s.calls++
	s.mu.Unlock()
	if len(slaves) == 0 {
		return nil
	}
	return slaves[0]
}

// TestPool_PickReadDBPassesCtxToStrategy 验证 PickReadDB 把调用方 ctx 原样透传给
// SlaveStrategy.Pick，供需要 I/O 的策略（健康探测、读权重等）传播取消与截止时间。
func TestPool_PickReadDBPassesCtxToStrategy(t *testing.T) {
	type ctxKey struct{}
	ctx := context.WithValue(context.Background(), ctxKey{}, "marker")

	master, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open master failed: %v", err)
	}
	cleanupTestResource(t, "master", master.Close)
	slave, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open slave failed: %v", err)
	}
	cleanupTestResource(t, "slave", slave.Close)

	strategy := &ctxRecordingStrategy{}
	pool := &Pool{
		master:        master,
		slaves:        []*sql.DB{slave},
		slaveStrategy: strategy,
	}

	if got := pool.PickReadDB(ctx); got != slave {
		t.Fatalf("PickReadDB 应返回策略选中的从库")
	}

	strategy.mu.Lock()
	defer strategy.mu.Unlock()
	if strategy.calls != 1 {
		t.Fatalf("策略应被调用 1 次，实际 %d 次", strategy.calls)
	}
	if strategy.gotCtx == nil {
		t.Fatal("Pick 未收到 ctx")
	}
	if got := strategy.gotCtx.Value(ctxKey{}); got != "marker" {
		t.Fatalf("Pick 收到的 ctx 不是调用方 ctx，Value=%v", got)
	}
}

// TestPool_ScanLocation_ZeroValuePool 覆盖 scanLocation 的防御分支：
// 手工构造的零值 Pool（scanLoc 为 nil）必须回退 UTC，而不是返回 nil 时区。
func TestPool_ScanLocation_ZeroValuePool(t *testing.T) {
	p := &Pool{}
	if got := p.scanLocation(); got == nil || got.String() != "UTC" {
		t.Fatalf("零值 Pool 的 scanLocation() = %v, want UTC", got)
	}
}
