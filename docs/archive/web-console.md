# ClickVibe 独立 Web Console 架构设计

> **历史归档**　旧版 Daemon 内嵌控制台的设计稿。独立版 Web Console 由 Server 提供，职责见[统一架构设计](../design/standalone.md)。

> **关联文档**：[daemon.md](../design/daemon.md) · [actor-orchestration.md](../design/actor-orchestration.md) · [hot-upgrade.md](../design/hot-upgrade.md) · [browser-qa.md](../design/browser-qa.md) · [roadmap.md](../roadmap.md)

---

## 1. 背景与定位

ClickVibe 的执行与调度底座已经完全收敛到独立 Go 常驻服务 `apps/daemon`（Actor + Mailbox + Hot-Upgrade），日常业务需求讨论入口也已收敛到飞书「点点」（`apps/feishu-bridge`）。旧版寄生于 DSH 的前端（`src/client/`）受宿主插槽与样式限制，且仍停留在 Actor / Hot-Upgrade 之前的协议契约，已不适合作为工程控制台继续演进。

### 目标
1. **脱离 DSH 独立运行**：建设独立的 `apps/web-console` 单页应用，通过 `//go:embed` 内嵌进 `clickvibe-daemon` 单二进制，启动 daemon 即自带控制台，零额外运维进程。
2. **原生响应式（Desktop + Mobile）**：兼顾电脑端高信息密度盯盘（三栏深潜、流式日志）与手机端单手随时查看/介入（如在 `https://console.example.com` 上快速 `reply`、`steer`、`approve_merge` 或执行 `drain`）。
3. **面向 AI 时代可扩展**：围绕 Agent 执行轨迹（Reasoning / Tool Calls / Actor 树 / Mailbox / Streaming Turns）选型，组件源码落库、语义清晰，便于后续由 AI Coding Agent（包括 ClickVibe 自身）持续迭代扩展（如接入 SeekWell 成本看板、QA 截图回放、多机节点视图）。
4. **严格遵守工程不变量**（见仓库 `AGENTS.md`）：
   - 读路径隔离：新增控制台查询接口不侵入 `lead` / `review` / `merge` 执行热路径；
   - 不吞错：所有 API / SSE 失败向界面透出单行、脱敏、可定位的错误摘要；
   - 写操作不盲目重试：所有 `PUT/POST` 携带 `Idempotency-Key` 与乐观锁（`revision` / `If-Match`），由用户显式确认重试；
   - Actionable Failure UX：严格按任务当前 `state` 与 `pending_effect` 仅展示合法操作按钮；
   - 失败路径可测：单测与 `browser-qa` 均覆盖失败态与边界态。

### 非目标（首版不做）
- 不在首版实现多节点聚合网关（前端只认相对路径 `/api/v1/*`，未来多节点时可将同一份静态产物挂到聚合网关，零返工）；
- 不在首版将飞书「点点」需求讨论迁入网页；
- 不新增独立于主 SSE 之外的 WebSocket 服务。

---

## 2. 总体架构与公网部署拓扑

```mermaid
flowchart LR
  User["Desktop / Mobile Browser\n(PWA 独立窗口)"]
  Edge["可选公网入口 (如 console.example.com)\nCaddy / Cloudflare Tunnel + Access"]
  Daemon["clickvibe-daemon (单二进制)\n默认 127.0.0.1:7857"]
  API["/api/v1/*\nBearer Token 鉴权 + SSE"]
  UI["/* (internal/webui)\ngo:embed 静态资源 + SPA Fallback"]
  DB[("SQLite\ntasks / runs / actors / mailbox")]
  Logs[("Runlog NDJSON\n+ Prompt Markdown")]

  User -->|"HTTPS"| Edge -->|"HTTP + SSE"| Daemon
  User -.->|"本机/SSH转发"| Daemon
  Daemon --> API
  Daemon --> UI
  API --> DB
  API --> Logs
```

