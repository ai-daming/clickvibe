# ClickVibe 热部署、热升级与节点动态配置架构设计

> **文档定位**：`apps/daemon` 与 `apps/feishu-bridge` 的零中断热升级（Detached Runner + Re-attach）、节点级配置热更新（含 `max_concurrent_tasks`）、优雅排空（Drain）及跨平台 OS 抽象设计规格书。
>
> **关联文档**：[daemon.md](./daemon.md) · [actor-orchestration.md](./actor-orchestration.md) · [feishu-bridge.md](./feishu-bridge.md) · [issue-contract.md](../issue-contract.md)

---

## 1. 背景与问题定义

引入热升级之前，部署新版 `clickvibe-daemon` 存在 4 个互相耦合的运维痛点：

1. **队列持续有单时永远等不到空闲窗口**：[scheduler/dispatch.go](../../apps/daemon/internal/scheduler/dispatch.go) 只要有空闲槽位就会在 250ms 内立即领走下一个 `queued` 任务，人工无法在不杀进程的前提下等待自然空闲。
2. **控制面与执行面生死绑定**：[main.go](../../apps/daemon/cmd/clickvibe-daemon/main.go) 收到 `SIGTERM` 后立刻取消根 `ctx` 掐断所有运行中的 Lead / Worker / Reviewer，且 [clickvibe-daemon.service](../../apps/daemon/deploy/clickvibe-daemon.service) 配置了 `KillMode=mixed`，systemd 会连子进程组一并终止。
3. **无副作用阶段被误判进 `reconcile`**：[recovery/recovery.go](../../apps/daemon/internal/recovery/recovery.go) 在启动恢复时将 `reviewing` 与 `merging` 一并转入 `reconcile` 等待人工确认，即使 Reviewer 运行在一次性 detached worktree 中且没有任何远端写副作用（`pending_effect == ""`）。
4. **节点级配置修改与数据库迁移依赖人工停机窗口**：修改 `max_concurrent_tasks` 必须重启 Daemon；Daemon 与 Feishu Bridge 的 SQLite 迁移前缺乏自动快照备份机制。

---

## 2. 目标与非目标

### 目标（In Scope）
- **1~2 秒秒级热升级（P1 终极形态）**：替换 `clickvibe-daemon` 二进制并重启控制面时，运行中的 Lead、Worker 与 Reviewer 进程持续存活、不被取消、不浪费 Token；新 Daemon 启动后自动 **Re-attach** 并无缝推进状态机。
- **零误报 `reconcile`**：热重启前等待正在进行的远端写临界区（`pending_effect`）收尾；真崩溃恢复时，无副作用的 `reviewing`（`pending_effect == ""`）自动回队重跑。
- **双工会话全接管**：不仅接管运行中的单次任务（Reviewer）和运行中的 turn，也接管活着的双工会话（Lead / Worker 的 `codex` / `pi` / `claude` / `acp`），重启后可继续 `Send` / `Steer` / `Abort`。
- **节点级热配置与优雅排空**：支持 `max_concurrent_tasks` 运行时热调整（API / `SIGHUP`），并提供 `Drain` 模式用于宿主机维护或不兼容大变更。
- **SQLite 自动热备与 Bridge 无感重启**：Daemon 与 Bridge 迁移前自动一致性热备，Bridge 优雅排空并凭 SSE `Last-Event-ID` 补齐断连事件。
- **跨平台边界清晰**：**Linux + macOS 一等原生支持**（Windows 推荐 WSL2），将 OS 相关原语统一收口到独立薄层 `internal/sysproc`。

### 非目标（Out of Scope）
- **不做双 Daemon 实例并发写同一 SQLite**：严格保留单实例 `flock` 互斥不变量，避免多写者与新旧 Schema 写入冲突。
- **不做原生 Windows 宿主机支持**（但通过 `internal/sysproc` 保持代码层面向未来可扩展）。
- **不改变 `clickvibe-daemon` 单二进制分发模式**：Shim 作为内置隐藏子命令随主二进制分发，不引入额外安装包或外部守护进程依赖。

---

## 3. 核心架构不变量（不可违背的红线）

