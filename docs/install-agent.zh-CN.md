# 让 Agent 安装 ClickVibe

[English](install-agent.md) · [人工安装指南](install.zh-CN.md) · [Manual installation](install.md)

可以把下面这段话连同本文件的链接发给安装 Agent。若已有 Server，在请求中说明只接入 Runner 和目标主机即可。请通过安全输入提供凭据。

> 请按这份指南在当前机器安装 ClickVibe。先检查已有环境，保留现有服务和数据。首次试用请用独立的本地样例项目，启动后验证控制台和 Runner。告诉我怎样访问、停止和再次启动。运行真实模型工单前先核对我授权的范围。

## 确认要装什么

从用户要求、现有配置和运行状态确定本机角色。把本文件与[同一版本的安装指南](install.zh-CN.md)一起读取。若只收到本文件的 URL，用该 URL 所在目录解析相对链接。执行对应平台的命令，配置以同版示例为准。

| 用户目标 | 执行范围 | 完成依据 |
| --- | --- | --- |
| 首次单机试用 | 新建独立目录和 `demo` 仓库。安装 Server、Runner、离线 Backup。要通过控制台讨论建单时加 Intake | 控制台能登录，项目可见，预期 Runner 在线。启用 Intake 时核对其健康状态 |
| 已有 Server，增加执行机器 | 只安装 Runner 和本机所需工具。保留 Server 上的仓库和配置 | 从新机器验证连接，确认控制台出现正确的节点名称、版本和容量 |
| 机器只负责托管项目 | 安装 Server 和 Backup，按需加 Intake。确定由哪台已有或新 Runner 执行 | 验证 Server 和已配置的进程。没有 Runner 时明确说明暂时不能执行工单 |
| 用户另要求跑通首单 | 在获准项目上使用指定的模型和额度，按现有评审、检查与批准流程执行 | 工单完成，Server 上的目标分支包含预期内容 |

不要把接入现有项目当作初始化样例。若实际要求是替换运行版本或迁移数据，先按[迁移指南](migration-remote-runners.zh-CN.md)核对范围和回退办法。只在目标机器、部署角色、实际写入范围或凭据无法从现有授权确定时，请用户补充必要信息。

## 执行安装

