# Issue #1194 — Server 回滚私有字节边界验收报告（original-read-boundary）

Commit: 本次 worker 提交（基于集成基线 5f0a2e2e，修复 fa193342 旧 Server 回滚后静默读取已接受私有 payload 的缺陷）。
范围：仅 persisted 私有字节边界的 fail-closed 承载方式 —— `apps/internal/protocol/original.go`、`apps/internal/server/exec_artifact.go`、`apps/internal/server/credential_visibility.go` 及回归测试。不含公开 journal 线协议改动、不含 Runner/Intake 改动、不含内容探测分类。

## 缺陷与修法

- 缺陷（lead 已核实 fa193342:apps/internal/server/original.go）：旧 `openOriginalManifest` 用宽松 `json.Unmarshal` 解码、`Valid()` 只强制 `version==1` 且无 visibility 子句。现私有 ingress 在同一 `originals/<digest>` 布局、同一 version=1 manifest 上附加 `visibility:"admin"` 字段——旧 Server 重启回滚到同一归档时会忽略该字段，把已接受的私有 payload 当普通原件读出。
- 修法：**私有标记搭在旧 reader 自身强制的 version 检查上**，不再作为可被宽松解码忽略的自由字段。
  - 私有原件持久化 `version:2` + `visibility:"admin"`（ingress 暂存写入与同 digest replay 升级 `persistOriginalVisibility` 两条写路径均置 version=2）；普通原件保持 `version:1`、无 visibility 字段。
  - 当前 `Valid()`：version ∈ {1,2}；v1 必须 `Visibility==""`，v2 必须 `Visibility==admin`，其余组合一律 corrupt（fail closed）。中间态 v1+admin 组合从此不再可写。
  - 旧 reader 对 version=2 manifest 的结果：自身 version 检查失败 → `serveOriginal` 走错误面，永不重组私有字节；凭证读回、日志展开、导出等面同 reader 同样 fail closed。

## 对照核实（lead 复核补充，未扩大修改）

- **旧 Server delivery_recovery `confirmedEvidence`（fa193342:delivery_recovery.go:193-230 review-evidence 分支）**：逐项要求 JournalSummary.Files 每个原件 manifest 能被旧 reader 打开。回滚后遇 v2 私有 manifest（新 launch 的 selection sidecar `selection.json` 被 Files 引用时）→ 报命名 gap「journal original X of summary Y is not archived」。影响有界：仅命名 gap、可恢复失败，**不泄露字节、不新增敏感关联**（digest 引用本就在已归档 summary 中公开）。**正确恢复路径**：回到当前 Server 执行恢复——现行 `openOriginalManifest` 接受 v2，`confirmedOriginalSegments` 与 version 无关，同一证据原样确认，无需重传。**无需改动公开 journal 线协议**（summary 仍按 digest 引用，语义不变），故未改。
- **旧日志/引用面**（旧 Server logjournal/logexpand/loglocate/logsearch/monitorexport/credential_usage）：均经旧 `openOriginalManifest`，v2 manifest 出错时按缺失/不可展开降级，无字节交付。
- **Intake**：无对 Server originals 目录的磁盘读（其 `OriginalRel` 是自身 spool 布局），回滚方向无暴露。
- **监控导出**：仅扫 native/，selection spool role 不进入（与 lead 结论一致）。

## 测试结果

- `cd apps && go test ./internal/protocol -run TestOriginalManifest -count=1` → **ok**。
- `cd apps && go test ./internal/server -run Test1194 -count=1` → **ok**（含全部既有 #1194 可见性/回放/边界用例）。
- 触面回归 `-run 'Test1194Boundary|TestOriginalStatus|TestArtifact|Recover|DeliveryRecover'` 及 `./internal/artifactstore ./internal/protocol` 全量 → 除既有环境性失败外通过。

新增/更新关键测试：

- **`original_rollback_1194_test.go`（红/绿回滚回归）**：真实当前 HTTP 私有 ingress（node client PUT 私有 kind）落盘后——(1) 持久 manifest 为 version=2+admin；(2) **逐字复制的 fa193342 baseline reader**（文件内注明来源 `git show fa193342:apps/internal/server/original.go` 与 `.../protocol/original.go`，receiver 改自由函数）对同一 manifest 失败，且失败原因正是 `unsupported original manifest version 2`；(3) 同 ingress 并行归档的普通原件保持 version=1 且 baseline reader 仍能读；(4) 当前授权面不变——普通原件普通 caller 200、私有原件普通 caller 404、admin 精确字节 200。
- `protocol/original_test.go`：v1+admin、v2 空/未知 visibility、v3 一律拒绝；v1 纯净、v2+admin 接受。
- `credential_visibility_1194_test.go`：pre-#1194 兼容分支改为真实旧形态（version=1 + 无 visibility），语义不变。

## 未验证 / 环境说明

- `TestE2EReviewRecoveryMissingOriginalBlocksDelivery`、`TestE2EReviewRecoveryReusesFormalApproval` 在 clean 基线 5f0a2e2e（独立 worktree 复跑）与本次改动树上同样失败：受管 TMPDIR 下 `/usr/bin/git` 无法写 xcrun cache（errno=Operation not permitted），环境性基线失败，非本次引入。
- 生产 Linux 未运行；本地仅 macOS。已按要求只做聚焦运行。
