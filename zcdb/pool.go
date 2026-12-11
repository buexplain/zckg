package zcdb

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// defaultConnectTimeout 创建主库/从库连接时 Ping 验证的默认超时。
const defaultConnectTimeout = 5 * time.Second

// Pool 数据库连接池，封装主从 *sql.DB 的创建和配置。
// 生命周期约定：Close 幂等（重复调用返回 nil）；Close 后 AddSlave 返回 ErrPoolClosed；
// Close 后 Pick 仍返回已关闭的连接（后续查询报 sql: database is closed），详见 docs/concepts/execution-routing.md。
type Pool struct {
	mu            sync.RWMutex  // 保护 slaves 切片的并发读写
	master        *sql.DB       // 主库连接（写操作 + 事务）
	slaves        []*sql.DB     // 从库连接列表（读操作，可为空）
	slaveStrategy SlaveStrategy // 从库选择策略
	driverName    string        // 驱动名称
	closed        atomic.Bool   // 关闭标记：Close 置位后 AddSlave 快速失败

	// 连接池配置（用于热加载从库时复用）
	maxOpenConns          int
	maxIdleConns          int
	connMaxLifetimeSecond int
	connectTimeout        time.Duration
	// scanLoc 是主库 DSN 推导出的「无时区时间文本」解释位置（建池时确定、不可变）。
	scanLoc *time.Location
}

// scanLocation 返回本连接池扫描文本时间列时使用的时区（包内使用，不对外暴露）。
// 由主库 DSN 推导（MySQL 取 loc 参数，其余驱动为 UTC），从库 DSN 不参与推导——
// 扫描路径无法区分结果集来自主库还是从库，读写分离部署应保持主从 DSN 的 loc 一致。
func (p *Pool) scanLocation() *time.Location {
	if p.scanLoc == nil {
		return time.UTC
	}
	return p.scanLoc
}

// PoolConfig 连接池配置。
type PoolConfig struct {
	DriverName            string        // 驱动名，传给 sql.Open: "mysql", "postgres", "sqlite3" 等
	DSN                   string        // 主库连接字符串
	SlaveDSNs             []string      // 从库连接字符串列表，为空则不分读写
	MaxOpenConns          int           // 最大打开连接数，默认 50（主库和每个从库独立应用）
	MaxIdleConns          int           // 最大空闲连接数，默认 50（主库和每个从库独立应用）
	ConnMaxLifetimeSecond int           // 连接最大存活秒数，默认 600（主库和每个从库独立应用）
	ConnectTimeout        time.Duration // 创建主库/从库时 Ping 验证的超时，默认 5s（防不可达主机导致启动长时间挂起）；<=0 取默认值
	SlaveStrategy         SlaveStrategy // 从库选择策略，默认 RandomStrategy
}

