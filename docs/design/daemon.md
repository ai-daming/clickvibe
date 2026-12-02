# 组件 2：`apps/daemon`（Go 单二进制自治调度与执行引擎）详细设计

> **文档定位**：组件 2 的独立详细设计规格书（总纲见 [architecture-and-daemon-design.md](../architecture-and-daemon-design.md)）。  
> **当前代码基线**：`codex/clickvibe-v2-fusion` 分支 `apps/daemon/`（已完成基础 Go Daemon 底座；本规格包含最新的 **Lead Agent + `cv-worker` 异构动态调度** 与 **双层日志 / Run Tree 可观测性** 演进设计，供后续迭代直接实施）。

---

## 1. 目标、非目标与技术选型

### 目标（In Scope）
- 以**单个静态二进制**形式运行在任意 Linux / macOS 服务器（如 `daming-ubuntu`），通过 `systemd` 常驻；零 Python、零 DSH、零飞书 SDK 依赖。
- **多 Repo 同机托管**：单进程同时托管多个仓库，严格隔离数据、Worktree、合并锁、GitHub 凭据与运行策略。
- **Opt-out 自动发现**：默认抓托管仓库所有新 Open Issue，仅跳过显式排除的 Issue；按 Repo 公平轮询 + FIFO + `Depends-on` 依赖调度（无优先级概念）。
- **省强模型额度的异构动态执行**：强模型（Codex / Gemini 4 Neon）担任 **Lead Agent** 与独立 **Reviewer**；脏活累活通过内置 **`cv-worker`** 动态并行派发给便宜管够的模型（如 `pi` + `glm-5.3-flash`）。
- **端到端可观测性**：所有 Lead / Worker / Reviewer 形成带 `parent_run_id` 的 **Run Tree**，双层日志同时服务于 **未来看板（人）** 与 **Lead Agent（动态诊断纠偏）**。
- **单通路按需人工介入（HITL）**：内置 `control_api`（SSE/HTTP）与 `github_comment`（零依赖兜底），仅在关键歧义、`manual` 合并审批或异常对账时找人。

### 非目标（Out of Scope）
- 不托管需求前期对话（Intake）或私有草稿队列；
- 不支持优先级插队与「现在开始」；
- 不内置飞书 SDK（飞书由独立可选的 `apps/feishu-bridge` 通过 SSE + HTTP 接入）。

### 技术选型与 6 条核心工程不变量
- **语言与存储**：Go `1.23+` + 纯 Go SQLite（`modernc.org/sqlite`，**零 CGO**，WAL 模式），支持一条命令静态交叉编译 `linux/amd64`、`linux/arm64`、`darwin/arm64`。
- **宿主机外部命令依赖**：仅依赖 `git`、`gh` 以及用户配置的 Agent CLI（`codex` / `pi` / `claude` / `acp`）。
- **必须守住的 6 条不变量**：
  1. **单实例互斥锁**：启动即对 `<database>.lock` 加 `flock` 独占锁，同一数据库禁止双实例。
  2. **去重幂等**：同一 `owner/repo#number` 在重启、重扫、并发下绝不重复建单或重复领单。
  3. **进程身份核对**：记录子进程 `pid + start_time`（进程 marker），启动恢复时先校验真实存活。
  4. **外部副作用不明即进 `reconcile`**：推分支、提 PR、合并期间崩溃导致远端结果不明时，必须进 `reconcile` 等人工核对放行，绝不盲目重放。
  5. **等待态不占槽位**：`waiting_deps`、`needs_input`、`ready_to_merge`、`reconcile` 释放全局 `workers` 并发槽位。
  6. **按 Repo 串行合并守卫**：合并前核对 PR HEAD SHA == `reviewed_sha` + 所需 CI 全绿 + 持有 `(repo, base_branch)` 合并锁。

---

## 2. 包结构规划（`apps/daemon/`）

