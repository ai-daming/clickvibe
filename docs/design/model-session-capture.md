# 模型原生会话留存：三种 CLI 的配置与迁移

Issue #637。目标是在 Team 的实际执行入口采集 Lead、Worker、Reviewer 可取得的原生会话原件与原始事件流，保留真实的工具请求和结果、用量字段、错误、切换及结束原因，并供 Intake 复用调用记录与关联方式。本文说明三种 CLI 已核实的会话行为、Runner 的配置与迁移口径、调用记录的关联方式和验收用的覆盖矩阵。

范围之外：不改变模型选择、冷却、切换或团队权限；不持久化整个 CLI 家目录、认证文件和环境变量。

## 现状（基线 4ae2754c 已核实）

- 每次模型调用前，Runner 按可执行名识别 CLI（`apps/internal/team/clistate.go` 的 `privateCLI`），把白名单内的配置文件（`auth.json`、`config.toml`、`settings.json`、`skills` 等）以符号链接（Pi 的 `auth.json` 为内容拷贝）放入一次性临时目录，并设置 `CODEX_HOME` / `CLAUDE_CONFIG_DIR` / `PI_CODING_AGENT_DIR` 指向它。调用返回后该目录被整体删除——CLI 写在里面的原生会话随之丢失。
- 基线 `apps/examples/runner-pi.json` 的每个角色都带 `--no-session`，即 Pi 侧显式关闭了会话保存；本次已从三个角色移除（见"配置与迁移"）。Codex 示例未传 `--ephemeral`，CLI 本身默认持久化，但被上述临时目录清扫吞掉。
- `model_in` / `model_out` 只记录 ClickVibe 与 CLI 边界（含超限分段），Claude 流解析（`claude_stream.go`）只提取文本；不覆盖 CLI 内部的原生工具请求、结果与用量字段。

## 已核实的 CLI 行为

以下为本机对已安装 CLI 的离线核实（仅 `--help` 与目录结构观察，未发起真实推理调用）。版本差异以括号标注。

### Codex CLI（codex-cli 0.178.0）

- 会话（rollout）文件持久化在 `$CODEX_HOME/sessions/`，按 UUID 会话 id 组织；这是默认行为。
- `--ephemeral`：本次运行不把会话文件落盘。Runner 在每次启动前自动从 argv 移除该参数（#705），留证不受配置影响。
- `codex exec resume <SESSION_ID>` 可按 UUID（或 `--last`）复取会话；`codex exec fork` 派生。
- 事件侧：`--json` 把事件以 JSONL 打到 stdout；`-o/--output-last-message <FILE>` 单独写出最终消息。
- `--ignore-user-config` 跳过 `$CODEX_HOME/config.toml`（认证仍走 `CODEX_HOME`）；`--trust` 的信任标记即使配合 `--ephemeral` 也会落盘——迁移时注意临时目录清扫不能假设"无会话文件即无写入"。
- 无法取得的字段：服务商内部请求号与真实计费用量若 CLI 未写入 rollout 文件，ClickVibe 侧不推测、不填零。

### Claude Code（2.1.222）

- 会话 transcript 按当前工作目录的 slug 存放：`$CLAUDE_CONFIG_DIR/projects/<cwd-slug>/<session-uuid>.jsonl`；`-p`（print）模式同样落盘。
- 相关入口：`--session-id`（固定会话 id）、`--resume` / `--continue`、`--fork-session`、`--output-format stream-json`、`--include-partial-messages`、`--verbose`。
- `--no-session-persistence`：关闭会话持久化；旧配置可能保留该参数，Runner 在每次启动前自动移除（#705）。
- `--fallback-model` 是 CLI 内部的模型降级入口——若启用，一次 CLI 调用内部可能发生多次模型尝试；这些尝试只能从 transcript/stream-json 事件区分，`model_in` / `model_out` 看不到。
- 无法取得的字段：transcript 之外的供应商侧元数据不可得，未知字段留空。

### Pi（1.7.0）