// NewPool 创建连接池（内部完成 sql.Open → 配置 → Ping）。
// DriverName 用于 sql.Open 打开主库连接。
// SlaveDSNs 中的每个 DSN 都会创建一个独立的从库 *sql.DB。
//
// ctx 控制建池全程的取消与截止时间，必须非 nil。ctx 已取消时立即返回，底层错误以 %w 包装，
// errors.Is(err, context.Canceled / context.DeadlineExceeded) 仍可匹配。
//
// ConnectTimeout 是单次 PingContext 的上限，不是整个 NewPool 的总超时。每次 Ping 各自执行
// context.WithTimeout(ctx, ConnectTimeout)，子 ctx 的 deadline 取
// min(ctx deadline, now+ConnectTimeout)：调用方 deadline 更短时以来访者为准，更长时仍受
// ConnectTimeout 约束，ctx 无 deadline 时行为与旧版一致。1 主 + N 从串行 Ping，各算各的，
// 总时长上限约 (1+N)×ConnectTimeout；要限制整体建池时长请用 ctx 自身的 deadline。
//
// ConnectTimeout 只在驱动遵守 PingContext 的 ctx 时有效：驱动在连接握手阶段无视 ctx 时，
// NewPool 仍会阻塞到驱动自行返回，此时只能靠调用方 ctx 的 deadline 表达意图。
func NewPool(ctx context.Context, cfg PoolConfig) (*Pool, error) {
	if cfg.DriverName == "" {
		return nil, ErrDriverNameRequired
	}
	if cfg.DSN == "" {
		return nil, ErrDSNRequired
	}

	// 默认值
	maxOpenConns := cfg.MaxOpenConns
	if maxOpenConns <= 0 {
		maxOpenConns = 50
	}
	maxIdleConns := cfg.MaxIdleConns
	if maxIdleConns <= 0 {
		maxIdleConns = 50
	}
	connMaxLifetimeSecond := cfg.ConnMaxLifetimeSecond
	if connMaxLifetimeSecond <= 0 {
		connMaxLifetimeSecond = 600
	}
	connectTimeout := cfg.ConnectTimeout
	if connectTimeout <= 0 {
		connectTimeout = defaultConnectTimeout
	}

	// 打开主库
	master, err := sql.Open(cfg.DriverName, cfg.DSN)
	if err != nil {
		return nil, fmt.Errorf("%w: open master: %w", ErrPoolConnect, err)
	}
	master.SetMaxOpenConns(maxOpenConns)
	master.SetMaxIdleConns(maxIdleConns)
	master.SetConnMaxLifetime(time.Duration(connMaxLifetimeSecond) * time.Second)

	// 验证主库连接（带超时：不可达主机静默丢包时防止启动长时间挂起）
	pingCtx, pingCancel := context.WithTimeout(ctx, connectTimeout)
	err = master.PingContext(pingCtx)
	pingCancel()
	if err != nil {
		_ = master.Close()
		return nil, fmt.Errorf("%w: ping master: %w", ErrPoolConnect, err)
	}

	pool := &Pool{
		master:                master,
		driverName:            cfg.DriverName,
		scanLoc:               scanLocFromDSN(cfg.DriverName, cfg.DSN),
		maxOpenConns:          maxOpenConns,
		maxIdleConns:          maxIdleConns,
		connMaxLifetimeSecond: connMaxLifetimeSecond,
		connectTimeout:        connectTimeout,
	}

	// 从库选择策略
	if cfg.SlaveStrategy != nil {
		pool.slaveStrategy = cfg.SlaveStrategy
	} else {
		pool.slaveStrategy = &RandomStrategy{}
	}

	// 打开从库
	for _, dsn := range cfg.SlaveDSNs {
		if err := pool.AddSlave(ctx, dsn); err != nil {
			_ = pool.Close()
			return nil, fmt.Errorf("zcdb: open slave failed: %w", err)
		}
	}

	return pool, nil
}

// AddSlave 动态添加从库连接。可在运行期调用，热加载从库。
// 内部使用 sync.RWMutex 保护 slaves 切片，并发安全。
// 新添加的从库同样应用 MaxOpenConns / MaxIdleConns / ConnMaxLifetimeSecond 配置。
// sql.Open + Ping（网络往返，可达数秒）在写锁之外执行：先取驱动名与池参数快照，
// 连接验证成功后才短暂持锁 append——运行期 AddSlave 失败不影响已建连接，
// 且不阻塞 PickReadDB/Ping 的读锁；Ping 失败时 Close 新连接防止泄漏。
//
// ctx 语义同 NewPool：控制本次建连的取消与截止时间，必须非 nil。本方法只 Ping 一次，
// 子 ctx 的 deadline 取 min(ctx deadline, now+connectTimeout)；要限制多次 AddSlave 的
// 总时长请用 ctx 自身的 deadline。
func (p *Pool) AddSlave(ctx context.Context, dsn string) error {
	// 已关闭的池拒绝新增从库，避免形成“池已关闭但持有活从库”的不一致状态
	if p.closed.Load() {
		return ErrPoolClosed
	}

	// 读锁内取参数快照，网络 IO 在释放锁后执行
	p.mu.RLock()
	driverName := p.driverName
	maxOpenConns := p.maxOpenConns
	maxIdleConns := p.maxIdleConns
	connMaxLifetimeSecond := p.connMaxLifetimeSecond
	connectTimeout := p.connectTimeout
	p.mu.RUnlock()

	if connectTimeout <= 0 {
		connectTimeout = defaultConnectTimeout
	}

	db, err := sql.Open(driverName, dsn)
	if err != nil {
		return fmt.Errorf("%w: open slave: %w", ErrPoolConnect, err)
	}
	db.SetMaxOpenConns(maxOpenConns)
	db.SetMaxIdleConns(maxIdleConns)
	db.SetConnMaxLifetime(time.Duration(connMaxLifetimeSecond) * time.Second)

	// 带超时的 Ping：不可达主机静默丢包时防止热加载长时间挂起
	pingCtx, pingCancel := context.WithTimeout(ctx, connectTimeout)
	err = db.PingContext(pingCtx)
	pingCancel()
	if err != nil {
		_ = db.Close()
		return fmt.Errorf("%w: ping slave: %w", ErrPoolConnect, err)
	}

	// 验证成功后短暂持写锁追加。锁内复检 closed：Ping 网络往返期间 Close 可能已完成
	// （置 closed=true、清空 slaves），若不复检会把一个活从库追加进已关闭的池，
	// 该从库此后永远不会被任何 Close 关闭（Close 幂等已返回）。复检命中则关闭新从库并返回错误。
	p.mu.Lock()
	if p.closed.Load() {
		p.mu.Unlock()
		_ = db.Close()
		return ErrPoolClosed
	}
	p.slaves = append(p.slaves, db)
	p.mu.Unlock()
	return nil
}

