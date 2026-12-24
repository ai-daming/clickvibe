# Windows Runner 第四阶段实施设计

承接 [#916](https://github.com/ai-daming/clickvibe/pull/916) 的同机热升级。按[原生适配设计第 4、6 节](windows-native.zh-CN.md#4-热升级离线续回与任务接管)，本阶段让 Windows 和 macOS 分别充当原执行机和接管机。两者连接同一个独立 Server，使用不同的本地运行目录和空缓存。只通过现有 API 和 Server 管理的 Git 对象传递事实，不复制运行目录、任务凭据或模型会话。

## 领取权与恢复依据

基线 `d2018375` 已含 [#854](https://github.com/ai-daming/clickvibe/pull/854)。本阶段复用现有恢复机制，遇到实际缺陷时先补能复现问题的用例。工作拆分见[第四阶段工单与依赖](windows-runner-stage4-issues.zh-CN.md)。

| 边界 | 依据与预期 | 核对方式 |
| --- | --- | --- |
| 过期，无人接管 | [Server 租约](../../apps/internal/server/lease.go)过期后可被接管。领取记录仍在、条件仍允许且原 Team 存活时可续回 | 同一会话和工作区续期后继续。对照新领单记录，排除重新开始 |
| 已被接管 | 普通可领任务优先。接管者取得新领取权，旧机的本地锁仅表示占用本机资源 | 新机领取后，旧机尝试续期和交回，Server 拒绝。核对项目引用、评论与最终结果，排除重复交付 |
| 人工暂停或取消 | 人工操作使旧领取失效，重连不能恢复执行 | 保持暂停或取消状态。旧 Team 停止，拒绝原因可查，项目无新增交付 |
| 旧任务归档 | 业务写入和归档权限分开判定。[受限补传](../../apps/internal/server/exec_artifact_drain.go)只接受能由已有正式审查依据核实的待传材料 | 所需证据缺失时不交付。对照已绑定材料与无关上传，补传不能恢复租约或修改业务进度 |

[Runner 续期](../../apps/internal/node/node.go)每 12 秒尝试一次。失联宽限为 50 秒，[Server 租约](../../apps/internal/server/server.go)为 90 秒。持续运行的机器断网到自然过期时，Team 可能已经结束。因此分开验证以下两种时序。

- 保留现场并验证过期后的行为。沿用[过期夹具](../../apps/integration/remote_runners_test.go)，隔开原机的测试请求，停止独立 Server 后只将目标测试租约截止时间移到过去，再从原数据目录启动。核对 Server 确实认为该租约已过期。分别放行原机、让新机先领、暂停或取消。该夹具只证明过期后的行为，不能作为真实休眠或自然超时的证据。
- 持续断线时观察旧 Team 的实际退出和接管。仅中断本次测试连接，不修改任何机器的系统时间或联网配置。保留停止原因和 Server 时间，区分续期失败、自然过期和新领取。

## 恢复起点

| 断开位置 | 原机离线前必须确认 | 新机预期 |
| --- | --- | --- |
| Worker 已提交、尚未整合 | Server 的[进度记录](../../apps/internal/protocol/devprogress_parallel.go)含目标 Worker、提交和交回标志。项目能读到对应 Git 对象 | Lead 仍从起始提交工作。按交回状态恢复对应 Worker 的分支，核对文件、提交祖先和交回状态。未提交或未上传的工作允许重做 |
| 候选已整合、评审尚未完成 | 进度记录含候选提交，核对与原机整合结果一致 | 从已整合候选继续。检查和审查指向实际交付的同一提交，未评审的候选不得视为已批准 |

两个断点分别执行 Windows → Mac 和 Mac → Windows。测试用受控 CLI 稳定触发断点，两机运行正式 Runner，保留各平台的进程管理、文件隔离和 Git。核对 Server 领取、任务续期、候选提交、评审、检查和最终交付次数。区分进度上传、候选交回与最终合并。审批按测试项目的既有策略执行。只保存脱敏记录，清理临时工具、测试目录和进程。

## 自动化与证据边界

- [过期租约集成测试](../../apps/integration/remote_delivery_test.go)验证普通任务优先、无人接手续回以及暂停、取消后的旧客户端交回。[双 Runner 接管测试](../../apps/integration/remote_progress_takeover_test.go)在新机领取后、交付前验证旧客户端保存进度和正式交回均被拒绝。
- [Worker 恢复](../../apps/internal/node/e2e_worker_progress_recovery_test.go)对照整合前、部分整合及评审启动失败。[评审恢复](../../apps/internal/server/e2e_review_recovery_test.go)覆盖正式审查依据与原件缺失。原来放在 Node 的跨模块测试在 macOS 重复绑定沙箱路径，在 Windows 引入尚未移植的 Backup 与 Intake。现在由 Server 测试目标复用已有夹具，保留原有断言。
- [双向实机验收记录](windows-runner-stage4-acceptance.zh-CN.md)列出原机提交、接管起点、评审检查和交回结果。
- 只运行受影响的定向用例和实机场景。无人登录、Windows 原生 Server、Intake 和 Backup 留待后续阶段，实机环境不连接生产系统。
