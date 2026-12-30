package integration

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/buexplain/zckg/zccron"

	"github.com/redis/go-redis/v9"
)

// 本文件是集成测试的脚手架：真 Redis 守卫、实例进程的拉起与结果回收、
// 子进程里的四种场景（run / stop / outage / dynamic）。用例只表达"要证明什么"。

const (
	// workerEnv 子进程标记：置位时 TestInstanceWorker 按环境变量里的配置跑一个实例
	workerEnv = "ZCCRON_IT_WORKER"
	// resultTag 子进程把结果打成一行带该前缀的 JSON，父进程从输出里捞出来
	resultTag = "ZCCRON_IT_RESULT"
	// redisAddrEnv 测试用 Redis 地址
	redisAddrEnv = "ZCCRON_TEST_REDIS_ADDR"

	scenarioRun     = "run"
	scenarioStop    = "stop"
	scenarioOutage  = "outage"
	scenarioDynamic = "dynamic"

	// instanceSlack 实例自身收尾的预算：进程启动、Stop 与结果序列化都算在 DurationMs 之外
	instanceSlack = 60 * time.Second
)

// instanceSpec 一个真实进程实例的配置，经环境变量传给子进程
type instanceSpec struct {
	ID        string `json:"id"`
	Scenario  string `json:"scenario"`
	RedisAddr string `json:"redisAddr,omitempty"`
	KeyPrefix string `json:"keyPrefix"`
	JobName   string `json:"jobName"`
	// JobID 非空时注册自定义句柄；第二个任务另见 SecondJobID
	JobID string `json:"jobID,omitempty"`
	// Expression 该实例主任务的表达式（第二个任务另见 SecondExpression）；
	// 不同实例可用不同表达式证明"互不挡"
	Expression string `json:"expression"`
	// Local 用 NewLocal（锁与标记都在进程内），不碰 Redis
	Local bool   `json:"local,omitempty"`
	Owner string `json:"owner,omitempty"`
	// LockTTLMs 经 WithLockTTL 覆盖任务锁 TTL 的推导口径（min=max=该值）；0 表示按周期推导
	LockTTLMs int `json:"lockTTLMs,omitempty"`
	// StuckDiv 覆盖"持锁者已死"的 PTTL 除数；0 表示默认 3
	StuckDiv int `json:"stuckDivisor,omitempty"`
	// JobLockTTLMs 经 Job.LockTTL 为该任务名钉死锁 TTL；0 表示不钉死。
	// 与 LockTTLMs 的区别：它是任务级的、只影响这一条任务名，其它任务仍按周期推导
	JobLockTTLMs int `json:"jobLockTTLms,omitempty"`
	// RunMillis 任务体耗时；0 表示立刻返回
	RunMillis int `json:"runMillis,omitempty"`
	// WaitCtx 任务体等 ctx.Done() 后返回，用于证明失锁时任务被中止
	WaitCtx bool `json:"waitCtx,omitempty"`
	// DurationMs 实例运行时长（run / dynamic 场景）
	DurationMs int `json:"durationMs"`
	// UnregisterAfterMs dynamic 场景：注册后过多久用 Unregister 摘掉这条任务；
	// 0 表示一直挂到实例结束
	UnregisterAfterMs int `json:"unregisterAfterMs,omitempty"`
	// 第二个任务：同一实例里挂两条任务，才能同时证明"长任务被等完"与"排空期间不再触发"
	SecondJobName    string `json:"secondJobName,omitempty"`
	SecondExpression string `json:"secondExpression,omitempty"`
	SecondRunMillis  int    `json:"secondRunMillis,omitempty"`
	SecondJobID      string `json:"secondJobID,omitempty"`
}

func (s instanceSpec) lockTTL() time.Duration { return time.Duration(s.LockTTLMs) * time.Millisecond }
func (s instanceSpec) jobLockTTL() time.Duration {
	return time.Duration(s.JobLockTTLMs) * time.Millisecond
}
func (s instanceSpec) bodyDuration() time.Duration {
	return time.Duration(s.RunMillis) * time.Millisecond
}
func (s instanceSpec) lifetime() time.Duration { return time.Duration(s.DurationMs) * time.Millisecond }