1. **单实例数据库互斥不变**：任何时刻仅允许一个 `clickvibe-daemon` 控制面实例持有 `daemon.sqlite.lock`；老实例必须先释锁退出，新实例才能拿锁启动。
2. **Shim 协议极简且向后兼容**：Shim 只做 Raw Byte-Stream 转发与持久化，**绝不内嵌业务状态机或具体 Agent 协议解析逻辑**；协议版本字段显式写在 `meta.json` 中，新 Daemon 必须兼容老 Shim。
3. **远端写临界区不半途热退**：热退出时，凡处于 `pending_effect != ""`（如 `git push`、`gh pr create/edit`、`gh pr merge`）的短临界区必须等其完成（受有界超时保护）后再释放 `flock`，绝不主动制造结果不明的远端写操作。
4. **只读可重试、写操作严禁盲重试**：`cv-worker` 在 Daemon 重启闪断期间的重连重试仅允许对幂等读取或携带确定 `Idempotency-Key` / `request_id` 的请求进行有界短退避；不得盲目重放非幂等远端写操作。
5. **Re-attach 先于 Claim**：新 Daemon 启动时，必须在调度器首次 `Claim` 之前完成所有活跃 Shim 的接管与槽位记账，确保 `活跃任务数 <= max_concurrent_tasks` 不被超卖（若新配置调小了上限，已接管任务继续跑完，期间不领新单）。
6. **无副作用阶段崩溃自动回队**：`running` 或 `reviewing` 且 `pending_effect == ""` 时，若对应执行进程已死且无 `exit.json`，自动置回 `queued`（保留 `resume_state`）；仅当 `pending_effect != ""` 或无法安全确认外部状态时进入 `reconcile`。
7. **SQLite 迁移前自动快照**：凡发生 Schema 版本递增，必须先在事务外完成一致性快照备份（`VACUUM INTO`），备份失败则中止迁移并保留原库不动。
8. **热重启与硬停机语义分离**：热升级信号/命令只重启控制面、保留 Shim；必须提供显式硬停机/清孤儿机制用于彻底下线宿主机服务。

---

## 4. 跨平台 OS 抽象层（`internal/sysproc`）

将当前散落在 `store/`、`runner/`、`recovery/`、`worker/` 中的 `syscall.*` 统一收口到 `apps/daemon/internal/sysproc`（初期实现 `linux` 与 `darwin` 两个目标平台）：

| 抽象能力 | Linux 实现 | macOS (`darwin`) 实现 | 备注 |
|---|---|---|---|
| **独占文件锁** | `flock(LOCK_EX \| LOCK_NB)` | `flock(LOCK_EX \| LOCK_NB)` | 供 `daemon.sqlite.lock` 与 worktree 锁复用 |
| **脱离会话启动** | `SysProcAttr{Setsid: true}` | `SysProcAttr{Setsid: true}` | Shim 脱离 Daemon 进程组与控制终端 |
| **进程树信号** | `kill(-pgid, sig)` | `kill(-pgid, sig)` | 终止 Agent CLI 及其派生的工具子进程树 |
| **进程身份核对** | `/proc/<pid>/stat` start_time | `sysctl KERN_PROC_PID` start_time | 复用现有 `marker_linux.go` / `marker_darwin.go` |
| **本地控制通道** | Unix Domain Socket (`0600`) | Unix Domain Socket (`0600`) | 路径长度遵守 macOS `sun_path <= 104` 字节限制 |

> **macOS 路径长度约束**：macOS 的 Unix Socket `sun_path` 上限为 **104 字节**。Shim 与 `cv-worker` 的 socket 路径必须使用短哈希 ID（如 `<runtime_dir>/s/<12位hex>.sock`），避免因 `<state_dir>` 或 `task_id` 过长在 macOS 上 `bind` 失败。

---

## 5. 执行面解耦：`clickvibe-daemon shim`（Detached Runner）

### 5.1 架构拓扑

```mermaid
flowchart LR
  subgraph ControlPlane["控制面：clickvibe-daemon（随时 1~2s 热切）"]
    Sched["Scheduler (动态容量 / Drain)"]
    Engine["Runner Engine + SessionDriver 协议层"]
    Store[("SQLite WAL + flock")]
  end

  subgraph ExecPlane["执行面：独立存活，不受控制面重启影响"]
    Shim["clickvibe-daemon shim (setsid)"]
    Agent["Agent CLI (codex / pi / claude / acp)"]
    Disk["meta.json · raw.ndjson · exit.json"]
    Sock["shim.sock (0600)"]
  end

  Sched --> Engine
  Engine <-->|"Detach / Re-attach"| Sock
  Sock <--> Shim
  Shim <-->|"真实 stdin/stdout/stderr 管道"| Agent
  Shim -->|"append-only 落盘"| Disk
```

