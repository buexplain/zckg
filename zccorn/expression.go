package zccorn

import (
	"errors"
	"fmt"
	"strings"

	"github.com/buexplain/zckg/zclock"
	"github.com/robfig/cron/v3"
)

// 本文件负责把一条 Job 配置变成运行期任务：表达式归一与解析、锁 key 与 TTL 派生。
// 注册动作本身（挂进 cron、记账、TTL 对齐）在 register.go。

// trimExpression 表达式归一：两侧空格不影响语义，空串与全空格都视为"未填写"
func trimExpression(expression string) string {
	return strings.Trim(expression, " ")
}

// errExpressionEmpty 声明了定时任务但表达式为空（或全为空格）：Register 直接返回它，
// 调用方据此区分"没写表达式"与"写错了表达式"，两者都不注册
var errExpressionEmpty = errors.New("zccorn: 定时表达式为空")

// cronParser 调度器与周期桶共用的表达式解析器：秒字段可选，5 字段（分钟起步）
// 与 6 字段（秒起步）写法均支持。周期桶的宽度也由它解析出的 Schedule 推导，
// 两处若各用一套字段口径，桶宽会算错
var cronParser = cron.NewParser(cron.SecondOptional | cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)

const (
	// cronStarBit robfig/cron 在字段位图最高位打的"星标"：该字段写的是 * 或 ?（取满整个
	// 范围且步长为 1）。它不参与取值匹配，只在 dayMatches 里决定 dom 与 dow 取交集还是并集
	cronStarBit = 1 << 63
	// dom/dow 取满整个范围时的位图：这两个字段的合法取值分别是 1..31 与 0..6
	cronDomFull = (uint64(1)<<32 - 1) &^ 1
	cronDowFull = uint64(1)<<7 - 1
)

// scheduleKey 把解析后的调度归一成周期幂等标记里的调度片段：写法不同但触发点完全相同的
// 表达式必须落到同一个标记上，否则多实例各用一种写法注册同一调度时，同一周期会被各执行一次。
//
// 从解析结果（位图）出发而不是改写表达式文本：5 字段与 6 字段、前导零、MON 与 1、
// 0,3,6 与 */3、多余空格在解析时就已经消失，@daily 这类描述符与等价写法也自然对齐。
//
//   - 秒/分/时/月的星标位不参与匹配，清掉（`*/1` 与 `*` 归一）；
//   - dom/dow 的星标位决定 dayMatches 用 AND 还是 OR，必须保留：只有一方带星标同样是 AND，
//     统一由 dom 承载。星标只在字段取满时出现，因此 AND 下取满的一侧恒真、结果只由另一侧
//     决定；OR 下任一侧取满同样恒真，与"两侧都取满"是同一个调度（每天都触发），一并归成
//     "dom 取满 + 星标"这一个形态（`1-31 * 1` 与 `* *` 归一）；
//   - Location 参与：时区不同触发点就不同。
//
// 不带时区前缀的表达式解析成 time.Local，key 里记作 "Local"；只有各实例本机时区一致才归一
// 到同一个标记。跨时区部署须在表达式里写 TZ=。注意：同一时区的"无前缀"与"显式 TZ="两种写法
// 不归一（"Local" 与具体时区名是不同的 key）——Go 标准库无法把 time.Local 可靠地还原成 IANA
// 时区名。一个部署必须统一选用其中一种写法，混用会让同一周期被各执行一次。
func scheduleKey(sched cron.Schedule) (string, error) {
	switch s := sched.(type) {
	case *cron.SpecSchedule:
		dom, dow := s.Dom&^cronStarBit, s.Dow&^cronStarBit
		switch {
		case s.Dom&cronStarBit > 0 || s.Dow&cronStarBit > 0:
			// AND：星标统一由 dom 承载（dow 的已清掉），两侧取值不动
			dom |= cronStarBit
		case dom == cronDomFull || dow == cronDowFull:
			// OR 且一侧取满：每天都触发，与 AND 下两侧都取满是同一个调度
			dom, dow = cronDomFull|cronStarBit, cronDowFull
		}
		return fmt.Sprintf("%x-%x-%x-%x-%x-%x@%s",
			s.Second&^cronStarBit, s.Minute&^cronStarBit, s.Hour&^cronStarBit,
			dom, s.Month&^cronStarBit, dow, s.Location), nil
	case cron.ConstantDelaySchedule:
		// @every 的触发点从注册时刻起算，桶号只能取本机触发时刻，无法跨实例对齐；
		// 多实例的 New 已在 newJob 拒绝它，这里只服务 NewLocal
		return fmt.Sprintf("every-%v", s.Delay), nil
	}
	return "", fmt.Errorf("无法识别的调度类型 %T", sched)
}

