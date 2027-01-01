# #1189 项目任务概况「等待依赖」列 — 实页与真实 HTTP 验收证据

Candidate: branch `clickvibe/e9ef91d2836a3d6a880c7160`, HEAD `77759e09`（基于基线 `2a86ebe1`，含 #1188 的 Server 字段），Linux/amd64 生产主机。平台 Linux；macOS 行为未在本机验证（前端为纯 React/jsdom 渲染，无平台分支代码）。

## 分层说明（接口是否真实 Server）

- **Wire 层（原始实现实跑，真实 Server + 真实 HTTP）**：`apps/internal/server/acceptance_1189_wire_test.go`（临时验收测试，验后删除）以 `httptest.NewServer` 起真实 TCP HTTP 服务，跑真实 `Server.Handler`（真实状态投影、真实依赖判定、真实 wire 封装，含 basic auth）。fixture 替身只覆盖远端 issue 源（GitHub 后端读取层），不影响 Server 的统计与判定逻辑。逐场景真实 GET `/api/status?project_tasks=1` 抓取原始响应体。
- **页面层（实页 + 真实 HTTP，回放替身只覆盖 Server 进程）**：`apps/web/src/acc1189.page.test.tsx`（临时验收测试，验后删除）渲染真实 `OpsArea`（`entryLabel="Runner 与 Team"`、`pages={entryPages('runners')}`，与 App.tsx 装配一致），fetch 为真实 undici fetch（仅去掉 undici 不支持的浏览器专用 `cache`/`signal` 选项），指向真实 `node:http` TCP 服务。回放体即上一步真实 Server 抓取的原始 wire。缺失/非法字段两个变体是 Server 层替身（真实 Server 契约上不产生这两种输出）。
- **单元层（原始实现实跑）**：既有提交的 `apps/web/src/opsRuntime.test.tsx`、`apps/web/src/components/ops/ProjectTaskOverview.test.tsx` 覆盖三列渲染、合计、缺失/非法/读取失败的未知展示与刷新恢复（mock fetch，仅覆盖 fetch 层）。
- **浏览器像素级验证：未执行**。环境无 chromium/firefox/playwright（已确认 `which` 与全局模块均缺失），记录为环境缺口；页面级验证以 jsdom 挂载真实组件树 + 真实 HTTP 代替。

## Wire 层原始响应（真实 Server，逐场景）

条目为响应体 `project_tasks` 字段原文（完整响应体存于 `$CV_ARTIFACT_DIR/1189/*.json`，抓取命令见下）：

1. **依赖链 1/0/4 + 健康零值 + 多项目**（`1-chain-1-0-4.json`）：demo 五单链 d1→…→d5，d1 执行中，其余四单依次等待依赖；gamma 一单待领取。
   `demo: running 1, available 0, waiting_dependencies 4`；`gamma: running 0, available 1, waiting_dependencies 0`
2. **依赖解锁后刷新**（`2-unlock-refresh.json`）：d1 关闭后，同一真实刷新入口重新读取。
   `demo: running 1, available 1, waiting_dependencies 3`；`gamma: running 0, available 1, waiting_dependencies 0`
3. **依赖源读取失败**（`3-read-error.json`）：demo 依赖 Get 注入失败。
   `demo: running 1`，`available` 与 `waiting_dependencies` 均省略，带 `waiting_dependencies_error: "等待依赖统计读取失败： eligibility(d2): dependency #d1: read lost"`（单行、有界）；`gamma: running 0, available 1, waiting_dependencies 0` 不受影响。
4. **恢复**（`4-recovered.json`）：`demo: running 1, available 1, waiting_dependencies 3`，诊断全部消失。
5. **零值**（`5-zero-wait-gamma.json`）：gamma 行 `waiting_dependencies 0` 显式上 wire（不是缺失）。
6. **旧 envelope 兼容**（`6-plain-status-envelope.json`）：不带 `project_tasks=1` 的 `/api/status` 不含 `project_tasks`/`waiting_dependencies` 字段。

抓取命令：`cd apps && CV_ACC_DIR_1189=$TMPDIR/acc1189 go test ./internal/server/ -run TestAcceptance1189Wire`（真实 `net/http` GET + basic auth，日志 `$CV_ARTIFACT_DIR/1189/1189-wire-test.log`）。

## 页面层断言结果（真实 OpsArea + 真实 HTTP 回放）

- 表头为「项目 / 执行中 / 待领取 / 等待依赖」，行 testid `project-task-row`，合计行 `project-task-total`。
- 场景 1：行 `[demo,1,0,4]`、`[gamma,0,1,0]`；合计 `[合计,1,1,4]`（按列求和）。
- 场景 2（点击页面自带「手动刷新运行态」按钮刷新）：行 `[demo,1,1,3]`、`[gamma,0,1,0]`；合计 `[合计,1,2,3]`。
- 场景 3：demo 行等待依赖单元格 `—demo：等待依赖统计读取失败： eligibility(d2): dependency #d1: read lost`（页面可辨识受影响项目与原因），待领取单元格同样未知；合计为 `[合计,1,—,—]`；gamma 行三列数值保持可见。
- 场景 4：刷新后恢复 `[demo,1,1,3]`、`[gamma,0,1,0]`、合计 `[合计,1,2,3]`。
- 缺失字段变体：demo 行 `—demo：缺少等待依赖工单数。`，合计等待依赖 `—`；gamma 行 `0` 仍显示。
- 非法字段变体：demo 行 `—demo：等待依赖工单数格式异常。`，合计等待依赖 `—`；随后用场景 4 原始 wire 刷新恢复。
- 运行结果：`2 passed (2)`，日志 `$CV_ARTIFACT_DIR/1189/1189-page-test.log`。

## 前端测试与构建

- `npm test`（apps/web）：130 个测试文件 1599 个测试全部通过（`$CV_ARTIFACT_DIR/1189/1189-frontend-tests.log`）。
- `npm run build`（tsc -b && vite build）：成功（`$CV_ARTIFACT_DIR/1189/1189-frontend-build.log`）。

## 未执行 / 限制

- 真实浏览器（chromium/firefox）像素级页面验证未执行：环境无浏览器二进制，也未安装 playwright；未把未执行项报为通过。
- 真实 `clickvibe-server` 二进制整机启动 + 真实 GitHub 后端工单链路未执行：依赖判定与 wire 由真实 Server 代码（包内真实 Handler + 真实 HTTP）覆盖，fixture 只替代远端 issue 源。
