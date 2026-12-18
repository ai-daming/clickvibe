# ClickVibe 从现有 daemon 迁到 Server 与无状态执行器

> **历史归档**　旧版 Daemon 渐进拆分的备选方案。实际采用了独立实现，文中的工期和步骤只用于回顾当时的取舍。现行方案见[统一架构设计](../design/standalone.md)。

**工作量评估与迁移建议 · 讨论稿**　[目标架构](standalone-execution.md) · [状态逐表清单](daemon-state-inventory.md) · [交付原则](../design/execution-principles.md)

**建议沿用现有程序的服务端部分，从里面抽出小 daemon。** 当前程序已经在做 Server 的大部分工作。保留现有的 Web、飞书、账号、项目配置和项目读写，先用一张已有 Issue 验证单独的执行器确实能干完活。Intake 和 GitSocial 分别接入这条路径。

核心收益是少一套任务状态。人给出符合项目规则的 Issue，Server 让它可领取，daemon 根据 Issue、Git 和 PR 完成工作。执行进度可以展示，执行器丢了也可以从项目重新判断下一步。

## 1. 先看工作量

| 可以验收的结果 | 累计投入 | 到这里尚未覆盖 |
|---|---:|---|
| 验证可行性，决定是否继续用 GitSocial | 2–4 人日 | 仅验证关键风险 |
| Server 和无 SQLite 的 daemon 分开运行，一张 GitHub 手写单能产出 PR | 10–17 人日 | 尚未验证真实合并与断电收尾 |
| 一张普通 GitHub Issue 从领取跑到合并关单 | 14–24 人日 | 尚不包含 Local 和既有复杂项目的全部行为 |
| 一张本地 Issue 在没有 GitHub、GitLab、gh 的情况下跑完全程 | 19–33 人日 | 此时可以直接建单，尚未验收两种讨论入口 |
| 飞书、Web Intake、直接建单在新架构下都能完成同类交付 | 23–40 人日 | 适合普通项目试点，暂不能整体替换现网 |
| 既有复杂能力迁回、代表项目切换、演练回退并清理旧路径 | 41–71 人日 | 不含未知数量的特殊项目处理、GitLab 适配和生产发布 |

以上为**累加后的范围，不能把各行再相加**。按一名熟悉仓库的工程师、现有开发工具和模型可用、同机一对 Server 与 daemon、已有测试账号与仓库、保留现有功能估算。每人日约 8 小时有效工程投入，含设计细化、开发、相关自动化测试、失败修正和真实入口验收。按每周 5 个有效人日计算，Local 直建闭环约 4–7 周，完整替换准备约 8–14 周。这是工程估算，外部权限、异常模型等待和发布排期另计。

**最值得先验收的结果**是一个全新 daemon 领到外部创建的单，存回代码，退出。第二个空目录启动的 daemon 能复用同一张 PR 完成交付。做到这一步再投入多角色热接管和旧项目迁移，能更早发现职责拆错的问题。

## 2. 源码给出的三个判断

核对 [远端 dev 的 0b1c56ea](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon)。本地工作区落后 794 个提交并有未提交修改，因此用该提交核查实现，用工作区的新版架构稿定义目标。以下路径省略 `apps/daemon/internal/`，另有标注的除外。