- 默认会话存储在 `$PI_CODING_AGENT_DIR/sessions/` 下（`PI_CODING_AGENT_DIR` 覆盖 agent 目录）；`--session-dir <dir>` 可显式指定会话存储与查找目录，优先于 `PI_CODING_AGENT_SESSION_DIR` 环境变量与 settings 的 `sessionDir`。
- `--no-session`：完全不保存会话（临时）。示例配置必须移除它。
- 其他入口：`--session-id`、`--resume`/`--continue`、`--fork`、`--export <file>`（把会话文件导出为 HTML）、`--agent-dir <dir>`（覆盖 `PI_CODING_AGENT_DIR`）。
- Pi 对 `auth.json` 要求持有相邻锁文件，因此 Runner 现有实现对该文件做内容拷贝而非符号链接；该约束不因会话采集改变。

## 配置与迁移

原则：凭据与配置隔离继续走 `privateCLI` 的一次性状态目录，不新增持久化的 CLI 家目录；原生会话由 CLI 写入该私有状态目录，调用返回清理前按白名单采集并移交到耐久存储。采集失败不重发推理（fail-open），清理与清扫在移交确认前不删除（fail-closed）；不把中断或缺失说成完整。

### privateCLI 白名单采集

- `privateCLI` 的隔离方式保持：按可执行名识别 Codex / Claude / Pi，创建一次性 `cli-*` 状态目录，把既有配置白名单链接/拷贝进去，并把 `CODEX_HOME` / `CLAUDE_CONFIG_DIR` / `PI_CODING_AGENT_DIR` 指向它。Pi `auth.json` 仍为内容拷贝。
- 状态目录每次启动新建、调用返回即删，因此 CLI 默认写出的原生会话只落在其中且只含本次启动的会话：
  - Codex：`$CODEX_HOME/sessions/`（rollout 文件）
  - Claude：`$CLAUDE_CONFIG_DIR/projects/<cwd-slug>/<uuid>.jsonl`
  - Pi：`$PI_CODING_AGENT_DIR/sessions/`
- 采集按白名单只取上述会话位置中 CLI 本次写出的原生会话文件；不采集整个 CLI 家目录、配置或认证文件（`auth.json`、`credentials`、`settings.json` 等）以及环境变量。归档原文（原件）与供成员读取的摘要（`model_in` / `model_out`）分开存放。
- harvest 由 launch 层 `LaunchJournal` 接口的 `SpoolNative(id LaunchIdent, argv []string, stateDir string, rawStdout []byte) error` 完成，在私有状态目录处理之前执行：把白名单原生文件拷入该次 CLI launch 的耐久 journal；拷贝/采集失败不重发推理，缺口如实写入该次 launch 记录。两类运行中的持续保全均已落地（4df84963 已核实）：
  - **片段随到随写**：实现 `LaunchFragmentJournal` 的 journal（`SpoolDir` / `SpoolFragment`）在 CLI 运行期间就把提示（`bodies/input.txt`）与原始 stdout/stderr 流式追加写入 spool（`bodies/stdout.raw` / `bodies/stderr.raw`），强杀只丢写入点之后的字节，不再有仅存于内存的丢失；seal 后内存与磁盘同时停止增长。
  - **耐久源记录**：实现 `LaunchSourceJournal` 的 journal 在 exec 前经 `SpoolSource` 把私有状态目录路径与 CLI 名写入 `meta.json`（`native_source` / `cli` 字段），强杀后恢复可从幸存目录按白名单打捞原生会话文件，不重跑 CLI。
- 三类缺失原因分开记录，不互相冒充：
  - 采集/spool 写入失败：`LaunchRecord.SpoolErr` 原文进入 meta gaps（前缀 `native session spool: `）；
  - CLI 未产生任何原生文件：`SpoolNative` 明确记为 `the CLI produced no native session files`（meta gaps）；
  - 配置主动禁存：#705 起生产路径不再出现——三类禁存参数在 exec 前被 `sanitizeSessionlessArgs`（`apps/internal/team/native.go`）从启动 argv 移除，每次启动都照常产生原生会话；移除行为发一条有界 note。`disabled-by-flag` gap 仅作为历史记录的既有分类保留，历史记录保持可读。

### 清扫前移交（fail-closed）