// newJob 由一条 Job 配置构造运行期任务：解析表达式、推导锁 key 与 TTL。
// 与调度注册拆开是为了让"锁 TTL 到底取多少"可被直接断言
func (s *Scheduler) newJob(j Job) (job, error) {
	expression := trimExpression(j.Expression)
	if expression == "" {
		return job{}, errExpressionEmpty
	}
	// 自己解析一次而不是交给 AddFunc：周期桶的宽度要从 cron.Schedule 推导，
	// 顺便让"表达式非法"与"注册失败"留在同一条错误路径上
	sched, err := cronParser.Parse(expression)
	if err != nil {
		// 不在这里打日志：注册失败由 Register 把 error 交回调用方，
		// 表达式写错的任务多时不会因为每条都打 Error 而刷屏
		return job{}, fmt.Errorf("zccorn: 定时表达式非法 jobName=%s expression=%q: %w", j.Name, expression, err)
	}
	// @every 从各实例的注册时刻起算，触发点彼此错开，周期标记的桶号无法跨实例对齐，
	// 多实例下同一周期会被各执行一次。New 在注册期就拒绝，而不是让它静默违背"同周期只执行一次"
	if _, ok := sched.(cron.ConstantDelaySchedule); ok && !s.cfg.allowEvery {
		return job{}, fmt.Errorf("zccorn: 任务 %q 的表达式 %q 是 @every（从注册时刻起算）：触发点随实例注册时刻错开，多实例下同一周期会被各执行一次，与\"同周期只执行一次\"冲突。请改用 cron 表达式（如 */5 * * * * *）；确需每实例各自计时请用 NewLocal",
			j.Name, expression)
	}
	// 钉死的 TTL 在构造期就校验：低于 zclock 下限的值会在第一次触发时才 panic，
	// 被 cron 的 Recover 接住后表现为"任务静默不跑"，不如注册时直接拒绝
	if j.LockTTL < 0 || (j.LockTTL > 0 && j.LockTTL < zclock.MinTTL) {
		return job{}, fmt.Errorf("zccorn: 任务 %q 的 LockTTL 非法 lockTTL=%v：只能为 0（按周期推导）或 ≥ zclock 的 MinTTL %v",
			j.Name, j.LockTTL, zclock.MinTTL)
	}
	schedKey, err := scheduleKey(sched)
	if err != nil {
		return job{}, fmt.Errorf("zccorn: 定时表达式无法归一 jobName=%s expression=%q: %w", j.Name, expression, err)
	}
	return job{
		s:          s,
		name:       j.Name,
		expression: expression,
		fn:         j.Run,
		sched:      sched,
		schedKey:   schedKey,
		// 锁 key 不带表达式：同一任务的所有表达式、所有实例共抢一把锁，实现任务级
		// 全局单飞。持锁进程崩溃后锁要等 TTL 过期才释放，期间该任务所有触发都会被
		// 跳过——这正是 TTL 按周期比例推导、而非固定 2 小时的原因
		lockKey: s.cfg.keyPrefix + ":cjLock:" + j.Name,
		lockTTL: s.cfg.lockTTL(sched),
		// fixedTTL 只在经调度器注册时生效：同名共享单元格按它重写（见 realignLocked）
		fixedTTL: j.LockTTL,
		owner:    s.cfg.owner,
	}, nil
}
