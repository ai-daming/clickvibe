# ClickVibe Daemon（常驻 Issue 交付流水线）

`daemon/` 是从 `issue-pipeline` 仓库整体吸收迁入的常驻自治引擎（Issue [#186](https://github.com/ai-daming/clickvibe/issues/186)，基线 `c656f0d7e8d920c182d8d600695a8465cf700552`）。迁入保留 145 个文件中的 144 个与源仓逐文件字节级一致（含全部生产源码与可执行位）；唯一例外是 `tests/test_workflow.py`：其中一条遗留用例在源仓基线上同样失败（`append_reply` 在开发已领单后有意抛出 `DeliveryStarted`），已按现有 Store API 拆成「领单前答复使旧队列作废」「领单后答复被拒且不改版本」两个聚焦用例。在后续 Issue 改造前保持原有行为不变：

- `pipeline/`：通用编排核心（状态机、Spec/开发调度、恢复对账、进度）与可选的 `channels/feishu/` 飞书适配器；
- `bin/merge-guard`：合并竞争锁守卫；
- `skills/`：执行器基线（`issue-pr-pipeline` 及其 `run.sh`、兄弟技能 `grill` / `pr-analyze` / `gh-issue`）；
- `tests/`：原有回归测试（unittest 风格，离线模拟渠道与执行器）；
- `requirements.txt`：Python 依赖（当前仅 `lark-oapi`）；
- `config.example.json`：服务配置样例（ tracked；真实 `config.json` 不入库）。

Python 服务可独立部署到受支持的 Linux 并通过 systemd 常驻运行；daemon 本身不依赖 DSH 或 Node.js。仅当执行器后端配置为 `pi` 时，目标环境需要额外提供 `pi` 及其 Node.js 运行时（见下文 PATH 要求）。

## 目录布局与运行时状态归属

| 内容 | 位置 | 说明 |
|---|---|---|
| 服务数据库 | 配置项 `database` 指定的绝对路径 | SQLite，WAL 模式（`<db>-wal` / `<db>-shm`） |
| 服务互斥锁 | `<database>.lock`（由该数据库路径派生） | `fcntl.flock` 独占锁（`pipeline/service_lock.py`）；锁的作用域是**同一个数据库路径**，同一数据库同时只允许一个服务进程，第二个进程启动即报 `pipeline service is already running`。并排的状态副本各有自己的锁文件，彼此**不**互斥；锁文件存在也不代表属主进程仍在运行（flock 随进程退出释放，残留文件无意义） |
| 附件本地副本 | 状态目录下 `attachments/<intake-id>/<message-id 摘要>/<文件名>` | 飞书资源的原件保留 |
| 工作树 | 执行器配置 `work_dir` 下，按 `workspace_scope`（channel/bot/tenant/repo 摘要）命名空间隔离 | 未提交源码留在执行环境，不进入 Issue 快照 |
| Agent 会话 | 由 agent CLI（`pi`）自身会话存储持有，会话 ID 按 `session_scope` 命名 | 恢复/热修沿用原会话 |
| 凭据 | 每项目独立 `gh_config_dir`（`GH_CONFIG_DIR`）+ 进程环境变量（bot 的 `app_secret_env`） | 不写入数据库、不入库 |

## 控制面 HTTP API + SSE（#189）

配置文件中可选的 `control_api` 节点启用同宿主控制面（缺省整个 HTTP 服务不启动，保持旧行为）：

```json
"control_api": {
  "node_id": "fusion-node-a",
  "host": "127.0.0.1",
  "port": 7857,
  "token_env": "DAEMON_CONTROL_TOKEN",
  "capacity": 4,
  "event_retention": 10000
}
```

- `node_id` 仅允许 `[A-Za-z0-9._-]`；`token_env` 指向保存 Bearer Token 的环境变量名（不落盘、不序列化），缺失时服务启动失败（有意报错而非静默降级）；`host` 默认仅绑定 `127.0.0.1`。
- 端点：`GET /api/v1/node/info`、`GET /api/v1/tasks`、`GET /api/v1/tasks/{id}`、`POST /api/v1/tasks/{id}/reply`、`POST /api/v1/tasks/{id}/actions/{resume|resolve_unmerged|approve_merge|cancel|retry_discovery}`、`GET /api/v1/events/stream`（SSE）。所有端点要求 Bearer；未知路径/任务返回 404，状态不匹配或动作未接入返回 409（`approve_merge` 在 #191 前固定 `action_unavailable`）。
- SSE 事件持久化在 `api_events` 表（单调递增 id，重启延续），按 `event_retention` 保留窗口；重连用 `Last-Event-ID`（优先）或 `?after=`；游标早于保留边界时服务端发 `resync`，客户端需重拉快照。事件类型：`task.updated`、`attention.changed`、`progress_runs.updated`、`node.heartbeat`。调度观察采用轮询 SQLite（约 0.5s），不承诺未观测到的瞬态。
- 可重放写端点支持可选 `Idempotency-Key`（按 method+route 作用域 + payload 哈希）：相同重放返回首次结果（`Idempotent-Replay: true`），不同 payload 返回 409 `idempotency_key_conflict`；崩溃遗留的 pending key 同样 409，绝不盲目重放未知副作用。
- 已知限制：`reply` 仅落库（dsh 任务不发飞书，写入后触发重新分析）；`retry_discovery` 在远端结果未知时只返回 202 reconcile、绝不重发；`cancel` 仅在单个事务内取消尚未启动的排队工作，运行中/结果未确认的在途工作拒绝并保留槽位待对账；仓库归属按配置中已声明的项目仓库显式确定（节点内去重），无分布式锁。

## 本地开发

```sh
cd daemon
python3 -m venv .venv
.venv/bin/pip install -r requirements.txt   # 本地另有 git、gh、jq、bash>=4 与 agent CLI（默认 pi）时才能跑执行器链路用例
# 回归测试需要 Python 3.12+：未改动的 tests/test_dispatch.py 使用 PEP 701 同引号复用语法，3.11 无法导入；
# 运行时包本身在 3.11+ 仍按现有源码支持
PYTHONDONTWRITEBYTECODE=1 .venv/bin/python -m unittest discover -s tests   # 原有全部回归测试
PYTHONDONTWRITEBYTECODE=1 .venv/bin/python -m unittest discover -s skills/issue-pr-pipeline/tests  # 执行器技能自带测试
PYTHONDONTWRITEBYTECODE=1 .venv/bin/python -m unittest discover -s tests -k SpecSchedulerTest          # 单类定向运行
```

准备本地配置：复制 `config.example.json` 为 `config.json`（被 `.gitignore` 忽略，不得提交真实值）。`database`、`gh_config_dir`、项目 `config`（执行器 run.sh 配置，可从 `skills/issue-pr-pipeline/config.example.json` 复制）均使用真实存在的绝对路径；机器人密钥通过环境变量注入，不写入配置文件。`skills/pr-analyze/config.json` 同理。

启动与查询（无飞书机器人时 `bots` 传空对象或直接省略即可启动核心调度：不校验飞书密钥、不初始化飞书 Client、不启动长连接监听进程，飞书为可选适配器）：

```sh
.venv/bin/python -m pipeline --config /absolute/path/config.json          # 常驻运行
.venv/bin/python -m pipeline --config /absolute/path/config.json --status # 只读查看任务/进程/待核对事件
```

`--status` 以只读方式打开数据库，输出 JSON 快照：`tasks`、`jobs`、`spec_claims`、`intakes`、以及各类 `*_reconcile`（发送/建单/合并结果不明的待核对项）。待核对项没有完整自动修复流程：先核对 GitHub/飞书实际状态，再用下列命令显式放行（各参数与语义见 `python -m pipeline --help`，服务不会盲目重复执行外部副作用）：

- `--resume-spec TASK` / `--resume-job JOB`：确认原进程已停止且工作区、GitHub 状态核对后恢复；
- `--resume-merged TASK`：确认 PR 已合并后，针对仍开放的原 Issue 重新 Spec；
- `--resolve-unmerged JOB`：确认结果不明的合并请求实际未合并后使用；
- `--attach-issue TASK OWNER/REPO#ISSUE`、`--bind-thread TASK ROOT THREAD`：确认 Issue / 话题已创建后绑定；
- `--retry-discovery OWNER/REPO#ISSUE`、`--discovery-root OWNER/REPO#ISSUE ROOT`：核对飞书发送实际结果后重试或登记（仅 feishu 渠道 discovery 使用）；
- `--retry-event BOT TENANT EVENT`、`--retry-message BOT TENANT MESSAGE`：核对后重试待核对事件/消息。

### 无飞书的 auto_discovery（DSH 渠道）

不需要飞书群的项目可在 `auto_discovery` 中使用 `"channel": "dsh"`（不得再写 `bot`/`chat`）：

```json
{"repositories": ["example/project"], "identity": "example-github-user",
 "gh_config_dir": "/absolute/path/to/github-profile",
 "config": "/absolute/path/to/pipeline-config.json",
 "auto_discovery": {"channel": "dsh", "repositories": ["example/project"]}}
```

DSH 路由扫描到新 Issue 后直接创建任务并入队进入 Spec，不发送飞书群首条消息、不绑定话题，全程无需飞书密钥、Client 或长连接；游标推进、任务创建与去重（重启后同一 Issue 不重复入队）与 feishu 渠道共用同一套原子 SQLite 流程。Spec 的追问、阻塞原因、待核对标记与完成通知写入数据库 `dsh_spec_outcomes` 表（task_id / revision / kind / text / created_at），供控制面读取，不写 outbox、不做远端发送。

### 面向 ClickVibe v2 的执行器（runner）示例

执行器配置字段以 `skills/issue-pr-pipeline/config.example.json`（fixture）为准；[`docs/runner-example-clickvibe.json`](docs/runner-example-clickvibe.json) 是针对本仓库（`ai-daming/clickvibe`）的一个示例：`base_branch` 指向 Epic 的 `v2` 分支，`merge_policy` 取 `manual` 只是该示例的选择（v2 推进期建议人工放行合并），不是仓库级策略决定——按项目在真实配置中自行选择。字段名与 fixture 一一对应，tracked 的 fixture 本身保持字节不变。

## Linux 部署（systemd）

支持目标是常规 x86_64/arm64 Linux + Python 3.11+ 与 systemd，以专用服务账号运行（部署目录、`.venv`、状态与配置目录归该账号所有；配置与密钥文件收紧权限并独立存放）。[`deploy/clickvibe-daemon.service`](deploy/clickvibe-daemon.service) 是单元模板，要点：

1. 部署目录存放 daemon 代码与其 `.venv`；`ExecStart` 使用 venv 内 Python 以绝对路径启动：`python -m pipeline --config /etc/clickvibe/config.json`。配置一律用绝对路径解析（`--config` 与其中的 `database`、`gh_config_dir`、项目执行器 `config`），不依赖相对路径推断。**#198 审查门禁协议**：reviewer 运行时从应用源码位置加载规范的 `skills/clickvibe-pr-analyze/`（`pipeline/review_runtime.py` 按 `parents[2]/skills/clickvibe-pr-analyze` 解析，保留唯一一份根协议副本）。因此部署必须是完整仓库检出；若只拷贝 `daemon/` 子树，必须同时把 `skills/clickvibe-pr-analyze/` 放到部署目录旁的 `skills/clickvibe-pr-analyze/`（如 `/opt/clickvibe/skills/clickvibe-pr-analyze/`，与 `/opt/clickvibe/daemon/` 平级），否则审查门禁启动即保持（不猜测协议）。
2. 密钥通过 `EnvironmentFile` 注入（root:0600，不入库）；机器人 `app_secret_env` 指向的环境变量由此提供，项目 GitHub 凭据在各项目 `gh_config_dir` 下以对应身份登录。
3. **PATH**：daemon 通过 shell 调用 `git`、`gh`、`jq` 与 agent CLI（默认 `pi`）。systemd 默认 PATH 较短，若工具装在非标准位置，在单元中扩展 `Environment=PATH=...`。使用 `pi` 后端时，目标环境需提供其 Node.js 运行时——daemon 是独立 Python 服务，Node.js 只随执行器后端需要，无需 DSH。
4. **reload/restart**：服务没有 SIGHUP 热重载路径；配置变更一律 `systemctl restart clickvibe-daemon`（停止后重新启动，启动时核对进行中的进程与执行事件）。`ExecReload` 故意未配置，`systemctl reload` 会失败。
5. **有界停机**：`SIGTERM` 触发协作式停止——主循环置停标志，调度线程在循环间隙退出（它们是 Python daemon 线程，在途步骤不保证执行完），飞书 listener 子进程被 terminate + join(5s)。systemd 默认 cgroup 停止也会一并杀掉残留子进程（执行器 run.sh / agent CLI）。`TimeoutStopSec=60` 限定优雅期，超时升级 SIGKILL；下一次启动会逐个核对记录的进程 marker 与执行事件：有完整结果的按结果收敛，无法确认的（建单/推送/合并）进入 reconcile 待人工核对放行，不会盲目重复执行，已停止/未知的任务也不假定自动回队。SQLite WAL 状态在两种情况下都可恢复。
6. 服务互斥：启动即获取由 `database` 路径派生的 `<database>.lock` 的 flock。同一数据库路径只允许一个服务进程；不要让旧 issue-pipeline 与新 daemon 指向同一 `database` 路径同时运行。

### 接管与回退（cutover / rollback）

同一 Issue 的执行互斥由数据库状态、flock 锁与进程 marker 共同保证；接管与回退遵循同一套语义：

1. **停旧**：`systemctl stop`（或 SIGTERM）旧 issue-pipeline，确认进程完全退出（`--status`/`ps`；锁文件残留不代表进程还在，以进程核对为准）。计划内切换前先用 `--status` 查看在途 job/spec，必要时等当前步骤收敛或记录待核对项。
2. **一致快照**：在旧服务静默后取数据库的一致备份（例如 `sqlite3` 的 `.backup` / backup API，或停机后复制；不要在服务运行中直接复制 DB 与 WAL 文件集）。同时保留状态目录 `attachments/`、执行器 `work_dir` 下的工作树，以及 agent CLI 的会话存储引用（会话本体由 CLI 持有，迁移时保持其路径/凭据可达）；每项目 `gh_config_dir` 凭据保持原样即可复用。
3. **路径引用**：数据库与工作树中可能嵌入绝对路径（`database`、`gh_config_dir`、`work_dir`、执行事件里的路径等）。优先保持相同的路径布局迁移；若布局改变，启动前显式核对并修正这些引用，不要假定服务会自动改写。
4. **启新**：新 daemon 配置指向备份副本启动；启动时恢复绑定并逐个核对进行中的 job/spec：有完整结果的按结果收敛，无法确认的进入 reconcile，等待 `--status` 核对后用上文恢复命令显式放行；既有任务因此继续或进入可核对状态，不会重复领单，也不假定自动回队。
5. **核对**：`--status` 确认任务无重复领单、待核对项符合预期。
6. **回退**：回退代码时优先保留已停止的新服务**最新状态**：停新服务后，让旧代码沿用当前最新的兼容数据库与现有工作路径/工作树（两侧代码对状态的读写契约一致，运行时源码按 #186 迁移时与源仓基线逐字节一致；`scripts/migration-smoke.py` 的回读阶段即按此方式验证）。不要默认回滚到切换前快照：那会丢掉切换后的去重记录与进度，并可能重放已确认的外部写入。仅当切换前快照之后确无副作用，或已对 GitHub/飞书与工作区逐项对账确认后，才恢复该快照；无论用哪种，都保留最新状态供审计。

不要让新旧两个服务同时认领同一个 Issue：同一 `database` 路径只有一个服务进程（flock 保证，但仅限同一路径；并排副本不互斥），不同数据库路径对应不同工作现场，切换前先核对旧任务的工作树与 GitHub 状态。

## 迁移验证（离线）

`scripts/migration-smoke.py` 在纯临时目录中演示：旧源码（`--old-source` 指向旧 issue-pipeline 检出，默认本目录）初始化的 SQLite 队列/锁状态 → `sqlite3` 一致备份 → 新 daemon 源码接管（在途 claim 占槽不被重复领单、真实 `recover_spec` 原语进入 reconcile、显式 `release_spec` 恢复、服务锁单属主且仅限同一数据库路径、真实 CLI `--status` 以净化 PATH 读取）→ 旧源码回读一致的回退状态。真实 Linux/systemd 启停与重启属于外部验收，需在目标主机执行，本仓内不做断言。