// Ping 依次验证主库与全部从库的连通性：先 Ping 主库，成功后逐个 Ping 从库，
// 任一失败立即返回该错误；无从库时仅验证主库。使用调用方 ctx 控制超时与取消。
// 从库列表在读锁内快照、锁外逐个 Ping：慢从库不会挡住 AddSlave/Close 的写锁。
// 与 Close 并发时可能 Ping 到已关闭的从库，此时返回 sql: database is closed。
func (p *Pool) Ping(ctx context.Context) error {
	if err := p.master.PingContext(ctx); err != nil {
		return err
	}
	p.mu.RLock()
	slaves := append([]*sql.DB(nil), p.slaves...)
	p.mu.RUnlock()

	for _, s := range slaves {
		if err := s.PingContext(ctx); err != nil {
			return err
		}
	}
	return nil
}

// Close 关闭连接池（主库 + 所有从库）。
// 幂等：首次关闭执行实际清理并置位 closed 标记，重复调用直接返回 nil。
// Close 后 AddSlave 返回 ErrPoolClosed；Pick 仍返回已关闭连接（后续查询报
// sql: database is closed，签名所限不做快速失败），调用方应确保 Close 后不再使用池。
//
// 从库列表在写锁内摘除、锁外逐个 Close：驱动的 Close 慢时不会挡住
// PickReadDB/PickWriteDB 的读锁，已取消 ctx 的查询不会被路由层卡住。
// Close 本身不可取消（database/sql 的 sql.DB.Close 无 ctx 版本）。
func (p *Pool) Close() error {
	if !p.closed.CompareAndSwap(false, true) {
		return nil // 已关闭，幂等返回
	}

	p.mu.Lock()
	master := p.master
	slaves := p.slaves
	p.slaves = nil
	p.mu.Unlock()

	var firstErr error
	if master != nil {
		firstErr = master.Close()
	}
	for _, slave := range slaves {
		if err := slave.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// PickReadDB 选择读操作的目标连接（不感知事务，事务检测由调用方 DBDao 处理）。
// 无从库配置或策略返回 nil 时，降级返回主库。
// ctx 透传给 SlaveStrategy.Pick，供需要 I/O 的策略传播取消与截止时间；ctx 必须非 nil。
func (p *Pool) PickReadDB(ctx context.Context) *sql.DB {
	p.mu.RLock()
	slaves := p.slaves
	p.mu.RUnlock()

	if len(slaves) == 0 {
		return p.master
	}

	db := p.slaveStrategy.Pick(ctx, slaves)
	if db == nil {
		// 策略返回 nil，兜底降级到主库
		return p.master
	}
	return db
}

// PickWriteDB 选择写操作的目标连接（始终返回主库）。
// 固定返回主库、不经过 SlaveStrategy，没有可传播 ctx 的环节，故不接收 ctx。
func (p *Pool) PickWriteDB() *sql.DB {
	return p.master
}