```text
apps/daemon/
├── cmd/clickvibe-daemon/
│   └── main.go                  # 统一入口：常驻服务 / --status / 恢复命令 / worker 子命令（cv-worker）
├── internal/
│   ├── config/                  # 配置解析、defaults 继承与校验、环境变量密钥读取
│   ├── store/                   # SQLite WAL、Schema 迁移、flock 单实例锁、Run Tree 与事件表
│   ├── github/                  # gh CLI 封装（按 Repo 注入 GH_CONFIG_DIR）
│   ├── discovery/               # 多 Repo 游标扫描、Opt-out 准入、Depends-on 依赖解析
│   ├── scheduler/               # 全局 workers 槽位、单 Repo 上限、Round-Robin + FIFO 公平领单
│   ├── runner/                  # Worktree 隔离、RoleRouter、Lead Agent 会话管理、cv-worker 调度与进程追踪
│   ├── review/                  # 加载 skills/clickvibe-pr-analyze/、独立强模型 Review 门禁
│   ├── merge/                   # (repo, base_branch) 合并锁、SHA/CI 核验、合并执行与对账
│   ├── hitl/                    # FeedbackChannel 接口、control_api 事件通道、github_comment 兜底通道
│   ├── api/                     # Control HTTP API、Bearer 鉴权、Idempotency-Key、持久化 SSE 与日志端点
│   ├── recovery/                # 启动恢复、进程存活校验、reconcile 显式放行原语
│   └── service/                 # 主循环组装与 Repo 热配置管理
├── deploy/
│   ├── clickvibe-daemon.service # systemd 单元模板
│   ├── config.example.json      # 最小可用配置样例
│   └── build-linux.sh           # 交叉编译脚本
└── go.mod
```

> **二进制别名约定**：`clickvibe-daemon worker ...` 与软链/内置别名 `cv-worker ...` 指向同一套子命令实现，部署时自动加入 Lead Agent 的 `PATH`，无需维护第二个二进制。

---

## 3. 多项目 / 多 Repo 支撑设计

### 3.1 配置模型（`defaults` + `repos` 按需覆写）

```json
{
  "node_id": "daming-ubuntu",
  "database": "/var/lib/clickvibe/state.sqlite",
  "work_root": "/var/lib/clickvibe/worktrees",
  "log_root": "/var/lib/clickvibe/logs",
  "log_retention_days": 30,
  "skills_dir": "/opt/clickvibe/skills",
  "workers": 3,
  "poll_interval_seconds": 60,
  "control_api": {
    "enabled": true,
    "host": "127.0.0.1",
    "port": 7857,
    "token_env": "CLICKVIBE_DAEMON_TOKEN",
    "event_retention": 10000
  },
  "defaults": {
    "gh_config_dir": "/etc/clickvibe/gh-default",
    "base_branch": "main",
    "merge_policy": "manual",
    "max_concurrency_per_repo": 2,
    "max_workers_per_task": 3,
    "max_review_rounds": 3,
    "max_task_duration_minutes": 45,
    "max_worker_calls_per_task": 15,
    "max_lead_resumes": 5,
    "worktree_setup_cmd": "",
    "admission": {
      "mode": "all_open",
      "ignore_labels": ["clickvibe:ignore", "draft", "wontfix", "question"],
      "ignore_title_prefixes": ["[WIP]", "[Draft]"],
      "ignore_body_marker": "<!-- clickvibe:ignore -->"
    },
    "feedback_channels": ["control_api", "github_comment"],
    "authorized_responders": ["ai-daming"],
    "roles": {
      "lead": { "backend": "codex", "model": "default" },
      "worker": { "backend": "pi", "model": "zai/glm-5.3-flash" },
      "reviewer": { "backend": "codex", "model": "default" }
    }
  },
  "repos": [
    {
      "repo": "ai-daming/clickvibe",
      "base_branch": "v2",
      "merge_policy": "manual"
    },
    {
      "repo": "ai-daming/side-project",
      "merge_policy": "auto-if-green",
      "max_concurrency_per_repo": 1
    },
    {
      "repo": "company-org/private-app",
      "gh_config_dir": "/etc/clickvibe/gh-company",
      "enabled": true
    }
  ]
}
```

### 3.2 五层硬隔离与公平调度

- **① 数据与游标隔离**：所有任务主键为规范化 `owner/repo#number`（repo 大小写不敏感去重）；`discovery_cursors` 按 `repo` 独立推进。
- **② Git 工作区隔离**：本地缓存 `<work_root>/<owner>__<repo>/repo.git`，单任务独立 worktree `<work_root>/<owner>__<repo>/worktrees/issue-<num>` 及分支 `clickvibe/issue-<num>`。
- **③ 合并锁隔离**：按 `(repo, base_branch)` 加锁，仓库 A 合并绝不阻塞仓库 B。
- **④ 凭据隔离**：执行 `gh`/`git` 时按 repo 注入 `GH_CONFIG_DIR`。
- **⑤ 运行时策略隔离**：`merge_policy`、`roles`、`admission`、`feedback_channels`、`enabled` 支持 Repo 级 API 热覆写（`repo_overrides` 表）。
- **公平调度**：全局并发 ≤ `workers`；单 Repo 并发 ≤ `max_concurrency_per_repo`；空闲槽位优先分配给**活跃槽位最少、其次上次领单最早**的 Repo，Repo 内严格 FIFO（`created_at ASC`）。

