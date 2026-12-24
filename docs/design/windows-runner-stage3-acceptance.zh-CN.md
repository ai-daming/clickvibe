# Windows 常驻 Runner 带任务热升级验收

2026-12-24 在 Windows 11 x64 登录桌面验证了[第三阶段设计](windows-runner-stage3.zh-CN.md)。对应 [#913](https://github.com/ai-daming/clickvibe/issues/913)、[#914](https://github.com/ai-daming/clickvibe/issues/914) 和 [#915](https://github.com/ai-daming/clickvibe/issues/915)。

## 环境与操作

- 两个 Windows Runner 来自第二阶段的 `00a8de3` 和交接修复 `408df92`。使用普通用户桌面，会话 1、中等完整性、无管理员权限。Git 2.56.1.2、MXC 1.3.0。每轮使用独立临时目录、身份、测试 Server 和本地 Git 仓库。
- 启动常驻进程 `clickvibe-runner.exe -config <配置路径>`，容量 2。每次只在当前领单进程的专用控制台发送 Ctrl+C，等其退出后用另一版本和相同配置、运行目录启动。比较节点心跳、Team PID、工作区、Server 领取及交付记录。
- 用临时 CLI 控制 Lead 提问、派工、Worker 写入 `feature.txt`、Reviewer 审查的时间点，检查命令读文件验证内容。使用产品的子进程、隔离、Git、HTTP、检查与交付流程。没有使用真实模型、生产项目或生产凭据。

## 实机证据

| 观察点 | 旧版启动 | 修复版启动 |
| --- | --- | --- |
| 等回复、开发、评审期间依次切换领单进程 | 8136 → 9112 → 6100 → 7588 | 1104 → 17068 → 18388 → 15028 |
| 原 Team PID | 10916 | 15724 |
| A 的候选、检查和评审提交 | `6f3193f` | `4454d80` |
| Server 收到 A 的普通领取、候选、发布事件 | 各 1 次 | 各 1 次 |
| 队列的合成提交（第一父为移动后的基线，第二父为原候选） | `c24e0b2`（`f8f001f`、`20f3954`） | `c892340`（`7865433`、`40a8885`） |

1. **交接与互斥。** 第二轮另起一个共用运行目录的领单进程，返回非零并报告 `runner already running`。原 Team 在三次切换中保持原 PID、同一工作区和会话，节点 ID 在轮内保持不变。第一次切换后回复 `CV3-YES`，原 Team 收到回复并继续派工。
2. **容量与队列。** A 占 1 个普通名额，替换进程再领 B。满员时开放 C，C 保持待领。另一个测试项目有一个在基线变化前已审查的候选 Q。队列专用接口领取 Q 一次，合成提交保留两侧文件，Windows 检查通过，临时项目自动合并。Q 没有模型调用事件。取消 C、B 后，A 继续执行。
3. **断线恢复。** 在 A、B 都运行时停独立 Server，保留地址与数据目录，停机期间准备 Q，再启动 Server。修复版启动的样例在离线期间让 Worker 完成工作。18:33:46 至 18:34:00（UTC+8）之间，A 目录出现待传记录。恢复后的 Server 存有该时段内生成的 23 条事件，含完成事件、15 条原始文件记录与 3 条会话日志。两份样例 A 均收到 142 条事件。按项目、工单和摘要读取每轮 68 条原始文件记录对应的原件，解压后逐一核对 SHA-256，结果一致。
4. **交回与回收。** A 的检查报告为 `windows/amd64`、工作区干净、退出码 0。核对审查的需求摘要、基线和候选 SHA 与交付记录一致。A 进入人工审批，未批准、未合并。Team 退出后普通占用回到 0，A 的已确认目录随清理周期回收。

表中两列分别记录旧版启动的首次样例与修复版启动的最终复验。中间一次复验在评审后测试机网络中断，未完成交付，不计入表中。另一次临时脚本解析失败，未启动 Runner。

首轮验收脚本把所有任务目录清空当作成功条件，且没有正确读取临时控制台的退出码。复核发现 B 取消后领取权已撤销，未确认产物上传返回 HTTP 409。按[清理逻辑](../../apps/internal/node/sweep.go)应保留相应目录。复验分别核对活动任务、已确认任务和仍有待传记录的取消任务，单独检查进程退出码。最终复验中，A 退出后约 41 秒回收，B 目录仍有待传记录，测试控制台正常退出（退出码 0）。没有更改 Server 的授权条件，也没有证明撤权后的产物可补传。

## 可重复的定向检查

在 `apps` 下执行下列测试。Windows 实机跑了 Node 的交接、队列、重连和退出用例。macOS 上另用竞态检测器覆盖跨模块恢复和归档，Linux 由 PR 的 CI 检查。

```sh
go test -run '^Test(StartJobHandoff.*|JobInput.*|WindowsSlotHandoff|RunnerReplacementKeepsTeam|QueueSlot.*|ServeFullRunnerBeatsAndPollsOnlyQueue|Restart.*|Resident.*)$' ./internal/node
go test -race -run '^Test(HotUpgrade|QueueE2ELocalMechanicalReverify|ExitReclaim.*|SweepKeepsPendingEvents|PendingOriginalEventResendUnderSameID)$' ./internal/node ./integration
```

[启动回归](../../apps/internal/node/job_handoff_test.go)用 2 MiB 任务复现子进程未读即退出时误报启动成功。[管道测试](../../apps/internal/node/job_input_test.go)覆盖启动失败、阻塞超时和完整传输后无需等待执行结束。[恢复集成测试](../../apps/integration/hot_upgrade_test.go)在 Server 离线时明确写入一份产物，恢复后检查补传。

本次范围仅限同机常驻 Runner 切换。未覆盖跨机接管、桌面注销、无人值守服务或 Windows 原生 Server。
