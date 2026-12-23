# macOS Team 三语言入口验收

[GitHub #827](https://github.com/ai-daming/clickvibe/issues/827) 的三语言分项使用 `TestAcceptanceRunnerLanguages`。同一个夹具通过 Team 的模型会话启动、已配置 shell fallback 的 `cv_exec` 和正式项目检查各跑一次。模型会话用确定性的 shell 充当模型客户端，无需模型服务账号。`cv_exec` 和项目检查从夹具归档中读取各自的 stdout，命令后半段出错时仍可核对前面的运行结果。

## 复验

使用 macOS、满足 `apps/go.mod` 的 Go 工具链、Node.js/npm、JDK 17 或以上版本、Git、curl 和 unzip。需要访问 Go 模块代理与校验服务、npm 公共仓库和 Maven Central。原版模式需要可启动 `/usr/bin/sandbox-exec` 的非嵌套会话。

在仓库根目录执行以下命令。工作区和缓存位于新建的验收临时根目录。外层用于编译 Go 测试的缓存和 Team 内共享的 Go 编译缓存也相互独立。每个入口最多运行四分钟。

```sh
(
  set -eu
  accept_root=$(mktemp -d "${TMPDIR:-/tmp}/cv-languages.XXXXXX")
  trap 'chmod -R u+w "$accept_root"; find "$accept_root" -depth -delete' EXIT
  mkdir "$accept_root/home"
  cd apps
  env -i PATH="$PATH" HOME="$accept_root/home" TMPDIR="$accept_root" \
    GOCACHE="$accept_root/go-build" GOMODCACHE="$accept_root/go-mod" \
    GOENV=off GOFLAGS=-modcacherw ACCEPT_RUNNER_LANGUAGES=native \
    go test -timeout 13m -count=1 -v ./internal/team -run '^TestAcceptanceRunnerLanguages$'
)
```

在嵌套环境记录原版失败后，可把 `ACCEPT_RUNNER_LANGUAGES` 改为 `substitute` 复验程序运行及缓存落点。替换模式只在测试进程内替换 `sandbox-exec` 启动器，继续使用原有 Team 入口和缓存环境。原版模式启动失败会直接报错。常规测试不会触发这些联网项目。

## 检查内容

| 工具 | 运行命令 | 由父测试核对的产物 |
| --- | --- | --- |
| Go | `go mod download github.com/google/uuid`，`go run .` | 各成员的 `$TMPDIR/go-mod/.../v1.6.0.zip` 和共享的隔离 `GOCACHE` 编译产物 |
| TypeScript | `npm install --no-audit --no-fund --ignore-scripts --no-package-lock`，`./node_modules/.bin/tsc main.ts`，`node main.js` | 各成员的 `$TMPDIR/npm/_cacache/content-v2` 文件 |
| Java | `./mvnw --version`，`./mvnw -B -q compile`，`java -cp "target/classes:$gson" Main` | 各成员的 `$TMPDIR/maven/wrapper/dists/apache-maven-3.9.11-bin/*/` 内的发行包 ZIP 和解压后的 Maven core JAR，以及 `$TMPDIR/maven-repo/com/google/code/gson/gson/2.13.2/gson-2.13.2.jar` |

模型会话、`cv_exec` 和项目检查分别使用 `tmp/model`、`tmp/exec` 和 `tmp/@checks`。Go 编译缓存由三个入口共享。每个入口从空的成员缓存开始，检查程序实际输出、非空缓存文件以及隔离 home 下的默认缓存目录。Java 使用 Apache 发布的 Maven Wrapper 3.3.4 `bin` 包中的脚本与 JAR。Maven 发行包由 Wrapper 下载，`MAVEN_USER_HOME` 指向发行包缓存的上级目录，`MAVEN_OPTS` 的 `maven.repo.local` 指向依赖仓库。夹具脚本位于 [runner-languages.sh](../../apps/internal/team/testdata/runner-languages.sh)。

## 本次环境和边界

macOS 27.3（26C62）arm64，Go 1.27.4、Node.js 26.13.1、npm 11.20.0、TypeScript 5.9.3、Oracle JDK 21.0.11、Maven 3.9.11。原版模式的三个入口均在启动时返回退出码 71，诊断为 `sandbox-exec: sandbox_apply: Operation not permitted`。非嵌套 macOS 下的原版 Team 沙箱实跑待验证。

替换启动器后，`TestAcceptanceRunnerLanguages` 的三个子测试均通过，合计 142.75 秒。

| 入口 | Go | TypeScript | Java（官方 `bin` Wrapper） |
| --- | --- | --- | --- |
| 模型会话 | 运行成功，模块 ZIP 写入 `tmp/model/go-mod` | 编译运行成功，npm 产物写入 `tmp/model/npm` | 编译运行成功，发行包与 Gson 分别写入 `tmp/model/maven/wrapper/dists` 和 `tmp/model/maven-repo` |
| `cv_exec` | 运行成功，模块 ZIP 写入 `tmp/exec/go-mod` | 编译运行成功，npm 产物写入 `tmp/exec/npm` | 编译运行成功，发行包与 Gson 分别写入 `tmp/exec/maven/wrapper/dists` 和 `tmp/exec/maven-repo` |
| 项目检查 | 运行成功，模块 ZIP 写入 `tmp/@checks/go-mod` | 编译运行成功，npm 产物写入 `tmp/@checks/npm` | 编译运行成功，发行包与 Gson 分别写入 `tmp/@checks/maven/wrapper/dists` 和 `tmp/@checks/maven-repo` |

三个入口均产出 9,278,421 字节的 Maven 发行包 ZIP、713,140 字节的解包后 Maven core JAR 和 289,901 字节的 Gson 依赖 JAR。Go UUID 模块 ZIP 均为 31,981 字节。

本次最初也实跑了 Apache Maven Wrapper 3.3.4 的 `only-script` 变体。该版本使用无模板参数的 `mktemp -d` 暂存发行包。本机用显式 `TMPDIR` 调用系统 `mktemp -d` 仍试图写 Darwin 的 `/var/folders/.../T`，被外层沙箱拒绝；带成员目录绝对模板的 `mktemp -d "$TMPDIR/explicit.XXXXXX"` 在同一环境成功。三个入口的 `only-script` 均在下载发行包之前失败。验收夹具选用官方 `bin` 变体，对 `only-script` 的冷启动兼容性单独保留上述观察。 [Apache 的 only-script 启动脚本](https://github.com/apache/maven-wrapper/blob/maven-wrapper-3.3.4/maven-wrapper-distribution/src/resources/only-mvnw)

[#827](https://github.com/ai-daming/clickvibe/issues/827) 记录了已有替换启动器下的 macOS 三语言项目检查。本次复用项目检查作对照，把相同项目运行扩展到模型会话与 `cv_exec`，并从进程外独立核对 Wrapper 发行包与 Maven 依赖仓库。