1. **先检查现状。** 在每台获准机器上确认系统、CPU、当前账号、可用空间、已安装程序、Git、模型 CLI、项目检查工具和端口。Unix 用 `uname -s -m`，Windows 用 `Get-CimInstance Win32_OperatingSystem | Select-Object Caption,OSArchitecture` 并确认登录会话。检查目标目录、已有进程和服务的归属。不要把已有实例的健康响应当成本次启动成功。只记录必要的非敏感字段。
2. **选定版本。** 从[安装方式](install.zh-CN.md#先选安装方式)选对应架构的发布文件并校验，或对各目标使用同一源码提交。[构建入口](../apps/build.sh)负责 Web 嵌入，并产出全部五个程序。v1.37.0 的正式下载含三个平台（Linux x64、Mac arm64、Windows x64）的四程序及各平台校验文件；`clickvibe-init` 尚未随任何版本发布，需从同一 `dev` 提交构建；若发布者提供已含它的成品包，则按同一校验清单核对后直接使用，无需构建（见[下载并安装成品包](install.zh-CN.md#下载并安装成品包无需构建)）。Windows 上从已打开的桌面终端在安装根目录运行 `clickvibe-init.exe`（PowerShell 用 `.\bin\clickvibe-init.exe`，cmd 用 `bin\clickvibe-init.exe`），不要双击。记录版本、来源和校验结果。已有可用版本直接复用，避免覆盖正在运行的文件。
3. **按角色补依赖。** Server 要能访问本地 Git 仓库。Runner 和 Intake 分别在运行账号下检查[模型 CLI](install.zh-CN.md#准备模型-cli)及登录状态。只给 Runner 准备下表的写隔离和项目检查工具。隔离检查失败时先排障，保持隔离开启。

| Runner 平台 | 预检和处理 |
| --- | --- |
| [Linux](install.zh-CN.md#linux) | 用普通用户执行指南中的 `/usr/bin/bwrap` 探测，检查退出码。Ubuntu 上失败时查看 [AppArmor 排障](operations.zh-CN.md) |
| [macOS](install.zh-CN.md#macos) | 确认 Git 和 `/usr/bin/sandbox-exec` 可用，核对 Apple 芯片或 Intel 架构 |
| [Windows](install.zh-CN.md#windows) | Windows 11 x64、普通用户登录桌面、本地 NTFS。确认 `Get-Command wxc-exec.exe` 能找到 MXC x64 程序。若 CLI 批处理入口无法保真传参，改用原生程序。只通过 SSH 登录时，不把桌面运行记为已验收 |

4. **生成或复用配置。** 按[项目配置](install.zh-CN.md#配置本地项目)在新目录中复制所需示例，使用绝对路径和 UTF-8 无 BOM 的 JSON。已存在的配置只改用户要求的字段，修改前保留可回退副本。重新执行时先核实路径和项目身份，避免重复初始化。
   - [Server](../apps/examples/server.json) 独占项目写入。确认仓库、目标分支、Git 身份、检查命令及审批策略。样例保留 `manual: false`。用户要求每次合入都由人批准时，设为 `manual: true`。`data_dir` 放在项目之外。
   - [Runner](../apps/examples/runner.json) 使用独立的本机 `runtime`、可辨认的 `name` 和正确的 `server`。保留三个角色的完整模型参数。使用 [Pi 示例](../apps/examples/runner-pi.json)时核对实际授权的供应商和模型。
   - [Intake](../apps/examples/intake.json) 的监听地址与 Server 的 `intake.url` 对应，`server` 指回 Server。未启用时省略配置块、进程和令牌。
5. **连接并启动。** 单机使用回环地址。跨机按[远端 Runner](install.zh-CN.md#跨机部署)设置已有 HTTPS 入口或获准的 SSH 隧道，先从 Runner 端验证转发后的 `/healthz`。只给 Runner 提供执行令牌，仓库仍由 Server 管理。按[启动步骤](install.zh-CN.md#启动)启动本机所需进程，记录运行目录和停止方式。Backup 只在离线操作时运行。

### 凭据与交互

使用已授权的密钥管理工具或让用户在本机隐藏输入框中填写。`CV_ADMIN_PASSWORD` 只给 Server，`CV_SERVER_TOKEN` 仅在 Server 和 Runner 间共享，`CV_INTAKE_TOKEN` 仅在 Server 和 Intake 间共享。三者互不相同。避免继承其他进程的凭据，不把实际值写入 JSON、命令参数、聊天或日志。若模型需要浏览器登录，让用户在对应账号中完成登录，随后检查登录状态。不要复制个人登录目录到其他机器。

## 验收和交接

- **本机服务**。按实际配置请求 `/healthz`。默认 Server 为 `http://127.0.0.1:8787/healthz`，Intake 为 `http://127.0.0.1:8788/healthz`，预期返回 `ok`。确认控制台能登录，项目和目标分支正确。
- **执行节点**。通过「运行态」或获准的 `GET /api/status` 核对 `runners` 中目标节点的 `name`、`online`、`version` 和 `capacity`。跨机时同时核对实际访问地址。心跳通过只能证明已连接。
- **真实交付**。只有授权包含模型消耗和样例写入时才执行[首单验证](install.zh-CN.md#验证第一张工单)。确认领取机器、独立评审、必需检查和当前候选。按示例配置，独立评审和必需检查通过后应自动合入。通过需求会话建单时，先将工单草稿交给用户确认。若启用了全项目人工批准或命中分支或路径保护规则，将当前候选交给用户批准。完成后在 Server 上执行 `git -C demo show main:hello.txt`，应得到 `hello`。若中断，先读取已有工单和目标分支再决定如何继续。
- **遇到故障**。区分版本、连接、鉴权、隔离和项目检查问题。记录失败步骤、脱敏原因和仍可用的部分。需要回退时只停止本次启动的进程或隧道，恢复本次改过的配置，保留用户数据和既有服务。

交接时按机器列出角色、版本、安装与配置位置、控制台地址、启动和停止方法。分别列出通过、失败、尚未验证的项目，以及需要用户完成的登录或批准。说明哪些进程会在关闭终端后停止。常驻 Runner 停止领单后，已启动的 Team 仍可能继续运行。
