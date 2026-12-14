# ClickVibe 多入口 Intake 重构方案

切换前的架构依据为生产 v1.5.0 对应提交 `58dc3829`。

## 1. 一条业务链路，多个入口

**将需求处理迁入仓库所属 Daemon。首版交付飞书和 Web Console 两个可用入口。** Daemon 托管会话、授权、仓库读取、查重和建单。飞书 Bridge 负责收发消息、下载平台附件、维护原话题及任务通知。Web Console 用同一套接口提供网页需求会话。以后接入钉钉、Slack 等平台时，沿用这两个入口验证过的契约。Issue 创建或沿用后进入现有执行链路。

当前 Bridge 自行运行 `git`、模型 CLI 和 GitHub 写入，Daemon 则已掌握仓库归属、基线、凭据和出站代理。生产上已经观察到 Bridge 直连 GitHub 超时而同机代理成功。迁入现有 Daemon 复用这些运行配置，也让恢复策略只维护一套。保留现有飞书和 Daemon 两个部署，Intake 在 Daemon 内部运行，后台工作与代码执行任务独立限并发。[现有 Bridge 分工](https://github.com/ai-daming/clickvibe/blob/58dc3829/docs/design/feishu-bridge.md#L9-L25) · [Daemon 现有代理接线](https://github.com/ai-daming/clickvibe/blob/58dc3829/apps/daemon/cmd/clickvibe-daemon/main.go#L203-L223)

### 需求 Agent 与执行 Lead

**首版复用现有 Intake Agent。** 飞书和 Web 共用它来澄清范围、阅读附件、在需要时核对只读仓库快照，并生成 Issue 草稿。Intake 和 Lead 可以配置相同的模型或 CLI，沿用各自的角色提示、工具权限和模型配置。Daemon 复用兼容的 CLI 运行、代理及日志能力，Intake 继续使用已有的 Pi 或 Codex 只读实现。建单授权和 GitHub 写入由 Daemon 执行和校验。[现有 Intake 的 Pi 和 Codex 选择](https://github.com/ai-daming/clickvibe/blob/58dc3829/apps/feishu-bridge/internal/app/app.go#L191-L206) · [现有只读工具权限](https://github.com/ai-daming/clickvibe/blob/58dc3829/docs/design/feishu-bridge.md#L216-L232)

Issue 创建或沿用后，现有执行流程以该 Issue 启动或继续对应的 Lead。交接材料来自 Issue 的已确认范围、验收标准和获准写入的附件。Intake 会话由 Daemon 保存，Lead 从任务契约和任务记录接手。Lead 的工作树、Worker 调度和执行会话从领单阶段开始使用。[Lead 领单后的角色与工具](https://github.com/ai-daming/clickvibe/blob/58dc3829/docs/design/daemon.md#L250-L264)

## 2. 用飞书和 Web Console 验证共用接口

| 接口能力 | 首版覆盖 |
| --- | --- |
| 开始会话、提交输入 | 选择项目，提交文字、附件和用户动作。飞书继续使用现有中文回复，Web 可以提交同一语义的按钮动作。Daemon 统一判断是否接受。 |
| 读取状态与接收结果 | 通过 HTTP 按会话授权读取澄清、确认、失败状态及 Issue 链接。飞书 Bridge 将对应消息写入已有投递队列。 |
| 记录渠道送达 | 飞书报告对应的范围、预检或查重提示是否送达，Daemon 据此校验后续确认。Web 的确认动作直接引用已展示的范围版本。 |

**Web Console 新增「提需求」入口。** 登录用户选择有权操作的项目，在会话中提交文字、截图或文件，回答澄清问题，并能重新打开同一会话查看状态。范围明确后显示「确认建单」。遇到已有 Issue 时显示「沿用／新建」，需要暂停或继续时展示当前可用动作。建单后显示 Issue 链接。页面刷新只读取同一会话，重复点击沿用同一次操作。网页负责展示和发送动作，飞书通过原话题和文本回复完成对应操作。

首条消息明确要求直接建单并给出具体范围时，沿用原 Intake 的直接授权规则，后续同样可以查重和恢复。

会话固定仓库和提出人。飞书消息按连接实例和原消息 ID 去重，Web 操作按提交时的幂等键去重，授权绑定会话与范围版本。飞书用已验证的平台身份，Web 用登录身份。两个入口共享业务决定、仓库配置和失败恢复，各自实现身份验证、消息呈现和送达。用这两条真实链路确定契约后，再按实际需求扩展到其他平台。

## 3. 确认一次，从失败处续跑

Daemon 接受确认时，同一事务保存**确认人、来源动作、当前范围与目标分支、下一步工作**。需要验证渠道送达时一并记录证据。后台使用这份授权运行。改变需求、目标分支，或出现需要用户选择的查重结果时，才向原提出人发出新决定。暂停或取消后按最新会话状态停止未开始的写入。这条续跑规则从 Daemon 的新 Intake 会话生效。

| 停在哪一步 | 如何恢复 |
| --- | --- |
| `git fetch`、模型或只读查重遇到瞬时故障 | 持久化失败阶段、次数和下次重试时间，有限重试，重启后继续。重试耗尽或凭据需要修复时暂停，恢复后继续使用原授权。 |
| 建单 POST 发送前被证明未发出（适配器正向类型的传输证据，或派发前被准入停止） | Daemon 在发送前已持久化本次建单的操作日志：幂等标记行、已批准的标题与正文、目标仓库与分支、发起这次派发的授权 ID 与版本，以及首次派发时间。保留日志，短退避后用同一标记自动重试一次；再失败则暂停，由提出人「继续处理」显式续跑。重试前重新校验授权、授权绑定与目标，目标或授权已变化即重新澄清，绝不按旧授权发送；提出人中途改变或补充范围会立即废弃待派发日志，重新确认后按新范围生成全新草稿和新标记。 |
| GitHub 建单回执丢失、结果不明或派发后中断 | Daemon 进入 `write_unknown`，不做任何自动重发。恢复时用记录中的仓库、标记和时间窗做一次有界只读核对：唯一确定匹配才绑定原话题；查不到、多条、核对失败或身份不完整都保留 `write_unknown`、保留脱敏根因并提示管理员处理。首次核对一经发出即持久标记，重启后不再重复读取，也不重发 POST。 |
| 管理员确认未创建（带 `revision` 的 reopen） | 有效建单日志保留原授权、目标与正文原样：轮换新的操作标记以隔离废弃核对，原子地把授权及其日志绑定带到新版本，原话题提示「继续处理」，提出人续跑时不再复述范围。目标、范围或授权已不匹配，以及缺少可信标记的旧记录，沿用重新收集范围的流程。未知结果的标记核对只依赖历史标记与派发时间，与授权派发校验相互独立。 |
| GitHub 附件上传或建单已经可能发出 | Daemon 记录写入阶段并进入 `write_unknown`。管理员核对远端结果后才可恢复。超时、重启和并发请求都不能直接触发第二次创建。 |
| Issue 已确认，飞书通知未送达或网页断开 | 飞书重放原话题的绑定或投递。Web 重新打开会话即可读到保存的 Issue 编号。 |

初版沿用现有写入前记录和人工对账能力，由 Daemon 复用其语义。为这次改造新增的重点是**持久化授权和只读故障后的续跑**，以及建单阶段的恢复：建单 POST 之前，同一事务持久化一次性随机标记行（`<!-- clickvibe-intake-create:<32 位小写十六进制> -->`）、精确正文（含已渲染附件和标记的长度预算）、目标身份、授权版本和首次派发时间，并标记派发进行中。只有适配器正向证明请求未发出的瞬时失败才允许同一标记重试一次；其余一律 `write_unknown`。自动核对只在未知建单恢复中运行，绑定唯一核实身份时沿用普通完成流程（飞书原话题经 Bridge 绑定，Web 触发刷新不变），不会重放附件工作。reopen 带来的版本推进让后续再次失败能绕开 Bridge 按状态与版本去重的投递键，把新的 `write_unknown` 提示送到原话题；同版本滞留的管理员请求被 CAS 拒绝。[现有写入前记录与超时处理](https://github.com/ai-daming/clickvibe/blob/58dc3829/apps/feishu-bridge/internal/intake/runner.go#L897-L959)

管理员核对后使用 Daemon Bearer 调用 `POST /api/v1/intakes/{id}/reconcile`，带上会话的 `revision`。确认已建单时提供 `issue_number`，Daemon 读取同仓库的 Issue 并关联结果。确认未建单时用 `reopen: true` 重新收集范围和授权。只有附件上传结果不明时，恢复操作会保留已确认的图片链接，把结果不明的文件标成需人工补传。

## 4. 一次性切换，旧 Intake 留档

1. **上线前验收两个入口。** 在试点环境验证新链路，并核对 Daemon 的 GitHub 账号、仓库权限和代理与拟启用的飞书路由匹配。
2. **停旧 Intake，启用新入口。** 切换时停止旧 Bridge 领取未建单工作，保留已发出 GitHub 写入的结果或待核对记录。随后启用 Daemon Intake 和转发版 Bridge，飞书与 Web Console 都从新会话开始。Bridge 沿用消息去重，只把切换后的新提需求事件建成 Intake。若上线受阻，可暂时关闭新需求入口，修复后恢复 Daemon 处理。
3. **旧 Intake 直接结束。** 旧会话、授权和草稿留在原处。旧话题上的补充或确认不再启动建单，仍需办理的需求由提出人在飞书开新话题，或从 Web Console 新建。本次已确认后超时的旧需求也按此规则处理。已有 Issue 的话题绑定仍由 Bridge 用于执行通知。旧写入结果不明时先用原记录核对 GitHub，确认结果后再处理同一需求。[现有 Bridge 停机处理](https://github.com/ai-daming/clickvibe/blob/58dc3829/apps/feishu-bridge/internal/app/app.go#L235-L248) · [现有写入状态记录](https://github.com/ai-daming/clickvibe/blob/58dc3829/apps/feishu-bridge/internal/store/intake.go#L481-L490)

在各仓库所属 Daemon 配置 `intake_agent` 的 `backend`（默认 `pi`，也可选 `codex` 或 `claude`）、`model` 和可选的 `provider`。Claude Code Intake 使用支持受限模式的 CLI，由环境变量或所选连接提供 API 凭据。可在同处调整 `timeout_seconds` 与 `fetch_min_interval_seconds`。仓库读取、模型 CLI 和 GitHub 调用沿用该 Daemon 的 `proxy`，图片自动上传使用显式配置的仓库 `gh_config_dir`。飞书继续用路由的 `allow_intake` 开启提需求。

**新飞书会话仍用原话题接收结果。** Bridge 复用已有的延后开话题和待投递机制。任务早于话题绑定被发现时，先等待 Daemon 的建单结果和原话题绑定，再投递执行消息。[现有延后建话题规则](https://github.com/ai-daming/clickvibe/blob/58dc3829/apps/feishu-bridge/internal/store/binding.go#L128-L169) · [现有延后任务续投](https://github.com/ai-daming/clickvibe/blob/58dc3829/apps/feishu-bridge/internal/bridge/stream.go#L784-L827)

## 5. 发布验收

- 分别使用真实飞书和 Web Console 页面完成提需求、补附件、澄清、确认以及查重或建单。飞书回原话题，Web 刷新后仍能打开原会话并看到同一结果。核对两边均使用同一套 Daemon 接口和写入流程。
- 复现确认后的 Git 超时，并在等待期间重启 Daemon。恢复后原授权继续，建单只执行一次。再核对取消、范围变更和 GitHub 写入结果未知这三种情况。
- 演练一次性切换，验证旧 Intake 消息不会触发建单，已绑定的任务仍能收到通知，新话题通过 Daemon 建单。用新会话模拟 GitHub 已接收但响应丢失，以及任务早于飞书绑定两个场景。

先验证对应包和受影响链路，再使用获准的试点仓库做真实飞书与 GitHub 验收。

## 6. 需求记录数据契约

**同一条需求在会话 JSON 记录内保留原话、身份和决定，贯穿建单前后。** 会话继续保存原 `record` JSON，新增字段向后兼容：缺失字段读取为未知，旧数据重复读写结果不变，旧输入 JSON digest 不变。

**来源与消息关系。** 每条消息持久化请求人、来源实例与话题（`Origin.Connector`、`Origin.Conversation`，飞书沿用 `feishu:<route.Bot>` 定位，不用展示名当身份）、入账顺序号 `sequence`（从 1 起，助手消息同计）、显式回复锚 `parent_message_id` 和显式更正锚 `replaces_message_id`。同渠道事件按输入 ID 与载荷 digest 去重，重投只入账一次；跨渠道同名同标题各自独立成会话。

**版本独立变化。** `revision` 沿用原 CAS；`scope_revision` 只在直建（初始为 1）和确认建单时前进，查重后的「沿用」「新建」授权不前进；`spec_revision` 标识有效规格输入版本，随每条新入账消息前进。三者互不牵引。新消息入账立即计为待分析并阻止旧结果（`Session.SpecInputCurrent(expected)` 只有在版本一致、无待分析输入且无未核对材料时为真）；带附件的输入按消息与片段记录材料版本引用（`materials`，不含材料字节），提供按版本核对材料（`verifyMaterials`）的本地接口，未核对材料阻止旧结果越过它提交。

**决定记录。** 追加式 `decisions` 区分授权、决定、建议、渠道回执与外部动作，每条记录提出人、依据消息、对象（如 `layout`、`name`）与对象版本，撤销通过撤销条目显式关联（`revoked_by`/`revokes`）。会话建立后，已有会话的消息可通过 `Add` 附带 `decisions[]`——分项 `{subject, version, source_id}` 或撤销 `{revokes}`——它们只记分项决定与撤销证据，不构成授权，也不前进 `scope_revision`。采用第一版布局加第二版名字是两条独立证据，不构成整版通过。只有原提出人可撤销自己的授权或决定；取消会撤销在途授权。未确认的新提议只是待恢复快照，不构成授权。

**追问与恢复。** 普通追问入账先把仍可用的提议或授权存入私有持久快照（保留原投递 ID、时间、回执锚或授权与重复选择），连续追问不覆盖原快照；分析完成时由讨论收尾路径校验目标分支、状态、原提出人授权与版本后决定恢复或丢弃快照，丢弃后按新范围重新出题。未处理消息期间活跃授权与提议清空，只进讨论阶段，暂停恢复与重启不绕过，不可派发；旧处理结果由既有 mutate CAS 排除。崩溃后新输入、确认与在途操作标记随同一事务落库，客户端刷新即可读到恢复。