// execRecord 一次任务执行的现场：谁、什么时候开始、什么时候结束（Unix 纳秒）、ctx 怎么了
type execRecord struct {
	Instance  string `json:"instance"`
	Job       string `json:"job"`
	StartUnix int64  `json:"startUnixNano"`
	EndUnix   int64  `json:"endUnixNano"`
	// DurationNanos 本次执行的真实耗时，由子进程用单调时钟量出：
	// 墙钟被回拨时（WSL、NTP 校正）EndUnix-StartUnix 会算出负数
	DurationNanos int64  `json:"durationNanos,omitempty"`
	CtxErr        string `json:"ctxErr,omitempty"`
	Cause         string `json:"cause,omitempty"`
	// LostLock 任务 ctx 是否以 zccron.ErrLockLost 取消（由子进程用 errors.Is 判定）
	LostLock bool `json:"lostLock,omitempty"`
}

// logRecord 子进程捕获的一条 slog 输出
type logRecord struct {
	Level  string         `json:"level"`
	Msg    string         `json:"msg"`
	Unix   int64          `json:"unixNano"`
	Fields map[string]any `json:"fields,omitempty"`
	// at 本进程内捕获时保留带单调时钟的记录时刻，只用于算耗时（不参与 JSON）
	at time.Time
}

// since 本条日志相对某个时刻过了多久。优先用带单调时钟的记录时刻：
// 墙钟被回拨时 UnixNano 之差会算出负数，time.Sub 不会
func (l logRecord) since(t time.Time) time.Duration {
	if l.at.IsZero() {
		return time.Duration(l.Unix - t.UnixNano())
	}
	return l.at.Sub(t)
}

// instanceResult 子进程交回给父进程的事实：执行记录、日志、时间点与备注
type instanceResult struct {
	ID    string            `json:"id"`
	Execs []execRecord      `json:"execs"`
	Logs  []logRecord       `json:"logs"`
	Times map[string]int64  `json:"times,omitempty"`
	Notes map[string]string `json:"notes,omitempty"`
}

// logsWith 取文案包含 sub 的日志
func (r instanceResult) logsWith(sub string) []logRecord {
	var out []logRecord
	for _, l := range r.Logs {
		if strings.Contains(l.Msg, sub) {
			out = append(out, l)
		}
	}
	return out
}

// errorLogs 取全部 Error 级别日志：稳态断言要求告警通道为空
func (r instanceResult) errorLogs() []logRecord {
	var out []logRecord
	for _, l := range r.Logs {
		if l.Level == slog.LevelError.String() {
			out = append(out, l)
		}
	}
	return out
}

// errorsWith 取文案包含 sub 且级别为 Error 的日志：告警通道只收 Error
func (r instanceResult) errorsWith(sub string) []logRecord {
	var out []logRecord
	for _, l := range r.logsWith(sub) {
		if l.Level == slog.LevelError.String() {
			out = append(out, l)
		}
	}
	return out
}

// execsOf 取某任务的执行记录
func execsOf(res instanceResult, jobName string) []execRecord {
	var out []execRecord
	for _, e := range res.Execs {
		if e.Job == jobName {
			out = append(out, e)
		}
	}
	return out
}

// mergeExecs 汇总多个实例的执行记录，按开始时刻排序
func mergeExecs(results ...instanceResult) []execRecord {
	var all []execRecord
	for _, r := range results {
		all = append(all, r.Execs...)
	}
	slices.SortFunc(all, func(a, b execRecord) int { return cmp.Compare(a.StartUnix, b.StartUnix) })
	return all
}

// filterLogs 取文案包含 sub 的日志
func filterLogs(entries []logRecord, sub string) []logRecord {
	var out []logRecord
	for _, l := range entries {
		if strings.Contains(l.Msg, sub) {
			out = append(out, l)
		}
	}
	return out
}

// fieldOf 取结构化字段；字段静默消失与字段值错都是缺陷
func fieldOf(t *testing.T, l logRecord, key string) any {
	t.Helper()
	v, ok := l.Fields[key]
	if !ok {
		t.Fatalf("日志 %q 缺少字段 %q，实际字段 %v", l.Msg, key, l.Fields)
	}
	return v
}

// intField 取整型字段：slog 把 int 存成 int64，进程内捕获到的就是它
func intField(t *testing.T, l logRecord, key string) int {
	t.Helper()
	switch v := fieldOf(t, l, key).(type) {
	case int:
		return v
	case int64:
		return int(v)
	default:
		t.Fatalf("日志 %q 的字段 %q 应为整数，实际 %T(%v)", l.Msg, key, v, v)
		return 0
	}
}

