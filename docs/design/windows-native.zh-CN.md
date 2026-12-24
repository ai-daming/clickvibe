# ClickVibe 原生 Windows 适配设计

**设计提案。本次只做 Windows 原生适配，整体架构、三端共用的业务规则和 macOS、Linux 的现有行为均不变。** 本文给出四个程序的适配方案、交付顺序和验收方法。Runner 的实机进展见[第二阶段工单验收](windows-runner-stage2-acceptance.zh-CN.md)、[第三阶段常驻热升级验收](windows-runner-stage3-acceptance.zh-CN.md)和[第四阶段双向接管验收](windows-runner-stage4-acceptance.zh-CN.md)。

目标是在 Windows 本机直接运行 `clickvibe-runner.exe`、`clickvibe-server.exe`、`clickvibe-intake.exe` 和 `clickvibe-backup.exe`，无需 WSL、虚拟机或 Docker。第一步让 Windows 测试机上的 Runner 连接独立的测试 Server。最终验证 Windows 单机运行和与现有 macOS、Linux 机器混合运行。

## 1. 现有架构保持原样

沿用[独立版架构](standalone.md)、[Team 设计](standalone-team.md)、[跨机执行协议](remote-runners.zh-CN.md)和[交付与恢复原则](execution-principles.md)。下图只标出现有进程与数据流，Windows 使用同样的连接方式。

```mermaid
flowchart LR
    U["Web / 飞书"] <--> S["Server"]
    S <-->|建单前讨论| I["Intake（可选）"]
    S <-->|项目读写与归档| P["项目仓库和 data_dir"]
    B["Backup（离线）"] -. 备份与恢复 .-> P
    R["Runner 常驻进程"] -->|HTTP 领单与心跳| S
    R -->|启动同一程序的 team 子进程| T["Team"]
    T <-->|续期、Git 对象、进度和交付| S
    T --> M["Lead / Worker / Reviewer 与项目检查"]
```

| 现有约定 | Windows 必须保持的结果 |
| --- | --- |
| 职责 | Server 负责项目、授权和交付，是项目仓库唯一写者，不调用模型。Runner 主动领单，Team 内仍由 Lead 协调、Worker 实施、Reviewer 独立评审。Intake 只参与建单前讨论。Backup 仍离线运行 |
| 调度 | 同一项目池、领取顺序、容量、队列名额、租约和撤销规则。Server 不按操作系统筛单，不新增 Windows 队列或能力协商 |
| 协议与数据 | HTTP 路径、请求与响应、Git 引用、事件、归档、备份清单和恢复依据保持原样。不新增平台字段、数据库、业务状态或迁移 |
| 交付 | 需求、候选、基线、独立审查、项目检查、托管检查、人工批准及其复用完全沿用现有规则。Windows 运行失败不能算通过 |
| 操作 | 配置结构、默认值、凭据归属、控制台和飞书操作不变。Windows 用户只按现有字段填写本机路径和可执行命令。原有部署无需修改配置或同步升级 |

**混合部署有一个实际限制。** 例如某项目的检查固定调用 `/bin/bash`，现有调度仍可能把它交给 Windows。接入前要确认该项目的检查命令在参与执行的机器上都能运行。Windows 无法执行时按现有失败路径报告具体命令和原因，不跳过检查、不自动翻译成 PowerShell，也不改调度来掩盖差异。试点使用隔离的测试项目和 Server，避免影响现有任务。

## 2. 三端共用业务逻辑，系统操作各自实现

**同一条业务规则只写一份。** 业务输入和系统操作结果相同时，三端的决定、状态变化和对外结果必须一致。领单、授权、取消、交付和恢复都沿用现有规则。

- Go 标准库能满足要求就直接复用。只有确实不同的系统操作才在原包内按构建条件选用 `*_windows.go`。平台实现按原有语义返回结果和错误，业务判断留在共用代码里。保留 macOS、Linux 各自的实现和已有的 Unix 共用代码，不引入平台框架。
- 适配时可将散落或混在系统调用中的相同判断提取为共用函数。保留原有判断顺序、错误处理、超时和资源释放时序，不改造无关代码。
- 新依赖仅随需要它的 Windows 程序提供，不新增常驻服务、代理、外部控制端或平台开关。无法满足现有规则的能力标明未支持并说明原因。

