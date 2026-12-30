# #1085 运行期能力契约（Wave 1）

> 范围：只建立 Server 侧的共享运行期能力谓词、事实与诊断契约，以及建议的接入接口文档。
> 本波**没有**接入领单门禁、Web 状态填充、Connector、飞书去重或告警生命周期。

## 文件边界

| 文件 | 职责 |
|---|---|
| `apps/internal/server/runtime_capability.go` | #1085 事实契约：`RuntimeCapabilityScope`、`RuntimeCapabilityRequirement`、`RuntimeCapabilityDiagnostic`、`RuntimeCapabilityRunnerFact`、`RuntimeCapabilityFact`、稳定原因码、事实构造 `(*Server).RuntimeCapability` 与稳定签名。 |
| `apps/internal/server/runtime_capability_match.go` | #1085 匹配与诊断构建：与 #1082 共用的 `modelCapabilityFailure`、脱敏原因文本/固定 cause、等待能力与平台 scope 诊断。 |
| `apps/internal/server/model_gate.go` | 仅把原先的 `modelSatisfies` 匹配体抽到新契约中复用；`modelSatisfies` 保留原签名与返回文案，配置期门禁行为不变。 |
| `apps/internal/server/runtime_capability_1085_test.go` | 契约单测：结构化原因、离线/未知阻断、恢复签名、逐 Runner 默认档折叠、平台/等待 scope、租约/负载不影响健康事实、JSON 形状与脱敏。 |

## 事实来源与边界

- **必需目标**复用 #1082 的四层折叠 `projectRequirements`：
  `项目内具体身份 > 项目兜底 > Runner 级默认 > 全局兜底`。因为 Runner 默认档属于折叠的一层，事实按每个候选 Runner 自己的默认档解析；顶层 `Requirements` 是各 Runner 折叠与项目默认折叠的并集（排序去重）。`Effort` 不参与匹配（与 #1082 一致）。
- **匹配**复用 #1079/#1082 的精确 `CLI → model` 判断：CLI 观测必须 `available`，`auth` 必须 `configured`，`sandbox` 必须 `available`，模型必须在目录中。旧 Runner 缺字段、未上报目录、缺 auth/sandbox 子观测都是 `unknown`，绝不算满足。
- **健康不等于负载**：`Online` 只来自唯一心跳登记表（`isRunnerOnline`，35 秒心跳时限）。`Capacity`、`Active`、活动租约、队列占用都不进入事实，也不会把健康 Runner 判成不健康。健康但繁忙的 Runner 仍是能力满足；能否立即领取由原有租约/容量路径单独决定，不能把它记成能力失配告警。
- **等待/平台资格**：`RuntimeCapabilityScope` 可带 `Platform` 与 #1064 的 `WaitCapability`。`runtimeCapabilityScopeFromWait(w)` 只对 `Stage == platform` 的等待投影平台与单能力要求；其他等待不带 scope。非空 `Platform` 下，平台未知或不同的 Runner 不合格（与 #1064 `claimerMeetsCapability` 的 fail-closed 规则一致）。请求声明的平台仍由既有 #1022 `platformDispatchBlock` 处理，不并入能力要求。
- **诊断**：`Reason` 是稳定机器码；`Cause` 只允许协议固定原因枚举（如 `sandbox-refused`、`probe-failed`），自由文本一律丢弃；`Message` 经 `p.Diagnostic` 界限与脱敏。结构化字段不包含路径、凭据、原始日志或请求上下文。
- **签名**：`Fact.Signature` 对结构化字段做确定性哈希，不含展示文案。同一事实重复读取签名相同；Runner 上线/掉线、能力变化、需求变化或 scope 变化会改变签名，可供后续波次做飞书去重与恢复判定。

## 已核对的真实接入缝

### 1. 领单 / 队列派发缝（后续波次，不在本波接入）

