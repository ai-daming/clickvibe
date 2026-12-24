# Windows Runner 第四阶段工单与依赖

[实施设计](windows-runner-stage4.zh-CN.md)。A、B 可并行，C 汇总二者的验收证据。

## A [#917](https://github.com/ai-daming/clickvibe/issues/917) 修复 macOS Node 跨 Runner 恢复测试的沙箱夹具重复绑定

### Problem & Evidence

`d2018375` 上 `go test ./internal/node` 在 macOS 编译失败。`team_sandbox_darwin_test.go` 和 `recovery_fsbox_darwin_test.go` 重复绑定 `team.fsboxToolPath`，导致 Worker 和评审恢复用例均无法运行。Windows 的 Node 测试也因跨模块用例引入本地 Server 及尚未移植的 Backup、Intake 而编译失败。

### Goal

恢复 macOS 上两组恢复测试的编译和真实执行。

### Non-goals

不扩展至 Windows Server、Intake、Backup 移植或生产部署。

### Architecture & Technical Constraints

- **Architecture impact**　none。仅测试夹具。
- **Design / Module Anchors**　`docs/design/windows-native.zh-CN.md` 第 4、6 节，apps/internal/node/*fsbox*test.go、team_sandbox_*test.go、apps/internal/sandboxtest。
- **Invariants**　只调整测试夹具，保留真实 Node 到 Team 调用和原有隔离边界。
- **External I/O & Failure Contract**　测试工具不可用时保留明确错误，不静默跳过。
- **Contract & Compatibility**　不改变现有协议、配置、租约时长或审批规则。

### Acceptance Criteria

- [ ] macOS 能运行 Worker 进度和正式评审恢复用例，Windows Node 测试可独立编译，跨模块用例保留在能运行 Server 的测试目标，Linux 保留既有验证。
- [ ] **Failure Path**　未确认的必需原件仍能阻止交付，现有失败断言不减少。

### Verification

在 macOS 运行受影响的 Node 用例，并核对 Linux、Windows 测试目标。

### Dependencies

None

## B [#918](https://github.com/ai-daming/clickvibe/issues/918) 验证原 Runner 在租约过期、暂停和取消后的续回与交回边界

### Problem & Evidence

`apps/integration/remote_delivery_test.go` 覆盖过期续期和被替换，`apps/internal/server/remote_runner_test.go` 核对暂停、取消后的 tick。跨越 Runner 客户端、交回和项目记录的暂停、取消结果仍需联合验证。

### Goal

区分无人接管时的续回与人工撤权后的终止，核对旧任务对工单和交付记录的影响。

### Non-goals

不扩展至 Windows Server、Intake、Backup 移植或生产部署。

### Architecture & Technical Constraints

- **Architecture impact**　验证既有领取、恢复和交回链路。
- **Design / Module Anchors**　`docs/design/windows-native.zh-CN.md` 第 4、6 节，apps/integration/remote_delivery_test.go、apps/internal/server/claim.go、apps/internal/node/client.go。
- **Invariants**　Server 判断当前领取权。过期允许接管，暂停和取消不授予继续执行权。
- **External I/O & Failure Contract**　区分断线、过期和撤权，报告失败阶段，诊断不包含领取凭据。
- **Contract & Compatibility**　不改变现有协议、配置、租约时长或审批规则。

### Acceptance Criteria

- [ ] 无人接管且条件不变时，仍在运行的原 Team 可续期并沿用原工作区交回一次。普通待领任务优先于已过期任务。
- [ ] **Failure Path**　暂停、取消或被替换后，旧任务重连续期和交回均被拒绝，状态不回退，诊断可区分撤权与临时断线，不能重复评论、交付或合并。

### Verification

从真实 HTTP 入口核对续期、交回、状态、诊断和 Git 项目事实，区分允许的晚到归档。

### Dependencies

None

## C [#919](https://github.com/ai-daming/clickvibe/issues/919) 实机验证 Windows 与 macOS Runner 双向接管已确认进度

### Problem & Evidence

第三阶段 #915 仅切换同机进程。`apps/internal/node/e2e_worker_progress_recovery_test.go` 与 `apps/integration/devprogress_test.go` 不能单独证明跨操作系统交接。

### Goal

两台机器互换原执行者和接管者，在 Worker 进度和整合候选两个已确认位置断线并恢复。

### Non-goals

不扩展至 Windows Server、Intake、Backup 移植或生产部署。

### Architecture & Technical Constraints

- **Architecture impact**　验证既有领取、恢复和交回链路。
- **Design / Module Anchors**　`docs/design/windows-native.zh-CN.md` 第 4、6 节，apps/internal/server/delivery_recovery.go、apps/internal/node/client.go、apps/internal/team/recovery.go。
- **Invariants**　新机仅依据 Server 与项目已确认的事实恢复。沿用检查、评审、审批及归档授权。
- **External I/O & Failure Contract**　区分断线、过期和撤权，报告失败阶段，诊断不包含领取凭据。
- **Contract & Compatibility**　不改变现有协议、配置、租约时长或审批规则。

### Acceptance Criteria

- [ ] 两个方向分别核对 Worker 进度和已整合候选的恢复起点。旧机本地未上传改动不得当成已确认进度。
- [ ] **Failure Path**　旧机重连后不得重复交付或改变接管结果。记录暂停、取消、过期无人接管与已接管的区别，并核对各自可归档范围。

### Verification

对照 Server 领取和交回记录、两机工作区与进程、Git 提交关系、评审检查与最终交付次数。

### Dependencies

Depends-on: #917
Depends-on: #918