### 5.2 分发与二进制替换
- Shim 作为主二进制的隐藏子命令运行：`clickvibe-daemon shim --dir <shim_dir>`（与 `cv-worker` 相同的单二进制模式）。
- 部署新版时先将二进制安装到目标目录的临时文件，再用同目录 `mv` **原子替换**。正在运行的旧 Shim 继续执行内核中已映射的旧 inode，新派发的 Run 自动启动新版 Shim。

### 5.3 磁盘目录布局
每个 Shim 实例对应 `<state_dir>/runtime/shims/<shim_id>/`（权限 `0700`）：
- `meta.json`：启动前原子写入。包含 `protocol_version`、`shim_id`、`task_id`、`run_id`、`actor_id`、`role`、`kind`（`oneshot` / `duplex`）、`shim_pid`、`shim_start_time`、`child_pid`、`child_start_time`、`started_at`、`turn_anchors`（每次新 turn 开始时的 `raw.ndjson` 字节偏移与 `seq`）。
- `raw.ndjson`：append-only 原始帧日志。每行一条轻量封包：
  ```json
  {"seq":42,"ts":"2026-12-04T09:15:01.123Z","stream":"stdout","data":"<raw line or base64>"}
  ```
- `exit.json`：子进程退出后原子写入（先写 `.tmp` 再 `rename`），包含 `exit_code`、`signal`、`finished_at`、`error`。
- `shim.sock`：Unix Domain Socket（`0600`），仅允许单控制面客户端连接（新连接接入时自动顶掉旧的僵死连接）。

### 5.4 Shim 控制协议（Unix Socket JSON-Lines）
Shim 仅暴露 5 个极简原语：
1. `status` → 返回 `protocol_version`、`alive`、`child_pid`、`child_start_time`、`last_seq`、`exited`、`exit_info`。
2. `subscribe {from_seq}` → 先补发 `raw.ndjson` 中 `seq >= from_seq` 的历史帧，随后无缝切换为实时推送（支持单连接多轮续读）。
3. `write_stdin {data, close_stdin}` → 向活着的 Agent CLI `stdin` 写入字节（供双工会话 `Send` / `Steer` / `Abort` 使用；`oneshot` 模式下启动即喂入并关闭 `stdin`）。
4. `signal {sig}` → 向子进程组（`-child_pgid`）发送 `SIGTERM` 或 `SIGKILL`。
5. `ack_exit` → Daemon 确认已完整消费 `raw.ndjson` 与 `exit.json` 并落库后通知 Shim 退出；若 Daemon 长时间未连接（如超时 24h），Shim 在写入 `exit.json` 后可自行退出（保留文件供后续消费，由终态 GC 清理）。

### 5.5 为什么选 Raw Frame Shim 而非协议下沉？
- **Shim 零业务逻辑**：以后修改 `driver_codex.go`、`driver_pi.go`、`driver_claude.go`、`driver_acp.go` 的解析规则，**不需要重启或兼容多版本协议 Shim**。
- **确定性状态重建**：`stdioDriver` 的 `driverTurn` 内存状态完全由当前 turn 的原始帧流决定。新 Daemon Re-attach 时，从 `meta.json` 记录的当前 turn 起始 `seq` 重放 `raw.ndjson`（通常几十到几百 KB，耗时数毫秒），还原 `parseState` 与 `chunks`。SQLite 将帧进度游标与对应的状态更新和 SSE 事件一同提交，重放时按游标去重。
- **接管时的运行日志**：Lead、Worker 和 Reviewer 继续从当前 turn 的起点重放 Shim 帧。打开原有运行日志时，Daemon 逐行读取已完整落盘的 NDJSON，只在内存中保留当前 turn 或 run 的 `(source_seq, source_index)` 集合。同一帧解析出的多条记录分别保留。重放命中已有记录时跳过追加，仍交由独立的 SQLite 游标处理公开进度或私有检查点，补齐文件已追加而事务尚未提交的情况。
- **兼容与损坏边界**：保留所有完整旧记录，包括已有的重复记录。缺少非零 `source_seq` 的记录无法确认帧身份，仍逐次追加。接管方仅清理末尾缺少换行的未完成记录。恢复沿用运行日志读取器的 16 MiB 单行上限。遇到损坏的完整记录或超限行时停止打开并保留文件。扫描成本随文件长度增长，索引内存随当前日志的唯一帧记录数增长。此机制依赖接管时只有一个写入方。
- **双工会话全接管**：
  - 若 Lead / Worker 正在跑 turn：重放当前 turn 帧 → 接管实时流 → 等待 `turn_finished`；
  - 若 Lead / Worker 处于已启动的空闲态（等待下一条 Mailbox 消息）：重连 `shim.sock` 后直接复原为 `ActorIdle` 活会话，下一轮直接 `write_stdin`，无需冷重启 CLI；
  - 若在 Daemon 重启的 1 秒内 Agent 发出了服务端请求帧，Shim 照常落盘到 `raw.ndjson` 并保持管道畅通，新 Daemon 重连后立即读到并回复。