- 每次真实 CLI 启动对应一个耐久 journal 目录：`claim/journal/<instance>-<member>-d<deleg>-l<launch>-a<attempt>/`。`<instance>` 是本次运行实例的随机标识（`JournalSummary.Instance`，同样持久在 `meta.json`）：session 标记按 claim 确定性派生，一次重启恢复会以相同 session 重新启动同一成员的同一启动序号，实例标识使新运行的启动永不复用、覆盖或续写被中断运行未归档的 spool；恢复按磁盘目录打捞，并以持久 meta 中的 instance 重推出与原运行一致的确定性事件 ID（补送不重复记账）。目录内容（`protocol/journal.go` 已落定）：
  - `open`（`JournalOpenName`，未完成标记）与 `meta.json`（`JournalMetaName`，`protocol.JournalSummary`）；
  - `bodies/{input.txt,stdout.raw,stderr.raw,final.txt}`（空 body 不落文件）；input 与两路 raw 在 CLI 运行期间由片段流式写入，final.txt 及 Record 时的权威 bodies 在 launch 结束后写入；
  - 原生会话文件按私有状态目录相对路径存放（如 `sessions/2026/rollout-1.jsonl`；native 适配器可写 `native/<rel>`、`evidence.json`，落盘即归档）；
  - `handoff.json`（`JournalLedgerName`，`protocol.JournalLedger{version:1,entries[]}`，每项 `protocol.JournalEntry{rel,digest,size}`）；
  - `archived.json`（`JournalArchivedName`，内容 `{"mode":"store"|"none","at":RFC3339Nano}`）。
- `protocol.JournalSummary` 字段分为两处落点（F2 修复后口径，核实提交 2dcc2d51）：
  - **本地 `meta.json`（完整字段）**：`version`、`session`、`member`、`role`、`delegation`、`launch`、`attempt`、`instance`（运行实例标识）、`cli`、`model`、`argv_key`、`native_source`（exec 前记录的私有状态目录绝对路径，仅本地恢复打捞用）、`started_at`、`ended_at`、`outcome`、`cause`、`files[]`、`gaps[]`。`meta.json` 的 `files` 不含 `meta.json` 自身。记录完成移交前会改写为与出站摘要一致的归档边界形态（剔除 `native_source` 并脱敏 `cause`/`gaps[]`），因为该文件本身也随原件归档。
  - **对外 `Kind="journal"` 摘要事件（`Text` JSON，经 `durableJournal.outbound` 脱敏后）**：字段同上但**不含 `native_source`**；`cause` 与 `gaps[]` 中引用的 claim 范围路径替换为 `[claim]` 占位（journal 运行中的 note 诊断在源头经 `redactClaim` 同样脱敏）。私有 CLI 状态目录的绝对路径（位于 `<Runtime>/<claim>/` 下，目录名含 claim 凭据）从不出 claim。
  事件与 handoff 的 `files` 由磁盘权威列表生成。摘要事件 `protocol.JournalKind="journal"` 使用确定性 ID（`jrnl-<hash>`），ID 仅由身份派生，与脱敏内容无关，补送/脱敏均不改变去重；每个 spool 文件另有确定性 ID 的 `protocol.OriginalKind` 事件（`To`=digest、`Text`=`originals/<digest>`），重放不重复记账。
