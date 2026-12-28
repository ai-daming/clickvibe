# ClickVibe 环境管理评审与 Issue 拆分建议

评审对象为[原设计](runner-environments.zh-CN.md)，代码固定在 [dev · b9dbce2f](https://github.com/ai-daming/clickvibe/commit/b9dbce2f154606f188dd07d86d92e48f47a01945)。本文是评审建议，尚未确认的取舍单列。下文编号仅供讨论，没有在 GitHub 建单。

## 1. 结论

**首版要解决的是让客户从空白机器走完首单，并且整个过程不碰无关的私人目录。** 当前从领取到交付的主流程已有实现。断点集中在第一次启动之前，以及每次任务把仓库声明转换为安全、可用的工具环境时。

上一稿过早把“第一次知道项目用什么”扩展成了另一条完整的分布式分析流程。建议保留按入口生成清单、在 Runner 使用 AI 补充判断、按需准备和证据校正，先去掉为它专门设计的任务派发、存储和重算机制。

有两件事不能跟着简化掉。

- **读取隔离独立于工具是否齐全。** 预装 Go 只能减少一种搜索诱因。即使工具齐全，模型、仓库脚本或 CLI 仍有机会访问私人目录。现有两种平台都明确允许大量外部读取。截图证明有访问请求，无法单凭截图确定是哪个子进程、哪条命令或具体读到了什么。
- **缺工具不能被当作业务失败。** 现有普通任务报错可转入等待人工处理，队首重验报错还可能消耗次数并退出队列。仅在模型提示词里加安装指南，无法守住这个边界。

## 2. 对照当前代码

下表“已有”仅表示能找到实现。首单能否实际完成、客户系统是否静默仍需独立验证。

| 客户操作或执行阶段 | 现有代码与可复用能力 | 缺口和建议归属 |
|---|---|---|
| 下载与安装 | [构建入口](https://github.com/ai-daming/clickvibe/blob/b9dbce2f154606f188dd07d86d92e48f47a01945/apps/build.sh#L5-L40)把 Web 编进 Server，构建 Server、Runner、Intake、Backup。[手册](https://github.com/ai-daming/clickvibe/blob/b9dbce2f154606f188dd07d86d92e48f47a01945/apps/README.md)已有预编译用法 | 构建产物与可在空机完成初始化的安装体验有距离。缺基础工具供应、系统能力检查、启动与恢复。I09 |
| 登录、启动服务 | [Server 主程序](https://github.com/ai-daming/clickvibe/blob/b9dbce2f154606f188dd07d86d92e48f47a01945/apps/cmd/clickvibe-server/main.go#L74-L168)校验凭据和标签策略。[Runner 配置](https://github.com/ai-daming/clickvibe/blob/b9dbce2f154606f188dd07d86d92e48f47a01945/apps/internal/node/node.go#L65-L114)要求三种角色有命令 | 校验命令存在于配置不证明 CLI 能登录和调用工具。缺首次授权、服务身份配置、诊断。I10 |
| 导入第一个项目 | [仓库校验](https://github.com/ai-daming/clickvibe/blob/b9dbce2f154606f188dd07d86d92e48f47a01945/apps/cmd/clickvibe-server/config.go#L25-L58)、[首次登记](https://github.com/ai-daming/clickvibe/blob/b9dbce2f154606f188dd07d86d92e48f47a01945/apps/internal/server/enroll.go#L36-L51)、[接管条件](https://github.com/ai-daming/clickvibe/blob/b9dbce2f154606f188dd07d86d92e48f47a01945/apps/internal/server/project.go#L304-L324)均有实现。[零项目启动会失败](https://github.com/ai-daming/clickvibe/blob/b9dbce2f154606f188dd07d86d92e48f47a01945/apps/internal/server/server.go#L187-L189) | 启动前要有真实仓库和配置。安装入口复用 Server 逻辑导入，预览历史单范围，不能把起点放在启动后的控制台。I11 |
| 识别检查要求 | [Project 与 Job](https://github.com/ai-daming/clickvibe/blob/b9dbce2f154606f188dd07d86d92e48f47a01945/apps/internal/protocol/types.go#L182-L199)已有有序命令、目标分支、接管及审批设置，[准备 Job](https://github.com/ai-daming/clickvibe/blob/b9dbce2f154606f188dd07d86d92e48f47a01945/apps/internal/server/server.go#L847-L892)有基线、候选和需求版本 | 没有按入口解析工具、约束与来源的实现。I05 |
| 读取源码 | [固定提交读取](https://github.com/ai-daming/clickvibe/blob/b9dbce2f154606f188dd07d86d92e48f47a01945/apps/internal/server/source.go#L17-L45)已有列文件、搜索和分段读取能力，但文本会截断。[执行 Git](https://github.com/ai-daming/clickvibe/blob/b9dbce2f154606f188dd07d86d92e48f47a01945/apps/internal/server/exec_git.go#L26-L50)要求领取权 | 静态提取复用固定 Git 对象，锁文件读取原件。需要跨文件理解时，由已有 Team 在领取后看自己的副本。I05、I06 |
| 工具与任务环境 | [成员环境](https://github.com/ai-daming/clickvibe/blob/b9dbce2f154606f188dd07d86d92e48f47a01945/apps/internal/team/memberenv.go#L20-L34)已有临时目录、产物和 Go 缓存。[模型](https://github.com/ai-daming/clickvibe/blob/b9dbce2f154606f188dd07d86d92e48f47a01945/apps/internal/team/execution.go#L38-L69)、[Shell](https://github.com/ai-daming/clickvibe/blob/b9dbce2f154606f188dd07d86d92e48f47a01945/apps/internal/team/exec_evidence.go#L158-L171)、[检查](https://github.com/ai-daming/clickvibe/blob/b9dbce2f154606f188dd07d86d92e48f47a01945/apps/internal/team/check_evidence.go#L523-L543)分别组装路径 | [普通执行](https://github.com/ai-daming/clickvibe/blob/b9dbce2f154606f188dd07d86d92e48f47a01945/apps/internal/team/exec.go#L395-L409)与[检查环境](https://github.com/ai-daming/clickvibe/blob/b9dbce2f154606f188dd07d86d92e48f47a01945/apps/internal/team/check_env.go#L76-L92)仍继承宿主变量。缺定点查找、版本供应、私有 HOME 和统一注入。I01、I04、I06 |
| 本机文件访问 | [macOS](https://github.com/ai-daming/clickvibe/blob/b9dbce2f154606f188dd07d86d92e48f47a01945/apps/internal/team/fsbox_darwin.go#L16-L40)默认允许读取，[Linux](https://github.com/ai-daming/clickvibe/blob/b9dbce2f154606f188dd07d86d92e48f47a01945/apps/internal/team/fsbox_linux.go#L13-L35)只读挂入宿主根。[公共测试](https://github.com/ai-daming/clickvibe/blob/b9dbce2f154606f188dd07d86d92e48f47a01945/apps/internal/team/fsbox_test.go#L190-L195)甚至要求树外文件可读 | [CLI 状态](https://github.com/ai-daming/clickvibe/blob/b9dbce2f154606f188dd07d86d92e48f47a01945/apps/internal/team/clistate.go#L12-L65)还有指向个人配置、插件和 hooks 的链接。必须同时处理文件可见范围、间接链接和现有兼容测试。I01–I03 |
| 主动领取与合并队列 | [Runner 请求](https://github.com/ai-daming/clickvibe/blob/b9dbce2f154606f188dd07d86d92e48f47a01945/apps/internal/node/client.go#L271-L274)没有能力请求体。[Server 领取](https://github.com/ai-daming/clickvibe/blob/b9dbce2f154606f188dd07d86d92e48f47a01945/apps/internal/server/http.go#L76-L88)返回 Job 或 204。已有[普通准入](https://github.com/ai-daming/clickvibe/blob/b9dbce2f154606f188dd07d86d92e48f47a01945/apps/internal/server/claim.go#L394-L410)和[队列准入](https://github.com/ai-daming/clickvibe/blob/b9dbce2f154606f188dd07d86d92e48f47a01945/apps/internal/server/mergeturn.go#L278-L304) | 有多机竞争和租约，缺对本轮必需工具的判断。过期接手和队首重验不能漏掉。I07 |
| 运行、异常与恢复 | [Runner 执行](https://github.com/ai-daming/clickvibe/blob/b9dbce2f154606f188dd07d86d92e48f47a01945/apps/internal/node/node.go#L424-L469)准备 Git 后调用 Team，错误可能归为 failed。[普通结算](https://github.com/ai-daming/clickvibe/blob/b9dbce2f154606f188dd07d86d92e48f47a01945/apps/internal/server/delivery.go#L303-L328)会设置 needs_input，[队列结算](https://github.com/ai-daming/clickvibe/blob/b9dbce2f154606f188dd07d86d92e48f47a01945/apps/internal/server/mergeturn.go#L486-L499)会计次或退出 | 可证实的环境前提缺失需要单独处理，不能用退出码猜测。I08 |
| 查看进度 | [RunnerSnapshot](https://github.com/ai-daming/clickvibe/blob/b9dbce2f154606f188dd07d86d92e48f47a01945/apps/internal/protocol/status.go#L9-L21)已有身份、容量、活跃数和版本。最新合入的[运行态页面](https://github.com/ai-daming/clickvibe/blob/b9dbce2f154606f188dd07d86d92e48f47a01945/apps/web/src/components/ops/OpsRuntime.tsx#L253-L275)已经按 Runner 展示 Team | 缺本次检查正在准备什么、卡在哪里、如何继续。沿用现有运行态与工单详情。I07、I08 |
| 安装项目依赖、验收、交付 | [有序 checks](https://github.com/ai-daming/clickvibe/blob/b9dbce2f154606f188dd07d86d92e48f47a01945/apps/internal/team/exec.go#L930-L979)在同一副本逐项执行、记证据、遇错停止。[正式评审](https://github.com/ai-daming/clickvibe/blob/b9dbce2f154606f188dd07d86d92e48f47a01945/apps/internal/team/review_run.go#L100)、[队列重验](https://github.com/ai-daming/clickvibe/blob/b9dbce2f154606f188dd07d86d92e48f47a01945/apps/internal/team/queueverify.go#L127)共用入口。[交付](https://github.com/ai-daming/clickvibe/blob/b9dbce2f154606f188dd07d86d92e48f47a01945/apps/internal/server/delivery.go)管理后续事实 | 复用执行顺序，提供正确工具。已有项目不自动增删 checks。独立评审、托管检查、人工批准、合入及关单不重做 |

### 现有 Issue 的边界

核对了开放 Issue、开放 PR 和上述提交。状态与代码可能不同，以下按实际覆盖范围划分。

- [#805](https://github.com/ai-daming/clickvibe/issues/805)负责任务私有缓存归属与及时回收。与 I01 共用路径计算，不再开缓存清理单。它明确不负责跨任务工具发行包复用。I01 实施前核对其合入状态，两个改动避免并行改三处相同入口。
- [#797](https://github.com/ai-daming/clickvibe/issues/797)仍显示开放，但 [Claude 短临时目录](https://github.com/ai-daming/clickvibe/blob/b9dbce2f154606f188dd07d86d92e48f47a01945/apps/internal/team/claude_tmp_darwin.go#L13)及[调用点](https://github.com/ai-daming/clickvibe/blob/b9dbce2f154606f188dd07d86d92e48f47a01945/apps/internal/team/execution.go#L38-L50)已在 dev。保留并回归，不能据此宣称已限制读取或已通过实机验收。
- [#689](https://github.com/ai-daming/clickvibe/issues/689)及 [#801](https://github.com/ai-daming/clickvibe/issues/801)、[#802](https://github.com/ai-daming/clickvibe/issues/802)、[#803](https://github.com/ai-daming/clickvibe/issues/803)负责不同阶段的成果保存和换机续作。环境机制不复制这套工作，也不能假定尚未交接的本地修改能无损迁移。
- [#643](https://github.com/ai-daming/clickvibe/issues/643)负责存储趋势与回收预览。本次仅需安装所需空间、失败原因和可继续操作。未发现开放单覆盖完整的首次安装、工具供应或双平台读取隔离。

## 3. 哪些设计应该收缩

| 原稿提案 | 首版建议 | 代价或重新考虑的条件 |
|---|---|---|
| 领单前分发独立 AI 分析任务，另给读源码权限、有效期和接手机制 | **暂缓。** 导入和基线变化时先读确定声明。领单后由现有 Lead 根据实际任务和源码补充，程序复核后提供工具。维持 Server 不调模型 | 复杂脚本可能在领单后才发现依赖，会占用本轮时间。若大量任务因此无法选机，再评估前置分析 |
| 对全仓生成长期依赖图、文件级增量失效与自动学习 | **简化。** 对当前检查入口生成派生清单，复用键包括提交、检查及明确约束。输入改变就重算有关入口。执行证据仅用于对应版本和条件 | 接受少量重复解析。实际测到成本后再加索引。推断不能自动变成永久项目要求 |
| 全量机器清单、能力中心、预热与多机优化 | **只保留本次能否领单的判断。** 利用现有主动请求和短小的准备提示。无任务不下载，状态快照只作展示 | 同一工具可能在不同机器各准备一次。避免首版引入负责协调安装的常驻服务 |
| 自动截获任意 Shell 命令、会话热切换、重放失败脚本 | **删除透明截获承诺。** 已知工具在执行前准备，未知工具走受控补充，在安全边界重新启动下一次命令 | 运行中的子进程不会凭空获得新环境。发生过写入的步骤必须先核实结果 |
| 单独的依赖安装流水线、环境审批、环境后台 | **复用现有检查、项目约定和运行态。** 工具只解决可执行条件。仓库脚本由获准的项目入口在副本执行 | 导入时须让客户看懂推荐命令和范围，不擅自接管全部 CI |
| 企业镜像管理、离线导入向导、第三方工具插件、跨机拆开同轮检查、完整运维仪表盘 | **推迟。** 先覆盖联网新机、支持清单和明确指定的企业工具路径。按需给出离线或平台不兼容提示 | 若首批客户有强制内网或离线要求，须调整范围。单轮要求互斥平台时不能冒充已满足 |

**具体例子。** MamaMate 的 Java 单测能从项目声明确定 JDK 和 Wrapper。若静态解析没有看懂 Gradle 间接调用的字体脚本，先显示该资源步骤待核实。已有 Team 可在领单后沿调用链确认 Python 与字体，Runner 准备支持的工具并在正式检查前验证。相比另建预分析任务，差别是首次发现间接依赖的时间。不能因此漏掉字体、自动放过失败或要求所有项目安装 Python。

### 首版的最短执行路径

1. 安装器在启动 Server 前导入真实项目。客户确认本地检查与接管范围。静态解析只读所需文件，给出有依据的工具要求。分支更新后，在新的固定提交上重新判断。
2. Runner 轮询时，已知硬要求缺失就只准备需要的工具，再回来领单。工具准备失败回到同一项目显示原因，不创建虚构工单。准备提示不允许执行项目代码。
3. 领单后使用当前 Git 副本。已有 Team 补充理解动态调用，Runner 在实际执行边界里复测。项目依赖用约定的入口准备。正式检查、评审和队列重验分别保留候选证据。队列没有模型，使用候选上已核实的条件并重查合成版本，出现新缺口不能依赖 Lead 在线解围。
4. 合入后由现有 Server 核实交付事实。环境层无权宣告单子完成，也无权改变审批结论。

## 4. 建议拆成 11 张可独立验收的 Issue

以下为拆分草案，列出目标、直接依赖、实现边界和独立 Reviewer 应观察的成功与失败结果。共用的事实依据见第 2 节。暂用 I01 等本地编号。正式建单时按[项目契约](https://github.com/ai-daming/clickvibe/blob/b9dbce2f154606f188dd07d86d92e48f47a01945/docs/issue-contract.md)逐单展开，各单只引用直接依赖的真实编号。

**共同边界。** Server 是项目主仓库唯一写入者，不执行仓库脚本、不调用模型。Runner 主动请求工作。工具准备不改变验收范围、候选有效性或审批。实际执行保留原有证据。外部读写有界，失败指出阶段和脱敏原因，写入回执不明先核实。下列单均沿用这些约束，不增加交付门禁。

| 工作 | 可独立开始 | 后续依赖 |
|---|---|---|
| 本机使用边界 | I01 统一任务环境 | I02 macOS、I03 Ubuntu 分别依赖 I01 |
| 项目工具 | I04 提供发行包、I05 识别要求 | I06 命令注入依赖 I01、I04、I05。之后依次是 I07 领单准备、I08 恢复 |
| 安装接入 | I04 完成后可做 I09 空机启动 | I10 授权依赖 I09、I01。I11 导入与交付依赖 I10、I08、I02、I03 |

### 第一组 · 先解决客户电脑上的读取问题

#### I01　统一任务的 HOME、工具路径和 CLI 配置来源

**可独立开始。** 复用成员目录、受管缓存和现有检查凭据隔离。让模型、备用模型、Shell、正式检查和私有 Git 都能声明必要的读取与写入位置。保留角色权限差异，衔接 #805。明确登记的模型身份可继续使用，不能把个人目录整棵链接进来。

- [ ] 在真实角色命令和检查中对照 HOME、PATH、临时目录、认证刷新和 Git 对象，成员互不串用，检查得不到管理与模型凭据。
- [ ] 个人插件、hooks 或越界链接不会自动进入任务。必要认证缺失时指向重新授权，不能退回搜索用户目录。此单独立合入尚不能宣称阻止绝对路径读取。

#### I02　限制 macOS 上受管任务可读取的文件

**依赖 I01。** 沿用 macOS 沙箱入口，覆盖子进程、私有 Git、模型原生工具、Shell 和检查。对系统运行库、受管发行包和仓库对象按需放行。保留原写入限制与 Claude 短路径。

- [ ] 在专用 Mac 测试账号以服务方式运行，覆盖 Go 已准备、缺失及下载失败。能执行 Git、编译和目标测试，Music、iCloud、OneDrive 和其他应用测试数据未被读取，正常流程无无关权限提示。
- [ ] 用父目录枚举、绝对路径、链接和子进程尝试越界，观察系统访问记录与弹窗，不能只看命令退出码。隔离建立失败不得在宿主直接运行。

#### I03　限制 Ubuntu 上受管任务可见的宿主目录

**依赖 I01。** 沿用 bubblewrap，移除宿主根目录的整体可见性。I02 与 I03 分平台合并，各自保留写入测试。公共测试把原有“树外可读”区分为指定资源允许读取、无关资源拒绝读取，过渡期不削弱另一平台的断言。

- [ ] 实测 Git 共享对象、运行库、证书、编译、临时目录和检查仍可用，任务读不到其他用户资料、项目及成员副本。
- [ ] 缺少隔离组件或系统禁止运行时，提示具体前提和恢复办法。符号链接、宿主路径和子进程无法绕过限制。

### 第二组 · 把项目要求转成真实可用的工具

#### I04　按版本和平台准备私有工具包

**可独立开始。** 安装器与 Runner 共用下载、校验、发布和功能探测。输入为工具、版本约束和平台。输出为已验证的具体版本与目录，或可解释的缺口。首批用 Node/npm、Go、JDK、Python 和 pnpm 验证，两平台按实际可提供的发行物声明支持。基础工具走同一逻辑或随包提供。项目脚本、全局安装和服务授权均不在此单。

- [ ] 空 PATH、版本过低、只有 JRE 时能按支持范围提供正确版本。复测真实可执行能力，多个版本并存，同机并发只发布一次，不修改全局配置。
- [ ] 校验错误、下载中断、平台无发行物或空间不足不产生可用假象。恢复后可复用完整版本，活动版本不被覆盖。记录发行来源、许可与平台验证缺口。

#### I05　从固定提交和检查命令生成有依据的环境清单

**可独立开始。** 复用 Project、Git 快照和有序检查。每条列出入口、作用目录、条件、版本要求、来源和未知项。导入建议与已经生效的检查分开。只读普通 Git 文件，不执行仓库脚本，不新建分析任务。已有 checks 配置保持兼容。

- [ ] 对照[ClickVibe 清单](runner-environment-clickvibe.zh-CN.md)识别 Web 的 npm 与 Go 模块差异。对照[MamaMate 清单](runner-environment-mamamate.zh-CN.md)区分 Java、Dashboard、浏览器和助手打包。显式平台约束不能扩散到无关检查。
- [ ] 长锁文件按原始内容处理，冲突和动态调用保留待核实项。基线、候选或检查变化后更新适用项，不能用旧候选要求阻塞别的单。未确定项不能单独淘汰机器。

#### I06　为实际命令选择工具，支持领单后补充依赖

**依赖 I01、I04、I05。** Runner 使用同一解析结果构造不同角色与检查的执行环境。沿用 Team 读取副本、调用工具和记录证据的能力。Lead 可提出缺口，程序按项目范围和受支持来源核实。已知命令选择真实可执行文件，CLI 自身运行时与项目运行时分开。项目安装命令沿用已有检查，不重复插入。

- [ ] 从服务启动时 PATH 无 Go 的情形开始，模型、Shell、正式评审和队首重验能调用一致版本。同一项目的不同入口可运行不同 Node 版本。已启动的进程只在安全边界切换。
- [ ] MamaMate 通过实际调用关系补充 Python 和字体，验证目标测试确实运行。若依赖无法提供，标出对应命令与原因。退出码 127、测试断言失败或模型猜测不能触发任意安装或重放。

#### I07　在签发普通和队列租约前处理已知缺项

**依赖 I06。** 只扩展现有轮询与返回语义。Runner 请求携带本次可用的受管工具与平台信息，Server 结合固定版本的确定要求决定是否派单。缺项时先找其他可运行工作，必要时只回传准备提示。提示不含工单正文或源码。准备完成后重新竞争。无长期能力库，不用历史心跳授权。

- [ ] 唯一 Runner 可以从完全没有工具走到自动准备再领取。下载时无 Issue 租约、Team 占用或队列锁。另一台可用机器可以先领，迟到的准备结果不会重复开工。确定不兼容时展示原因。
- [ ] 普通工作在准入前判断。队列先核实外部回执，在重派计次与写入重验状态前判断，保持原顺序与过期接手语义。缺项不扣次数，不阻断已发生的交付对账。
- [ ] 新旧端协商后才启用，不能以旧 Server 忽略请求体的成功响应推断已生效。启用后的已知要求不能被旧 Runner 静默绕过。原有活动租约可收尾。

#### I08　领单后区分环境缺项与代码失败，并从原页面恢复

**依赖 I07。** 沿用原工单、租约、结果和运行态，增加可核验的原因与恢复动作。执行前工具消失、候选新增依赖、实际合成版本改变要求都要复核。仅对已证实的环境问题调整相应结算，不给模型新增跳过检查权限。

- [ ] 单机断网、私有源拒绝访问、唯一机器不满足平台要求时能看到影响的检查、已尝试动作、下一步由谁完成。条件变更后复测，不反复提示或重复领取同一缺项。
- [ ] 未开工的错派安全解除，队首仍在原位置。已开工先核对保存的成果，无法确认交接时保留原现场并明确提示。旧租约回传不影响新持有者。真实失败和已执行步骤的证据仍可查。
- [ ] 从新版运行态与原工单即可区分准备中、条件阻塞、实际检查失败及交付结果。无需另建环境后台。

### 第三组 · 新客户装完就能接入项目

#### I09　让成品包在空白 macOS 和 Ubuntu 上启动

**依赖 I04。** 复用现有预编译构建，提供不依赖 Git、开发语言或外部包管理器才能启动的首次入口。处理版本与架构、私有 Git/HTTPS、按需 gh、所选 CLI 运行时、工作目录和隔离自检。新机路径优先。暂不另建常驻安装服务或企业镜像后台。

- [ ] 两个平台分别从无账号、无缓存的系统启动，能到达授权步骤。界面说明安装位置、下载量和系统前提。Ubuntu 无桌面时也可操作。
- [ ] 不兼容系统、缺失隔离、网络断开和空间不足时能中断并继续。仅系统确需时说明授权，不自动提权、不要求先安装 Go 或 Node。

#### I10　引导完成仓库、模型和服务身份配置

**依赖 I09、I01。** 复用现有 Server 和 Runner 配置、三角色命令及独立凭据规则。首次选择可支持的模型登录方式，完成 Git 与 GitHub API 的分开验证。无须启用 Intake。此步不依赖已运行的 Server，实际团队工具连通性留到启动后验证。

- [ ] 在新账号下完成授权和配置生成，无须手改 JSON、复制内部服务令牌或修改全局 Git。模型认证在受管身份下可用，重启可复用。
- [ ] 登录取消、模型不可用、API 可读但 Git 失败或无法确认写权限时显示实际边界。不能用试推、关单或调用真实业务任务测试权限，不把服务凭据传进检查。

#### I11　导入首个仓库并从控制台交付第一张工单

**依赖 I10、I08、I02、I03。** 首次入口使用 Server 的仓库初始化和校验逻辑，确认分支、接管标签、建议检查和审批规则后启动同机服务。复用原有 Issue、PR、队列、审批和交付路径。此单实现最后的接入和串联，前置单各自完成其能力，不再单开一张“集成所有模块”的开发单。

- [ ] 已有历史带标单时准确预览范围，只试一单时能使用独立标签。没有待办时给出建单入口。重开向导不会重复建库、重置接管边界或启动第二个写入者。
- [ ] 两个平台分别用独立测试仓库，从下载成品到实际完成首单。客户可在工单打开验收证据、PR、目标分支提交和关单结果。重启后第二单复用工具。没有无关文件授权提示。
- [ ] 导入中断、角色工具不可用、托管检查失败、候选变化、写入回执丢失均能给出可信进度，不跳检查、不重复合入、不误报交付。未取得真实平台或渠道证据时列出未验收项。

## 5. 建议先做什么

1. **先修直接影响信任的 I01，随后 I02、I03 分平台验证。** 首个可观察结果是旧项目不必等安装器完成，就能验证隐私边界。若 #805 先合入，直接复用其缓存处理。
2. **I04 和 I05 可分别开始。** I04 就绪后 I09 可以并行推进。I06 接入执行后，先验证 ClickVibe 的 Web 与 Go、MamaMate 的 Java 与前端，再处理 I07 和 I08 的领取与恢复。I10 只依赖基础安装与身份路径。
3. **I11 用真实首单收尾。** 两平台各走一遍空机流程，另用两份项目清单验证多入口差异。单机 Mac 无法执行明确要求 Linux x64 的打包时，应准确说明阻塞，不能为了演示成功删掉该检查。

这 11 项按可独立验收的改动划分。已知缺项的普通准入和队列准入放在同一单，避免一个入口接受了新契约，另一个入口仍然绕过。授权、发行物覆盖和实际系统访问行为需要在实施中验证。本轮未运行程序、安装工具、改配置、创建工单或改变仓库分支。
