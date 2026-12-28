# MamaMate（妈妈助手）项目环境清单

[返回 Runner 环境设计](runner-environments.zh-CN.md) · [对照 ClickVibe 清单](runner-environment-clickvibe.zh-CN.md)

| 分析对象 | 结果 |
|---|---|
| 仓库与基线 | [ai-daming/mamamate · dev](https://github.com/ai-daming/mamamate/tree/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942) · `f01f8cc4325fb9d3446a645f0aaf1ab0154f0942` |
| 分析范围 | 2026-12-23，四份 GitHub 工作流、Gradle、前端工作区、助手运行时、三个 Go 模块、Rust 服务与相关脚本。未混入本机其他分支的修改 |
| 证据范围 | 已检查声明、脚本、测试夹具、版本与锁文件。未读取线上 ClickVibe 项目的 checks，未在新机安装依赖、连接业务服务或运行测试。下面每一行都是条件性需求 |

**交给新机器的摘要。** 后端做普通 Java 单测，先准备 JDK 21、项目 Wrapper 所需的 Gradle 8.11.1、Python 3 与字体。做 Dashboard 类型检查时只选前端环境。只有涉及助手生产包的本地检查才要求对应的 Linux x64 打包环境。不要给每台机器预装这里列出的所有工具。

## 1. 同一个仓库的版本选择

| 入口 | 版本选择 | 判定依据 |
|---|---|---|
| Dashboard、Provider Web 的独立工作流 | Node 20 系列，至少 20.19.0，pnpm 10 | [Dashboard CI](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/.github/workflows/dashboard-tests.yml#L25-L51) 与 [Provider CI](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/.github/workflows/provider-web-tests.yml#L23-L58) 选 20。根 [pnpm 锁文件](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/pnpm-lock.yaml#L5283-L5285) 的 Vite 7.3.0 要求 `^20.19.0` 或 `>=22.12.0`。二者取交集，20.18 不满足 |
| Server 工作流的浏览器作业 | Node 22.21.1、pnpm 10 | [工作流明确指定](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/.github/workflows/server-tests.yml#L125-L152)。即使也从 Provider Web 目录启动，仍用这个入口的版本 |
| 助手运行时安装与打包 | Node 精确 26.13.0、DSH 精确 0.2.1-rc.2、npm。外层工作区准备还用 pnpm 10 | [运行时契约](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/apps/mamamate-dsh-host/runtime/contract.json) 与 [安装代码](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/apps/mamamate-dsh-host/runtime-control.mjs#L97-L139) 同时约束版本。脚本直接比较当前 Node，随后复制该可执行文件 |
| 其他前端应用 `apps/web` 与 `apps/web-admin-platform` | 根工作区选择 pnpm 10 与兼容 Vite 的 Node。独立构建未见唯一精确 Node 锁定 | [工作区](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/pnpm-workspace.yaml) · [根构建命令](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/package.json) · [应用构建](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/apps/web/package.json) · [平台构建](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/apps/web-admin-platform/package.json)。根 pnpm 命令遵循根锁文件。应用目录另有锁文件时按实际入口区分 |
| Java 服务 | JDK 21，CI 采用 Temurin，Gradle Wrapper 8.11.1，Micronaut 4.10.20 | [编译目标](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/apps/server/build.gradle#L108-L124) · [Wrapper](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/apps/server/gradle/wrapper/gradle-wrapper.properties) · [项目属性](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/apps/server/gradle.properties)。不在全局安装 Gradle 或 Micronaut |
| 渠道网关 | Go 至少 1.27.3，复现项目版本优先用 1.27.3 | [模块](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/apps/channel-gateway/go.mod) · [CI 构建测试桥](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/.github/workflows/server-tests.yml#L90-L105)。其他模块的 Go 版本不覆盖这里 |
| AI Agent 与微信网关 | 两个模块声明 Go 最低 1.23.0，建议工具链 1.24.3 | [AI Agent](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/apps/ai-agent/go.mod#L1-L5) · [微信网关](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/apps/wechat-gateway/go.mod#L1-L5)。各自 Taskfile 的常规构建采用 CGO 关闭的配置 |
| Zvec 向量服务 | Rust 至少 1.85，edition 2024，Cargo，zvec-rust 精确 0.5.1 | [Cargo.toml](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/apps/mamamate-zvec/Cargo.toml) 与 [Cargo.lock](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/apps/mamamate-zvec/Cargo.lock#L921-L922) 版本一致。仅选中该模块时准备 |

这三组 Node 版本是三个执行环境的选择。各进程按入口传递自己的 PATH。不能只在仓库根目录固定一个版本，也无需手工来回切换系统 Node。

## 2. 跟到执行入口才能发现的依赖

### Java、媒体与数据库

| 本轮要执行的入口 | 除基本工具外还需要什么 | 来自哪一步 |
|---|---|---|
| `apps/server` 单独执行 [ProviderMediaObjectKeyParserTest](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/apps/server/src/test/java/mamamate/serviceprovider/media/ProviderMediaObjectKeyParserTest.java) | Python 3，三份指定字体或可用的字体下载源，可写的受管缓存。首次还需 Gradle 发行包和 Maven 依赖源 | [processResources](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/apps/server/build.gradle#L108-L124) 依赖 preparePosterFonts，工作目录转到仓库根，再调用 [字体脚本](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/scripts/prepare-poster-fonts.py)。该用例自身未见容器或浏览器需求 |
| [LlmCallLogMigrationTest](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/apps/server/src/test/java/mamamate/ai/migration/LlmCallLogMigrationTest.java#L17-L23) 等数据库用例 | 除 Java 环境外还需 Testcontainers 可使用的容器服务与 postgres:16-alpine 镜像 | 注解允许无 Docker 时禁用。必须看目标用例的执行结果。既不能把“没运行”当通过，也无需为所有单测安装系统 PostgreSQL |
| `ciTestSuite=server` 或 `browser` | Java Playwright 1.49.0 对应的 Chromium 和可启动所需的系统库，另加选中用例需要的服务 | [构建依赖](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/apps/server/build.gradle#L47-L61) · [两个测试分组](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/apps/server/build.gradle#L191-L211) · [Chromium 安装任务](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/apps/server/build.gradle#L243-L258)。两个分组都会渲染海报，不能只给 browser 分组装 Chromium |
| 渠道网关音视频处理与真实 SILK 解码测试 | FFmpeg 与 ffprobe 须可执行且动态库完整。原生 SILK 助手还需 CGO、C 编译器和解码程序 | [媒体子进程](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/apps/channel-gateway/internal/gateway/media.go#L162-L181) · [实际测试会再次 go build](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/apps/channel-gateway/internal/gateway/silk_test.go#L18-L23) · [编解码说明](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/apps/channel-gateway/README.md#L57-L66)。单纯编译测试桥不等于跑过解码 |

**共用的字体资源。** 字体脚本固定思源黑体常规、粗体与 Noto 彩色表情字体，按摘要校验。新机需要允许的依赖来源或已验证的缓存。将它使用的 XDG_CACHE_HOME 指向受管目录即可，无需访问客户个人字体库。项目资源目录仍在任务副本内。

### 前端与浏览器

| 范围 | 需要准备 | 来源 |
|---|---|---|
| Dashboard `typecheck`、`test:run` | 根 pnpm 冻结安装。类型检查先构建 shared-admin 再运行 TypeScript，常规 Vitest 使用 jsdom | [package.json](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/apps/web-admin-dashboard/package.json#L5-L17) · [单测配置](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/apps/web-admin-dashboard/vitest.config.ts)。不从完整 CI 反推每条定向命令都需要 Chrome |
| Dashboard Vite 构建与海报字体回归 | Python 3、可用的 fcntl 文件锁、Node、cn-font-split 7.4.3、上述字体与可写生成目录 | [Vite 配置](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/apps/web-admin-dashboard/vite.config.ts#L1-L16) 在加载时调用字体脚本和 [进程锁](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/apps/web-admin-dashboard/scripts/run-with-font-lock.py)，再调用 [切片脚本](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/apps/web-admin-dashboard/scripts/prepare-poster-font-slices.mjs)。[海报测试](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/apps/web-admin-dashboard/tests/poster-fonts-build.mjs) 会触发真实构建 |
| Dashboard 独立 CI 与 Provider Web 完整测试 | Node 20.19 起的 20 系列、pnpm 10、仓库锁定的 Playwright 1.58.2、可实际启动的 Chrome。Dashboard 还包含 Python 字体与打包检查 | [Dashboard 作业](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/.github/workflows/dashboard-tests.yml#L42-L77) · [Provider 脚本](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/apps/provider-web/package.json#L6-L16) · [Node Playwright](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/pnpm-lock.yaml#L4663-L4665)。Provider 的 test 串联单元和浏览器命令 |
| Server 工作流浏览器集成 | 选 Node 22.21.1，安装工作区、构建 shared-admin，验证 Chrome，执行上传、会话和助手流程，再准备 JDK 21 与 Java Chromium | [browser 作业](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/.github/workflows/server-tests.yml#L125-L185)。Chrome 通道与 Java 的 Chromium 要分别验证。使用测试专用用户目录 |

### 助手与其他模块

| 执行范围 | 依赖与平台限制 | 来源 |
|---|---|---|
| 助手安装、校验 | 外层 pnpm 安装 host，business-tools 单独 npm ci，运行时再按自己的锁文件 npm ci、应用固定补丁、复制 Node、验证依赖图与版本 | [CI 顺序](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/.github/workflows/server-tests.yml#L54-L82) · [运行时校验](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/apps/mamamate-dsh-host/runtime-control.mjs#L46-L124)。这三处安装不互相替代 |
| 助手生产包 | 在前项基础上必须 Linux x64，使用 Python 3 打包 | [明确的平台判断](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/apps/mamamate-dsh-host/runtime-control.mjs#L133-L150) · [归档脚本](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/apps/mamamate-dsh-host/deploy/pack_runtime.py)。不能对安装、校验或整个 MamaMate 项目统一施加该限制 |
| Zvec 的检查、测试、Linux 打包 | 选 Taskfile 时使用 Task。检查需 rustfmt、Clippy，测试需原生 zvec 库。打包要求 Linux 目标架构、Cargo、bash、ldd、patchelf、可解析的 libzvec_c_api.so | [Taskfile](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/apps/mamamate-zvec/Taskfile.yml) · [打包脚本](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/apps/mamamate-zvec/scripts/package-linux.sh)。这里未发现助手生产包那种 x64 判断 |
| 发布准备脚本测试 | 工作流选 Ubuntu、Python 3.12、rsync、bash | [独立 CI](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/.github/workflows/release-prepare-tests.yml#L20-L30)。版本只归这组测试。没有执行发布 |
| 可选运维脚本 | OSS 上传使用 PyYAML、oss2、阿里云 SDK 等。服务人员媒体迁移另需 psycopg | [上传依赖](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/scripts/requirements-oss-upload.txt) · [迁移依赖](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/scripts/requirements-provider-media-migration.txt)。只识别依赖，不为开发任务提供生产凭据或执行权限 |

## 3. 从清单选出本轮需要的东西

| 场景 | 本地执行需求 | 选择机器与验收边界 |
|---|---|---|
| 只做普通 Java 解析单测 | JDK 21、Wrapper、Python 3、依赖与字体 | Mac 和 Linux 均可进入准备。需要看到目标测试确实执行。此处未包含 DSH 打包 |
| 只做 Dashboard 类型检查 | Node 20 系列且至少 20.19.0，pnpm 10、根锁文件和 shared-admin | 无须为这条命令索取容器或客户浏览器权限 |
| 复现 server-tests 的 server 作业 | 助手打包、知识校验、JDK 21、Gradle、Python、字体、Java Chromium、FFmpeg、ffprobe、Go 网关测试桥及选中用例的容器条件 | 因包含助手生产打包，必须匹配 Linux x64。CI 的 `mamamate-ci` 只是机器标签，不能证明某台新机器已经具备上述条件 |
| 复现 server-tests 的 browser 作业 | 使用独立的浏览器组合，和 server 作业分开选 Node | 同一候选需要两组时必须分别运行。最终 [汇总作业](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/.github/workflows/server-tests.yml#L191-L224) 还要取得两组对应运行的产物并验证合并覆盖率。两个项目级定向测试不能替代它 |

## 4. 已核对与待验证

- **可直接复核的版本一致性。** 实际读取该提交的 [运行时锁文件](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/apps/mamamate-dsh-host/runtime/package-lock.json)，计算 SHA-256 为 `2af269da614e8c958b527bb5f6fe101796fafa8f70d63db5bd9568080745c72d`，与契约一致。锁定的 DSH 为 0.2.1-rc.2。Wrapper 脚本有可执行位，JAR 已入库。上述事实均不代表已安装成功。
- **版本差异。** [AI Agent Dockerfile](https://github.com/ai-daming/mamamate/blob/f01f8cc4325fb9d3446a645f0aaf1ab0154f0942/apps/ai-agent/Dockerfile#L1-L18) 选择 golang:1.21-alpine，低于该模块声明的 Go 1.23.0。不能只凭基础镜像把它当作就绪环境。是否可自动取得相应工具链、网络是否允许以及实际镜像构建结果仍待验证。仅影响该镜像入口。
- **范围限制。** 未把 docs 下的研究样例作为产品模块。真实渠道、模型配额、服务凭据、私有镜像、首次字体下载、Chrome 启动与 Docker 运行均未验证。实际交付需结合项目已配置的检查选择以上条目。
