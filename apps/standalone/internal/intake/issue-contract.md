# ClickVibe Issue Contract

本文是 ClickVibe 产品级 GitHub Issue 数据契约，供 Lead、Worker 和独立 Reviewer 使用。开发者可选用本地 `$gh-issue` 辅助维护 Issue。

Daemon 保留 Opt-out 准入，人工手写的普通 Issue 照常可入队。产品入口创建 Issue 或执行 `contractAffecting` 更新时适用本契约。

### Lead 从讨论到实施

- 飞书和 Web 通过[同一会话服务](./design/intake.md)接入仓库的 Lead。普通问答直接使用自然语言。原提出人确认建单后，Issue 默认按项目规则自动处理。
- Lead 根据已确认的范围、附件和可核实的事实提供第 1 节的最小业务草稿，按需查询候选，遇到可能重复的 Issue 时请用户选择。Daemon 核对授权、版本和查重依据后执行写入。
- 草稿在已知无架构影响时写 `Architecture impact: none`，缺少判断依据时写 `unknown`。Lead 按第 2 节补齐适用的技术约束和验证方法，供独立 Reviewer 核对。
- 启用 `require_spec` 的项目由 Lead 在首次实施前记录设计和证据。手写单从当前 Issue 开始。已开工任务继续使用原任务。
- Lead 与 Reviewer 使用同一代规格。正文是验收依据；用户改变验收时先展示具体差异，经原提出人授权并核对写入结果后才能按新口径交接。评论、展示稿或分项认可不自动改变正文。基线或契约变化时重核受影响的事实、实现及审查，不复制原始私聊和原音给所有 Worker。

---

## 1. 最小必填契约（所有 Issue）

建单、拆单和更新时，新增的业务概念、状态、操作流程、权限、默认行为和验收标准，必须能追溯到用户明确表达的需求、已确认的业务规则，或达成当前目标不可缺少的客观条件。Agent 的推测、设计稿、自己写的 Issue 和既有实现，都不能单独证明某项业务需求成立。

技术细节由 Agent 在约定范围内自主决定，优先复用或简化现有机制。未确认的扩展不写入目标或验收标准。评审时对照原始需求检查遗漏，再反查验收标准和实际行为是否超出范围。发现 Issue 本身扩大了范围，先指出差异并重新核对依据。

创建 Issue 或首次 `contractAffecting` 升级时，正文必须包含以下四项最小语义：

1. **背景与问题证据（Problem & Evidence）**
   - 说明为什么要做这件事，并给出可核对的事实锚点（相关代码/文档路径、报错日志、已有 PR/Issue 编号或实测现象）。
   - 严格区分**已确认事实**与**待验证推测**；缺失的事实标记为 `unknown`，不要编造。
2. **目标与非目标（Goal & Non-goals）**
   - 用清晰、可落地的句子说明本次要交付的结果。
   - 显式列出 **Non-goals**（明确本次不做什么），避免扩大范围。
3. **可验证验收标准（Acceptance Criteria）**
   - 使用 GitHub Markdown Checkbox（`- [ ]`）。
   - 每条 AC 必须**客观可验证**（可通过测试、命令输出、状态机行为或明确产物核对），避免“代码更优雅”“性能更好”等不可检验描述。
   - **失败路径必填**：凡涉及外部调用（GitHub/CLI/HTTP/通知渠道）或状态暂停/人工介入流程，必须至少包含 1 条 **Failure Path** AC，明确失败时的错误可诊断性与用户可见提示。
4. **直接依赖（Dependencies）**
   - 无前置阻塞依赖时显式写 `None`。
   - 有前置依赖时使用 Daemon 可解析的 `Depends-on: #N`（跨仓写 `Depends-on: owner/repo#N`）和/或 GitHub 原生 Sub-Issues 关系，直接对接 `clickvibe-daemon` 的 `waiting_deps` 依赖门控。

---

## 2. 技术与架构约束（分级必填）

为避免 Lead Agent 与 Worker 在自治执行时破坏系统不变量、重复造轮子或改坏对外契约，同时避免给小改动增加无谓负担，技术与架构部分采用**分级必填**：

- **何时可免填**：纯文案/文档修正、单一文件局部小 Bug 修复，且不涉及跨模块、Schema、协议或状态机变更时，显式声明 `Architecture impact: none` 即可。
  - **注意**：省略该声明表示 `unknown`，**不等价于 `none`**。
- **何时必填**：凡涉及以下任一项，必须在正文中填写**技术与架构约束**区块：
  - 跨模块/跨包改动（如同时触及 `store`、`runner`、`merge`、`api`）；
  - SQLite Schema / 迁移逻辑变更；
  - HTTP Control API / SSE / `cv-worker` CLI / 配置文件契约变更；
  - 任务或 Actor 状态机流转、并发锁、崩溃恢复（`reconcile`）或执行护栏变更；
  - 外部调用（GitHub/CLI/HTTP/通知渠道）、重试/超时策略、错误包装或人工介入通知文案变更。