---

## 4. Issue 发现与 Opt-out 准入规则

1. **游标扫描**：新接入 repo 初始化 `started_at = now, cursor = now`，仅扫描 `created_at >= started_at` 的新 Open Issue（不翻历史旧 Issue）；每次扫描回溯 10 分钟重叠窗口防漏，`INSERT OR IGNORE` 去重，自动过滤 PR。
2. **默认 `all_open`（Opt-out）**：命中 `ignore_labels`、`ignore_title_prefixes` 或正文 `ignore_body_marker` 则跳过；否则自动入队。
3. **特例 `label` 模式**：仅当某 repo 显式覆盖 `"mode": "label"` 与 `"required_label"` 时启用。
4. **依赖门控**：解析正文 `Depends-on: #N`（及跨仓 `owner/repo#N`）与原生 Sub-Issues 依赖；上游未关闭时停在 `waiting_deps`（不占槽位），上游全部关闭后自动转为 `queued`。

---

## 5. 任务状态机与 SQLite 数据模型

### 5.1 状态机

```mermaid
stateDiagram-v2
  [*] --> waiting_deps: 存在未关闭前置依赖
  [*] --> queued: 无阻塞依赖
  waiting_deps --> queued: 前置依赖全部关闭

  queued --> running: 领单 (占 1 槽位 · Lead Agent 接管)
  running --> needs_input: Lead 识别关键歧义需拍板 (发 HITL / 释放槽位)
  needs_input --> queued: 收到人类答复 (关闭 Attention · 下次 resume Lead)

  running --> reviewing: Lead 自测通过并推 PR 分支 (Lead 退场)
  reviewing --> running: Review 打回 (resume Lead 指挥 Worker 修复)
  reviewing --> needs_input: 达到 max_review_rounds 仍未过 (发 HITL / 释放槽位)
  reviewing --> merging: Review 通过 + CI 绿 + auto-if-green
  reviewing --> ready_to_merge: Review 通过 + manual (发 HITL / 释放槽位)

  ready_to_merge --> merging: 收到 approve_merge (占 1 槽位)
  ready_to_merge --> running: 收到人工修改意见 (注入 Steering · resume Lead 原分支返工)
  merging --> merged: 合并守卫通过并合并成功
  merged --> [*]

  running --> reconcile: 进程异常/结果不明 (发 HITL / 释放槽位)
  merging --> reconcile: 合并结果不明 (发 HITL / 释放槽位)
  reconcile --> queued: 人工核对后显式 resume / resolve

  queued --> cancelled: 人工 cancel
  waiting_deps --> cancelled: 人工 cancel
  needs_input --> cancelled: 人工 cancel
  ready_to_merge --> cancelled: 人工 cancel
  cancelled --> [*]
```

### 5.2 核心 SQLite 表结构（WAL 模式）

| 表名 | 核心字段 | 用途 |
|---|---|---|
| `discovery_cursors` | `repo (PK)`, `started_at`, `cursor`, `enabled`, `last_dispatched_at` | 各 Repo 发现游标与 Round-Robin 时间戳 |
| `tasks` | `id (PK)`, `issue_key (UNIQUE)`, `repo`, `issue_number`, `title`, `state`, `depends_on_json`, `branch`, `pr_number`, `pr_url`, `lead_session_id`, `reviewed_sha`, `review_rounds`, `steering_json`, `reconcile_reason`, `created_at`, `updated_at` | 任务主状态表 |
| `task_runs` | `id (PK)`, `task_id`, `parent_run_id (NULLABLE)`, `role (lead/worker/reviewer/merge)`, `label`, `prompt_path`, `target_files_json`, `backend`, `model`, `session_id`, `attempt`, `pid`, `process_start_time`, `status`, `changed_files_json`, `tokens_in`, `tokens_out`, `duration_ms`, `result_summary`, `log_path`, `started_at`, `finished_at` | **Run Tree 主表**：记录所有 Lead / Worker / Reviewer 的父子分工、进程 marker、日志路径与用量 |
| `attentions` | `id (PK)`, `task_id`, `kind`, `revision`, `prompt_text`, `status (open/resolved)`, `resolved_by_channel`, `response_text`, `external_refs_json`, `created_at`, `resolved_at` | 统一 HITL 待处理事项，保证多通路原子收敛 |
| `repo_overrides` | `repo (PK)`, `config_json`, `etag`, `updated_at` | API 热更新的 Repo 级配置覆写 |
| `api_events` | `id (AUTOINCREMENT PK)`, `type`, `task_id`, `run_id`, `payload_json`, `created_at` | 持久化 SSE 事件流（按 `event_retention` 裁剪） |
| `idempotency_keys` | `key (PK)`, `method`, `route`, `payload_hash`, `status`, `response_code`, `response_body`, `created_at` | 写操作幂等与防崩溃盲重放 |