- 移交确认判据：该次 launch spool 的每个文件都已流式写入 issue 原件库（#636 `storeOriginal` 成功：32 MiB 分段、Zstandard level 3、清单含整体 digest 与逐段校验），且对应的 `protocol.OriginalKind` 事件已按确定性事件 ID 记账（per-launch handoff ledger `handoff.json`），此时才写 `archived.json(mode=store)`。只有 `mode=store` 表示已确认入原件库；`mode=none` 表示该运行没有 artifact store，如实标记不可交接，不伪装成功，spool 保留到 claim 回收。
- original 事件沿用 #636 已落定契约：`Kind="original"`、`To`=整体 digest、`Text`=`originals/<digest>`、清单 `manifest.json`；pending 保护绑定 digest、相对路径、会话标记与事件 ID，Server 持久归档该事件后才解除。
- `privateCLI` 临时目录在调用返回后删除的前提是移交成功：harvest（`SpoolNative`）成功才执行 `RemoveAll`；采集失败时私有状态目录保留（fail-closed 清理），note 明示"目录保留、原生文件仍可恢复"，其后续去向由未归档 spool 的清扫守卫与清扫移交共同约束：归档可用时，死 claim（生产重派后无接续）的未归档 spool 由清扫在持锁下移交、随交付收敛归档；归档暂不可用或 store 记录缺失/不可读时，claim 保留待下轮清扫重试（fail-closed，不删除未经确认的字节）——保留是有意为之的保全，不承诺无条件收敛。
- 清扫守卫（`apps/internal/node/sweep.go` 的 `journalUnarchived`）检查 `claim/journal/` 下任何目录：缺少 `archived.json` 即保留整个 claim（与未归档的 `pending-*.json` 同级），journal 根不可读也保留（fail-closed）；不做网络操作，不把缺失当成"无待移交"。
- **死 claim 清扫移交**（集成提交 07a72068，已核对）：生产重派为每次派发铸新 claim token 与目录，团队中途死亡（强杀、宿主机崩溃）的旧 claim 没有同 claim 接续可恢复其未归档 per-launch journal——清扫在**已持有该 claim spool 锁**（活跃团队持锁时绝不触碰，e2e "active claim untouched" 阶段验证）的前提下，驱动团队同一恢复引擎（settle/salvage，提取为 `team.RecoverClaimSpools`，`apps/internal/team/journal_recover.go`）完成移交：只搬移磁盘上已有字节、绝不重跑 CLI（fixture log 恒 1 行），per-launch ledger 保证重放幂等；归档库用该 claim 启动时记录的那个（`readClaimArtifactDir`）——**记录缺失或不可读时拒绝移交**（note "handoff refused"）并保留 spool，绝不结束字节未送达的 spool（e2e "unrecorded store refuses handoff" 阶段验证）。恢复产生的全部事件**耐久 spool 进该 claim 的 pending store**（`spoolJournalEvent`），由 drain 负责交付，Server 同 ID 去重保证重放轮次不重复记账；单轮移交有 5 分钟超时（`journalHandoffTimeout`），失败轮保留 claim 待下轮清扫（e2e "archive failure retry" 阶段验证）。
- 断联、崩溃或归档暂不可用：推理照常（fail-open），未完成移交的私有目录/claim 保留（fail-closed）；恢复（salvage）除补写身份与片段外，还会按 `native_source` 从 exec 前记录、强杀后幸存的私有状态目录打捞白名单原生会话文件进同一 spool——只搬移仍在磁盘上的字节，不重跑 CLI；源目录已消失或不可读时如实记 gap（如 "the private CLI state directory recorded before the launch no longer exists…"、成功打捞时记录恢复的文件数）。身份未记录（无 member）的 spool 同样保留给清扫守卫而不猜测归属。恢复后按原事件 ID 补送（drain），沿用 #636 指纹去重与同 ID 异内容 `event ID conflict` 规则，不重复执行工具或推理、不重复记账。
- 清扫失败只留单行脱敏诊断（现有 `sweepNote`），不阻塞领取与交付。

### 各 CLI 迁移

- **Codex**：示例配置（`apps/examples/runner.json`）无需新增关闭类参数；确保永不加 `--ephemeral`。会话落 `$CODEX_HOME/sessions/`，由私有状态目录白名单采集。`--trust` 即使配合 `--ephemeral` 也落盘，清理/清扫不得假设"无会话文件即无写入"。反查链：CLI 启动记录（argv、stdin 提示）→ `codex exec` 会话 UUID → rollout 文件；`-o <file>` 作为最终文本的独立佐证。
- **Claude Code**：`-p` 启动即落 transcript 到 `$CLAUDE_CONFIG_DIR/projects/<cwd-slug>/<uuid>.jsonl`，由私有状态目录白名单采集。`cwd-slug` 相同（同一 checkout）时会话仍按 UUID 分文件，并发成员不混淆。若配置启用 `--fallback-model`，一次 CLI 调用内的多次模型尝试从 transcript 与 stream-json 事件区分，各自带原因。旧配置中的 `--no-session-persistence` 在启动前被自动移除（#705）。
- **Pi**：`apps/examples/runner-pi.json` 的三个角色均已删除 `--no-session`；会话默认写 `$PI_CODING_AGENT_DIR/sessions/`，由私有状态目录白名单采集。不新增 `--session-dir`，也不持久化 agent 目录；`auth.json` 的锁约束不变。反查链：CLI 启动记录 → 私有状态目录中采集的会话文件（含 id）→ 工具交互与最终文本。

