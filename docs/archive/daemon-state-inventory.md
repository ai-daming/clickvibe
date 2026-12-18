# Daemon 状态清单与去留建议

> **历史归档**　旧版 Daemon 的状态盘点。表名、字段和处置建议针对文中标注的提交。独立版的状态归属见[统一架构设计](../design/standalone.md)。

2026-12-18 · 讨论稿 · [交付与恢复原则](../design/execution-principles.md) · [架构方案](standalone-execution.md)

依据 [dev 的 0b1c56ea](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/docs/design/daemon.md) 静态核查。本文的文件名、行号和统计均以该提交为准。未读取用户数据库。清单描述代码声明的结构，历史安装可能还留有旧表、旧字段或旧文件。

## 1. 先弄清一条任务今天是怎么活下来的

1. [入口装配](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/cmd/clickvibe-daemon/main.go#L240-L375)把同一份 Store 和 GitHub 客户端交给多条链路。[扫描器](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/discovery/discovery.go#L234-L401)从首次启用时间、增量游标和延期名单中产生任务，[任务领取](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/store/scheduler.go#L308-L453)用数据库事务决定仓库、容量、等待条件及哪个任务可运行。
2. [任务表](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/store/tasks.go#L98-L111)同时承载需求副本、执行阶段、人工决定和待核实的写操作。Lead 会话、Worker 状态、消息和回复分散在多个表中。[人机操作](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/hitl/action.go)还依赖当前版本，避免过时操作覆盖新决定。
3. [评审契约](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/runner/review_contract.go#L61-L135)关联真实需求和候选代码。[合并前检查](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/runner/merge_queue.go#L66-L110)把本地任务、GitHub PR、托管检查和审批重新核对。[Git 队列](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/mergequeue/git.go#L1-L8)本身已经可以生成候选、检查、条件发布和核实发布结果。
4. 运行中断后，[现行恢复](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/recovery/recovery.go#L22-L108)根据旧进程、执行轮次、待核实动作和队列决定接管、重排或暂停。[生命周期标签](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/service/issue_labels.go#L39-L94)由本地任务往外同步，可能滞后。七个标签无法还原全部决定。

**今天直接清空数据库并不安全。** 例如，昨天已准入的 Issue 可能被今日重新建立的扫描起点排除。已经明确取消的开发也可能因 Issue 仍开着被再次认领。人允许只交一部分时，合并后 Issue 本来就应继续打开。

## 2. 逐表处理

[主迁移](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/store/schema.go#L13-L20)当前版本为 42。合并 [Spec 迁移](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/store/spec.go#L48-L60) 和 [Issue 绑定迁移](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/store/issue_binding.go#L11-L44) 后，新库共 38 张应用表，另有一个 `run_history` 视图。重复的建表语句只计一次，不含 SQLite 内部表、测试夹具、飞书 Bridge 自己的库或旧版可能遗留的 `audit_pending`。

下文所说的“去掉”只针对**将来对 daemon 持久化数据的依赖**。需要先迁走独有内容、切换读取者并证明可以重建。一个逻辑所有者不要求专门起一个服务或建一个数据库。表的物理拆分可以晚于职责拆分。

### 2.1 可以完全重算的执行数据 · 4 张

| 表 | 今天保存什么 | 目标处理与前提 |
|---|---|---|
| `deferred_issues` | 暂不准入但需要复查的 Issue | 去掉永久名单。初始读全量相关对象，后续按变化复查加入、排除、关闭和重开。 |
| `shim_progress` | 已消费到的进程日志帧 | 接管活进程时可作短期游标。冷启动重新派工不依赖旧帧，不能用它判断回复或发布是否已生效。 |
| `wait_cause_groups` | 按外部故障归并的等待成员 | 从当前失败和等待者重组。已发通知由渠道识别，丢掉分组不等于重新通知。 |
| `api_events` | 有保留窗口的 SSE 事件 | 可保留作增量缓存。重建时换流标识，客户端重新拉快照。先把不可补发的消息交给渠道，不能只靠 SSE 保存用户动作。 |

有关实现见[扫描](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/store/discovery.go)、[进程进度](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/store/shim_progress.go)、[外部等待](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/store/external_wait.go)和[事件裁剪](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/store/events.go#L44-L57)。

### 2.2 同一张表中既有可丢数据也有不可丢内容 · 12 张

| 表 | 需要先移交的内容及其所有者 | 随后可以去掉或重建的部分 |
|---|---|---|
| `discovery_cursors` | 现有 GitHub 的首次纳管范围属于项目设置。启停以生效配置为准，不能让重装重置范围。 | 增量位置、公平调度时间。Local 以已交办对象和未收尾 PR 为准，无需拿当前时间当起点。 |
| `tasks` | 需求、目标分支、人工决定、评审、交付轮次和未确定结果分别归项目与对应动作的执行方，见第 3 节。 | 取消持久化阶段对调度的决定权。Web 所需行可按项目事实和活跃工作重建。 |
| `task_specs` | 已确认要求进 Issue。启用规格检查的项目仍需保留规则及未解决的问题。 | 分析中、领取代次、摘要等可以按需求版本重算。缺记录时不能把必需检查视为已通过。 |
| `issue_bindings` | Intake 会话归属、已捆绑的 Issue、建单请求去重归需求入口。项目要能认出已开始的交办。 | linking、admitted 这类局部进度不能成为唯一依据。没有 Intake 的 Issue 也能工作。 |
| `task_runs` | 如有历史查询、用量和运行树，交给运行历史。进程存活交给本机进程管理。 | 旧运行 ID、PID、模型轮次、会话和路径不再决定下一步。 |
| `task_actors` | 已登记 Worker 身份、历史归属交给人员档案和运行历史。未提交成果先保护。 | 活跃角色、分配文件、最近动作和会话映射仅供当前运行。 |
| `actor_turns` | 对外已承诺的历史、统计和 Worker 履历交给历史查询。 | 不按旧轮次复活执行。过往输入和上下文按原有可见范围保存或清理。 |
| `actor_mailbox` | 已接受的人工补充、干预和范围决定先写入对应项目或受限的需求记录。 | 内部分工、催办、可再生成的通知和中断消息用运行时队列。 |
| `lead_turn_inputs` | 外部输入的消息身份及是否已被业务接受，随原消息或接收方保管。 | 消息与特定 Lead 轮次的关系可以随执行现场丢弃。 |
| `lead_decisions` | 已承诺的对外动作或结果不明的动作交给对应写入方，保留原授权和核对依据。 | 内部下一步、分工与未生效的推理可重新判断。 |
| `merge_queue` | 已准备发布的目标、预期旧提交、候选提交和参与的 PR 属于交付记录。非 daemon 管理的独立提交也不能丢。 | 尚未发布的排序、临时目录和准备工作可重建。不得把未知发布退回为待发布。 |
| `web_sessions` | 登录与撤销归 Web 认证。 | 允许会话失效、要求重新登录。绝不能因清空执行缓存恢复已撤销会话或绕过认证。 |

关键调用包括[补充消息领用](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/store/issue_binding.go#L132-L171)、[轮次与消息](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/store/lead_decisions.go#L29-L139)、[历史关联](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/store/worker_sessions.go)、[队列恢复](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/store/merge_queue_recovery.go)和[认证](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/store/web_auth.go)。`run_history` 只合并查询旧 Run 与 Actor Turn，不另存一份数据。

### 2.3 必须由项目或授权范围内的对话保留 · 4 张

| 表 | 必须保留什么 | 建议归属 |
|---|---|---|
| `issue_supplements` | 需求确认后、领单前收到的补充及原消息身份。当前领单后会转入 steering 并删除原行。 | 先由入口可靠接收。批准改变验收的内容更新 Issue 正文。其他执行指示保存为可追溯的指令，私密原文不公开。 |
| `attentions` | 问的是什么、针对哪一版、谁以什么身份回答、同意或拒绝了什么、是否仍需等待。 | 范围和暂停决定归 Issue，审批归 PR。私聊与卡片身份归入口。可以重开界面，不能重复索要同一版已给出的授权。 |
| `lead_public_replies` | 已向用户接受的公开答复。SSE 窗口过去后仍可读。 | 按现有可见范围放到项目讨论或原对话。保留答复身份和投递结果，不外放内部决策。 |
| `verification_records` | 人工验收、外部环境验证、来源和与代码、需求的绑定，特别是不可重放的结果。 | PR 的证据摘要和稳定引用，原材料归原权限域。普通单测可重跑，缺必需证据时显示待验证。 |

关联实现见[人工决策](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/hitl/action.go)、[公开答复](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/store/lead_decisions.go#L82-L138)、[证据按请求去重](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/store/verification.go#L14-L55)。将执行意见写成评论不自动改变验收标准，遵守[现有 Issue 契约](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/docs/issue-contract.md#L13-L21)。

### 2.4 由接受请求或实际写入的组件保管 · 7 张

| 表 | 当前作用 | 建议归属和删减边界 |
|---|---|---|
| `idempotency_keys` | 记录方法、路径、请求摘要、结果及结果未明的占位 | 控制 API 和目标业务对象。可从对象唯一认出请求时复用其标记。无法判断的外部写保留最小回执，同键不同请求仍拒绝。 |
| `attention_comment_receipts` | 某轮人工问题已消费的评论 | 问题或入口保存来源评论身份，区分同文不同次回答。 |
| `github_task_comment_receipts` | 任务级评论反馈已接收 | GitHub 适配器或已记录反馈的来源 ID。Local 读自己的讨论记录，无需照搬 GitHub 表。 |
| `lead_github_edits` | 受授权的 Issue 正文、PR 标题修改，原值、目标值、绑定对象及未决结果 | 目标端的编辑操作。保留必要授权、版本、期望差异至确认，第三方改动不得覆盖。Local 复用本地写入的版本核对。 |
| `audit_events` | 待发表的里程碑、证据摘要 | 已有审查或交付记录就从该事实生成。确实承诺向外投递且目标无法重建时，交给出口保存待发记录。 |
| `audit_comments` | 已领取的里程碑身份 | GitHub 发布器结合目标可查标记去重。已领取不等于已送达。Local 不复制一套 GitHub 审计评论。 |
| `audit_attempts` | 按阶段记录发表、重试和结果未知 | 出口只保留未完成义务及核对需要的身份。普通等待间隔可重算，不能丢掉未确认的发送结果。 |

核查依据包括 [API 写入日志](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/api/idempotency.go)、[元数据修改](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/store/lead_github_metadata.go)、[审计重试](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/store/audit_retry.go)和[已定义的外部动作](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/internal/reconcile/effect.go#L14-L43)。本地事务与远端写入之间没有天然的原子性。不能用一条统一的“失败就重试”规则覆盖它们。

### 2.5 属于其他产品功能，保留在各自的数据域 · 11 张

| 表 | 所有者 | 守住什么 |
|---|---|---|
| `intake_sessions` | 需求入口 | 原始讨论、草稿、授权、查重、已选仓库与已建单关联。已交办的任务不依赖对话继续存在。 |
| `intake_materials` | 材料库 | 原件、派生件、版本、内容摘要、访问范围、磁盘定位与上传身份。正式交办前确保交付所需材料有稳定引用。 |
| `repo_overrides` | 项目设置 | Web/API 写入的配置差异和并发修改版本。和文件默认值合成唯一生效视图，不静默退回宽松默认值。 |
| `node_overrides` | 节点运维设置 | 节点容量与排空要求。重启不应取消操作员的排空命令。移到别的节点不照抄旧机器的运行现场。 |
| `web_users` | Web 身份管理 | 用户、认证资料、角色及禁用状态。执行器无须管理账号。 |
| `board_posts` | 留言板 | 用户或角色发布的帖子及可见范围。 |
| `board_quotes` | 留言板 | 帖子引用关系和顺序。 |
| `board_reads` | 留言板观察记录 | 谁进行了哪次查询，包括重复和空结果。它是既有历史功能，无法从帖子反推。 |
| `board_read_posts` | 留言板观察记录 | 当次实际返回的帖子和顺序。 |
| `worker_profiles` | Worker 档案 | 已登记的身份、名字与简介，独立于某次活跃 Worker。 |
| `worker_recommendations` | Worker 档案 | 推荐理由、处理结果和对应历史。保留关联所需的历史快照或稳定引用。 |

相关实现见[材料库](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/intake/materials_library.go)、[仓库配置](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/service/repos.go)、[节点设置](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/store/node.go)、[阅读历史](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/store/board_reads.go)及[档案查询](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/store/worker_profile.go#L12-L55)。尤其注意推荐和履历还会联查任务、Actor 及轮次。先改历史读取与保留方式，再回收执行表。

## 3. 重点拆开 tasks 的 47 列

下列 44 列来自当前 [taskFields](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/store/tasks.go#L98-L111)，另有 3 列在常规读写投影之外。保留事实不等同于保留同名字段。

| 字段 | 去留和权威依据 |
|---|---|
| `id`、`issue_key`、`repo`、`issue_number` | 项目稳定身份和 Issue 原生标识决定关联。现有任务链接保留别名，不能每次冷启动重编一个不同的 ID。 |
| `title`、`depends_on_json`、`base_branch`、`base_branch_error` | 从当下 Issue、原生依赖和解析结果刷新。历史解析错误不永久阻塞修订后的要求。 |
| `effective_base_branch`、`branch` | 已开工的目标和分支关联归本轮交付，首个分支或项目记录可辨认。配置改默认分支时不能偷偷改投。 |
| `pr_number`、`pr_url`、`pr_body` | PR 自己保存内容，读取时组装链接。未发表且含唯一人工内容的草稿先移交，自动生成的正文可重做。 |
| `state`、`resume_state`、`setup_complete`、`lead_session_id` | 阶段由事实和活跃进程推导。环境可重建，会话可复用。取消或等待人工等原因要先单独落到项目。 |
| `created_at`、`updated_at` | 交办和业务事件时间由项目给出，执行时间由运行历史记录。重建时间不能冒充原业务时间。 |
| `revision`、`execution_generation` | 旧数值可退役，防止旧写覆盖新决定的能力必须保留。业务写校验对象版本，运行回调仅接受当前执行实例。 |
| `steering_json`、`reply_text` | 提取真实的用户指令，和来源、范围、交付轮次一起保留。模型生成的下一步提示可以丢。 |
| `reviewed_sha`、`reviewed_base_sha`、`reviewed_issue_digest`、`review_report`、`reviewer_verification_json` | 有效审查、意见和对应的需求、候选、目标基线及证据归 PR。旧版本只供历史查看。 |
| `approved_sha` | 按保护规则保留谁批准了哪次交付及是否撤销。代码评审通过不自动提供人工合并授权。 |
| `review_rounds`、`base_drift_rounds`、`ci_repair_rounds`、`consecutive_design_trips` | 运行中计数可丢。能从 PR 推导的重复失败按事实统计，已经触发的人工暂停或额度耗尽不能随重启清零。 |
| `reconcile_reason`、`reconcile_action`、`pending_effect` | 展示文字重算。原操作目标、已给出的授权及仍不确定的结果随写入方保留到核实为止。 |
| `external_wait_json`、`wait_episode_json`、`wait_next_attempt_at` | 定时器和展示分组重建。服务端明确的限流截止、已发通知或不可重置的预算由相应连接或渠道管理。 |
| `ci_wait_json`、`ci_rerun_json` | GitHub 从检查服务重读，延迟采纳的审查回 PR，重跑请求先核实。Local 只认实际本地检查，没有托管检查记录。 |
| `external_merge_json` | 实际合入由 Git 与 PR 核对。保留外部合并来源和缺失或未知的证据，不能补造内部审批。 |
| `partial_delivery_json`、`delivery_history_json` | 本轮人工同意交哪些、暂缓哪些、还剩什么和后续继续指令归 Issue。每轮对应 PR、结果及历史保留。 |
| 投影外的 `session_id`、`plan_json`、`worktree_cleaned` | session_id 仍被[未开工判断](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/store/scheduler.go#L399-L408)读取，替换后再退。plan_json 在现行常规路径未发现依赖，作历史兼容列处理。清理标记由[维护逻辑](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/store/maintenance.go)按工作区归属和实际存在情况重建。 |

## 4. 数据库以外还有什么

| 位置或机制 | 处理方法 |
|---|---|
| [项目裸缓存、任务工作区和分支](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/runner/worktree.go#L33-L119) | 只有已保存在项目内的对象和引用才可从项目恢复。任务分支有本地独有提交时先保全，未提交改动不承诺恢复，发现现存脏目录先隔离，不能当垃圾直接删。Local 项目仓库不得放进会被维护逻辑清理的缓存。 |
| [合并准备缓存](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/mergequeue/prepare_cache.go)、[检查缓存](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/mergequeue/inspect_cache.go) | 允许丢弃和重算。准备发布的候选必须在项目中有可达的 Git 对象，不能只记临时目录里的哈希。 |
| [进程锁和监听](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/store/store.go#L80-L99)、[进程通信](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/sysproc/socket.go)、[Shim](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/shim/serve.go) | PID、锁、socket、并发槽属于活进程。允许重建，但数据库锁只锁住一个文件，不能保护两个数据目录指向同一仓库。进程身份不明时阻止旧进程和新进程同时发布。 |
| [Worker 请求记录](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/worker/journal.go)、[Shim 输出](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/shim/journal.go)、[Reviewer 续接文件](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/runner/reviewer_detached.go) | 进程内传输重试和热接管有用。对业务有后果的请求必须由接受方识别，不能把执行文件当唯一回执。 |
| [会话路由](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/runner/route.go)、[模型连接](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/runner/connections.go)、[模型冷却](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/runner/pi_cooldown.go) | 用户配置和凭证归部署环境，不能提交到 Git。继续会话仍需核对路由，丢失上下文可开新会话。冷却可短期共享，遵守外部已给的重试期限。 |
| [运行日志与输出](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/runlog/writer.go)、[工作历史清理](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/store/maintenance.go) | 保留现有面向用户的统计、排障和档案历史能力。提示词、原始私聊和模型跟踪不进入项目的公开评审。被验收引用的证据先交给材料所有者。 |
| [需求材料与原件](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/intake/materials_library.go)、[会话与快照](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/intakeagent/lead_workspace.go) | 材料库保管原件。若执行必须用到附件，项目要有稳定可访问的引用或获准随项目保存的副本。代码快照可重新取得。 |
| [飞书 Bridge](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/docs/design/feishu-bridge.md#L35-L48)、[SSE](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/api/events.go#L41-L96) | Bridge 已有独立话题绑定、收件去重、游标和发件箱。继续由它负责消息送达，项目负责决定是否已生效。不要在 daemon 中复制另一份渠道状态。 |
| [运行时调度](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/scheduler/dispatch.go)、[外部写入屏障](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/runner/effects.go#L21-L68)、[热升级](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/docs/design/hot-upgrade.md) | 内存排队、执行槽、唤醒信号、准备中的批次随进程消失。[领取时的临时排除和未交接进程计数](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/store/scheduler.go#L120-L144)也可重算。上轮收尾写入失败时先查实际业务动作，不能因内存中的临时阻止已消失就再次执行。保留排空和旧写入者退出的保护。可以热接管，不能以热接管成功作为冷恢复前提。 |

## 5. 清理顺序和不可删除条件

- **先去掉重复判断。** 业务状态直接依据项目事实，既有任务行只做可重建视图。先在新 Local 项目使用。GitHub 老项目仍按原路径运行，直到同样的事实可取回。
- **先迁唯一内容。** 对仍未发表的人工补充、未决审批与编辑、部分交付、结果未知的写、待发消息及独有提交逐项核对。缺事实时保留旧记录并停止该项迁移，不猜测用户决定。
- **再改联查。** 历史统计和档案仍依赖 `tasks`、`task_actors`、`actor_turns`，API 仍接受旧任务标识，独立 [git-deliver 入口](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/cmd/clickvibe-daemon/git_deliver.go#L61-L80)共享队列。没有替代读取路径前，不能按表名整表删除。
- **最后移除执行持久化依赖。** 让新实例在没有旧执行库、模型会话、GitSocial 缓存和临时目录的情况下恢复。保留项目、必要材料、部署配置和各业务功能自己的数据。若仍需打开旧库才能知道“现在是否允许做”，拆分未完成。

以上是职责盘点，未执行旧库迁移、删表、清缓存或修改正在运行的服务。