// markerSegment 从周期标记 key 里取出归一调度片段：key = <锁 key>:ran:<片段>:<桶号>，
// 片段自己不含冒号，桶号是最后一段
func markerSegment(t *testing.T, key string) string {
	t.Helper()
	idx := strings.Index(key, ":ran:")
	if idx < 0 {
		t.Fatalf("标记 key %q 里没有 :ran: 段", key)
	}
	rest := key[idx+len(":ran:"):]
	sep := strings.LastIndex(rest, ":")
	if sep <= 0 {
		t.Fatalf("标记 key %q 里读不出归一调度片段", key)
	}
	return rest[:sep]
}

// noop 立刻返回的任务体
func noop(context.Context) error { return nil }

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// redisAddr 测试用 Redis 地址
func redisAddr() string {
	if addr := os.Getenv(redisAddrEnv); addr != "" {
		return addr
	}
	return "127.0.0.1:6379"
}

// mustRedis 集成测试一律要真 Redis：不可达即失败，不跳过
func mustRedis(t *testing.T) redis.UniversalClient {
	t.Helper()
	client := redis.NewClient(&redis.Options{Addr: redisAddr()})
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Ping(context.Background()).Err(); err != nil {
		t.Fatalf("Redis 不可达（%v）：集成测试默认必跑、不跳过。请先启动 Redis"+
			"（docker run -d -p 6379:6379 redis:7），或用 %s 指向可用实例", err, redisAddrEnv)
	}
	return client
}

// newPrefix 每个用例一份独立的 key 前缀：用例之间不共享锁与周期标记
func newPrefix(t *testing.T) string {
	t.Helper()
	return fmt.Sprintf("itest-%s-%d-%d", strings.ReplaceAll(t.Name(), "/", "_"), os.Getpid(), time.Now().UnixNano())
}

// cleanPrefix 用例结束后清掉该前缀下的全部 key
func cleanPrefix(t *testing.T, client redis.UniversalClient, prefix string) {
	t.Helper()
	t.Cleanup(func() {
		ctx := context.Background()
		for _, key := range scanKeys(t, client, prefix+":*") {
			_ = client.Del(ctx, key).Err()
		}
	})
}

// scanKeys 按模式扫描 key
func scanKeys(t *testing.T, client redis.UniversalClient, pattern string) []string {
	t.Helper()
	ctx := context.Background()
	iter := client.Scan(ctx, 0, pattern, 200).Iterator()
	var keys []string
	for key := range iter.Vals(ctx) {
		keys = append(keys, key)
	}
	if err := iter.Err(); err != nil {
		t.Fatalf("扫描 %s 失败: %v", pattern, err)
	}
	return keys
}

// waitFor 轮询直到条件成立，超时即失败
func waitFor(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("等待 %v 后仍未成立：%s", d, what)
}

// logCollector 收集 slog 默认 logger 的输出。zccron 不带日志注入点、一律走 slog.Default()，
// 这里装上 handler 后断言的就是"调用方实际能看到什么"
type logCollector struct {
	mu      sync.Mutex
	entries []logRecord
}

func (c *logCollector) Enabled(context.Context, slog.Level) bool { return true }

func (c *logCollector) Handle(_ context.Context, r slog.Record) error {
	fields := make(map[string]any, r.NumAttrs())
	r.Attrs(func(a slog.Attr) bool {
		fields[a.Key] = a.Value.Any()
		return true
	})
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = append(c.entries, logRecord{
		Level:  r.Level.String(),
		Msg:    r.Message,
		Unix:   r.Time.UnixNano(),
		Fields: fields,
		at:     r.Time,
	})
	return nil
}

func (c *logCollector) WithAttrs([]slog.Attr) slog.Handler { return c }
func (c *logCollector) WithGroup(string) slog.Handler      { return c }

func (c *logCollector) snapshot() []logRecord {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]logRecord(nil), c.entries...)
}

// install 装成默认 logger，返回恢复函数
func (c *logCollector) install() func() {
	prev := slog.Default()
	slog.SetDefault(slog.New(c))
	return func() { slog.SetDefault(prev) }
}

// execRecorder 记录本实例的每一次执行
type execRecorder struct {
	spec    instanceSpec
	mu      sync.Mutex
	records []execRecord
	started chan struct{}
	once    sync.Once
}

