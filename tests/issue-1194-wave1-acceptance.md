# Issue #1194 wave 1 — 验收测试报告（协议收口）

Commit: 4db43b16 `fix(protocol): close #1194 wave 1 contract gaps`（基于 043396d7，#1194 wave 1 协议提交）。
范围：仅协议（`apps/internal/protocol/`），无 Team/Intake/Server wiring、无存储或路由变更。

## 落实的缺口

1. **Launch 身份复用**：`CredentialLaunch` 改为 `JournalUsageLaunch` 的类型别名（`credential_selection.go`），无平行结构体；wire 形状与 #645 usage.json 完全一致。
2. **Selection 外层定位**：`CredentialSelection` 新增 `Project/Issue/Device/RecordChannel/RecordConversation/RecordKey` 与生产方归档 `ID`，独立查回时可定位外层上下文并 join。
3. **逐请求归属**：归属从 launch 级移到 `UsageDetail` 的管理端 sidecar 字段（`credential_selection`、`credential_attribution`、`credential_attribution_reason`）。同一原生会话跨轮、同一 launch 中部分请求已证实、部分 unknown 可以并存，按具体请求判定，不做整 launch 推断。`ValidateCredentialAttribution` 与 `UsageReport.Validate` 强制状态/理由配对。
4. **无同义 Member query / 无同义 Report**：删除 wave 1 暂加的 `UsageQuery.Member`（沿用既有 Agent 成员维度）；删除 `CredentialHistoryReport`，管理端数据以附加字段 `Selections`/`Unattributed` 挂在既有 `UsageReport` 上，原聚合查询与字段完全兼容，且旧报告（无 sidecar）依旧有效。
5. **Requests 可区分"无证据"与"已证实零"**：`Requests` 改为 `*int`，nil = 未记录请求总数，present 0 = 已证实零；分类计数（Reported/TrueZero/Missing）要求总数存在。wire 上 nil 不产生 `requests` 字段，0 产生 `"requests":0`。
6. **失败切换不强要模型标签**：failure-switch 在上一尝试无显式模型标签时仍可归档——实际 attempt 序数 ≥ 2 且至少有失败候选身份或记录的 bounded redacted cause 之一；无任何引用仍被拒绝。
7. **Runner 命名 sidecar**：新增 `CredentialSelectionName = "selection.json"`，与 `usage.json` 同为命名 journal original，由同一 JournalSummary Files 条目引用；公开 JournalSummary 不内联任何 selection 内容，Server 经同一 original store 按 digest 读回，仅在管理端 surface 输出。

## 测试结果

`cd apps && go test ./internal/protocol/ -count=1` → **ok**（本机 macOS）。`go vet ./internal/protocol/` 通过；改动文件 `gofmt` 干净（`model_resolve_test.go` 为基线遗留未格式化，本次未触碰）。

新增/更新的关键测试：

- `TestCredentialSelectionValidation`：各 kind 的有效与无效矩阵；含"无标签但已记录 cause 的 failure-switch 有效"、"无任何引用的 failure-switch 无效"、"无总数却给分类计数无效"。
- `TestCredentialLaunchReusePinsAlias`：别名钉死，JSON 往返与 `JournalUsageLaunch` 一致。
- `TestCredentialSelectionRequestsNoEvidenceVsProvenZero`：nil 与 0 在 wire 上可区分，0 不会被省略、nil 不会被伪造。
- `TestCredentialAttributionSidecarPerRequest`：closed reason 集合、known 不带 reason、reason 不能脱离 state、空 sidecar 合法。
- `TestUsageReportAttributionSidecarValidation`：既有 `UsageReport` 上的附加 sidecar 校验，含同一 launch 内"已证实 + session-rotated unknown + 无 sidecar"三类 detail 并存；无 sidecar 的旧报告仍有效。
- `TestCredentialSelectionOutcomeTotalsNotMerged`：selection JSON 不含 fact 形字段，也不含 launch 级 attribution。

## 未验证 / 后续 wiring（按约定不在 wave 1）

- Runner 写 sidecar、Intake 归档与公开读入口裁剪、Server 管理端装配与通用下载鉴权——类型与校验已就绪，落地属后续 wave。
- 生产 Linux（Ubuntu）平台尚未运行本套件；本地仅 macOS。
