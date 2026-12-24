# Windows Runner 第二阶段实施设计

**目标**　在已登录的 Windows 11 x64 桌面上，以普通用户运行正式 `clickvibe-runner.exe`，用真实模型和 Git 完成一张隔离测试工单。以独立 Server 收到可核对的候选、独立评审和项目检查结果为完成依据。

本文细化[原生适配设计第 6 节](windows-native.zh-CN.md#6-分步交付与验收)的第二步。按 [dev 的 ee6b135e](https://github.com/ai-daming/clickvibe/tree/ee6b135ea99e2bab65fb5a6ba50171cc625313c3) 核对，配套 [6 张 Issue](windows-runner-stage2-issues.zh-CN.md) 和[实机验收记录](windows-runner-stage2-acceptance.zh-CN.md)。本阶段不涉及带任务热升级、跨机接管、其他三个程序的 Windows 移植或生产接入。

## 1. 从空池到交回候选

[第一阶段 #877](https://github.com/ai-daming/clickvibe/pull/877) 已验证正式 Runner 的空任务池、心跳、容量、重复启动保护和重启。第一阶段的 [Windows 隔离入口](../../apps/internal/team/fsbox_other.go)明确拒绝执行。第二阶段通过 [MXC 启动入口](../../apps/internal/team/sandbox_command_windows.go) 接入正式进程管理、模型双向输入、并发角色和 Git 二进制管道。

按[现有 Team 规则](standalone-team.md)，一张新工单应留下以下可核对的事实。

| 环节 | 由谁完成 | 验收时核对什么 |
| --- | --- | --- |
| 领取与准备 | [Runner](../../apps/internal/node/node.go) 领取、启动 Team 并续期，通过 [Git 传输](../../apps/internal/node/git.go)准备本次裸仓 | 同一工单、有效领取权、基线和需求摘要，Windows 上的实际版本与容量 |
| 开发与整合 | Lead 分派，Worker 在私有副本提交，Team 导入并整合 | Worker 提交基于分派起点，整合后的候选包含预期文件变化。Worker 提交与最终候选可不同 |
| 检查与独立评审 | [reviewCandidate](../../apps/internal/team/review_run.go) 在固定候选副本上运行项目检查，再由 Reviewer 在独立副本评审 | 首轮有实际检查输出、退出结果和独立的完整候选结论。Reviewer 的试验不影响检查副本 |
| 交回 | Team 复核副本干净且 HEAD 未变，Runner 提交结果和所需增量 bundle，[Server](../../apps/internal/server/exec_git.go) 核验并接收 | 读回的 Git 内容、候选 SHA、评审记录的 head/base/digest、检查的执行版本和工单相符。仅 Server 写项目仓库 |

检查失败或评审要求修改时，沿用已有返工路径。候选变化后按现有规则重验，不能把旧结果套到新候选。未变化时保留现有复用规则。无需为试点增加平台字段、特殊队列、配置开关或新的审批条件。

## 2. 先验证最容易阻塞交付的组合

首个实施单元把 [winproc](https://github.com/ai-daming/clickvibe/blob/ee6b135ea99e2bab65fb5a6ba50171cc625313c3/apps/internal/winproc/command_windows.go) 的单命令 Job Object 与 MXC ProcessContainer **串在同一条启动链上**。先用普通权限、临时目录和无凭据的原生测试程序并发运行两个角色。一次验证写入范围、双向管道和进程回收，避免在接完三个 CLI 后才发现包装器无法传递输入或终止孙进程。

| 要验证的接口 | 通过的依据 | 若不成立 |
| --- | --- | --- |
| 写入范围 | 两角色及后代各自能写授权目录。主仓、复用对象及同伴文件拒绝创建、覆盖、删除，宿主复查原内容和文件身份 | 保持该入口拒绝执行，不改宿主目录权限，不回退到裸命令 |
| 输入输出 | 进程退出前收到首批输出，能再送第二批、关闭输入。stderr 独立，含零字节的流逐字节一致，退出码可辨认 | 先定位 MXC 封装和标准句柄传递的差异。不能把交互降为一次性输入，也不能合并 Git 的两个输出流 |
| 生命周期 | 取消、超时、撤权或管理进程异常退出后，目标工具及后代均已结束，另一个角色仍可继续。静默构建的活动可观测 | 核对实际进程归属和句柄寿命，优先修正原启动链。不另起常驻进程，不靠扫描同名进程清理 |

优先使用前期实测的 `wxc-exec.exe`（MXC SDK 1.3.0 为实验版本），记录实测版本和会话类型。只在需要隔离的 Windows 命令启动时解析可信工具路径，不能从项目副本选取同名程序。工具缺失、需修改宿主 ACL、策略不成立或启动失败均返回脱敏阶段及原因。保留第一阶段空池启动能力。SSH 下隔离内 Node.js 曾报 `0xc0000142`，桌面结果不外推到无人登录服务。

## 3. 只在系统启动处处理平台差异

### 3.1 一个边界，四个入口

`sandboxArgv` 的调用方现在先包装参数，再设置环境。MXC 策略还需要实际工作目录、命令和环境。**由调用方沿用原规则选好环境，在构造隔离命令时一次性封装。** 共用 [sandboxPaths](../../apps/internal/team/fsbox.go) 的校验，Windows 在原包按构建条件实现，macOS 和 Linux 仍使用原有包装器。只把受隔离的调用接进来，宿主可信 Git、Runner 自身和其他普通命令仍按原路径运行。

| 调用方 | 允许写入 | 必须保留的区别 |
| --- | --- | --- |
| [模型会话](../../apps/internal/team/execution.go) | 当前角色工作区、临时目录、产物、已授权缓存、本次 CLI 私有状态 | 先过滤宿主环境，再注入本次工具端点。端点不参与可写目录计算 |
| [备用 Shell](../../apps/internal/team/exec_evidence.go) | 本次成员环境已授权的目录及工作区 | 仅精确匹配原 `models.shell_fallback` 授权。按需以 `sh.exe -c` 接收一个完整命令参数，不翻译为其他 Shell |
| [项目检查](../../apps/internal/team/check_evidence.go) | 固定检查副本、`@checks` 自己的临时目录、产物与授权缓存 | 先用 [checkBaseEnv](../../apps/internal/team/check_env.go) 去除凭据和认证入口，不得把模型环境或工具端点带回来 |
| [私有 Git](../../apps/internal/team/privategit.go) | 当前私有副本 | 保持 `privateGitArgv` 的权限范围，不能因 Git 需要读已有对象就放行裸仓、缓存或整个 Team 目录 |

保留原调用方对标准流、看门狗、超时和归档的控制。优先沿用实验中 MXC 的 `--config-env`，由 Runner 用本次参数和过滤后的环境构造策略，覆盖外部同名值。策略不能占用业务 stdin、进入工作副本或出现在诊断中。验证实际工具所见环境和长参数传递，避免将包装器的私有环境透传给工具。隔离成立与否由受控启动路径判断。

[runDuplex](../../apps/internal/team/exec.go) 目前在 `cmd.Start()` 成功后通知会话。在 Windows 上，此时可能只有外层启动器在运行。用“外层已启动、内层启动失败”的用例核对回执。进程跟踪仍从外层启动开始，模型收件沿用各适配器的确认时机。若外层启动不足以证明内层已启动，优先使用 MXC 的实际启动结果，必要时由隔离内启动程序确认。不能等到进程退出才允许双向通信。

### 3.2 路径、临时目录与缓存

- 复用 [memberEnv 和 writableDirs](../../apps/internal/team/memberenv.go)。Windows 在宿主侧核对绝对路径、真实目录和卷根，处理大小写别名、目录联接与重解析点。用实际写入结果验证硬链接不会让只读对象被修改。保留原有 Git 对象复用，无法保证边界时拒绝执行。文件写隔离本身不承诺屏蔽读取或网络。
- 复用第一阶段的环境名大小写处理。实测 MXC 会重设 `TEMP` 等变量，进入隔离后核对实际进程所见值。需要恢复时从本次已授权临时目录派生 `TEMP`、`TMP`、`LOCALAPPDATA`，保留 `TMPDIR` 及原工具缓存约定。仅在确有必要时由本次隔离内的短任务完成，不能借用宿主用户目录。
- 沿用 [buildCache](../../apps/internal/team/execution.go)。默认受管缓存按现有归属检查、共享租约和回收规则使用，租约失败走既有 Team 本地回退。显式 `GOCACHE` 不被接管。只给实际缓存目录写权限。

### 3.3 模型通信与身份

Windows 对本次实际可执行文件统一识别大小写、`.exe` 和 `.cmd`。覆盖 [Team 会话](../../apps/internal/team/session.go)、[本机工具](../../apps/internal/modeltools/tools.go)、[原生记录](../../apps/internal/team/native.go)、提供方故障分类及切换后的新命令。识别结果不替代配置中的原路径或授权判断。批处理入口要验证中文、空格、空参数、引号和特殊字符能否无损传递，不能保证时明确失败。

- **私有状态**　[privateCLI](../../apps/internal/team/clistate.go) 目前多数条目依赖符号链接。Windows 普通权限下优先在本次私有目录准备既有清单内所需文件的独立副本，避免整目录复制用户配置或使用可反写的硬链接。保留 Pi 私有认证锁及 [Codex OAuth](../../apps/internal/team/codex_auth.go) 的受锁刷新和更新判定。普通副本存在不等于凭据已轮换。先采集原生会话再清理，未交给归档流程的记录按原规则保留。
- **Codex**　现有托管判断核对包装后参数尾部，MXC 把命令写入策略后可能没有该尾部。由受控启动代码用同一份已授权参数生成并核对实际内层命令，仅在隔离成立的路径处理显式 `--sandbox runner`。保留只读和工作区限制。App Server 仅按既有规则在回合开始前确认协议失败才可回到隔离内 exec，已开始的回合不可重放。
- **Claude、Pi 与本机工具**　确保 Claude 可读本次 MCP 配置、Pi 可读本次扩展，允许访问所需本机端点和模型服务。核对 Claude 流式与多轮输入、Pi 工具回执及按实际 CLI 启用的消息传递。禁止为此把配置文件所在父目录整体改为可写。

### 3.4 Git、项目检查与队列重验

区分可信的副本初始化与成员使用后的 Git 操作。保留 `clone --shared --no-checkout`、独立引用、移除远端及分离检出。角色副本中的操作继续禁用钩子、文件监控与提交签名，按所用 Git 验证空设备语义。跨平台核对换行、可执行位、符号链接、大小写冲突和长路径。无法准确检出就报告原因，不改全局 Git 配置。

`pipePack` 在导入和[反向同步](../../apps/internal/team/worker_sync.go)时只隔离私有副本一侧，另一侧保留可信仓库操作。两端共用取消范围，二进制内容不经文本转换。[祖先判断](https://github.com/ai-daming/clickvibe/blob/ee6b135ea99e2bab65fb5a6ba50171cc625313c3/apps/internal/team/worker_observe.go#L204)把 Git 的退出码 1 解释为“不是祖先”，因此必须区分 MXC 启动失败和 Git 自身的退出结果。保留严格对象校验和现有 Git HTTP 交回规则。

备用 Shell 与检查都会用私有 Git 记录执行前版本。[队列重验](../../apps/internal/team/queueverify.go)无需模型，先核对补丁一致性，在合成提交上运行原检查，再复核副本和提交。沿用已有执行记录、脱敏和缺失标记，不能把证据采集故障当作命令成功或重跑理由。项目若固定调用 Windows 不具备的命令，按原配置报错，不改调度、不跳过。

## 4. 怎样验收第二阶段

1. **真实工单**　在独立 Server 建立样例项目，配置可跨平台执行的检查。建议给一个小型 Go 项目修复可由测试证明的错误。保留修改前的失败证据，使用普通权限的正式 Windows Runner、真实 Git 和真实模型完成第 1 节链路。核对修复后的检查、实际本机工具调用及 Server 读回结果。无需合并到生产分支。
2. **分别记录兼容性**　对 Codex、Claude、Pi 分别记载版本、入口、实际联网响应、适用的多轮输入、工具返回和原生会话结果。一个模型完成工单只能证明该组合。无可用凭据或环境时列为未验证。样例进程和交叉编译不能替代实机结论。
3. **反例与恢复**　并发角色互不误写。检查失败或副本被改动时不交回成功，修正后核对新候选。另在有活动后代时分别取消、超时、撤权，确认无残留、无旧结果交回且其他任务正常。用无模型队列任务核对实际执行版本、退出结果与检查证据。
4. **三端对照**　按改动范围先补失败用例再实现。Windows 专用变更核对构建选择和实机行为。触及共用代码时，对照 macOS 的 sandbox-exec、Linux 的 bubblewrap 及受影响入口的参数、权限、退出和证据。只记录实际执行的范围。每张 Issue列出对应证据，设备验证与 PR 自动检查结果分别报告。

如仍不能保证写隔离或完整回收，测试实例保持空池，停用本次试点 Runner。保留必要的脱敏记录，沿用现有任务清理、凭据和归档规则，不修改业务数据或放宽授权来继续试点。
