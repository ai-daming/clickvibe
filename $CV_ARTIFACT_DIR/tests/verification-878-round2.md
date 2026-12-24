# #878 第二轮收紧验证结果（提交 b2ebc7fc，分支 clickvibe/f1916530dae6514fd8ba7c17）

## 改动

1. **handoffRound / handoffMatchedRound（review.go）**：匹配限定正式整单交付轮 — 排除 invite/reset 之外，再排除 Kind=specialist/consult 与 Object 记录。此前这三类记录即使 Head/Base/Digest/Decision/Message（及两种证据形状之一）恰好相同也会被选成交接轮；现在只有无 kind、无 object 的整单交付轮可匹配。冻结邀请视图的行为由此自然派生：视图只有范围/咨询/对象记录 → handoffMatchedRound 不命中 → 完整回退；混合视图含交付轮 → 仍去重。
2. **publishDeliveryEvidence（review.go）**：按 publishWithWorkers 的实际生成结构收紧为固定相邻行序 — 整段多行 "reviewer: <结论>"（逐行全等）之后必须紧跟 `candidate <head>` 行、`changed files: …` 行、checks 起始行（`checks: none configured` 或 `check 0 passed (…)`），各绑定行全文恰一次；结论段出现两次即判歧义。不满足任一条件（非相邻、缺 checks、任何顺序错位、非生产者起始行）一律保守回退完整文本。返回值仍为剥去唯一结论段后的剩余证据（worker 多行与全部机器行保留）。
3. **team.go handback**：publishDeliveryEvidence 只调用一次，同时决定 Delivery evidence 块与 Round summary 去重；摘要去重仅发生在生成形状被识别时（Summary==Message 此时才是已证明的生成副本），非 publish 形状的相同摘要保留。

## 测试

- `handoff_boundary_878_test.go`（新）：
  - TestHandoffRoundMatchesOnlyWholeDeliveryRounds：specialist/consult/object 在两种证据形状（生成形状、自证事实相同）下均不匹配；同字段整单轮两种形状均匹配（6+2 子测试）。
  - TestHandoffFrozenInvitationViewFallbackAndDedupe：真实 Run、真实 Reviewer 冻结视图输入 — 视图只有 specialist/consult/object 记录时完整回退（Review/Verified facts/Round summary 全保留）；混合视图去重（结论恰一次、Delivery evidence 块、机器行保留）。
  - TestHandoffUnprovenSummaryStays：精确证据匹配但非 publish 形状时，Summary==Message 保留（不按未证明重复删除）。
- `handoff_publish_878_test.go`（更新）：样例 evidence 改为真实 publish 的 checks 起始行 `check 0 passed (…)`；形状单测补多行结论识别、缺 checks、candidate/changed files 顺序错位、结论与 candidate 之间插行、checks 非生产者起始行、candidate 行两次等 12 种不符形状全部回退。

## 检查结果

- `go build ./...`、`go vet ./...`、`gofmt -l`（apps 模块）干净。
- `go test ./internal/team -count=1` 全绿（138s，含全部既有 handoff 失败路径用例，未改动其断言）。
- `go test ./internal/server -count=1` 全绿（39s）。
- `git diff --check HEAD` 干净。

## 局限

- macOS 未复跑（本环境 Linux）；生产故障措辞类用例不涉及本次改动路径。
- 上轮样例文件（evidence-878-publish-*）仍代表渲染行为；本轮只收紧识别条件，未改变命中时渲染模板。