---

## 6. 执行内核：`Lead Agent + cv-worker` 异构动态调度

> **相对 `06cb061` 基线的演进重点**：不再由 Go 代码硬编码静态 Wave JSON 编排器（`plan.go` / `waves.go`），而是将单 Issue 内部的动态拆解与子任务调度交给 **Lead Agent**，由 Go 提供轻量可靠的 **`cv-worker` 工具与外层独立 Review/合并门禁**。

### 6.1 三角色职责与成本分层

| 角色 | 典型模型 | 职责边界 |
|---|---|---|
| **`lead`**（单 Issue 总控） | 强模型（Codex / Gemini 4 Neon） | 领到 1 个 Issue + 1 个干净 `worktree` 后全权负责：① 判断是否有硬歧义（默认偏向直接做，仅真卡住时输出结构化提问）；② 读关键上下文、定接口方案；③ **大段编码、写单测、改错全部通过 `cv-worker` 派给便宜 Worker 并行干**（极小几行改动才亲自改）；④ 检查 `git diff`、跑通测试、提交推分支/提 PR 后退场。 |
| **`worker`**（便宜执行器） | 便宜管够模型（`pi` + `glm-5.3-flash` 等） | 由 Lead 通过 `cv-worker` 动态拉起，在划定的文件边界内完成具体编码/单测/修复，实时产出结构化日志并向 Lead 返回精简结果摘要。 |
| **`reviewer`**（独立门禁） | 强模型（全新上下文） | Lead 退场后由 Daemon 独立拉起，加载 `skills/clickvibe-pr-analyze/` 逐行审查最终 Diff；通过则锁定 `reviewed_sha`，打回则由 Daemon `resume` Lead（Lead 再调 `cv-worker resume` 让便宜 Worker 修复）。 |

### 6.2 `cv-worker` 命令规范（Lead 的动态调度武器）

Daemon 拉起 Lead 时注入环境变量：`CLICKVIBE_TASK_ID`、`CLICKVIBE_PARENT_RUN_ID`、`CLICKVIBE_DB_PATH`（或本地控制端点）、`CLICKVIBE_WORKTREE`、`CLICKVIBE_REPO`。Lead 在终端内自由调用以下 6 个子命令：

| 命令 | 行为 |
|---|---|
| `cv-worker run --label "..." --task-file <path> [--files "a.go,b.go"]` | 同步运行单个便宜 Worker，受单任务并发上限 `max_workers_per_task` 约束，结束向 stdout 返回精简 JSON 摘要。 |
| `cv-worker start --label "..." --task-file <path> [--files "..."]` | **异步拉起**便宜 Worker，立即返回 `run_id`、`session_id`、`log_path`，支持 Lead 并行派发多个互不冲突文件的 Worker。 |
| `cv-worker wait <run_id...>` | 阻塞等待指定的一个或多个异步 Worker 完成，并输出精简 JSON 结果汇总。 |
| `cv-worker status <run_id>` | 非阻塞查询运行中 Worker 的当前状态、最近动作、已耗时与 Token 消耗。 |
| `cv-worker logs <run_id> [--tail N] [--type tool_error,verification,result]` | 按执行编号查询，优先显示实际错误、工具失败、验证结论和结束摘要，默认跳过推理增量。命令输出最多 8 KiB，并提示省略。 |
| `cv-worker logs <run_id> --raw [--offset BYTES]` | 按字节偏移读取一段原始 NDJSON。按输出提示里的下一个偏移继续读取。 |
| `cv-worker resume --session <id> --prompt "..."` | 对原 Worker 会话定向打回返工，保留其上下文秒级修复。 |
| `cv-worker stop <run_id>` | 发现 Worker 死循环或改偏时立即终止进程组止损。 |