例如[任务名额](../../apps/internal/node/slots.go)的锁由平台取得、交接和释放。`claimSlot` 统一决定如何领单。普通名额已满时，取得队列锁就只领队列任务，锁被占用就不领单，其他错误照常上报。

## 3. Windows 需要接替的系统操作

### 3.1 文件身份、占用和清理

[任务锁](../../apps/internal/node/slots.go)、[临时写入](../../apps/internal/tempwrite/tempwrite.go)、[缓存租约](../../apps/internal/gocache/gocache.go)和[归档锁](../../apps/internal/server/artifactgc.go)保留各自的持有者、共享范围及等待策略。

| 使用场景 | Windows 实现方向 | 必须保留的行为 |
| --- | --- | --- |
| `server.lock`、`runner.lock`、`spool.lock` | 复用 Windows 排他文件锁，区分锁争用和路径、权限、设备错误 | 同一 `data_dir` 只允许一个 Server，同一 `runtime` 只允许一个常驻领单进程。活跃 Team 的工作区不被清理或接管补传 |
| `*.team`、`queue.lock` 和 Intake 的临时目录标记 | 用 [CreateFile 共享模式](https://learn.microsoft.com/en-us/windows/win32/api/fileapi/nf-fileapi-createfilew)排斥其他写入和删除。通过 [Go 的显式继承句柄清单](https://go.dev/src/syscall/exec_windows.go)交给指定子进程 | 父进程退出后仍保有占用，最后一个持有者关闭才释放。仅文件存在不能证明有人在用。未知错误不能算空闲 |
| Git 缓存、Go 构建缓存、模型状态和产物引用 | 各自保留现有独占、共享与阻塞语义。对只在当前进程持有的区间锁评估 [LockFileEx](https://learn.microsoft.com/en-us/windows/win32/api/fileapi/nf-fileapi-lockfileex) | 多个 Team 可同时使用同一受管缓存。清理与活跃使用互斥。外部指定的缓存仍不接管。凭据更新和产物发布仍按原规则串行化 |
| 文件读取、替换及删除 | 只做原操作要求的检查。例如回收临时目录查归属，日志轮转查链接数，备份判定独立性时查卷。原先禁止跟随链接时也拒绝目录联接。按[已核验的句柄](https://learn.microsoft.com/en-us/windows/win32/api/fileapi/nf-fileapi-setfileinformationbyhandle)删除标记 | 清理不误删同名新文件。保留原来允许的 Git 对象硬链接。读者只能看到完整旧值或新值。替换失败保留原件 |

**交接方式。** Windows 不支持 Go 的 [ExtraFiles](https://pkg.go.dev/os/exec#Cmd)。[Runner 与 Team](../../apps/internal/node/node.go) 仍通过标准输入传现有任务。Windows 在本机启动时单独传递锁句柄值，Team 核对它与任务对应的文件一致并清除继续继承标志。只有所需句柄可以进入 Team，`runner.lock` 不能跟过去。传递失败、身份不符或子进程启动失败时不执行任务，关闭本端句柄，沿用现有失败及租约处理。

**清理顺序。** [回收器](../../apps/internal/node/reclaim.go)持有 `spool.lock` 清理其余内容，最后处理锁文件和空目录。Windows 需要处理持有句柄时删除受阻的情况。清理失败时保留下一轮可识别的现场，不能先释放占用再按旧路径盲删。临时目录和过期任务标记沿用各自的时间条件、归属与身份校验。计量按卷和文件身份去重，无法核实时保留未知状态。

### 3.2 进程生存期与取消

常驻 Runner 停止领单时，独立 Team 必须继续运行。`clickvibe-runner.exe` 仍启动自身的 `team` 子进程，在 Windows 上使用[独立进程组并脱离父控制台](https://learn.microsoft.com/en-us/windows/win32/procthread/process-creation-flags)。热升级按实际部署的启动方式验收。

- **命令回收。** 对 [Team 命令](../../apps/internal/team/exec.go)和 [Git 传输](../../apps/internal/gitexec/command.go)，取消、超时、撤权或管理进程崩溃时只终止本次命令及其全部后代。先实测 [Microsoft Execution Containers（MXC）](https://learn.microsoft.com/en-us/windows/apps/develop/mxc/architecture) 能否完整回收，不能只看等待是否结束。只在现有机制不能完整回收的路径补用 [Windows Job Object](https://learn.microsoft.com/en-us/windows/win32/procthread/job-objects)，先纳入管理再放行，失败不启动，后代不继承管理句柄。
- **结果与进展。** 被终止的工具可能返回 0。仍按取消原因、完整输出和检查证据判定结果。[看门狗](../../apps/internal/team/watchdog.go)用进程树活动判断静默期间的进展，保留原预算和超时语义。
- **崩溃恢复。** 沿用[会话记录](../../apps/internal/protocol/sessions.go)的格式。回收残留进程时，Windows 按进程号、[创建时间](https://learn.microsoft.com/en-us/windows/win32/api/processthreadsapi/nf-processthreadsapi-getprocesstimes)和命令归属确认身份，无法确认时不终止进程，保留现场。

### 3.3 模型、检查和文件写隔离

三端共用 [Team 授权规则](standalone-team.md)、[可写目录计算](../../apps/internal/team/memberenv.go)和[目录校验](../../apps/internal/team/fsbox.go)。[macOS](../../apps/internal/team/fsbox_darwin.go) 仍用 `sandbox-exec`，[Linux](../../apps/internal/team/fsbox_linux.go) 仍用 `bubblewrap`。Windows Runner 首选 [MXC 的 ProcessContainer](https://learn.microsoft.com/en-us/windows/apps/develop/mxc/platform-support)，Server 不依赖 MXC。实验中手工限制写权限仍允许跨角色删除，完整受限令牌又影响子进程管道，均不作为后备实现。

1. [模型、备用 Shell 和项目检查](../../apps/internal/team/execution.go)以及[成员副本内的 Git 操作](../../apps/internal/team/privategit.go)使用同一写入边界，子进程同样受限。每次只放行本次已有授权的工作区、临时目录、CLI 私有状态、产物与构建缓存。主仓、其他角色副本和复用的 Git 对象只读。工具端点变量不能增加可写目录。
2. Windows 在宿主侧验证真实目录和卷根，覆盖大小写别名、目录联接、重解析点及硬链接带来的误写。不能给整个用户目录或源仓递归授予写权限。隔离不成立时按现有路径让命令失败，保留阶段和原因，不转为无隔离执行。
3. [模型启动入口](../../apps/internal/team/execution.go)现有的 Codex 双向通信会检查被包装的命令参数。Windows 要保留这项判断。若隔离工具把命令序列化进策略，在 Windows 启动边界核对封装的实际命令与授权参数一致。只有确认走受控启动路径才能使用 Runner 托管模式。保留显式的只读和工作区限制。
4. 需要分别验证模型多轮标准输入、流式输出、标准错误、[本机工具](../../apps/internal/modeltools/tools.go)、原生会话记录和 Git 二进制管道。工具结果、退出码和原始字节交给原有解析与归档逻辑。通过一次本机工具调用不能证明真实模型通信已经兼容。

**命令识别。** Windows 在识别工具、会话、模型和私有目录时处理 `.exe`、`.cmd` 和大小写差异，不改写配置或放宽授权。保留参数数组与工作目录。验证批处理入口的空格、中文、引号和特殊字符，无法无损传参就明确失败。真实 Codex、Claude、Pi 的支持情况逐个记录。

**备用 Shell。** [`cv_exec`](../../apps/internal/team/tools.go) 沿用 `models.shell_fallback` 的授权范围和 `sh -c` 语义。仅调用该工具时才需要 Windows 版 `sh.exe`。在隔离内把命令原文作为 `-c` 后的单个参数传入。验证引号、管道和非零退出。缺少解释器时明确报错，不改用 PowerShell 或 `cmd.exe`。

**环境与凭据。** 保持现有凭据隔离，Windows 按环境变量名不区分大小写的规则完成过滤和覆盖。`CV_SERVER_TOKEN` 只在 Server 与 Runner 间共享，`CV_INTAKE_TOKEN` 只在 Server 与 Intake 间共享，`CV_ADMIN_PASSWORD` 仅供 Server。继续使用已有的 CLI 私有目录和认证更新流程，验证普通权限下[私有配置](../../apps/internal/team/clistate.go)与 [Intake 原生会话](../../apps/internal/intake/native_capture.go)能访问所需文件且不会误写宿主配置。不能靠开启全机开发者模式或扩大目录写权限解决链接问题。

Windows 会在进入容器后[重写部分环境变量](https://github.com/microsoft/mxc/blob/main/docs/schema.md#environment)。实验中 `TEMP` 被改到不存在的目录。在隔离内部恢复角色自己的 `TEMP`、`TMP` 和 `LOCALAPPDATA` 后实验通过。正式适配需保留 `TMPDIR` 及各工具已有缓存约定，不额外引入长期运行的进程。

### 3.4 本机路径、传输和平台命令

- 用原生路径规则检查[受管缓存](../../apps/internal/gocache/gocache.go)。从规范化的绝对路径逐级向上，到 `filepath.Dir(p) == p` 时停止。Windows 上 `C:\` 的父目录仍是自身。拒绝把卷根设为缓存或授予整卷写权限。
- 只在本地文件边界转换分隔符。Git 树路径、引用、[产物相对路径](../../apps/internal/server/exec_artifact.go)、清单和线上数据沿用原格式。[产物标记](../../apps/internal/protocol/artifact.go)、摘要和事件关联在收发两端一致，跨机定位项目不依赖本机盘符。
- 沿用 Git Smart HTTP、Runner 本地裸仓缓存、独立角色副本和增量 bundle。核对中文和长路径、同名大小写冲突、换行、可执行位及符号链接。无法准确检出时报告失败，不改名、不修改用户全局 Git 选项。保护路径和批准复用仍按每个候选相对其基线的真实 Git 变化判断。
- 保留 Git 的无交互、配置隔离以及私有副本的钩子限制。按工具的实际语义验证空设备路径。Windows 连接错误映射回原有网络错误分类，保持读重试和写入结果不明时先查事实的行为。

## 4. 热升级、离线续回与任务接管

| 场景 | 必须观察到的结果 |
| --- | --- |
| 常驻 Runner 热升级 | 只停止旧领单进程。原 Team 沿用领取权和工作区，继续续期、沟通、执行和交回。新进程复用 `runtime`，按活跃的 `*.team` 计算剩余容量。队列仍先占用独立的 `queue.lock`。前台 `-once` 不能证明常驻热升级 |
| 掉线后无人接手 | 租约过期后按[原规则续期](remote-runners.zh-CN.md)。原 Team 仍在、Server 保留领取权并确认可执行时，续期后继续原工作区。暂停、取消或条件变化时不得自行恢复 |
| 其他 Runner 已接手 | Server 仍优先分配普通待领任务。新 Team 依据工单、评论、Git、评审及 Server 已确认的 Worker 进度和已整合候选恢复，未传回的改动可能重做。Server 拒绝旧 Team 的业务写入，不重复评论、交付或合并。旧 Team 收到撤权后停止执行，按原协议补传允许归档的记录。本机文件锁不授予跨机交付权 |

[正常退出、周期清理与补传](../../apps/internal/node/sweep.go)继续走所用版本的既有流程。原 Team 持有 `spool.lock` 时，新进程不得删除其工作区。正常退出已确认归档时可按原规则回收。异常退出、旧进程未观察到退出、仍有待传事件、会话或未确认产物时保留恢复所需内容，由[补传](../../apps/internal/node/drain.go)和回收流程继续处理。

## 5. 四个程序的接入与发布

| 程序 | Windows 接入范围 | 真实入口要验证的失败路径 |
| --- | --- | --- |
| [Runner](../../apps/cmd/clickvibe-runner/main.go) | 复用现有 `Serve`、`Child`、`Execute` 和 Team。适配上述本机资源、进程、Git、模型及检查。继续报告原有容量、存储、诊断和执行进度 | 启动失败不能多领或误报成功。撤销或超时停止对应工具，不影响其他工单。无模型队列重验也必须实际执行项目检查 |
| [Server](../../apps/cmd/clickvibe-server/main.go) | 保留内嵌 Web、飞书、Local 与 GitHub 入口。适配 `server.lock`、Git 子进程、[附件读取](../../apps/internal/connector/materials.go)、产物引用锁、文件替换、SQLite 派生索引、[磁盘计量](../../apps/internal/server/storage_collect.go)及进程停止 | 用同一数据目录换端口启动第二个 Server 仍须失败。旧进程退出后新进程可用原地址接手，Team 能重连。文件被占用时不丢记录，交付响应丢失先查项目事实，避免重复发布 |
| [Intake](../../apps/cmd/clickvibe-intake/main.go) | 沿用 Server 授权的快照与附件接口。[模型进程](../../apps/internal/intake/model.go)需持有本次临时目录标记，验证实际 CLI 和启动脚本是否保留该句柄。原生会话采集、暂存、补传沿用原规则 | 父进程中断，活跃 CLI 目录不被清理。CLI 结束后可回收，待传原件仍可补交。缺少 Intake 不影响已建单的执行 |
| [Backup](../../apps/cmd/clickvibe-backup/main.go) | Server 与 Backup 共用 [CheckIndependent](../../apps/internal/backup/proofcheck.go)。Windows 用[卷 GUID](https://learn.microsoft.com/en-us/windows/win32/api/fileapi/nf-fileapi-getfinalpathnamebyhandlew)判断同卷，按路径与文件身份排除重叠。[恢复](../../apps/internal/backup/restore.go)保留清单、摘要、排除项和覆盖语义 | 有活跃租约时默认拒绝备份且不生成新清单。显式传入 [`-allow-active`](../../apps/internal/backup/run.go) 仅解除这项限制，快照可能不一致。同卷、嵌套、卷未知或证据不足时不得释放原件。验证损坏的只读对象替换、重叠恢复目标拒绝及恢复后 Git 的引用和完整性 |

**运行环境。** 首个实机目标为已登录的 Windows 11 x64、本地 NTFS、普通用户进程。Runner 在登录会话内可以后台运行，是否支持无人登录的服务需另行实测。在测试机的 SSH 会话中，隔离后的 Node.js 初始化失败，见 [Microsoft MXC #1465](https://github.com/microsoft/mxc/issues/1465)。这一限制不能推广到所有程序，也不能从一次桌面测试推出锁屏、注销或重启后仍能工作。试点不自动注册开机任务，不要求管理员运行。

**构建。** 沿用[现有构建入口](../../apps/build.sh)的 Web 构建、嵌入与版本注入逻辑，Windows 产物带 `.exe`。Windows 运行阶段无需执行 Unix 构建脚本。各程序只携带自身需要的依赖，原 macOS 和 Linux 包、启动命令及升级方式保持不变。

**停止与回退。** 首先验证独立控制台启动方式。对目标 Runner 或 Server 的专用控制台发送中断，走已有的 [Go 中断处理](https://pkg.go.dev/os/signal#hdr-Windows)和正常收尾流程。关闭整个会话、注销或强制结束进程属于中断恢复场景。Windows 新旧版本可分目录并存，待旧领单进程退出，再从新目录启动，保留配置和运行目录。旧 Team 结束前保留它在用的程序及依赖。需要回退时同样只切换相应进程，不回滚项目事实或覆盖已归档数据。

## 6. 分步交付与验收

试点使用独立测试实例和样例项目。按下表顺序先验证代表性场景，再覆盖同类调用方。热升级和接管的判定依据见第 4 节。

| 步骤 | 要达到的结果 | 判定依据 |
| --- | --- | --- |
| ① 启动正式 Runner | 在 Windows 测试机上原生启动 `clickvibe-runner.exe`，连接原有版本的测试 Server | 控制台显示心跳、版本和正确容量。重复启动不出现两个领单者。隔离接通前只验证空任务池 |
| ② 隔离内完成一张工单 | 用真实模型和 Git 完成领单、开发、独立评审、项目检查和候选交回。覆盖并发角色、本机工具和取消 | 角色及孙进程能写自己的工作区和临时目录，不能创建、覆盖或删除主仓和同伴文件。默认受管缓存能初始化、取得租约并按原规则回收。Git 候选、评审对象和检查证据一致 |
| ③ 热升级 | 在开发、等待回复和评审期间切换两个版本的常驻 Runner，另测 Server 重启 | 容量为 2 时，原 Team A 仍在，新 Runner 能领 B，满员后不能再领普通任务 C，队列仍可重验。A 能收到回复、日志连续、只交回一次。核对退出清理和断线补传 |
| ④ 跨机接管 | Windows 与 Ubuntu 或 Mac 互换新旧 Runner，覆盖过期无人接手、已接手、暂停和取消 | 分别在 Server 确认 Worker 进度和确认整合候选后断线。检查恢复起点，让旧机重连尝试交回，核对领取权和交付次数 |
| ⑤ 四程序原生运行 | 分别验证 Windows Server、Intake、Backup，再用 Windows 单机完成讨论、建单、执行、审批、交付、停机备份和独立恢复 | 核对附件、项目引用、审批记录、归档、恢复后的内容和 `git fsck --full --strict`。另用 Windows Server 对接未改动的 macOS 或 Linux Runner，验证混合部署 |

### 怎样验证三端规则一致、macOS 与 Linux 行为不变

按影响分批验证，同一基线和环境下复用已有对照。只改 Windows 专用文件时，验证 Windows 并确认其他平台未选入这些文件。提取共用逻辑、拆分系统调用或变更构建条件时，对照三端业务结果，并分别与 macOS、Linux 原有行为比较。

- 沿用真实入口、原断言和覆盖范围。按影响核对 macOS 的路径别名、Claude 临时目录和 `sandbox-exec`，以及 Linux 的 `bubblewrap`、进程组取消、升级和清理。Windows 使用等价的原生夹具。
- 复用[可写目录](../../apps/internal/team/fsbox_test.go)、[队列名额](../../apps/internal/node/queue_slot_test.go)、[替换 Runner](../../apps/internal/node/upgrade_test.go)、[热升级](../../apps/integration/hot_upgrade_test.go)、[租约过期](../../apps/integration/remote_delivery_test.go)和[新 Runner 恢复进度](../../apps/integration/devprogress_test.go)等用例。
- 按平台核对启动参数、环境、退出与错误语义、持久化和用户可见结果。差异在适配处修正。未实测的目标标为未验证，交叉编译和独立实验不能代替实机验收。

## 附录 A　前期实验与证据边界

**本附录记录移植前的独立实验。当时尚未在 Windows 端到端验收正式 Runner 的写隔离、热升级和跨机接管。**

基线为 `dev` 的 `cbfdf59d`，另在 `origin/dev` 的 `fc5fea02` 和 `3f3ce103` 快照复查。用 Go 1.27.4、`GOOS=windows GOARCH=amd64 CGO_ENABLED=0` 交叉编译。四个命令涉及的 245 个外部 Go 包均可编译。四个命令本身都失败，首批报错来自 `tempwrite`、`gitexec`、`gocache`、`backup` 的 Unix 文件锁、文件身份与进程组相关调用。后续还会遇到 [Windows 上主动拒绝启动的隔离入口](../../apps/internal/team/fsbox_other.go)和[缺失的进程活动采样](../../apps/internal/team/pgid_activity_other.go)。

实机为 Windows 11 x64，build 26200.10251、本地 NTFS、Windows PowerShell 5.1、Node 24.16.0。使用 `@microsoft/mxc-sdk@1.3.0` 中的 `wxc-exec.exe`，探测结果为 `base-container`，未启用宿主权限修改。临时目录使用任务占用标记、测试文件与离线新建的 Git 仓库，无真实项目、模型凭据或生产任务。对照实验在同一账号下移除测试进程的管理员权限，并确认中等完整性。它没有覆盖全新标准账号的安装流程。Git 和备份实验单独在有管理员权限的 SSH 环境中进行。实验结束已确认临时任务及目录均不存在。

### 同一份程序在两种 Windows 会话下的结果

| 场景 | 登录后的桌面 | SSH 后台 |
| --- | --- | --- |
| 普通任务、队列、临时目录的交接，另加标记清理 | 4/4 | 4/4 |
| 启动前中断、主动取消、最后一个管理句柄关闭 | 3/3 | 3/3 |
| 隔离中的 Go 程序分别扮演 Worker、Reviewer | 2/2 | 2/2 |
| 隔离中的 Node.js 分别扮演 Worker、Reviewer | 2/2 | 0/2，均为 `0xc0000142` |

按独立场景计数，桌面会话 11/11，SSH 后台 9/11。桌面测试通过一次无触发器的临时任务启动。SSH 中未隔离的 Node.js 能工作。这个差异与 [Microsoft MXC #1465](https://github.com/microsoft/mxc/issues/1465) 的非交互会话报告一致。尚未直接测试 Windows 服务、注销、锁屏、重启或其他 Windows 版本。

### 实际覆盖的行为

| 实验 | 实机观察 | 结论边界 |
| --- | --- | --- |
| 占用交接与清理 | 父进程退出后，子进程持有的普通任务、队列、临时目录标记均拒绝再占用及删除。退出后可重新取得，验证身份后可按句柄删除 | 三种标记使用同一实验子进程。尚未接入领取、租约或真实 Intake 模型 |
| Job 命令树 | 未加入 Job 时不启动工具。显式取消、关闭最后句柄两种情形均能确认启动进程和工具已退出 | 显式取消时两者均返回 42，关闭最后一个句柄时均返回 0。此实验与 MXC 隔离实验分开运行，尚未验证 MXC 的命令树回收能力 |
| 文件写隔离与本机工具 | 两个角色分别运行 Go 和 Node.js，各自再启动一层工具并捕获输出。两层均可写自己的工作区、临时目录与产物，能读主仓和同伴文件，创建、覆盖和删除均被拒。每个角色调用一次真实的 [ClickVibe 本机工具接口](../../apps/internal/modeltools/tools.go) 并核对返回值 | 目录和工具为样例，角色顺序执行。未验证真实模型 CLI、联网、共享缓存或所有可能的路径 |
| Git 对象交接 | 用 [MinGit 2.56.1.windows.2](https://github.com/git-for-windows/git/releases/tag/v2.56.1.windows.2) 验证含中文及空格的路径、克隆、独立提交、对象包导入和增量 bundle。缺基线时拒绝，补齐后严格校验，再读回候选引用和文件 | 直接调用 Git 对照 [Team](../../apps/internal/team/privategit.go)、[Runner](../../apps/internal/node/git.go)、[Server](../../apps/internal/server/exec_git.go) 的命令。没有经过 MXC、真实 Server 或 HTTP |
| 备份 CLI | 用 Go overlay 临时替换一处 Unix 卷判定后运行原命令入口。首轮写 3 个对象，第二轮写 1 个，校验和状态查询通过。恢复内容一致且排除了派生索引。有活跃租约时拒绝备份且不新增清单。另备份并恢复了上述 Git 仓库的 17 个文件，`git fsck --full --strict` 通过，两个引用和候选文件内容一致 | [卷 GUID](https://learn.microsoft.com/en-us/windows/win32/api/fileapi/nf-fileapi-getfinalpathnamebyhandlew) 实验实现另通过原有 `TestCheckIndependent`，覆盖同卷、同路径、嵌套与不存在的目录。未试两块独立卷或损坏对象替换 |

## 附录 B　复测独立实验

以下命令记录附录 A 的实验方法。独立实验源码单独保留，未随本文档提交。复测时需先将实验目录放入基线工作树的 `apps/integration/windowsnative/`，再从 `apps` 目录构建。

```sh
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go vet ./integration/windowsnative
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go test -c -trimpath -ldflags='-s -w' -o winprobe.exe ./integration/windowsnative
```

把程序放到 Windows x64 的空临时目录，确认当前进程的 `PATH` 包含 Node.js 和 [MXC SDK](https://github.com/microsoft/mxc) 中的 `wxc-exec.exe`。在普通权限的 Windows PowerShell 下执行。测试创建临时文件、子进程和仅监听本机的工具服务，不需要项目配置、真实账号凭据或已部署的 ClickVibe。

```powershell
.\winprobe.exe '-test.v' '-test.timeout=60s'
```

记录会话类型、系统版本、工具版本和各场景结果。在非交互会话里使用同一命令复测可直接观察 Node.js 初始化问题。保留失败结果以便比较后续版本。