### 2.1 公网部署（如 `https://console.example.com`）关键约束
1. **相对路径零硬编码**：前端所有请求统一使用相对路径 `/api/v1/...`，同一份编译产物在 `127.0.0.1:7857` 与 `https://console.example.com` 零修改运行。
2. **鉴权与安全边界**：
   - `internal/webui` 提供的静态 HTML/JS/CSS 免鉴权加载；
   - 所有 `/api/v1/*` 严格维持现有恒定时间 Bearer Token 校验（`apps/daemon/internal/api/api.go`）；
   - 浏览器首次访问弹出极简 Token 登录框，调用 `GET /api/v1/node/info` 校验通过后存入 `localStorage`（支持右上角随时退出清除）；
   - **禁止使用原生 `EventSource` 并在 URL query 中携带 token**。SSE 必须使用 `fetch` + `ReadableStream` 发送 `Authorization: Bearer <token>` 与 `Last-Event-ID`；
   - 暴露到公网域名时，推荐在反代层叠加 **Cloudflare Access** 或 **Tailscale** 作为前置身份门禁。
3. **SSE 穿透与热升级无感续传**：
   - Daemon 现有 `/api/v1/events/stream` 已输出 `X-Accel-Buffering: no`、15s `: keep-alive` 心跳与 `retry: 3000`；
   - 若使用 Nginx 反代，需配置 `proxy_buffering off;` 与长 `proxy_read_timeout`；Caddy 与 Cloudflare Tunnel 默认友好；
   - Daemon 热升级期间 `http_shutdown.go` 会主动断开旧连接，前端 `fetch-SSE` 客户端按退避重连并携带上次 `Last-Event-ID`；若收到 `event: resync`，自动刷新 `GET /api/v1/tasks` 与当前详情快照，做到用户无感。

---

## 3. 技术选型与目录布局

### 3.1 前端技术栈（`apps/web-console`）

| 层次 | 选型 | 选型理由 |
| :--- | :--- | :--- |
| 构建与框架 | **Vite 6+ / React 19 / TypeScript** | 纯静态 SPA 打包产物小、HMR 极快、适配 `go:embed` |
| 样式与组件 | **Tailwind CSS v4 (`@tailwindcss/vite`) + shadcn/ui (Base UI) + Lucide Icons** | CSS-first 零冗余配置；shadcn 组件源码直接落库，AI Agent 可直接阅读修改、零黑盒；Base UI 为 2026 默认原语层 |
| Agent 专用展示 | **Vercel AI Elements** + **`Trace` 原语** | 同为源码落库模式，直接提供 `<Reasoning/>`、`<Tool/>`、`<PromptInput/>` 与 `TraceCollapsible`，天然契合 Actor 执行轨迹 |
| 流式 Markdown / 代码 | **Streamdown** | 专为 AI 流式输出设计，增量修复未闭合 Markdown，内置 Shiki 语法高亮、GFM 表格与 Mermaid 图 |
| 服务端状态 & 实时流 | **TanStack Query v5 + `fetch` SSE** | 初始快照进 Query 缓存，SSE 增量事件直接更新或局部失效缓存；`fetch` 流安全携带 Bearer Header |
| 客户端状态 | **Zustand** | 管理 Token 会话、当前选中 Actor/Turn、视图模式（看板/列表）、过滤条件，极简无样板 |
| 长日志虚拟滚动 | **TanStack Virtual** | 支撑万行级 Agent NDJSON 日志 60fps 滚动，开启动态高度测量与底部追尾（`anchorTo: 'end'`） |
| 路由 | **TanStack Router**（或 React Router v7） | URL 同步任务 ID、选中 Run/Actor 与 Tab 状态，支持直接分享深链接 |
| 代码规范 | **pnpm + Biome** | 复用仓库根级 `pnpm` 与 `biome.json` |

### 3.2 目录布局与构建解耦

```text
apps/
├── web-console/                      # 独立前端工程
│   ├── package.json
│   ├── vite.config.ts                # dev 态 proxy /api/v1 -> http://127.0.0.1:7857；build 输出至 ../daemon/internal/webui/dist
│   ├── public/manifest.webmanifest   # PWA 独立窗口支持（可固定到 macOS Dock / 手机主屏）
│   └── src/
│       ├── api/                      # typed client、fetch-SSE、idempotency helper
│       ├── components/ui/            # shadcn/ui (Base UI) + Trace + AI Elements
│       ├── features/
│       │   ├── cockpit/              # 驾驶舱：节点条、Attention 置顶、泳道/列表
│       │   ├── task-detail/          # 任务深潜：Actor 树、Mailbox、Trace 日志、操控台
│       │   ├── settings/             # 节点并发与仓库热配置
│       │   └── stats/                # 7d/30d 统计视图
│       └── lib/log-normalizer.ts     # 统一解析 pi/codex/claude/acp 原始 NDJSON detail
└── daemon/
    └── internal/webui/
        ├── webui.go                  # //go:embed all:dist + SPA Fallback Handler
        └── dist/index.html           # 仓库内保留极简占位页，确保纯 Go 单测无需前端构建
```

