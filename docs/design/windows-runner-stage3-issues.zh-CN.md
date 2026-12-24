# Windows Runner 第三阶段 Issue 与依赖

[实施设计](windows-runner-stage3.zh-CN.md)。A 和 B 可并行实施，C 汇总两项事实。三张单均使用 `clickvibe:ignore`。

## A [#913](https://github.com/ai-daming/clickvibe/issues/913) 常驻 Windows Runner 在进程切换时保持 Team 占用和任务交接

### Problem & Evidence

第一阶段已实现句柄传递。`apps/internal/node/upgrade_test.go` 在同一进程中停止 Serve，无法证明 Windows 领单进程退出后，已启动任务能独立工作。

### Goal

切换常驻领单进程时，已启动的 Team 保持任务占用、执行和交回能力。

### Non-goals

跨机接管、无人值守服务和其余程序的 Windows 移植。

### Architecture & Technical Constraints

- **Architecture impact**　保留现有 Server 与 Runner 职责，验证常驻进程和任务之间的并发与恢复。
- **Design / Module Anchors**　`apps/internal/node/node.go`、`handoff_windows.go`、`slots.go`，参照原生适配设计第 4 节。
- **Invariants**　一个运行目录只能有一个领单者。Team 只继承自己的占用，领取权由 Server 决定。
- **External I/O & Failure Contract**　启动或交接失败需能定位阶段，不把未执行的任务报为完成。
- **Contract & Compatibility**　沿用现有协议、命令和配置，保持 macOS 与 Linux 行为。

### Acceptance Criteria

- [ ] 原领单进程退出，能在同一运行目录启动替代进程，原 Team 身份与任务占用保持不变。
- [ ] Team 能继续执行和交回，退出后占用释放。
- [ ] **Failure Path**　同一运行目录拒绝第二个并行领单者并说明冲突，原任务保持可用。

### Verification

对照进程身份、任务与运行目录占用、交回和退出记录。

### Dependencies

None

## B [#914](https://github.com/ai-daming/clickvibe/issues/914) Windows Runner 热升级后按剩余容量领单并独立执行队列重验

### Problem & Evidence

`apps/internal/node/queue_slot_test.go` 分别验证队列与替换。已有单槽用例无法证明热升级后两个真实普通任务与队列能并存。

### Goal

容量为 2，热升级后既能使用空位，也能在满员时处理独立的队列任务。

### Non-goals

跨机接管、无人值守服务和其余程序的 Windows 移植。

### Architecture & Technical Constraints

- **Architecture impact**　保留现有 Server 与 Runner 职责，验证常驻进程和任务之间的并发与恢复。
- **Design / Module Anchors**　`apps/internal/node/slots.go`、`heartbeat.go`，`apps/integration/queue_test.go`。
- **Invariants**　活动普通任务计入容量，队列单独占用，在 Server 授权范围内运行。
- **External I/O & Failure Contract**　容量判断或队列请求出错不能导致超额领单，保留原有诊断。
- **Contract & Compatibility**　沿用现有协议、命令和配置，保持 macOS 与 Linux 行为。

### Acceptance Criteria

- [ ] A 跨升级存活，新 Runner 识别剩余一个空位，能领 B。
- [ ] A、B 满员时普通任务 C 保持待领，队列仍可完成实际检查并交回，且不启动模型。
- [ ] **Failure Path**　队列不可用或已占用时不超领，不重复启动，异常请求能定位原因。

### Verification

对照节点心跳、Server 领取记录、活动任务、队列检查和合成候选。

### Dependencies

None

## C [#915](https://github.com/ai-daming/clickvibe/issues/915) 在 Windows 实机验证带任务热升级、Server 重启与退出回收

### Problem & Evidence

第二阶段 #907 的验收使用前台 -once。`apps/integration/hot_upgrade_test.go` 覆盖了重启和补传，尚缺两个正式 Windows 版本的常驻切换。

### Goal

在等待回复、开发和评审期间更换领单进程，并验证短暂断线后同一 Team 能继续交付。

### Non-goals

跨机接管、无人值守服务和其余程序的 Windows 移植。

### Architecture & Technical Constraints

- **Architecture impact**　保留现有 Server 与 Runner 职责，验证常驻进程和任务之间的并发与恢复。
- **Design / Module Anchors**　`docs/design/windows-native.zh-CN.md` 第 4、6 节，`apps/internal/node/drain.go`、`sweep.go` 与 `apps/integration/hot_upgrade_test.go`。
- **Invariants**　不重新领取同一活动工单，不更改审批规则，未确认的归档必须保留。
- **External I/O & Failure Contract**　短暂离线时保留待传内容。恢复后核对交付次数，错误要能定位实际阶段。
- **Contract & Compatibility**　沿用现有协议、命令和配置，保持 macOS 与 Linux 行为。

### Acceptance Criteria

- [ ] 两版本切换时同一 Team 保留工作区与领取权，能收到用户回复并完成开发和评审。
- [ ] **Failure Path**　Server 同地址、同数据目录重启，断开可观察，原 Team 恢复通信，日志和待传记录齐全。
- [ ] Server 仅接收一次候选，检查与审查对象一致。活动目录不误删，确认归档并满足清理条件后能回收。

### Verification

保留分场景的版本、会话、容量、回复、日志和交回证据，区分实机与定向测试。

### Dependencies

Depends-on: #913
Depends-on: #914
