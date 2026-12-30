package zccron

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
)

// 本文件是注册与移除任务的唯一入口：Register / Unregister。
//
// 注册与开始触发分开（见 Scheduler.StartScheduling）：Register 只挂条目、不触发，
// 启动期与运行期因此走同一条路径，锁 TTL 的对齐口径只有一份。

// JobID 一条已注册任务的句柄，交给 Unregister 移除。默认是确定性 string，由
// "任务名 + '|' + 归一后的 schedKey" 拼成：同一任务名+同一调度（等价写法归一后相同）
// 每次注册得到同一个值，跨实例、跨重启也一致。也可在 Job.ID 里自定义句柄覆盖默认值。
// 未注册时想预先算出默认句柄，用 NewJobID(name, expression)。
//
// 不按任务名移除，是因为同一任务名下的多条表达式各自独立调度，调用方要移除的往往是
// 其中一条（按名移除会把同名的其它表达式一起摘掉）。
//
// 注意：默认句柄按任务身份确定，不是所有权凭证——移除后重新注册同一任务会拿回同一个值，
// 旧句柄因此仍然有效。自定义句柄（Job.ID）的唯一性与世代由调用方管理。
type JobID string

// registeredJob 一条已注册进 cron 的条目。
type registeredJob struct {
	id JobID
	// job 触发用的运行期任务：lockTTL 是本条表达式自己的推导值，cell 是同名共享的对齐值
	job job
	// cronID cron 分配的条目号，移除时用
	cronID cron.EntryID
}

// ErrDuplicateJob 是 Register 拒绝重复注册时返回的哨兵（经 %w 包裹，用 errors.Is 判断）。
// 判重以 JobID 为唯一条件：本次句柄（自定义或派生）已被占用即拒绝。默认派生句柄为
// "任务名|归一 schedKey"，故默认情况下同名同调度仍会被拒；指定不同的自定义 ID 即可
// 绕过按调度判重。调用方可据此把"已注册"当非致命处理。
var ErrDuplicateJob = errors.New("zccron: 任务重复注册：JobID 已被占用")

// Register 注册一条定时任务，返回它的句柄。
//
// 只在停止之前有效：StopScheduling / Stop 之后返回 error（调度不可恢复，不能把任务挂进
// 已停的调度器）。任务名或执行体缺失、表达式为空或非法时同样返回 error，**此时一条都不
// 注册**：配置可能来自数据库或接口，调用方需要按错误处理，而不是让进程 panic。
//
// 注册只挂条目、不触发：StartScheduling 之前任务不会被调度，调用方跑一次性命令时不会把
// 定时任务一并拉起来；StartScheduling 之后注册的任务立即按表达式调度。
//
// 同一任务名可以有多条表达式：它们共用一把任务级锁，同时到点时竞争这把锁、通常只有一条
// 抢到执行，注册后会提示一次。任务名下的锁 TTL 取各条表达式推导值的最小值，Register 会把
// 同一任务名下的**全部**条目重新对齐到新的最小值；任意一条指定了 Job.LockTTL 时整名
// 改用该值（不再取最小值），同名两条指定了不同的值则返回 error、一条都不注册。
//
// 判重以 JobID 为唯一条件：本次句柄已被占用即返回 error（ErrDuplicateJob）、一条都不注册。
// 句柄默认由 "任务名|归一 schedKey" 派生，故默认情况下同名同调度（等价写法归一后相同）
// 仍会被拒；Job.ID 非空时改用自定义句柄，指定不同的自定义 ID 即可绕过按调度判重，
// 注册同名同调度的多条条目（它们仍共用一把锁与周期标记，每周期只执行一次）。
//
// 注册是进程内的：多实例部署时每个实例都要注册同一批任务。实例之间注册的任务集合
// 不一致时，锁 TTL 的口径（"持锁者已死"的判据）与周期幂等的范围都会跟着不一致，
// 这一点调用方自己保证，zccron 无从校验；锁 TTL 的分歧可以用 Job.LockTTL 钉死来消除。
//
// 并发：可与触发、其它 Register / Unregister、StartScheduling / Stop / StopScheduling
// 并发调用，内部串行。本次返回的句柄只能用于 Unregister 这条任务
func (s *Scheduler) Register(j Job) (JobID, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if state := s.state; state == stateStopped {
		return "", fmt.Errorf("zccron: Register 在调度停止后不可用（当前%s）：调度不可恢复", lifecycleName(state))
	}
	if j.Name == "" {
		return "", errors.New("zccron: 任务名为空：任务锁 key 与日志字段都由它派生")
	}
	if j.Run == nil {
		return "", fmt.Errorf("zccron: 任务 %q 没有执行体", j.Name)
	}
	built, err := s.newJob(j)
	if err != nil {
		return "", err
	}
	// 判重以 JobID 为唯一条件：自定义 ID 不同即可注册同名同调度的多条条目
	id := j.ID
	if id == "" {
		id = jobID(j.Name, built.schedKey)
	}
	if _, ok := s.entries[id]; ok {
		return "", fmt.Errorf("zccron: 任务 %q 的 JobID %q 已被占用：判重以 JobID 为唯一条件，换一个 ID 即可注册同名同调度的另一条: %w",
			j.Name, id, ErrDuplicateJob)
	}
	if err := s.conflictingFixedTTL(j.Name, built.fixedTTL); err != nil {
		return "", err
	}

	before := len(s.expressionsOf(j.Name))
	s.registerLocked(built, id)
	if after := s.expressionsOf(j.Name); len(after) > 1 && len(after) > before {
		logSharedLockWarning(j.Name, after)
	}
	return id, nil
}

