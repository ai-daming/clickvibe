# Issue #1194 — Runner 侧 selection 绑定时点修正 · 实际执行证据

Commit: 本次 follow-up（基于 b7bf171c `fix(team): #1194 selection binds durably before exec and keeps absence uncounted`，当前基线 87a6ca3b）。
范围：仅 Runner（`apps/internal/team/`），无协议、Intake、Server 变更；返回祖先关系（`SpoolSelection` → `BindLaunchCredential` → `SpoolNative` → `Record`）保持不变。

## 修正的问题

上一提交在 harvest（`SpoolNative`，CLI 退出之后）才调用 `credrecog.RecognizeIn`。CLI 运行期间可能发生凭证变更（CLI 自身 auth 刷新、Codex sync-back、其他写入者），此时识别读到的是**变更后**的凭证——一次运行可能被记到 exit 时的凭证上，违反 #1194 的"记录实际生效凭证"要求。

## 本次落实

1. **识别绑定在 exec 之前**：新增 `LaunchCredentialJournal.BindLaunchCredential(id, argv, stateDir)`（`launch.go` 接口、`journal.go` 实现）。`session.run` 在每次真实 exec 之前调用（`session.go` 两处：exec 闭包入口、Codex App Server 回退重建 span 后的最终 exec 前）——此时 `privateCLI` 的 provisioning（env login 映射）、Codex auth 刷新、工具链准备等一切可能改变凭证输入的步骤均已完成，识别针对**实际生效 argv 与该 launch 自己的 post-provisioning 私有 state**，读的是按 provisioning 实际写入的 state，绝不回落到 ambient 当前配置；无外部 provider 调用。
2. **无法证明即 unknown**：识别结论（含 unknown 及固定 reason）由 `bindSelectionCredential`（`selection.go`）立刻写回 spool 的 `selection.json`——已识别的记录永不被改写（exec 前的第一次绑定即该 launch 拥有的凭证）；outcome 保持 unknown、无请求数。启动准备在证据前失败时（如 `prepareToolchain` 失败）从未绑定，记录保持 initial unknown，由既有 `bindSelectionLaunchOutcome` 按 launch 生命周期归类。
3. **harvest/恢复绝不重新识别**：`SpoolNative` 不再调用 `RecognizeIn`，只把请求证据（outcome、launch totals、RequestKeys）落到既有 durable 记录上；恢复 rescan 同样不重写。CLI 运行中被换掉的凭证永不重新归属本记录；已绑定的凭证与它的请求证据一起归档。
4. **已确认 launch 标识的恢复**：绑定在 exec 前即持久化，中途崩溃留下的 spool 带着已确认凭证、outcome unknown、零请求声明；`TestSelectionRecoveryPreservesPreExecRecord` 语义不变并继续通过。
5. **删除不再需要的 pending 状态**：durable 文件成为 selection 的唯一状态——删除 `durableJournal.pendingSel` map 与 `selMu`（内存 pending 字段全部移除）。`SpoolNative` 经新增 `spooledSelection(dir)` 从 spool 的 `selection.json` 读回绑定事实（位置、skips、开始时间、绑定凭证与 redacted ref、识别标签）；无记录即不产出（恢复路径从不伪造）。

## 回归 fixture（真实执行）

`TestSelectionBoundCredentialSurvivesMidRunRotation`（`apps/internal/team/selection_facts_test.go`）：

- 真实 `privateCLI(tm.dir, argv)` 走完整 provisioning：host 身份源为空目录（`PI_CODING_AGENT_DIR`），凭证仅来自文档化的 `ANTHROPIC_API_KEY` 环境变量，由 `provisionPiEnvLogin` 在共享 state 边界写入新 state 的 `auth.json`——断言写入内容、断言空 host 源零贡献（环境优先级真实生效，无 ambient 回落）；全程无外部 provider 调用。
- `startLaunch`（pre-exec selection，凭证 unknown、无请求数）→ `bindLaunchCredential`（立即识别并持久绑定，记录变 identified）→ 真实本地 fixture 进程执行：写入带真实 usage 的 pi 原生会话，并把 `auth.json` 换成另一把 key（模拟 CLI auth 刷新/其他写入者）→ `harvestLaunch`（真实 usage/selection 归档）→ `finishLaunch`（确认归档）。
- 断言：归档 selection 保持 exec 前绑定的旧凭证 ID、outcome confirmed、Requests=1 且 RequestKeys 锚定本 launch；旋转后 key 的 redacted ref（独立推导）与归档 ID 不同。
- 后续 launch：环境轮换后 `privateCLI` 重新 provisioning 出全新 state，绑定得到新 provisioned 凭证的 ID（与上一 launch 的 ID 不同）。

## 测试结果（本机 macOS，`cd apps`）

- `go build ./internal/team/`、`go vet ./internal/team/` 通过；改动文件 `gofmt` 干净（`clistate_test.go`/`native_handoff_test.go`/`sandbox_command_windows.go`/`protocol/model_resolve_test.go` 为基线遗留未格式化，未触碰）。
- `go test ./internal/team/ -run 'TestSelection' -count=1` → **ok**（含新增回归、journal 绑定/rotation、恢复保持、启动失败归类）。
- `go test ./internal/protocol/ ./internal/credrecog/ -count=1` → **ok**（未改动，确认无外溢）。
- 全量 `go test ./internal/team/ -count=1`：失败集合与未改动基线**逐条相同**（`TestIdleBoardVisitFailurePaths`、`TestCheckMissingErrorKeepsFailureLineWithDescriptionLocationAndCommit`、`TestTaskEnvMissingConfirmedHead`、`TestTaskEnvMissingUnconfirmedHeadKeepsScene`、`TestTaskEnvMissingReconcilesLostReceipt`——均为本机受管 TMPDIR/git 沙箱环境问题，改动前后 diff 为空，仅耗时不一）。

## 未验证 / 边界

- 生产 Linux（Ubuntu）未运行；`session.run` 的真实 exec 路径由单元级 journal 入口与既有启动失败 fixture 覆盖，Claude duplex/Codex App 分支的绑定调用点与普通 exec 共用同一 `bind()` 闭包逻辑。
- `SpoolSelection` 写盘失败时 selection 不存在，harvest/恢复均不产出 selection（与原 pending 缺失路径等价），该失败走既有 spool gap 通道。