---

## 6. 控制面热退出（Detach）与启动接管（Re-attach）

### 6.1 精确切换时序

```mermaid
sequenceDiagram
  participant Ops as 部署脚本 / systemd / launchd
  participant Old as 旧 Daemon
  participant Shim as 活跃 Shim 进程群
  participant New as 新 Daemon

  Ops->>Ops: 原子替换二进制 (mv new clickvibe-daemon)
  Ops->>Old: SIGTERM（默认热退出）
  Old->>Old: 1. 停止 Scheduler 领新单，停止 Discovery/Feedback 轮询
  Old->>Old: 2. 等待当前 pending_effect 短临界区完成（有界超时，如 30s）
  Old->>Shim: 3. 断开全部 shim.sock（严禁发 signal/kill！）
  Old->>Old: 4. 优雅关闭 HTTP/SSE（排空短暂请求）、关闭 SQLite、释放 flock 并退出
  Ops->>New: 启动新 Daemon
  New->>New: 5. 拿 flock → 若需迁移则先 VACUUM INTO 自动热备 → 执行 migrate
  New->>Shim: 6. Re-attach 全部活跃 Shim / 消费 exit.json / 恢复槽位记账
  New->>New: 7. 启动 Control API、SSE、Worker 控制面与 Scheduler
```

### 6.2 启动接管（`recovery.Startup`）的 4 种分支

新 Daemon 拿锁后，在开放 `scheduler.Dispatch` 之前，按 `task_runs` 与 `actors` 中的活跃记录逐一判定：

| 场景 | 判定条件 | 新 Daemon 动作 |
|---|---|---|
| **A. Shim 仍存活** | `shim.sock` 可连通且 `shim_pid + start_time` 校验通过，且子进程未退出 | **无缝 Re-attach**：重建内存 `SessionDriver` / `Reviewer` 协程，占回对应任务槽位，续读 `raw.ndjson` 并继续推进状态机。 |
| **B. 空窗期内刚好结束** | 存在完整 `exit.json`（无论 Shim 是否仍在等 `ack_exit`） | **无缝收尾**：读完 `raw.ndjson` 与 `exit.json`，按正常结束路径推进状态机（如 `reviewing -> ready_to_merge`），随后发 `ack_exit`。 |
| **C. 无副作用真崩溃** | Shim 与子进程均已死、无 `exit.json`，且 `task.pending_effect == ""`（覆盖 `running` 与 `reviewing`） | **自动回队**：标记中断 run 为 `interrupted`，将任务状态置为 `queued`（保留 `resume_state`）；Lead 场景沿用既有 `system_nudge` 唤醒机制。 |
| **D. 远端写副作用不明** | `task.pending_effect != ""` 且未能在热退前完成（如宿主机断电/强杀） | **进入 `reconcile`**：发 HITL 通知，明确展示阶段、脱敏根因与当前 `pending_effect` 合法操作指令（符合工程不变量 #4）。 |

### 6.3 热重启 vs 硬停机
- **`SIGTERM`（默认）**：执行**热退出（Detach）**并保持所有 Shim 存活。Linux 使用 `systemctl restart`。macOS 发送 `SIGTERM`，等旧 Daemon 退出后再执行 `launchctl kickstart`。
- **硬停机 / 清理孤儿**：提供显式 CLI 命令 `clickvibe-daemon --stop-all`（或 `POST /api/v1/node/shutdown?kill_runners=true`），用于彻底下线节点时先终止所有活跃 Shim 进程树再退出。

---

## 7. `cv-worker` 抗闪断持久化