// Unregister 移除一条由 Register 注册的任务，返回是否真的移除了。
//
// 只阻止后续触发：已经触发、正在执行的那一次不会被取消，也不会被等待——任务锁与周期
// 标记照旧，任务体自己跑完。需要等在跑任务收尾时用 Stop。
//
// 句柄不存在或已被移除过一律返回 false，不改动任何条目。移除后同一任务名下的锁 TTL
// 按剩下的条目重新对齐。
//
// 并发：可与触发、其它 Register / Unregister、StartScheduling / Stop / StopScheduling
// 并发调用，内部串行
func (s *Scheduler) Unregister(id JobID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[id]
	if !ok {
		return false
	}
	delete(s.entries, id)
	s.cron.Remove(entry.cronID)
	s.realignLocked(entry.job.name)
	slog.Default().Info("定时任务已移除",
		"zckg", "zccron",
		"jobName", entry.job.name,
		"expression", entry.job.expression,
	)
	return true
}

// jobID 由任务名与归一后的 schedKey 拼出确定性句柄：等价写法归一后相同，跨实例/重启一致。
// schedKey 不含 '|'，拼接无碰撞：不同 (任务名, 调度) 必得到不同句柄
func jobID(name, schedKey string) JobID {
	return JobID(name + "|" + schedKey)
}

// NewJobID 预先算出 Register 默认派生的句柄，无需先注册、也不依赖调度器实例：给定任务名与
// 表达式，返回与 Register(Job{Name, Expression})（未指定 Job.ID 时）完全一致的 JobID。
// 供调用方在注册前就拿到句柄，如管理界面按它排重、或稍后据它 Unregister。
//
// 派生口径与 Register 同源：表达式两侧空格归一、经 cronParser 解析后取归一 schedKey，
// 再拼 "任务名|schedKey"。因此等价写法（前导零、5/6 字段、@daily 与等价 cron）得到同一句柄。
// 任务名为空、表达式为空或非法时返回 error（与 Register 的校验一致），不返回句柄。
//
// 不校验 @every：句柄派生与后端无关，@every 也能算出句柄（NewLocal 接受它）；多实例的 New
// 仍会在 Register 期拒绝 @every，届时这个句柄不会有对应的已注册条目。指定了 Job.ID 的任务
// 用的是自定义句柄、不经此派生，直接用该 ID 即可。
func NewJobID(name, expression string) (JobID, error) {
	if name == "" {
		return "", errors.New("zccron: 任务名为空：默认句柄由任务名与归一调度派生")
	}
	expression = trimExpression(expression)
	if expression == "" {
		return "", errExpressionEmpty
	}
	sched, err := cronParser.Parse(expression)
	if err != nil {
		return "", fmt.Errorf("zccron: 定时表达式非法 jobName=%s expression=%q: %w", name, expression, err)
	}
	schedKey, err := scheduleKey(sched)
	if err != nil {
		return "", fmt.Errorf("zccron: 定时表达式无法归一 jobName=%s expression=%q: %w", name, expression, err)
	}
	return jobID(name, schedKey), nil
}