func newExecRecorder(spec instanceSpec) *execRecorder {
	return &execRecorder{spec: spec, started: make(chan struct{})}
}

// body 生成任务执行体：按配置睡够时长，或等 ctx 被取消
func (r *execRecorder) body() func(context.Context) error {
	return func(ctx context.Context) error {
		started := time.Now()
		rec := execRecord{Instance: r.spec.ID, Job: r.spec.JobName, StartUnix: started.UnixNano()}
		r.once.Do(func() { close(r.started) })
		switch {
		case r.spec.WaitCtx:
			<-ctx.Done()
			rec.Cause = fmt.Sprint(context.Cause(ctx))
			rec.CtxErr = errText(ctx.Err())
			rec.LostLock = errors.Is(context.Cause(ctx), zccron.ErrLockLost)
		default:
			if d := r.spec.bodyDuration(); d > 0 {
				time.Sleep(d)
			}
			rec.CtxErr = errText(ctx.Err())
		}
		rec.EndUnix = time.Now().UnixNano()
		rec.DurationNanos = int64(time.Since(started))
		r.mu.Lock()
		r.records = append(r.records, rec)
		r.mu.Unlock()
		return nil
	}
}

func (r *execRecorder) snapshot() []execRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]execRecord(nil), r.records...)
}

// waitStarted 等第一次执行真正开始：证明调度跑起来了
func (r *execRecorder) waitStarted(t *testing.T, d time.Duration) {
	t.Helper()
	select {
	case <-r.started:
	case <-time.After(d):
		t.Fatalf("实例 %s 在 %v 内一次都没执行，调度未真正运行", r.spec.ID, d)
	}
}

// syncBuffer 并发安全的输出缓冲：子进程的 stdout/stderr 会被后台 goroutine 写
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// instance 一个正在运行的实例进程
type instance struct {
	spec instanceSpec
	cmd  *exec.Cmd
	out  *syncBuffer
	done chan struct{}
	err  error
}

// startInstance 拉起一个真实进程跑指定场景
func startInstance(t *testing.T, spec instanceSpec) *instance {
	t.Helper()
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatalf("序列化实例配置失败: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), spec.lifetime()+instanceSlack)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestInstanceWorker$", "-test.v")
	cmd.Env = append(os.Environ(), workerEnv+"="+string(raw))
	out := &syncBuffer{}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatalf("拉起实例 %s 失败: %v", spec.ID, err)
	}
	inst := &instance{spec: spec, cmd: cmd, out: out, done: make(chan struct{})}
	go func() {
		inst.err = cmd.Wait()
		close(inst.done)
	}()
	return inst
}

// wait 等实例结束并取回结果；进程失败或没交回结果都算本用例失败
func (i *instance) wait(t *testing.T) instanceResult {
	t.Helper()
	<-i.done
	if i.err != nil {
		t.Fatalf("实例 %s 失败: %v\n%s", i.spec.ID, i.err, i.out.String())
	}
	res, ok := parseResult(i.out.String())
	if !ok {
		t.Fatalf("实例 %s 没有交回结果行:\n%s", i.spec.ID, i.out.String())
	}
	return res
}

// kill 强杀实例：模拟持锁进程崩溃
func (i *instance) kill() {
	if i.cmd.Process != nil {
		_ = i.cmd.Process.Kill()
	}
}

// waitKilled 等被强杀的实例退出（不要求结果行）
func (i *instance) waitKilled(t *testing.T) {
	t.Helper()
	<-i.done
}

// parseResult 从子进程输出里捞出最后一条结果行
func parseResult(out string) (instanceResult, bool) {
	var res instanceResult
	found := false
	for _, line := range strings.Split(out, "\n") {
		idx := strings.Index(line, resultTag+" ")
		if idx < 0 {
			continue
		}
		payload := strings.TrimSpace(line[idx+len(resultTag)+1:])
		var r instanceResult
		if err := json.Unmarshal([]byte(payload), &r); err != nil {
			continue
		}
		res, found = r, true
	}
	return res, found
}

// TestInstanceWorker 是子进程入口：父进程用 -test.run 精确选中它，
// 环境变量里带一份 instanceSpec。父进程自己跑到它时跳过
func TestInstanceWorker(t *testing.T) {
	raw := os.Getenv(workerEnv)
	if raw == "" {
		t.Skip("仅供父进程通过 -test.run 拉起；父进程自身不执行场景")
	}
	var spec instanceSpec
	if err := json.Unmarshal([]byte(raw), &spec); err != nil {
		t.Fatalf("解析实例配置失败: %v", err)
	}
	res := runScenario(t, spec)
	payload, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("序列化结果失败: %v", err)
	}
	fmt.Printf("%s %s\n", resultTag, payload)
}