- **纯 Go 验证不受影响**：运行 `cd apps/daemon && go test ./...` 无需安装 Node 或构建 `apps/web-console`。
- **完整发布构建**：`pnpm --dir apps/web-console build && cd apps/daemon && go build ./cmd/clickvibe-daemon`。

---

## 4. Daemon 后端最小增量契约

现有 `/api/v1/*` 已覆盖任务、Run 树、日志分页、Prompt、节点配置/drain/shutdown、仓库热配置、统计与 SSE。控制台只需补充以下 **3 处最小只读/托管增量**，不触碰调度与执行热路径：

### 4.1 新增 `GET /api/v1/tasks/{id}/actors`
- **认证**：Bearer Token（与其余 `/api/v1/*` 一致）。
- **语义**：只读查询指定任务的 `task_actors` 与 `actor_mailbox` 历史。
- **Query 参数**：`?mailbox_limit=200`（默认 `200`，最大 `1000`）。
- **响应 JSON**：
  ```json
  {
    "task_id": "issue-252",
    "actors": [
      {
        "id": "issue-252:lead",
        "task_id": "issue-252",
        "role": "lead",
        "label": "lead",
        "backend": "codex",
        "model": "gpt-5.4",
        "state": "running",
        "worktree_path": "/path/to/wt",
        "base_sha": "723feb8",
        "target_files": ["apps/web/..."],
        "changed_files": ["apps/daemon/internal/api/actors.go"],
        "last_action": "bash: go test ./...",
        "last_summary": "",
        "created_at": 1796400000000000000,
        "updated_at": 1796400120000000000,
        "closed_at": 0
      }
    ],
    "mailbox": [
      {
        "id": 18,
        "task_id": "issue-252",
        "from_actor_id": "human",
        "to_actor_id": "issue-252:lead",
        "kind": "steer",
        "interrupt": false,
        "payload": "{\"text\":\"优先保留手机端底部操作条\"}",
        "status": "delivered",
        "created_at": 1796400050000000000,
        "delivered_at": 1796400052000000000
      }
    ]
  }
  ```
- **Store 层改动**：
  - 为 `store.Actor`（`apps/daemon/internal/store/actors.go`）补齐 JSON struct tags（或使用独立 API DTO，避免泄露 `session_dir` 等敏感路径）；
  - 在 `actor_mailbox.go` 新增只读方法 `ListActorMessages(ctx, taskID, limit)`（按 `id ASC` 返回最近 N 条，涵盖 `pending` / `delivered` / `dropped`）。

### 4.2 `GET /api/v1/node/info` 增补热升级告警字段
- 增补 `"unattached_runners": <int>`，当热升级后存在未被接管的孤立运行中进程导致调度暂停时，前端顶部节点条立即给出醒目告警提示。

### 4.3 `internal/webui` 静态托管与 SPA Fallback
- 挂载在 `api.go` 的 `ServeMux` 根路径 `/`（优先级低于 `/api/v1/*`）：
  1. 若请求路径以 `/api/` 开头且未命中任何已注册 API 路由，必须返回 JSON `404`（`{"error":{"code":"not_found","message":"..."}}`），**绝不返回 `index.html`**；
  2. 命中物理静态文件（如 `/assets/index-*.js`）：返回文件内容并附加 `Cache-Control: public, max-age=31536000, immutable`；
  3. 其余前端路由（如 `/tasks/issue-252`、`/settings`）：返回 `index.html`，附加 `Cache-Control: no-cache`。