// registerLocked 把一条运行期任务挂进调度器并记账：调用方必须已持 s.mu，
// id 是 Register 算好的句柄（自定义或派生），已确认未被占用
func (s *Scheduler) registerLocked(j job, id JobID) {
	cell := s.cells[j.name]
	if cell == nil {
		// 单元格按本条的有效值建：钉死的值优先，否则第一条注册就会打一条"重新对齐"
		ttl := j.lockTTL
		if j.fixedTTL > 0 {
			ttl = j.fixedTTL
		}
		cell = newLockTTLCell(ttl)
		s.cells[j.name] = cell
	}
	j.cell = cell

	entry := &registeredJob{id: id, job: j}
	s.entries[entry.id] = entry
	// 先对齐再注册：注册日志里的 lockTTL 要是对齐后的值
	s.realignLocked(j.name)
	entry.cronID = s.schedule(entry.job)
}

// schedule 把一条任务注册进调度器，返回 cron 分配的条目号。
// 执行体在 run.go：锁负责互斥、周期标记负责"每周期一次"
//
// 兜底捕获任务体的 panic（run 自身不 recover），避免拖垮整个进程。
// 用 per-job 的 cron.Recover 而非 cron.WithChain 全局注入：这样 panic 日志能带上
// 本条任务的 jobName / lockKey，与其它日志字段口径一致
//
// 触发 ctx 用 Background：cron 不提供 ctx，这里也没有可取消的调用方 ctx。
// "还没开始的调度"由 run 里的停止信号与闸门预算放弃；任务 ctx 与它们解耦，
// StopScheduling / Stop 不取消在跑任务，任务体应尽量跑完——中止只来自任务锁
// （看门狗判失锁或超过 maxHold），任务时长不设上限
func (s *Scheduler) schedule(j job) cron.EntryID {
	wrapped := cron.Recover(cronLogAdapter{jobName: j.name, lockKey: j.lockKey})(cron.FuncJob(func() {
		j.run(context.Background(), time.Now())
	}))
	id := s.cron.Schedule(j.sched, wrapped)
	slog.Default().Info("定时任务已注册",
		"zckg", "zccron",
		"jobName", j.name,
		"expression", j.expression,
		// 标记 key 里的调度片段是位图十六进制，运维在 redis-cli 看到它时靠这条日志反查表达式
		"schedKey", j.schedKey,
		"lockTTL", j.alignedLockTTL().Truncate(time.Second).String(),
	)
	return id
}

