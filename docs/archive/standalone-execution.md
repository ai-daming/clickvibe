# ClickVibe 架构设计 · Intake、Server 与 daemon

> **历史归档**　独立版早期讨论稿，保留 GitSocial 试验和职责拆分的依据。执行器命名、Team 分工和消息分发已在[统一架构设计](../design/standalone.md)中更新。

**讨论稿**　[迁移方案与工作量](standalone-migration.md) · [交付与恢复原则](../design/execution-principles.md) · [现有 daemon 的 38 张表与 47 个任务字段](daemon-state-inventory.md)

人决定要做什么、怎样才算做好。**Intake 帮人写好 Issue，Server 对接已经成型的需求，daemon 主动领取并实现。**

```text
飞书、Web → Intake ──┐
                    ├──→ 项目里的 Issue ←→ Server ←── 领取、交回成果 ── daemon
手写、Codex 等 ──────┘
```

两条入口在 Issue 汇合。已经有一张写好的 Issue，就能跳过 Intake。换一个 daemon，也能从已保存的分支和 PR 接着做。

## 1. 三个角色各自负责什么

| 角色 | 它回答的问题 | 工作到哪里结束 |
|---|---|---|
| **Intake** | 用户想解决什么问题，怎样才能验收？ | 人确认后，通过 Server 创建或沿用一张符合项目契约的 Issue，返回链接。 |
| **Server** | 这个项目有哪些已经交办、现在可以领取的 Issue？ | 向发起领取的 daemon 提供一张 Issue 和必要的项目资料。接收成果，按权限和项目规则写回原项目。 |
| **daemon** | 拿到这张 Issue，怎样把它实现完毕？ | 自行组织开发、测试、独立评审和返工。按授权完成交付，或把需要人决定的具体问题留在项目里，释放本次占用。 |

建议先部署一个 Server 和一个 daemon。Intake 作为可选功能随 Server 提供，飞书沿用已有 Bridge，Web Console 调用同一套能力。daemon 独立运行，主动连接 Server。先不扩展多机分工。

### Intake 帮人把需求写成可验收的 Issue

不会使用 Codex 的人可以直接描述遇到的问题。Intake 自己查项目、读材料、查重，遇到真正影响范围或验收的选择再问人。技术细节能从仓库查到，就不用用户填写。

交接依据是 [Issue 契约](../issue-contract.md)。Intake 写清背景与证据、目标与非目标、可验证的验收标准、直接依赖，按改动影响补充技术约束和失败场景。用户确认的是业务结果。执行所需的附件必须有可访问的引用，不能只留在私聊或模型上下文中。

飞书和 Web 是入口。讨论记录、待确认草稿和原始材料归 Intake 或原渠道。**交接后即使关掉 Intake，开发也能继续。** 技术人员直接建的单沿用现有兼容规则，无须重新走一轮 AI 澄清或模板改写。

### Server 负责对接项目，让 daemon 有活可领

Server 统一读写项目的 Issue、PR、评审和交付记录。Web 查看进度、人在飞书回答问题、daemon 读取工作依据，最终看到同一个项目的事实。

**一张写好的 Issue 可以暂缓执行。** Server 沿用项目原有的自动接单、标签、依赖和授权规则。默认自动接单的项目不多加一个确认按钮。用户选择“只建单”时，入口把暂缓意图写入项目。外部创建的 Issue 也按同一套规则处理。

Server 收到领取请求时可以按需刷新。它只返回满足条件且无人占用的 Issue，领取时同步标记占用，避免一张单被领两次。没有可领的单就返回空，daemon 稍后再来。Issue 本身就是待办，列表和队列可以重建。无需另建一套有独立生命周期的 Task。

### daemon 负责把一张 Issue 做完

daemon 有空就向 Server 领一张 Issue。它拿到需求、仓库位置、目标分支、检查要求和已有成果的引用，先看代码，再决定从哪一步开始。Lead、Worker、Reviewer 是本次执行的分工。Server 不参与拆解开发步骤，也不指定每一轮调用哪个模型。

daemon 可以使用 Git、工作目录、模型会话和临时日志。**daemon 自身不需要 SQLite。** 它不用扫描各个平台，也不靠上一台机器的队列、会话或执行轮次判断接下来该做什么。

