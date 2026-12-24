# Windows Runner 第二阶段 Issue 与依赖

对应[实施设计](windows-runner-stage2.zh-CN.md)和[实机验收记录](windows-runner-stage2-acceptance.zh-CN.md)。下列六张 Issue 均带有 `clickvibe:ignore` 标签，依赖同步登记在 GitHub。第一阶段已随 [#877](https://github.com/ai-daming/clickvibe/pull/877) 合并。

**实施顺序**　A 和 B 可以并行。A 提供可独立测试的 Windows 隔离启动实现，C 先用私有 Git 接入。C 完成后即可验证 E，无需模型。D 依赖 B 的模型识别和 C 的执行前版本采集。D、E 汇合后做 F。未接通的入口继续明确拒绝执行，不引入过渡开关。

```mermaid
flowchart LR
    A["A 隔离与进程树"] --> C["C 私有 Git"]
    B["B CLI 身份与状态"] --> D["D 模型与备用 Shell"]
    C --> D
    C --> E["E 检查与队列重验"]
    D --> F["F 真实工单验收"]
    E --> F
```

## A [#902](https://github.com/ai-daming/clickvibe/issues/902) · Windows Runner 在 MXC 内执行命令并回收整棵进程树

### Problem & Evidence

`team/fsbox_other.go` 在 Windows 返回 `sandbox unsupported`。第一阶段的 `winproc` 与前期 MXC 实验各自验证过，组合后的并发写入、管道和后代回收尚未实测。

### Goal

让 Team 在普通 Windows 权限下按本次授权安全启动一个命令，并保留命令的输入输出和终止语义。

### Non-goals

不新增常驻服务、机器级权限要求或无隔离后备路径。

### Architecture & Technical Constraints

- **Architecture impact**　限于 Team 的隔离构造和 Windows 命令启动。
- **Design / Module Anchors**　实施设计 §2、§3.1–3.2。复用 `apps/internal/team/{fsbox,memberenv,execution}.go` 和 `apps/internal/winproc`。
- **Invariants**　业务代码决定授权目录。平台实现只收窄到可验证范围，不能凭端点变量追加目录。受控命令与可信宿主命令分开。
- **External I/O & Failure Contract**　MXC、目录或进程管理不可用时拒绝启动目标命令。错误有阶段和脱敏原因，策略内容不进入诊断。
- **Contract & Compatibility**　保持空池启动、原命令预算、macOS 和 Linux 的隔离方式及配置不变。

### Acceptance Criteria

- [ ] 两个并发角色及各自后代能写授权工作区、临时目录和产物，不能在主仓或对方副本内创建、替换或删除文件。宿主复查受保护文件无变化。
- [ ] 卷根、大小写别名、目录联接、重解析点和硬链接不会扩大可写范围。合法的只读对象复用仍可用。
- [ ] 实际子进程能分批收发数据，关闭输入后正常结束。stdout 二进制字节、stderr、非零退出码可分别核对，静默子进程的活动仍可观察。外层启动成功而内层失败时能区分二者。
- [ ] 取消、超时、撤权以及管理进程异常退出只回收目标树。被终止的工具即便返回零也不把已取消的命令报为成功。
- [ ] **Failure Path**　缺失隔离程序、策略不成立或无法纳入进程管理时，能看到失败阶段与原因，目标命令没有产生任何执行痕迹。

### Verification

先用失败用例覆盖隔离不可用，再对照实际目录、流内容和后代进程退出事实。第一阶段 `TestSandboxArgvStillFailsOnWindows` 的前提是平台尚未支持。接通对应入口时将负例固定到隔离不可用的条件，补上可用正例，保留对错误与拒绝执行的断言。

### Dependencies

None

## B [#903](https://github.com/ai-daming/clickvibe/issues/903) · Windows Runner 识别模型入口并隔离每次 CLI 状态

### Problem & Evidence

`clistate.go` 多数配置依赖符号链接，`modeltools/tools.go` 和多个会话入口直接比较文件名。普通账号可能无法建链接，`Claude.EXE` 等名称也可能漏掉原生工具或采集路径。

### Goal

让本次实际 CLI 在 Windows 获得正确的工具、私有配置、认证更新和会话归档行为。

### Non-goals

不要求开启开发者模式，不改变原有模型授权或将整个用户目录设为可写。

### Architecture & Technical Constraints

- **Architecture impact**　处理 Windows 本机命令识别和私有状态准备。三端共用模型、会话和认证规则。
- **Design / Module Anchors**　实施设计 §3.3。核对 `apps/internal/team/{session,clistate,codex_auth,native,launch}.go`、`modeltools/tools.go` 与 `protocol/{provider,codex_evidence}.go`。
- **Invariants**　按当前调用识别，保留原始命令与参数。识别 CLI 不授予 Shell 权限。仅允许已有认证更新流程写回宿主。
- **External I/O & Failure Contract**　私有状态准备失败要报告脱敏原因。刷新或归档失败保留原诊断、原件及可恢复记录。
- **Contract & Compatibility**　不变更 CLI 配置、归档格式、提供方分类规则或 Unix 的文件名匹配语义。

### Acceptance Criteria

- [ ] 对 Codex、Claude、Pi 的裸名、带路径和大小写不同的 `.exe`、`.cmd`，工具选择、私有目录、原生采集和失败分类与对应原入口一致。切换模型后按新命令判断，普通包装器不会被误认。
- [ ] 普通权限下两个并发调用可读取既有清单内的配置，私有状态和 Pi 的认证锁相互独立，修改私有配置不改变宿主原件。
- [ ] Codex 未轮换或较旧的副本不覆盖宿主，符合原条件的新凭据按原锁和原子更新流程同步。会话采集完成后才按既有规则回收。
- [ ] **Failure Path**　无法准备私有状态时不转用宿主可写配置。认证写回失败不损坏原件，采集未完成不提前删除记录，诊断不含凭据。

### Verification

用受控配置和模拟认证材料核对调用前后文件、并发更新、模型切换和记录归属。此项可独立验证，不以识别出文件名推断模型已联网。

### Dependencies

None

## C [#904](https://github.com/ai-daming/clickvibe/issues/904) · Windows Runner 在私有 Git 副本中提交并双向传输对象

### Problem & Evidence

`privateGitArgv` 仍进入不支持 Windows 的隔离分支。独立 Git 实验没有经过正式 `pipePack`。开发、执行前版本记录、检查和队列重验都依赖这条路径。

### Goal

保持副本独立和共享对象只读，使 Worker 的提交能被 Team 正确导入，后续整合提交也能同步回副本。

### Non-goals

不修改用户全局 Git 配置，不改变 Server 的项目写入权和传输协议。

### Architecture & Technical Constraints

- **Architecture impact**　覆盖私有 Git 命令及二进制管道的 Windows 启动边界。
- **Design / Module Anchors**　实施设计 §3.4。复用 `apps/internal/team/{exec,privategit,worker_sync,worker_observe,queueverify}.go` 和 `node/git.go`。
- **Invariants**　可信准备与私有操作职责不变。私有侧不能移动源仓引用或修改已有对象。保留钩子限制、严格导入和祖先判断。
- **External I/O & Failure Contract**　管道任一端失败时结束对应操作，报告方向、阶段和有限的脱敏原因，失败对象不得作为可交付候选。
- **Contract & Compatibility**　保留 Git 引用、树路径、文件模式、对象格式及原有跨平台行为。

### Acceptance Criteria

- [ ] 同一基线的不同角色有独立 HEAD、引用和索引。私有提交、分支变更和 Reviewer 试验不改变源仓引用、同伴副本或复用对象。
- [ ] Worker 提交导入与反向同步均能读回预期提交、内容与祖先关系。二进制文件、中文及空格路径无损，Git 诊断不混入对象流。
- [ ] 核对长路径、换行、大小写冲突、可执行位和符号链接。能准确表示时保留 Git 语义，无法准确检出时给出明确失败。
- [ ] **Failure Path**　能区分 Git 判定“不是祖先”和隔离启动失败。损坏或截断的对象流、无效祖先关系及传输取消均不产生成功交付。能定位失败原因，无挂起的管道进程。

### Verification

对照实际提交、树、引用和文件内容。覆盖私有侧分别作为发送端和接收端、版本观察及中断，复用 `privategit_test.go` 的行为基准。

### Dependencies

Depends-on: #902

## D [#905](https://github.com/ai-daming/clickvibe/issues/905) · Windows Runner 在隔离内运行真实模型、本机工具与备用 Shell

### Problem & Evidence

`runModelIsolated` 和 `managedCodex` 依赖包装后参数的位置，MXC 策略中的内层命令需单独核对。`cv_exec` 有自己的执行和归档入口。前期样例只证明一次工具请求可达。

### Goal

跑通现有模型会话、角色工具和授权的备用 Shell，保留交互、原始会话和失败分类。

### Non-goals

不增加模型类型、Shell 授权或自动翻译命令的行为。

### Architecture & Technical Constraints

- **Architecture impact**　将模型与备用 Shell 接入 A 的命令边界，沿用 Team 的交互和证据逻辑。
- **Design / Module Anchors**　实施设计 §3.1、§3.3。核对 `apps/internal/team/{execution,session,codex_app,claude_stream,tools,exec_evidence}.go` 及 `modeltools`。
- **Invariants**　核对真实内层命令后才能使用 Runner 托管模式。显式只读及工作区限制保留，已开始的回合不得重放。
- **External I/O & Failure Contract**　区分隔离、模型、工具和输入输出故障，保留脱敏原因与现有重试规则。不能因隔离失败改为直接运行。
- **Contract & Compatibility**　不改变工具协议、配置、原始记录格式、Unix 参数和权限判断。

### Acceptance Criteria

- [ ] 单次及双向调用保留流式输出、分批输入、标准错误、退出语义和原生记录。Codex App Server、Claude 和 Pi 各走适用的交互路径，工具接收正确的角色请求并返回结果。
- [ ] 内层参数不符时拒绝托管。Codex 回合开始前的协议失败仅按原规则使用隔离内备用入口，已开始的回合不重复执行。
- [ ] 原始参数、工作目录和中文特殊字符可核对。仅授权的包装器可用 `cv_exec`，引号、管道和非零退出按 `sh -c` 语义传递。不调用它时无需安装 `sh.exe`。
- [ ] **Failure Path**　缺少解释器、批处理参数无法无损传递或隔离启动失败时，调用方看到具体阶段和脱敏原因，无裸命令重试或虚假回执。

### Verification

用会话与工具记录比对实际收发、版本、退出及恢复行为。Codex、Claude、Pi 分别记录实机版本、联网、工具和会话证据，未实测项保留为未验证。模型端点和凭据不得出现在验收材料中。

### Dependencies

Depends-on: #903
Depends-on: #904

## E [#906](https://github.com/ai-daming/clickvibe/issues/906) · Windows Runner 执行候选检查和无模型队列重验

### Problem & Evidence

`runCheckEvidence` 单独构造检查命令，`newCheckCommand` 另行替换基础环境。若在筛选前封装环境，隔离内可能带回模型凭据。`QueueVerify` 也依赖这一入口。

### Goal

让两条检查路径在正确的副本上真实执行项目命令，保留检查专用环境、缓存租约、证据与失败结果。

### Non-goals

不按 Windows 筛单，不跳过或自动改写项目命令，不为队列重验启动模型。

### Architecture & Technical Constraints

- **Architecture impact**　接入已有项目检查入口，不改变评审和队列决策。
- **Design / Module Anchors**　实施设计 §3.1–3.2、§3.4。复用 `apps/internal/team/{check_env,check_evidence,review_run,queueverify,execution}.go` 和 `gocache`。
- **Invariants**　先过滤检查环境，再注入本次授权值。检查绑定实际执行版本，保留补丁一致性、最终 HEAD 和工作区复核。
- **External I/O & Failure Contract**　缺命令、启动失败、执行失败和中断按原规则区分。保留检查序号、阶段及脱敏原因，采集异常不触发命令重跑。
- **Contract & Compatibility**　不新增检查格式、缓存所有权或通过条件，保留既有记录和复用语义。

### Acceptance Criteria

- [ ] 新候选的配置检查在固定副本上实际运行。队列在补丁一致的合成提交上重跑检查，无模型调用。执行版本、输出、退出结果及阶段可核对。
- [ ] 检查子进程看不到被过滤的混合大小写凭据、CLI 状态变量和模型工具端点。正常构建变量、临时目录与产物目录可用。
- [ ] 默认受管 Go 缓存能初始化并支持构建，活跃租约期间不被回收，释放后按原规则可回收。租约失败使用原本地回退，外部缓存不由 Runner 清理。
- [ ] **Failure Path**　命令缺失、非零退出、超时或取消都不能报通过。检查后副本变脏或 HEAD 偏移时不能交回成功。诊断可定位，归档不泄漏凭据。

### Verification

对照 `check_evidence_test.go`、`check_redact_test.go` 与 `queueverify_test.go`，从实际检查环境、版本、报告和副本终态判断。区分命令结果与归档缺口。

### Dependencies

Depends-on: #904

## F [#907](https://github.com/ai-daming/clickvibe/issues/907) · 在原生 Windows Runner 上完成并核验一张真实工单

### Problem & Evidence

[#877](https://github.com/ai-daming/clickvibe/pull/877) 的正式入口只验收空池。模块用例无法证明独立 Server 收到的是 Windows 团队实际开发、检查和评审的同一候选。

### Goal

交付可复查的真实入口验收场景和结果，明确已验证的平台、模型组合与剩余限制。

### Non-goals

不接生产任务，不发布部署，不延伸到热升级、跨机接管或 Windows Server、Intake、Backup。

### Architecture & Technical Constraints

- **Architecture impact**　使用现有正式程序与独立测试项目，不增加生产接口或测试专用业务分支。
- **Design / Module Anchors**　实施设计 §1、§4。覆盖 `apps/cmd/clickvibe-runner`、`internal/node/{node,git}.go`、`internal/team/review_run.go` 与 `internal/server/exec_git.go`。
- **Invariants**　Server 保留项目写入权。仅有效领取者交回，检查、审查、审批与交付沿用现有规则。
- **External I/O & Failure Contract**　真实模型、Git 与 HTTP 结果以实际记录和 Server 事实核对。结果不明先查事实，失败报告脱敏，避免重复交回。
- **Contract & Compatibility**　继续使用原 Server 和原配置，三端业务判断保持一致。

### Acceptance Criteria

- [ ] Windows 11 x64 普通用户登录会话中，正式 Runner 从独立 Server 领单并续期，真实 Lead、Worker 和独立 Reviewer 完成分派、修改、检查、评审和候选交回。实际调用过本机工具。
- [ ] Server 读回候选内容与预期修复一致，需求摘要、基线、评审对象、执行检查的提交和交回候选可相互核对。记录实际运行平台与三个 CLI 各自的验证范围。
- [ ] 并发角色不互相误写，取消或撤权后旧任务不再交回业务结果，另一任务能继续。无模型队列重验有真实检查证据。
- [ ] **Failure Path**　失败检查阻止成功交回，用户可见原因。修正后在新候选上重新检查和独立评审，Server 只接收有效结果。

### Verification

按实施设计 §4 汇总脱敏证据，标明程序版本、会话类型、测试项目与工单、Git 版本和候选、检查及评审记录、失败与恢复结果和三端受影响范围。自动化用例、模拟 CLI 与真实入口分别报告。未完成实机工单不得宣称第二阶段完成。

### Dependencies

Depends-on: #905
Depends-on: #906