### 6.3 精简回报契约（保护强模型上下文窗口）

`cv-worker run` / `wait` / `resume` 仅输出精简 JSON，避免把长日志灌进强模型浪费额度：

```json
{
  "run_id": 108,
  "session_id": "t42-w2",
  "status": "failed",
  "changed_files": ["internal/scheduler/dispatch.go"],
  "summary": "go test ./internal/scheduler failed: TestRoundRobin race detected",
  "tokens_in": 18200,
  "tokens_out": 2400,
  "duration_ms": 38400,
  "log_path": "/var/lib/clickvibe/logs/ai-daming__clickvibe/issue-42/run-108-worker.ndjson"
}
```

- **顺风时**：Lead 只看精简 JSON + `git diff`，不消耗多余 Token；
- **逆风时**：Lead 先调用 `cv-worker logs <run_id>` 查询证据，再决定 `resume` / `stop` / 重新拆活。要看原始细节时使用 `--raw --offset` 分段读取。

### 6.4 Steering、返工闭环与合并守卫
- **Steering**：`POST /api/v1/tasks/{id}/steer` 落库后，在下次 Lead 轮次 / Resume 或新派 `cv-worker` 时自动注入约束提示词，不暴力中断当前在途进程。
- **`ready_to_merge` 人工返工**：在 `manual` 模式下等待合并审批时，若人类不是批准合并（`/approve`），而是直接提交修改意见（经 `github_comment` 回复或 `POST /tasks/{id}/reply`），系统自动将该意见追加为 Steering、关闭当前合并 Attention、并把任务打回 `running`（`resume` Lead 在原 PR 分支指挥 `cv-worker` 修复并重走独立 Review）。
- **合并守卫**：获取 `(repo, base_branch)` 串行锁 → 核对 PR 当前 HEAD SHA == `tasks.reviewed_sha` → 核对所需 CI 全绿且无冲突 → 执行合并；命令超时或中断进入 `reconcile`。

### 6.5 生产护栏与资源回收（Guardrails & GC）
- **死循环与强模型额度熔断**：单任务触及以下任一硬上限时，立即终止当前在途进程、释放槽位并转 `needs_input`（附当前进度与日志路径等待人工决定是否继续）：
  - `max_task_duration_minutes`（默认 `45` 分钟）：单任务累计活跃执行耗时上限；
  - `max_worker_calls_per_task`（默认 `15` 次）：单任务允许调用 `cv-worker`（含 `resume`）总次数上限；
  - `max_lead_resumes`（默认 `5` 次）：单任务 Lead 被 resume 总次数上限，防止单个异常 Issue 刷爆强模型额度。
- **Worktree 依赖初始化与磁盘回收**：
  - 按 Repo 支持可选 `worktree_setup_cmd`（如 `pnpm install --frozen-lockfile`），在新建 worktree 后、交接 Lead 前自动执行，失败则记录日志并转 `needs_input`；
  - 任务已合并且没有运行中的执行单元时，同一轮回收对应 worktree 和原始 NDJSON。数据库保留交付摘要、审查验证报告及 PR 链接。暂停、等待输入和待恢复任务保留日志；取消任务按既有规则回收 worktree，终态的剩余日志和提示词按 `log_retention_days`（默认 `30` 天）过期。

---

## 7. 双层可观测性设计（日志 + Run Tree + SSE）

同一份可观测性数据，同时服务于 **未来可视化看板（组件 4）**、**SSH 离线排障** 与 **Lead Agent 动态纠偏**：

### 7.1 双层存储
1. **SQLite `task_runs`（结构化树索引）**：通过 `parent_run_id` 形成完整协作树：`Lead Run → [Worker Run #1, Worker Run #2 → Resume #2, ...] → Reviewer Run`。
2. **本地日志文件（完整过程归档）**：
   - 过程流：`<log_root>/<owner>__<repo>/issue-<num>/run-<run_id>-<role>.ndjson`，统一结构化事件格式：`{ "ts", "type": "turn|file_read|file_edit|bash|message|stderr|result", "detail", "tokens_in", "tokens_out" }`；
   - 任务书原文：`<log_root>/<owner>__<repo>/issue-<num>/run-<run_id>-prompt.md`（归档 Lead 给 Worker 布置的作业原文）。

