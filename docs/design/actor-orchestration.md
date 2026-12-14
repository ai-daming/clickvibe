# `apps/daemon` 架构重构设计：Actor + Mailbox + 全双工调度（废除 `cv-worker wait`）

启用 `require_spec` 的项目在首次实施前完成 [独立规格分析](intake.md#规格交接与恢复)。分析不占用执行名额；等待用户答复不创建 Worker。首次派工固定规格代次，Lead 和 Reviewer 从存储读取同一份验收映射；按任务分工提供必要证据，不整体转发会话材料。派工后的补充仍走既有人工回复与 Lead 信箱。

> **文档定位**：`apps/daemon` 调度与执行层的“一步到位”重构规格书，替代 [daemon.md](./daemon.md) 中原有的“一次性进程 + `cv-worker wait` 同步阻塞 + `leadLease` 强杀”设计。\
> **实施定位**：当前处于开发阶段、无历史包袱，不保留过渡态兼容层，直接按本规格一次性落地。

---

## 1. 背景与根因定性

在 `1b-coach/mr-1b#34` 的真实运行中，旧调度模型暴露出根本性架构缺陷：

1. **同步阻塞与工具超时冲突**：`cv-worker wait` 按顺序死等所有 Worker 进程退出，而 Codex 的单次 bash 工具调用在 ~34s 即被打断。Lead 连续重试 18 次 `cv-worker wait`，13 分钟空转消耗 ~580 万 input tokens。
2. **进程生命周期错绑**：`Manager.LeadEnvironment` 将 Worker 生命周期绑定在单次 Lead OS 进程（`leadLease`）上。Lead 等不住主动输出 `needs_input` 退出本轮时，daemon 直接触发 `Lead exited while workers were still active; outstanding workers stopped`，强杀了 3 个正在正常推进的 Worker。
3. **假设了僵化的调度模式**：`wait 18 19 20` 隐式假设 Lead 必须“全等完（barrier）再处理”，剥夺了 Lead 在**任意一个** Worker 提前完成或失败时立即介入、纠偏其他 Worker 或补派新 Worker 的能力。

**结论**：等待是零智力的 I/O 阻塞，必须由 **Daemon（控制面）** 承担；**Lead（智能面）** 平时 0 成本休眠，由事件驱动按需唤醒，并通过一等公民 **`send`（实时 steering）** 对运行中或空闲中的 Worker 进行动态调控。

---

## 2. 已拍板的 6 条架构硬约束

实施时以下 6 条为不可违背的既定决策：

1. **废除同步等待原语**：不提供 `cv-worker wait`、`cv-worker resume`、`cv-worker run`。`send` 只承载 Lead 的正式派单或纠偏指令；`talk` 用于同一 Task 内任意 Actor 之间的自由沟通（Worker 可 `talk lead` 或 `talk` 同任务 Worker）。
2. **`send` 为一等公民**：统一覆盖“对 `running` Worker 的实时 steering”与“对 `idle` Worker 的唤醒续跑”，消除 `send` 与 `resume` 的割裂及竞态窗口。
3. **Wake-on-Any（任意事件唤醒）**：任意一个 Worker 结束当前 turn（进入 `idle` 或 `failed`）或触发 Watchdog 时，立刻向 Lead 的 Mailbox 投递事件并唤醒/注入 Lead。
4. **Worktree 纯隔离（不提供 `cv-worker sync`）**：每个 Worker 持有不可变基线（创建时的主 worktree `HEAD` SHA），永不做 `git rebase/merge` 同步。跨依赖批次由 Lead 合并前置 Worker 产出、`close` 旧 Worker 后，基于最新主 worktree `HEAD` 重新 `spawn` 新 Worker。
5. **Lead `needs_input` 时后台 Worker 继续运行**：Lead 主动请求人工介入时，不中止正在 `running` 的 Worker；其完成事件按正常流程进入 Lead Mailbox 排队，待人工回复到达后一并交付给 Lead。
6. **执行护栏**由 `max_review_rounds` 限制独立审查轮次，Worker Watchdog 限制单个 Worker 的连续无输出时间和单轮时长。

---

## 3. 核心领域模型：统一 `Actor + Mailbox`

废除“一次 `run` = 一个一次性子进程”的抽象。一个 `Task` 拥有 **1 个 Lead Actor + N 个 Worker Actor**，两者在执行和通信层面**完全同构**。

### Worker 跨任务身份与转正

`spawn` 默认产生一个带长期编号（`W-…`）的实习生。`worker_id`（`w-…`）仍指一次派工的 Actor；`send`、`close`、`logs` 仍用它。结束一次派工不会清除个人目录或工作经历。升级前没有编号的 Actor 不按标签猜测归属。

- Lead 可用 `cv-worker roster --search 支付` 查本项目可用人员最近一次匹配的工作，用 `cv-worker profile ID` 看名字和公开介绍，用 `cv-worker history ID` 看履历，追加 `--assignment w-…` 看该次摘要。履历检索使用 Issue 标题、派工标签和工作摘要，不把自我介绍当作经历。留言板开放时 `cv-board read --worker ID` 只选本项目里该编号的公开帖子。
- `cv-worker spawn --identity ID --label LABEL --task-file PATH` 可再次邀请。支持用名字代替长期编号。上一派工必须已关闭；新派工有独立会话和工作树，Lead 仍动态指定工作。不注入历史，不自动优先邀请。
- Worker 可以自行使用 `$CLICKVIBE_WORKER_HOME`（数据库路径后加 `.workers/<编号>`），用 `cv-worker history` 查自己的索引、`history show w-…` 查单次最新摘要（至多 2048 字符）、`session list` 按轮次查会话与 Run ID、`session log RUN_ID` 分段读自己的 NDJSON。按 stderr 上的 `--offset` 字节位置续读。`cv-board read --mine` 沿用留言板原有分页规则。个人目录不是独立的操作系统账号或沙箱。
- `roster`、`history`、`session list` 每页 20 行，`--offset 20` 取下一页。可组合 `--repo`、`--issue`、`--search`、`--since`、`--until`、`--assignment`；日期按 UTC 自然日，RFC3339 结束时间不包含在内。
- Lead 可自行决定是否用 `cv-worker recommend ID --reason TEXT` 推荐本任务合作过的实习生。管理员登录 Web Console → Attention → Worker 转正推荐，查看理由和履历后决定。通过会一并处理同一人的待审推荐；不通过只处理当前推荐，仍可继续合作或再次推荐。审批不唤醒已关闭会话，不阻塞交付。
- 获批后下次开始工作时，Worker 会得知可以用 `cv-worker name NAME` 自行取名。命名后才可用 `cv-worker intro TEXT` 维护可选公开介绍，空字符串清除。名字唯一；长期编号和所有既有经历保持不变。
- Web Console 的「留言板」只读观察（Issue #484）为管理员提供跨 Agent 的人物、帖子与关系回放入口，数据来自 Daemon 的 `board_posts`、`board_reads`、`board_read_posts` 和 `board_quotes` 持久化历史，经 Console 鉴权的 `GET /api/v1/board/observe/*` 控制端点读取。身份口径与本节一致：Worker 有可信 `worker_identity` 时跨派工合并并以已验证档案命名，旧记录按原角色与任务 Actor / Reviewer 运行身份区分，不按标签或同名字猜测归属。人类浏览、搜索、翻页与回放不借用 Agent 凭证，不触发阅读回调，也不产生任何 Agent 读写记录；收集开关关闭时仍可观察既有历史。端点与可见性契约见 `docs/contracts/daemon-api.openapi.yaml` 的 `board` 分组与 `docs/design/daemon.md`。

### 3.1 Actor 状态机

```mermaid
stateDiagram-v2
    [*] --> running : spawn / 首个 turn 启动
    running --> idle : turn 正常结束
    running --> failed : turn 异常退出 / Watchdog Abort
    running --> running : 收到 send (live steering)
    idle --> running : 收到 send (唤醒新 turn)
    failed --> running : 收到 send (带纠偏指令挽救)
    running --> closed : close / Task 终结
    idle --> closed : close / Task 终结
    failed --> closed : close / Task 终结
    closed --> [*]
```

**关键语义**：
- **`idle`**：当前 turn 已结束，会话（`session_id`）和独立 worktree 保留，随时可接收 `send` 继续干活。**`idle` Worker 不占用 `max_workers_per_task` 并发槽位**（并发上限仅约束同时 `running` 的 Worker 数量）。
- **`failed`**：当前 turn 异常失败或被 Watchdog `abort`，现场和 worktree 仍保留，由 Lead 决定是 `send` 纠偏挽救还是 `close` 清理。
- **`closed`**：终态，底层进程销毁、worktree 回收（由 Lead 显式 `close`，或在 Task 终结/取消时由 Daemon 统一回收）。

### 3.2 核心实体与 SQLite Schema

在 `apps/daemon/internal/store/` 中引入持久化三层结构（保留现有 `tasks`、`attentions`、`api_events`；若 `control_api` / 看板依赖 Run Tree，由 `task_actors` + `actor_turns` 视图/查询承接）：

```sql
-- 1. 长会话 Actor（归属 Task，替代原 leadLease 内存态）
CREATE TABLE task_actors (
    id              TEXT PRIMARY KEY,              -- e.g. "lead" 或 "w-<short-uuid>"
    task_id         TEXT NOT NULL REFERENCES tasks(id),
    role            TEXT NOT NULL,                 -- "lead" | "worker" | "reviewer"
    label           TEXT NOT NULL DEFAULT '',
    backend         TEXT NOT NULL,                 -- "codex" | "pi" | "claude" | "acp"
    model           TEXT NOT NULL DEFAULT '',
    session_id      TEXT NOT NULL DEFAULT '',      -- 底层 CLI 会话 ID（供透明休眠与重启恢复）
    session_dir     TEXT NOT NULL DEFAULT '',
    worktree_path   TEXT NOT NULL DEFAULT '',
    base_sha        TEXT NOT NULL DEFAULT '',      -- 不可变基线 SHA（方案 1）
    target_files_json TEXT NOT NULL DEFAULT '[]',
    state           TEXT NOT NULL,                 -- "running" | "idle" | "failed" | "closed"
    pid             INTEGER NOT NULL DEFAULT 0,
    process_start_time TEXT NOT NULL DEFAULT '',
    last_action     TEXT NOT NULL DEFAULT '',
    last_summary    TEXT NOT NULL DEFAULT '',
    changed_files_json TEXT NOT NULL DEFAULT '[]',
    created_at      INTEGER NOT NULL,
    updated_at      INTEGER NOT NULL,
    closed_at       INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX idx_task_actors_task_state ON task_actors (task_id, role, state);

-- 2. 单次 Turn 审计记录（计费、耗时、日志路径、Run Tree 展示）
CREATE TABLE actor_turns (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    task_id         TEXT NOT NULL REFERENCES tasks(id),
    actor_id        TEXT NOT NULL REFERENCES task_actors(id),
    turn_index      INTEGER NOT NULL,              -- 该 Actor 的第 N 轮
    trigger_kind    TEXT NOT NULL,                 -- "initial" | "worker_event" | "human_input" | "steer" | "watchdog"
    status          TEXT NOT NULL,                 -- "running" | "done" | "aborted" | "failed"
    tokens_in       INTEGER NOT NULL DEFAULT 0,
    tokens_out      INTEGER NOT NULL DEFAULT 0,
    duration_ms     INTEGER NOT NULL DEFAULT 0,
    summary         TEXT NOT NULL DEFAULT '',
    log_path        TEXT NOT NULL DEFAULT '',
    started_at      INTEGER NOT NULL,
    finished_at     INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX idx_actor_turns_task ON actor_turns (task_id, id);
CREATE INDEX idx_actor_turns_actor ON actor_turns (actor_id, turn_index);

-- 3. 持久化 Mailbox（保证事件不丢、支持 needs_input 期间排队、支持进程重启恢复）
CREATE TABLE actor_mailbox (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    task_id         TEXT NOT NULL REFERENCES tasks(id),
    to_actor_id     TEXT NOT NULL REFERENCES task_actors(id),
    from_actor_id   TEXT NOT NULL DEFAULT '',      -- "" 表示 system / human
    kind            TEXT NOT NULL,                 -- "worker_finished" | "worker_failed" | "worker_stalled" | "steer" | "talk" | "human_reply" | "system_nudge" | "base_branch_stale"
    interrupt       INTEGER NOT NULL DEFAULT 0,    -- 1 表示 --interrupt 硬打断
    payload_json    TEXT NOT NULL,
    status          TEXT NOT NULL DEFAULT 'pending', -- "pending" | "delivered" | "dropped"
    created_at      INTEGER NOT NULL,
    delivered_at    INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX idx_mailbox_pending ON actor_mailbox (to_actor_id, status, id);
```

---

已接受的 Lead 决策按 turn 唯一。邮箱消息 ID 与 turn 的关联记录消费边界，私有决策 JSON 保留执行参数。事务同时写入公开答复和接受时间，供 SSE 与任务快照使用。恢复沿用既有 Actor、回合、会话和 shim 帧游标。较新输入可淘汰还未发出的受影响动作，已发出的操作按待确认记录先读回。

## 4. Runner 层：全双工 `SessionDriver` 协议

彻底替换 `apps/daemon/internal/runner/agent.go` 中“一次性写入 stdin + EOF”的进程模型，统一抽象为全双工 `SessionDriver`。

### 4.1 统一 Go 接口

```go
type SendMode string

const (
    SendSteer  SendMode = "steer"  // 运行中实时注入（若 idle 则直接启动新 turn）
    SendQueue  SendMode = "queue"  // 当前 turn 完成后紧接着执行（follow-up）
    SendInterrupt SendMode = "interrupt" // 先中止当前工具/推理，再立即执行新指令
)

type SessionDriver interface {
    // Start 启动底层长连接进程（若已有 session_id 则恢复会话）
    Start(ctx context.Context, cfg SessionConfig) error
    // Send 向活跃会话发送输入；调用方无需区分当前是 running 还是 idle
    Send(ctx context.Context, content string, mode SendMode) error
    // Abort 仅中止当前正在执行的 turn，保留会话与进程（回到 idle/aborted）
    Abort(ctx context.Context) error
    // Close 关闭底层进程与 I/O 管道
    Close() error
    // Events 持续输出归一化事件流：turn_started / tool / message / turn_finished / error / exited
    Events() <-chan SessionEvent
    // SessionID 返回后端分配/确认的会话 ID
    SessionID() string
    // ProcessInfo 返回用于进程身份核对的 pid 与 start_time
    ProcessInfo() (pid int, startTime string)
}
```

### 4.2 四大后端双工协议对接规范

| 后端 | 启动命令与双工协议 | `Send(steer)` | `Send(interrupt)` | `Abort()` |
| :--- | :--- | :--- | :--- | :--- |
| **`pi`** | `pi --mode rpc --no-extensions --no-mcp --no-skills [--model ...] [--session ...]` | `idle` 发 `{"type":"prompt"}`；`running` 发 `{"type":"steer"}`（`queue` 发 `{"type":"follow_up"}`） | 先发 `{"type":"abort"}` 等 `agent_end`，再发 `{"type":"prompt"}` | `{"type":"abort"}` |
| **`codex`** | `codex app-server`（stdio JSON-RPC）；初始化调用 `thread/start` 或 `thread/resume` | `idle` 发 `turn/start`；`running` 发 `turn/steer` | 先发 `turn/interrupt` 等 `turn/completed`，再发 `turn/start` | `turn/interrupt` |
| **`claude`** | `claude -p --input-format stream-json --output-format stream-json --verbose [--session-id / --resume ...]` | 向持续打开的 stdin 写入 `{"type":"user","message":{"role":"user","content":...}}` | 发送 control interrupt（或 SIGINT 中断当前 turn）后写入新 user 消息 | 中断当前 turn |
| **`acp`** | 原生 ACP JSON-RPC over stdio（`session/new` 或 `session/load`） | `idle` 发 `session/prompt`；`running` 若后端支持则发 steer，否则先 `session/cancel` 再发合并 prompt | `session/cancel` 后发 `session/prompt` | `session/cancel` |

### 4.3 透明休眠（Idle Process Reclaim）

为避免长时间休眠的 Lead 或大量 `idle` Worker 占用宿主机内存：
- Actor 进入 `idle` 超过一定时间（如 60s，或 Lead 明确进入等待态）后，Daemon **允许调用 `driver.Close()` 释放 OS 进程**，仅在 `task_actors` 中保留 `session_id`、`session_dir` 和 `worktree_path`。
- 当该 Actor 的 Mailbox 再次收到待投递消息时，Runtime 自动 `Start` 新 Driver 并带上 `session_id` 透明恢复会话，再执行 `Send`。
- 对调度循环与上层语义完全透明。

---

## 5. Task Orchestrator：纯事件驱动调度循环

每个处于 `running`（或 `needs_input` 但有活跃 Worker）的 Task 在内存中由一个 **`TaskController`** 驱动。**新鲜启动**的控制器启动前，Daemon 对 `task.PRNumber > 0` 的任务执行一次只读**已合并 PR 启动预检**（覆盖首次领单、从 `needs_input` / `reconcile` 恢复、daemon 重启后的重新领单；`task.PRNumber == 0` 不新增远端 PR 查询）：仅当远端 PR 号、task head 分支、repo 基线三项身份核对全部匹配且 PR 已合并时，直接收敛 `merged` 并清空过期 `reconcile_reason` / `reconcile_action` / `pending_effect`，不启动 Lead 会话；PR 关闭未合并不得误判，查询失败保留单行脱敏根因并沿用既有失败处理（详见 [daemon.md](./daemon.md) §6.6）。热分离后**接管仍在运行的控制器属于同一阶段的延续，不重复预检**：checkpoint 的最小 `startup_closed_pr` 标记延续已知的关闭 PR 启动快照，交付尝试时仍按该快照复核。

### 5.1 完整事件流

```mermaid
sequenceDiagram
    participant H as Human (Feishu/GitHub)
    participant D as Daemon (TaskController)
    participant L as Lead Actor
    participant W1 as Worker 1
    participant W2 as Worker 2

    D->>D: Lead 启动预检 (仅 task.PRNumber>0 · 单次只读 GetPRLifecycle)
    Note over D: PR 已合入目标基线 → 直接收敛 merged, 不启动 Lead 会话
    D->>L: Start + Initial Issue Prompt
    L->>D: cv-worker spawn (W1)
    D->>W1: Start(W1) [running]（含团队名册快照）
    L->>D: cv-worker spawn (W2)
    D->>W2: Start(W2) [running]（含团队名册快照）
    L-->>D: turn_finished (无 done 声明)
    Note over L: 有 running Worker → Lead 进入 idle 休眠 (0 token)

    W1-->>D: turn_finished [W1 -> idle]
    D->>D: 写入 Lead Mailbox (worker_finished: W1 + 快照: W2 running)
    D->>L: Wake Lead (Send 事件消息)
    L->>D: cv-worker talk W2 "W1 改了接口签名，新签名已合并"
    D->>W2: talk delivered [W2 running → 当前 turn 内接收]
    L->>D: cv-worker send W2 "请按新签名适配并补测试"
    D->>W2: driver.Send(steer) [W2 实时纠偏，不杀进程]
    L->>D: cv-worker close W1 (合并完 W1 后回收)
    L->>D: cv-worker team (按需刷新实时名册)
    D-->>L: 当前名册 (W2 running)
    L-->>D: turn_finished (无 done 声明)
    Note over L: W2 仍在 running → Lead 再次休眠

    H->>D: 人工补充需求 / 回复
    D->>D: 写入 Lead Mailbox (human_reply)
    D->>L: Wake Lead (或正在 running 时直接 steer)

    W2-->>D: turn_finished [W2 -> idle]
    D->>L: Wake Lead (worker_finished: W2 + 无其他 running Worker)
    L->>D: 合并 W2 + 全量测试 + cv-worker close W2
    L-->>D: turn_finished (status: "done")
    D->>D: 校验无 running Worker → close 残余 idle Worker → 进入 Review
```

### 5.2 核心调度规则（无歧义契约）

Daemon 管理任务状态、执行进程与远端副作用。Lead 在任务启动后负责理解意图、安排和验收 Worker 工作、集成候选并提交独立审查。任务的自然语言回复优先交给 Lead，即使回复的来源是 Reviewer 发出的阻断提示。Lead 利用既有任务上下文判断下一步。确认外部阻断时先核实事实，确认需要返工时继续安排 Worker，仅询问现状时可保留仍有效的审查。已授权的 GitHub 更新由 Daemon 执行并回读，相关结果进入任务记录。

1. **单 Actor 防重入与事件合并（Coalescing）**：
   - 任何 Actor 在任意时刻最多只有 **1 个 `running` turn**。
   - 当 Actor 处于 `idle` 且 Mailbox 有 `pending` 消息时：一次性取出当前所有 `pending` 消息（按 `id` 升序打包成一条结构化输入），标记为 `delivered`，启动下一轮 turn。
   - 当 Actor 处于 `running` 且 Mailbox 收到新消息时：
     - 若消息标记 `interrupt=1` → 调用 `driver.Send(msg, SendInterrupt)`；
     - 否则 → 调用 `driver.Send(msg, SendSteer)`（若底层驱动不支持运行中实时 steer，则保持 `pending`，等当前 turn 结束瞬间立刻触发下一轮并合并投递）。
2. **Wake-on-Any 事件载荷（投递给 Lead 的标准格式）**：
   每次 Worker 结束 turn（`idle` / `failed` / `stalled`），Daemon 投递给 Lead 的事件必须同时包含：
   - 触发事件的 Worker 详情：`worker_id`, `label`, `state`, `worktree_path`, `changed_files`, `summary`, `log_path`, `tokens_in/out`, `duration_ms`；
   - **全局 Worker 快照**：当前 Task 下所有未关闭 Worker 的 `(worker_id, label, state, elapsed_ms, last_action)` 列表，让 Lead 一醒来就掌握全局态势，无需再盲目调 `status`。团队开启快照在派单开始时发给每个新 Worker（不发给 Lead）；任意时刻可按需用 `cv-worker team` 读取实时名册，它随 Worker 加入、结束和关闭更新。
3. **Lead `turn_finished` 的 5 种分支判定**：
   - **分支 A：Lead 输出结构化终态 `{"status":"done", ...}`**
     - 若仍有 `running` Worker → **拒绝结束**，Daemon 向 Lead Mailbox 投递 `system_nudge`（列出仍在运行的 `worker_id`），要求 Lead 等待事件或显式 `close`/`abort` 后再宣告完成；
     - 若无 `running` Worker → 先统一关闭剩余 `idle`/`failed` Worker 并清理其 worktree，再执行 **Done Gate 严格基线核对**（`git fetch origin <base_branch>`，校验主 worktree 分支已包含最新 `origin/<base_branch>`）：
       - 若主 worktree 落后于 `origin/<base_branch>` → **拦截不进入 Review**，向 Lead Mailbox 投递 `base_branch_stale` 事件（含最新 `origin/<base_branch>` SHA 与变更摘要），要求 Lead 在主 worktree 同步最新基线，将冲突代码修复委派给 Worker，并保留集成复测后再输出 `done`（不消耗 `max_review_rounds`，由 `base_drift_rounds` 单独防活锁计数）；
       - 若基线一致 → Daemon 冻结候选 `reviewed_base_sha`，保存 Lead 提供的 `pr_body`（省略时使用 `summary`），Task 流转到 PR 交付和独立审查阶段。后续在 Review 结束或合并锁内若再次检测到 `origin/<base_branch>` 推进，Daemon 同样以 `base_branch_stale` 唤醒 Lead 同步并重审（详见 [daemon.md](./daemon.md) §6.3–§6.4）；
       - 人同意的**部分交付**生效时，`done` 还必须声明 `"partial_delivery":{"remaining":"<仍未完成的验收事项>"}`（生效时缺失、未生效时出现都被拒绝，`pr_body`、`remaining` 与候选新增的提交信息不得含指向来源 Issue 的关闭关键字）；Daemon 以 `Refs #<issue>` 加「部分交付 / Partial delivery」说明拼接 PR 描述，合并收尾不读、不写来源 Issue。该决定由 Lead 在绑定人工回复的 `answer` 上以 `"delivery_decision": "partial"`（可带 `"deferred_evidence"`）记录，`"complete"` 撤回（仅当该轮人工回复一字不差是「取消部分交付」）；记录被拒或答复被新输入顶掉后，紧接着的一轮可对着同一条回复重记（重记再被拒或再被顶掉则继续顺延，直到成功、Lead 换成别的结论或连续三次被拒；详见 [daemon.md](./daemon.md) §6.3 部分交付）；
       - **继续交付（第 `r ≥ 2` 轮）**：人经 `continue` 开启已合并部分交付的下一轮时，Lead Actor 行被重置为空白 `idle`（保留规范 ID 与历史 `actor_turns`，丢弃旧轮残留待投递邮箱消息），控制器以当前轮次配置重新水合该行并开启全新 Lead 会话（不复用上一轮 `session_id`），在提示词中提供此前各轮交付历史（已合入的 PR、推迟过的证据与剩余事项）以及全部声明证据重新必需的规则。新一轮开始时没有任何部分交付协议生效，`delivery_decision` 与 `deferred_evidence` 均为空；该轮按普通轮次执行并送交常规独立审查（审查员被告知该候选属于继续交付轮次），若本轮仍只能交付一部分，须重新取得人的同意后按上述规则记录（详见 [daemon.md](./daemon.md) §6.3 继续交付）；
       - 交付阶段提交候选时若返回 `ErrNoChanges`（Lead worktree 相对 base 无改动，例如改动已在已合并 PR 中）→ 不进入通用 `reconcile` 盲重试：Daemon 以一次只读 `GetPRLifecycle` 重查已知 PR——已合入目标基线 → 按 `merged` 收敛并清理过期 reconcile/pending 元数据；查询成功且无已合并 PR → 暂停 `needs_input` 要求人工给出具体修改请求或显式结单；查询失败 → 无改动诊断与脱敏根因两个诊断都保留，最终同样落在 `needs_input`（提示不含 `/resume` / `/resolve-unmerged`）（详见 [daemon.md](./daemon.md) §6.6）。
   - **分支 B：Lead 输出 `{"status":"needs_input", "question":..., "options":...}`（方案 A）**
     - Task 进入 `needs_input` 并创建 `attention` 通知管理员；
     - **不中止**后台正在 `running` 的 Worker；
     - 在 `needs_input` 期间，后台 Worker 陆续完成产生的 `worker_finished`/`worker_failed` 事件正常写入 Lead Mailbox（`status='pending'`），但**暂不唤醒 Lead**；
     - 待人工回复到达，Daemon 将 `human_reply` 也写入 Lead Mailbox，Task 切回 `running`，一次性唤醒 Lead 并把“人工回复 + 期间排队的 Worker 事件”一起交付。
   - **分支 C：Lead 输出 `{"status":"no_changes","summary":"..."}`（显式无改动结单）**
     - 仅当本轮携带人工在 `needs_input` 单独回复的「无需继续改动，结单」或「暂不修复」确认时才合法；控制器检查最新 attention 的已解决答复及其与 Lead 回合的时间关系，已有上一轮时还要求本轮由人工输入触发，同时校验无 `running` Worker、Lead Mailbox 无未消费消息，任一不满足即按违反终态协议处理（拒绝收单并向 Lead Mailbox 投递 `system_nudge`），不静默放行；
     - 接受后 Daemon 先以只读护栏复核主 worktree 无新增改动且 HEAD 未前移；该护栏失败不是投递给 Lead 的 `system_nudge`，而是保持任务状态不变并以脱敏原因沿用既有失败处理（`reconcile` 暂停）；随后**不做任何 PR 交付**（不推分支、不建/改 PR）：`task.PRNumber > 0` 时先用只读取状态和身份的 `GetPRLifecycle` 核对既有 PR，已合入目标基线 → `merged`，未合入或无 PR → `cancelled`（两者均在同一事务内关闭并清理 Lead Actor 与 Mailbox，记录人工授权与结单摘要）。PR 复查后，终态事务重新验证回合、授权、Worker 和 Mailbox，并在写入终态前再次检查主 worktree 干净且 HEAD 未前移。即时和周期清理都对 Lead 主 worktree 使用 Git 非强制删除，保留晚到的未提交改动。Worker 与审查 worktree 仍可强制清理。清理失败记录脱敏原因，状态保持 `cancelled`；
     - 未知 `status` 或缺少必填字段仍被严格 JSON 协议拒绝；既有 `done` / `needs_input` 语义不变。
   - **分支 D：Lead 未输出终态 JSON，且存在 `running` Worker**
     - **这是正常且推荐的“派完活去休眠”路径**：Lead 进入 `idle`（0 token 消耗），等待下一个任意 Worker 事件或人工输入唤醒。
   - **分支 E：Lead 未输出终态 JSON，且已无任何 `running` Worker**
     - 防止任务永久死挂：Daemon 向 Lead Mailbox 投递一条 `system_nudge`（告知当前已无活跃 Worker，请继续 `spawn`/`send`、或合并验证后输出 `done`/`needs_input`）。若连续 N 次（如 3 次）无实质进展则转入 `reconcile`。
     - 分支 E 区分两类“未输出终态 JSON”的内容，二者都计入同一无进展轮数；分支 D（存在 `running` Worker）不受影响，仍是正常休眠路径：**纯非终态输出**（无结论可校验）沿用上述固定 `system_nudge`；**尝试输出 JSON 结论但未通过结论校验**（JSON 格式不合法、末尾有多余正文，或缺少必填字段，如 `needs_input` 缺非空 `question`）时，`system_nudge` 另行写明“上一轮答案未被接受”、校验器固定措辞的拒绝原因和文档化的合规输出形状，使 Lead 能在一轮内自行纠正。回传原因只取自校验器固定措辞与文档化形状；回合原文仍按既有规则清空（其中可能含私有草稿或计划），不写入持久化摘要。严格 JSON 协议不放宽，不新增别名、命令或状态。
     - 无进展轮数耗尽转入 `reconcile` 时，暂停原因按最后一次未通过的内容区分：最后一次是**纯非终态输出**时，沿用既有通用暂停措辞（未给出结论或活跃工作），不附结论校验细节；最后一次是**尝试输出 JSON 结论但被拒**时，存储的原因由 Daemon 用固定措辞生成并点名阶段——写明“Lead 的答案没有通过结论校验”和最后一次被拒的原因（如 `lead status "needs_input" requires a non-empty question`），GitHub 等公开渠道出现的这段原因由守护进程用可证明安全的输入生成；私有渠道在该被拒答案是可解析且 `status` 为 `needs_input` 的 JSON 对象时，再附上经 `audit` 出站策略判定的请求文本摘录（有界），判定不了时沿用既有的 withheld 固定标签。恢复指令仍是 `reconcile` 态既有合法集合（无待确认写入时为 `/resume`、`/cancel`）。
4. **Watchdog（替代人工轮询）**：
   - 单个 Worker 连续 10 分钟无事件输出时由 Watchdog 终止。单轮最长执行时间由 `worker_turn_timeout_minutes` 配置，默认 20 分钟。
   - 触发后 Daemon 主动调用该 Worker 的 `driver.Abort()`，将其置为 `failed`，向 Lead Mailbox 投递 `worker_stalled` 事件唤醒 Lead 决策。
5. **并发槽位与 Task 级取消**：
   - `max_concurrent_tasks` 设置全局任务槽位数，默认 3。当 Task 处于 `needs_input` 且**已无活跃 Worker**时释放槽位；
   - `max_workers_per_task`：严格统计 `role='worker' AND state='running'` 的数量；超限时 `cv-worker spawn` 返回明确错误（提示先等某个 Worker 结束或 `close`/`abort`）；
   - Task 被 `/cancel` 时，Daemon 关闭 Worker 和 Lead 进程，回收工作区和临时 IPC endpoint。

---

## 6. `cv-worker` CLI 契约（正交命令集）

### 人工输入与 Worker 派单

Lead mailbox 按 SQLite 消息 ID 记录 `human_reply` 和 `steer`。待收取的人工输入阻止新的
Worker 指令。早于最近一条人工输入的待派单指令会持久化为 `dropped`。Lead 收取消息时
`DeliverLeadTurnInputs` 记录该回合的有序输入，`acceptLeadDecision` 持久化交付或审查判定。
收取消息、提交普通答复和恢复控制器都不会重新激活旧派单。Lead 可在 Worker 状态中看到
被取代的工作，并根据当前上下文重新执行 `cv-worker send` 或 `spawn`。这一过程沿用既有的
人工消息，无需再创建人工待办。

`spawn` 在准备 worktree 前快照人工输入 ID，准备完成后在创建 Worker 和回合的事务中复核，
并持久化初始任务。恢复空闲 Worker 或启动 interrupt 的替换回合时，创建回合的事务同样检查
消息顺序。interrupt 的既有中止可先完成，替换提示仍需通过派单检查。

派单的线性化点是发送提示前的 SQLite 提交。事务复核任务、阶段排空和人工输入顺序，并将本批
Worker mailbox 从 `pending` 原子移出。该检查位于驱动启动和 Pi 并发槽位等待之后，也用于运行中
的 steer。已提交派单的提示可在更新的人工消息到达后收到驱动确认，确认只将已派单行标记为
`delivered`。如果驱动明确拒绝且未收到提示，原消息 ID 可恢复为 `pending`，下次依然按该 ID
检查。结果不明的发送保留 `dropped`，恢复过程中无需重发。新格式的 Worker `pending` 行一定
尚未派单。旧格式无法证明未派单的行保持保守处理。现有 Shim 回合锚点和 Lead 未确认消息的
恢复检查继续适用。运行中的 Worker 仍由既有 `abort` 和 `close` 控制，已执行的 GitHub 写入
仍由各自的读取核对日志处理。

通过私有目录 IPC（沿用并升级 `apps/daemon/internal/worker/mailbox.go` 的 Task 级 endpoint，不再随单次 Lead 退出销毁）与 Daemon 通信。

### 6.1 命令全集

```text
Usage: cv-worker <command> [arguments]

  spawn  --label LABEL --task-file PATH [--files a,b]
  send   WORKER_ID (--message TEXT | --message-file PATH) [--interrupt]
  talk   RECIPIENT (--message TEXT | --message-file PATH)
  team
  abort  WORKER_ID
  close  WORKER_ID
  list
  status WORKER_ID
  logs   WORKER_ID [--tail N] [--type TYPE[,TYPE...]]
  logs   WORKER_ID --raw [--offset BYTES]
  reply-recap --turn ID --message-file PATH
```

> **明确删除**：`wait`、`resume`、`run` 全部移除，不再出现在帮助文档和 CLI 解析中。

### 6.2 关键原语边界契约

- **`spawn`**：
  - 基于当前主 worktree 的 `HEAD` 创建隔离 worktree（记录不可变 `base_sha`）；
  - 仍保留 `--files` 与其他 `running` Worker 的重叠校验（防止并行写冲突）；
  - 校验 `running` Worker 数 `< max_workers_per_task`；
  - 异步启动首轮 turn，**立即返回** `{worker_id, label, state: "running", worktree_path, base_sha, log_path}`。
- **`send`**：正式指令通道，仅由 Lead 使用，用于派单、纠偏、返工或明确要求 Worker 执行、停止、改变工作。
  - 目标为 `running` → 投递 steering 消息（带 `--interrupt` 则先打断当前工具/推理），返回 `{worker_id, state: "running", delivery: "steered" | "interrupted" | "queued"}`；
  - 目标为 `idle` 或 `failed` → 校验并发槽位后立刻唤醒开启新 turn，返回 `{worker_id, state: "running", delivery: "resumed"}`；
  - 目标为 `closed` → 返回明确错误 `worker is closed; use spawn to start a new worker`。
- **`talk`**：自由沟通通道，不承载正式派单或纠偏。
  - `RECIPIENT` 为同一 Task 内的 `lead` 或 Worker ID；Worker 可用 `talk lead` 或 `talk WORKER_ID` 联系同任务 Worker，Lead 用目标 Worker ID 联系 Worker。
  - Lead 和 Worker 均可在工作中就任何话题（问候、提问、说明等）自由发起消息；回复可选。需要对方执行或改变工作时必须改用由 Lead 发出的 `send`。
  - 目标 Lead 空闲时唤醒进入下一轮；目标 Worker `running` 时在当前 turn 内 steer；目标 Worker 空闲时保留消息，待下一次执行合并投递。
  - 人工输入等待 Lead 收取时暂停正式派工，运行中的 Worker 仍可收到普通 `talk`。
  - 任何一方都不因等待回复暂停当前工作。Lead 可自由沟通或按需回复；只有接口或依赖等实质变化需要主动通知受影响 Worker，不向无关 Worker 广播。
- **`team`**：按需返回当前 Task 的实时名册 `{lead, self, worker_count, workers}`。`lead` 与 `self` 含 Actor 标识和状态；`workers` 每项含标识、`label`、`target_files` 和可见状态。名册随 Worker 加入、结束和关闭更新，不提供逐 Worker 的 `elapsed_ms`。团队开启快照在派单开始时发给每个新 Worker，无需反复轮询。
- **`abort`**：
  - 仅中止当前 `running` turn，保留会话与 worktree（进入 `failed`/`idle`），方便 Lead 决定后续 `send` 或 `close`。
- **`close`**：
  - 若正在 `running` 先中止进程，再销毁 worktree、将 Actor 置为 `closed`。幂等（对已 `closed` 的 Worker 调 `close` 返回成功）。

- **`reply-recap`**：作为收到新人工答复后的第一项操作，Lead 用文件工具在任务临时目录写下简短的公开复述，命令行仅传文件路径。CLI 在调用者自身的工作目录和沙箱内读取最多 4096 字节的 UTF-8 普通文件。任务端点通过既有令牌鉴权，控制器根据已持久化的 Lead 回合确认是否允许复述；提示中的回合编号仅用于拒绝跨回合请求。命令复用任务 IPC 的请求日志，回合日志旁的空标记在发布前记录本轮已认领的进度，重接后也至多发布一次。若本地发布结果不确定，Lead 继续原有工作，复述可能缺失。复述正文经脱敏和截断后进入现有公开进度事件，终态 JSON 保持原协议。
  重接时根据回合提示、发布认领标记和 SQLite 最近一次公开活动恢复进度顺序。认领标记也涵盖 SQLite 发布未成功的尝试。等待复述时记录的 shim 回放位置会阻止同一帧在重接后变成公开进度。CLI 区分通信、请求拒绝和控制器持久化故障，错误只显示有界的安全诊断。

### 6.3 Lead System Prompt 必改约束

更新 `apps/daemon/internal/runner/prompts.go`，明确灌输新范式：
1. **无 `wait` 声明**：明确告知 Lead 调度是事件驱动的；用 `cv-worker spawn` 派完活后，**不要轮询、不要 sleep、不要尝试等待，直接简短说明当前安排并结束本轮输出**，系统会在**任意一个** Worker 结束时自动唤醒你。
2. **协调职责与派单边界**：Lead 负责协调、决策、集成和验证；所有源码与测试修复（包括极小冲突）都通过 `cv-worker send` 委派给 Worker，不自行修改源码或测试。
3. **沟通与影响通知**：任意 Actor 均可用 `cv-worker talk` 与同任务对端自由沟通（Worker 可用 `talk lead` 或 `talk WORKER_ID` 联系同任务 Worker，Lead 用 Worker ID 联系 Worker），话题不限，回复可选；`send` 仅由 Lead 用于正式指令。任何一方都不因等待回复暂停当前工作。Lead 可自由沟通或按需回复；只有接口或依赖等实质变化需要主动通知受影响 Worker，不向无关 Worker 广播。
4. **动态调度指导**：被任意 Worker 唤醒后，可根据其结果选择：合并其改动、用 `cv-worker send` 对运行中 Worker 实时纠偏、用 `talk` 同步影响或简短沟通、用 `abort`/`close` 止损、或趁空出槽位继续 `spawn` 新 Worker；可按需用 `cv-worker team` 刷新实时名册。全部处理完本轮动作后，若还有 Worker 在跑，再次直接结束本轮休眠。
5. **Worktree 隔离声明**：每个 Worker 永远看到其 `spawn` 时的代码基线；若后续任务依赖前置 Worker 已合并到主分支的代码，须先合并、再 `close` 旧 Worker、再 `spawn` 新 Worker。
6. **终态协议**：只有当全部改动已合并到主 worktree、验证通过、且确认没有未收口的 `running` Worker 时，才输出 `{"status":"done","summary":"..."}`。人同意的部分交付生效时，`done` 仍按同样条件输出，但必须额外声明 `"partial_delivery":{"remaining":"<本轮仍未完成的验收事项>"}`：决定生效时缺失、没有决定时出现都被拒绝（该决定由 Lead 在绑定人工回复的 `answer` 上以 `"delivery_decision": "partial"` 记录、`"complete"` 撤回，PR 描述由 Daemon 改为 `Refs #<issue>` 加「部分交付」说明，详见 [daemon.md](./daemon.md) §6.3）。由人开启的继续交付轮次（第 `r ≥ 2` 轮）以全新 Lead 会话启动，提示词携带此前各轮交付历史并明确全部已声明证据重新必需；开始时没有部分交付协议生效，`delivery_decision` 与 `deferred_evidence` 均为空，若本轮仍只能交付一部分须重新取得人的同意（独立审查员同时被告知该候选属于继续交付轮次）。仅当本轮携带人工在 `needs_input` 单独回复的「无需继续改动，结单」或「暂不修复」确认、且自己未对主 worktree 产生新增改动、无活跃 Worker、Mailbox 无未消费消息时，才输出 `{"status":"no_changes","summary":"..."}` 显式结单（由 Daemon 核对既有 PR 后转 `merged` 或 `cancelled`，不做 PR 交付）；其余场景一律使用 `done` 或 `needs_input`。
7. **严格基线同步响应**：当收到 Daemon 投递的 `base_branch_stale` 事件时，确认当前无 `running` Worker 后，在主 worktree 拉取并同步最新 `origin/<base_branch>`（rebase 或 merge），将冲突代码修复委派给 Worker 并保留集成验证；若改动量较大需再次派发 Worker，同步完成后再 `spawn` 基于最新 `HEAD` 的新 Worker，全部验证通过后重新输出 `done`。

---

## 7. 配置与执行护栏

- `max_workers_per_task`（默认 `3`）限制同时 `running` 的 Worker 数量。
- **Design Reset**。最近一次有效审查为 `CHANGES_REQUIRED` 且带有 `DESIGN_TRIPPED` 时，Lead 根据审查报告梳理根不变量及冻结范围内的各执行点，交给一个 Worker 处理共同根因，覆盖原复现和同范围的相邻路径。Daemon 将此任务的活跃 Worker 上限设为 `1`，包括启动或恢复 Worker。已结束轮次的 Worker 释放并发槽位。其他结论、空报告和无法解析的旧报告沿用普通 Worker 调度。常规入口取得完整 Issue 后，Design Reset 返工开启的新一轮 Lead **无条件使用全新会话**（不携带旧 `lead_session_id`，完整上下文由提示词重新注入），详见下文 Lead 会话轮换。
- **Lead 会话轮换（Session Reset）**。长会话无限复用会让 Codex rollout 文件与单次请求上下文滚雪球（实测事故 `ai-daming/clickvibe#224`/#221：单次请求 `last.inputTokens` 达 `418,102`，逼近 `475,000` 窗口上限，因 KV cache 失效导致 prefill 数分钟无工具输出）。因此仅在**具备完整 Issue 的新一轮 Lead 控制轮启动边界**评估是否放弃旧 Lead 会话（`tasks.lead_session_id` 与 Lead actor `session_id`）；新会话一律由完整任务提示词播种——Issue 原文、最新审查报告与人类回复均已由 `leadPrompt` 注入，放弃旧会话不丢失决策上下文。判定规则：
  - **Design Reset 无条件重置**：新一轮 Lead 以 `DESIGN_TRIPPED` 返工模式启动时，无条件放弃旧会话，不受阈值配置影响；
  - **上下文规模阈值轮换**：已有 Lead 会话进入普通返工、基线同步等新控制轮时，仅当最近一次成功完成的 Lead turn 的 `actor_turns.session_id` 非空且与 Lead actor 将恢复的会话一致时，才读取该 turn 的 NDJSON 日志。后续失败的 turn 不覆盖这条成功记录。最后一个 Codex 原生用量事件（`thread/tokenUsage/updated`）中的 `last.inputTokens` 表示最近一次模型调用的上下文输入规模。达到 `lead_session_reset_tokens`（默认 `200000`）即换新会话。累计用量继续用于运行统计；
  - **轮内连续性保留**：同一轮编排内的 `worker_event`、`watchdog`、`steer`、`human_reply` 唤醒继续复用当前活跃会话；热升级接管时不读取远程 Issue。有活跃 Lead shim 时直接接管当前会话。只有 Worker shim 时，如有既有 Lead 会话则恢复它，两种轮换均延后到取得完整 Issue 的常规 Lead 入口。恢复提示使用任务中保存的 Issue 编号和标题，指引 Lead 从既有会话获取原始需求，并继续提供最新审查、人工回复和邮箱消息；
  - **安全回退**：成功 turn 的会话 ID 缺失或与当前会话不一致，或日志缺失、不可读或无有效 token 事件（非 Codex 后端、历史旧记录等）时跳过按 token 轮换，沿用既有会话复用行为；不 panic、不阻塞 Lead 启动；判定只读取已落盘的本地日志，不新增任何 GitHub / CLI 外部 I/O；
  - **原子持久化**：创建新轮次时，在同一事务中清空任务和 Lead actor 的旧会话 ID，保留历史轮次。后端返回新会话 ID 后，Daemon 在同一事务中写入两个字段。
- `lead_session_reset_tokens`（默认 `200000`）经 `defaults` 继承与仓库配置覆写，不纳入 Repo 配置 API 热覆写；显式 `0` 关闭按 token 轮换（Design Reset 重置不受影响），负值在配置加载时明确报错。字段可选，既有 `daemon.json` 无需修改即可加载（内置默认值生效）；复用既有 SQLite 字段，不修改 Schema。
- `max_review_rounds`（默认 `3`）限制独立审查轮次。达到上限且仍需返工时，任务等待人工处理。
- **Reviewer 等待时由 Lead 接手**。首次 `WAIT` 随 `review_outcome` 唤醒 Lead，交接候选与阻塞原因，以及可用的已送达人工决定。Lead 先落实已授权的 Issue 更新或派发可处理的验证与修复，再就仍需人工处理的事项暂停。授权、GitHub 写回核对、独立审查和 CI 门禁继续走原有流程。同一候选和契约再次得到 `WAIT` 时暂停，避免反复自动送审。
- `max_consecutive_design_trips`（默认 `2`）可让仍处于设计熔断的任务提前暂停。回复架构方向后，Lead 在原分支继续返工并开始新一段连续计数，总审查轮次保留。
- Worker Watchdog 固定在连续 10 分钟无事件输出时终止该轮。`worker_turn_timeout_minutes` 限制单轮执行时长，默认 20 分钟。

---

## 8. 启动恢复（Crash Recovery）

在 `apps/daemon/internal/recovery/recovery.go` 中：
1. Daemon 重启时扫描所有非终态 Task 下 `state='running'` 的 `task_actors`：
   - 用 `pid + process_start_time` 核对真实进程存活（因双工 stdio 管道已随旧 daemon 断开，存活的孤儿进程统一清理终止）。
   - 将中断的 `running` Worker 标为 `failed`（保留 worktree 和 `session_id`），并向 Lead Mailbox 投递 `worker_failed`（reason: daemon restarted）事件。
   - 将中断的 `running` Lead 标为 `idle`。若有 `pending_effect`，任务进入 `reconcile` 并保留操作记录。GitHub 和 Feishu 根据共享策略提示 `/resume` 回查。`/resume --confirm` 通过当前 attention ID 和 revision 授权当前交付操作，`/resolve-unmerged` 专用于已记录的合并操作。
   - 创建 PR 的回执未落库时，Daemon 查找唯一 PR 并验证任务分支、配置基线和候选 HEAD。若已合并，在同一事务中保存 PR 号和 URL、关闭 Lead 并清理其邮箱，任务进入 `merged`，全程只读 GitHub。已关闭未合并或身份不符时保留日志并暂停。若打开的 PR 正文有偏差，单独登记正文修复并等待新的授权（见 [daemon.md](./daemon.md) §8.1）。
2. Task 恢复调度后，若 Lead Mailbox 有未投递事件，自动唤醒 Lead 盘点各 Worker 现场决定 `send` 续跑还是 `close` 重派；**新鲜启动恢复（重新领单）**进入 Lead 前同样先执行已合并 PR 启动预检（见 §5 与 [daemon.md](./daemon.md) §6.6），PR 已合入的直接收敛 `merged`，不再空转占用槽位；**接管热分离留下的存活控制器则直接延续原阶段，不重复预检**，checkpoint 标记延续已知的关闭 PR 启动快照。

---

## 9. 代码改造清单（供实施直接拆单）

| 模块路径 | 改动类型 | 核心职责 |
| :--- | :--- | :--- |
| `apps/daemon/internal/store/` | 新增/重构 | 新增 `task_actors`、`actor_turns`、`actor_mailbox` 表及事务读写方法；提供 Run Tree 兼容查询供 API 使用 |
| `apps/daemon/internal/runner/driver_*.go` | 新增 | 实现 `SessionDriver` 接口及 4 个双工驱动：`driver_pi.go`（`--mode rpc`）、`driver_codex.go`（`app-server`）、`driver_claude.go`（`stream-json`）、`driver_acp.go` |
| `apps/daemon/internal/runner/agent.go`, `adapters.go` | 精简/替换 | 废弃一次性 `-p` / `codex exec` 启动路径（Reviewer 若仅单轮也可复用 `SessionDriver` 的单 turn 能力，保持全系统只有一套执行通道） |
| `apps/daemon/internal/worker/` | 重构 | 移除 `leadLease` 强杀逻辑、`wait`、`resume`、`run`；改为 Task 级 IPC Endpoint + `spawn`/`send`/`talk`/`team`/`abort`/`close`/`list`/`status`/`logs` |
| `apps/daemon/internal/runner/lead.go`, `prompts.go` | 重构 | 替换为 `TaskController` 事件驱动主循环（Mailbox 消费、Wake-on-Any、5 分支判定、Watchdog、透明休眠）及新版 Lead Prompt |
| `apps/daemon/internal/config/` | 更新 | 配置全局任务并发、Worker 并发及独立审查轮次 |
| `apps/daemon/internal/recovery/` | 更新 | 适配 `task_actors` 与 `actor_mailbox` 的重启恢复逻辑 |
| `apps/daemon/internal/api/` | 适配 | 将 `/tasks/{id}/runs`、SSE 事件流、人类回复/steering 端点对接到 `task_actors` / `actor_turns` / `actor_mailbox` |

---

## 10. 验收测试矩阵（Definition of Done）

实施完成后，必须通过以下端到端与单元测试（可用 mock `SessionDriver` 覆盖核心编排，再对真实 `pi` / `codex` 做冒烟验证）：

1. **零轮询休眠与 Wake-on-Any**：Lead `spawn` 3 个 Worker 后结束本轮进入 `idle`（0 新 token）；Worker 1 率先结束时，Lead 在 Worker 2/3 仍 `running` 的情况下被立刻唤醒，收到 Worker 1 结果 + Worker 2/3 运行快照。
2. **实时 Steering（`send`）**：Lead 唤醒后对正在 `running` 的 Worker 2 执行 `cv-worker send`（普通 steer 与 `--interrupt` 两种模式），Worker 2 收到新指令且未被强杀、不丢会话上下文。
3. **`send` 与 `idle` 竞态安全**：Worker 2 在 `send` 发出瞬间恰好进入 `idle`，`send` 自动无缝唤醒 Worker 2 开启下一 turn，不报错不丢消息。
4. **`needs_input` 期间不杀 Worker（方案 A）**：Lead 输出 `needs_input` 时，后台 Worker 仍在运行；Worker 完成后事件写入 Mailbox 排队但不提前唤醒 Lead；人工回复到达后，Lead 一次性收到人工回复与排队的 Worker 完成事件。
5. **未收口拦截**：Lead 在仍有 `running` Worker 时输出 `done`，Daemon 拦截并向 Lead Mailbox 发送提醒，禁止提前进入 Review。
6. **Watchdog 止损**：模拟 Worker 卡死无输出，超时后 Daemon 自动 `Abort` 并向 Lead 投递 `worker_stalled` 事件唤醒 Lead。
7. **Task 取消与资源回收**。任务取消后，关闭所有 `running` / `idle` Worker 和 Lead 进程，并回收工作区。
8. **真实驱动冒烟**：分别在 `pi --mode rpc` 与 `codex app-server` 上验证 `Start → Send(prompt) → Send(steer) → Abort → idle → Close → Resume` 全链路。
9. **严格基线门禁（`base_branch_stale`）**：分别在 Lead 宣告 `done` 前、Review 输出 `APPROVE` 后、以及合并锁内模拟 `origin/<base_branch>` 推进，验证均被拦截并向 Lead 投递 `base_branch_stale` 触发同步重审，且不消耗 `max_review_rounds`（连续漂移超限时转 `needs_input`）。
10. **已合并 PR 启动预检**：`task.PRNumber > 0` 且 PR 已合入 `repo.BaseBranch`（GitHub Issue 仍 `open`，覆盖首次领单、从 `needs_input` / `reconcile` / 重启恢复的新鲜启动路径；热分离接管为阶段延续，不重复预检）→ 不启动 Lead 会话直接转 `merged`，清空过期 `reconcile_reason` / `reconcile_action` / `pending_effect`；`task.PRNumber == 0` 时 `GetPRLifecycle` 调用次数为 0；PR `closed` 未合并不误判 `merged`；`GetPRLifecycle` 失败保留单行脱敏原因且不误标终态（沿用既有 reconcile 暂停）。
11. **`ErrNoChanges` 分流收口**：Lead 正常 `done` 后交付阶段无改动 → 重查已知 PR：已合入转 `merged`；查询成功且无已合并 PR → 暂停 `needs_input`，提示不含当前状态非法的恢复指令（无待确认操作时不出现 `/resolve-unmerged`）；查询失败 → 保留无改动诊断与脱敏根因，最终同样落在 `needs_input`（提示不含 `/resume` / `/resolve-unmerged`）。
12. **`no_changes` 显式结单**：人工明确授权后 Lead 输出 `no_changes` → 既有 PR 已合入转 `merged`、否则转 `cancelled`，全程无 PR 交付；存在活跃 Worker 或未消费 Mailbox 消息时控制器经 `system_nudge` 拒绝收单；主 worktree 出现新增改动或 HEAD 前移由 Daemon 只读护栏拒绝（保持状态、走既有失败处理，不是 `system_nudge`）；未知 `status` 仍被严格 JSON 协议拒绝。
13. **`talk` 与 `team`**：Worker 可用 `talk lead` 或 `talk WORKER_ID` 联系同任务 Worker，Lead 用 Worker ID 联系 Worker；任意话题（含问候、提问、说明）均可，回复可选，不阻塞当前工作。Lead 空闲时被唤醒，运行中 Worker 在当前 turn 接收，空闲 Worker 在下一轮合并接收；`send` 仍只接受 Lead 的正式指令语义；`team` 返回 `{lead, self, worker_count, workers}`，`lead` 与 `self` 含 Actor 标识和状态，`workers` 含标识、`label`、`target_files` 和可见状态，不提供 `elapsed_ms`；团队开启快照在派单开始时发给每个新 Worker；Lead 可自由沟通或按需回复，只有接口或依赖等实质变化需主动通知受影响 Worker。
14. **部分交付（partial delivery）**：`delivery_decision` 只在绑定送达人工回复的 `answer` 上被记录，其他结论上出现、或没有人工回复可绑定时被拒绝并给出字段级原因；决定生效后 `done` 缺 `partial_delivery.remaining` 被拒绝，无决定时带它也被拒绝；`pr_body`、`remaining` 或候选新增的提交信息含指向来源 Issue 的关闭关键字被拒绝；`"complete"` 撤回仅在该轮人工回复一字不差是「取消部分交付」时被接受；记录被拒或答复被新输入顶掉后，紧接着的一轮可对着同一条回复重记（再被拒或再被顶掉则继续顺延，直到成功、Lead 换成别的结论或连续三次被拒）。部分交付的 PR 描述以 `Refs #<issue>` 加「部分交付 / Partial delivery」说明开头；直接合并与合并队列落地两条路径全程不读、不写来源 Issue，任务照常收敛 `merged`（来源 Issue 保持打开，发现层不再建任务、不改写原任务）；审查门禁放行人同意推迟的证据名、其余已声明证据照常必需；`ready_to_merge` 审批提示写明合并不会关闭 Issue；已合并的部分交付在来源 Issue 上投影 `clickvibe:partial` 标签（代替 `clickvibe:merged` / `clickvibe:externally-merged`）。
15. **继续交付（continue round）**：仅已合并且携带 `partial_delivery` 记录的任务接受 `continue`，其余状态或普通已合并任务返回 `409 continue_unavailable`；成功时将已完成轮次写入 `delivery_history`、重置全部轮次级字段与 Lead Actor 为空白 `idle`（保留历史 `actor_turns`、丢弃残留待投递邮箱消息），新一轮以全新 Lead 会话启动，提示词携带此前各轮历史且开始时无部分交付协议生效（`delivery_decision`、`deferred_evidence` 均为空，全部已声明证据重新必需）；第 `r ≥ 2` 轮使用新分支与工作树（`clickvibe/issue-<N>-r<r>` / `issue-<N>-r<r>`）、不触发已合并 PR 启动预检、独立审查员被告知属于继续交付轮次；若本轮仍需部分交付须重新取得人工同意；终态维护清理在仓库锁下复核终态与版本，避免误删已继续任务的活跃资源。