1. **现有主程序就是拆分起点。** [启动流程](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/cmd/clickvibe-daemon/main.go#L121-L145)先打开 SQLite，[服务装配](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/cmd/clickvibe-daemon/main.go#L281-L373)把扫描、执行、人工反馈、Intake 和 Git 队列接在同一进程。[控制 API](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/api/api.go#L80-L154)已注册 52 条路由。改为 Server 保持原地址和返回格式，可避免同步重做 Web 和 Bridge。
2. **最费力的是把执行逻辑从事务中拿出来。** `runner` 82 个非测试 Go 文件中，49 个直接导入 store，29 个引用具体的 Store 或 Tx 指针，22 个文件共有 58 处 `.Store.Change(` 调用。三个数字存在交集。[执行循环](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/runner/execute.go#L137-L169)看任务表阶段，[角色控制器](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/runner/controller.go#L382-L468)重新装载角色、轮次和消息。两处还直接识别 SQLite 错误。不能把 58 次本地事务逐个改成网络请求。
3. **关掉 Intake 会影响一部分手写单。** [Intake 循环](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/intake/worker.go#L78-L92)同时驱动讨论和 [Spec 设计检查](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/intake/spec_flow.go#L39-L73)。[领取条件](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/store/scheduler.go#L346-L358)又会阻止未满足 Spec 的任务。要先将这个可选检查从讨论循环分出来，否则启用 `require_spec` 的项目可能一直等不到实施。

## 3. 哪些能去掉

**当前直接删掉整个业务包或整张表的建议数是零。** 有明显价值的是让新执行器从第一天就不带旧机制，同时允许旧项目在切换前继续使用它们。

| 处理时机 | 具体对象 | 仍需满足的条件 |
|---|---|---|
| 现在可以单独清理 | [ghTruncatedDiagnostic](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/intakeagent/command.go#L48-L63) 在该提交中只有定义与注释，未发现调用 | 只是一个小函数。保留现用的截断、脱敏和诊断逻辑。收益很小，无须专门开一阶段 |
| 新 daemon 从一开始就不带 | 数据库打开、迁移和备份、Web 服务、用户管理、GitHub 客户端、平台轮询、建单、永久任务队列 | 这些能力中仍有用的部分留在 Server。执行器仅连接 Server、执行 Git 和模型工作 |
| 领取改为主动后退役 | [进程内调度](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/service/runtime.go#L138-L183)直接调用 Engine、[旧调度包装入口](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/scheduler/dispatch.go#L17-L97)、通过恢复阶段接续下一步 | 没有旧项目依赖后移除。先把旧测试中覆盖的容量、唤醒、排空、重复领取和公平性迁到新入口 |
| 从项目可恢复后退役 | 永久 Task 阶段作为决策依据、按旧 Actor 轮次续跑的必要条件、只为重放步骤保存的进度 | 先迁走用户干预、部分交付、审批和结果未知的写入。保留有用户价值的运行历史和热升级能力 |
| 最后才清理旧库 | [plan_json](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/store/schema.go#L70-L98) 仅查到建表定义。旧 session_id 仍参与[未开工判断](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/store/scheduler.go#L399-L408)。discovery_cursors.enabled 仍被 [Spec](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/store/spec.go#L217-L230) 读取 | 新执行器连这些列都不需要。旧文件不能直接删，保留历史迁移兼容，清理前先验证新旧数据读回 |

取消持久化队列后，仍需保证一个 Issue 同时只有一个可交付的执行者。删除运行现场之前仍需核对活进程、独有提交和用户未保存的文件。允许重跑测试，不允许重复合并或覆盖更新后的需求。

## 4. 哪些迁、哪些复用、哪些必须拆开

### 4.1 留在 Server 的功能

“迁到 Server”指更换职责和启动入口。第一步可以保留原包路径和原有数据。

| 现有代码 | 去向 | 需要改动的部分 |
|---|---|---|
| `api`、`webui`、`webauth`、`board`、`maintenance` | Server 托管原 Web 和控制 API | 账号、静态资源和留言内容沿用。任务查询改为可重建视图。节点容量、排空、停机要区分 Server 和执行进程，不能把“停止执行”变成“关掉 Web” |
| `service/repos.go`、`config`、`store` 的业务记录 | Server 管项目、账号、策略和正式资料 | 保留配置、档案、材料、历史。执行器仅获取本次需要的项目设置和执行环境。避免给 daemon 一份含所有项目凭证的整库副本 |
| `github`、`codehost`、`discovery`、`service/issue_labels.go` | Server 对接项目，处理发现、准入和显示 | 原 GitHub 读取和写入保留。抽开首次纳管时间与增量游标，空缓存能找回旧交办。标签用于准入或展示，不重建第二套任务真相 |
| `hitl`、`audit`、项目侧的审批、CI 轮询及重跑 | Server 接收答复、核对授权、查询托管状态和确认写入 | 保留旧回复版本检查和结果未知时的回读。GitHub 操作只在 GitHub 项目启用。原渠道的收发和去重继续由渠道负责 |
| `intake`、`intakeagent`、`intakemedia`、内置协议 | 作为 Server 内可选的 Intake 功能 | 沿用对话、草稿、查重、附件和原提出人确认。写入经 Server。把实施前 Spec 和已交办后的答复从可选对话循环解开 |

Spec 的建议分工是 Server 识别项目规则和当前要求，daemon 可以先领到需要补设计的 Issue，完成必要设计与核对后才开始改代码。检查结论与需求版本一起保存。过渡期可由 Server 单独运行原 Spec 检查，切换后停掉旧入口，避免做两次。没有启用该选项的项目不加步骤。

### 4.2 可以优先原样复用的部分

| 能力 | 可以保留的代码 | 使用边界 |
|---|---|---|
| 进程与工具 | [sysproc](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/sysproc)、[shim](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/shim) 的进程通信、[browserqa](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/browserqa)、[cliauth](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/cliauth) 的工具环境处理 | 复用启动、退出、信号、通信和浏览器检查。接管旧任务的数据库逻辑另拆 |
| 判断规则 | [Issue 正文摘要](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/issue/review_digest.go)、[目标分支解析](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/issue/base_branch.go)、[准入规则](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/issue/issue.go#L31-L48)、[评审要求](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/review/requirements.go)、[证据校验](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/verification/evidence.go) | 复用已有函数和测试。Local 只补不同的对象标识和证据来源，不能把托管检查伪装成本地通过 |
| 现有入口 | Web 现有页面、飞书话题和卡片、授权流程、登录、原始协议及现有 GitHub 客户端 | 对既有 GitHub 用户优先保持行为和地址不变。Local 编号、链接、会话和事件恢复需补适配 |
| 模型与 Git 操作 | [模型进程协议](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/runner/driver.go)、[重试](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/runner/driver_retry.go)、[Git 候选准备、验证与回读](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/mergequeue/git.go) | 大部分算法可复用，所在包不能原封不动导入新 daemon。需抽出无 Store 依赖的实现 |

“原样复用”以函数行为和数据协议为单位。以上是静态评估，尚未编译新二进制，不能将整包承诺为零改动。

### 4.3 必须拆开的六处

| 当前位置 | Server 留下什么 | daemon 带走什么 | 如果直接搬整包会怎样 |
|---|---|---|---|
| [service/runtime](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/service/runtime.go#L138-L182)、[scheduler](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/scheduler/dispatch.go#L86-L118) | 从项目发现可领 Issue，原子确认占用与归属，处理排空和旧结果 | 空闲主动领活，控制本机并发，完成或明确等待后释放 | 旧循环与新领取并存，会把同一张单执行两次 |
| [runner/execute](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/runner/execute.go#L137-L169)、[controller](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/runner/controller.go#L382-L468)、[controller_sessions](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/runner/controller_sessions.go#L565-L657) | 有效的人工输入、可核实的结果、运行历史 | 本次角色、对话、分工、内部消息、模型调用 | 控制器仍要打开原表才能恢复 Actor、Turn、Mailbox。旧代码还在[中断处理](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/runner/controller.go#L259-L276)和[审计错误处理](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/runner/execute.go#L469-L492)中识别 SQLite |
| [worker](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/worker/control.go#L41-L70)、[runlog](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/runlog/writer.go#L36-L84)、[boardipc](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/boardipc/boardipc.go) | 历史查询、用户档案、留言、正式证据及访问控制 | 本机命令、进程通信、日志输出和工具调用 | Worker 请求和响应直接引用 store 类型，日志写入器直接持有数据库。仅改 main 仍会把 Store 编入 daemon |
| [worktree](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/runner/worktree.go#L99-L116)、[Intake 只读工作区](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/intakeagent/piagent.go#L149-L164) | 提供项目位置和允许访问的范围，保留每个项目的真实交付仓库 | 在临时目录运行 Git，保存改动到本轮开发分支 | 两处都存在 GitHub URL 或凭证假设。[Codex 工作区检查](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/runner/driver_codex.go#L179-L205)还依赖具体目录布局。应先保留布局，适配来源 |
| [delivery](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/runner/delivery.go)、[review](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/runner/review.go)、[CI 等待](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/runner/ci_wait.go) | 项目端的 PR、托管检查、权限、人工决定、审计发布和未决写入 | 生成改动、测试、审查、修正、给出要交付的提交及证据 | daemon 会继续直接轮询平台、写 PR、存阶段。卸掉 GitHub 适配器后，Local 即使完成了代码也交不出去 |
| [mergequeue/git](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/mergequeue/git.go#L232-L254)、[队列控制器](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/mergequeue/queue.go#L133-L148)、[发布前检查](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/runner/merge_queue.go#L66-L111) | 核对当前需求、候选、权限与检查，条件发布、结果回读和收尾 | 隔离准备候选并验证确切提交 | 当前 Git 操作和持有 Store 的队列在同一 Go 包。测试完成后必须把候选对象存回项目，Server 不能根据路径在另一处重造待发布提交 |

推荐按 **领取、交回可核实的成果、释放** 三件事设计双方交互，复用已有查询接口。原来一次 `Store.Change` 里往往既有内部步骤，又有人工决定或对外动作。内部步骤留在本次运行，业务决定由 Server 确认落到项目，无法确定的外部写先回读。不要把 SQLite 接口改名后照搬成远程数据库服务。

### 4.4 容易低估的兼容工作

- **包边界。** 现有 Go 模块根在 [apps/daemon](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/go.mod)。第一步把 Server 命令放在同一模块的 `cmd` 下，避免新建同级 `apps/server` 后无法直接导入原 `internal` 包。原服务启动代码拆成可复用装配函数。试点期保留旧命令，新增独立执行命令，最后再整理可执行文件名称。
- **间接依赖。** 当前 `runner → runlog → store`、`worker → runner → store` 都能把 SQLite 带回来。还有 [github/issues.go](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/github/issues.go#L82-L103) 引用 `store.ErrNotFound`。仅为诊断脱敏而引入 github 包的代码，也会间接带回 Store。复用现有诊断函数，抽到双方都能用的无平台依赖位置。验收时检查新 daemon 命令的完整 Go 依赖树，不能只搜索源码里的 SQL。
- **对象标识。** [Web 任务解析](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/web-console/src/api/tasks.ts#L181-L206)、[飞书类型](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/feishu-bridge/internal/daemonclient/types.go#L52-L72)、[工作区入口](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/runner/worktree.go#L496-L513)和[历史 PR 链接](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/store/delivery_history.go#L71-L93)都有数字或 GitHub 假设。旧字段保持兼容，Local 使用由 Server 提供的稳定项目身份、对象标识和可打开的链接。不能以 0、短哈希转整数或缓存行号代替。
- **运行中的人工指令。** [Intake 补充](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/intake/supplement.go#L153-L176)当前直接调用任务动作。拆开后按 Issue、交付轮次和版本接受指令，旧回复不能误套到新执行。Web 和 [Bridge](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/feishu-bridge/internal/daemonclient/client.go#L482-L573)仍需查任务、断线重读和去重。没有 Intake 会话也能接收交付中的问题。
- **命令与升级。** [status、resume](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/cmd/clickvibe-daemon/main.go#L91-L150)、[user](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/cmd/clickvibe-daemon/user.go#L96-L139)、[git-deliver](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/cmd/clickvibe-daemon/git_deliver.go#L55-L79)都曾直接打开数据库。管理动作交给 Server 或保留兼容入口。保留 [cv-worker 和 cv-board](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/cmd/clickvibe-daemon/main.go#L45-L89) 用法，分别核对[进程接管](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/cmd/clickvibe-daemon/handoff.go#L312-L345)、[构建](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/deploy/build-linux.sh)及[服务启动](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/deploy/clickvibe-daemon.service)。无状态冷启动不能取代活进程的排空与安全交接。

## 5. 按能验收的结果逐步改

先让旧程序以 Server 方式独立运行，复用已经能工作的 GitHub 接入验证拆分。接下来把项目来源换成本地 GitSocial，检验执行器能否保持不变。这样出问题时能分清是进程拆分、GitSocial 读写，还是入口兼容造成的。

| 步骤 | 工作内容 | 本步人日 | 累计人日 | 验收结果 |
|---|---|---:|---:|---|
| 0 · 先确认两处技术风险 | 在隔离副本核验 GitSocial 真实仓库布局、两入口同时写入、空缓存重读。标出执行端会带进 Store 的依赖链，录下现有同类任务的行为与耗时 | 2–4 | 2–4 | 换目录能找回单据，写入不丢。同一条代表任务能明确追到代码、PR、审批和结果。失败就先收窄问题并重估对应项 |
| 1 · 从旧程序划出 Server | 在原 Go 模块增加 Server 启动入口。沿用控制 API、Web、账号、配置、Intake 和现有 GitHub 读取。旧执行链保持原样。独立启停讨论和 Spec 的运行入口 | 3–5 | 5–9 | 隔离部署中停掉执行器，Web 可建单、手写单可发现，暂缓单不执行。关掉 Intake 后，手写单不丢，需设计的单既不被跳过也不依赖讨论循环 |
| 2 · 独立 daemon 领一张单 | 先用 GitHub 测试项目和一个已配置的模型后端。抽出模型驱动、日志输出、临时工作区与基础 Git 操作。只走一个开发者和一次独立评审。Server 响应领取、持有占用、接收分支与 PR 结果 | 5–8 | 10–17 | 外部建单 → daemon 主动领取 → 修改并测试 → Server 登记 PR。重复领取被拒绝。替换 daemon 后能继续同一 PR。新执行命令依赖树里没有 Store 或 SQLite |
| 3 · 验证一次真实交付 | 沿用现有审查、检查与批准规则。接通意见返工、人工批准、候选核对、发布、关单。验证重启和应答丢失 | 4–7 | 14–24 | 在隔离 GitHub 项目跑通一张普通单。检查失败不合入，旧批准不能用于新提交，合并后中断不重发 |
| 4 · 让 Local 走同一条路 | Server 接 GitSocial，适配原生标识、本机 Git、工作区和本地检查。先从项目直接建单，不依赖 Intake | 5–9 | 19–33 | 断开 GitHub、GitLab 和 gh，使用相同 daemon 完成本地提审、交付和关单。清空索引、更换执行器后结果一致 |
| 5 · 补齐两种用户入口 | Web、飞书接 Server，适配 Local 链接、标识、附件、查重、话题答复、审批和事件重连。核对启用 Spec 的手写单和 Intake 单 | 4–7 | 23–40 | 分别从 Web、飞书和直接建单完成同类任务。只建单不执行，重复确认不多建，改要求后旧结果不能交付 |
| 6 · 接回现有复杂执行能力 | 复用其余模型驱动，拆分多 Worker、消息、热升级、进程接管、运行树、档案与日志。处理旧命令和节点操作 | 7–12 | 30–52 | 热升级和替换执行器两条路径分别验收。原有 Worker、日志、历史和 CLI 可用，旧执行者不能覆盖新结果 |
| 7 · 覆盖既有交付例外 | 迁移受保护路径及分支、合并队列批次、独立 git-deliver、托管 CI 重跑和等候、外部合入、部分交付、多轮继续、审计及不确定写入 | 6–10 | 36–62 | 按风险分别验收。部分交付不误关单，外部合入不冒充批准，未知结果不重放，托管检查不被 Local 的结果代替 |
| 8 · 按项目切换与清理 | 只读对比，迁出现有项目独有的人工决定、材料和待核实记录，切换一个代表仓库，验证回退，再分组处理同类项目。更新构建、服务和运维说明，移除确认无读者的旧执行路径 | 5–9 | 41–71 | 仅保留一个写入者。新实例不用原执行库也能判断下一步，旧历史可查，回退不重做已合并的代码 |

先选一个熟悉、可验证的单仓改动作为样本，普通路径只用一个开发者和一次独立评审即可体现分工。检查失败、审批被撤回、中途重启和重复消息单独验证。自动测试优先覆盖规则和失败分支，真实模型执行、真实渠道和真实 Git 合入分别记录。不能用模拟客户端通过替代真实入口。

**阶段 0 的退出条件。** 上一次小样本里，GitSocial 同仓并发建 8 张单只读回 1 张，串行写读回 8 张。还没有验证跨进程和最终仓库布局。先证明同一仓库通过 Server 写入时不丢单、换路径后能从 Git 读回原记录，再估正式适配。如果需要维护自有分支或替换这个库，重估 Local 部分。其他步骤仍能在 GitHub 上继续。

**阶段 2 的估算校准。** 记录拆出第一个实际模型驱动所花的时间，以及为保留 Worker 协作、日志和历史需要动的边界。若切断 Store 依赖必须重做多角色控制器，提前调整第 6 步的上限。不要等到生产切换才发现估时偏差。

## 6. 怎样让旧项目安全过渡

1. **隔离试点。** 现有项目继续用原程序。新服务使用隔离仓库或专用副本。现有数据库[有单实例锁](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/store/store.go#L80-L99)，不能让两套进程共用一个可写数据库，也不能让两个独立数据库同时驱动同一项目。
2. **只读比较。** 对同一批 Issue，比较新方案准备做什么、旧系统为什么停在当前阶段。重点看已取消但仍开着、暂停、部分交付、已外部合入、等待审批、已发出未确认的写。此时新系统不创建 PR、不回消息、不发布。
3. **按风险迁数据。** 先保留账号、配置、材料、留言和历史，再核实人工补充、审批、部分交付和未决写入，最后重建可丢弃的视图。原有授权不得因移机失效后被默认为同意。需要凭原数据才能核实的项目继续保留旧路径。
4. **切一仓再扩展。** 旧实例停止领取，处理在途动作、活进程和独有提交，备份并验证可读后移交唯一写入权。用代表仓库实际验证一单，再按相同规则扩展。不同权限、合并队列和部分交付单独验证。
5. **回退也先看项目。** 新实例停止写入，先核实新产生的提交、消息、批准和 PR，再交还旧实例。不能只恢复旧 SQLite 后直接重新跑。确认所有消费者已切走，才移除旧执行代码。历史数据清理单独决定。

本次没有检查生产数据库、实际未完成项目数量或各仓库特殊配置。以上估算覆盖迁移机制与代表性演练，批量切换的额外人工核对量需要在只读比较后确定。

<details>
<summary>附录 · 代码量、估算依据和适用范围</summary>

按上述提交中 `apps/daemon` 的 Go 文件清点，排除 vendor 和 testdata。本次使用的 749 个文件与该提交的 Git 对象逐一核对过。按路径统计，包含不同操作系统的实现、注释、空行和测试辅助包，不代表某个二进制实际编入的行数。Web、飞书及部署文件另查相应接口，不计入这张表。

| 主要去向 | 包目录 | 非测试文件 | 行数 | 测试文件 | 直接导入 store 的文件 |
|---|---|---:|---:|---:|---:|
| Server 保留功能并迁入口 | `api`、`audit`、`board`、`github`、`hitl`、`maintenance`、`webauth`、`webui` | 52 | 16,856 | 58 | 25 |
| Intake 随 Server | `intake`、`intakeagent`、`intakeagent/protocol`、`intakemedia` | 61 | 15,286 | 65 | 24 |
| 可复用工具和规则 | `browserqa`、`cliauth`、`codehost`、`issue`、`leadsession`、`review`、`shim`、`sysproc`、`verification` | 41 | 6,698 | 23 | 0 |
| 入口和任务状态 | `cmd/clickvibe-daemon`、`service`、`discovery`、`scheduler`、`recovery`、`store` | 61 | 18,439 | 77 | 12 |
| 开发与交付混合 | `runner`、`worker`、`runlog`、`merge`、`mergequeue` | 114 | 41,804 | 173 | 63 |
| 配置与通道 | `config`、`boardipc` | 9 | 2,826 | 11 | 0 |
| 测试支持 | `archtest`、`shimtest` | 2 | 370 | 2 | 0 |
| 合计 | 35 个包目录 | 340 | 102,279 | 409 | 124 |

这里的“非测试文件”指文件名不以 `_test.go` 结尾。例如 shimtest 计入文件数，实际是测试支持。表内按主要用途互斥归类。没有直接导入 store 不代表整个包没有间接依赖。

- 开发与交付混合这一组有 114 个文件、173 个测试文件，63 个文件直接导入 store。工作量主要来自重划写入边界、改造测试和兼容现有行为。不能用搬迁行数估算改造比例。
- 52 条 API 路由按 [api.go](https://github.com/ai-daming/clickvibe/blob/0b1c56ea11b46276c87a935835414aacac3c4307/apps/daemon/internal/api/api.go#L80-L154) 的注册语句统计，31 个 GET、19 个 POST、2 个 PUT。保持原有接口不代表所有接口的底层查询都可以不改。
- 估算按每一步实际涉及的边界和验证场景拆分。低端假设原驱动、现有读写和合并逻辑可在拆开依赖后复用。高端包含进程交接、身份兼容和部分历史数据需要专门处理的返工。没有按代码行数折算人日，也没有假定使用 AI 会带来固定倍数的提速。
- 本次是源码和架构的静态评估。未改应用代码，未执行编译、业务测试、真实交付或数据迁移。表中验收结果均为后续目标。

</details>