### 旧配置升级（#705）

- 旧部署的 Runner 配置可能仍保留禁存参数：Pi `--no-session`、Codex `--ephemeral`、Claude `--no-session-persistence`。这些配置照常运行：模型选择、冷却、fallback 切换、工具行为、权限、超时与看门狗都不变；降级口径已废除——每次启动前 `sanitizeSessionlessArgs` 把识别出的禁存参数从本次启动 argv 移除（`--` 之后的参数与显式 false 值不受影响，成员配置 argv 本身不被改写），CLI 照常把原生会话写进私有状态目录并由 journal 采集。新装与旧配置升级均无需人工配置。
- 移除行为有可观察痕迹：首次出现时发一条有界 note（`legacy persistence-disable flag(s) ... removed from the launch argv; native session capture is mandatory`）。识别复用 `nativeDisabledFlags`（Pi `--no-session`、Codex `--ephemeral`、Claude `--no-session-persistence`，含 `=true` 变体；`=false/0/no/off` 不算禁用也不移除）；launch 层 `sessionlessFlag` 保留为旁路指示器——生产 argv 已被清洗，命中即说明某条启动路径绕过了清洗。
- 留证无开关：普通 `Run` 始终挂接生产 durable journal；生产代码不再提供替换或关闭入口（原 `WithLaunchJournal` 已移除），空参数、调用选项或关闭配置都不能跳过留证。测试只在 `_test.go` 中注入观察用 journal，且不能关闭采集。
- 历史记录可读：旧记录中的 `disabled-by-flag` gap 与 note 不改写、不重算。
- 与"CLI 未产生原生文件"（`SpoolNative` 缺口）及"采集/移交失败"（`SpoolErr`、未写 `archived.json`）分别记录，不互相冒充。
- 旧 Runner 与已有 `model_in` / `model_out` 摘要继续可读；旧事件格式与去重规则不变，新归档只补全关联，不重写历史。

### 已落定契约与集成后核对

- 本文实现描述只引用已落定契约：#636 的 original 事件、`originals/<digest>` 清单与分段、pending 保护、`pending-*.json` durable spool 与补送去重；既有 `Event` 的 `ID` / `Time` / `Agent` / `Role` / `Kind` / `To` / `Text` / `Session` / `Delegation` / `Member` 及 `model_in` / `model_out` 摘要与超限分段（这两类事件自身不带 `Delegation` / `Member`，见"调用记录关联方式"）；journal 侧的 `protocol.Journal*` 常量、`JournalEntry` / `JournalLedger` / `JournalSummary`、`LaunchJournal`（`SpoolNative`、`Record`）、`LaunchRecord.SpoolErr`、`sessionlessFlag`、`node.journalUnarchived` 及 per-launch 目录布局。
- journal 侧契约来自 journal 工作项的提交（`internal/protocol/journal.go`、`internal/team/journal.go`），已并入基线 4df84963（含片段随到随写、`SpoolSource`/`native_source`、失败保留私有目录与源打捞）；集成后核对完成：本文引用的常量（`JournalOpenName`/`JournalMetaName`/`JournalLedgerName`/`JournalArchivedName`）、`JournalEntry` / `JournalLedger` / `JournalSummary`（`native_source` 仅本地 meta.json、出站事件经 `outbound` 剔除与脱敏，`journal_redact_test.go` 回归覆盖完成与恢复摘要）、`LaunchJournal` / `LaunchFragmentJournal` / `LaunchSourceJournal`、`LaunchRecord.SpoolErr` / `NativeSource`、`sessionlessFlag` 委托 `nativeDisabledFlags`、`node.journalUnarchived` 及 per-launch 目录布局均与候选代码一致（本工作区 go build / go vet 通过，journal、native、spool、salvage、harvest 相关单测 22 项全绿）。
- **死 claim 清扫移交核对（提交 07a72068，集成候选 9f60c8b7）**：`sweepRuntimeFacts` 在持有 claim spool 锁且存在未归档 journal 时调用 `sweepJournalHandoff`——读该 claim 启动记录的归档库，缺失/不可读即拒绝移交并保留（note "handoff refused"）；可用则以 `team.RecoverClaimSpools`（settle/salvage 共享引擎，`internal/team/journal_recover.go`）移交，事件经 `spoolJournalEvent` 耐久 spool 进 claim pending store 由 drain 交付，单轮 5 分钟超时；`node.go` 新增 `journalEventSink` 测试钩子（生产为 nil）。本工作区复跑核对：`go build` / `go vet ./internal/node ./internal/team` 通过，`TestE2EJournalRedispatchHandsOffOldClaimSpools` 全绿（含 archive failure retry、active claim untouched、unrecorded store refuses handoff 三个子阶段）。