// realignLocked 按某任务名下的全部存活条目重写共享的锁 TTL 单元格：调用方必须已持 s.mu。
//
// 锁是任务级的，TTL 却按各条表达式自己的周期推导，不对齐有两个后果：
//   - 持锁者若在执行小时级那条时崩溃，10min 的锁会把同任务分钟级那条也挡 10 分钟；
//   - "持锁者已死"的判据失真：小时级那条（阈值 10min/3）看分钟级持锁者（PTTL ≤30s）
//     会每次采样都误报，反过来则几乎永远采不到
//
// 任意一条条目钉死了 TTL（Job.LockTTL）时整名都用它、不再取最小值：钉死的目的就是让
// 各实例用同一个值，再被推导值拉回去就白钉了
//
// 该任务名下一条都不剩时删掉单元格：它只被在跑的那几次触发持有，删掉不影响它们
func (s *Scheduler) realignLocked(name string) {
	cell := s.cells[name]
	if cell == nil {
		return
	}
	var shortest, fixed time.Duration
	found, derived := false, false
	for _, entry := range s.entries {
		if entry.job.name != name {
			continue
		}
		found = true
		if entry.job.fixedTTL > 0 {
			fixed = entry.job.fixedTTL
			continue
		}
		if !derived || entry.job.lockTTL < shortest {
			shortest, derived = entry.job.lockTTL, true
		}
	}
	if !found {
		delete(s.cells, name)
		return
	}
	if fixed > 0 {
		if cell.get() == fixed {
			return
		}
		cell.set(fixed)
		slog.Default().Info("同名任务的锁 TTL 已按 Job.LockTTL 钉死",
			"zckg", "zccron",
			"jobName", name,
			"lockTTL", fixed.Truncate(time.Second).String(),
		)
		return
	}
	if cell.get() == shortest {
		return
	}
	cell.set(shortest)
	slog.Default().Info("同名任务的锁 TTL 已按最短周期重新对齐",
		"zckg", "zccron",
		"jobName", name,
		"lockTTL", shortest.Truncate(time.Second).String(),
	)
}

// conflictingFixedTTL 本次要钉死的 TTL 与同名任务已钉死的值不一致时报错。
// 锁只有一把、TTL 只能有一个值：静默取其一等于把跨实例的 TTL 分歧搬回进程内
func (s *Scheduler) conflictingFixedTTL(name string, ttl time.Duration) error {
	if ttl <= 0 {
		return nil
	}
	for _, entry := range s.entries {
		if entry.job.name == name && entry.job.fixedTTL > 0 && entry.job.fixedTTL != ttl {
			return fmt.Errorf("zccron: 任务 %q 已钉死锁 TTL %v，与本次的 %v 冲突：同名任务共用一把锁，TTL 只能有一个值",
				name, entry.job.fixedTTL, ttl)
		}
	}
	return nil
}

// expressionsOf 某任务名下已注册的**不同调度**的代表表达式（按归一 schedKey 去重后排序，
// 保证日志可复现）：调用方必须已持 s.mu。同名同调度可经不同自定义 ID 与等价写法共存，
// 按 schedKey 去重，避免"写法不同但触发点相同"的条目误报竞争执行；
// 同一调度有多种写法时取字典序最小的表达式作代表
func (s *Scheduler) expressionsOf(name string) []string {
	byKey := map[string]string{}
	for _, entry := range s.entries {
		if entry.job.name != name {
			continue
		}
		key := entry.job.schedKey
		if prev, ok := byKey[key]; !ok || entry.job.expression < prev {
			byKey[key] = entry.job.expression
		}
	}
	expressions := make([]string, 0, len(byKey))
	for _, expression := range byKey {
		expressions = append(expressions, expression)
	}
	slices.Sort(expressions)
	return expressions
}

// logSharedLockWarning 提示"同一任务挂有多条不同调度"：它们共用一把任务级锁，
// 同时到点时竞争这把锁。这不是错误：任务级全局单飞的语义就是所有调度共抢一把锁。
// 两条调度若在同一秒到点（如 1 秒级与 5 秒级），抢不到锁的那条通常被吞，业务上等价于
// "少跑了一个任务"（锁只保证不重叠：若先到的任务极快跑完释放，后到的仍可能接着执行）。
// 每新增一条让它成立的调度提示一次（Register 里按已注册条目的归一 schedKey 判断，
// 等价写法不算不同调度），而不是每周期记一条：后者在秒级任务上一天几万条
func logSharedLockWarning(jobName string, expressions []string) {
	slog.Default().Warn("同一任务挂有多条定时表达式，它们共用一把锁、同时到点时竞争执行（通常只有一条抢到）",
		"zckg", "zccron",
		"jobName", jobName,
		"expressions", joinExpressions(expressions),
	)
}

// joinExpressions 把表达式列表拼成告警里可读的一行
func joinExpressions(expressions []string) string {
	return strings.Join(expressions, " | ")
}