## 2. 一张 Issue 怎么走完

以运营同事在飞书里说“导出的订单太多了，我只想要筛选出来的那些”为例。

1. **把要求问清楚。** Intake 发现“筛选结果”可能指当前页，也可能包括其他页。人确认要导出所有符合筛选条件的订单，保留现有列。Intake 据此写入可以验证的例子，比如筛出 63 条、每页 20 条时，导出文件应有 63 条数据。
2. **从统一入口领取。** Server 按仓库规则发现这张 Issue。daemon 来领活时，Server 确认它可做且无人占用，返回这张 Issue。如果运营同事请开发者用 Codex 直接建好了同一张单，流程从这一步开始。
3. **实现并验证。** daemon 复用已有分支或创建工作分支，修改代码，验证跨页筛选和原有列，提交代码并通过 Server 创建或更新 PR。独立评审提出问题就继续修改。
4. **按项目规则交付。** daemon 准备并检查待合入的代码。Server 在执行合并请求时核对当前版本、检查结果、保护规则和授权。确认代码实际合入、验收要求已满足后，更新 PR 并关闭 Issue。若项目要求人工批准，先等有权的人批准。

如果中途有人提出“顺便改成 Excel 格式”，普通评论不会自动扩大范围。需要人决定时，daemon 把问题和对应的需求版本留在项目里，释放占用，继续领其他单。只有人确认变更并更新正式要求后，daemon 才按新要求执行。下一次领取无需找回原来的对话。

## 3. 状态只存到需要它的地方

| 需要记住的事情 | 由谁保管 |
|---|---|
| 需求、依赖、暂停、取消、部分交付及继续决定 | Issue 和与之关联的有效人工决定 |
| 代码、已保存的开发成果、实际合入结果 | 项目 Git |
| 审查了哪一版、有什么意见、哪些验证和批准仍有效 | PR、评审及其证据 |
| 草稿、账号、项目设置、受限材料、消息送达 | 各自的入口、Server 功能或原渠道，按现有权限保存 |
| 当前谁在做、排队顺序、工作目录、模型轮次 | Server 的当前占用记录与 daemon 的执行现场。失去现场后先核实，再重建 |

项目可以用 GitHub，也可以在本地由 Server 直接嵌入 GitSocial 来管理 Issue 和 PR，代码仍由 Git 管。GitSocial 的 SQLite 索引可从 Git 重建。Server 可为账号等自身功能使用 SQLite，无须把原 daemon 的 38 张表整套搬过去。以后接 GitLab，变化集中在 Server 的项目接入处。本轮不做 GitLab 适配。

## 4. 正常执行也能处理重启

**每次领取都从已有成果开始。** 不单独设计一套恢复原模型会话的流程。

| 新实例看到的情况 | 接下来做什么 |
|---|---|
| 有分支、没有 PR | 核对已有提交，继续开发或提审 |
| 有 PR 和未解决意见 | 接着修。已通过且仍有效的审查不用重做 |
| 已经合入，PR 或 Issue 还没更新 | 核实本轮实际合入结果，只补仍获准的收尾动作 |
| 人同意本轮只交一部分 | PR 记录已交内容，Issue 保持打开。等人明确继续，再开始下一轮 |
| 原执行者可能还活着，或写入发出后没收到应答 | Server 先核实占用和结果。不能因一次断线就重复交付 |

允许重新跑一次测试，或花十几分钟熟悉已有代码。正常任务优先复用有效结果，避免额外的模型调用、重复评审和逐步存档。

## 5. 怎样判断这套设计足够简单

- 关掉 Intake，手写或 Codex 创建的 Issue 仍可完整交付。
- 停掉 daemon，Server 仍能接收和展示 Issue。启动一个没有旧数据的 daemon，它能主动领活并接着完成。
- 用一个没有 GitHub、GitLab 账号的本地项目完成相同流程。daemon 无须针对托管平台改写开发逻辑。
- 从飞书、Web 或项目直接建单，走同一套领取和交付逻辑。重复提交同一次请求不会多建一张单。

以上描述目标行为。当前实现仍把大量职责放在 daemon 里，尚未完成拆分。下面的附录只供讨论实施细节时查阅。