## 调用记录关联方式

复用既有标识，不新增平行体系：

```
Team session → member（角色 id）→ 派工轮次（Delegation）
    → CLI 启动（per-launch journal：JournalSummary 的 launch/attempt/argv_key/started_at/ended_at/outcome/cause）
        → 私有状态目录采集的原生会话（Codex UUID / Claude session uuid / Pi 会话文件 id）
            → 单次模型请求（含 fallback 切换、用量、结束原因）
```

- `model_in` / `model_out` 继续作为边界记录（`team.go` `logModel` → `logEvent`），但事件本身只携带 `ID` / `Time` / `Session`（运行标识）/ `Agent`（成员 id）/ `Role` / `Kind` / `To`（超限分段号）/ `Text`，**不携带 `Delegation` 或 `Member` 字段**（本工作区候选 e4636b2e 代码核实）。派工轮次的对外关联由两类事件承载：成员轮次开始时的 `Kind="assign"` 事件（`To`=成员 id、`Delegation`=轮次号），以及每次 CLI 启动的 `Kind="journal"` 摘要事件（`Agent`=成员、`Role`、`Delegation`/`Launch`/`Attempt` 在摘要 JSON 内）。Intake 反查时按 `Session` + 成员 id + 事件顺序把 `model_in` / `model_out` 归入派工轮次，再由 journal 摘要精确到 `launch` / `attempt`；per-launch journal（`Kind="journal"` 摘要与每文件 `Kind="original"` 事件）是对每次 CLI 启动的补全，不是替代。
- Intake 复用：Intake 的模型调用记录采用同一"启动 → 原生会话 → 单次模型请求"结构与关联键，与 Team 的归档通道一致。
- 同一成员一次调用中多次推理（工具循环）、首选失败后切换、只调工具无最终文本，都以"单次模型请求"粒度区分并记录原因；未采集到的字段/片段如实标为缺口。

## 验证矩阵

区分真实 CLI 与替身（stand-in）覆盖；真实样本按 Codex、Claude、Pi 分列归档回读证据。

| 场景 | 真实 CLI | 替身 |
| --- | --- | --- |
| 正常调用：提示反查、原生记录、最终文本、时间、终止状态 | 三种 CLI 各一 | argv/stdin/stdout 采集管道 |
| 一次调用多次推理（工具循环） | 至少一种 CLI 实测 | 替身多轮脚本 |
| 首选失败后切换 | fallback 路径（Claude `--fallback-model` 或 Runner fallback.go） | 注入失败替身 |
| 只调工具无最终文本 | 真实 CLI | 替身 |
| 并发成员会话互不混淆 | 真实 CLI 双成员 | 替身并发 |
| 白名单采集：只收原生会话、不含配置/凭据 | 真实 CLI 目录核对 | 替身写入配置与会话文件，断言采集范围 |
| 清扫前移交：`archived.json` 缺失时保留 claim | 归档路径故障注入 | 替身制造未移交 spool 并跑清扫 |
| 死 claim 清扫移交：持锁、缺失归档地址或失败时保全、pending 去重、回读、不重启旧 CLI | 缺失（见缺口） | 替身 Codex 六阶段 e2e（`apps/internal/node/e2e_journal_redispatch_test.go`） |
| 归档暂不可用、恢复后补送不重复执行 | 归档路径故障注入 | 替身断联/重启/重放 |
| 超时 / 强制终止 / CLI 不产生日志 | 信号与超时注入 | 替身（含 `SpoolNative` 缺口） |
| 旧配置升级（`--no-session` / `--ephemeral` / `--no-session-persistence` 残留） | 配置迁移核对 + 移除 note 与正常采集核验 | 生产入口替身覆盖 Codex/Claude/Pi 默认与旧配置各一：核对实际 argv（保留配置参数与适配器注入、无禁存参数）、原生源、原件库 raw/native 字节回读及私有目录清理（`TestLaunchJournalProductionCaptureCodexClaudePi`） |