### 7.2 看板实时与历史消费能力
- **SSE 事件流**：
  - `run.started`：Lead 启动，或 Lead 刚通过 `cv-worker` 派发 Worker（含 `run_id`、`parent_run_id`、`role`、`label`、`model`、`target_files`）；
  - `run.progress`：Lead 或任意并发 Worker 的秒级动作（读/改文件、bash 命令、耗时、Token）；
  - `run.finished` / `run.resumed`：结束状态、改动文件、结果摘要与返工关联。
- **按需查日志接口**：`GET /api/v1/tasks/{id}/runs/{run_id}/logs?offset=0&limit=200`（以及 `?prompt=true` 读取任务书原文），看板点开任意 Worker 卡片即可回放全过程。
- **强/弱模型用量统计**：`GET /api/v1/stats` 自动按 `role`（`lead` / `worker` / `reviewer`）与 `model` 聚合 Token 与耗时，直接展示强模型额度节省比例。

---

## 8. 人机反馈通路（HITL）与极简 Control API

### 8.1 统一 HITL 接口与内置双通路
- **4 类触发事件**：`needs_input`、`ready_to_merge`、`reconcile_required`、`completed`（可选静默）。
- **内置通路 ① `control_api`（默认常开）**：写 `attentions` 表并推送 `attention.changed` SSE，供 `apps/dsh-plugin` 或 `apps/feishu-bridge` 消费并回传 `/reply` 或 `/actions/{action}`。
- **内置通路 ② `github_comment`（零依赖兜底）**：在原 Issue 发表带隐藏标记 `<!-- clickvibe:attention id=<id> kind=<kind> -->` 的评论，轮询 `authorized_responders` 白名单用户的新评论（忽略机器人自身评论防自回环）：
  - `needs_input` 态：任意非空回复作为答复并继续；
  - `ready_to_merge` 态：识别 `/approve` 或 `/merge` 触发合并；**其他非空评论自动作为修改意见（Steering）打回 `running` 在原分支返工**；
  - `reconcile_required` 态：识别 `/resume` 或 `/resolve-unmerged`。
- **多通路原子收敛**：任一通路收到首个有效回复，在单个 SQLite 事务内原子关闭 `attentions`（`WHERE id = ? AND status = 'open'`），推进任务并广播 `attention.changed`。

### 8.2 Control HTTP API & SSE 契约
契约维护在 [docs/contracts/daemon-api.openapi.yaml](../contracts/daemon-api.openapi.yaml)。全部端点要求 Bearer Token 鉴权、默认监听 `127.0.0.1:7857`、写端点支持 `Idempotency-Key`：

| 分组 | 端点 | 说明 |
|---|---|---|
| **节点与配置** | `GET /api/v1/node/info` | 节点 ID、版本、健康度、槽位 `used/capacity`、托管 Repo、可用后端探测 |
| | `GET / PUT /api/v1/repos/{owner}/{repo}/config` | Repo 级配置热读写（ETag 乐观锁） |
| **发现** | `POST /api/v1/discovery/scan` | 立即触发一轮发现扫描（仍走正常 FIFO） |
| **任务与可观测性** | `GET /api/v1/tasks` | 任务列表（支持 `repo`、`state`、`needs_attention` 过滤） |
| | `GET /api/v1/tasks/{id}` | 任务详情（含完整 **Run Tree**、PR/Review 报告、依赖与当前 Attention） |
| | `GET /api/v1/tasks/{id}/runs/{run_id}/logs` | 读取指定 Lead / Worker / Reviewer 的 NDJSON 过程日志与任务书 |
| **人工交互** | `POST /api/v1/tasks/{id}/reply` | 提交 `needs_input` 答复 |
| | `POST /api/v1/tasks/{id}/steer` | 运行中追加 Steering 软约束 |
| | `POST /api/v1/tasks/{id}/actions/{action}` | `approve_merge` / `resume` / `resolve_unmerged` / `cancel` |
| **实时与统计** | `GET /api/v1/events/stream`（SSE） | 持久化单调 ID 流（`task.updated` / `run.started` / `run.progress` / `run.finished` / `run.resumed` / `attention.changed` / `node.heartbeat`），支持 `Last-Event-ID` 与 `resync` |
| | `GET /api/v1/stats?range=7d\|30d` | 吞吐、直通率、人机时间比、Review 轮次、**按 Role/Model 分类的 Token 成本统计** |

