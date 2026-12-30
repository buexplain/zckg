// Package zctask 是基于 Redis 的异步任务队列：固定 5 个 key + 单个 HASH 保存队列状态，
// 由 Lua 脚本原子完成状态迁移，投递语义为 at-least-once，handler 必须幂等。
// 可选通过 WithMetrics 注入外部观测扩展点，获取任务事件计数、耗时与队列深度仪表。
//
// 文件职责索引：
//   - queue.go：Queue 类型、New 与 Run 装配、故障日志收敛与 metrics 转发
//   - lifecycle.go：生命周期状态机（唯一 owner）
//   - task.go：任务契约、TaskInfo 与 JSON helper
//   - config.go：Option/EnqueueOption 与默认值校验
//   - keys.go：固定 key 派生与 9 个 HASH 字段后缀
//   - scripts.go：Lua 执行层（脚本契约单一事实来源）与 *Script.lua
//   - metrics.go：Metrics 扩展点契约、Event 与事件/label 常量
//   - queue_metrics.go：按轮询节拍采集队列深度与滞后仪表
//   - enqueue.go：投递
//   - handler.go：处理器注册表
//   - scheduler.go：轮询与批量上限
//   - executor.go：单任务执行编排与并发槽位
//   - shutdown.go：优雅停机两段收尾
//   - lease.go：看门狗与失租约判定
//   - finalize.go：ack/fail 确认路径
//   - textutil.go：last_error 的 UTF-8 截断纯函数
//   - dead.go：死信管理（DeadTask/DeadTasks/ReplayDead/DeleteDead）
//   - errors.go：导出错误、MinLease 与 classify 分类纯函数
package zctask