### 区块内容要求（只写约束与锚点，不写死微观实现）

| 应包含（高杠杆约束） | 不应包含（留给 Lead 读最新代码决定） |
| :--- | :--- |
| **Design / Module Anchors**：关联的已拍板设计文档与章节（如 `docs/design/daemon.md` §6.3），以及必须复用的已有模块、表或字段 | 具体局部变量名、函数内部怎么拆、逐行代码修改步骤 |
| **Architecture Invariants**：绝不能破坏的工程红线（如“Worker 保持不可变 `base_sha`，不提供 `cv-worker sync`”“外部基线漂移不消耗 `max_review_rounds`”“外部副作用不明必须进 `reconcile`”） | 可通过 `rg` / 读代码直接查到的冗长现状复述 |
| **External I/O & Failure Contract**：外部调用所属生命周期阶段（调度准入 vs 执行热路径，禁止跨阶段耦合）、只读可短退避重试、写入单次执行红线（结果不明时由系统自动对账，确认未生效且通过门禁才补做；证据缺失或冲突时暂停）、可等待类外部失败按任务等待处理而非人工待办（见 [Daemon 设计 §5.1](./design/daemon.md#51-状态机)）、以及失败时的可观测性与 Failure UX（保留脱敏截断后的根因，仅展示当前阶段合法操作指令） | 具体重试循环写法或逐字日志模板 |
| **Contract & Compatibility Impact**：Schema 迁移兼容策略、API/CLI/配置字段增删及向后兼容要求 | 内部辅助结构体的字段排布 |
| **Verification**：必跑验证命令（如 `go test ./...`）及必须覆盖的关键边界测试场景（含失败路径断言） | 冗长的手工操作流水账 |

---

### 验收证据

`## Verification` 中的普通自由文本是写给独立 Reviewer 的指引。Reviewer 实际执行的检查与结果记录在审查判定的 `verification` 字段中，自由文本不产生机器证据门禁，也不触发 HTTPS 取证请求。只有下面的显式列表声明进入机器验证。

- `- CI: build` 要求当前候选 HEAD 上名为 `build` 的 GitHub 作业成功。
- `- Manual: latency | ./measure-latency` 明确允许实测证据。独立审查者或授权接手人提交 `manual_evidence`，每项包含 `name`、`candidate_sha`、`command`、`result`（通过为 `pass`）和 HTTPS `evidence_url`。命令须与声明完全匹配，`candidate_sha` 须等于当前冻结的候选 HEAD。

`- Manual:` 的 HTTPS `evidence_url` 须指向已保留的实际证据，可引用 PR 评论中的实测记录、CI 作业结果，或 Console 以 HTTPS 运行时现有的已认证 Web Console 运行日志地址（`GET /api/v1/tasks/{id}/runs/{run_id}/logs`，支持可选 `offset` 与 `limit` 分页查询）。

显式声明随 Issue 审查摘要和候选 HEAD 冻结。Daemon 在独立审查判定和实际合入前检查这些声明的证据。审查接手时在 Web Console 提交结构化记录，自动 Reviewer 则通过判定中的 `manual_evidence` 提交。

部分交付的一轮可以推迟其中几项（见第 5 节「部分交付」）：人同意本轮不要求某些已声明的证据后，Daemon 在本轮的审查判定和合并前核对里放过这几项，其余声明的证据照常必需。声明本身留在正文里不删，下一轮或人撤回同意后它们全部恢复必需。

涉及 Lead 对话和通知的 Issue 应定义公开答复的持久化、客户端重连读回、原任务与话题绑定以及投递去重。验收需覆盖事件淘汰、任务进入终态、投递回执丢失及重启，并分别记录实际发送、已接受答复和 Attention 数量。升级证据需注明版本、排空和单所有者交接，回滚证据需涵盖快照之后的远端效果与游标核对。

## 3. Daemon 调度与准入约定

以下是直接影响 `clickvibe-daemon` 领单与执行的契约元数据。修改它们属于 `contractAffecting`。详见 [Daemon 准入规则](./design/daemon.md#4-issue-发现与-opt-out-准入规则)。

- **默认入队（Opt-out）**：新创建的 Open Issue 默认进入托管仓库队列，按多 Repo 公平轮询 + FIFO + 依赖顺序消化。
- **排除标记**（满足任一即跳过自动领单）：
  - 标签包含 `clickvibe:ignore`、`draft`、`wontfix` 或 `question`；
  - 标题以 `[WIP]` 或 `[Draft]` 开头。
- 只有提出人明确要求暂缓执行时，才在创建 Issue 的同一请求中附加 `clickvibe:ignore`。从 GitHub 移除标签后，下一次扫描自动按原规则接手。正文注释和对话记录不决定是否开工。
- **准入标签**：若目标仓库配置了 `required_label`，则仅在打上该标签后进入队列。
- **依赖门控**：正文中的 `Depends-on: #N`（或跨仓 `owner/repo#N`）与原生 Sub-Issues 未关闭前，任务停留在 `waiting_deps`（不占并发槽位）。
- **目标分支**。可在 Issue 正文中添加一条独立的纯文本元数据行 `Base Branch: <branch>`，例如 `Base Branch: release/2.x`。分支名写成一个无空白的值，元数据行放在列表、引用、代码块和 HTML 注释之外。沿用仓库的 `base_branch` 时省略整行。显式留空、重复声明或格式错误会在执行时进入 Attention。
  若任务因声明格式或 Git 分支名无效而暂停，且尚未绑定目标、开始依赖目标分支的工作或留下待核对的远端操作，请修正 Issue 正文（使用有效的短分支名，或删除整行以使用仓库默认值），然后对该 Attention 发送 `/resume`。恢复时会重新读取 Issue 正文并校验声明，再获取并绑定目标。若声明有效但远端分支不存在，请先恢复同名远端分支，再发送 `/resume`。已经绑定的目标随任务保留。
  - Discovery 首次保存任务时记录该声明。请在 Issue 首次进入调度前确定目标；后续重扫和正文编辑不会改写已记录的声明。执行阶段校验目标分支的格式和远端存在性，并持久化绑定实际目标。详见 Daemon 设计 §3.3 和 §6.4。

---

## 4. 变更影响分类与兼容规则

| 影响分类 | ClickVibe 中的典型触发项 | 下游影响 |
| :--- | :--- | :--- |
| `framingAffecting` | 改变问题动机、推翻原问题证据或业务目标 | 需重新确认需求合理性；已有设计/实现/Review 均失效 |
| `contractAffecting` | 修改 Goal、Non-goals、AC 语义、直接依赖（`Depends-on`/Sub-Issues）、排除/准入标签、新增或移除或修改 `Base Branch` 声明 | 已有未合并实现与独立 Review 均需重新校验或返工 |
| `designAffecting` | 修改架构影响级别、Design Doc 锚点、工程不变量、Schema/API/CLI 契约 | 已有架构确认与未合并实现/Review 需重新对齐 |
| `acceptanceEvidence` | 勾选 AC Checkbox 并补充对应 PR/测试/日志证据（不改 AC 语义），包括部分交付后勾选已交付的验收项 | 不使既有 Review 失效 |
| `historyOnly` | 仅追加调查记录、进展、风险或决策背景评论 | 不改正文契约，不强制升级旧 Issue 格式 |
| `metadataOnly` | 修改不影响准入/依赖/契约的普通标签或 Assignee | 无下游失效 |

### 历史 Issue 兼容（`legacy-compatible`）
- 仅包含旧版最小语义（Goal、可验证 AC、直接依赖）的既有 Issue 视为 `legacy-compatible`：
  - `COMMENT`、勾选验收项、`metadataOnly` 操作不强制迁移格式；
  - 缺失的 `Non-goals` 或 `Architecture impact` 保持 `unknown`（不默认当成 `none`）；
  - 首次对该 Issue 执行 `contractAffecting` 变更时，在同一预览中升级至本契约结构。

---

## 5. 关闭（CLOSE）前置门禁

执行 `CLOSE` 前必须核对：
1. **交付完成关闭（completed）**：对应 PR 已合入目标 `base_branch`，且通过严格基线核对 `reviewed_sha` + `reviewed_base_sha` 与独立 Review。所有当前 AC 均有客观证据，遗留义务已完成交接。
2. **取消/不计划关闭（not planned）**：须明确记录取消原因，不可伪报为已完成交付。

### 部分交付（一轮只做一部分，Issue 保持打开）

一个 Issue 的工作可以分几轮交付。某一轮做不完全部验收工作时，允许只交付已完成的部分并让 Issue 保持打开，条件如下：

- **由人决定**。Lead 先把"本轮交付了什么、还剩什么、建议怎么跟踪"作为 `needs_input` 决定提给人；只有人在任务对话里明确同意部分交付后，Lead 才能记录这个决定。没有记录人的同意时，声称部分交付的 `done` 结论会被 Daemon 拒绝。另一种正当的跟踪方式不变：人另开后续 Issue。
- **记录绑定到人的那条回复**。Lead 在答复那条回复的 `answer` 结论上用 `delivery_decision: "partial"` 记录，可同时用 `deferred_evidence` 列出人同意本轮不要求的已声明证据名（必须是 `## Verification` 里 `- CI:` / `- Manual:` 声明的名字）。记录只认带人回复的那一轮。这次记录没处理成时——这条答复恰好被新到的 Worker 事件顶掉，或者记录被拒（例如推迟的证据名没有声明）——紧接着的那一轮可以对着同一条回复重记；重记再被顶掉或再被拒，机会继续顺延，直到记录成功、Lead 给出不带 `delivery_decision` 的结论，或连续三次被拒按既有规则暂停。
- **撤回必须是人明确说的话**。撤回同意（`delivery_decision: "complete"`）会让下一次合并重新关闭 Issue，所以只有人在那一轮的回复一字不差是「取消部分交付」时才被接受；人想改成整单交付时，Lead 应请人回复这句话。
- **本轮义务不变**。同意生效期间，每个 `done` 结论都要用 `partial_delivery.remaining` 写明仍未完成的验收事项；`pr_body`、`remaining` 和本 PR 的提交信息里都不得出现指向本 Issue 的关闭关键字（`Closes` / `Fixes` / `Resolves` 等，GitHub 也会因提交信息关闭 Issue）。Daemon 在发布前检查提交信息，发现就拒绝这次 `done`，由 Lead 改写尚未发布的提交；已经发布过的提交要请人决定，Daemon 不强推改写历史。本轮声明交付的部分照常经过独立 Review，声明的证据除被同意推迟的以外照常必需。
- **结果**。PR 描述由 Daemon 写成普通引用（`Refs #<issue>`）、"部分交付"说明和剩余事项，不带 `Closes`；Daemon 执行的合并不关闭 Issue；合并后 Issue 带 `clickvibe:partial` 标签。本轮任务到此结束，不产生待办，也不会自动开始下一轮。
- **开启下一轮**。下一轮不会自动开始；任务处于已合并的部分交付状态时，由人显式发起——在任务飞书话题发送 `/continue`、在 Web Console 点击「Start next round」按钮，或调用 Control API `POST /api/v1/tasks/{id}/actions/continue`。新一轮仍是同一 Issue 的普通交付轮次：使用新分支和新 PR，PR 描述恢复以 `Closes #<issue>` 开头、照常独立 Review 并在 Daemon 合入后关闭来源 Issue，正文声明的全部 `- CI:` / `- Manual:` 证据重新必需（与第 2 节「验收证据」一致）。新一轮的 Lead 会收到此前各轮的交付记录（已合入的 PR、推迟过的证据和剩余事项）；若本轮仍只能交付一部分，须按上述规则重新取得人的同意。
- **Issue 上的进度**。部分交付不改变 AC 语义：已交付的验收项按 `acceptanceEvidence` 勾选并补充证据（正文更新仍需人在回复中授权），未交付的保持未勾选，剩余事项由本 Issue 继续跟踪。Issue 一直保持打开，直到剩余验收全部完成并按上面第 1 条关闭，或由人关闭。

---

## 6. 标准 Issue 模板

```markdown
<!-- 可选。需要覆写仓库默认分支时，在注释之外单独一行填写 Base Branch: release/2.x -->

## Problem & Evidence
- <背景与需要解决的问题；附上可核对的事实锚点（代码路径、日志、设计文档或关联 Issue）>

## Goal
- <本次要达成的清晰交付目标>

## Non-goals
- <明确不在本次范围内的事项>

## Architecture & Technical Constraints
<!-- 若不涉及跨模块/Schema/协议/状态机/外部调用/核心不变量，直接写：Architecture impact: none -->
- **Architecture impact**: <影响及其约束锚点 | none | unknown>
- **Design / Module Anchors**: <关联设计文档章节、涉及包路径、必须复用的既有字段/组件>
- **Invariants**: <不可违背的工程红线与状态机不变量>
- **External I/O & Failure Contract**: <外部调用所属阶段边界、读写重试红线、失败时脱敏根因与合法恢复指令；不涉及外部调用则写 None>
- **Contract & Compatibility**: <Schema / API / CLI / 配置变更及迁移兼容要求；无则写 None>

## Acceptance Criteria
- [ ] <在已确认的场景下，执行什么操作后，应能观察到什么结果>

## Verification
- <写给独立 Reviewer 的验证指引，例如必跑 `cd apps/daemon && go test ./...`，以及需覆盖的关键边界场景>
<!-- 可选。需要机器证据门禁时用 `- CI: build` 或 `- Manual: <名称> | <命令>` 显式声明 -->

## Dependencies
- None
<!-- 或使用：Depends-on: #123 -->
```