---

## 9. 构建、部署与运维（`daming-ubuntu`）

- **交叉编译**：`CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o dist/clickvibe-daemon-linux-amd64 ./cmd/clickvibe-daemon`
- **部署清单**：单二进制 `/opt/clickvibe/bin/clickvibe-daemon`（同时建软链 `/opt/clickvibe/bin/cv-worker`）、共享审查协议 `/opt/clickvibe/skills/clickvibe-pr-analyze/`、配置 `/etc/clickvibe/config.json`（`0600`）、密钥 `EnvironmentFile=/etc/clickvibe/env`、状态与日志目录 `/var/lib/clickvibe/`。
- **主机代理**：需要代理的节点在本机的 systemd `EnvironmentFile` 配置 `http_proxy`、`https_proxy` 和 `no_proxy`，大写变量可沿用同一组值。systemd 在启动 Daemon 前读取变量，Git、GitHub CLI 和子进程继承。交互式 `proxyon` 也可读取同一份本机配置。`no_proxy` 保留回环地址，运营者按节点填入代理地址，直连节点省略这些变量。
- **离线运维**：`--status` 只读查看全局状态与 Run Tree 摘要；`--resume <task-id>`、`--resolve-unmerged <task-id>` 离线恢复；`SIGTERM` 优雅停机（停领新单、关 SSE、终止子进程组、`TimeoutStopSec=60`）。

使用用户级 systemd 的节点可以把本机代理变量放在 `~/.config/clickvibe/proxy.env`，通过服务 drop-in 加载。文件中的变量用 `KEY=value` 格式。

```ini
[Service]
EnvironmentFile=-%h/.config/clickvibe/proxy.env
```

---

## 10. 迭代升级清单与验收标准（面向 Coding Agent）

基于 `06cb061` 已落地的 Go Daemon 底座，升级到本规格需完成并验证以下 4 项核心交付：

1. **执行内核切换（`Lead Agent + cv-worker`）**：
   - 将 `roles.orchestrator` 收敛为 `roles.lead`，移除/替换静态 Wave JSON 编排路径；
   - 在 `cmd/clickvibe-daemon` 实现 `worker`（`cv-worker`）6 个子命令：`run`、`start`、`wait`、`status`、`logs`、`resume`、`stop`，支持单任务并发上限 `max_workers_per_task` 与环境变量上下文继承（`CLICKVIBE_TASK_ID` / `CLICKVIBE_PARENT_RUN_ID`）；
   - Lead 提示词明确「省强模型原则」：除极小改动外优先用 `cv-worker` 派给便宜 Worker 并行干活，逆风时按需查 `cv-worker logs` 纠偏。
2. **双层日志与 Run Tree 可观测性**：
   - `task_runs` 增加 `parent_run_id`、`label`、`prompt_path`、`target_files_json`、`changed_files_json`、`log_path`；
   - Lead / Worker / Reviewer 过程流落盘为规范 NDJSON 文件，并实时发布 `run.started` / `run.progress` / `run.finished` / `run.resumed` SSE 事件；
   - `GET /api/v1/tasks/{id}` 返回完整 Run Tree，新增 `GET /api/v1/tasks/{id}/runs/{run_id}/logs` 端点，同步更新 `docs/contracts/daemon-api.openapi.yaml`。
3. **测试验证**：
   - 离线 Mock Lead + Mock Worker 集成测试：验证 Lead 并行 `cv-worker start` 多个便宜 Worker、`wait` 汇总、某个 Worker 失败后 Lead 调 `cv-worker logs` 并 `resume` 修复、最终经独立 Reviewer 通过并合并的完整链路；
   - 验证 `task_runs` 的 `parent_run_id` 树形结构、NDJSON 日志文件、`GET /runs/{run_id}/logs` 与 SSE 事件顺序完全一致；
   - 验证强模型与便宜模型 Token 统计按 `role` / `model` 准确拆分。
4. **`daming-ubuntu` 实机验收**：
   - 交叉编译静态单二进制部署至 `daming-ubuntu`，在真实仓库用 `lead=codex` + `worker=pi(glm-5.3-flash)` + `reviewer=codex` 跑通 1 个完整 Issue 到 PR 交付。
