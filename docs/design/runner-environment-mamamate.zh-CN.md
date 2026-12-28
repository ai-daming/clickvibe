# MamaMate 项目环境清单

[返回环境管理设计](runner-environments.zh-CN.md) · [对照 ClickVibe](runner-environment-clickvibe.zh-CN.md)

2026-12-28 · 按 [MamaMate dev 快照](https://github.com/ai-daming/mamamate/tree/aa4ea37f472788e55a07466528b88d28a453a897) 静态核对。选择条件来自本轮要执行的命令和对应提交。本文没有运行 MamaMate 构建、测试或发布，也未读取线上项目检查。

**先区分入口。** Dashboard 类型检查需要 Node、pnpm 和共享前端包。普通 Java 单测还可能经资源处理依赖 Python 和字体。只有选中助手生产打包的执行路径才有下文的 Linux x64 限制。

## 1. 版本和依据

| 入口 | 当前工具 | 依据与适用范围 |
|---|---|---|
| Dashboard、Provider Web、Server 前端与助手、发布准备工作流 | Node.js 26.13.0，使用 pnpm 时为 10.34.10 | 工作流读取根 [.node-version](https://github.com/ai-daming/mamamate/blob/aa4ea37f472788e55a07466528b88d28a453a897/.node-version)，[package.json](https://github.com/ai-daming/mamamate/blob/aa4ea37f472788e55a07466528b88d28a453a897/package.json) 指定 pnpm，工作区依赖取 [pnpm-lock.yaml](https://github.com/ai-daming/mamamate/blob/aa4ea37f472788e55a07466528b88d28a453a897/pnpm-lock.yaml)。旧清单分配的 Node 20 和 22.21.1 已不适用 |
| 助手运行时 | 精确 Node.js 26.13.0、DSH 0.2.1-rc.2、Python 3 | [运行时契约](https://github.com/ai-daming/mamamate/blob/aa4ea37f472788e55a07466528b88d28a453a897/apps/mamamate-dsh-host/runtime/contract.json) 和 [安装程序](https://github.com/ai-daming/mamamate/blob/aa4ea37f472788e55a07466528b88d28a453a897/apps/mamamate-dsh-host/runtime-control.mjs) 对 Node 有精确约束。若根版本将来变化，需重新核对两处 |
| Java 服务 | JDK 21，Gradle Wrapper 8.11.1，Micronaut 4.10.20 | [构建文件](https://github.com/ai-daming/mamamate/blob/aa4ea37f472788e55a07466528b88d28a453a897/apps/server/build.gradle)、[Wrapper](https://github.com/ai-daming/mamamate/blob/aa4ea37f472788e55a07466528b88d28a453a897/apps/server/gradle/wrapper/gradle-wrapper.properties)、[项目属性](https://github.com/ai-daming/mamamate/blob/aa4ea37f472788e55a07466528b88d28a453a897/apps/server/gradle.properties)。用项目 Wrapper，Micronaut 随依赖解析 |
| 渠道网关 | Go 最低 1.27.3 | [网关模块](https://github.com/ai-daming/mamamate/blob/aa4ea37f472788e55a07466528b88d28a453a897/apps/channel-gateway/go.mod) 单独取版本。运行原生媒体用例时另核对 CGO、编译器和解码能力 |
| AI Agent、微信网关 | Go 最低 1.23.0，建议工具链 1.24.3 | [AI Agent](https://github.com/ai-daming/mamamate/blob/aa4ea37f472788e55a07466528b88d28a453a897/apps/ai-agent/go.mod)、[微信网关](https://github.com/ai-daming/mamamate/blob/aa4ea37f472788e55a07466528b88d28a453a897/apps/wechat-gateway/go.mod)。[AI Agent 镜像](https://github.com/ai-daming/mamamate/blob/aa4ea37f472788e55a07466528b88d28a453a897/apps/ai-agent/Dockerfile) 起始 Go 为 1.21，需验证能否取得所需工具链 |
| Zvec | Rust ≥ 1.85，edition 2024，Cargo，zvec-rust = 0.5.1 | [Cargo.toml](https://github.com/ai-daming/mamamate/blob/aa4ea37f472788e55a07466528b88d28a453a897/apps/mamamate-zvec/Cargo.toml) 和 [Cargo.lock](https://github.com/ai-daming/mamamate/blob/aa4ea37f472788e55a07466528b88d28a453a897/apps/mamamate-zvec/Cargo.lock)。仅所选模块使用 |

## 2. 按命令追踪隐含依赖

### 前端和浏览器

- **Dashboard 类型检查。** 参照 [Dashboard 工作流](https://github.com/ai-daming/mamamate/blob/aa4ea37f472788e55a07466528b88d28a453a897/.github/workflows/dashboard-tests.yml) 以根锁文件冻结安装前端所需工作区，排除根包、助手和业务工具。[`typecheck`](https://github.com/ai-daming/mamamate/blob/aa4ea37f472788e55a07466528b88d28a453a897/apps/web-admin-dashboard/package.json) 先构建 shared-admin 再运行 TypeScript。单独执行这条命令无需 Chrome 或 JDK。若改用工作区全量安装，需重新检查安装钩子。
- **海报页面。** [Vite 插件](https://github.com/ai-daming/mamamate/blob/aa4ea37f472788e55a07466528b88d28a453a897/apps/web-admin-dashboard/vite.config.ts) 在加载 `posterFonts.css` 时才准备和切分字体。触发该路径时需要 Python 3、[fcntl 文件锁](https://github.com/ai-daming/mamamate/blob/aa4ea37f472788e55a07466528b88d28a453a897/apps/web-admin-dashboard/scripts/run-with-font-lock.py)、cn-font-split 及可用的原生库、可写生成目录。普通类型检查不能证明字体构建成功。Windows 原生环境需单独核对该锁机制。
- **浏览器测试。** [Provider Web](https://github.com/ai-daming/mamamate/blob/aa4ea37f472788e55a07466528b88d28a453a897/.github/workflows/provider-web-tests.yml) 和 Dashboard 对应步骤用 Playwright 实际启动 Chrome。Server 的 browser 作业还要检查字体工具原生库、构建 shared-admin 并运行 Java 集成测试。Java Playwright 1.58.0 使用的 Chromium 与前端要求的 Chrome 分别验证。

### Java、网关和容器

| 场景 | 额外条件 | 判断成功的依据 |
|---|---|---|
| `apps/server` 中的 ProviderMediaObjectKeyParserTest | Gradle 的 processResources 依赖 preparePosterFonts，调用 [Python 字体脚本](https://github.com/ai-daming/mamamate/blob/aa4ea37f472788e55a07466528b88d28a453a897/scripts/prepare-poster-fonts.py)。首次需要发行包、依赖与字体来源或有效缓存 | 核对目标用例确实执行。测试本身没有操作字体也可能因资源准备失败 |
| [LlmCallLogMigrationTest](https://github.com/ai-daming/mamamate/blob/aa4ea37f472788e55a07466528b88d28a453a897/apps/server/src/test/java/mamamate/ai/migration/LlmCallLogMigrationTest.java) | Testcontainers 可连接的容器服务及 postgres:16-alpine 镜像 | 该类允许无 Docker 时禁用。缺少目标用例结果必须标为未验证 |
| 飞书网关测试桥与媒体处理 | 测试桥用 Go 编译。音视频处理按入口检查 FFmpeg、ffprobe、动态库和[原生 SILK 测试](https://github.com/ai-daming/mamamate/blob/aa4ea37f472788e55a07466528b88d28a453a897/apps/channel-gateway/internal/gateway/silk_test.go)所需工具 | 测试桥可编译不能证明解码已执行 |

### 助手及其他打包入口

[助手安装钩子](https://github.com/ai-daming/mamamate/blob/aa4ea37f472788e55a07466528b88d28a453a897/apps/mamamate-dsh-host/package.json) 执行 `runtime-control.mjs install`，校验当前 Node，再由 [prepare_runtime.py](https://github.com/ai-daming/mamamate/blob/aa4ea37f472788e55a07466528b88d28a453a897/apps/mamamate-dsh-host/deploy/prepare_runtime.py) 从已准备的 pnpm 工作区离线部署生产依赖。需要可用的依赖存储和 Python 3。部署产生的运行时 `pnpm-lock.yaml` 与仓库根锁文件用途不同。

验证时依次核对部署锁摘要与契约、生产依赖与工作区的对应关系、运行时中的 Node 与 DSH。不能拿根锁文件的摘要代替部署锁摘要。选中 `runtime-control.mjs package` 才要求 Linux x64，并由 [Python 打包程序](https://github.com/ai-daming/mamamate/blob/aa4ea37f472788e55a07466528b88d28a453a897/apps/mamamate-dsh-host/deploy/pack_runtime.py) 生成归档。单独检查前端无需这套打包环境。

[Zvec Linux 打包](https://github.com/ai-daming/mamamate/blob/aa4ea37f472788e55a07466528b88d28a453a897/apps/mamamate-zvec/scripts/package-linux.sh) 使用 Bash、Cargo、ldd、patchelf 和可解析的 libzvec_c_api.so，按自身目标选择架构。[发布准备测试](https://github.com/ai-daming/mamamate/blob/aa4ea37f472788e55a07466528b88d28a453a897/.github/workflows/release-prepare-tests.yml) 另选 Python 3.12 和根 Node 版本。识别发布脚本依赖不会授予生产凭据或发布权限。

## 3. 如何复现项目检查

[Server 工作流](https://github.com/ai-daming/mamamate/blob/aa4ea37f472788e55a07466528b88d28a453a897/.github/workflows/server-tests.yml) 先按基线计算测试计划，再决定哪些范围需要执行或能复用已有证据。应以所选作业的实际步骤判定环境。

| 要复现的范围 | 需要核对的证据 |
|---|---|
| server 作业 | 选中助手打包时核对 Linux x64 的运行时产物。按计划核对媒体工具、Go 测试桥、Java 测试、字体、浏览器与容器条件。额外检查按其独立条件执行 |
| browser 作业 | 同一 Node 版本，使用前端工作区过滤安装。核对 Chrome 启动、共享包构建、JDK 和实际选中的集成测试 |
| 汇总 | 根据本次运行实际选中的 Java 范围及对应尝试收集产物，验证合并覆盖率。不能用两条本地测试代替汇总作业 |

更新清单时先看版本文件、工作流引用、工作区过滤、安装钩子和实际命令。两条命令可以共用同一 Node，又因字体、容器或平台条件而需要不同的机器能力。