当前 [worker/manager.go](../../apps/daemon/internal/worker/manager.go) 在启动时使用 `os.MkdirTemp("", "cv-worker-")` 创建临时目录并在退出时删除，这会导致存活的 Lead 在 Daemon 重启后无法调用 `cv-worker`。改造如下：

1. **固定可执行入口**：`cv-worker` 软链放在固定路径（如 `<state_dir>/runtime/bin/cv-worker -> /opt/clickvibe/bin/clickvibe-daemon`），不再每次启动生成随机临时目录，也不在 Daemon 退出时删除。
2. **任务级控制通道持久化**：
   - 每个活跃 Task 的 worker 控制 socket 固定在 `<state_dir>/runtime/w/<task_short_hash>.sock`（满足 macOS 104 字节限制）；
   - Task 级鉴权 token 持久化在 SQLite（或 `<state_dir>/runtime/tasks/<task_id>/worker.token`，权限 `0600`），仅在任务进入终态（`merged` / `cancelled`）GC 时删除。
   - 新 Daemon 启动 Re-attach 时，自动为所有未终态任务重新 `Listen` 原来的 socket 路径并加载原 token。
3. **CLI 短暂闪断重连**：
   - `cv-worker` CLI 在连接控制 socket 遇到 `ECONNREFUSED`、`ENOENT` 或瞬时连接断开时，执行有界短退避重试（总窗口 10s，指数退避 `100ms -> 200ms -> 500ms -> 1s`，严格尊重 `ctx.Done()`）。
   - 对于 `spawn` / `send` / `abort` 等写操作，CLI 自动生成稳定 `request_id` 随重试透传，Daemon 侧按 `request_id` 去重，保证 1 秒重启窗口内绝不重复拉起两个相同 Worker。

---

## 8. 节点级热配置（`max_concurrent_tasks`）与优雅排空（Drain）

### 8.1 动态调度容量
- 将 [service/runtime.go](../../apps/daemon/internal/service/runtime.go) 与 [scheduler/dispatch.go](../../apps/daemon/internal/scheduler/dispatch.go) 中静态传入的 `capacity int` 改为动态读取（并发安全的 `NodeConfig` / `EffectiveCapacity() int`）。
- 支持两种热更新方式（均无需重启 Daemon）：
  1. **Control API**：`PUT /api/v1/node/config`（支持 `max_concurrent_tasks` 校验 `> 0`，持久化到 SQLite `node_overrides` 表，与 `repo_overrides` 保持同构）。
  2. **信号重载**：`SIGHUP` 重新读取并校验 `config.json` 中允许热更新的节点级字段（校验失败则记录脱敏错误日志并保持原值不变，不影响运行中任务）。
- **调小并发时的行为**：若当前活跃任务为 4，将 `max_concurrent_tasks` 调为 2，已运行任务继续完成，在活跃数降到 `< 2` 前调度器不再领新单。

### 8.2 优雅排空（Drain Mode）
即使日常发版走 1~2 秒热升级，遇到**宿主机重启、不兼容大变更或需要停机维护**时仍需要可控排空：
- 新增端点：
  - `POST /api/v1/node/drain`（可选参数 `{"mode": "stage" | "task"}`，默认 `stage`）
  - `POST /api/v1/node/undrain`
- 行为：
  - 进入 `draining` 后，调度器有效并发容量视为 `0`（立即停止领新单）；
  - `mode=stage`（推荐默认）：正在跑的 Reviewer 跑完本轮、正在跑的 Lead/Worker 跑完当前 turn 后，在阶段/轮次边界干净停回 `queued`（保留 `resume_state`）；
  - `mode=task`：等待所有活跃任务自然进入等待态/终态；
  - `GET /api/v1/node/info` 新增 `draining: bool`、`drain_mode`、`active_runners` 字段，供运维脚本或看板轮询确认排空完成。

---

## 9. SQLite 自动热备迁移与 Feishu Bridge 无感重启

1. **迁移前自动一致性热备（Daemon & Feishu Bridge 共用）**：
   - 在 `store.Open` 执行 `migrate()` 前，先检测当前 `PRAGMA user_version`（或 migration checksum）是否低于目标版本；
   - 若需要升级迁移，先执行 `VACUUM INTO '<db_path>.bak.<timestamp>'`（同目录原子生成一致性完整快照，兼容 WAL 模式），保留最近 N 份（默认 5 份）自动轮转清理；
   - 备份失败时直接返回明确错误中止启动，绝不在无备份状态下改动线上库。