<details>
<summary>附录 A · 从现有代码拆出三个职责</summary>

### 一套契约，多个入口

以 [docs/issue-contract.md](../issue-contract.md) 为产品契约。工作区中的[飞书内置副本](../../apps/feishu-bridge/internal/protocol/embedded/issue-contract.md)与它逐字一致。下表按 [dev 的 0b1c56ea](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/docs/design/daemon.md) 梳理实现。该版本还给 [Intake 内置了契约](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/intakeagent/protocol/intake.go#L10-L25)。副本随构建同步，各入口不分别定义“什么算完成”。

| 今天的实现 | 建议迁到哪里 | 保持不变的行为 |
|---|---|---|
| [多入口会话](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/docs/design/intake.md)、[材料库](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/intake/materials_library.go) | Intake 负责对话、可核实的草稿和材料。Server 负责按确认结果写入项目 | 飞书与 Web 共用建单能力，同一请求可核实地复用已有单。新的更正使过时草稿失效 |
| [准入判断](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/issue/issue.go#L31-L48)、[扫描](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/discovery/discovery.go#L234-L401)、[领取](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/store/scheduler.go#L308-L453) | Server 按项目做发现、依赖核对与领取互斥 | 不改变既有 GitHub 纳管范围。空缓存恢复时也能找到旧交办，不能把本次启动时间当成首次纳管时间 |
| [项目访问](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/codehost/types.go)、[人工操作](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/hitl/action.go)、[飞书 Bridge](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/docs/design/feishu-bridge.md) | Server 对接 Issue、PR、权限、渠道和项目设置。Bridge 保管话题绑定与投递结果 | 已授权的答复、审批、撤回可找回。私聊原文不会随开发任务公开 |
| [工作区](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/runner/worktree.go#L99-L119)、[执行](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/runner/execute.go#L23-L57)、[独立评审](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/runner/review_contract.go#L61-L135) | daemon 取代码、自主开发、验证、返工并给出可交付的提交。Server 提供项目位置和原有规则 | 复用已完成的工作。技术实现细节由执行者处理，正式验收范围由人决定 |
| [合并候选](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/mergequeue/git.go#L232-L257)、[发布前检查](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/runner/merge_queue.go#L66-L110) | daemon 准备并验证候选。Server 按相同候选、目标和授权执行最终写入 | 复用 Git 条件发布和核实逻辑。受保护分支、独立审查和人工批准仍然有效 |

现有可选的 `require_spec` 留在实施前，按项目配置生效。没有原讨论会话时，执行者从 Issue 读需求。若缺少关键决定，只提具体问题。新的答复通过原渠道或项目进入，改变验收时必须得到授权并更新正文。无须重走 Intake。

### Server 和 daemon 之间最少传什么

| 动作 | 交接内容 |
|---|---|
| 领取 | Server 返回空，或一张带稳定身份和当前版本的 Issue，附仓库、目标、项目规则及已有分支、PR、材料的引用。需要时才读取详情 |
| 保存成果 | daemon 提交本轮代码、测试或评审依据，指明依赖的需求版本、源提交和目标基线。Server 核对对象后写回，返回可查询的结果 |
| 释放 | 已经交付，或必须等人、等外部条件时，先留下结果或具体原因，再释放本次占用。中间的模型对话和轮次无需传回 |

这是逻辑分工，沿用能满足要求的现有接口。首版建议同机运行，按项目与 Issue 身份复用进程锁，领取和释放都核对本次执行身份。Server 重启时不能只因内存为空就再次发放。先核实旧执行者和已发出的写入，旧执行者失去占用后也不能凭旧请求覆盖新结果。无需注册中心、消息队列或多机调度系统。

### 逐步切换

先用一个 Local 项目验证两条入口和替换 daemon，再让旧 GitHub 项目只读对照新的领取结果。人工补充、部分交付、未知写入和唯一的本地提交移交前，都要保留原记录。切换时一个项目只允许一方发布。回退前按实际已生效的操作核对，不能按过期快照重做。具体数据去留见[状态清单](daemon-state-inventory.md)。

</details>

<details>
<summary>附录 B · Local 模式下的 GitSocial、Git 与数据归属</summary>

### 为什么选 GitSocial 作为候选

建议由 Server 直接使用 [工单接口](https://github.com/gitsocial-org/gitsocial/blob/8e485afcaae8bb28da8b0748fdafcc153b218279/library/extensions/pm/issue.go)、[评审接口](https://github.com/gitsocial-org/gitsocial/blob/8e485afcaae8bb28da8b0748fdafcc153b218279/library/extensions/review/pull_request.go)和[本地同步](https://github.com/gitsocial-org/gitsocial/blob/8e485afcaae8bb28da8b0748fdafcc153b218279/library/core/fetch/workspace.go)。不安装它的 UI，不另外启动数据库进程。先固定实测提交 `8e485afc` 用于下一步验证。

前期独立实验用无远端普通仓库验证了中文 Issue、关联 PR、审批、代码改动后的过期提示、合并和重建。将仓库复制到新目录并使用空缓存，不给工单编号，也能发现原工单与已合并 PR。分开执行 Git 合并、更新 PR 和关闭 Issue 也已验证。旧版 daemon 临时加入测试调用后，macOS arm64 构建增加约 2.27 MB，包含 SQLite 依赖变化，未含正式适配及数据。这只是选型对比，尚未测量拆分后的 Server。

### 项目仓库由谁保管

建议把 Local 的**项目仓库**当作本机交付目的地，它和用户编辑中的目录、daemon 的临时工作区分别管理。优先复用已有适合接收推送的本地仓库。对只有一个普通工作目录的用户，建议由初始化流程在项目数据区准备一个本机 Git 交付仓库，明确显示路径和目标分支。用户已有目录保留原文件与远端配置。使用本地路径，无需另外部署代码托管服务。

| 位置 | 保存什么 | 可否直接丢弃 |
|---|---|---|
| 项目仓库的业务分支及任务分支 | 目标代码、已保存到项目的开发成果 | 否 |
| 同一项目的 `gitmsg/pm`、`gitmsg/review` 及相关 `refs/gitmsg/*` | 工单、评审、历史和相关引用 | 否。备份覆盖完整引用和可达对象，不能只复制 main |
| 项目已授权的附件与配置 | 被验收引用的材料、项目别名、策略、必要权限及访问位置 | 另行随项目备份或使用可恢复的原来源，凭证仍用部署配置 |
| GitSocial 索引、任务工作区、合并临时仓库 | 查询加速、开发现场、试合并和检查 | 确认没有独有人工文件、未存回的有价值提交和活进程后可以重建 |

目标分支若正被用户工作区检出，直接移动分支指针会造成暂存区与新提交不一致。建议用本机可接收推送的仓库作为交付目标，GitSocial 若需要工作树就使用它关联的专用工作树。正常编辑目录由用户按 Git 工作方式获取已交付版本，Web 明示实际合入的位置。不能悄悄把一个副本当成用户正在看的分支。第一次导入前核对基础提交，之后只认一个交付目标，不双向自动同步两个主分支。

这个取舍有实际成本。使用独立本机目标可避免碰用户未提交内容，但原目录不会自动展示新文件。若目标是原目录立即更新，则需额外解决检出分支、用户并行编辑与脏工作区冲突。**当前只验证过普通无远端仓库，尚未验证 GitSocial 在裸仓及关联工作树上的全部读写。** 可先用自有的普通项目仓库、保持目标分支未检出验证同一路径，无需启动服务。

### 对象如何跨目录、跨轮次找回

当前代码广泛使用整数 Issue 编号、PR 编号、GitHub 地址和 `owner/repo#N`。例如[依赖解析](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/discovery/discovery.go#L79-L149)、[工作区入口](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/runner/execute.go#L38-L56)以及[部分交付历史](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/store/delivery_history.go#L71-L96)都涉及这个约定。只替换 HTTP 客户端会在这些地方失效。

- 建议业务身份使用稳定的项目别名、对象种类和托管端原生标识。GitHub 保留现有数字。Local 采用 GitSocial 原始创建引用的稳定部分，保留完整 Git 对象 ID 用于精确定位。短标识只用于显示和用户输入，解析出多项时拒绝猜测。
- 不把绝对目录、缓存行号、当前标题、短 SHA 或当前分支位置作为永久键。无远端时 GitSocial 可能使用路径作为仓库身份，恢复到新路径时按项目别名重新定位，并从仓库重建引用。跨仓依赖以项目名解析，无法定位时保持等待。GitHub 原有写法继续有效。
- 一张 Issue 可以有多次交付。先用 Issue 的交办或继续记录区分轮次，PR 显式关联本轮。分支在 PR 之前就要能找回，可采用项目稳定名下按 Issue 和本轮确定的分支。分支名只是线索，核对实际目标和提交后才能复用。
- Web、飞书、API、命令行、去重键、材料引用和审计都传同一身份。旧任务 URL 和数字参数保留原义，Local 链接打开自己的 Web Console。新界面不能把非数字编号强转为 0，不能生成假的 github.com 链接。

### 只有少量决定需要补充保存

尽可能用原生对象。Issue 的标题、正文、依赖和标签、PR 的源与目标、状态、关联、评论和评审不另抄。只为无法从对象本身得出的决定增加记录，优先使用现有授权入口和已支持的项目讨论或评审内容。

| 需要永久回答的问题 | 首选位置 | 最少需要辨认的内容 |
|---|---|---|
| 本次是否交办，什么时候停止或继续 | Issue 上的交办依据和有效的人工决定 | 本次交办身份、原有权限范围内的决定来源、作用范围、被替代的决定。只记有效变化 |
| 这轮做到哪儿算交付 | Issue 正文或获准的部分交付记录，与对应 PR 关联 | 本轮范围、剩余内容、获准暂缓的证据、后续继续的明确决定 |
| 哪一版通过了审查或人工批准 | PR 审查及授权记录 | 需求版本、源提交、目标分支及基线、结论、有效批准人或既有自动规则、对应证据 |
| 代码是否已经落地 | Git 目标历史与 PR 结果 | 实际合入提交、对应的 PR 和本轮。外部合入保留真实来源 |
| 合并发出后是否需要重试 | 在发布前保存能查证的候选身份，结案后以实际结果为准 | 目的仓库和分支、旧基线、完整候选提交、涵盖的 PR 与批准版本。已合入后只补缺失记录 |

使用现有标签表达准入和暂缓，不能把全部运行阶段轮流写成 Git 提交。普通评论只能表达意见，不能凭文本伪造授权。优先复用原生可核实的记录。若原生字段不足，建议在对应的 Issue 或 PR 上附带由程序维护的简短结构化说明，沿用已有审核、权限及消息来源规则。每次仅在业务决定变化或发生不可盲重试的动作时写入。不得保存逐步日志、队列序号、模型对话或 PID。读取者不能依赖模型理解自由文本来判定授权。

本地 Git 作者字段本身不足以证明某人具有合并权限。多人受保护项目需要沿用受控的写入入口和既有授权来源。若移机后只能验证代码和审查、无法确认原人工授权，保留审查并等待授权，不把缺记录解释为允许自动合并。授权记录在 GitSocial 编辑、复制、重新索引后能否可靠识别，是接入前必须验证的事项。

### 同时写入的风险

前期同一仓库同时创建 8 张工单的试验中，[GitSocial 的引用更新实现](https://github.com/gitsocial-org/gitsocial/blob/8e485afcaae8bb28da8b0748fdafcc153b218279/library/core/git/operations.go#L388-L418)对应的 8 次调用都返回成功，重建后仅发现 1 张。逐个写入读回了 8 张。该现象说明存在覆盖风险，不代表长期概率。

对本地项目，所有 Issue 和 PR 元数据写入经过同一个 Server 入口。按同一 Git 公共目录串行执行短暂的读、核对和写入，完成后回读，测试与模型工作保持并行。服务外的写入者若绕过互斥，还需验证[校验旧值的引用更新](https://git-scm.com/docs/git-update-ref)。不能把一次进程内串行试验视为多进程已安全。

缓存更新失败就从 Git 重建。项目写入结果不明时，先查对象和请求身份，不根据缓存猜测成功或失败。正式接入前还需验证不同仓库的索引隔离、授权记录在复制后的可读性，以及真实接收仓库的布局。

</details>

<details>
<summary>附录 C · 审查、合并与结果未知的写入</summary>

### 哪些工作可以复用

建议复用现有 Reviewer 和验收证据逻辑。GitSocial 的[评审版本判断](https://github.com/gitsocial-org/gitsocial/blob/8e485afcaae8bb28da8b0748fdafcc153b218279/library/extensions/review/versions.go#L277-L361)供展示和辅助判断。已有试验中，修改源分支后旧审批会过期，单独推进目标分支时旧审批仍有效。不能单凭这个布尔值发布代码。

| 这次发生了什么 | 复用什么 | 下一步 |
|---|---|---|
| 重启，需求、代码、目标与证据仍匹配 | 已有审查、有效授权、可核验证据 | 直接准备交付，不再叫一次 Reviewer |
| 源分支有新提交 | 之前的意见和历史 | 对新提交核对验证与评审，不沿用旧版批准 |
| 要求或已批准的交付范围变化 | 变更以前的成果 | 更新同一版正式要求，重新评估受影响工作和验收，重新绑定评审 |
| 目标分支前进 | 已完成开发和未失效的证据 | 当前项目的基线规则决定是否需要重审。至少重新准备并验证实际合并候选，不能拿旧候选发布 |
| 人拒绝合并、撤回批准、暂停或取消 | 最新有权决定 | 停止未发生的交付，核实已经发出的动作。不能以早先的批准自动重开 |
| 项目保护策略改变 | 原有审查历史 | 发布前按当前有效策略重核。旧证据不够就等所缺的批准或验证 |

按 [Git 队列配置](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/config/config.go#L986-L1012) 复用现有 `check_command`。项目本来有的单测、构建或集成检查由项目命令决定，不再维护第二份步骤。建议在隔离的最终候选上检查一次，把候选提交、命令或配置版本、结果和必要证据摘要关联到本次交付。相同输入可复用已经有效且时效允许的结果，证据缺失时重跑。手工验收和真实渠道验收仍按 Issue 的实际要求处理。

Local 没有托管 CI 就不创建托管 CI 等待、重跑和轮询，也不虚报检查通过。需要检查而未配置、命令失败、超时、中断、代码被测试修改都不能判通过。保留现有 `manual`、`auto-if-green` 及受保护路径和分支规则。GitHub 项目不能因为本地单测通过而跳过现有托管检查。

### 合并和收尾的分工

**建议由 ClickVibe 现有 Git 队列执行合并，GitSocial 负责 PR 记录。** 试验里 GitSocial 内置合并在目标分支已检出时会留下不符合预期的暂存差异，也可能自动关闭关联工单。部分交付需要显式保留 Issue。验证过分开操作的基本流程，尚未接入真实队列。

1. daemon 按目标分支准备候选。排队顺序可重算。复用[隔离准备候选](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/mergequeue/git.go#L232-L257)和[项目检查](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/mergequeue/git.go#L742-L760)。批量交付时记录每个 PR 对应的源提交与共同候选，单项批准不能代替整批检查。
2. 临近发布时，Server 把候选提交保存在项目可达的 Git 引用下，关联本轮 PR。这样即使发布应答丢失，下一次也知道要查哪个提交。准备中断且确认没有发布过的候选可以重建。
3. Server 在发布前最后一次读取本轮的 Issue、PR、批准、目标、源提交和实际检查结果。在写入口内确认最新决定，目标仍为预期旧值才允许[条件发布](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/mergequeue/git.go#L480-L545)。保护规则或批准变更先于发布时，不再发出写入。对已经发出的动作先查实际结果，不以撤销命令推测历史。
4. Server 通过[队列核实](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/mergequeue/git.go#L628-L721)查目标是否等于或包含确切候选。已合入就直接记录结果，不管数据库是否记录成功。确认尚未合入且原请求已结束时，按最新条件重新决定。目标被强制改写、历史不完整、候选不明确时保留待核对，不能仅凭源分支不存在或代码相似再次合并。
5. Local 项目已合入后，Server 用 GitSocial 更新相应 PR，记录实际合入依据。仅完整交付且仍符合本次关闭条件才关 Issue。按[已有部分交付语义](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/runner/merge_queue.go#L458-L493)，部分交付不建立自动关闭关系，保留未完成内容，等待明确继续。新一轮复用同一 Issue，历史 PR 保留。外部合入单独标明，不补造审查记录。

合入代码、登记 PR 和关闭 Issue 是三个可能分别成功的动作。断电后按事实补缺。特别要区分“还没关单”和“关单后人又重新打开”。后一种不能再自动关闭。

### 写入结果未知时先回读

现有 [pending_effect 类型](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/internal/reconcile/effect.go#L14-L43)提供了逐项核对的起点。原动作身份至少能区分项目、对象、本轮和作用版本。重启产生的新运行 ID 不能当作同一次业务动作的身份。优先使用已有业务记录作为回执，只有目标端不足以确认的写入才需要额外的未决记录。

| 动作 | 从哪里核实 | 结果未明时怎么办 |
|---|---|---|
| 推送分支 | 项目中的目标引用和完整提交 | 已包含本次提交则继续。出现其他人的新提交先看差异，不强推覆盖。 |
| 创建 Issue 或 PR | 建单请求已有标记，或本轮交付身份、源目标和关联工单 | 找到唯一匹配就使用。查不到但请求可能仍在途时不重复创建。 |
| 更新 PR 正文、Issue 正文或 PR 标题 | 原授权、预期旧值、目标值、当前版本 | 已是目标值则完成。当前是第三种内容时保留人工改动并报告冲突。 |
| 合并、核查合并 | 交付目标的历史、批准版本、实际候选和 PR 结果 | 已合入只收尾。只有明确未合入且规则仍满足才重新准备。 |
| 关闭 Issue | 交付范围、关闭请求、当前状态、是否随后重开 | 已关闭则结束。未知或较新的重开保留原决定，不盲重试。 |
| 接受人工答复、审批或取消 | 原消息 ID、授权身份、问题及作用版本、项目中的有效决定 | 同一请求返回原结果。旧页面、旧卡片、过时答复不能覆盖新决定。 |
| 审计发表、消息投递、CI 重跑 | 原发布渠道、目标标记或检查服务的运行身份 | 先读回。无法确认的外部动作保留在对应出口，其他任务继续。 |

以上记录不保存模型执行进度。比如一次本地测试被打断可以从头执行，外部通知已经发出却丢了应答则不能无条件再发。目标是不会因无依据的重放引起第二次业务后果，不承诺跨 Git、外部服务和聊天渠道的全局原子事务。

</details>

<details>
<summary>附录 D · 旧界面兼容与验收场景</summary>

### 十个状态照常可见，执行步骤无需逐项持久化

兼容[现有任务状态](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/store/store.go#L21-L32)的显示和操作。重建列表后允许显示不同的执行阶段，要求下一步符合已经发生的事实和用户决定。

| 现有状态 | 重建后依据 | 仍要保留的事实 |
|---|---|---|
| `waiting_deps` | 当前依赖确实未满足或尚未读到 | Issue 中的依赖关系和前置项的实际结果 |
| `queued` | 有可执行的下一步，正在等资源、检查或重试时间 | 实际要做的事来自项目。对外承诺过的等待期限、取消依据须可核对，队列位置可丢 |
| `running` | 当前有执行者正在开发 | 已经存回的代码和用户指示。旧 PID 不能证明仍在执行 |
| `needs_input` | 有影响下一步且尚未回答的问题 | 针对哪个版本问了什么、已得到什么答复。仅存“等人”不够 |
| `reviewing` | 本轮 PR 已具备审查条件，正在执行审查 | 已提交的审查意见、版本和未处理项。未提交的推理允许丢失 |
| `ready_to_merge` | 当前版审查满足规则，正在等允许合并 | 审查和实际授权分别保留，重读保护规则 |
| `merging` | 正在准备或发布候选 | 已经发出或可能已发出的候选与目标。不能据此直接重发 |
| `merged` | 已核实本轮落地 | Git 历史、对应 PR、外部合入来源、完整或部分交付决定 |
| `reconcile` | 已发出的动作无法确定结果，或证据冲突 | 要查的动作、对象、身份和已知证据。允许从这些事实重新生成说明 |
| `cancelled` | 有效的取消决定仍覆盖本轮 | 取消的对象、范围和后续有无明确重启，不能仅靠 Issue 开关判断 |

例如 [approve_merge](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/hitl/action.go#L151-L157) 当前会把任务写成 queued，附上恢复到 merging 的阶段和已批准提交。新方案只需掌握真实批准及对应版本。即使原队列消失，也能判定下一步是准备交付。反过来，仅保存 queued 无法分辨该去写代码还是合并。

若原卡片针对某次等待，沿用[当前的有条件取消](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/hitl/action.go#L213-L245)语义。丢失该次等待身份时，让客户端刷新，不将旧操作套用到新的工作上。

### 旧项目的一处待讨论差异

现行[依赖读取](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/discovery/discovery.go#L190-L230)接受本地任务已 merged 或远端 Issue 已关闭。[本地判断](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/store/discovery.go#L103-L112)只查任务状态，因此部分交付也可能放行下游，而[继续下一轮](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/store/delivery_history.go#L95-L129)又会让该任务重新进入队列。

建议 Local 对**整张 Issue 的依赖**在完整交付前保持等待。如果前置任务只交付了 CSV，下游可能要用尚未做完的 Excel。此方案不新增“依赖某一轮”的产品概念。GitHub 现有行为暂不改动，统一前需要确认这个业务取舍。

### 实施时怎样验收

下面是拟验证的场景，当前仍在讨论设计。除原有项目规则外，重点看三个边界能否真正分开。

| 场景 | 应当观察到什么 |
|---|---|
| 直接创建一张手写 Issue，关闭 Intake | Server 沿用项目规则提供领取，daemon 不依赖讨论记录 |
| 飞书讨论到一半、只建单、确认实施三种情况 | 第一个只有草稿，第二个有暂缓的 Issue，第三个按项目规则可被领取 |
| daemon 停止，Server 仍在运行 | 仍能查阅、交办和回复。新 daemon 无需原 SQLite、会话或运行目录 |
| 两张旧 Issue，一张只记下、一张已交办，重建空执行目录 | 只执行已交办的一张。不能以重启时间排除旧交办 |
| 交办后新增依赖、改变范围或改项目默认分支 | 重新核对相关要求，等待未满足依赖，已绑定目标不被静默改投 |
| 工作区有唯一未提交文件，旧 Worker 仍活着 | 先辨认持有者和文件，不清目录、不双写。旧回调不能替新轮次提交 |
| 已存回开发分支但尚无 PR，或创建成功后响应丢失 | 复用分支，最终只出现一张对应本轮的 PR |
| 审查通过后重启，分别改变源提交、验收、目标或保护规则 | 无变化不重复评审。有变化只重做失效项，旧授权不越界 |
| 无配置、检查失败、超时、结果缺失，或 GitHub CI 仍在跑 | 都不能冒充成功。Local 不依赖 GitHub，GitHub 仍执行既有检查 |
| 发布前断电、成功后丢应答、目标又前进、批次只写回一部分 PR | 按候选及目标历史核实，已合入的提交不重发。逐个补状态，避免重做整批 |
| 人工撤销、拒绝、关闭、重新打开或从外部直接合并 | 保留真实动作来源，旧模型结论不能复活已停止的交付 |
| 完整交付与部分交付分别在合入后断电 | 前者只补收尾，后者留单等继续，下一轮保留本轮历史 |
| 删除 GitSocial 缓存、迁移目录、两个项目含相同短标识 | 仍能区分仓库与对象，找回所有授权范围内的历史和附件，不能依赖原绝对路径 |
| 多入口并发建单、重复提交同一答复、旧 SSE 游标重连 | 每个独立请求都能找到，重放同一请求不再生效，Web 和飞书取最新快照 |
| 替换 daemon 后查旧档案、留言板、材料，已有账号被禁用 | 业务内容、可见范围与禁用决定不变，登录会话允许失效 |

比较正常任务和中断任务时，分别统计从交办到验收的总时长、等待、重复模型调用和重复测试。参考[日常效率原则](../design/execution-principles.md)，不为恢复少量进度增加每轮的固定成本。重复失败且没有新进展时沿用已有预算和暂停规则，避免无人值守时空转。

</details>
