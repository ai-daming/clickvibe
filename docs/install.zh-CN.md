# ClickVibe 安装与首次运行

[English](install.md) · [Agent 安装指南](install-agent.zh-CN.md) · [Agent instructions](install-agent.md)

第一次试用，选一台电脑，在空目录里跑通一张本地工单。已有 Server 时，只在新机器安装 Runner，按[跨机部署](#跨机部署)接入即可。

| 我想做什么 | 从哪里开始 |
| --- | --- |
| Ubuntu 上安装，或在其他 Linux 上自行构建 | [Linux](#linux) |
| 在 Mac 上运行整套程序，或只加一台 Mac Runner | [macOS](#macos) |
| 在已登录的 Windows 11 x64 桌面运行 | [Windows](#windows) |
| 把项目放在一台电脑，用另一台电脑开发和检查 | [跨机部署](#跨机部署) |
| 已经拿到程序 | [配置本地项目](#配置本地项目) → [启动](#启动) → [验证第一张工单](#验证第一张工单) |

## 先选安装方式

| 运行位置 | 需要的程序和工具 |
| --- | --- |
| 保存项目的机器 | Server 内置 Web 控制台，需要 Git 和项目仓库。Backup 在这台机器停机备份或恢复时运行 |
| 执行任务的每台机器 | Runner 需要 Git、可用的模型 CLI、文件写隔离和项目实际使用的检查工具 |
| 建单前需要讨论需求 | 运行 Intake 和模型 CLI。示例让 Intake 与 Server 在同一台机器，只监听本机。已有可领工单时可省略 |

**选同一版本。** [v1.37.0 发布页](https://github.com/ai-daming/clickvibe/releases/tag/v1.37.0) 提供三个受支持平台的四程序成品：Linux x86_64、Apple 芯片 Mac（darwin-arm64）和 Windows x64（`-windows-amd64.exe`），并附各平台校验文件（`SHA256SUMS`、`SHA256SUMS-darwin-arm64`、`SHA256SUMS-windows-amd64`）、`CONSOLE` 和 `REVISION`。使用其他版本时，以[该版发布文件](https://github.com/ai-daming/clickvibe/releases)和配套配置为准。

**v1.37.0 发布包不含初始化入口。** 截至 v1.37.0，正式包只含 server、runner、intake、backup 四个程序。后续发布者的成品包可一并包含 `clickvibe-init`；请查看所用 tag 的[发布文件](https://github.com/ai-daming/clickvibe/releases)。[下载并安装成品包](#下载并安装成品包无需构建)面向覆盖全部五个程序的发布版本；v1.37.0 请用该节的遗留说明。各程序请使用同一版本的发布文件；混用不同版本的程序未经验证。

**已拿到程序的空白机器可直接从初始化入口开始。** 把对应平台的程序按原名放进安装根目录的 `bin` 下（与本指南通篇相同的目录布局），在安装根目录不带参数运行入口（默认安装根目录即当前目录；也可按提示指定其他目录）。请从已打开的终端运行，让提示和结果留在窗口中可见：Linux 或 macOS 在安装根目录执行 `./bin/clickvibe-init`；Windows 在安装根目录的已打开桌面终端中，PowerShell 执行 `.\bin\clickvibe-init.exe`，cmd 执行 `bin\clickvibe-init.exe`，不要双击可执行文件。它会先识别根目录或 `bin/` 下已有的程序和上一次的选择记录，再按所选服务逐一核对 Git、可写空间、系统架构、模型 CLI 和隔离设施（Linux bubblewrap、macOS sandbox-exec、Windows MXC），并给出缺项和恢复动作。发现缺项时会询问是否现在准备；默认跳过（直接回车或回答 `n`），只有明确回答 `y` 或 `yes` 才执行准备。所需组件就绪后进入授权阶段：新建实例按提示确认首个仓库、角色命令、按需的 Intake 模型命令和（仅显式确认时的）仓库本地提交身份，准备或复用 `server.json`、`runner.json` 及按需的 `intake.json`；重复进入只保留并复用已有效的配置，加入已有 Server 时只准备本机 Runner，不覆盖既有连接、身份或项目授权，也不改写全局 Git。新建 `server.json` 不含项目时仍报告配置已准备，并提示先导入首个仓库；此时不输出尚不可用的 Server 启动命令。 全部验证就绪后，入口会在同一会话内继续完成导入：直接使用授权阶段刚验证过的首个仓库（不再二次询问；没有已验证仓库则不导入），预览目标分支、接管标签、历史范围与检查建议，仅在明确确认后采用；登记幂等（重复运行识别已有项目，不会再次导入）；随后启动或识别所选服务，并显示当前项目、Runner 连接、控制台地址和会话限制。导入后使用已记录选择再次运行时，入口会从 `server.json` 识别已有项目、实时重验配置与仓库访问，并按原配置恢复或重启服务，不要求再次确认导入，也不重新发起计费的模型角色探测（授权报告会明确说明未重验角色工具）；首次全新导入仍保留完整角色验证。启动入口一旦完成，就不再打印第二份手工启动命令，也不会诱导启动第二个写入者。关闭入口后服务在当前登录会话内继续运行；注销登录（Windows 注销）会停止它们，机器重启也会停止它们，本入口不安装无人值守后台服务。重启后重新运行会识别原配置并再次启动所选服务；仍在运行的实例会被识别并复用，不会启动第二个写入者。加入已有 Server 时在完成 Runner 连接与角色信息后结束：本入口不导入项目，也不启动服务（首仓导入与服务启动适用于包含本机 Server 的新建实例）。授权阶段会用实际服务身份验证仓库读取与拉取或已有 Server 的连接、`CV_SERVER_TOKEN` 身份与执行范围：读取与拉取按结果说明，写权限不做探测并保持未知，不使用推送、合并、关单、领取、心跳或登记探权。模型 CLI 需已在将运行服务的账号下登录；验证所选角色工具（以及按需的 Intake）会发起只读探测调用，事先列出用途与费用来源，只有明确确认后才执行，拒绝或中断时保留有效配置并跳过计费检查；配置或身份未验证时同样跳过计费的角色检查。中途退出、登录中断、配额不足或连接中断后，在同一目录重新运行即可续办，已完成的步骤保留重验，不覆盖你已装好的工具。各退出码含义：`0` 所需组件、授权以及导入与启动均就绪；`4` 有组件、授权步骤或导入/启动待处理，或某个已验证工具目录无法放入服务 PATH 以致启动命令被扣发（按提示复查）；`3` 中途退出（重入续办）；`1`、`5` 分别为运行错误和本版尚未实现的步骤（未实现的导入或启动入口绝不报告为就绪）。

以下约定每台机器用一个全新的 `cv-demo` 目录，程序放在它的 `bin` 下，配置文件直接放在 `cv-demo`。所有启动命令都从 `cv-demo` 目录执行。首次试用请用独立的测试账号和仓库，模型与项目检查会执行本地代码，模型调用会消耗额度。

### 下载并安装成品包（无需构建）

发布者提供成品包时，运行机无需源码或构建。选定该成品包的发布 tag（例如 `v1.38.0`），确认其发布文件覆盖包括 `clickvibe-init` 在内的五个程序。把对应平台的五个程序文件、Linux 的共享 `CONSOLE` 和 `REVISION` 文件以及该平台校验清单下载到同一个空目录：

| 平台 | 下载文件 | 校验清单 |
| --- | --- | --- |
| Linux x86_64 | 五个 `-linux-amd64` 文件（含 `clickvibe-init`），以及 `CONSOLE`、`REVISION` 和 `SHA256SUMS` | `SHA256SUMS` |
| macOS arm64 | 五个 `-darwin-arm64` 文件（含 `clickvibe-init`），以及 `SHA256SUMS-darwin-arm64` | `SHA256SUMS-darwin-arm64` |
| Windows x64 | 五个 `-windows-amd64.exe` 文件（含 `clickvibe-init.exe`），以及 `SHA256SUMS-windows-amd64` | `SHA256SUMS-windows-amd64` |

在下载目录运行对应平台的命令块。它先逐一校验每个下载文件、清单行、校验值和目标路径；全部通过后才创建安装根目录的 `bin` 并按原名复制程序。失败的运行不改动任何文件；已有文件的 `bin` 绝不会被碰。

**Linux x86_64 与 macOS arm64**

```bash
(
  set -e
  version=v1.38.0        # 所下载成品包的发布 tag
  platform=linux-amd64   # Apple 芯片 Mac 用 darwin-arm64
  manifest=SHA256SUMS    # Mac 上为 SHA256SUMS-darwin-arm64
  hash() { sha256sum "$1" | cut -d ' ' -f1; }   # Mac 上改用 shasum -a 256 "$1"
  roles='server runner intake backup init'
  for role in $roles; do
    src="clickvibe-$role-$version-$platform"
    if [ ! -e "$src" ]; then echo "missing download: $src" >&2; exit 1; fi
    want=$(grep -Ex "[0-9a-f]{64}  $src" "$manifest" | cut -d ' ' -f1)
    if [ -z "$want" ]; then echo "no checksum line for $src" >&2; exit 1; fi
    if [ "$(hash "$src")" != "$want" ]; then echo "checksum mismatch: $src" >&2; exit 1; fi
  done
  bin="$HOME/cv-demo/bin"
  for role in $roles; do
    if [ -e "$bin/clickvibe-$role" ]; then echo "refusing to overwrite $bin/clickvibe-$role" >&2; exit 1; fi
  done
  if [ -d "$bin" ] && [ -n "$(ls -A "$bin")" ]; then echo "refusing to fill the non-empty $bin" >&2; exit 1; fi
  mkdir -p "$bin"
  for role in $roles; do
    install -m 755 "clickvibe-$role-$version-$platform" "$bin/clickvibe-$role"
  done
)
```

**Windows x64（PowerShell）**

```powershell
# 在下载目录运行，任一步失败即停止
$version = 'v1.38.0'   # 所下载成品包的发布 tag
$roles = 'server', 'runner', 'intake', 'backup', 'init'
$bin = "$HOME\cv-demo\bin"
$manifest = 'SHA256SUMS-windows-amd64'
# 第一阶段：先校验每个下载文件，不碰安装目录
foreach ($role in $roles) {
    $src = "clickvibe-$role-$version-windows-amd64.exe"
    if (-not (Test-Path -LiteralPath $src)) { throw "missing download: $src" }
    $pattern = '^[0-9a-f]{64}\s+' + [regex]::Escape($src) + '$'
    $lines = @(Select-String -LiteralPath $manifest -Pattern $pattern)
    if ($lines.Count -ne 1) { throw "expected exactly one checksum line for $src" }
    $expected, $name = $lines[0].Line.Trim() -split '\s+', 2
    if ((Get-FileHash -Algorithm SHA256 -LiteralPath $name).Hash -ne $expected) { throw "校验失败：$name" }
}
# 第二阶段：只在全新的 bin 中安装
if (Test-Path -LiteralPath $bin) {
    if (Get-ChildItem -LiteralPath $bin) { throw "refusing to fill the non-empty $bin" }
} else {
    New-Item -ItemType Directory -Path $bin | Out-Null
}
foreach ($role in $roles) {
    Copy-Item -LiteralPath "clickvibe-$role-$version-windows-amd64.exe" -Destination (Join-Path $bin "clickvibe-$role.exe")
}
```

任一步失败就停止。五个程序就位后，在安装根目录 `~/cv-demo`（Windows 为 `C:\Users\<你>\cv-demo`）按上文运行入口：bash 执行 `./bin/clickvibe-init`，PowerShell 执行 `.\bin\clickvibe-init.exe`，cmd 执行 `bin\clickvibe-init.exe`。

**遗留 v1.37.0（发布包不含 init）。** 已发布的 v1.37.0 资产只含 init 之前的四个程序。要从该 tag 安装，先把对应平台的四个文件和校验清单下载到空目录，再把上面命令块中的 `version` 改为 `v1.37.0`、角色列表去掉 `init` 后运行，最后从同一份源码构建 `clickvibe-init`（[从源码构建](#从源码构建)）放进同一个 `bin` 目录。

### 从源码构建

只在构建机上准备 [Git](https://git-scm.com/downloads)、[Go](https://go.dev/dl/)（版本见 [go.mod](../apps/go.mod)）和带 npm 的 [Node.js](https://nodejs.org/)（版本见 [仓库根目录的 .node-version](../.node-version)）。在 Linux 或 Mac 的新工作目录运行以下命令。使用预编译程序可以跳过此节。

```bash
git clone --branch dev https://github.com/ai-daming/clickvibe.git
cd clickvibe/apps
git rev-parse HEAD
go version
node --version
npm --version
./build.sh
```

[构建脚本](../apps/build.sh)会安装前端依赖、构建并嵌入 Web 控制台，再生成 `dist/clickvibe-{server,runner,intake,backup,init}`。不需要另开 Web 服务。构建当前平台后，按需在同一 `apps` 目录执行下列目标命令。跨机时记录上面的提交号，其他构建机也检出该提交。

```bash
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 ./build.sh ./dist/linux-amd64
GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 ./build.sh ./dist/darwin-arm64
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 ./build.sh ./dist/windows-amd64
```

每台运行机只复制对应目录里的程序。`dev` 构建可用 `-version` 逐个核对，五个程序应报告同一版本。构建 Web 时会改写嵌入页，版本可能带 `-dirty`，核对源码提交和本地差异后再分发。

### 组装发布包（发布者）

`apps/build.sh` 只为单个目标生成 `dist` 下的本地程序；仓库目前没有自动打包或上传发布资产的脚本或工作流，发布者需要显式组装整包和校验清单：

1. 用同一提交构建全部受支持目标，每个目录都会生成包括 `clickvibe-init`（Windows 为 `.exe`）在内的五个程序：

   ```bash
   cd apps
   GOOS=linux GOARCH=amd64 CGO_ENABLED=0 ./build.sh ./dist/linux-amd64
   GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 ./build.sh ./dist/darwin-arm64
   GOOS=windows GOARCH=amd64 CGO_ENABLED=0 ./build.sh ./dist/windows-amd64
   ```

2. 沿用现有资产命名整理文件：`server`、`runner`、`intake`、`backup`、`init` 五个角色分别命名 `clickvibe-<role>-v<version>-<platform>`（Windows 末尾加 `.exe`）；保留共享的 `CONSOLE` 和 `REVISION`。
3. 按平台生成校验清单，确保每个二进制（含 `clickvibe-init`）都被覆盖：`SHA256SUMS` 覆盖 Linux 二进制以及 `CONSOLE`、`REVISION`；`SHA256SUMS-darwin-arm64` 和 `SHA256SUMS-windows-amd64` 分别覆盖对应平台二进制。在暂存目录确认：

   ```bash
   sha256sum -c SHA256SUMS
   sha256sum -c SHA256SUMS-darwin-arm64
   sha256sum -c SHA256SUMS-windows-amd64
   ```

4. 把全部资产和校验清单随同一标签一起上传；顾客按上文「下载并安装成品包」核对时也会覆盖初始化入口。

## Linux

以 Ubuntu 为例。先运行 `uname -m` 确认架构。Server 和 Runner 都需要 Git，只有 Runner 需要 bubblewrap。安装软件包后切回普通用户执行后续步骤。

```bash
sudo apt update
sudo apt install git bubblewrap
git --version
/usr/bin/bwrap --ro-bind / / --unshare-pid --proc /proc --dev /dev -- /bin/true
mkdir -p "$HOME/cv-demo/bin"
```

上面的 `bwrap` 检查应以状态码 0 结束。失败时先看[Ubuntu 隔离排障](operations.zh-CN.md)，不要关闭隔离或改用 root 启动 Runner。

- **源码构建**。在构建机的 `apps` 目录执行 `cp dist/clickvibe-* "$HOME/cv-demo/bin/"`（本机构建），或复制目标平台的程序到运行机的 `~/cv-demo/bin`。
- **Linux x86_64 正式包**。按[下载并安装成品包](#下载并安装成品包无需构建)操作：核对所选发布版本并把五个程序装入 `~/cv-demo/bin`。（v1.37.0 不含 `clickvibe-init`，见该节遗留说明。）

继续[配置本地项目](#配置本地项目)。需要长期运行时再参考 [Ubuntu 安装目录与迁移](../apps/README.md#ubuntu-安装目录与迁移)和[运维指南](operations.zh-CN.md)。

## macOS

在终端执行以下检查。若缺 Git，先运行 `xcode-select --install` 并等安装完成。Runner 需要系统提供的 `sandbox-exec`。

```bash
uname -m
git --version
/usr/bin/sandbox-exec -p '(version 1) (allow default)' /usr/bin/true
mkdir -p "$HOME/cv-demo/bin"
```

**Mac 单机**。按[从源码构建](#从源码构建)完成本机构建，在 `apps` 下执行 `cp dist/clickvibe-* "$HOME/cv-demo/bin/"`，继续[配置本地项目](#配置本地项目)。

**Mac 只做远端 Runner**。若 `uname -m` 输出 `arm64`，且 Server 使用 v1.37.0，从[对应发布页](https://github.com/ai-daming/clickvibe/releases/tag/v1.37.0)下载下面的程序和校验文件。在下载目录执行，成功后转到[跨机部署](#跨机部署)。其他版本或 Intel Mac 可用对应源码在本机构建。

```bash
(
  set -e
  shasum -a 256 -c SHA256SUMS-darwin-arm64
  grep -Eqx "[0-9a-f]{64}  clickvibe-runner-v1.37.0-darwin-arm64" SHA256SUMS-darwin-arm64 || { echo "no checksum line for the Runner asset" >&2; exit 1; }
  dest="$HOME/cv-demo/bin/clickvibe-runner"
  if [ -e "$dest" ]; then echo "refusing to overwrite $dest" >&2; exit 1; fi
  install -m 755 clickvibe-runner-v1.37.0-darwin-arm64 "$dest"
)
```

## Windows

适用于 **Windows 11 x64、普通用户已登录桌面、本地 NTFS**。在桌面打开 PowerShell。通过 SSH 进入的非交互环境可能导致隔离内的 Node.js 初始化失败。无人登录服务、注销和锁屏重启不在本次验收范围。

若拿到含 `clickvibe-init.exe` 的成品包，先按[下载并安装成品包](#下载并安装成品包无需构建)的 Windows 块装入各角色，把 `clickvibe-init.exe` 放进同一个 `bin`，然后在安装根目录的已打开桌面终端运行：PowerShell 执行 `.\bin\clickvibe-init.exe`，cmd 执行 `bin\clickvibe-init.exe`。保持终端打开以查看提示和结果，不要双击可执行文件。

1. 安装 [Git for Windows](https://gitforwindows.org/)。若按下面的 npm 方式安装 MXC，再安装 [Node.js](https://nodejs.org/)。安装后重新打开 PowerShell。
2. 运行下列命令。将[从源码构建](#从源码构建)得到的 `dist/windows-amd64` 中五个 `.exe` 程序（含 `clickvibe-init.exe`）复制到下面的 `bin`，同时取回 `apps/examples` 中需要的 JSON 示例。仅接入远端时只复制 Runner 和它的配置示例。

```powershell
New-Item -ItemType Directory -Path "$HOME\cv-demo\bin" -Force
Set-Location "$HOME\cv-demo"
git --version
```

3. 只有 Runner 需要 [Microsoft MXC SDK](https://github.com/microsoft/mxc)。下面使用实测版本，在项目和 Runner 工作目录之外安装。保留 SDK 整个目录。

```powershell
npm.cmd install --prefix "$HOME\cv-demo\tools" "@microsoft/mxc-sdk@1.3.0"
Get-ChildItem "$HOME\cv-demo\tools" -Recurse -Filter wxc-exec.exe | Select-Object FullName
```

4. 把找到的 **x64 版** `wxc-exec.exe` 的**所在文件夹**加入当前用户的 `Path`（「编辑账户的环境变量」→「Path」→「新建」）。重新打开普通 PowerShell，确认下面的命令能定位程序。找不到时先检查 SDK 和路径。

```powershell
Set-Location "$HOME\cv-demo"
Get-Command wxc-exec.exe
.\bin\clickvibe-runner.exe -version
```

继续[配置本地项目](#配置本地项目)或[跨机部署](#跨机部署)。[实机验收记录](design/windows-native-stage5-acceptance.zh-CN.md)列出了已测配置和限制。

## 配置本地项目

第一次单机试用可按下图安排文件。配置中的绝对路径由你填写，程序会在运行时维护数据和运行目录。

```text
cv-demo/
├── bin/            各程序，Windows 带 .exe 扩展名
├── server.json     项目、监听地址与审批设置
├── intake.json     需求讨论配置，按需使用
├── runner.json     模型和本机运行目录
├── demo/           Git 样例仓库
├── data/           Server 数据
└── runtime/        Runner 工作目录
```

### 准备模型 CLI

使用 [Runner 示例](../apps/examples/runner.json)和 [Intake 示例](../apps/examples/intake.json)时，先按 [Codex CLI 安装说明](https://developers.openai.com/codex/cli/)在运行相应进程的账号下安装并登录。已装 npm 的机器可以运行 `npm install -g @openai/codex`（PowerShell 用 `npm.cmd`），再运行 `codex login`、`codex login status`。Windows 用 `Get-Command codex -All` 检查实际入口。若解析到脚本且启动报参数无法保真，请在 JSON 中将各命令首项改为原生 `codex.exe` 的绝对路径。只有 Runner 配置认识 `--sandbox runner`，不要把这个参数拿去直接启动 Codex 或配置 Intake。

也可改用 [Pi 的 Runner 示例](../apps/examples/runner-pi.json)，保存为 `runner.json`，先确认 `pi` 可用，三个角色的供应商和模型均已授权。这只更换 Runner，Intake 的模型单独配置。Windows 上实际用 Pi 完成过[一张样例工单](design/windows-runner-stage2-acceptance.zh-CN.md)，其中记录了可用的 Shell 设置。不同模型和 CLI 的兼容性要单独确认。

### 本机工具与 CLI 路径

`runner.json` 可以声明两个可选的本地路径列表，由 Runner 的能力心跳上报（版本、沙箱可拉起性与各 CLI 的可用模型）。两者均接受绝对路径或 `~/` 开头的路径，只在 Runner 本机解析——配置的路径本身不会发送到 Server；上报结果按列表顺序与声明对应。

- `toolchain_paths`——开发工具目录，例如 `~/tools/jdk-21/bin`。探针只识别受支持的工具（`go`、`java`、`node`、`git` 等）及其版本；工具目录不会被当作 AI CLI 身份。
- `cli_paths`——AI CLI 可执行文件或包含它的目录，例如 `~/.local/bin/codex`。其中的 `claude` / `codex` / `pi` 会解析到对应 CLI 的探测，并优先于 `PATH`。

```json
"toolchain_paths": ["~/tools/jdk-21/bin"],
"cli_paths": ["~/.local/bin/codex"]
```

无效、不存在或不可读的声明会在对应下标上报为 `unavailable` + 固定原因 `path-invalid`，不会阻塞启动或心跳。`PATH` 上的 `claude`、`codex`、`pi` 会自动探测；每个 CLI 的可拉起性在 Runner 真实沙箱（macOS `sandbox-exec`、Linux `bwrap`）内自检，沙箱无法拉起时上报 `unavailable` + `sandbox-refused`，不带版本。

### 在 Server 机器创建样例

Linux 和 Mac 进入 `cd "$HOME/cv-demo"`，Windows 用 `Set-Location "$HOME\cv-demo"`。确保这里没有已有的 `demo` 项目。下面的身份只写入样例仓库，使用真实项目时沿用项目自己的提交身份。

```sh
git init -b main demo
git -C demo config user.name "ClickVibe Demo"
git -C demo config user.email "demo@example.invalid"
git -C demo commit --allow-empty -m "Initial commit"
git -C demo status --short
```

最后一条应没有输出。用 `pwd` 或 `Get-Location` 查看当前目录，记下绝对路径。用文本编辑器将以下示例另存为 UTF-8 无 BOM 的 JSON 文件，确认扩展名不是 `.txt`。使用源码时，从 `apps/examples/` 复制对应文件。使用 v1.37.0 发布包时，从[同版示例目录](https://github.com/ai-daming/clickvibe/tree/v1.37.0/apps/examples)打开对应文件并下载 Raw 文件。

| 文件 | 保存位置与需要修改的字段 |
| --- | --- |
| [server.json](../apps/examples/server.json) | Server 机器的 `cv-demo`。`data_dir` 填该目录下的 `data`，`projects[0].path` 填刚建的 `demo` 仓库。保留 `kind: local`、`base: main` 和 `manual: false` |
| [runner.json](../apps/examples/runner.json) | 每台 Runner 的 `cv-demo`。`runtime` 填本机的 `cv-demo/runtime` 绝对路径。单机先保留 `server` 为 `http://127.0.0.1:8787` |
| [intake.json](../apps/examples/intake.json) | 讨论进程的 `cv-demo`。单机默认监听 `127.0.0.1:8788`，要与 `server.json` 的 `intake.url` 匹配。`server` 指回 Server |

例如，`data_dir` 可填 `/home/alice/cv-demo/data`、`/Users/alice/cv-demo/data` 或 `C:/Users/Alice/cv-demo/data`。其余路径同理。请换成真实目录，JSON 中不要写 `~` 或 `$HOME`。项目、业务数据和运行目录彼此分开。样例的 `checks` 只检查提交格式，接入真实项目时改成在每台候选 Runner 都能运行的测试命令。

**第一张工单需要通过控制台讨论建单时，请保留 Intake。** 若已经有可领取的工单，可以删除 `server.json` 里的整个 `intake` 字段和前面的逗号，跳过 Intake 进程、令牌和下面对应的输入行。Intake 通过 Server 获取材料，建议使用没有项目 Git 凭据的独立账号，给它自己的程序、配置及模型登录环境。

## 启动

用密码管理器生成并保存三个不同的随机值。每个进程只接收自己需要的凭据。不要把实际值写进示例文件或粘贴到命令行参数。分别打开三个新终端，以下命令会在前台运行，按提示输入时不会显示内容。

| 输入项 | Server | Intake | Runner |
| --- | --- | --- | --- |
| `CV_ADMIN_PASSWORD` | 网页登录密码 | — | — |
| `CV_SERVER_TOKEN` | 执行令牌 | — | 与 Server 相同 |
| `CV_INTAKE_TOKEN` | 讨论令牌 | 与 Server 相同 | — |

**控制台登录可选，默认关闭。** 不在 server.json 中设置 `console_login` 时，能访问控制台的访客无需凭据即可直接使用（也不会出现浏览器认证弹窗）。开放控制台的访客保持普通浏览器会话身份，仍受原提出人与审批规则约束；只有发送与配置完全一致的 Basic 凭据（`admin` 用户名和 `CV_ADMIN_PASSWORD`）的调用方才具备控制台操作者权限（跨工单、跨渠道的正文决定权），既有 CLI 自动化因此继续可用；未通过校验的凭据不授予任何权限，也不会被转发到桌面端。设 `"console_login": true` 并显式配置 `admin` 用户名后，进入控制台需先通过站内登录页：用该用户名和 `CV_ADMIN_PASSWORD` 登录；未登录或凭据错误的访问无法使用控制台功能及其配套接口。开启登录必须同时具备两项控制台凭据，且 `CV_ADMIN_PASSWORD` 始终不得与 `CV_SERVER_TOKEN` 相同；开关关闭时启动不要求任何控制台凭据。

### Linux 和 macOS 用 Bash

每个窗口先执行 `bash`，然后进入 `cd "$HOME/cv-demo"`。每个窗口只运行对应的一段，运行前确认账号和工作目录正确。未启用 Intake 时，窗口一省略读取 `CV_INTAKE_TOKEN` 的整行，跳过窗口二。

**窗口一 · Server**

```bash
(
  unset CV_ADMIN_PASSWORD CV_SERVER_TOKEN CV_INTAKE_TOKEN
  read -rsp 'CV_ADMIN_PASSWORD: ' CV_ADMIN_PASSWORD; echo
  read -rsp 'CV_SERVER_TOKEN: ' CV_SERVER_TOKEN; echo
  read -rsp 'CV_INTAKE_TOKEN: ' CV_INTAKE_TOKEN; echo
  export CV_ADMIN_PASSWORD CV_SERVER_TOKEN CV_INTAKE_TOKEN
  exec ./bin/clickvibe-server -config server.json
)
```

**窗口二 · Intake**

```bash
(
  unset CV_ADMIN_PASSWORD CV_SERVER_TOKEN CV_INTAKE_TOKEN
  read -rsp 'CV_INTAKE_TOKEN: ' CV_INTAKE_TOKEN; echo
  export CV_INTAKE_TOKEN
  exec ./bin/clickvibe-intake -config intake.json
)
```

**窗口三 · Runner**

```bash
(
  unset CV_ADMIN_PASSWORD CV_SERVER_TOKEN CV_INTAKE_TOKEN
  read -rsp 'CV_SERVER_TOKEN: ' CV_SERVER_TOKEN; echo
  export CV_SERVER_TOKEN
  exec ./bin/clickvibe-runner -config runner.json
)
```

### Windows 用 PowerShell

每个新窗口先执行下面的准备命令。`Read-CvSecret` 只定义在当前窗口，用于隐藏输入。程序退出后关闭该窗口。未启用 Intake 时，窗口一省略给 `$env:CV_INTAKE_TOKEN` 赋值的整行，跳过窗口二。

```powershell
Set-Location "$HOME\cv-demo"
Remove-Item Env:CV_ADMIN_PASSWORD, Env:CV_SERVER_TOKEN, Env:CV_INTAKE_TOKEN -ErrorAction SilentlyContinue
function Read-CvSecret([string]$Name) {
    $value = Read-Host $Name -AsSecureString
    return [System.Net.NetworkCredential]::new('', $value).Password
}
```

**窗口一 · Server**

```powershell
& {
    $env:CV_ADMIN_PASSWORD = Read-CvSecret 'CV_ADMIN_PASSWORD'
    $env:CV_SERVER_TOKEN = Read-CvSecret 'CV_SERVER_TOKEN'
    $env:CV_INTAKE_TOKEN = Read-CvSecret 'CV_INTAKE_TOKEN'
    .\bin\clickvibe-server.exe -config .\server.json
}
```

**窗口二 · Intake**

```powershell
& {
    $env:CV_INTAKE_TOKEN = Read-CvSecret 'CV_INTAKE_TOKEN'
    .\bin\clickvibe-intake.exe -config .\intake.json
}
```

**窗口三 · Runner**

```powershell
& {
    $env:CV_SERVER_TOKEN = Read-CvSecret 'CV_SERVER_TOKEN'
    .\bin\clickvibe-runner.exe -config .\runner.json
}
```

## 验证第一张工单

1. 在 Server 机器打开 [Server 健康检查](http://127.0.0.1:8787/healthz)，启用了 Intake 时也打开 [Intake 健康检查](http://127.0.0.1:8788/healthz)。两者都应显示 `ok`。这一步只证明进程在监听。
2. 打开[控制台](http://127.0.0.1:8787/)，用 `admin` 和 `CV_ADMIN_PASSWORD` 登录。在「运行态」确认预期 Runner 在线、有空闲容量，项目列表中有 `demo`。
3. 在 `demo` 的「需求会话」发送下面这段话，核对草稿中的项目和改动范围后明确确认建单。

   > 请在仓库根目录新增 hello.txt，唯一一行内容为 hello。验收时检查文件内容，只改这个文件。请先给我工单草稿。

4. 查看工单的执行机器、开发记录、独立评审和项目检查。有人提问时在工单中回复。按示例配置，独立评审和必需检查通过后会自动合入。若设为 `manual: true`，或命中分支或路径保护规则，请核对当前候选差异，确认符合需求后再批准。必需检查失败时会阻止合入，可在工单状态和检查结果中查看原因。
5. 工单关闭后，在 Server 的 `cv-demo` 下执行 `git -C demo show main:hello.txt`，预期输出 `hello`。如果还没合入，先看工单状态和检查结果，避免重复建单。

## 跨机部署

**仓库只交给一个 Server 写入。** Runner 主动连接 Server，按工单拉取 Git 对象，不需要共享磁盘，也不用在远端复制项目仓库、Server 密码或管理员配置。项目检查在实际领取任务的机器执行。

| Server 所在机器 | Runner 所在机器 | 选择与注意事项 |
| --- | --- | --- |
| Linux | macOS | Ubuntu x64 + Apple 芯片 Mac 可使用上面的同版发布文件。长期运行可参考 [Mac 隧道与启动管理](operations.zh-CN.md#8-通过-ssh-隧道运行远端-mac-runner) |
| Linux 或 macOS | Windows | 桌面会话内运行 Runner，配置 MXC 和本机模型工具。Mac 与 Windows 的断线与接管见[双向验收](design/windows-runner-stage4-acceptance.zh-CN.md) |
| Windows | macOS 或 Linux | 在 Windows 本地准备仓库、数据、可选 Intake 和备份。Windows Server 配 Mac Runner 已有[交付及恢复记录](design/windows-native-stage5-acceptance.zh-CN.md) |
| macOS | Linux | Mac 保管项目，Linux 安装 bubblewrap 和项目检查工具 |

同系统的两台机器也用相同方法。表格说明角色分配，实测范围以链接中的记录为准。

1. **Server 端**按对应平台章节配置项目，启动 Server 和需要的 Intake。若要验证远端单独领单，暂不启动 Server 机器上的 Runner。Server 保持监听 `127.0.0.1:8787`。
2. **Runner 端**准备本机对应版本的 Runner、Git、隔离工具、[模型 CLI](#准备模型-cli) 和项目检查依赖。把 [runner.json 示例](../apps/examples/runner.json)保存到本机的 `cv-demo`。若 Server 已有可用的 SSH 服务和转发权限，在 Runner 机器的单独窗口运行以下命令。把 `user@server-host` 换成实际登录目标，保持窗口打开。Windows 上同样可用 OpenSSH 客户端。隧道只转发连接，Windows Runner 仍在登录桌面启动。

   ```sh
   ssh -N -o ExitOnForwardFailure=yes -L 127.0.0.1:18787:127.0.0.1:8787 user@server-host
   ```

3. **验证连接**。在 Runner 机器打开 [转发后的健康检查](http://127.0.0.1:18787/healthz)，应显示 `ok`。没有 SSH 时，可使用已有的受保护 HTTPS 入口，在下步填它的基址。不要把带令牌的 HTTP 流量直接暴露到公网。
4. **只改远端的 `runner.json`**。把 `server` 设为 `http://127.0.0.1:18787`，`runtime` 使用该机器的独立绝对路径，给 `name` 填上易辨认的名字，例如 `mac-studio`。保留完整 `models` 配置。按[启动](#启动)中对应平台的 Runner 步骤输入与 Server 相同的 `CV_SERVER_TOKEN`。
5. **确认执行位置**。在 Server 控制台确认该名字在线，再按[第一张工单](#验证第一张工单)核对执行机器和合入结果。添加更多 Runner 时每台单独配置。若同一项目可以落到不同系统，检查命令应在这些系统上均可执行，避免写死某台机器的路径。

## 排障与停止

| 现象 | 先检查什么 |
| --- | --- |
| 控制台打不开或登录失败 | 先看 Server 窗口和 `/healthz`，确认端口、项目绝对路径、数据目录是否已由其他实例使用。登录用管理员密码 |
| Runner 离线 | 在 Runner 上检查配置指向的 `/healthz`。不通先查隧道，能通再核对执行令牌、版本和本地运行目录 |
| 能登录但不能讨论 | 检查 Intake 健康地址、两端讨论令牌、模型登录和 `intake.url`。禁用 Intake 时无法通过需求会话讨论建单 |
| 已领单但模型或检查失败 | 查工单中的首条失败原因，用运行 Runner 的账号检查 CLI、配额、Git 和项目依赖。按平台检查 `bwrap`、`sandbox-exec` 或 `wxc-exec.exe`，留意 Windows 批处理参数和目录联接限制 |

停止前先暂停领取，等在途任务完成并确认归档。分别在 Runner、Intake、Server 窗口按 Ctrl+C，最后关闭 SSH 隧道。只停止常驻 Runner 时已有 Team 可以继续工作。需要迁移或升级时，先阅读[停机备份与恢复](../apps/README.md#运行升级和恢复)，在独立空目录验证恢复，保留源数据。

进一步配置见[运行与配置参考](../apps/README.md)、[远端 Runner 迁移](migration-remote-runners.zh-CN.md)、[飞书接入](design/feishu-bot-setup.md)和[运维与排障](operations.zh-CN.md)。
