# Browser QA

> 本文记录 v1.x 设计，旧版源码路径相对于 [main 分支的 apps 目录](https://github.com/ai-daming/clickvibe/tree/main/apps)。

Lead、Worker 和 Reviewer 可以在各自的 Git worktree 中按需运行无头 Chromium。使用仓库原有的应用启动命令和本地测试数据，按 Issue 的验收条件编写场景。

## 准备 Linux 节点

在 Daemon 运行环境中配置可用的 Node.js、Playwright 1.61.1 和配套的 Chromium。浏览器及系统依赖在准备节点时安装，一次 QA 执行无需下载安装任何依赖。以下命令中的用户主目录应属于运行 Daemon 的账户。

```sh
qa_runtime="$HOME/.local/share/clickvibe-browser-qa"
npm install --prefix "$qa_runtime" --no-audit --no-fund playwright@1.61.1
"$qa_runtime/node_modules/.bin/playwright" install --with-deps --only-shell chromium
export BROWSER_QA_PLAYWRIGHT_DIR="$qa_runtime/node_modules/playwright"
```

需要安装系统依赖时，由拥有权限的运维账户执行依赖安装。把 `BROWSER_QA_PLAYWRIGHT_DIR` 的绝对值加入 Daemon 服务环境。若给浏览器指定了 `PLAYWRIGHT_BROWSERS_PATH`，安装和执行时保持一致。受限的执行后端需要允许创建本地子进程、监听回环地址以及访问临时目录。

## 运行场景

在待验收的 worktree 运行以下命令。Daemon 会向 Lead、Worker 和 Reviewer 提供 `CLICKVIBE_BROWSER_QA`，其值为当前 Daemon 二进制的绝对路径。直接使用已构建的 `clickvibe-daemon`，或在有 Worker CLI 别名时使用 `cv-worker browser-qa`，也可以运行同一入口。

```sh
"$CLICKVIBE_BROWSER_QA" browser-qa --scenario ./ui-qa.json --timeout 1m
```

如果应用已经在本机运行，场景可以直接提供其回环地址。

```json
{
  "url": "http://127.0.0.1:4173/",
  "steps": [
    { "action": "click", "selector": "#go" },
    { "action": "expect_text", "selector": "#status", "text": "Done" },
    { "action": "expect_visible", "selector": "#receipt" }
  ]
}
```

要让 QA 托管本地服务，场景改用 `path` 和 `service`。命令按 argv 直接从当前目录执行。服务前台运行，通过 `HOST=127.0.0.1 PORT=0` 让系统选端口，监听之后把实际端口原子写入 `BROWSER_QA_PORT_FILE`。QA 收到端口后，轮询 `ready` 指定的回环 HTTP 路径，得到 2xx 再启动浏览器。取消、超时或结束时，QA 关闭本轮浏览器和它启动的服务进程组。服务子进程应留在前台服务的进程组内。

```json
{
  "path": "/",
  "service": { "command": ["node", "qa-server.cjs"], "ready": "/healthz" },
  "steps": [
    { "action": "click", "selector": "#go" },
    { "action": "expect_text", "selector": "#status", "text": "Done" }
  ]
}
```

`expect_text` 匹配可见元素中的完整文本，允许空白差异。`expect_visible` 验证元素可见。场景至少要有一项断言。场景入口使用回环 HTTP(S)，驱动会拦截已路由的外部请求。每次执行使用独立浏览器数据目录。由 QA 启动的服务不会继承 Daemon 的任务上下文和凭据变量，需要本地测试凭据时由测试服务自行配置。

## 验收证据

CLI 将 JSON 打到标准输出，并把 `report.json` 和能取得的 `screenshot.png` 保存到系统临时目录下每轮独有的私有目录。失败和取消返回非零状态。报告包含 Git 提交、执行开始时的工作树修改标记、步骤结果、控制台异常、页面异常和 HTTP 4xx/5xx 或请求失败。发生启动失败时，报告保留原因并省略截图路径。

Lead 和 Worker 汇报时附上场景路径、提交、断言结果及产物路径。Reviewer 从独立 worktree 对候选提交复跑场景，核对报告的 `revision` 和 `worktree_dirty`。临时目录可能随节点清理，持久证据应随验证结果另行留存。

## 真实浏览器测试

在已准备 Chromium 的 Linux 节点，从 `daemon` 运行真实 CLI 用例。

```sh
BROWSER_QA_REAL_TEST=1 go test ./internal/browserqa -run '^TestRealPlaywrightCLI$' -v
```

该用例运行点击和文本断言、复现断言失败和浏览器错误，并对并行执行的两个 worktree 取消其中一轮，核对服务进程、浏览器数据目录与证据。