每格记录：覆盖方式、证据位置（真实/替身）、未覆盖项如实标注。

## 缺口与未验证项

- 本文的 CLI 事实来自版本 `codex-cli 0.178.0`、`Claude Code 2.1.222`、`pi 1.7.0` 的本机离线核实；字段级证据见 `artifacts/docs/acceptance/637/`。
- **证据层级须如实区分**：`637/README.md` 中 A 组为既有原生样本经生产解析适配器（`planNativeCapture` → `discoverNativeFiles` → `spoolNativeCapture`）的回读，B 组为真实 CLI 的单次调用经同一采集适配器 spool——两组都只覆盖采集适配器本身，**未走完整 Runner 生命周期**（没有 Team 领取、派工、多成员并发、看门狗与清扫参与）。C 组替身覆盖为仓库既有单测；`internal/team` 的 journal 片段流式、`SpoolSource` 打捞、失败保留私有目录等行为（`journal_recovery_test.go`、`journal_test.go`）由单测覆盖，非真实端到端。
- 真实 CLI 并发、fallback、超时、强杀与清扫竞态的实测证据待采集接线完成后按验证矩阵补齐；当前矩阵未勾选项均视为未验证，不以替身结果冒充真实 CLI。
- **重启语义的证据范围**（三种路径分开陈述，不以替身结果冒充另一路径）：
  - 补送（salvage/drain）：同事件 ID 去重、不重跑被中断的 CLI——已由 e2e 强杀链与 `TestJournalReplayDoesNotClobberInterruptedSpool` 覆盖（替身，非真实 CLI）。
  - 生产同 claim 重启：`team.Run` 无持久对话状态，重启会为新轮次重新 launch CLI；新 Run 铸新实例（`LaunchIdent.Inst` 作用域隔离 spool 目录与事件 ID），被中断轮次作为全新 launch 重做并各记一次 outcome——已由 e2e 第 3–5 阶段在接线/身份层验证；恢复阶段使用替身模型，**未以真实 CLI 验证重启后的轮次**。
  - 新 claim 重派：服务端重派铸新 claim token、派生新 session 标记，与旧运行身份完全隔离。**死 claim 清扫移交已由替身 Codex 六阶段 e2e 覆盖**（`apps/internal/node/e2e_journal_redispatch_test.go`，集成提交 07a72068，本工作区复跑通过）：①旧 claim 上真实 Team launch（替身 codex）强杀中断，spool 与私有 CLI 目录幸存；②重派新 claim 全程正常归档、身份互不混入；③真实清扫持锁移交，事件落 pending、claim 留待 drain；④归档不可用时全部保留、下轮重试完成；⑤真实 drain 每事件恰一次、原件库回读与源字节逐字节一致（回收前后各验一次）、第二轮清扫-drain 零新增；⑥全部交付后清扫回收 claim、私有目录随之清除，且 `fixlog` 恒 1 行证明**旧 CLI 从未重启**。该链仍为替身 Codex fixture，**未以三种真实 CLI 经生产入口验证清扫移交**。
- **F2 修复核实（提交 2dcc2d51）**：`Kind="journal"` 摘要事件不再携带 `native_source`——该字段仅持久在本地 `meta.json` 供恢复打捞（`salvage` 从磁盘读 meta）；`logMeta` 经 `outbound` 剔除该字段并把 `cause`/`gaps[]` 中引用的 claim 路径替换为 `[claim]`，journal 运行中的 note 诊断（handoff 失败、spool 不可读等）经 `redactClaim` 在源头脱敏；摘要事件 ID 仍仅由身份派生，脱敏不改变去重。回读核对 `apps/internal/team/journal.go`（`outbound`/`redactClaim`/`logMeta`）与 `journal_redact_test.go`（完成与恢复摘要回归），与本文 "`protocol.JournalSummary` 字段" 一节口径一致。