### 4.4 日志实时追尾与多驱动归一化策略
- **追尾机制**：不新建日志专用 SSE 通道。选中运行中的 `run_id` 后，前端先拉取 `GET /api/v1/tasks/{id}/runs/{run_id}/logs?offset=0&limit=500`；随后主 SSE 收到同一 `run_id` 的 `run.progress` 或 `run.finished` 时，按上次响应头 `X-Next-Offset` 增量拉取新行并追加进缓存。
- **多驱动归一化（`apps/web-console/src/lib/log-normalizer.ts`）**：
  - 统一消费 `runlog.Entry`（`ts`, `type`, `detail`, `tokens_in`, `tokens_out`）；
  - 将 `pi` / `codex` / `claude` / `acp` 的原始 `detail` 映射为统一的展示块：`thinking`（可折叠思考）、`tool`（bash/file_read/file_edit 命令、参数、耗时与输出）、`message`（Streamdown 渲染）、`stderr`（错误高亮）、`result`（收尾摘要与改动文件）；
  - 保留「原始 NDJSON」一键切换，确保排查底层驱动异常时不丢失任何原始字节。

---

## 5. 响应式信息架构与交互规范（Desktop + Mobile）

### 5.1 响应式断点与布局策略

| 断点 | 导航形态 | 驾驶舱 (`/tasks`) | 任务深潜页 (`/tasks/:id`) |
| :--- | :--- | :--- | :--- |
| **Desktop (`>= 1024px`)** | 左侧精简侧边栏（220px，可折叠）+ 顶部节点状态条 | 置顶 Attention 告警带 + 可切换泳道看板 / 高密度表格 | **三栏分屏**：左（Actor 树 & Mailbox 280px）｜中（Trace 日志流 自适应）｜右（上下文与操控台 320px） |
| **Tablet (`640px – 1023px`)** | 顶部导航栏 + 折叠节点条 | 2 列卡片网格 | 左右两栏（操控台收进右侧抽屉 Drawer） |
| **Mobile (`< 640px`，含 375–390px)** | 顶部单行极简 Header（绿点状态 + 槽位徽章 + 节点菜单）+ **底部固定 4-Tab 导航栏**（驾驶舱 / 待介入 / 配置 / 统计） | 单列高信息密度卡片（Attention 优先、单手可点快速操作） | **Master-Detail 全屏页**（顶部带 `← 返回` + 状态徽章）+ 横向分段 Tab（`日志与轨迹` / `Actor 与信箱` / `操控与详情`）+ **底部吸顶快捷输入条**（`Steer` / `Reply`） |

**移动端硬性约束**：
- 所有主视图在 `360px` 宽下禁止出现水平页面滚动条（表格与长代码块仅局部 `overflow-x-auto`）；
- 所有可点击按钮最小触控热区 `>= 40px`（`min-h-10`），文字最小 `12px`（`text-xs`）；
- 窄屏顶部不堆叠多行筛选器——搜索与筛选折叠进单一“筛选”抽屉按钮。

### 5.2 状态感知的操控矩阵（Actionable Failure UX）

前端严格按 `task.state` + `task.pending_effect` 决定渲染哪些操控按钮，绝不展示非法操作：

| 任务 `state` | `pending_effect` | 允许展示的操作 | 接口与保护 |
| :--- | :--- | :--- | :--- |
| `running` / `reviewing` | 任意 | **发送 Steer**（引导方向）、**Cancel**（二次确认） | `POST /steer`（带 `Idempotency-Key`）；`POST /actions/cancel` |
| `needs_input` | 任意 | 展示 `attention.prompt_text` + **Reply 输入框**、**Cancel** | `POST /reply`（带 `attention_id` + `revision` + `Idempotency-Key`） |
| `ready_to_merge` | 任意 | 展示 PR 链接与 `review_report` + **Approve Merge**、**Reply（打回意见）**、**Cancel** | `POST /actions/approve_merge` / `POST /reply`（带 `attention_id` + `revision`） |
| `reconcile` | `merge:*` | 展示脱敏 `reconcile_reason` + **Resume**、**Resolve Unmerged**、**Cancel** | `POST /actions/{resume\|resolve_unmerged\|cancel}` |
| `reconcile` | 非 `merge:*` 或空 | 展示脱敏 `reconcile_reason` + **Resume**、**Cancel**（**严禁显示 Resolve Unmerged**） | `POST /actions/{resume\|cancel}` |
| `queued` / `waiting_deps` | — | **Cancel**（若 `waiting_deps`，高亮展示 `depends_on` 阻塞项） | `POST /actions/cancel` |
| `merging` / `merged` / `cancelled` | — | 只读展示（PR 链接、归档日志、Actor 复盘） | — |