func runScenario(t *testing.T, spec instanceSpec) instanceResult {
	switch spec.Scenario {
	case scenarioRun:
		return scenarioRunInstance(t, spec)
	case scenarioStop:
		return scenarioStopInstance(t, spec)
	case scenarioOutage:
		return scenarioOutageInstance(t, spec)
	case scenarioDynamic:
		return scenarioDynamicInstance(t, spec)
	default:
		t.Fatalf("未知场景 %q", spec.Scenario)
		return instanceResult{}
	}
}

// newScheduler 按配置装配调度器：只用导出 API，选项按需覆盖
func newScheduler(t *testing.T, spec instanceSpec) *zccron.Scheduler {
	t.Helper()
	var opts []zccron.Option
	if spec.Owner != "" {
		opts = append(opts, zccron.WithOwner(spec.Owner))
	}
	if spec.LockTTLMs > 0 {
		opts = append(opts, zccron.WithLockTTL(spec.lockTTL(), spec.lockTTL(), 6))
	}
	if spec.StuckDiv > 0 {
		opts = append(opts, zccron.WithStuckPTTLDivisor(spec.StuckDiv))
	}
	if spec.Local {
		s, err := zccron.NewLocal(spec.KeyPrefix, opts...)
		if err != nil {
			t.Fatalf("实例 %s 构造调度器失败: %v", spec.ID, err)
		}
		return s
	}
	client := redis.NewClient(&redis.Options{Addr: spec.RedisAddr})
	t.Cleanup(func() { _ = client.Close() })
	s, err := zccron.New(client, spec.KeyPrefix, opts...)
	if err != nil {
		t.Fatalf("实例 %s 构造调度器失败: %v", spec.ID, err)
	}
	return s
}

// registerJobs 按配置注册任务（含可选的第二个任务），返回各自的执行记录器
func registerJobs(t *testing.T, s *zccron.Scheduler, spec instanceSpec) []*execRecorder {
	t.Helper()
	recs := []*execRecorder{newExecRecorder(spec)}
	if _, err := s.Register(zccron.Job{
		ID:         zccron.JobID(spec.JobID),
		Name:       spec.JobName,
		Expression: spec.Expression,
		LockTTL:    spec.jobLockTTL(),
		Run:        recs[0].body(),
	}); err != nil {
		t.Fatalf("实例 %s 注册任务失败: %v", spec.ID, err)
	}
	if spec.SecondJobName != "" {
		second := spec
		second.JobName = spec.SecondJobName
		second.Expression = spec.SecondExpression
		second.RunMillis = spec.SecondRunMillis
		second.WaitCtx = false
		rec := newExecRecorder(second)
		recs = append(recs, rec)
		if _, err := s.Register(zccron.Job{
			ID:         zccron.JobID(spec.SecondJobID),
			Name:       second.JobName,
			Expression: second.Expression,
			LockTTL:    spec.jobLockTTL(),
			Run:        rec.body(),
		}); err != nil {
			t.Fatalf("实例 %s 注册第二个任务失败: %v", spec.ID, err)
		}
	}
	return recs
}

func snapshotAll(recs []*execRecorder) []execRecord {
	var out []execRecord
	for _, r := range recs {
		out = append(out, r.snapshot()...)
	}
	return out
}

// scenarioRunInstance 跑一个正常调度的实例：注册任务、启动、跑满时长、停止
func scenarioRunInstance(t *testing.T, spec instanceSpec) instanceResult {
	logs := &logCollector{}
	defer logs.install()()
	s := newScheduler(t, spec)
	recs := registerJobs(t, s, spec)
	if err := s.StartScheduling(); err != nil {
		t.Fatalf("实例 %s StartScheduling 失败: %v", spec.ID, err)
	}
	time.Sleep(spec.lifetime())
	s.Stop()
	return instanceResult{ID: spec.ID, Execs: snapshotAll(recs), Logs: logs.snapshot()}
}

