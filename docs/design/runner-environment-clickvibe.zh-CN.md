# ClickVibe 项目环境清单

[返回 Runner 环境设计](runner-environments.zh-CN.md) · [对照 MamaMate 清单](runner-environment-mamamate.zh-CN.md)

| 分析对象 | 结果 |
|---|---|
| 仓库与基线 | [ai-daming/clickvibe · dev](https://github.com/ai-daming/clickvibe/tree/93185cf7cc975a7e73b38a8f272dfb3d01c3c5e1) · `93185cf7cc975a7e73b38a8f272dfb3d01c3c5e1` |
| 分析范围 | 2026-12-23，项目构建、唯一的 GitHub 工作流、Runner 自身测试与产品运行条件。按 Git 提交读取，未使用未提交文件 |
| 证据范围 | 已核对声明、命令、脚本调用关系及锁文件。另有本机 Go 版本与 PATH 探测。未读取线上项目检查，未安装工具、执行构建或触发 CI |

**交给新机器的摘要。** 构建完整发行包时，准备 Go 1.27.4、Node 22 系列、npm、Git 和基础 Shell。先在 `apps/web` 生成前端静态资源，再到 `apps` 编译。仅从预编译包运行 Runner 的客户不需要为此安装项目开发用的 Go 和 Node。要复现 Runner 自身的隔离测试，另行验证执行机器的进程与隔离能力。

## 1. 按入口选择环境

下表每行表示一个可以独立选择的执行范围。真实工单只合并它需要的行。除另有注明，版本是仓库要求或 CI 选值，未在任务沙箱实测。

| 执行范围与入口 | 工具与准备顺序 | 只在该场景需要核实的条件 | 来源 |
|---|---|---|---|
| Web 单测 · `apps/web` 下的 `npm test` | Node 22 系列、npm，按本目录 package-lock 执行 npm ci。pretest 先检查本地 Vitest、Vite、jsdom、React 插件 | 缺 node_modules 时恢复项目依赖。该入口未要求全局 Vitest、Chrome 或 Go | [脚本](https://github.com/ai-daming/clickvibe/blob/93185cf7cc975a7e73b38a8f272dfb3d01c3c5e1/apps/web/package.json#L6-L12) · [依赖检查](https://github.com/ai-daming/clickvibe/blob/93185cf7cc975a7e73b38a8f272dfb3d01c3c5e1/apps/web/scripts/check-deps.mjs) |
| Web 构建 · `apps/web` 下的 `npm run build` | 同一份 npm 依赖。先 TypeScript 再 Vite，生成 `apps/web/embed/dist` | 检查实际生成的静态资源，不能仅检查仓库已有的占位页 | [CI 的前端顺序](https://github.com/ai-daming/clickvibe/blob/93185cf7cc975a7e73b38a8f272dfb3d01c3c5e1/.github/workflows/ci.yml#L36-L51) · [构建入口](https://github.com/ai-daming/clickvibe/blob/93185cf7cc975a7e73b38a8f272dfb3d01c3c5e1/apps/build.sh#L1-L16) |
| Go 定向开发与测试 · `apps` 下的目标包 | Go 最低 1.27.4，优先提供同版本。按 go.mod、go.sum 准备模块和可写编译缓存 | Git 夹具、临时目录、端口等随目标包启用。后端定向测试本身不要求重建整个 Web | [模块声明](https://github.com/ai-daming/clickvibe/blob/93185cf7cc975a7e73b38a8f272dfb3d01c3c5e1/apps/go.mod#L1-L13) · [集成测试](https://github.com/ai-daming/clickvibe/blob/93185cf7cc975a7e73b38a8f272dfb3d01c3c5e1/apps/integration/local_test.go) |
| 完整构建 · `apps/build.sh` | Web 构建对应环境，加 Go、POSIX Shell。Git 取版本，缺版本信息时脚本有开发版回退 | 需产生 runner、server、intake、backup 四个程序。CI 仅在同次 Web 构建完毕后使用 `CV_SKIP_WEB_BUILD=1` | [脚本](https://github.com/ai-daming/clickvibe/blob/93185cf7cc975a7e73b38a8f272dfb3d01c3c5e1/apps/build.sh) · [CI](https://github.com/ai-daming/clickvibe/blob/93185cf7cc975a7e73b38a8f272dfb3d01c3c5e1/.github/workflows/ci.yml#L41-L75) |
| 连接器与协议一致性检查 · `apps` | Node 运行 status、collaboration、depgraph 三个 mjs 测试。cmp 比较外部与内嵌 Issue 契约 | 与 Web 的 Vitest 测试分别记录。仓库存在契约同步脚本不代表验收时应自动改写文件 | [实际命令](https://github.com/ai-daming/clickvibe/blob/93185cf7cc975a7e73b38a8f272dfb3d01c3c5e1/.github/workflows/ci.yml#L59-L68) |
| 复现 CI 的 Go 测试批次 | Go、Git、bash、grep、xargs、cmp 和 curl，race 批次需可用的 CGO 和 C 工具链。host 与 integration 走独立批次 | CI 为 Ubuntu，先验证 bwrap。还要能启动子进程、查询进程并使用测试所需的临时路径与本机端口 | [CI 分组](https://github.com/ai-daming/clickvibe/blob/93185cf7cc975a7e73b38a8f272dfb3d01c3c5e1/.github/workflows/ci.yml#L52-L81) · [进程识别](https://github.com/ai-daming/clickvibe/blob/93185cf7cc975a7e73b38a8f272dfb3d01c3c5e1/apps/internal/protocol/sessions.go#L61) |
| Runner 自身的隔离与模型 CLI 夹具 | macOS 需 sandbox-exec，Linux 需 bwrap。外层任务中要能实际启动被测内层隔离进程 | 仅检查命令存在会误判。需要验证嵌套隔离、ps、短临时路径和 Git 对象可读性。不能用开发者宿主直跑结果代替受管环境结果 | [macOS](https://github.com/ai-daming/clickvibe/blob/93185cf7cc975a7e73b38a8f272dfb3d01c3c5e1/apps/internal/team/fsbox_darwin.go) · [Linux](https://github.com/ai-daming/clickvibe/blob/93185cf7cc975a7e73b38a8f272dfb3d01c3c5e1/apps/internal/team/fsbox_linux.go) · [夹具](https://github.com/ai-daming/clickvibe/blob/93185cf7cc975a7e73b38a8f272dfb3d01c3c5e1/apps/internal/team/clistate_test.go#L11-L80) |

## 2. 版本选择与容易误判的依赖

| 容易得到的结论 | 核对后的清单条目 |
|---|---|
| 根目录声明了 pnpm，因此 Web 必须安装 pnpm | [根 package.json](https://github.com/ai-daming/clickvibe/blob/93185cf7cc975a7e73b38a8f272dfb3d01c3c5e1/package.json) 声明 pnpm 12.4.1。实际 Web 入口与 CI 都在子目录调用 npm，使用 [Web 锁文件](https://github.com/ai-daming/clickvibe/blob/93185cf7cc975a7e73b38a8f272dfb3d01c3c5e1/apps/web/package-lock.json)。只在明确调用根 pnpm 的任务中考虑该版本 |
| Node 22 是所有脚本的最低版本 | 22 是 CI 的选择。Web 锁文件解析到 Vite 6.4.6、Vitest 2.1.9、jsdom 25.0.1、TypeScript 5.9.3。四项都接受 Node 22。没有据此推断 npm 的精确版本 |
| 已经装 Go 就能用 | 模块明确要求 1.27.4 起。本机服务 PATH 找不到 Go，定点找到的系统 Go 为 1.26.5。已知另一处 1.27.4 在临时 PATH 下能启动。此处只验证了版本解析，未确认当前 Runner 可使用这份个人缓存 |
| 测试涉及 Agent，必须先让客户登录所有模型 | CLI 夹具和真实模型通路分开判断。真实执行取 Runner 已配置的各角色命令、授权与备用模型。不能由测试文件名推出所有客户端都要安装 |
| 项目有 GitHub、Python 和 SQLite，所有开发机都需要对应系统服务 | GitHub 托管操作由 Server 端的 [gh 适配器](https://github.com/ai-daming/clickvibe/blob/93185cf7cc975a7e73b38a8f272dfb3d01c3c5e1/apps/internal/host/github/github.go#L330-L350) 负责。[历史发布回收](https://github.com/ai-daming/clickvibe/blob/93185cf7cc975a7e73b38a8f272dfb3d01c3c5e1/scripts/release-gc.py) 单独使用 Python 3。go.mod 中的 SQLite 模块由 Go 依赖管理，本次未发现常规构建必须安装系统 sqlite3 的依据 |

## 3. 从清单选出本轮要准备的东西

| 输入 | 选择结果 | 不能据此宣布的结果 |
|---|---|---|
| 只做 Web API 客户端定向测试 | 选择 Web 单测行。验证 npm ci 后能执行本地测试 | 不能宣布 Go、完整构建或产品启动已通过 |
| 空白 Mac 构建四个程序 | 先准备受管 Go 1.27.4、Node 22 与 npm，按 build.sh 顺序执行。无需授权个人资料库或云盘 | 不能证明 Mac 上嵌套沙箱通过 |
| 复现 GitHub 的 apps 作业 | 合并 Web、连接器、Go 和 Linux 隔离需求，选能实测 bwrap 与 race 的 Linux 环境。与 GitHub 自己的检查记录分开 | 缺少能力时保留缺项。不能用只编译或 Mac 上跑过定向测试替代 |
| 仅启动预编译 Runner | 使用 Git、可运行的模型 CLI、隔离设施、Server 连接与专用工作区。CLI 自身需要的运行时独立处理 | 不据此要求每台机器安装 ClickVibe 源码构建工具 |

**增量更新示例。** 上次分析的 `87d10da9` 到本次 `93185cf7` 有 12 个变更文件，集中在 Team 的 Claude 执行与测试。模块声明、Web 锁文件、构建脚本和 CI 没有变化。[新增的评审回退夹具](https://github.com/ai-daming/clickvibe/blob/93185cf7cc975a7e73b38a8f272dfb3d01c3c5e1/apps/internal/team/claude_reviewer_failure_test.go#L168) 通过 sh 调用 curl 访问本地团队工具。旧版其他测试已经使用 curl，本次要给这条新入口补上依赖关系。这样单独选这条用例也会准备 curl。其余版本选择可复用，行为仍须对新候选重新验证。

**仍需运行才能确认。** 当前机器在真实任务内能否执行所需嵌套沙箱、进程检查、race 和专用模型 CLI，首次联网时各依赖源能否访问，以及客户 Mac 是否全程无个人目录权限弹窗，都不能由静态清单保证。