### 5.3 节点级操控安全约束
- `Drain (stage / task)` 与 `Undrain`：点击后弹简洁确认并说明差异（`stage` 允许当前阶段收尾后停，`task` 等整单完成）；
- `Hard Stop`（`POST /api/v1/node/shutdown?kill_runners=true`）：必须置于二级菜单并要求用户显式二次确认，提示将 `SIGKILL` 所有运行中子进程。

---

## 6. 基于 `browser-qa` 的端到端验收方案

结合已上线的 [browser-qa.md](../design/browser-qa.md)（`clickvibe-daemon browser-qa --scenario PATH`），`apps/web-console` 的每个里程碑都必须配备可自动运行的 QA 场景（使用本地测试/mock daemon 作为托管 `service`），并纳入 Reviewer 独立复跑门禁：

1. **托管服务启动契约**：QA 启动脚本以 `HOST=127.0.0.1 PORT=0` 监听，原子写入 `BROWSER_QA_PORT_FILE`，暴露 `/healthz` 供 `browser-qa` 轮询就绪；使用内存/临时 SQLite 测试夹具，不依赖真实 GitHub/LLM 凭据。
2. **必测断言清单**：
   - **认证与错误路径**：无效 token 返回明确错误提示（不静默吞错）；有效 token 登录后进入驾驶舱；API 500/409 冲突时展示脱敏错误摘要；
   - **实时 SSE**：注入模拟 `task.updated` / `run.progress` 事件，断言页面不刷新即可更新状态与日志；
   - **状态感知操控矩阵**：验证非 `merge:*` 的 `reconcile` 任务不渲染 `Resolve Unmerged` 按钮；验证 `needs_input` 提交 `reply` 后携带 `Idempotency-Key` 并更新视图；
   - **零异常门禁**：`browser-qa` 报告的 `console_errors`、`page_errors`、`failed_requests` 均为空，并保留截图证据。
   - **双视口检查**：在 Playwright 场景中覆盖桌面宽度与移动端窄屏布局回归（或通过单测 + 场景分别验证）。

---

## 7. 里程碑拆分（M1–M4）

| 里程碑 | 核心交付内容 | 验收标准 |
| :--- | :--- | :--- |
| **M1｜后端增量 + Web 骨架与鉴权** | ① `GET /api/v1/tasks/{id}/actors`（含 mailbox）与 `node/info` 补 `unattached_runners`；② `internal/webui` embed + SPA Fallback；③ `apps/web-console` 骨架（Vite+React19+Tailwind v4+shadcn Base UI）、Token 登录门禁、fetch-SSE 客户端（含重连与 `resync`） | `cd apps/daemon && go test ./...` 全绿；`/api/v1/unknown` 返回 JSON 404；前端深链接刷新不 404；`browser-qa` 验证登录成功与错误 token 提示 |
| **M2｜响应式驾驶舱 + 节点/仓库操控** | 全局任务看板/列表（Desktop + Mobile 底部导航）、Attention 置顶区、节点控制条（`drain`/`undrain`/`scan`/并发配置）、仓库配置页（`If-Match` ETag）、Stats 统计页 | SSE 实时刷新状态；失败态（409 ETag 冲突、网络断开）单测全覆盖；`browser-qa` 桌面/移动主流程全绿 |
| **M3｜任务深潜页（Actor 树 + Trace 日志 + 操控台）** | Actor 树 + Mailbox 时间线、多驱动 NDJSON Normalizer + AI Elements/Trace/Streamdown/TanStack Virtual 万行虚拟滚动日志 + Prompt 查看 + 严格按状态矩阵渲染的操控台 | 万行日志流畅滚动且底部自动追尾；运行中任务按 `run.progress` 增量拉新日志；`reconcile` 按钮矩阵单测与 `browser-qa` 全绿 |
| **M4｜公网与日常体验打磨** | PWA Manifest（可安装到 macOS Dock / 手机主屏）、深浅色主题切换、快捷键（`Cmd+K` 全局搜索）、`console.example.com` 反代配置模板（Caddy / Cloudflare Tunnel） | `https://console.example.com` 反代下 SSE 不断流、热升级无感重连、手机与桌面 PWA 独立窗口体验完整 |
