# Issue #1194 — 私有引用投影验收报告（journal-projection）

提交：本次 worker 提交（基于集成基线 821444f6，含 wave A 85ca01bd 私有原件清单权限标记与 5b9ccfa7 读边界）。
范围：普通（非管理员）Web/控制台 list、detail、search 与导出（plain NDJSON、manifest-only、bundle）不再泄露管理员私有凭据选择引用 —— 父 JournalSummary 事件正文的 Files 引用（rel `selection.json` + digest）、journal 投影 Files、私有原件自身 OriginalKind 事件的 digest/path/URL 与导出清单；管理员读、存储事件与 /api/usage 的内部权威摘要不受影响。不含传输/生产者改动、不含管理端 usage 映射改动。

## 落实内容（apps/internal/server）

1. `journal_public.go`（新）：唯一投影入口。
   - `publicJournalBody`：JournalSummary 正文对普通调用方去掉私有 Files 条目 —— 已知 selection 槽位（按 spool 角色，即使字节缺失/清单不可读也绝不公开）或 digest 的持久 manifest 标记为 admin-only；其余正文逐字节保留，admin 原样返回。重序列化失败 fail closed 返回空正文，绝不回退到未投影文本。
   - `publicEventReferences`：私有原件事件的 digest/managed path/status 对普通调用方清空（行保留，分页/顺序/覆盖形状不变）；admin 不变。
   - `publicJournalRowSummary`：索引列表 snippet —— 命中私有槽位引用的 journal 行按投影正文重算 snippet，私有原件行（snippet 即 digest 路径）置空；admin 与普通行保持存储 snippet。
2. 接线（全部经 `p.AdminUser(ctx)` 判定，仅序列化层，存储事件与内部 filter 不变）：
   - `projectLogEvent(ctx,…)`（detail LocateLogOriginal、索引导出 ExportLogs、bundle 事件）；
   - `logsQuery` legacy 全文读（legacy list / legacy export / legacy bundle / logEvent 回退）；
   - 索引列表 `projectRow`/`logItemForRow`（LogsPage、ExportManifest、search hits）；
   - 搜索 `searchLogsIndexed`：journal 正文先投影再匹配/摘要，私有原件行（OrigDigest）对普通调用方整行跳过；
   - `LocateLogOriginal` 的 wave A「私有原件 detail 一律 not found」判定改用行存储 OrigDigest，先于投影回答（不回退 85ca01bd 行为）。
3. 内部消费者核实：`/api/usage`（collectTeamUsage 经 LogsQuery）——admin ctx 原样拿到 selection 引用（withSel 路径全部为 admin），普通 usage 读只丢 selection 条目、保留 usage.json/evidence 引用与请求计数；delivery_recovery、exec_artifact_drain、monitorexport 走原始磁盘读，不经投影；progress/collaboration/artifact_history 的 filter 只匹配 worker/delivery/artifact kinds，不受影响。无新增 flag/配置。

## 测试（真实 HTTP 边界，`journal_projection_1194_test.go`，5 个新回归）

环境：finishIssue 后经 `s.Log` 归档一个 launch：selection.json（写时 persist admin 标记）+ usage.json + model_out 三个原件及各自身 OriginalKind 事件 + 父 JournalSummary（selection 引用置于 Files 首位使 160 rune snippet 覆盖它）。普通调用方 = 直连 connector（无 Basic、无 admin stamp，等同父进程转发的普通会话）；管理员 = 经 server Handler 代理的 admin Basic 请求。

- `Test1194ProjectionDetail`（/api/logs/event）：普通 detail 事件正文无 rel/digest、保留普通原件与 download_url；journal.files 恰为 2 条且全部 online+URL；admin 3 条、selection 含 download_url。
- `Test1194ProjectionLegacyListAndPlainExport`（/api/logs 与 /api/logs/export legacy 全文）：普通无 rel/digest、含 usage digest；admin 含。
- `Test1194ProjectionListSnippet`（索引分页列表）：普通 snippet 无 rel/digest 前缀；admin 含。
- `Test1194ProjectionSearch`（`q=selection.json` 与私有 digest）：普通 0 命中、响应无 rel/digest/journal 行；admin 命中 journal 摘要。
- `Test1194ProjectionManifestAndBundle`（/api/logs/export/manifest 与 /bundle）：普通 manifest 无私有 digest、2 条普通原件、URL 完整；admin 3 条；普通 bundle 无 rel/digest、2 个原件；admin bundle 3 个且 selection 字节精确。

基线验证：stash 全部实现后（仅留测试）在 821444f6 基线上运行同批测试 —— 5 个全部失败，分别命中父 e.Text（rel 泄露）、嵌套 Files、manifest digest+download_url 泄露；恢复实现后全部通过。

既有测试适配（fixture 层，非放宽断言）：
- `Test1194BoundaryLocateLogOriginal`、`Test1194UnmarkedSelectionFailsClosed` 的内部索引/摘要定位步骤改用 admin ctx（这两步是取行/引用的基建，被测面不变）。

## 运行记录

- `go test ./internal/server/ -run 'Test1194' -count=1` → ok（含新 5 项与 wave A/B 既有项）。
- `go test ./internal/server/ -run 'Test1194Projection|Test1194Boundary|Test1194Visibility|Test1194CredentialUsage' -race -count=1` → ok。
- 触面回归 `-run 'Usage|Journal|Credential|Visibility|Original|Logs|LogIndex|Export|Archive|Collaborat|Evidence|Boundary|Projection'`：仅 2 个失败，均为基线已有失败（clean 基线同样失败，已复验）：`TestE2EReviewRecoveryMissingOriginalBlocksDelivery`（受管 TMPDIR 下 git xcrun_db cache 写入被拒，errno=Operation not permitted）、`TestCollaborationReadFailureWritesNothing`（同一沙箱 git 决策 ref 读写类失败）。完整日志见 worker 产物 `focus.log`、`journal-projection-1194.log`。
- `GOOS=linux/darwin/windows go build ./internal/server/` 与 `go vet ./internal/server/` 全部通过（本次未触碰平台相关代码）。
- 未执行：全量测试套、生产 Linux 平台实跑（本地仅 macOS）。

## 局限与未验证项

- 索引列表对私有原件行保留事件行但清空引用（而非整行隐藏）；若评审倾向整行隐藏需另行确认（会影响普通列表行数语义）。
- 权限仍由持久 manifest 标记承载（wave A），本投影对 digest 无清单时按 rel 槽位名 fail closed；F1（统一由写时边界承载）仍为开放项，与本投影兼容。
- 搜索正文匹配对普通调用方基于投影后正文；对 admin 无变化。