2. **Schema 演进红线（Expand-Contract）**：
   - 所有线上迁移仅允许向后兼容的增量 DDL（如 `ADD COLUMN ... DEFAULT ...`、`CREATE TABLE IF NOT EXISTS`、`CREATE INDEX IF NOT EXISTS`），严禁在单次发版中直接删除或重命名仍在使用的列。
3. **Feishu Bridge 优雅切换**：
   - `SIGTERM` 时停止接收新飞书入站事件并等待正在处理的建单/卡片请求排空（`TimeoutStopSec=30`）；
   - 重启后凭本地持久化的 Daemon SSE `Last-Event-ID` 自动续订并补齐 1 秒断连期间错过的状态变更，飞书侧进度卡与回复无感恢复。

---

### 9.1 Lead 决策与答复的升级及回滚

Daemon SQLite 从 v14 逐级迁移到 v17。v15 新增 `lead_turn_inputs`、`lead_decisions` 和 Attention 评论回执。v16 为 `lead_github_edits` 增加授权 turn 与 repo，并新增任务评论回执。v17 新增 `lead_public_replies`，保存 `turn_id`、`task_id`、`status`、`text` 和 `accepted_at`，按任务索引，只从仍保留的匹配公开事件回填。Feishu Bridge 仍使用 v2，沿用现有绑定、游标和 outbox。旧 Daemon 拒绝较新 schema。

1. 暂停新入站操作和派单，排空正在发出的远端操作及 Bridge 发送。记录剩余待核对操作和投递状态。若保留活跃 shim，用受支持的 detach 流程保存进程身份、会话、worktree、候选 HEAD 和帧游标。按一致切换点保留 Daemon 和 Bridge 数据库快照以及匹配的状态文件。SQLite 使用一致性快照，自动迁移备份只覆盖该实例的数据库。
2. 原进程停写并释放实例锁后启动接管方。核对原任务、队列、Attention、绑定及游标。完成会话接管和已有副作用核对后再开放领单和入站。任一时点同一任务只有一个控制面所有者。
3. 回滚先停止新版本领单和入站，排空并冻结其数据库及状态文件，保留副本作为切换后发生事项的证据。对照旧快照核对 GitHub 更新、已建 PR、合并、关闭、审查与飞书发送。根据具体任务及目标身份读回，记录已确认效果以及待核对项。已确认和不确定效果禁止从旧快照静默重放。
4. 用旧二进制与匹配的一致快照恢复。复核接管的 actor、shim 帧游标、邮箱消费、审查和队列检查点。核对 Bridge SSE 游标、绑定、已发送或不确定的 outbox 键与 Feishu UUID。禁止把新 SSE 游标直接套到旧历史。无法用旧版本支持的方式核对并衔接游标或副作用时，继续停写和停发，保留新版本状态用于对账，待可证明安全后再恢复旧版本的执行。
5. 已验证的 Issue 关闭回滚路径要求旧快照在首次 Issue PATCH 前已持久化 `reconcile` 状态和 `close_issue:<reviewed-head>` 待核对项。候选版本开始该操作前排空并停止 Bridge。恢复前保持入站、通知和其他任务派单暂停，使用只读操作核对仓库、PR、head 与 base 分支及 SHA、合并提交的两个有序父提交（先 reviewed base，再 reviewed head），以及源 Issue 的编号和状态。确认同一 Issue 已关闭后，使用匹配的旧 Daemon 快照离线执行 `--resume <task_id>`。旧 Daemon 启动后再次读回并完成交付。核对旧 Bridge 快照中的绑定、outbox 键、Feishu UUID 与消息和表情回执，再从该快照的 `Last-Event-ID` 接回旧 Daemon 历史。外部事实无法确认、旧快照缺少待核对项，或快照后的发送和表情变更无法用旧版受支持的方式对齐时，保持受影响流程暂停并保留冻结的候选状态用于对账。禁止手工将候选数据库中的行移入旧库。

---

## 10. 宿主机服务配置与部署契约

