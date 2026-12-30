// Package integration 是 zccron 的集成测试层：只经 zccron 的导出 API 驱动真实调度器，
// 多实例用真实进程、Redis 用真实服务端，证明调用方看得到的行为。
//
// 与包内单测的分工：单测钉住内部口径（周期桶、跳过状态、故障态），
// 这里证明对外承诺——稳态下跨进程每周期恰好一次、故障/停机时不补跑（最多一次）、
// 任务级单飞、日志收敛、生命周期与退出语义。
//
// 集成测试默认随 go test ./... 运行，Redis 不可达即失败而不是跳过：
// 跳过会让"部署前没跑过集成测试"看起来像通过。
//
// 各文件证明什么：
//   - lifecycle_test.go：构造期校验、JobID/重复注册、@every 后端契约、重启不补跑、StartScheduling 一次性、停止不可恢复、Option 覆盖
//   - cross_process_test.go：跨进程每周期恰好一次、任务级单飞、自定义 ID 仍共享闸门、等价表达式（含时区前缀）归一、本地后端的作用域
//   - dynamic_test.go：运行期增删的任务走同一套跨进程闸门
//   - stop_test.go：两段式停止（StopScheduling 及时返回、再等在跑任务）
//   - failure_test.go：Redis 故障与失锁的告警收敛、任务 ctx 以 ErrLockLost 取消、任务 error/panic、真实释放失败
//   - gate_test.go：闸门阶段（取锁 / 周期标记 / 采样 PTTL）的预算与停止两路放弃及其边界
//   - ttl_test.go：锁 TTL 的推导口径、与启动时刻无关、同名任务按最短周期对齐
//   - skip_test.go：跳过日志每任务每成因至多一条
//   - concurrency_test.go：注册 / 移除与触发、与生命周期的并发契约
//   - faultproxy_test.go：按命令类型制造"某一步 Redis 调用卡住"的现场（脚手架）
//
// 端到端证明不了的边界（写在这里以免被误当成已覆盖）：
//   - 持锁超过最长时限（zclock 的 maxHold，24 小时硬编码、无导出入口）：
//     造不出这个现场；zccron 对它的处理与"锁被抢走"共用同一条 ErrLockLost 分支，
//     由 failure_test.go 证明共用的那部分。
//   - 调用方主动取消触发 ctx：对外 API 没有 ctx 入口（cron 触发固定用 Background），
//     集成层只能覆盖"调度停止"与"闸门预算到期"两路取消，语义与调用方取消同源，
//     由包内单测覆盖。
package integration