// scenarioDynamicInstance 运行期增删：开始触发时一条任务都没有，随后才用 Register 挂上去，
// 可选在运行中途用 Unregister 摘掉。运行期注册的任务与先注册的任务走的是同一套闸门，
// 交回的时刻让父进程能判断"哪些执行发生在移除之后"
func scenarioDynamicInstance(t *testing.T, spec instanceSpec) instanceResult {
	logs := &logCollector{}
	defer logs.install()()
	s := newScheduler(t, spec)
	if err := s.StartScheduling(); err != nil {
		t.Fatalf("实例 %s StartScheduling 失败: %v", spec.ID, err)
	}

	rec := newExecRecorder(spec)
	times := map[string]int64{"registeredAt": time.Now().UnixNano()}
	id, err := s.Register(zccron.Job{Name: spec.JobName, Expression: spec.Expression, LockTTL: spec.jobLockTTL(), Run: rec.body()})
	if err != nil {
		t.Fatalf("实例 %s 运行期注册失败: %v", spec.ID, err)
	}

	if wait := time.Duration(spec.UnregisterAfterMs) * time.Millisecond; wait > 0 {
		time.Sleep(wait)
		// 对齐到两次 tick 之间，确保调用 Unregister 时没有已派发但尚未进入任务体的触发，
		// 这样"调用后出现的执行"才能直接判为移除失效
		for {
			since := time.Duration(time.Now().UnixNano() % int64(time.Second))
			if since >= 300*time.Millisecond && since <= 700*time.Millisecond {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		calledAt := time.Now().UnixNano()
		if !s.Unregister(id) {
			t.Fatalf("实例 %s Unregister 应返回 true", spec.ID)
		}
		returnedAt := time.Now().UnixNano()
		times["unregisteredAt"] = calledAt
		times["unregisterReturnedAt"] = returnedAt
		times["unregisterTookNs"] = returnedAt - calledAt
		time.Sleep(spec.lifetime() - wait)
	} else {
		time.Sleep(spec.lifetime())
	}

	s.Stop()
	return instanceResult{ID: spec.ID, Execs: rec.snapshot(), Logs: logs.snapshot(), Times: times}
}

// scenarioStopInstance 在跑任务期间按调用方的两段式编排停止调度：
// 先 StopScheduling 停后续触发，中间隔一段模拟其它组件的排空，最后 Stop 等待在跑任务。
func scenarioStopInstance(t *testing.T, spec instanceSpec) instanceResult {
	logs := &logCollector{}
	defer logs.install()()
	s := newScheduler(t, spec)
	recs := registerJobs(t, s, spec)
	if err := s.StartScheduling(); err != nil {
		t.Fatalf("实例 %s StartScheduling 失败: %v", spec.ID, err)
	}
	recs[0].waitStarted(t, 15*time.Second)
	// 停止时刻对齐到两次 tick 之间（两条任务都是秒级表达式，tick 落在整秒）：
	// 紧贴上一拍，会把"已触发、执行体还没开始"的那一次误判成停调度失效；
	// 紧贴下一拍，StopScheduling 来不及停调度，那一拍会合法地跑一次。
	// 落在窗口内时下一拍必然落在模拟排空窗口里，断言照样有牙
	const (
		settleMin = 300 * time.Millisecond
		settleMax = 700 * time.Millisecond
	)
	for {
		since := time.Duration(time.Now().UnixNano() % int64(time.Second))
		if since >= settleMin && since <= settleMax {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	shutdownStart := time.Now().UnixNano()
	s.StopScheduling()
	stopSchedulingReturnedAt := time.Now().UnixNano()

	// 模拟调用方在停止触发与等待在途任务之间执行的其它排空工作。
	// 这段时间里若还有 tick 被触发，就说明 StopScheduling 没有先阻止新任务
	var level1Start, level1End atomic.Int64
	level1Start.Store(time.Now().UnixNano())
	time.Sleep(2 * time.Second)
	level1End.Store(time.Now().UnixNano())

	s.Stop()
	shutdownDone := time.Now().UnixNano()

	// 停止是单向的：此后 StartScheduling 必须被拒绝
	startAfter := ""
	if err := s.StartScheduling(); err != nil {
		startAfter = err.Error()
	}
	return instanceResult{
		ID:    spec.ID,
		Execs: snapshotAll(recs),
		Logs:  logs.snapshot(),
		Times: map[string]int64{
			"shutdownStart":            shutdownStart,
			"stopSchedulingReturnedAt": stopSchedulingReturnedAt,
			"shutdownDone":             shutdownDone,
			"level1Start":              level1Start.Load(),
			"level1End":                level1End.Load(),
		},
		Notes: map[string]string{"startAfterStop": startAfter},
	}
}

// scenarioOutageInstance 经本地 TCP 代理连 Redis：先跑通一次，再切断代理制造故障，
// 最后恢复。切断期间不得有任务执行，恢复后必须能重新执行
func scenarioOutageInstance(t *testing.T, spec instanceSpec) instanceResult {
	logs := &logCollector{}
	defer logs.install()()
	proxy := newTCPProxy(t, spec.RedisAddr)
	defer proxy.close()
	client := redis.NewClient(&redis.Options{Addr: proxy.addr()})
	defer func() { _ = client.Close() }()

	rec := newExecRecorder(spec)
	s, err := zccron.New(client, spec.KeyPrefix)
	if err != nil {
		t.Fatalf("实例 %s 构造调度器失败: %v", spec.ID, err)
	}
	if _, err := s.Register(zccron.Job{Name: spec.JobName, Expression: spec.Expression, Run: rec.body()}); err != nil {
		t.Fatalf("实例 %s 注册任务失败: %v", spec.ID, err)
	}
	if err := s.StartScheduling(); err != nil {
		t.Fatalf("实例 %s StartScheduling 失败: %v", spec.ID, err)
	}
	rec.waitStarted(t, 15*time.Second)

	cutAt := time.Now().UnixNano()
	proxy.cut()
	time.Sleep(5 * time.Second)
	healAt := time.Now().UnixNano()
	proxy.heal()

	before := len(rec.snapshot())
	deadline := time.Now().Add(30 * time.Second)
	for len(rec.snapshot()) == before && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	if len(rec.snapshot()) == before {
		t.Fatalf("代理恢复后 30 秒内任务仍未重新执行，共 %d 次", before)
	}
	s.Stop()
	return instanceResult{
		ID:    spec.ID,
		Execs: rec.snapshot(),
		Logs:  logs.snapshot(),
		Times: map[string]int64{"cutAt": cutAt, "healAt": healAt},
	}
}

// tcpProxy 本地 TCP 代理：切断时立即关掉所有连接并拒绝新连接，恢复后重新放行。
// 用它而不是停 Redis，是因为要的是"这个客户端连不上"而不是"整台 Redis 挂了"
type tcpProxy struct {
	target string
	ln     net.Listener
	mu     sync.Mutex
	conns  map[net.Conn]struct{}
	broken bool
}

func newTCPProxy(t *testing.T, target string) *tcpProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("起代理监听失败: %v", err)
	}
	p := &tcpProxy{target: target, ln: ln, conns: make(map[net.Conn]struct{})}
	go p.serve()
	return p
}

func (p *tcpProxy) addr() string { return p.ln.Addr().String() }

func (p *tcpProxy) serve() {
	for {
		down, err := p.ln.Accept()
		if err != nil {
			return
		}
		p.mu.Lock()
		broken := p.broken
		if !broken {
			p.conns[down] = struct{}{}
		}
		p.mu.Unlock()
		if broken {
			_ = down.Close()
			continue
		}
		go p.pipe(down)
	}
}

func (p *tcpProxy) pipe(down net.Conn) {
	up, err := net.DialTimeout("tcp", p.target, 5*time.Second)
	if err != nil {
		p.drop(down)
		return
	}
	p.mu.Lock()
	p.conns[up] = struct{}{}
	p.mu.Unlock()
	go func() {
		_, _ = io.Copy(up, down)
		_ = up.Close()
	}()
	_, _ = io.Copy(down, up)
	p.drop(down)
	p.drop(up)
}

func (p *tcpProxy) drop(c net.Conn) {
	p.mu.Lock()
	delete(p.conns, c)
	p.mu.Unlock()
	_ = c.Close()
}

// cut 切断：关掉全部现有连接，之后进来的连接立即关闭
func (p *tcpProxy) cut() {
	p.mu.Lock()
	p.broken = true
	conns := make([]net.Conn, 0, len(p.conns))
	for c := range p.conns {
		conns = append(conns, c)
	}
	p.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

// heal 恢复：新连接重新转发
func (p *tcpProxy) heal() {
	p.mu.Lock()
	p.broken = false
	p.mu.Unlock()
}

func (p *tcpProxy) close() {
	_ = p.ln.Close()
	p.cut()
}
