# Issue #1194 wave B1 — 管理员 usage 查询验收报告（usage-server）

Commit: 本次 worker 提交（基于集成基线 fb62255d，wave A 私有原件清单权限标记 + Connector 归档投影）。
范围：仅管理员 usage 查询 —— `apps/internal/server/credential_usage.go`（新）、`usagequery.go`、`usageissue.go` 与其回归测试；`/api/usage` 路由沿用既有 console 鉴权分支，无需改路由。不含探针分类、不含公开读/下载/导出面改动、不含传输存储代码。

## 落实内容

1. **Runner（Team）selection 读回，以持久权限标记为信任锚**：`readLaunchSelection`（`credential_usage.go`）按 JournalSummary Files 引用的 `selection.json` digest 经同一 original store 读回；信任前提是原件自身 manifest 携带写时持久化的 admin visibility 标记（wave A 私有 ingress 写入）。无标记、manifest 缺失/不可读一律 fail closed——记账 gap、不给 selection，该 launch 请求回退到标注 unknown。不按内容探测分类（F1 结论的 wave B1 侧应用）。
2. **Intake selection 正确限定作用域**：`intakeUsageEntries` 只信任 `Source == intake` 且外层定位与归档记录自身的 scope（project/channel/conversation/record key）完全一致的 selection；错配或非法的选择作为 bounded gap 上报、绝不作为归属依据。
3. **逐请求归属（沿用第 2 轮有效逻辑）**：`attributeUsage` 以 record namespace + `usage.Fact.Key()` join；单一 selection 引用即 known；同 namespace 多记录引用同 key 为 rotation（unknown/session-rotated），除非全部记录证明同一凭据（同 scope replay 保持 known）。无 selection=pre-archive，自身未引用=unlinked。归属在过滤前对全集计算，credential 过滤不参与判定。
4. **Dedupe replay 边界**：去重折叠时 proven known 严格同 namespace 才可被复用；session-rotated 的负判定永不被借来的 known 覆盖。selection transition 的 launch 总数留在 selection 记录上，永不并入请求行。
5. **管理端 sidecar 与过滤**：`credential` 查询参数仅限管理员（非管理直接 400）；admin 报告附加 `Selections`/`Unattributed` 与逐请求 `credential_selection/credential_attribution[_reason]`；普通调用方报告形状与现有字段完全不变，无任何新敏感关联。
6. **过滤维度沿用既有 query**：project/issue/channel/conversation/session/role/agent/device/cli/provider/model/state 对 selection 侧同样生效（`credentialSelectionMatches`），credential 精确匹配归档凭据 ID。

## 测试结果

- `cd apps && go test ./internal/server/ -run 'Test1194' -count=1` → **ok**。
- `go test ./internal/protocol/ ./internal/usage/ -count=1` → **ok**。
- 触面回归（`-run 'Usage|Intake|Journal|Credential|Artifact|Visibility|Original'`）除既有环境性失败外全部通过。
- 基线环境性失败（与本次改动无关，clean 基线同样失败，见下）。

新增/更新关键测试（`credential_usage_1194_test.go`）：

- 同一 launch 内 known + unlinked 并存、citation 引用 selection ID、credential 过滤精确、外 来 ID 无推断；普通读无 sidecar 且聚合一致、credential 过滤被拒。
- 旧归档 pre-archive；rotation 双 selection 保持可见且请求只计一次、双方 credential 过滤均不认领；重投不新增。
- 同 scope replay 保持 proven known，launch 总数不并入行；failure-switch 的 429 cause 原样保留、cooldown-skip 证实零独立可查；非法 selection 成 gap。
- **未标记 selection fail closed**（新增）：manifest 无 admin 标记 → 无 selection、gap、unknown、credential 过滤不认领。
- HTTP：普通 caller 的 `/api/usage` 无 sidecar、`credential` 参数 400；verified admin 过滤与 sidecar 正常。
- Intake：正确 scoped selection 归属 known；mis-scoped（他人 key）被拒并成 gap；跨 source（team selection 混入 intake 记录）不合并。

## 未验证 / 环境说明

- 本沙箱中 `TestSynthTreeSANeverRunsMergeDriver`、`TestClearProgressRefReadFailureIsError`、`TestE2EReviewRecovery*` 在 clean 基线与本次改动树上同样失败，原因均为受管 TMPDIR 下 git 无法写 cache 文件（`xcrun_db` errno=Operation not permitted），属环境性基线失败，非本次改动引入；已按要求只做聚焦运行，未做全量重复跑。
- 生产 Linux（Ubuntu）平台未运行；本地仅 macOS。
- 其他公开读/下载/导出面（wave B2）与 transport 存储代码不在本次范围。