- 普通工单路径：`Server.claim` → `claimProject` → `selectClaim` → `dispatchCandidate`（`claim.go:360`）→ `claimCandidate`（`claim.go:498`）→ `prepare`（`server.go:1414`）。
- 队列重验路径：`Server.claim` → `queueTurn`（`mergeturn.go:43`），最终 `admitClaim`。
- 请求局部的 Runner 身份与平台声明已在上下文里：`claimRunnerOf(ctx)`（`lease.go:43`）、`claimPlatformOf(ctx)`（`claim_platform.go:27`）。`RuntimeCapability(project, scope)` 从同一身份目录与同一心跳表计算整支舰队事实；`fact.Blocked` 表示“需求存在但没有任何在线合格 Runner”，`fact.AllowsRunner(runnerID)` 表示请求这台 Runner 是否满足（`Required()==false` 时恒放行）。
- 建议接入顺序：
  1. 在 `dispatchCandidate` / `queueTurn` 的最终派发前，以 `runtimeCapabilityScopeFromWait(d.Wait)` 计算 scope，读取 `RuntimeCapability`。
  2. 若 `fact.Blocked` 或 `fact.Required() && !fact.AllowsRunner(claimRunnerOf(ctx).id)`：本次候选不派发、不创建租约、不降级模型；按后续设计写入阻塞/等待状态并触发告警（状态持久化形状由下一波决定）。
  3. 在 `admitPrepared` / `queueTurn` 的 `admitClaim` 之前（慢读之后）用同一谓词复查，避免准备期间 Runner 掉线或能力变化仍拿到租约（参照现有 `claimerMeetsCapability` 复查位置 `claim.go:596-602`）。
  4. 不要用租约占用/Capacity 作为能力阻断原因；那种情况不是 `Blocked`，也不应触发能力失配告警。
- **需要后续波次明确选择的模型来源（重要发现）**：
  - 当前领单冻结快照 `freezeIdentitySnapshot`（`identity_freeze.go`）经 `assembleIdentityPreview` → `effectiveOverlay` → `resolveEffectiveModel` 只解析“身份自身 Model + 项目 overlay”。它**没有**经过 #1082 的 `projectRequirements` 四层折叠，因此 `GlobalDefault`、`ProjectIdentities.Default`、`RunnerDefaults` 可能存在于配置期校验/本契约的需求中，却不出现在冻结快照里；若身份与 overlay 都未设 Model，冻结快照 `Model == nil`，Team 会回退到 Runner 本地配置命令（`team/identity_snapshot.go`）。
  - 本契约按 Issue 要求复用 #1082 的配置解析；真正接线前必须决定：要么让冻结路径也按四层解析（使执行模型与门禁需求一致），要么门禁同时核对冻结快照的具体模型。否则可能出现“门禁按配置默认模型放行，但快照执行的是另一个/本地模型”的缺口。本波不修改冻结与领单路径。

### 2. Web 状态缝（后续波次，不在本波接入）

- 项目级状态在 `status.go` 的 `statusView` / `projectView`（`/api/status`），工单级在 `server.go` 的 `displayItem` / `itemStatusRows` 与 `protocol.Item`（`protocol/types.go:1060`）。
- 建议后续把 `RuntimeCapabilityFact`（或其中的 `Blocked/Requirements/Runners/Signature`）作为**可选 `omitempty` 字段**挂到需要展示的工单/项目状态；字段本身已带 JSON 标签，空项目不会产生伪告警。`Runners` 始终是数组（无 Runner 时为空数组，不省略成歧义 nil）。
- 现有 #1064 的 `extWait.Capability` / `capabilities.go` 是“单个等待能力（model-login/entry）”的显示与交接逻辑，与本契约的“项目全部必需身份 CLI/模型”是两种概念；不要在状态里混用字段或把 #1064 的等待文案当作 #1085 失配告警。

### 3. Connector / 飞书通知缝（后续波次，不在本波接入）

- 飞书通过 `connector/feishu.go` 注册 `OnIssueMessageDeferred`（普通通知）、`OnApprovalNotice`（带 `NoticeReceipt` 的审批通知）与 `OnProgress`；当前通知去重依赖 Connector 持久化账本（`fsDedupOut` 等）和稳定 `RequestID`，服务端审批/完成通知依赖 `decision.ApprovalNotice` / `FinishNotice` 的欠发标识与回执结算（`approvalnotify.go`、`delivery.go`）。
- 建议后续失配告警采用同一收敛原则：服务端用 `project + Fact.Signature` 形成稳定告警身份（或把等待中的告警身份持久化进 decision，随状态恢复清除/重建），Connector 用该稳定身份/签名做持久化去重；只在实际失配状态变化时发一条，同一状态重启或重复回调不重发；Runner 恢复或配置匹配后签名变化、状态清除，后续再次失配按新的签名重新告警。
- 失败路径必须遵守现有失败契约：飞书发送超时/失败只记有界、脱敏、可诊断的结果，不阻塞 Server 主调度和 Web 失配状态；发送失败的重试边界与去重账本由 Connector 后续波次实现。

## 本波实际未做 / 未验证

- 未改 `claim.go`、`mergeturn.go`、`server.go` 的派发/状态投影、`protocol.Item`、`status.go`、`connector/*` 的通知与去重代码。
- 未实现告警生命周期、飞书发送失败降级、Web 展示字段填充；这些需要后续波次按上面的缝接入。
- 单测只验证本契约的谓词/事实/诊断/签名与模拟负载不影响健康事实；未跑完整集成验收闭环。
