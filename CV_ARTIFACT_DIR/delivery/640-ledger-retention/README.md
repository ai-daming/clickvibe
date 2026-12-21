# 640 ledger-retention — 趋势副本清理故障恢复修复

提交：`2745bc8c`（基于 3d24ed4e，即 b98c07c5 合并后的当前候选）

## 问题复核（两处真实缺陷）

1. **写后校验失败丢失原件**（copyretention.go `sweepCopyRetention`）：
   `atomicWrite(kept)` 成功后回读校验失败只登记 failed，磁盘上留的是错误的新文件，
   清理前原件（含被清理点）不可恢复。
2. **完成记录失败后旧内存趋势回写**：`s.storageTrend = kept` 原在
   `saveCopyCleanupRun` 成功后才执行；完成记录失败时内存仍是清理前趋势，
   后续 `appendTrendLocked` 观察写回会把已回收点复活到磁盘。

## 修复（最小改动）

- 校验失败后原子写回清理前原件（`st.points`，与回读校验同基准精确比较）；
  恢复本身失败记为固定原因 `history_restore_failed`；run 记 failed、释放量恒 0。
- 验证通过的历史先采纳进内存（storageTrend/Loaded/Corrupt），再保存 completed
  记录；记录失败只返回诊断，内存与磁盘保持一致，不会被旧值回写。
- 测试接缝为 Server 字段（生产恒 nil）：`copyTrendPostWrite`（重写后、回读前注入
  损坏/不一致文件）、`copyTrendCompletionFault`（completed 保存前将 storage 目录
  置只读使提交 rename 失败，started 记录与趋势文件完好）。
- Console storage.js 词表新增 `history_verify_failed`/`history_restore_failed`
  中文解释（未知原因仍原样渲染，语义不变）。

## 计量与重启语义（验证点）

- 校验失败 + 原件恢复：重启后 failed 记录不被 reconcile 改动、不加字节；预览仍把
  老点列为可回收；随后干净清扫恰好回收一次（同 batch id upsert，不重复计量）。
- 完成记录失败：磁盘趋势已是回收后状态、内存无旧点；重启 `New→reconcileCopyCleanup`
  对 started 记录按实际盘面核对一次（released == estimated == 实测文件字节差），
  重复 reconcile/再清扫不重计。

## 验证结果（go1.27.4，GOCACHE/GOPATH 在 TMPDIR）

- `go test ./internal/server ./internal/protocol ./internal/connector ./cmd/clickvibe-server -count=1` 全绿
- `TestCopyRetention` 连续 5 次 `-count=1` 稳定绿（修复过并行接缝串扰后的 flake）
- `go build ./...`、`go vet ./internal/server`、`git diff --check HEAD^ HEAD` 通过
- `node internal/connector/storage_test.mjs`：all 37 tests passed

关键测试：`apps/internal/server/copyretention_restore_test.go`
（TestCopyRetentionVerifyFailureRestoresOriginalAndKeepsAccounting、
TestCopyRetentionCompletionRecordFailureKeepsMemoryAndDiskConsistent）。

## 合并注意 / 限制

- 合并要点与上一轮一致：server.go New 同时保留 reconcileArtifactCleanup 与
  reconcileCopyCleanup；protocol/retention.go、protocol/storage.go 与同伴分支同内容。
- 本次改动仅在 server 包内 + storage.js 词表两行，不触碰协议字段。
- 未实际清理生产数据；测试故障通过生产恒 nil 的显式接缝注入。
