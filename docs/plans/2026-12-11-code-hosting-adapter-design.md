# ClickVibe 代码托管平台接入设计

状态为设计提案。基线为 `dev` 的 `6e5ebd8d`。对应 [Issue #445](https://github.com/ai-daming/clickvibe/issues/445)。

## 决策

让 ClickVibe 按仓库选择代码托管平台适配器。以现有 GitHub 客户端为首个实现，统一 GitHub 的 API 和 CLI 访问规则，由业务阶段通过自己的窄接口调用。未来的 GitLab 适配器按同一业务契约提供真实能力。保留 Daemon 内的调用方式，沿用飞书 Bridge 到 Daemon 的业务接口。现有飞书本地 Intake 兼容入口在迁移前继续使用原路由。

Git 执行层继续处理本地仓库、`fetch`、`push` 和 Git 提交对象。托管平台适配器处理 Issue、PR/MR、评论、审查、CI 和托管平台的合并证据。任务授权、状态机、冻结候选、写入对账和最终交付判定仍由业务层拥有。 [Git 执行层设计](2026-12-11-git-operations-design.md)

目前 [PR #423](https://github.com/ai-daming/clickvibe/pull/423) 的事故记录证明了两个问题。GitHub 对 `gh pr edit` 返回 GraphQL 内部错误，系统在读取与正文更新时采用不同分类。正文更新随后暂停在 `update_pr_body`。当时的只读核对发现 PR 开放、HEAD 匹配、正文与待写正文不同。现有测试将该无 HTTP 状态的报文列为正文写入不可进入自动重试，因此设计需要明确改变的是**进入写入对账的条件**。先从这一条路径验证公共错误契约，再归并其他调用。 [只读错误处理 #368](https://github.com/ai-daming/clickvibe/issues/368) · [适配器现有测试](../../apps/daemon/internal/github/client_test.go) · [正文更新与对账](../../apps/daemon/internal/runner/delivery.go)

独立部署托管平台服务会新增 RPC 和远端写入授权的边界，当前设计采用进程内适配。各阶段仍可只拿自己的接口和证据；平台专属字段在 GitHub 或 GitLab 适配器内解释。

```mermaid
flowchart LR
    Discovery["Discovery · 准入与依赖"] --> Ports["按阶段定义的托管平台接口"]
    Intake["Intake · 查重、建单与附件"] --> Ports
    Runner["Runner · 交付、对账与合并证据"] --> Ports
    Review["Reviewer / CI · 固定候选与检查证据"] --> Ports
    HITL["HITL · 评论、审批交互与回读"] --> Ports
    Ports --> Registry["按仓库绑定解析适配器"]
    Registry --> GitHub["GitHub · 现有默认"]
    Registry --> GitLab["GitLab · 后续试点"]
    Runner --> Git["共享 Git 执行层"]
```

## 调用接口与仓库身份

由 Daemon 的组装入口把适配器注入到已有调用方。沿用 Discovery `Source` 和 Intake `IssueClient` 的职责，把 Intake 的 `github.CreatedIssue` 与 `github.IntakeIssue` 收敛为业务投影。Runner 保留交付回读、生命周期读取、合并与查证的边界；Reviewer 通过自己的接口取候选和独立检查证据。平台适配器可以实现多个接口，每个调用方只依赖其所需的方法和返回字段。 [Daemon 组装入口](../../apps/daemon/cmd/clickvibe-daemon/main.go) · [Discovery](../../apps/daemon/internal/discovery/discovery.go) · [Intake](../../apps/daemon/internal/intake/worker.go) · [Runner](../../apps/daemon/internal/runner/execute.go)

| 调用入口 | 进入该阶段才读取或执行的能力 | 保留的边界 |
| --- | --- | --- |
| Discovery 准入和依赖 | 按项目和游标发现 Issue，读标签及准入所需字段；需要时读已验证的阻塞依赖 | 常规 Issue 读取维持窄投影。依赖证据缺权限或不完整时保留未知状态。 |
| Intake | 查相似 Issue，读取单一已有 Issue，创建 Issue 及上传所需附件 | 保留查重范围和写入身份。附件按操作类型区分读取及写入；GitLab 附件能否满足现有生命周期需另验。 |
| Runner 交付和恢复 | 按项目及分支查唯一变更请求，创建变更请求、更新正文，读取其身份、状态和正文 | `FindPR` 找到候选后使用 `GetPRDelivery` 回读。交付回读不查 CI。生命周期读取可包含合并对象，正文和必需检查由各自阶段读取。 |
| Reviewer 与 CI | 冻结的源及目标、候选版本、文件/差异、审查结果、审批规则和流水线/检查；按需读取关联失败日志 | 平台批准、ClickVibe 独立审查判定与必需检查是不同证据。只接受与冻结候选及适用目标基线匹配的证据。 |
| HITL | 读取和发布评论、查证用户身份、确认对应项目与话题 | 授权者与恢复指令仍由 ClickVibe 判断。平台动作和评论仅作为输入及投递确认。 [HITL 评论入口](../../apps/daemon/internal/hitl/github.go) |
| 合并与收尾 | 执行授权的原生合并或读取外部合并结果；精确回读合并对象、已验证的父提交和目标 ref | 平台“已合并”可记录为状态。关闭 Issue、清理分支和交付完成仍以现有策略的 Git/平台证明为准。 [合并与收尾](../../apps/daemon/internal/runner/delivery.go) |

平台身份由供应商类型与已配置实例区分，项目身份采用该实例内可验证的稳定项目 ID。项目路径只是解析与显示用的别名。对象引用再绑定 `Issue` 或 `ChangeRequest` 类型和项目内编号。源项目、目标项目、源分支、目标分支、源 HEAD、冻结基线分别绑定。对象路径、显示名、跳转链接及凭据引用与身份分开保存。GitHub 的 `owner/repo` 仍可解析到现有默认实例。GitLab 的项目 ID 和 URL 编码的项目路径、MR IID 在各自语义下解析，支持多级 namespace。 [GitLab Issue 字段](https://docs.gitlab.com/api/issues/) · [GitLab MR 路径](https://docs.gitlab.com/api/merge_requests/)

托管实例配置独立于现有模型 `roles.*.provider`。仓库在首次准入时固定托管绑定，后续续跑、待核对操作和审查证据从该绑定解析。适配器根据可信实例配置选择 API 根地址和凭据；网页链接用于跳转和证据，不能改变写请求的实例。

能力由目标实例、仓库设置、版本及凭据权限共同确定。返回值区分已验证、未知、明确不支持。正面审查结论、成功流水线、Git 合并对象等仍由业务按操作所需的不同证据判定。GitLab 首次试点优先使用证据可证明的合并方式。未实现 fast-forward 或 squash 等模式的候选证明时，将该方式标为不支持自动结算。

### 跨平台契约样例

以下为合成输入，供适配器测试复用。`H1`、`H2`、`B0`、`B1`、`B2` 和 `M1` 均代表测试中的完整 Git OID。

| 输入 | 公共契约的预期结果 |
| --- | --- |
| GitHub 默认实例的 `acme/tools#42`、PR #23；GitLab 实例 L 的 `group/subgroup/tools`（项目 901）的 Issue `iid=42`、MR `iid=23` | 两组分别归属自己的实例和项目，`42` 与 `23` 都只在类型和项目内解释。两个深链接均使用相应适配器返回的权威链接。同一实例的另一项目或另一实例的项目 901 仍拥有独立任务、游标和待核对记录。 |
| GitHub PR 源 `task-42@H1`、目标 `dev@B2`；GitLab MR 的 `diff_refs={head_sha:H1,base_sha:B0,start_sha:B1}`，随后读取目标分支 tip 为 `B2` | 冻结证据分别保留 HEAD、diff 比较点和目标分支 tip。GitLab `base_sha` 是分歧点，`start_sha` 是该 diff 版本的起点；两个字段均不可代替当前目标 tip。刚创建时 `diff_refs` 缺失，结果为未知。 [GitLab MR 字段](https://docs.gitlab.com/api/merge_requests/#retrieve-a-merge-request) |
| GitLab MR 的 `source_project_id=902`、`target_project_id=901`，源分支名和 `H1` 都与项目 901 某个任务分支相同 | 源项目不匹配。复用候选、重写正文和删除源分支等原有同仓约束依然适用。 |
| GitHub 旧检查绑定 `H1`，当前 PR 已指向 `H2`；GitLab 分支流水线跑在 `H2`，合并结果流水线跑在临时提交 `M1` | 旧检查不能用于 `H2`。合并结果流水线保留类型和实际提交；只有规则允许且能证明 `M1` 对应所冻结的源 HEAD 与目标基线时，才能当作那一组合的集成证据。 [GitLab 合并结果流水线](https://docs.gitlab.com/ci/pipelines/merged_results_pipelines/) |
| GitLab MR 有 `approved_by`，但缺少适用规则证明；实例未提供项目要求的外部状态检查；另一 Issue 链接仅为 `relates_to` | 已观察到的人员动作可展示，审批规则和必需检查保持缺失或未知；普通关联不会生成阻塞依赖。 [GitLab 审批规则](https://docs.gitlab.com/api/merge_request_approvals/) · [外部检查](https://docs.gitlab.com/api/status_checks/) · [Issue 关系](https://docs.gitlab.com/api/issue_links/) |
| GitHub 或 GitLab 返回已合并，但合并对象仍缺失，或返回的合并/压缩提交无法与候选、目标分支和所选合并策略绑定 | 可记录平台已合并状态，交付仍缺少合并证明。只有证据足以满足该合并策略的业务规则，才清理分支或完成关闭。原生 Git 队列继续使用自己的 Git 发布证明。 |

## 客户端执行与写入恢复

- 适配器为每次调用提供适用的实例、凭据引用、代理环境、操作类型和证据投影，使用调用方给定的截止时间。GitHub 首轮保留当前 CLI 的单次上限（60 秒）以及现有只读退避（500 毫秒、1.5 秒），后续统一记录实际耗时和尝试次数。只读临时错误可在总预算内重试。认证、授权、证书或其他明确拒绝直接返回。限流保留服务端已知的重试提示，服从父期限。取消和超时保留语义与脱敏原因。
- 对写入分别返回已确认的回执、明确拒绝、结果未知。写入只发一次，由业务接管结果未知后的回读。HTTP 状态、GraphQL 错误、响应截断以及进程取消发生在哪个阶段，由适配器解释。只有特定操作对应的可识别证据才触发相应分支。发生连接错误时，能否证明请求尚未送达由实际执行证据决定。错误消息保留阶段、操作、提供方及有界脱敏原因，凭据和原始响应留在适配边界内。
- 先统一 `github.Client.Command`、`runReadOnly` 和 `apiGET` 的调用契约。迁移 `readCIEvidence` 时保留流式 stdout/stderr 上限与精确候选校验。迁移 `intakeAttachmentAPI` 时保留每仓库 `GH_CONFIG_DIR`、上传所需的响应帧校验和读写区分。收敛 HTTP/CLI 执行入口时保留各阶段访问边界、相应平台可信主机和凭据范围。 [GitHub CLI 客户端](../../apps/daemon/internal/github/client.go) · [CI 专项读取](../../apps/daemon/internal/github/ci_diagnostics.go) · [附件执行路径](../../apps/daemon/internal/github/intake_attachment.go)

### PR #423 的恢复设计

现有 `updatePRBody` 对已识别的暂态写入错误最多发起三个写请求。第一次写后才回读；后续写前必须检查正文和本地授权。设计保留这条已有路径的范围，将 #423 的无 HTTP 状态 GraphQL 内部报文明确纳入 **写入未知**，使第一次写后执行窄回读。请求 ID 作为诊断，不当作目标或操作已生效的证据。 [现有正文更新与恢复](../../apps/daemon/internal/runner/delivery.go)

1. 发出写请求前，在任务操作记录上绑定实例、项目、对象编号、源/目标项目及分支、精确 HEAD、适用的目标基线、要写入的正文摘要及可取得的正文前像摘要。保留任务修订和授权记录。正文比较沿用 CRLF 归一化与端点空白处理。带在途写入的旧记录缺少前像时仍可通过回读确认已送达。
2. 回读精确对象的身份、状态与正文。正文已达到意图且身份仍匹配，按既有规则确认并推进审查。同 HEAD 的候选也可能换了目标项目或分支，身份及基线应分别校验。正文与前像及预期均不一致时保留观察到的外部编辑并交业务处置。读不全或未读到时保留原操作。
3. 正文明确还处于前像、目标匹配、适用基线有效且任务仍有授权时，才允许考虑重写。**新报文的自动路径首期止于回读。** GitHub 通常不支持写方法的条件请求，当前 PR 正文更新没有已验证的服务端条件保护。需要重写时，沿用现有 `/resume --confirm`，在执行时重新校验绑定和业务条件。未来若某个端点经验证可原子校验正文版本，才为该操作启用至多一次有界自动重放。回读再写之间存在竞态窗口，读请求的 ETag 和本地修订号都无法消除该窗口。 [GitHub 条件请求约束](https://docs.github.com/en/rest/using-the-rest-api/best-practices-for-using-the-rest-api#use-conditional-requests)

### 可复现的 #423 验收场景

使用各阶段的测试替身。首次更新的失败输入为 `GraphQL: Something went wrong while executing your query`，附合成请求 ID。断言没有直接重放写请求，且读回只请求交付所需字段。下表计入首次写入，读取次数指逻辑上的正文读回；单次逻辑回读内部可有有界只读重试。表中「自动条件重放」只适用于未来明确支持原子条件写的端点，不作为 GitHub 首期默认行为。

| 回执与收到的远端证据 | 写请求 / 正文回读 | 预期状态 |
| --- | --- | --- |
| GraphQL 错误，回读证明预期正文已生效，项目、分支及候选匹配 | 1 / 1 | 清理已确认意图并推进审查。 |
| GraphQL 错误，回读为同一对象的原正文，GitHub 首期路径 | 1 / 1 | 保留待核对。核实后经 `/resume --confirm` 进入既有恢复，执行时复查远端与授权。 |
| 未来端点有可靠条件写，原正文、目标、基线和授权仍匹配；重放后回读成功 | 2 / 2 | 一次条件写，确认送达；第二次回执又不明确且读回失败时保留待核对。 |
| 回读因超时或权限失败，或正文数据不完整 | 1 / 1 | 保留待核对和双方脱敏原因，避免把读失败解释成未写入。 |
| 首次写入明确 401/403，被权限规则拒绝 | 1 / 0 | 报明确拒绝；不自动重试写入。 |
| HEAD、目标 ref 或适用基线漂移；同一编号属于不同项目；PR 已关闭 | 1 / 1 | 保留原证据，走现有漂移或关闭处理。只有可证明的同候选合并结果才可按既有规则结算。 |
| 回读看到其他人修改的正文，或者 Lead 的任务修订或授权已变 | 1 / 1 | 不自动覆盖；回到有权限的业务流程核对。 |
| 写之前取消，或写已发出但回读尚未开始便取消 | 0 / 0 或 1 / 0 | 取消后无新请求；已发出写入且结果仍未知时保留原记录。 |
| 支持条件更新的未来端点，服务端拒绝第二次写入的版本条件 | 2 / 1 | 第二次请求无变更。保留待核对，交业务处理冲突。 |

## 迁移顺序与回滚

| 阶段 | 交付物与进入条件 | 回滚 |
| --- | --- | --- |
| 1．GitHub 正文更新和错误映射 | 在现有 GitHub 客户端加入经分类的写入结果，复用 Runner 已有对账。按上文矩阵注入 #423 失败。保持 GitHub 配置、用户入口和数据库兼容。旧记录缺少正文前像时只做回读，按原人工恢复入口处理。 | 可在无新格式待核对写入时回退二进制。仍有待核对操作时先在支持其记录格式的版本回读；保留原状态和授权。 |
| 2．GitHub 现有入口收敛 | 依 Discovery 与 Intake、交付与审查、CI 和附件分批替换直连调用。以现有 GitHub 客户端继续服务原有仓库。将中性证据类型引入各调用方，收敛 CI、附件等独立执行路径时保留流式/限量读取与各路认证。 | 每批可独立回退到原 GitHub 实现。按平台绑定复核游标、未确认写入和审查/批准基线后再切回。 |
| 3．GitLab 兼容数据与试点 | 等确认真实目标 GitLab 实例、版本、权限与所需能力后，再按下文顺序启用。先对一个独立项目验证只读能力，再在隔离项目走完整建单、MR、审查、CI、合并及恢复链路。 | 停止该项目新准入，排空执行并核对仍在途的写入。原 GitLab 任务、游标和证据继续保留在原项目绑定下，其他 GitHub 仓库照常运行。旧版本若无法理解新增的 GitLab 状态，恢复兼容版本来读回，旧二进制只用于原有 GitHub 数据。 |

在真实 GitLab 试点需要持久化新身份时，再做附加迁移。先增加可空的托管平台绑定或旁表，读取时把缺失绑定解释为当前 GitHub 默认实例。保留已有 `repo`、`issue_key`、`pr_number`、`pr_url`、Feishu 路由和审查记录。新项目使用自动合成且不可碰撞的内部键，绑定由实例与供应商稳定项目 ID 决定。显示名或项目路径重命名只更新别名和链接。旧记录能无歧义地解析到默认 GitHub，新的显式绑定有校验冲突的唯一约束。

首次升级时盘点并分别验证普通任务、已有审查证据、待确认写入、游标/依赖四类记录。代表样本通过后按实例与项目批次验证引用完整性、总量和重复键。GitHub 存量任务在迁移前后仍指向同一仓库、Issue、候选与发布目标。老格式 `kind:identity` 对账记录按任务原绑定解释，已有待确认操作不能随配置修改改认另一个平台。存量任务要跨平台迁移时是显式映射流程，须核对 Issue/MR 身份和证据，期间保留原任务和原发布记录。 [任务持久化](../../apps/daemon/internal/store/tasks.go) · [游标和唯一键](../../apps/daemon/internal/store/schema.go) · [待核对操作格式](../../apps/internal/reconcile/effect.go)

有在途写入时，恢复或回滚依赖可读的持久化状态和实际远端读回。只有已排空或有兼容处理器时才切换执行所有者。不能用旧 SQLite 快照覆盖可能已经生效的远端操作。恢复时复核远端效果、事件游标和去重键，保证任务未被另一个实例重复领单。 [热升级与单所有者交接](../design/hot-upgrade.md)

## 实现验收计划

1. **适配器契约测试。** 使用脱敏的 GitHub/GitLab 回执样例覆盖同编号跨实例/项目、子组路径、来源与目标项目、精确 HEAD 和目标分支 tip、可用与未知的审查/检查证据。模拟只读网络故障、明确拒绝及外部写入已生效但回执丢失。断言访问阶段、调用次数和待核对状态。
2. **已有 GitHub 链路。** 用现有 GitHub 配置运行发现、Intake 建单、分支交付、PR 正文更新、独立审查、CI 证据与合并确认。复验旧任务键、Feishu 链接、外部已合并状态、默认合并策略和恢复命令；Discovery 和正文对账各只读取其阶段需要的字段。
3. **GitLab 只读试点。** 在明确配置的实例上验证项目 ID 解析、Issue 与 MR 的项目内编号、Issue 链接权限、MR diff 元数据延迟出现、审批规则可读性及流水线对候选 SHA 的绑定。能力未知时保留未知证据，并验证任务不会被误准入或误合并。
4. **GitLab 隔离写入试点。** 在授权测试项目内验证建单、创建与修改 MR、同 SHA 审批证据、目标分支合并和回读。模拟回执丢失与进程重启。以远端实际记录验证没有重复 Issue、MR 或合并，同时核对 GitHub 默认仓库的行为保持一致。

设计核对时，已在 `6e5ebd8d` 运行现有 GitHub GraphQL 读取/写入分类、正文写入对账、HEAD/base 恢复、窄读取和架构读取路径测试，均通过。这里的测试刻画基线和兼容约束。

## 首轮实现边界

本轮在 `18083d40` 基线上实现 #423 的自动回读。新识别的 GraphQL 写入结果可以在正文和候选一致时完成确认；正文仍有差异时保留待核对记录，继续使用既有人工恢复授权。原有 HTTP 499、5xx 和连接错误的对账行为不变。

GitHub 普通 CLI、CI 证据、附件及飞书本地 Intake 的 CLI 子进程接入共享执行入口。各入口继续承担自己的凭据规则、输出上限与读写语义。业务侧使用 `codehost` 的创建结果、Issue、评论、评审和写入恢复类型，Daemon 的普通业务入口和控制 API 复用同一个 GitHub 客户端。

GitLab 的配置路由、实例与项目身份持久化、供应商适配器以及真实试点仍按迁移阶段三交付。本轮保留现有配置、数据库和外部 API。