### Linux（`systemd`）
更新 [apps/daemon/deploy/clickvibe-daemon.service](../../apps/daemon/deploy/clickvibe-daemon.service)：
```ini
[Service]
ExecStart=/opt/clickvibe/bin/clickvibe-daemon --config /etc/clickvibe/config.json
ExecReload=/bin/kill -HUP $MAINPID
KillSignal=SIGTERM
KillMode=process
TimeoutStopSec=45
SendSIGKILL=no
Restart=on-failure
RestartSec=3
```
- **标准热升级命令**：`install -m 0755 dist/clickvibe-daemon /opt/clickvibe/bin/clickvibe-daemon.new && mv /opt/clickvibe/bin/clickvibe-daemon.new /opt/clickvibe/bin/clickvibe-daemon && systemctl restart clickvibe-daemon`
- **仅重载配置（如改 `max_concurrent_tasks`）**：`systemctl reload clickvibe-daemon`

### macOS（`launchd`）
新增 `apps/daemon/deploy/com.clickvibe.daemon.plist.example`：
- 使用 `AbandonProcessGroup=true` 保留独立 Shim。原子替换后发送 `launchctl kill SIGTERM system/com.clickvibe.daemon`，确认旧 Daemon 退出，再执行 `launchctl kickstart system/com.clickvibe.daemon`。

---

## 11. 分阶段实施拆解与验证矩阵（面向开发 / Coding Agent）

建议按以下 **6 个原子里程碑（Issue DAG）** 顺序推进，每个里程碑均可独立提 PR、独立过单测并安全合入主干：

```mermaid
flowchart TD
  M1["M1: 跨平台 OS 薄层 (internal/sysproc)\n+ SQLite 迁移前自动热备 (Daemon & Bridge)"]
  M2["M2: 节点级热配置 (max_concurrent_tasks)\n+ Drain 模式 + reviewing 无副作用自动恢复"]
  M3["M3: cv-worker 控制面持久化与 CLI 短退避重试"]
  M4["M4: clickvibe-daemon shim 核心实现\n(Raw Frame 落盘 + Unix Socket 协议 + exit.json)"]
  M5["M5: Runner 接入 Shim + 控制面 Detach/Re-attach\n(含 Reviewer 与双工 Lead/Worker 全接管)"]
  M6["M6: 部署模板更新 (systemd KillMode=process / macOS launchd)\n+ 端到端热重启集成验证"]

  M1 --> M2
  M1 --> M3
  M1 --> M4
  M3 --> M5
  M4 --> M5
  M2 --> M5
  M5 --> M6
```

### 必测边界与故障注入矩阵（不可省略）
1. **Reviewer 热重启接管测试**：Mock Reviewer 跑 3 秒，第 1 秒对 Daemon 发 `SIGTERM` 并启动新 Daemon；断言：旧 Reviewer PID 全程未死、新 Daemon 成功 Re-attach、最终输出 `APPROVE` 并正常流转、不产生任何 `reconcile` 或重复 Review。
2. **空窗期结束接管测试**：Daemon 退出后、新 Daemon 启动前，Mock Reviewer 刚好退出并写 `exit.json`；断言：新 Daemon 启动后立即消费 `exit.json` + 完整日志推进状态机。
3. **双工 Lead + `cv-worker` 热重启测试**：Mock Lead 保持活跃双工会话，在 Daemon 重启瞬间调用 `cv-worker status` 与 `cv-worker spawn`（带 `request_id`）；断言：CLI 重试成功、不重复 spawn、新 Daemon 重连后可继续 `Send(steer)` 与 `Abort`。
4. **临界区保护测试**：Mock `pending_effect=merge` 耗时 2 秒期间收到 `SIGTERM`；断言：旧 Daemon 等待临界区落库完成后再释锁退出，不产生 `reconcile`。
5. **真崩溃恢复测试**：直接 `SIGKILL` 杀掉 Shim + Agent（无 `exit.json`）：
   - `reviewing` + `pending_effect=""` → 自动回队 `queued`（`resume_state=reviewing`）；
   - `merging` + `pending_effect="merge:..."` → 进入 `reconcile` 且仅展示合法恢复指令。
6. **热调并发与 Drain 测试**：运行中将 `max_concurrent_tasks` 从 2 调到 4（立即领单），再从 4 调到 1（不杀运行中任务、不领新单）；开启 `drain` 后队列中任务不被领取。
7. **SQLite 迁移自动热备测试**：旧版本库启动升级时自动生成 `.bak.<ts>` 且可用 `sqlite3` 校验完整；模拟只读目录导致备份失败时，启动报错且原库未被修改。
8. **双端回归**：Linux + macOS 均通过 `cd apps/daemon && go test ./...` 与 `cd apps/feishu-bridge && go test ./...`（重点覆盖 macOS 104 字节 Unix Socket 路径约束）。
