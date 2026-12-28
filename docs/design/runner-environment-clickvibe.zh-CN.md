# ClickVibe 项目环境清单

[返回环境管理设计](runner-environments.zh-CN.md) · [对照 MamaMate](runner-environment-mamamate.zh-CN.md)

2026-12-28 · 按 `31b26c9d` 和本次 Node 配置核对。表中记录各入口的前提，运行时以实际候选和项目检查为准。本文没有读取线上项目配置。

**构建完整发行包**需要 Go、Node.js、npm、Git 和 Shell。**运行已编译的程序**可以跳过源码构建工具，但仍要满足所选模型 CLI、隔离设施和本轮项目命令的要求。

## 版本依据

| 工具 | 当前选择 | 如何判断 |
|---|---|---|
| Node.js | 26.13.0 | 根目录 [.node-version](../../.node-version) 是开发与 CI 的版本依据。[Web 作业](../../.github/workflows/ci.yml)从该文件读取。只修改版本文件也会触发 CI。直接执行 npm 或构建脚本时须由调用环境先选好 Node |
| Web 包管理器 | npm | [Web 脚本](../../apps/web/package.json)与 [package-lock.json](../../apps/web/package-lock.json)配套。根 [package.json](../../package.json) 的 pnpm 12.4.1 仅适用于使用它的入口。没有单独锁定 npm 版本 |
| Go | 最低 1.27.4 | 由 [apps/go.mod](../../apps/go.mod) 指定，CI 按该文件准备。核对实际命令使用的工具链，不能仅检查 PATH 中有 go |

## 从本轮命令选择环境

| 要完成的事 | 入口和额外条件 | 验收边界 |
|---|---|---|
| Web 定向测试 | 在 `apps/web` 先 `npm ci --no-fund --no-audit`，再 `npm test -- src/api/client.test.ts`。通过本地 Vitest 和 jsdom 执行 | 检查目标用例确实运行。无需因其他入口安装 Go、真实浏览器或模型 CLI |
| Web 生产构建 | 同目录执行 `npm run build`，先 TypeScript 再 [Vite](../../apps/web/vite.config.ts)，输出到 `embed/dist` | 检查入口与引用资源。单独构建前端不证明 Server 已嵌入新产物 |
| 构建四个程序 | 在 `apps` 执行 [build.sh](../../apps/build.sh)。先恢复并构建 Web，再由 Go 构建 Server、Runner、Intake、Backup。Git 提供版本标识 | 使用同一候选的 Web 产物。交叉编译 Windows 目标会生成 .exe，仍需 Windows 实机验证 |
| 修改 Go 包并执行指定测试 | 根据目标包准备 Go、Git、临时目录和夹具依赖。带 race 的批次还需 CGO 和可用 C 工具链 | 部分夹具还会启动 Shell、curl、子进程、本机端口或模型替身。只有实际调用对应工具时才需要它 |
| 复现托管检查 | 参照 [CI 分组](../../.github/workflows/ci.yml)区分 Web、核心与 Host、Server、Team、Integration。Ubuntu 的 Team 和 Integration 作业要准备 bubblewrap | 在受管 Runner 内跑隔离测试时需实测嵌套启动、进程查询及临时路径。目标批次结果不代表全部托管检查通过 |
| 启动成品 Runner | 按[安装指南](../install.zh-CN.md)准备 Git、Server 连接、受管工作目录和对应角色的 CLI、授权及运行时 | 连接心跳只能说明 Runner 在线。还需实际领取、调用工具、检查并交回 |

## 平台差异与更新验证

- **macOS** 需要可启动的 sandbox-exec。验证真实工作目录、登录材料可用，同时检查无关个人目录不可读。
- **Ubuntu** 需要普通用户可运行 bubblewrap。确认系统策略允许隔离运行，不能靠提升权限完成验收。
- **Windows** 按 [Windows 实机验收记录](windows-native-stage5-acceptance.zh-CN.md)区分登录桌面、SSH 和无人值守环境。Runner 需要 Git for Windows 与 MXC。模型使用备用 Shell 时还要验证该 Shell 能在隔离内启动。

本次变更将原先写在 CI 中的 Node 22 改为读取根版本文件。复验时在 Web 目录核对实际 Node 版本，按锁文件安装，运行 API 客户端与项目工单显示测试，再检查生产构建。若将来只改根版本文件，上述命令也应选用新版本。源码工具链升级不会自动改变已部署 Runner 的宿主环境。
