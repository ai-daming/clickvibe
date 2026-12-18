# 组件 2：`daemon`（Go 单二进制自治调度与执行引擎）详细设计

> 本文记录 v1.x 设计，旧版源码路径相对于 [main 分支的 apps 目录](https://github.com/ai-daming/clickvibe/tree/main/apps)。

仓库 `require_spec` 默认关闭。启用后，由 Lead 在首次实施前生成设计，`task_specs` 保存版本和证据。两种配置都遵守实施许可、排除规则与依赖检查。详见[规格交接与恢复](intake.md#规格交接与恢复)。

> **文档定位**：组件 2 的独立详细设计规格书（总纲见 [architecture-and-daemon-design.md](../architecture-and-daemon-design.md)）。  
> **当前代码基线**：`codex/clickvibe-v2-fusion` 分支 `daemon/`（已完成基础 Go Daemon 底座；本规格包含最新的 **Lead Agent + `cv-worker` 异构动态调度** 与 **双层日志 / Run Tree 可观测性** 演进设计，供后续迭代直接实施）。

---

## 1. 目标、非目标与技术选型

### 目标（In Scope）
- 以**单个静态二进制**形式运行在任意 Linux / macOS 服务器（如 `daming-ubuntu`），通过 `systemd` 常驻；零 Python、零 DSH、零飞书 SDK 依赖。
- **多 Repo 同机托管**：单进程同时托管多个仓库，严格隔离数据、Worktree、合并锁、GitHub 凭据与运行策略。
- **Opt-out 自动发现**：默认抓托管仓库所有新 Open Issue，仅跳过显式排除的 Issue；按 Repo 公平轮询 + FIFO + `Depends-on` 依赖调度（无优先级概念）。
- **省强模型额度的异构动态执行**：强模型（Codex / Gemini 4 Neon）担任 **Lead Agent** 与独立 **Reviewer**；脏活累活通过内置 **`cv-worker`** 动态并行派发给便宜管够的模型（如 `pi` + `glm-5.3-flash`）。
- **端到端可观测性**：所有 Lead / Worker / Reviewer 形成带 `parent_run_id` 的 **Run Tree**，双层日志同时服务于 **未来看板（人）** 与 **Lead Agent（动态诊断纠偏）**。
- **按需人工介入（HITL）**。Control API 提供 SSE 和 HTTP，仓库可以独立启用 GitHub 评论反馈。关键歧义、手动合并审批或异常对账时需要人工处理。
- **多入口需求收集。** 仓库所属 Daemon 托管 [Intake](intake.md)，供飞书和 Web Console 提交需求、澄清范围并确认建单。只读故障恢复使用已持久化的授权。建单成功后交给现有 Issue 发现和执行链路。

### 非目标（Out of Scope）
- 不支持优先级插队与「现在开始」；
- 不内置飞书 SDK（飞书由独立可选的 `feishu-bridge` 通过 SSE + HTTP 接入）。

### 技术选型与 6 条核心工程不变量
- **语言与存储**：Go `1.23+` + 纯 Go SQLite（`modernc.org/sqlite`，**零 CGO**，WAL 模式），支持一条命令静态交叉编译 `linux/amd64`、`linux/arm64`、`darwin/arm64`。
- **宿主机外部命令依赖**：仅依赖 `git`、`gh` 以及用户配置的 Agent CLI（`codex` / `pi` / `claude` / `acp`）。
- **必须守住的 6 条不变量**：
  1. **单实例互斥锁**。启动时对 `<state_dir>/daemon.sqlite.lock` 加 `flock` 独占锁，同一数据库禁止双实例。
  2. **去重幂等**：同一 `owner/repo#number` 在重启、重扫、并发下绝不重复建单或重复领单。
  3. **进程身份核对**：记录子进程 `pid + start_time`（进程 marker），启动恢复时先校验真实存活。
  4. **远端写入单次执行，结果不明先自动对账**：推分支、提 PR、更新元数据与合并等远端写入每次尝试只执行一次；结果不明时系统先读取远端自动对账，确认未生效且通过既有门禁才补做，已记录的合并只核对不重放；证据因非网络原因缺失或冲突时进入 `reconcile` 等人工核对放行，绝不盲目重放。
  5. **等待态释放任务槽位**。`waiting_deps`、`ready_to_merge`、`reconcile` 和无运行中 Worker 的 `needs_input` 释放全局 `max_concurrent_tasks` 槽位。排队中的合并交割单（`resume_state='merging'`）在有空闲槽位时优先恢复执行。
  6. **按 Repo 串行合并守卫与严格基线一致**：合并前核对 PR HEAD SHA == `reviewed_sha`、远端 `origin/<base_branch>` HEAD == `reviewed_base_sha`、所需 CI 全绿且无冲突，并持有 `(repo, base_branch)` 合并锁。

---

## 2. 包结构规划（`daemon/`）

```text
daemon/
├── cmd/clickvibe-daemon/
│   └── main.go                  # 统一入口：常驻服务 / --status / 恢复命令 / worker 子命令（cv-worker）
├── internal/
│   ├── config/                  # 配置解析、defaults 继承与校验、环境变量密钥读取
│   ├── store/                   # SQLite WAL、Schema 迁移、flock 单实例锁、Run Tree 与事件表
│   ├── github/                  # gh CLI 封装（按 Repo 注入 GH_CONFIG_DIR）
│   ├── discovery/               # 多 Repo 游标扫描、Opt-out 准入、Depends-on 依赖解析
│   ├── scheduler/               # 全局任务槽位、单 Repo 上限、Round-Robin + FIFO 公平领单
│   ├── runner/                  # Worktree 隔离、RoleRouter、Lead Agent 会话管理、cv-worker 调度与进程追踪
│   ├── review/                  # 加载 skills/clickvibe-pr-analyze/、独立强模型 Review 门禁
│   ├── merge/                   # (repo, base_branch) 合并锁、SHA/CI 核验、合并执行与对账
│   ├── hitl/                    # FeedbackChannel 接口、Control API 事件通道、可选 GitHub 评论通道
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
  "state_dir": "/var/lib/clickvibe",
  "skills_dir": "",
  "listen": "127.0.0.1:7857",
  "max_concurrent_tasks": 3,
  "max_concurrent_pi_turns": 4,
  "defaults": {
    "gh_config_dir": "/etc/clickvibe/gh-default",
    "base_branch": "main",
    "merge_policy": "manual",
    "max_workers_per_task": 3,
    "worktree_setup_cmd": "",
    "max_review_rounds": 3,
    "max_ci_repair_rounds": 3,
    "max_consecutive_design_trips": 2,
    "lead_session_reset_tokens": 200000,
    "required_label": "",
    "github_comment_feedback": false,
    "authorized_responders": ["ai-daming"],
    "roles": {
      "lead": {
        "backend": "codex",
        "model": "default",
        "timeout_seconds": 1200,
        "fetch_min_interval_seconds": 60
      },
      "worker": { "backend": "pi", "model": "zai/glm-5.3-flash", "fallback_model": "deepseek/deepseek-flash" },
      "reviewer": { "backend": "codex", "model": "default" }
    }
  },
  "repos": [
    {
      "repo": "ai-daming/clickvibe",
      "base_branch": "v2",
      "merge_policy": "manual",
      "max_active_tasks": 2
    },
    {
      "repo": "ai-daming/side-project",
      "base_branch": "dev",
      "merge_policy": "auto-if-green",
      "protected_paths": ["AGENTS.md", "deploy/**", "apps/**/migrations/*.sql"],
      "required_label": "clickvibe:ready"
    },
    {
      "repo": "company-org/private-app",
      "gh_config_dir": "/etc/clickvibe/gh-company"
    }
  ]
}
```

通过 `defaults.roles` 和 `repos[].roles` 选择 Lead、Worker、Reviewer 的 `backend`、`model` 和可选的 `provider`。讨论与实施使用同一仓库的 Lead 配置，讨论支持 Pi、Codex 和 Claude Code。省略 `provider` 时沿用 CLI 的连接设置。自定义连接在 `model_connections` 中声明协议、地址和凭据所在的环境变量，随 Daemon 启动加载。

CLI 启动时直接使用实际协议，不按版本号筛选。讨论阶段保留只读工具范围，交接到实施阶段时保留原会话和连接。连接选择规则如下。

- 指定 `provider` 时使用该连接的地址和凭据。缺少指定凭据时报告配置错误，避免将请求转到其他账号。
- 省略 `provider` 时使用运行 Daemon 的服务用户已配置的 CLI，或由服务环境提供凭据。已在 `model_connections` 中声明的凭据变量仅供指定该连接的角色使用。交互终端后来设置的环境变量不会传给已启动的 Daemon。
- Codex 使用 `CODEX_HOME` 或 `~/.codex` 的文件登录和模型连接。原生自定义提供商使用自己的配置。内置 OpenAI 连接依次使用 `OPENAI_API_KEY`、`CODEX_API_KEY` 和已有文件登录。
- Claude Code 支持已有登录、用户设置里的模型连接、`ANTHROPIC_API_KEY`、`ANTHROPIC_AUTH_TOKEN` 和 `CLAUDE_CODE_OAUTH_TOKEN`。Pi 使用 `PI_CODING_AGENT_DIR` 或默认配置，以及提供商凭据。讨论阶段不会因为继承登录而启用个人插件或项目脚本。

需求讨论的两个时间参数只适用于 Lead，单位为秒。

- `timeout_seconds` 控制单次 CLI 调用和准备仓库时的 Git 操作超时，默认 1200 秒。
- `fetch_min_interval_seconds` 控制同一仓库、同一分支常规 `git fetch` 的最小间隔，默认 60 秒。

在 `defaults.roles.lead` 统一设置，在 `repos[].roles.lead` 按仓库覆盖。每个参数单独继承，显式填 `0` 恢复该参数的内置默认值。升级时，旧版顶层 `intake_agent` 中的两个时间参数仅为尚未配置的字段提供兼容值。旧的 `backend`、`provider` 和 `model` 会被忽略。将仍需保留的时间参数移到 `defaults.roles.lead` 后即可删除旧配置块。

下面的配置片段让 Worker 和 Reviewer 都运行 Claude Code。将片段的 `defaults.roles` 与已有角色配置合并，并在 Daemon 的进程环境设置对应的两个凭据变量。

```json
{
  "model_connections": {
    "zhipu": {
      "protocol": "anthropic-messages",
      "base_url": "https://open.bigmodel.cn/api/anthropic",
      "credential_env": "ZHIPU_CODING_API_KEY"
    },
    "deepseek": {
      "protocol": "anthropic-messages",
      "base_url": "https://api.deepseek.com/anthropic",
      "credential_env": "DEEPSEEK_API_KEY"
    }
  },
  "defaults": {
    "roles": {
      "lead": { "backend": "codex", "model": "default" },
      "worker": { "backend": "claude", "provider": "zhipu", "model": "glm-5.3-flash" },
      "reviewer": { "backend": "claude", "provider": "deepseek", "model": "deepseek-v4-pro" }
    }
  }
}
```

必填的 `state_dir` 下固定使用 `daemon.sqlite`、`worktrees/` 和 `logs/`，分别存放任务数据库、Git 工作区和运行日志。

Lead、Worker 和 Reviewer 共用 `<state_dir>/cache/go-build` 作为 `GOCACHE`。任务的 `TMPDIR` 为 `<state_dir>/agent-tmp/<owner>__<repo>/issue-<num>/task`，Lead 恢复时沿用该路径。独立评审在同一 Issue 目录下使用自己的 `issue-<num>-<id>` 子目录。这些路径均位于 Git 工作区之外。任务终态和独立评审结束时仍按各自生命周期回收临时目录。

Daemon 启动时及之后每小时在后台维护这些目录。临时目录以 Issue 目录最后一次启动刷新的 mtime 为准，超过 7 天且本地记录确认没有使用者时回收，已移出配置的仓库也会扫描。非终态任务（包括带 Worker 的 `needs_input`）、待启动或仍在运行的进程，以及进程归属未确认的目录均保留。仓库目录保留为启动与回收共用的 flock 锁 inode。

Go 缓存按近似最后使用时间回收。维护仅处理标准哈希分片内超过 5 天加 1 小时的 Go action 和 data 对象，包括常规的单文件可执行产物目录。额外一小时用于兼容 Go 的 mtime 更新时间粒度。维护保留其他文件、符号链接和缓存元数据，无需宿主机安装 Go。

此变更无需修改现有配置或迁移历史临时文件。升级前已脱离 Daemon 的会话继续沿用启动时的环境，新启动的会话使用托管路径。回收范围限于上述 `state_dir` 目录。

Unix socket 的路径放不进内核长度上限时，Shim 与 Worker 改用 `/tmp/clickvibe-<uid>/` 下的回退目录：目录名是运行时目录绝对路径的 SHA-256 前 16 位十六进制，目录内的 `runtime-dir` 文件记录它服务的运行时目录。新建回退目录时，以及随上述每小时维护，清除已废弃的回退目录：记录的运行时目录已不存在且静置超过 1 秒的，或没有记录的旧目录静置满 1 天的。目录内仍有活着的 socket、含有其他条目、记录过大或属于其他用户时保留。只删除清单里见过的条目。先判定、再动手：每个 socket 必须已存在至少 1 秒（从本轮清扫开始算），有任何一个太新就停下，该目录原样保留；随后每个 socket 删除前再拨一次，确认仍无人在服务，有任何一个在服务就停下，该目录保留。动手前重新列目录，出现没见过的条目则整个目录原样保留；删完后目录非空（期间有人又用了）也不删，留给下一轮。`SocketPath` 在记录写不进去时失败并返回原因。

二进制内置完整的 `clickvibe-pr-analyze` 审查协议和引用文档。可选的 `skills_dir` 指向覆盖目录。字段省略、为空或有效目录中没有 `clickvibe-pr-analyze` 时使用内置版本。有覆盖时从该目录读取 `SKILL.md` 和全部引用文件。目录无效、文件缺失或不可读会在启动时报告路径和原因。

顶层可选字段 `proxy` 在 Daemon 启动时读取，可使用字符串 `"proxy": "http://127.0.0.1:7890"`，或对象 `"proxy": {"url": "socks5h://127.0.0.1:1080", "no_proxy": [".internal.example"]}`。支持 `http`、`https`、`socks5` 和 `socks5h`。

配置后，Daemon 为 Lead、Worker、Reviewer 的 Agent CLI、`gh`、Git 和 `worktree_setup_cmd` 子进程设置大小写代理环境变量。`NO_PROXY` 和 `no_proxy` 自动保留 `127.0.0.1,localhost,::1` 直连，并合并宿主机与配置中的绕过条目。省略 `proxy`、设为 `null` 或空字符串时，子进程沿用原有的环境继承行为。

Control API 始终启用，`listen` 默认是 `127.0.0.1:7857`，启动时从固定环境变量 `CLICKVIBE_DAEMON_TOKEN` 读取鉴权令牌。发现和反馈每 60 秒轮询，SSE 保留最近 10,000 条事件。

顶层可选字段 `max_concurrent_pi_turns` 接受正整数，省略时为 `4`，启动时读取，之后通过 `SIGHUP` 热重载生效，无需重启 daemon。它限制 daemon 执行链路中 Pi RPC 的活跃轮次。独立 Pi Reviewer 使用自己的会话目录，并共享此轮次上限。任务并发与单任务 Worker 上限独立生效。空闲会话不占用名额。轮次排队和模型限流退避会显示等待状态，排队计入 Worker 轮次超时。热重启接管已发出的轮次，按实际活跃数计入上限。调低上限时，在途轮次自然完成，活跃数降到新上限以下才放行新轮次。

`SIGHUP` 重载时校验该字段，显式正整数（包括 `2`）按配置值生效，从重载文件删除该字段后恢复默认值 `4`。取值非法时整个重载失败并报告字段和原因，Daemon 保留上一次生效值继续运行。调高上限会唤醒等待中的轮次，让它们竞争新增槽位。

Pi Worker 和 Lead 的 daemon 托管重试需要 Node 版 `@earendil-works/pi-coding-agent` 1.7.0（需要 Node ≥22.19），依赖该版本的 `agent_settled`、HTTP provider fetch 接口和运行时模块布局。如果版本或布局不支持，或者找不到 Node，daemon 会记录能力降级原因，并使用原 Pi 可执行文件直接启动 RPC。该模式仍计入轮次上限，重试由 Pi 自身处理。模型 HTTP 请求收到明确限流后最多尝试四次，三次等待分别为 250–499、500–999 和 1000–1999 毫秒。取消或超时会停止等待。认证失败、模型缺失和上下文溢出会立即失败。使用其他传输或未采用该 fetch 接口的 provider 没有这一层重试。已运行的旧会话接管后沿用原进程的重试行为。

**Worker 可选备份模型（`roles.worker.fallback_model`）**：仅 Worker 角色、仅 `pi` 后端可配置，取值必须为 provider 限定的实体模型（如 Pi 1.7.0 自带目录中的 `deepseek/deepseek-flash`，官方接口为 `https://api.deepseek.com`，凭据沿用既有 Pi auth，由操作者在 daemon 环境提供 `DEEPSEEK_API_KEY`）。省略该字段时使用单模型重试。启用后 daemon 通过 Pi 1.7.0 虚拟模型路由托管该 Worker：会话选择稳定命名虚拟路由，响应仍报告实际服务的实体模型。

分类器优先排除认证、模型、上下文与参数错误。明确限流（HTTP 429 或结构化智谱 `1302`）、配额耗尽或计费限制（如结构化 `1308`、`insufficient_quota`、`billing_hard_limit_reached`，或 HTTP 402/429 伴随配额或计费提示）会在**同一 Worker 身份、工作树、Pi 会话与轮次内**把失败的推理切换到备份一次。配额或计费错误不在原模型上重试，即使未启用备份也是如此。原轮次历史与工具结果对备份模型可见，失败的尝试按 Pi 原生恢复语义从投影中省略，已执行的副作用不重放。取消、中止或超时之后不切换；限流退避与等待期间取消照常停止并释放轮次名额。两条路由都受限时，通过既有 Lead 结果信箱只投递一次失败，携带两个模型引用和各自单行、限长、已脱敏的原因。

切换受 daemon 全局共享冷却约束：冷却按实体模型键控，TTL 10 分钟、可感知过期，由本 daemon 所有启用备份的 Pi Worker 跨任务共享，并通过 `<state_dir>/pi-cooldown.json` 提供给独立的分离 Pi 进程；并发更新只延长不缩短生效中的冷却，冷却中的模型在发起推理前即被跳过；冷却全部生效时立即以两个已知原因停止；无在健康模型间轮询的行为，恢复后的新轮次优先回到主模型。降级兼容：托管启动器不可用、备份模型不在目录或备份 provider 无凭据时记录一条降级说明并保持单模型行为；会话持久化仍记录实体模型选择，移除该配置后旧会话可直接在原 Pi 上恢复，旧版本 Pi 的直接 RPC 路径不受影响。

`repos[]` 可选字段 `max_active_tasks` 接受非负整数。正数为该 Repo 的任务并发上限，设为 `0` 或省略时，该 Repo 仍受全局 `max_concurrent_tasks` 约束，且无独立上限。

发送 `SIGHUP` 后，Daemon 重新读取配置文件并更新启动时已托管 Repo 的文件上限。省略该字段或从文件移除对应 Repo 条目会将其文件上限重置为 `0`。托管范围仍由启动配置决定。通过 Repo 配置 API 显式设置的上限保存在 SQLite 的 `repo_overrides` 中，优先于文件上限，重启后继续生效。API 显式设置 `0` 会取消独立上限，即使文件设有正数。API 更新省略该字段时保留已有的覆写或继承状态。

独立 Caddy 或 Cloudflare Tunnel 可以通过可选的代理专用 Unix 监听器接入整个控制站点（Web、API 和 SSE）。例如，在 `daemon.json` 顶层加入 `"login_proxy": {"socket": "/run/clickvibe-proxy/control.sock", "provider": "caddy"}`。Cloudflare Tunnel 使用 `"provider": "cloudflare"`。该字段只在 Daemon 启动时生效。省略该字段时只监听 TCP。启用后，现有 TCP 地址继续服务直连和 Feishu Bridge。

1. 创建专用代理组，只允许受信的代理服务账号加入。将套接字的父目录预先建为 Daemon 账号所有、代理组所属、权限 `2750`。路径必须为绝对路径且各级目录均为实际目录，由 root 或 Daemon 账号所有。确保上级目录允许代理服务遍历，且没有额外的 ACL 授权（含可继承 ACL）扩大套接字访问权限。例如，以管理员身份运行 `install -d -o clickvibe -g clickvibe-proxy -m 2750 /run/clickvibe-proxy`。如果目录位于 `/run`，安排系统在每次开机后、Daemon 启动前创建它。
2. 写入配置后重启 Daemon。Daemon 校验目录权限并创建 `0660` 套接字，组从 setgid 目录继承。若为代理账号新加了组，重启对应服务以加载组成员身份。
3. 确认套接字就绪后，把独立 Caddy 的整个站点上游改为 `unix//run/clickvibe-proxy/control.sock`，并按 Caddy 示例 `daemon/deploy/Caddyfile.example` 覆写 `X-Forwarded-For` 为 Caddy 直连对端 IP。使用 Cloudflare Tunnel 时，将公开主机名的源服务改为 `unix:/run/clickvibe-proxy/control.sock`，保留 Cloudflare 边缘提供的 `CF-Connecting-IP`。边缘路由和同区域 Worker 须由受信方管理，以保持该头的来源。示例见 cloudflared 配置 `daemon/deploy/cloudflared.example.yml` 和 [Cloudflare 请求头文档](https://developers.cloudflare.com/fundamentals/reference/http-headers/#cf-connecting-ip)。

Unix 监听器的信任边界是套接字的本地访问权限。登录限流只采用所选代理头中的单个裸 IP。缺失、重复、列表或无效值使用共享计数桶。TCP（包括回环）始终按连接对端 IP 计数。代理头仅用于登录限流。

从仍使用已移除配置字段的版本升级时，重启前按当前字段集更新 `daemon.json` 和 SQLite 中的 `repo_overrides`，并确认 `<state_dir>/daemon.sqlite` 指向原数据库。

可选的 `protected_paths` 可设在 `defaults` 或单个 `repos[]` 条目。仓库省略此字段时继承默认值，显式 `[]` 清空继承值。匹配从仓库根目录开始，区分大小写，使用 `/` 分隔路径段。整段 `**` 匹配零个或多个路径段，因此 `apps/**/migrations/*.sql` 也匹配 `apps/migrations/init.sql`。其余路径段使用 Go `path.Match` 的 `*`、`?`、字符类和反斜杠转义语义。空白、无效通配符、以斜杠开头或包含空段、`.`、`..` 的模式均会报错。

`SIGHUP` 重载采用「先整体校验，再原子应用同一份快照」的方式更新全部热字段：节点并发容量 `max_concurrent_tasks`、Pi 轮次上限 `max_concurrent_pi_turns`、节点队列检查预算 `git_merge_queue_max_checks`、各托管 Repo 的文件上限 `repos[].max_active_tasks`、三份保护列表 `protected_paths` / `protected_branches` / `authorized_responders`，以及启用队列仓库的 `git_merge_queue` 检查参数（`check_command`、`batch_size`、`parallel_checks`）。重载文件针对进程当前生效配置解析出一份完整快照后整体发布；任一适用字段非法或应用、持久化失败时整个重载失败，只报告字段和脱敏限长的单行原因（涉及 `repos[]` 条目时附条目序号；节点级字段与读取、持久化错误没有序号），不回显原始输入，Daemon 保留上一份完整生效配置继续运行。

三份保护列表每次成功重载都按启动期继承语义从当前文件重算：仓库显式列表（含显式 `[]`）直接替换继承值；省略或 `null` 继承重载文件 `defaults` 中的同名列表；两者都缺省时回落到空启动默认值，因此从文件移除某项即丢弃旧值，不会残留上一份配置的保护规则。重载文件 `defaults` 中显式设置的列表同样作用于文件未列出的托管仓库，托管范围保持不变。

队列检查参数只对基线中已启用且已配置队列的托管仓库生效；远端与队列启停在重载中保持进程当前值（块内的 `remote` 成员被忽略），既不能新增或移除队列，也不能更换远端。整个 `git_merge_queue` 块省略或为 `null` 时（包括文件移除对应仓库条目），当前生效的检查参数原样保留。块内重新给出 `check_command` 视为整块编辑：空白等非法命令会让整个重载失败，省略、`null` 或 `0` 的 `batch_size` / `parallel_checks` 回落启动默认值（4 / 2）；不带命令的稀疏编辑保留每个省略字段在当前生效值，显式 `null` 的 `check_command` 按省略处理，显式空白字符串按非法值处理。已停用、未配置队列或未知仓库上的队列配置与本进程无关，解析前即跳过，即使格式非法也不会让重载失败。

省略的节点字段按共享启动默认值生效：`max_concurrent_tasks` 回落 `3`，`max_concurrent_pi_turns` 与 `git_merge_queue_max_checks` 回落 `4`——自定义过检查预算后，再次重载省略该字段的文件会把预算重置回默认值；显式值按启动规则校验（节点并发与 Pi 轮次须为正整数，检查预算 1–256）。托管仓库集合、各 `base_branch`、仓库启停和已保存的 Repo API 覆写行从不被重载修改：文件中出现的未知仓库只记录文件上限，不会被新增托管。既有配置文件无需修改即可继续加载。其余字段（如 `proxy`、`login_proxy`、`roles`）仍只在启动时读取；仓库 API 热覆写及已保存的覆写记录继续使用现有字段，仍可独立修改 `merge_policy`，读取时依旧优先于文件值。

### 3.2 五层硬隔离与公平调度

- **① 数据与游标隔离**：所有任务主键为规范化 `owner/repo#number`（repo 大小写不敏感去重）；`discovery_cursors` 按 `repo` 独立推进。
- **② Git 工作区隔离**。本地缓存为 `<state_dir>/worktrees/<owner>__<repo>/repo.git`，每个任务使用独立 worktree `<state_dir>/worktrees/<owner>__<repo>/worktrees/issue-<num>` 和分支 `clickvibe/issue-<num>`。
- **③ 合并锁隔离**：按 `(repo, base_branch)` 加锁，仓库 A 合并绝不阻塞仓库 B。
- **④ 凭据隔离**：执行 `gh`/`git` 时按 repo 注入 `GH_CONFIG_DIR`。
- **⑤ 运行时策略隔离**。`merge_policy`、`roles`、`required_label`、`github_comment_feedback`、`max_workers_per_task`、`max_active_tasks`、Worker 单轮超时和 `enabled` 支持 Repo 级 API 热覆写，保存在 `repo_overrides` 表。
- **公平调度**。Daemon 在同一个 SQLite 领单事务中读取 Repo 的生效配置并检查全局与 Repo 槽位。Repo 上限通过 API 提交后，后续提交的领单遵循新上限。`SIGHUP` 成功时，节点容量、Repo 文件上限及同一快照内的保护列表与队列检查参数原子生效，对领单和后续远端写入同步可见。`running`、`reviewing`、执行旧式合并的 `merging` 和带运行中 Worker 的 `needs_input` 各占一个任务槽位。等待 Git 合并队列的任务释放槽位，由该队列单独限制并发。调低上限后，已领任务继续执行，Repo 的占用数降到新上限以下才可领取新任务。其他符合条件的 Repo 可使用空闲的全局槽位。有空闲槽位时优先领取合并交割单，再领取普通任务。Repo 顺序按编码负载和上次编码领单时间选择，Repo 内按 `created_at ASC` 领单。`last_dispatched_at` 只跟踪编码领单。处于 Drain 中或仍有未接管的 Runner 时暂停全部领单。

### 3.3 分支策略、多 `base_branch` 抽象与 `main / dev` 最佳实践

- **引擎默认配置**：Daemon 的 `defaults.base_branch` 保持通用兜底值 `"main"`，**不硬编码双分支概念**，避免接入默认仅有 `main` 的仓库时开箱即报错；具体默认基线分支按 Repo 覆写（如 `dev`、`v2`、`main`）。
- **多 `base_branch` 统一抽象（演进设计）**：不区分“长期维护分支（如 `main` hotfix / `release/*`）”与“临时 feature 分支”，统一收敛为四条极简规则：
  1. **1 个默认 `base_branch`**：Repo 级 `base_branch` 作为默认目标分支，90% 常规任务无需显式指定，保持零操作负担。
  2. **Task 级可选覆写**：单个 Issue / 任务可在领单前显式指定目标 `base_branch`（缺省回退到 Repo 默认值）；Daemon 校验远端存在该分支后将其持久化绑定到任务（worktree 切出、基线核对、PR `base` 与合并队列均以任务绑定的 `base_branch` 为准）。
  3. **非默认分支高亮**：任务目标分支与 Repo 默认值不同时，飞书建单确认、进度卡、`ready_to_merge` 审批卡与 Web Console 均需醒目标注目标分支，防止审批看走眼。
  4. **受保护分支强制人工批**：沿用 `protected_paths` 的降级思路，支持受保护目标分支规则（如 `protected_branches: ["main", "release/*"]`；该列表与 `protected_paths` 一样支持 `defaults` 继承和 `SIGHUP` 快照热更新，见 §3.1）。命中受保护分支时，即使仓库为 `auto-if-green`，在进入合并或入队前也强制停在 `ready_to_merge` 等待人工确认；若远端目标分支在执行或排队途中被删除，则转入暂停/人工核对并给出明确原因，不无限重试。
- **推荐实践（`dev` 集成 + `main` 发布）**：在多任务并行开发且启用严格基线核对（见 §6.3–§6.4）的场景下，推荐将仓库的 **`dev` 设为 `base_branch` 并配合 `merge_policy: "auto-if-green"`**，而将 **`main` 保留为人工发布分支**：
  - **缓解严格模式下的“审批雪崩”**：若直接以 `main` 为 `base_branch` 并使用 `manual` 审批，多个已审完的 PR 停在 `ready_to_merge` 等待人工确认期间，只要合入其中一个，其余 PR 就会因 `main` 推进而全部触发严格基线失效并返工。使用 `dev` + `auto-if-green` 时，PR 审完即刻拿锁合入 `dev`，将 Review 到 Merge 的窗口压缩到秒级。
  - **保护 `main` 始终可发布**：AI 并行产出的多个 PR 先在 `dev` 完成持续集成与联调验证，人类不再逐个审批每个小 Issue，而是按阶段/里程碑将 `dev` 整体验收后合并到 `main`。
- **何时无需额外拆 `dev`**：若仓库本身已有长期开发集成线（如 `v2`），或完全通过 Git Tag / Release 做发布隔离且允许 `main` 作为集成分支，则直接将 `base_branch` 指向该集成线即可，避免多维护一条长期分支与 hotfix 回流成本。

---

## 4. Issue 发现与 Opt-out 准入规则

1. **游标扫描**：新接入 repo 初始化 `started_at = now, cursor = now`，仅扫描 `created_at >= started_at` 的新 Open Issue（不翻历史旧 Issue）；每次扫描回溯 10 分钟重叠窗口防漏，`INSERT OR IGNORE` 去重，自动过滤 PR。
2. **内置排除规则**。跳过带 `clickvibe:ignore`、`draft`、`wontfix` 或 `question` 标签的 Issue，标题以 `[WIP]` 或 `[Draft]` 开头的 Issue。发现时暂缓的 Issue 由扫描器按编号重查，移除标签后即使已超出创建时间窗口也能接手。
3. **仓库准入标签**。`required_label` 为空时接管其余所有 Open Issue，填入标签后只接管带该标签的 Issue。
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
  queued --> merging: 有空闲槽位时优先恢复合并交割
  running --> merged: 已知 PR 核对确认已合入 (启动预检 / ErrNoChanges 重查 / no_changes 结单核对 · 仅 PRNumber>0 · 严格 PR 身份核对 · 清理过期 reconcile/pending 元数据)
  running --> needs_input: Lead 识别关键歧义需拍板 (发 HITL / 释放槽位)
  running --> needs_input: done 后 ErrNoChanges 重查确认无已合并 PR (查询成功 · 人工给具体修改请求或显式结单 · 不盲重试 reconcile；查询失败保留双诊断同样停 needs_input)
  needs_input --> queued: 收到自然语言答复 (持久化并交给 Lead · 领单后由 Lead 决定后续)

  running --> reviewing: Done Gate 严格基线核对通过且确认 PR 分支和正文
  queued --> reviewing: 领单恢复审查 (占 1 槽位)
  reviewing --> running: CHANGES_REQUIRED、可自动修复的 CI 失败、基线推进，或需要 Lead 处理自然语言回复
  reviewing --> needs_input: WAIT、返工达审查上限、连续设计熔断、连续基线漂移达上限，或 CI 修复禁用或耗尽
  reviewing --> merging: APPROVE + 基线一致 + CI 绿 + auto-if-green
  reviewing --> ready_to_merge: APPROVE + 基线一致 + manual (发 HITL / 释放槽位)

  ready_to_merge --> queued: 收到 approve_merge (排队恢复合并 · 不占槽位)
  ready_to_merge --> running: 收到自然语言回复，由 Lead 判断是否返工
  merging --> queued: 基线推进时排队恢复 Lead 同步，审查失效时排队恢复 Review
  merging --> ready_to_merge: 命中受保护路径或无法核实变更文件 (发 HITL / 释放槽位)
  merging --> merged: 合并守卫通过并合并成功
  merged --> queued: 人工 continue (仅已合并的部分交付，写入历史并开启下一轮)
  merged --> [*]

  running --> reconcile: 进程异常/结果不明 (发 HITL / 释放槽位)
  merging --> reconcile: 合并结果不明 (发 HITL / 释放槽位)
  reconcile --> queued: 人工核对后显式 resume / resolve

  queued --> cancelled: 人工 cancel
  waiting_deps --> cancelled: 人工 cancel
  needs_input --> cancelled: 人工 cancel
  running --> cancelled: no_changes 显式结单且核对既有 PR 未合入 (人工明确授权 · 无新增改动 / 活跃 Worker / 未消费消息)
  ready_to_merge --> cancelled: 人工 cancel
  cancelled --> [*]
```

**外部失败等待（`external_wait` 覆盖层）**：可等待类（`waitable`：连接失败、超时、HTTP 5xx/429）与需要人工处理类（`needs_human`：凭据、权限、代理认证、证书）的外部失败不产生 `reconcile_required` 或 `needs_input` 待办。任务保持 `queued` 状态并携带持久化的 `external_wait` 覆盖层，记录暂停阶段（`phase`）、失败类别（`class`）、脱敏原因（`reason`）、已尝试次数（`attempts`）、首次失败时间（`first_failed_at`）与下次尝试时间（`next_attempt_at`）。覆盖层是停泊投影，描述停在 `queued`、尚未领单的任务：`next_attempt_at` 只在停泊时存在，到点领单即进入主动尝试，尝试进行中任务按原阶段显示活动状态、不存在下次尝试时间，再次失败时按退避重新停泊，成功则清除覆盖层。任务快照与 SSE 事件可选携带该覆盖层，未识别该字段的客户端不受影响：同期发布的 Web Console 识别停泊的覆盖层并显示已知的 "Waiting for external service" 标签，未升级的 v1.11.1 飞书 Bridge 只看到已识别的 `queued` 状态，两者都不会进入「需要人工处理」或出现未知状态；等待的详细展示与文案由后续 Issue 承接。确定性失败，以及对账结论因网络以外的原因无法确认时，不进入等待，沿用现有 `reconcile` / `needs_input` 暂停与恢复指令集合。

- **等待期间**：任务释放并发槽位，不持有仓库缓存锁、合并锁或写入屏障，因此不阻塞其它任务；工作区、日志与 Lead 会话按现有暂停规则保留。`review_rounds`、`ci_repair_rounds`、`base_drift_rounds`、`consecutive_design_trips` 与任务时间预算不变，等待本身不消耗它们。等待中的任务可经 Control API 取消。
- **自动恢复**：到达 `next_attempt_at` 后任务按正常领单重新进入原阶段（复用现有的恢复阶段推导，与合并交割、审查恢复同一路径），只使用普通 `/resume` 等价的普通恢复授权；`/resume --confirm`、`/retry-merge`、`/resolve-unmerged` 仍只能由人发出。有未确认的远端操作时先复用现有对账（见 §6.4、§8.1）。
- **退避序列**：默认 1、5、15、30 分钟，封顶 30 分钟；`daemon.json` 的 `external_retry_backoff` 用时长字符串覆盖。`first_failed_at` 与 `attempts` 跨重启保留，重启后按原定 `next_attempt_at` 继续，不立即重试也不丢失。旧任务或缺少类别字段的记录按确定性失败处理并沿用现有暂停。
- **知会**：同一等待期累计满 1 小时产出一条无需回复的知会事件（含任务、阶段、脱敏原因与已尝试次数；下次尝试时间只在停泊等待时存在，尝试进行中省略）；等待持续时不重复，任务恢复后重新计时。知会的远端投递由各反馈通路自行承接：启用 `github_comment_feedback` 的仓库在原 Issue 发布一条知会评论（含 Issue 编号、阶段、脱敏原因、已等待时长、已尝试次数与下次尝试时间，尝试进行中说明正在尝试且无排期），以「无需操作，恢复后自动继续」收尾，不邀请回复、不列出任何指令；同一等待期只发一条，自动恢复不发布评论，等待期间也不产出「paused for reconciliation」。投递身份是评论尾部的保留标记行 `<!-- clickvibe:wait-notice task=<id> failed=<首次失败纳秒> -->`：发布前先在等待期上持久化"已尝试"状态，POST 结果不明时下一轮先按完整评论列表读回，读到标记即结算、不再重发；证明缺席且既有门禁（仓库仍启用评论反馈、等待期未变化，均在慢速读回之后重新核验）仍然成立时，才原子认领唯一一次重发（独立的持久状态，同时栅栏并发对账），由认领它的那一轮执行唯一一次补发 POST；补发结果同样按读回对账——读到标记即结算，结论仍缺席则停泊（不再发出任何 POST），读回失败只保持纯读暂停；只有正面识别的确定性拒绝（完整类型化 CLI 证据）可以绕过读回直接关闭投递，写入预算固定为一次首发加一次重发。投递状态随等待期存活：领单与重新停泊不丢失，等待期结束（含自动恢复）时一并消失，重启或重放不会重复发布，已确认恢复的等待也不会再补发未送出的知会；发布主体始终取认领事务内的任务快照，绝不回落到轮询快照。
- **需要人工处理类的通知**：进入等待时产出一条说明「修什么」的通知事件；同一原因影响多个任务时合并为一条并列出成员，每组只通知一次。修复后任务在下一次尝试时自动继续，不需要 `/resume`；Control API 提供把下次尝试时间提前到当前的立即重试。
- **与纯读短重试的边界**：只读调用的秒级有界重试（如 Git 执行层与模型 HTTP 的既有退避）仍在阶段内消化瞬时故障；`external_wait` 是任务级的分钟级、跨重启退避，两者互不替代。Git 执行层的分层见 [统一 Git 执行层设计](../plans/2026-12-11-git-operations-design.md)。
- **审查阶段 CI 重跑恢复（`ci_rerun`，Issue #517）**：审查阶段所需 CI 因基础设施形态失败（准备步骤命中固定 runner 超时标记、声明测试步骤从未执行、并行作业绿、仅聚合变红）时，Daemon 可代表审查发起有限次对精确失败作业的重跑。配置默认安全：`ci_rerun` 策略默认关闭，按仓库显式启用且必须以内容哈希钉住工作流文件、声明准备/测试步骤、聚合作业与超时标记；此外执行不可变步骤引用策略：每个步骤级 `uses:` 引用都必须钉在完整长度 commit SHA 上，tag/分支/本地（./）引用属于可变传递执行、一律拒绝——文件级审计只覆盖被钉住的字节本身，action 在运行时另行拉取或执行的内容在任何文件级审计之外，只能由运营者声明覆盖（运营者声明传递执行无发布、部署等副作用）；策略缺失、未启用或目标工作流未被当前策略钉住时，写入在任何请求前拒绝，整个通路降级回原有修复流程。状态机（`daemon/internal/runner`）在 `tasks.ci_rerun_json` 里维护一份对其他阶段不透明的持久化日志（store schema v40 新增列；旧任务或无法解码的日志按空日志处理，行为与升级前完全一致）：先读日志再评估，未证实的一次发送只会触发纯读回（Observe，只绑定精确 run/attempt 作业身份），绝不会盲目重发；每次发送前在记账之后、本地栅栏与单次 POST 之前再做一次新鲜的认证远端复核（顺序固定：远端复核 → 本地任务代际栅栏 → 恰好一次 POST）：候选已移动或 PR 已关闭/前进时零 POST 停止陈旧恢复，外部已推进到严格更新的 attempt 时只读采纳（绿）或按真实红降级回修复流程，传输失败或证据不明时零 POST 停泊，只有审计的失败仍在精确审计 attempt 上原样可见才放行发送。这是「写前先读」，不是提供方的原子性：读回与 POST 之间仍无上游文档化的原子前置条件（见下文残余风险）。只有严格更新且 run-ID 绑定、候选检查新鲜的观测才采纳结论；候选漂移、取消或同 attempt 状态变化一律停止且不把陈旧失败抛给 Lead。执行字节证据的边界须区分「不可变证据」与「保守历史界」：内容哈希钉与全 SHA 钉的 `uses:` 是审计时不可变的证据；而 pull_request 运行实际执行的字节来自 merge ref，GitHub 对其历史版本没有任何证据接口，因此只建立保守界——钉住内容在候选 HEAD、当前 base 顶与当前 merge 解析处逐一相同，且 run 创建时刻之后 base 分支上无触及该工作流路径的提交（List Commits 按 per_page=1 读、空数组为唯一通过，且承诺保护该合格 base 历史不被改写）；在 base 历史稳定时该界是精确的，base 在 run 与评估之间被强制改写可以逃逸该界——这一残余只被如实披露，绝不宣称是不可变证明。持久等待与预算：每次发送前由单赢家 CAS 事务记账，发送间固定 30 秒、每候选最多 2 次 POST、观测窗口默认 15 分钟（`CIWaitLimit`），等待以 `Queued + ResumeState=Reviewing + WaitDue` 的持久队门停泊、跨重启存活且不消耗 `ci_repair_rounds`、不产生外部失败等待覆盖层；窗口用尽、明确拒绝（完整类型化 403/404 证据）或预算耗尽各只做一次事务性升级（`needs_input`），区分「测试被跳过」与真实失败文案，只提供当前状态合法的恢复动作（如 `/resume`），绝不自动二次 POST。残余风险：GitHub Actions 的作业重跑端点没有公开文档化的原子前置条件，被接受的唯一重叠窗口是「最后一次读回与 POST 之间」GitHub 自家界面侧的独立推进；任何其它外部推进、其它写入方或更宽的窗口都不在系统容忍范围内，且该窗口无法用任何测试夹具证明其不存在，系统只能事后通过读回对账（采纳严格更新的外部推进、对不确定结果停泊或升级），并在文档层面如实记录。发布边界：生产 Daemon 构造器已在 `serve`（`daemon/cmd/clickvibe-daemon/main.go`）接入该通路：`Engine.CIRerun = runner.NewCIRerunGateway(client, repos.Resolve)`，与其它引擎边界共用同一个 `github.Client` 与仓库解析器；通路本身在仓库没有已启用的 `ci_rerun` 策略时惰性（策略缺失或 `enabled=false` 在任何请求前拒绝），因此默认配置下行为与接入前逐字节一致，本仓库不包含任何已启用的配置。单次写入语义保持：每次远端写入只尝试一次，结果不明时通过读回对账，绝不自动二次 POST；自动恢复无法继续（明确拒绝、已证实的暂态重试耗尽或写结果未证实）时只发一次可执行的、区分「测试被跳过」与权限/目标缺失措辞的安全通知，且结果未知期间绝不提示人工重跑。测试通过类型化桥接（`NewCIRerunGateway`）在隔离的 fake gh 上覆盖真实审查入口端到端行为，并在构造器层面验证接线与「默认禁用配置零新读」的失败闭合语义。
- **独立审查员的临时模型限流等待（#516）**：分离式独立审查员回合以可信的终止事件收尾（`terminalTurnError` 包裹的错误链通过 `errors.As` 暴露结构化接口 `{ error; ReviewerRetryNotBefore() time.Time }`；提示为零值表示服务商未给出排期，类型化分类仍然成立，退避序列单独生效）。当且仅当该类型化分类存在时，审查回合按共享的受守卫收尾路径处理（新启动与重启后接管的失败走同一路径）：先验证关闭已结算的审查会话，再在单一事务内完成旧运行并把任务停泊到普通 `queued` + `resume_state=reviewing`（复用本节的 `external_wait` 覆盖层，`class=waitable`、原因键 `reviewer_rate_limit`，槽位释放、知会、取消、恢复指引全部沿用既有等待语义），准入守卫在停泊事务之前取得（与普通接手路径一致），并持有到旧临时审查工作树与冻结续接件的清理验证完成，已到期或手动提前的等待都不会在清理窗口内开新审查。到期领单重新进入普通审查入口，重核任务、PR、候选 HEAD、目标基线与 Issue 契约后按现有策略重新审查（基线已推进时走既有漂移路由，不沿用旧证据）。审查等待的退避与预算独立于 `external_retry_backoff`、审查轮次与 CI 返修轮次，记录在等待期的专用模型记账上（`model_retry_attempts` / `model_first_failed_at`；服务商给出的明确重试时刻持久化为 `model_not_before`，到点前 Control API 的立即重试（retry-now）按类型化冲突拒绝（409，单行注明阶段、该时刻与仍有效的选项：等待自动恢复或该等待的专用 `/cancel`），到点后与无提示的模型等待一样恢复普通 retry-now）：最多三次重审（30s、2m、5m），从首次失败起的有限总时限 15 分钟；期间发生的不相关等待（如 GitHub 等待）保留该记账，预算跨重启、领单与穿插等待连续；明确的服务商重试时刻在总时限内被尊重，超出总时限（或次数用尽）时只升级一次：原子完成旧运行并按普通 `review_takeover`（同一 `review_takeover_v1` 引用与既有 HITL/API 处理）停到人工接手，原因注明已尝试次数与脱敏最近原因，模型预算随之结束不可重启。没有类型化分类的终止（确定性错误、未知原因、取消、正文包含 429 但已交付有效结论的回合）不进入本路径，沿用既有接手或正常应用；已生效的人工接手与待确认副作用优先，收尾写入以版本号与执行代守卫，并发移动的行一律让位。

**托管 CI 健康等待（`ci_wait` 记录，#515）**：托管 GitHub CI 的必需检查仍在运行时，任务是健康推进而非外部服务故障：reviewing（审查批准的 CI 门禁，含 #380 并行审查期间观察到的 pending）与 merging（合并守卫的 CI 核对）阶段在本地轮询窗口（`CIPollInterval`/`CIWaitLimit`，默认 15s/15m）内正常 pending 到期时，任务自动停泊为 legacy `queued` 并携带内部 `ci_wait` 记录（Schema v39 的 `ci_wait_json`（dev v37 intake 材料与 v38 Specs 之上追加的 v39 迁移列），无公开投影、无 SSE/事件、无 `task.wait_notice`、不进入 needs-human 组、不新增恢复指令），`resume_state` 钉住被打断的阶段，经既有 #454 准入 due 门控（`wait_next_attempt_at`）在下次轮询到期时自动重取，等待期间释放并发槽位，不持任何锁或写屏障。记录绑定阶段、PR 号、候选 HEAD、冻结基线 SHA/分支及 Issue/PR 摘要；任何绑定变化（候选或基线移动、阶段流转、pending effect 出现）在同一保存中原子作废记录，过期证据绝不授权后续阶段。重取的尝试优先应用记录中冻结的已验证审查批准（原始判定文本 + run/轮次溯源指针：判定文本保存在 `ci_wait` 记录内直至恰好应用一次后随记录清除；detached Reviewer 的 continuation sidecar 始终是原始判定文本的持久出处，记录内副本是经校验的应用副本，二者指向同一 run，不存在第二次发布），经既有审查结果事务恰好应用一次，不重复 Reviewer、不计修复轮次；绑定不再匹配时丢弃并按新快照重走。已知失败与未完成检查作为诊断证据随记录保存，仅在当前快照确认门禁失败（`!ChecksGreen && !ChecksPending`）时触发既有 CI 失败交接（一次，禁用/额度耗尽规则不变）；合并阶段永不路由审查修复。区分正常 pending 窗口到期与父取消及已分类 GitHub/I/O 错误（含进程已退出携带 stderr 的 close 竞态）：只有本地窗口纯超时才停泊，取消按取消处理，读错误保留既有失败路径与 unknown-effect 审计/对账行为。升级界限（自首次观察到 pending 起计，含首个 in-slot 窗口）：缺失预期证据（pending 且无任何预期失败或未完成检查）满 30m、无可观察检查状态进展满 60m、总等待满 4h（有进展也升级）——升级前先做一次新鲜快照并保持既有 green/failure/identity 门禁优先级，然后转入当前阶段的普通 `reconcile` 暂停，单行脱敏提示含阶段、已等待、已知失败与未完成检查，不嵌命令；人工 `/resume` 即普通恢复准入，开启全新等待 episode。既有外部失败等待与 CI 等待的 due 归属：可等待/需人工失败停泊时外部 overlay 独占下一次尝试的 due 调度；绑定仍然匹配（同阶段、同 PR、同候选且无 pending effect）的 CI 记录连同其时钟与已验证 deferred 批准在停泊中保留，因此一次已分类的间歇性读故障不会重置 CI 4h 等待界限或在故障恢复后迫使第二次 Reviewer。绑定失效、pending 写意图（对账优先）原子作废 CI 记录，终态与人工暂停照旧清除；外部 episode 结束后回到健康 pending 时，CI 停泊重建（沿用原 CI 时钟）并清掉外部 episode 的残留记账（含通知标记）。调度器唤醒与重启都读取持久 due 瞬间，不提前也不丢失。本地窗口到期若已跨过任一升级界限，停泊把下一次新鲜读取安排为有界非零的逾期重检（1 分钟），既不无限等待也不高频空转；升级仍只发生在新鲜 pending 快照上。

### 5.2 核心 SQLite 表结构（WAL 模式）

| 表名 | 核心字段 | 用途 |
|---|---|---|
| `discovery_cursors` | `repo (PK)`, `started_at`, `cursor`, `enabled`, `last_dispatched_at` | 各 Repo 发现游标与编码派单 Round-Robin 时间戳（`last_dispatched_at` 仅编码领单推进） |
| `tasks` | `id (PK)`, `issue_key (UNIQUE)`, `repo`, `issue_number`, `title`, `state`, `depends_on_json`, `branch`, `pr_number`, `pr_url`, `pr_body`, `lead_session_id`, `reviewed_sha`, `reviewed_base_sha`, `review_rounds`, `ci_repair_rounds`, `base_drift_rounds`, `consecutive_design_trips`, `steering_json`, `partial_delivery_json`, `delivery_history_json`, `reconcile_reason`, `created_at`, `updated_at` | 任务主状态、待同步的交付描述、人同意的部分交付记录（`partial_delivery_json`，空值为普通交付）、已完成部分交付轮次的历史数组（`delivery_history_json`，Schema v36，按从旧到新存 `{round, pr_number, pr_url, remaining, deferred, merged_at}`，空值为无历史轮次）、审查计数及严格基线校验快照 |
| `task_runs` | `id (PK)`, `task_id`, `parent_run_id (NULLABLE)`, `role (lead/worker/reviewer/merge)`, `label`, `prompt_path`, `target_files_json`, `backend`, `model`, `session_id`, `attempt`, `pid`, `process_start_time`, `status`, `changed_files_json`, `tokens_in`, `tokens_out`, `duration_ms`, `result_summary`, `log_path`, `started_at`, `finished_at` | **Run Tree 主表**：记录所有 Lead / Worker / Reviewer 的父子分工、进程 marker、日志路径与用量 |
| `attentions` | `id (PK)`, `task_id`, `kind`, `revision`, `prompt_text`, `status (open/resolved)`, `resolved_by_channel`, `response_text`, `external_refs_json`, `created_at`, `resolved_at` | 统一 HITL 待处理事项，保证多通路原子收敛 |
| `repo_overrides` | `repo (PK)`, `config_json`, `etag`, `updated_at` | API 热更新的 Repo 级配置覆写 |
| `api_events` | `id (AUTOINCREMENT PK)`, `type`, `task_id`, `run_id`, `payload_json`, `created_at` | 持久化 SSE 事件流，保留最近 10,000 条 |
| `lead_public_replies` | `turn_id (PK)`, `task_id`, `status`, `text`, `accepted_at` | 与 Lead 决策同事务接受的公开答复，独立于 SSE 保留窗口 |
| `idempotency_keys` | `key (PK)`, `method`, `route`, `payload_hash`, `status`, `response_code`, `response_body`, `created_at` | 写操作幂等与防崩溃盲重放 |
| `board_reads` | `id`, `read_at`, `reader_role`, `reader_id`, `reader_label`, `task_id`, `repo`, `issue`, `target_repo`, `target_issue`, `query` | 每次留言板读帖的身份与查询快照，含重复查询与空结果 |
| `board_read_posts` | `read_id`, `position`, `post_id` | 按响应顺序关联实际返回的帖子，不复制正文 |
| `board_quotes` | `post_id`, `position`, `quoted_post_id` | 按作者指定顺序关联已有帖子，和新帖在同一事务中写入 |

### 5.3 留言板阅读流水

发帖可选用 `cv-board post --quote 33 --quote 34 < notes.txt`，对应纯文本 HTTP `POST /api/v1/board/posts?quote=33&quote=34`。允许引用自己的历史帖或其他托管项目的帖子。SQLite v34 仅新增关系表和索引，不推断历史引用。引用无效或不可读时整次发帖失败，不产生通知、唤醒或读取记录。

每帖最多 20 个引用，读取按原顺序附带一层 `quotes`（来源 ID、仓库、Issue、作者和最多 120 字的正文摘录，截断时追加省略号），避免按引用链不断放大页面。来源项目不再可读时省略该引用，无引用时省略字段。搜索、排序、分页和阅读流水仍只针对主帖。

`board_enabled` 开启时，HTTP 成功写出响应或 `cv-board` 成功发布回执后，Daemon 才将该页送入有界后台队列。这不代表 Agent 已看到、理解或采纳内容。时间为写出时的 UTC Unix 纳秒，不是落库时间。读帖不等待写入；进程崩溃可能遗失未落库记录，不补录历史。队满或写库失败时，后台按分钟及退出时汇报有变化的进程累计计数 `queue_full`、`sqlite_write_failed`。

用 `sqlite3 -readonly <state_dir>/daemon.sqlite` 查询。按帖子查谁在何时取得过它（将 `5` 换为帖子 ID）：

```sql
SELECT datetime(r.read_at / 1000000000, 'unixepoch') AS utc, r.id, r.repo, r.issue,
       r.task_id, r.reader_role, r.reader_id, r.reader_label
FROM board_read_posts AS p JOIN board_reads AS r ON r.id = p.read_id
WHERE p.post_id = 5
ORDER BY r.read_at, r.id;
```

按读者查每次返回的帖子（替换角色和 ID；Lead、Worker 用 Actor ID，Reviewer 用 Run ID）。同一次请求共享 `r.id`，`post_id` 为空表示该次没有匹配帖子：

```sql
SELECT r.id, datetime(r.read_at / 1000000000, 'unixepoch') AS utc,
       r.target_repo, r.target_issue, r.query, p.position, p.post_id
FROM board_reads AS r LEFT JOIN board_read_posts AS p ON p.read_id = r.id
WHERE r.reader_role = 'worker' AND r.reader_id = 'w-example'
ORDER BY r.read_at, r.id, p.position;
```

上述四张表同时是 Web Console「留言板」只读观察（Issue #484）的事实来源。观察走既有 Control 鉴权
（机器 Bearer 或 Console 会话 Cookie，Agent 会话令牌一律无效）下的 `GET /api/v1/board/observe/*` 控制端点：
纯 SELECT，不写入、不重试、不重建，不产生任何 Agent 读写记录，也不新增表、索引或配置项。
可见性是当前配置的托管仓库允许表（与留言板服务一致的不区分大小写 `cfg.FindRepo` 成员关系，
含未启用调度的仓库），在每次投影前生效；可选 `repo` 是范围过滤而非授权，不在允许表内时列表为空、
详情 404，不泄露存在性。收集开关 `board_enabled` 关闭时观察仍可读取已持久化历史，Agent 行为不变。
跨项目联系人按任一端匹配所选项目；来自范围外的一次读取只贡献来自所选项目的返回帖。
端点契约、参数枚举与错误行为见 [OpenAPI](../contracts/daemon-api.openapi.yaml) 的 `board` 分组。

---

## 6. 执行内核：`Lead Agent + cv-worker` 异构动态调度

> **相对 `06cb061` 基线的演进重点**：不再由 Go 代码硬编码静态 Wave JSON 编排器（`plan.go` / `waves.go`），而是将单 Issue 内部的动态拆解与子任务调度交给 **Lead Agent**，由 Go 提供轻量可靠的 **`cv-worker` 工具与外层独立 Review/合并门禁**。

### 6.1 三角色职责与成本分层

| 角色 | 典型模型 | 职责边界 |
|---|---|---|
| **`lead`**（单 Issue 总控） | 强模型（Codex / Gemini 4 Neon） | 领到 1 个 Issue + 1 个干净 `worktree` 后判断歧义、确定接口方案，负责协调、决策、集成和验证；所有源码与测试修复（包括极小冲突）都通过 `cv-worker` 委派给 Worker。Lead 可自由使用 `cv-worker talk` 沟通，只有接口或依赖等实质变化需主动通知受影响 Worker。集成验证后输出交付摘要和 PR 描述，由 Daemon 推分支和同步 PR；人工明确授权无需改动时可输出 `no_changes` 显式结单（§6.6）。 |
| **`worker`**（执行者） | 仓库配置的 Worker 模型 | Lead 通过 `cv-worker` 派工。`roles.worker.backend` 指定的 CLI 直接接收完整 Issue，在独立 worktree 内按任务需要修改任意文件，完成编码、测试和修复，向 Lead 返回结果摘要。可用 `cv-worker talk lead` 或 `talk WORKER_ID` 与同任务对端自由沟通、协商接口或答复。 |
| **`reviewer`**（独立门禁） | 强模型（全新上下文） | 加载 `skills/clickvibe-pr-analyze/`，在独立的可写 detached worktree 验证精确候选版本及 PR 元数据，输出三态决策。 |

### 6.2 Worker 调度与执行

**一个需求对应一个 Lead 会话。** Web Console 和飞书沿用仓库的 Lead 配置。需求确认时，服务端把 CLI 返回的会话标识与话题、目标分支和模型连接一起保存在需求记录中。建单和排队不需要保持 CLI 进程常驻。任务第一次获准实施时，通过 Issue 绑定恢复原生对话，同一会话 ID 在任务工作目录中接着派工。先前的只读工具只用于讨论阶段，执行权限按任务配置重新应用。基线变化时核对影响范围。来自 GitHub 且没有前序对话的 Issue 和缺少会话记录的旧任务仍从 Issue 开始。已有执行会话的恢复和后续交付轮次沿用任务记录。

[Actor 编排规格](./actor-orchestration.md)定义了双工会话、持久 Mailbox、`cv-worker` 命令、结构化回报和重启恢复。Human input 和任意 Worker 完成事件均可唤醒 Lead。Lead 每轮可以看到当前任务还能并行启动多少名 Worker。它根据 Issue 和已有信息，按可独立交付的成果简短派工，无需为用满名额而拆分。Worker 自动收到完整 Issue，在独立 worktree 中按需修改任意文件，自行查阅代码，并通过 `cv-worker talk` 与同伴商定接口和实现细节。Lead 按实际改动集成提交、协调处理冲突，必要时用 `cv-worker logs` 查看 Worker 最近日志。

新 Worker 收到派工时的团队名册。用 `cv-worker team` 可按需刷新名册和任务并发信息。名册中的 `worker_count` 包含空闲成员，空闲成员不占并发名额。`lead` 与 `self` 含 Actor 标识和状态，`workers` 每项含标识、`label` 和可见状态，不提供 `elapsed_ms`，并随 Worker 加入、结束或关闭更新。`cv-worker send` 只承载正式派单或纠偏。用 `cv-worker talk` 可以和同任务 Worker 自由沟通，收件人可填 Worker ID 或名册内唯一的派工标签。Worker 也可用 `lead` 联系 Lead。回复可选。`talk` 可唤醒空闲 Lead。运行中 Worker 在当前 turn 内收到，空闲 Worker 保留到下一次执行。任何一方都不因等待回复暂停当前工作。Lead 可自由沟通或按需回复，只有接口或依赖等实质变化需主动通知受影响 Worker。

### 6.3 PR 交付、严格基线核对与独立 Review

- **Review 前置基线门禁（Done Gate）**：Lead 在 `done` 结论中提供 `pr_body` Markdown（省略时使用 `summary`）。在确认无 `running` Worker 后，Daemon 先执行 `git fetch origin <base_branch>` 核对当前任务分支是否已包含最新 `origin/<base_branch>`（`git merge-base --is-ancestor origin/<base_branch> HEAD`）。若落后，**拦截不进入 `reviewing`**，向 Lead Mailbox 投递 `base_branch_stale` 事件，要求 Lead 在主 worktree 同步最新基线，将冲突代码修复委派给 Worker，并保留集成复测后再输出 `done`。提交候选时若主 worktree 相对 base 无改动（`ErrNoChanges`），不进入基线核对与 PR 交付，按 §6.6 分流收口。通过门禁后，Daemon 冻结当前 `origin/<base_branch>` SHA 作为候选 `reviewed_base_sha`，持久化 `pr_body` 并拼接关闭首行（人同意的部分交付改用普通引用，见下条）创建/更新 PR 并回读确认（远端更新结果不明时进入 `reconcile`）。
- **PR 描述的组成与来源 Issue 的关闭**：PR 描述由 Daemon 拼接，普通交付首行固定为 `Closes #<issue>`，其后是 Lead 的 `pr_body`。可经人工授权修改的 GitHub 字段只有 Issue 正文（`issue_body`）和 PR 标题（`pr_title`），PR 描述不在其中。Daemon 投递时把归一化后的线上描述与拼接结果比对，不一致就整体重写，手工改动因此会在之后的投递里被写回。由 Daemon 执行的合并（直接合并、合并队列落地）在合并得证后先登记关闭意图，再关闭来源 Issue 并回读确认，不依赖 GitHub 对 `Closes` 的自动关闭（PR 合入非默认分支时 GitHub 不会自动关闭）；人同意的部分交付跳过这步收尾（见下条）。PR 被外部合并，或启动预检发现已合并时，Daemon 只把任务收敛为 `merged`，不写 Issue。Lead 的说明写明这两点，并要求：不要求任何人修改 PR 描述。任务交付不了、审查门禁也了结不了的验收工作（例如需要只有人才能安排的环境或对接方的检查）不能留在来源 Issue 里：人工尚未决定它的跟踪方式时，Lead 不先提交 `done`，而是作为 `needs_input` 决定请人工决定。人工有两种跟踪方式：另开后续 Issue（Lead 不能建 Issue），或同意本轮部分交付，让来源 Issue 保持打开（见下条）。这个决定放在交付前，不依赖审查门禁：审查员的三态决策以阻塞发现和证据门禁为准，不保证每一条未覆盖的验收标准都会停下来等人。决定做出后，Issue 正文的修改照旧走既有授权，审查员按当前 Issue 正文核对约定含义，以免就同一件事再问一次。`pr_body` 提到人工已开出的后续 Issue 时只做普通引用、不带关闭关键字（否则 PR 合入默认分支时 GitHub 会顺带关闭它）。
- **部分交付（partial delivery）**：一轮可以只交付来源 Issue 的一部分，这个决定只能由人做出，Lead 不得自行声明。人同意后，Lead 在**绑定该轮送达人工回复的 `answer` 结论**上记录 `"delivery_decision": "partial"`，可同时给出 `"deferred_evidence"`（列出人同意本轮不作必需的、Issue 已声明的 `- CI:` / `- Manual:` 证据名）并以 `"continue_work": true` 继续工作；`"delivery_decision": "complete"` 表示人撤回该决定。撤回会让下一次合并重新关闭来源 Issue，所以只有该轮送达的人工回复一字不差是「取消部分交付」时才被接受。决定必须绑定已送达的人工回复：没有回复、`delivery_decision` / `deferred_evidence` 出现在其他结论上、`partial_delivery` 出现在非 `done` 结论上，或推迟了 Issue 未声明的证据名，结论一律按字段级原因拒绝。记录被拒后，或这条答复被新到的输入（例如 Worker 结果）顶掉而未被处理时，紧接着的一轮可以对着同一条回复重记；重记自己再被拒或再被顶掉，机会继续顺延，直到记录成功、Lead 给出不带 `delivery_decision` 的结论，或连续三次被拒按既有规则暂停。同一条 `answer` 上的 GitHub 授权被拒时，`delivery_decision` 也不会被记录，拒绝原因里会告诉 Lead 下一轮可以单独重记。任务上的记录写的是带人回复的那一轮，而不是写下记录的那一轮。决定生效期间，每个 `done` 必须声明 `"partial_delivery": {"remaining": "<Markdown：仍未完成的验收事项>"}`——生效时缺失、未生效时出现都被拒绝；`pr_body` 或 `remaining` 含指向来源 Issue 的关闭关键字（`close` / `fix` / `resolve` 系列 + `#<编号>`）也被拒绝。候选相对工作区 base 新增的提交信息里出现同样的关键字同样在拒绝之列：GitHub 会因合入默认分支的提交信息关闭 Issue，而 Daemon 从不强推改写历史。Daemon 在 `done` 被接受前读取本地提交历史（不联网），命中就拒绝并请 Lead 改写尚未发布的提交；提交已经发布过时由 Lead 请人决定。Daemon 把这类 PR 描述写成首行普通引用 `Refs #<issue>`，随后是引用块「部分交付 / Partial delivery」（写明合并后不关闭来源 Issue）与「剩余验收事项 / Remaining acceptance work」清单，其后仍是 Lead 的 `pr_body`，照旧整体写回、不要求人修改。合并收尾相应变化：由 Daemon 执行的合并（直接合并、合并队列落地）不读、不写来源 Issue，也不登记 `close_issue:` 关闭意图；`ready_to_merge` 审批提示写明合并不会关闭 Issue；启动预检与外部合并照旧不写 Issue，并保留任务上的部分交付记录。任务照常以终态 `merged` 结束、不打开待办；Issue 上的受管标签投影为 `clickvibe:partial`（代替 `clickvibe:merged` / `clickvibe:externally-merged`）；发现层不会为仍打开的 Issue 重建任务或改写已合并的任务。本轮审查门禁的必需证据是 Issue 声明减去人同意推迟的名字，其余声明照常必需，撤回后全部恢复必需。在同一个 Issue 上继续下一轮见下条。
- **继续交付（continue round）**：已合并且带有 `partial_delivery` 记录的任务可由人显式发起下一轮——经 Control API `POST /api/v1/tasks/{id}/actions/continue`、飞书任务话题 `/continue` 或 Web Console「Start next round」按钮；系统绝不自动开始下一轮。其他状态或未带 `partial_delivery` 记录的任务一律以 `409 continue_unavailable` 拒绝（单行消息点名当前阶段，或说明原因）；若已完成轮次缺少有效 PR 身份，同样以该代码拒绝写入。流转在单个 SQLite 事务内完成（`ContinuePartialDeliveryRound`）：将已完成轮次 `{round, pr_number, pr_url, remaining, deferred, merged_at}` 追加进 `tasks.delivery_history_json`（从旧到新，当前运行轮次为历史长度 + 1；`pr_url` 缺失时按已校验的 `owner/repo` 与 `pr_number` 推导规范 GitHub 链接），并将全部轮次级字段重置为全新 `queued` 任务——清空 PR 字段、审查与批准记录、各类轮次计数、steering、答复、对账/待决操作、Lead 会话、`setup_complete`、`resume_state`、`external_merge`、`reviewer_verification`、`partial_delivery`（因此已声明的全部证据重新必需）、外部等待状态、`effective_base_branch`（下轮重新绑定目标分支）与 `worktree_cleaned`（下次终态统一回收各轮工作区）；保留永久任务身份（`id`、`issue_key`、`repo`、`issue_number`、`title`、`created_at`、依赖列表与声明的 `base_branch`）。同事务把任务的 Lead Actor 行重置为全新空白 `idle` 状态（保留规范 ID 与既有 `actor_turns` 历史，丢弃上一轮残留的待投递邮箱消息），使下一轮启动全新 Lead 会话，提交后唤醒调度器（幂等重放不重复唤醒）。按轮命名规则：第 1 轮保持 `clickvibe/issue-<N>` / `issue-<N>` 不变，第 `r ≥ 2` 轮使用 `clickvibe/issue-<N>-r<r>` / `issue-<N>-r<r>`（目标分支校验同时拒绝本轮自身分支名），首次准备时从拉取到的最新基线 tip 新建（同轮内返工与恢复继续复用本轮工作树与分支）；Worker 子工作树（`<N>-sub-<id>`）、Lead 会话目录（`.lead-sessions/<N>`）与受管临时目录（`agent-tmp/<owner>__<repo>/issue-<N>/`）仍按 Issue 编号组织，独立评审临时工作树（`.reviews/issue-<N>-r<r>-<id>`）与 Worker 根目录（`.cv-worker/issue-<N>-r<r>`）带轮次叶名，受管路径识别与终态清理覆盖该 Issue 全部合法轮次的工作树与目录。为消除后台清理与 `continue` 的竞态，`cleanTask` 向 `CleanupTerminal` 传入终态复核回调：在持有仓库缓存锁（与 `Prepare` 同一把锁）后、删除 Git 工作树前，以及持有受管临时目录仓库锁后、删除共享的 Issue 临时目录前，分别复核任务仍处于选中终态且版本号未变；若已开启下一轮则跳过且不报错，上一轮残留留待下次终态一并回收。删除之后的每一步（运行时目录与终端 runner 日志的清理、运行日志的清理）之前再复核一次：`continue` 不持有这些锁，其间已开启下一轮的任务就此结束清理且不报错；最后的「已清理」标记按同一终态与版本号写入，任务已变化时写入被拒绝，同样不算失败（任务保持未标记，下次终态一并回收各轮残留）。新一轮按普通交付轮次执行：使用新分支与新 PR，PR 描述恢复以 `Closes #<issue>` 开头、照常独立 Review（审查员被告知该候选属于继续交付轮次）且全部已声明证据重新必需，由 Daemon 合入后关闭来源 Issue；新一轮 Lead 的提示词携带此前各轮交付历史（已合入的 PR、推迟过的证据与剩余事项）以及全部声明证据重新必需的规则；若本轮仍只能交付一部分，须重新走上述部分交付流程并再次取得人工同意。若下一轮运行期间有人关闭了来源 Issue，任务按既有规则取消，此前已交付各轮的 `delivery_history` 历史保持完好。依赖与标签随之联动：任务离开 `merged` 期间（且来源 Issue 仍打开），本 Issue 不再计为已交付依赖（已放行出 `waiting_deps` 的下游任务不撤回）；标签投影复用既有状态映射，以当前阶段的常规标签（入队为 `clickvibe:queued`，执行/审查/合并为 `clickvibe:in-progress` 等）替换 `clickvibe:partial`，最终以普通合并终结时投影常规合并标签。
- Reviewer 收到冻结的 PR 标题、正文、基线（`reviewed_base_sha`）和 CI 证据。每轮从精确 HEAD 创建可写的 detached worktree，在其中执行 `worktree_setup_cmd` 和验证命令，审查后删除构建产物及临时工作树。Daemon 核对开发 worktree 的 HEAD 和远端候选快照。
- **验证指引与机器门禁**。Issue `Verification` 区块中的普通自由文本是给独立 Reviewer 的指引，Reviewer 实际执行的检查与结果写进审查判定的 `verification` 字段，自由文本不产生机器证据门禁。只有显式 `- CI:` 与 `- Manual:` 声明随审查摘要和候选 HEAD 冻结并进入机器核验，`- Manual:` 按契约的 `manual_evidence` 结构提交（详见 [Issue 契约](../issue-contract.md#验收证据)）。人同意部分交付时，被推迟的声明本轮不作必需（见上文部分交付），其余声明照常核验，决定撤回后恢复全部必需。
- **Review 后置基线门禁（APPROVE Gate）**：Reviewer 输出 `APPROVE` 时，Daemon 再次 `git fetch origin <base_branch>` 核对当前远端 `origin/<base_branch>` HEAD 是否仍等于冻结的 `reviewed_base_sha`：
  - 若一致：锁定 `(reviewed_sha, reviewed_base_sha)` 并进入审批（`ready_to_merge`）或合并（`merging`）；
  - 若已推进（严格模式）：不进入审批或合并，直接打回 `running` 并向 Lead Mailbox 投递 `base_branch_stale` 事件，要求 Lead 同步最新基线后重走独立 Review。
- `CHANGES_REQUIRED` 消耗一轮审查额度，返工交给原 Lead，达到上限则等待人工。`WAIT` 说明需要人工处理的外部阻断或契约问题，直接暂停，回复后从 `reviewing` 重试且不消耗审查轮次。
- **审查验收暂停的人工恢复**。显式验收声明的证据核验不完整时，任务暂停在 `needs_input`（恢复状态 `reviewing`）。人工在 Web Console 任务详情查看审查验收项，并以自然语言回复，回复先回到 Lead，由 Lead 核对证据并安排后续验证。单独鉴权的管理接管表单只供 Web Console 管理员在确有审查接手时使用，普通答复不要求该表单。
- `CHANGES_REQUIRED` 同时带有 `DESIGN_TRIPPED` 时，返工进入 [Design Reset](./actor-orchestration.md#7-配置与执行护栏)。Daemon 在保存审查结果时递增 `consecutive_design_trips`，其他结论清零。基线漂移保留计数。达到连续熔断上限时转为 `needs_input`，提示连续轮次和脱敏审查要点。人工回复后恢复 `running` 并清零连续计数，保留审查报告和总审查轮次。常规入口取得完整 Issue 后，Design Reset 返工开启的新一轮 Lead 无条件使用全新会话（不携带旧 `lead_session_id`，完整上下文由提示词重新注入），详见 §6.5 Lead 会话轮换。
- **审查阶段 CI 修复**：审查门禁确认当前 PR、HEAD 和冻结基线匹配但检查失败时，Daemon 使用已有快照中的失败检查名称和结论（脱敏并限制长度）。CI 失败转回开发时清除 `reviewed_sha`、`approved_sha` 和冻结的 `reviewed_base_sha`，保留历史审查报告供 Lead、Reviewer 和 Design Reset 使用。原 HEAD 再次提交时仍须经过 Done Gate 和独立审查。无待确认的远端操作且仍有额度时，Daemon 在同一事务中递增 `ci_repair_rounds`、切回 `running` 并投递 `ci_checks_failed` 给原 Lead。Lead 按需在任务环境运行 `cv-worker ci-diagnose --head <候选完整 SHA>`。命令通过已认证的任务 IPC 调用 Daemon，校验当前任务和故障事件，再使用仓库配置的 GitHub 身份（包括 `gh_config_dir`）读取匹配 PR 的检查和候选提交的失败步骤日志。响应限时、限量并脱敏。若 GitHub 无法提供可选日志，Lead 结合已有检查摘要和本地复现继续诊断，再修复代码或测试并本地验证。遇到外部服务、账单、权限、密钥或基础设施阻断时，Lead 立即请求人工处理，说明原因和处理动作。推送及其他远端写入仍由 Daemon 执行。
- **托管 CI 等待（#515）**：审查与合并阶段的托管 CI pending 等待按 §5.1 的 `ci_wait` 记录跨重启与槽位释放推进；记录中的失败/未完成检查仅作诊断，门禁确认失败后沿用本节 CI 修复交接一次。恢复的尝试重读全部绑定（任务、PR、HEAD、目标基线、Issue 契约与 PR 摘要），冻结的已验证批准恰好应用一次；普通 PR 的合并阶段恢复时重跑完整合并守卫。Git 队列在发布前发现 CI 未通过时，按 §6.4 退回原任务的审查阶段处理。
- **CI 修复配置与暂停**：`defaults.max_ci_repair_rounds` 默认 `3`，仓库可在 `repos` 中覆盖，`0` 禁用自动修复。额度耗尽或禁用时，任务在开发恢复点暂停，提示失败检查，支持回复，Daemon 控制面也可取消任务。普通 PR 在匹配候选的 CI 转绿时清零。Git 合并队列与本地集成返修共用该额度，托管 CI 转绿时保留计数。CI 修复不消耗审查轮次，合并阶段仍执行原有合并守卫。
- Daemon 在提交 detached Reviewer 的 CI 交接时，将原执行的冻结记录与同一事务中的暂停提醒或 Lead 邮箱消息关联。重启后验证原执行、会话和工作树，完成尚未结束的 Reviewer 运行并清理其 Shim 与临时工作树。回复、后续指导与取消保留在任务上；清理过程不重放审查或 CI，也不重新计算审查轮次。
- **基线返工独立计数与防活锁**：因外部 `base_branch` 推进触发的基线同步返工**不消耗 `max_review_rounds`**，改由 `base_drift_rounds` 单独记录连续漂移次数（每次成功进入最新基线合并或人工介入后清零）；达到连续上限（默认 `3` 次）仍持续漂移时转入 `needs_input` 等待人工协调，防止高并发下无限重审活锁。

### 6.4 Steering、返工闭环与合并守卫
- **Steering**：`POST /api/v1/tasks/{id}/steer` 落入 Lead Mailbox。空闲时启动轮次，运行中尝试实时投递；后端无法实时接收时保留到下一轮。
- **`ready_to_merge` 人工返工**：等待合并审批时，若人类不是批准合并（`/approve`），而是直接提交修改意见（经 `github_comment` 回复或 `POST /tasks/{id}/reply`），系统自动将该意见追加为 Steering、关闭当前合并 Attention、并把任务打回 `running`（`resume` Lead 在原 PR 分支指挥 `cv-worker` 修复并重走独立 Review）。
- **合并守卫（严格模式）**：获取 `(repo, base_branch)` 串行锁 → `git fetch origin <base_branch>` 核对远端 `origin/<base_branch>` HEAD == `tasks.reviewed_base_sha` 且 PR 当前 HEAD SHA == `tasks.reviewed_sha` → 核对所需 CI 全绿且无冲突 → 执行合并；若在等待窗口（如 `ready_to_merge` 人工审批期间）`origin/<base_branch>` 已推进，则释放合并锁、将任务打回 `running` 并投递 `base_branch_stale` 要求 Lead 同步后重审；合并命令超时或中断按结果不明处理：先读取远端核对（按 §5.1 的等待与自动对账语义）。可等待类或需要人工处理类的远端读取失败（含读回确认失败）任务保持等待；读取成功但证据因非网络原因缺失或冲突时进入 `reconcile`。确认已合入则继续交付；确认未合入的既有合并只做核对，需要显式人工恢复（`/retry-merge`）。
- **受保护路径**。当 `merge_policy` 为 `auto-if-green` 且 `protected_paths` 非空，合并守卫在持锁核对 reviewed HEAD、基线和 CI 后、写入合并意图前，通过仓库级 GitHub PR files GET 读取最多一页。重命名前后的路径均参与匹配。GitHub 该接口最多可提供 3,000 个文件，Daemon 在第一页达到 100 个文件时即要求人工确认，以免组合不同 PR 版本的分页结果。读到有效列表后再验证 PR 身份与基线。命中或无法取得完整可靠的文件证据时，任务进入 `ready_to_merge`，GitHub 和飞书展示命中的路径或经过脱敏的简短原因。人工批准仅适用于已审 HEAD，仍须通过原合并守卫。已明确授权的同一合并重放沿用记录中的意图。有效列表无命中时自动合并，空列表配置和手动仓库沿用原流程。

  命中的完整列表随审批记录保存，按路径排序并先脱敏。GitHub 评论优先展示匹配证据，超出评论预算时标明省略数量。操作者可以用评论中给出的任务 ID 和审批 revision，在该任务所属 Daemon 的 Control API 查询 `GET /api/v1/tasks/{id}/approval-paths/{revision}`。该请求使用已有的 Control API 凭据，返回该次审批保存的 JSON 列表，也可读取已结束的审批。只有 GitHub 权限的审批人可以请有 Daemon 访问权限的操作者提供该 revision 的结果。飞书绑定话题提供独立的分页查询，GitHub 评论关闭时也可使用。

  旧审批只保存了可能被截断的提示行。通知会标注其证据可能不完整，历史列表无法从该行还原。读取失败仍显示经过脱敏的简短原因。文件名中的可见空格按原样展示，控制字符和可能触发消息标记的字符使用转义。

#### Git 合并队列

仓库配置 `git_merge_queue` 后，Daemon 将审查通过的提交送进 ClickVibe 自己的合并队列。已有 `merge_policy`（以及 `protected_paths`、受保护分支等人工门禁规则）仍控制任务在**入队/发布前**是否需要经 `ready_to_merge` 人工批准。仓库需要能读取任务分支并更新目标分支的 Git 凭据。GitHub Issue 和 PR 仍可作为任务入口和反馈界面。

- 托管任务须同时满足当前 PR 的 GitHub CI 门禁和队列集成检查。独立审查可与 CI 并行，记录批准或接受人工接管通过前须核对当前 HEAD 的 GitHub 检查。目标分支推进仍由队列在最新基线上集成。
- 本地集成通过后，队列在登记推送意图前逐项复查 PR 身份、分支、HEAD、开放状态和 CI。检查未通过的任务保留已记录的审查结果，退出本批并回到 `reviewing`，由原任务重新读取 GitHub，继续等待、按配置有界重跑或返修。其余任务可重新组批。远端已包含候选时直接结算，只有确认未落地的重试才重新执行门禁。GitHub 状态读取和 Git 条件推送无法原子完成，最后一次读取之后发生的状态变化仍可能晚于放行决定。
- `remote` 指定 Git 远端，`check_command` 在临时集成 worktree 中执行。命令需要覆盖该仓库的集成检查，可生成构建产物。队列只发布通过检查的固定候选提交。
- 构造候选的临时仓库借用该仓库裸缓存的对象：缓存已有的引用作为与远端协商的起点，队列为各目标分支维护的引用优先，远端只发送缓存缺少的部分，大仓库不必每次整包下载。准备候选不向缓存写入引用或对象，队列在缓存中的引用按目标分支稳定维护，不会在候选使用期间被删除。
- 借用有独立的 30 秒预算，等待仓库锁的时间不从拉取预算里扣。任何无法确认缓存可用的情况——未配置、解析超时或失败、对应另一个远端、对象格式不一致、尚无提交、任一步失败——都照旧完整下载，并记一行有界原因。缓存对象损坏不在回退范围内：候选会在检出时失败，处理方式是清理该缓存。
- `batch_size` 默认 4，`parallel_checks` 默认 2。队列按 `(repo, base_branch, remote)` 分轨（Lane）保存通过独立审查的 Git 提交：**不同 `base_branch` 各自独立排队、独立合批、独立推进，互不阻塞且绝不跨分支合批**；同一轨道内按顺序构造候选，并提前检查叠加在队首批次之后的候选。节点级 `git_merge_queue_max_checks` 默认 4，统一限制所有轨道的并行集成检查总数。已进入队列的 Git 合并任务释放开发槽，继续由队列处理。
- 上述检查参数与节点检查预算支持 `SIGHUP` 热更新（见 §3.1），同进程内即时生效：调高仓库 `parallel_checks` 或节点检查预算后，等待中的集成检查立即竞争新增名额；调低后已开始的检查自然结束，活跃数降到相应上限以下才启动新检查。`batch_size` 从下一次组批生效，已组批的候选继续原批次完成检查与发布。
- 检查命令热更换后，已通过旧命令但尚未推送的候选必须在实际要发布的候选完整 SHA 上通过当前命令，才允许条件推进远端；旧命令执行中的检查可以自然结束，但旧结果不能授权尚未开始的推送。重验保留轨道 FIFO 顺序和已冻结的独立审查证据；当前命令失败时沿用既有拆批返工与诊断链路，展示脱敏限长的失败原因。
- Git 队列与普通 PR 合并两个入口都在开始远端写入前，用当前生效的保护规则重新判定尚未写入的候选：已审查、已入队或已通过集成检查的提交，在收紧 `protected_paths` 或受保护分支后须按新规则重判；命中或无法核实变更文件时复用现有 `ready_to_merge` 人工批准提示、审批 revision 与已保存路径的查询接口，缺少对当前候选的有效人工批准不放行；不命中规则的任务继续自动交付。
- 队列记录目标分支的预期旧 SHA 和候选 SHA，再条件推进远端。目标分支已移动时自动重建。推送结果不明确时，先读取远端按原记录意图核对：确认候选已经合入后继续交付；确认旧 SHA 仍有效（原推送未落地）时，在同一个候选 SHA 上按当前检查命令重建并复验，再做条件更新——任何重放都由当前命令与当前保护规则授权，不改推其他目标，也不盲目重试。若队列已绑定某任务的 `(repo, base_branch, remote)` 轨道且目标被修改，须先恢复原目标或完成核对后再放行。
- 队列条目按持久化身份与任务关联。集成检查、候选拉取、远端分支读取或发布后确认遇到可等待类或需要人工处理类的外部失败时——包括读回确认的远端读取失败——条目保留、任务按 §5.1 的 `external_wait` 等待，到点后同一条目继续处理；一次发布在远端只产生一次有效推送，已落地的候选不重复发布。读取成功但证据因非网络原因缺失或冲突时，沿用现有 `reconcile` 暂停并保留记录。
- 发布对账用 `ls-remote` 读取目标分支 SHA：单次尝试 2 分钟，预算覆盖完整的三次尝试。仓库的裸缓存已有该提交时，直接用本地历史验证候选。缺少对象时，增量拉取目标分支到队列专用引用。拉取和重试共用独立的预算，默认 60 分钟，可用该仓库的 `git_merge_queue.fetch_timeout` 覆盖，例如 `"90m"`。对账被取消时保留已记录的发布意图，供后续继续核对。
- 冲突与检查失败会拆批定位。受影响的变更返回修复，其他候选继续。合批验证覆盖更新后的分支 tip；有逐个中间提交都必须通过集成检查的仓库可设 `batch_size: 1`。

独立工单系统可通过本地命令提交已完成独立审查的 Git 变更。

```sh
clickvibe-daemon git-deliver --config config.json --repo local/example \
  --task issue-123 --ref refs/heads/change-123 --head <reviewed-sha>
```

该命令走相同的 Git 队列并输出实际发布的候选 SHA，使用独立配置与状态目录，或在对应 Daemon 已停止时使用其状态目录。重复使用相同任务与审查 SHA 可以恢复先前的交付记录。独立进程以非托管请求直接使用配置文件中的队列检查参数与目标提交队列，不附加托管合并的人工门禁，也不受运行中 Daemon 热重载的影响；既有调用方式与配置继续有效。

### 6.5 生产护栏与资源回收（Guardrails & GC）
- **独立审查轮次**由 `max_review_rounds`（默认 `3`）限制。达到上限且审查仍未通过时，任务暂停等待人工处理审查发现。
- **连续设计熔断**由 `max_consecutive_design_trips`（默认 `2`）限制。可通过 `defaults`、仓库配置或 Repo 配置 API 的热覆写设置。设为 `0` 时关闭提前暂停，Design Reset 继续生效。配置负值会报错。已有任务迁移后从零开始计连续轮次。
- **Lead 会话轮换**在具备完整 Issue 的新控制轮启动时评估。`DESIGN_TRIPPED` Design Reset 换用新会话。普通返工、基线同步等新控制轮仅在最近一次成功完成的 Lead turn 的持久化会话 ID 与 Lead actor 将恢复的会话一致时读取该 turn 的本地 NDJSON 日志，在最近一次 Codex 模型调用的 `last.inputTokens` 达到阈值时换用新会话。会话 ID 缺失或不匹配，或日志缺失、不可读或缺少有效记录时沿用当前会话。新轮次的事务同时清空任务和 Lead actor 的旧会话 ID，后端返回新 ID 后再同时写入两处。新会话收到包含 Issue 原文、最新审查报告和人工回复的完整提示词。同轮 Worker 事件、Watchdog 和人工回复唤醒继续复用当前会话。热升级接管不读取远程 Issue，仅接管 Worker shim 时也会恢复既有 Lead 会话，并将两种轮换延后到常规 Lead 入口取得完整 Issue 时。恢复提示使用任务保存的 Issue 编号和标题，指引 Lead 从既有会话获取原始需求，同时保留最新审查、人工回复和邮箱消息。详见 [Actor 编排规格 §7](./actor-orchestration.md#7-配置与执行护栏)。
- **轮换配置** `lead_session_reset_tokens` 可在 `defaults` 或仓库配置中设置。既有 `daemon.json` 可直接加载，省略字段时使用默认值 `200000`。显式 `0` 关闭按 token 轮换，Design Reset 仍会换用新会话。负值会使配置加载失败。该字段在启动时加载，复用现有 SQLite 会话字段。
- **Worker Watchdog** 在运行中的 Worker 连续 `10` 分钟没有事件，或达到 `worker_turn_timeout_minutes`（默认 `20`）时，停止该 Worker 当前轮次并向 Lead 报告。
- **直接 Pi Worker** 等待 Daemon 槽位时记录排队时长，允许随时取消。拿到槽位后，从准入时刻开始计算执行预算和无活动时长。运行中的实际活动只刷新无活动计时。取消仍在排队的轮次后，释放槽位也不会派发该轮 prompt。热重启接管已执行的轮次时沿用原执行截止时间，已发出的 prompt 继续由原会话处理。
- **Worktree 依赖初始化与磁盘回收**：
  - 按 Repo 支持可选 `worktree_setup_cmd`（如 `pnpm install --frozen-lockfile`），在 Lead 工作树首次交接前，以及每轮独立 Review 前执行。初始化失败会记录日志并等待输入，回复后重试暂停的阶段。
  - 任务已合并且没有运行中的执行单元时，同一轮回收对应 worktree 和原始 NDJSON。数据库保留交付摘要、审查验证报告及 PR 链接。暂停、等待输入和待恢复任务保留日志；取消任务按既有规则回收 worktree，终态的剩余日志和提示词在 30 天后过期。例外：有长期编号的 Worker 的 NDJSON 与个人目录不随合并或取消过期，供本人按需查阅；原始提示词仍按原规则清理。规划磁盘和备份时应包含这些持续增长的日志和个人文件，不能只备份 SQLite。

### 6.6 已合并 PR 启动预检与无改动收口

> **背景**：GitHub 只在 PR 合入**默认分支**时自动关闭 `Closes #<issue>` 对应的 Issue；PR 合入非默认 `base_branch`（如 `dev` / `v2`）后 Issue 仍为 `open`，已合并任务可能被再次领单，陷入「复用旧分支跑 Lead → `ErrNoChanges` → `reconcile` 提示 `/resume` → 重启后再领单」的空转死循环。本节约束**仅在 `task.PRNumber > 0` 的执行路径生效**，与 discovery 准入、依赖调度完全解耦。

- **启动预检（仅核对已有 PR 引用）**：任务**新鲜启动**进入 Lead 阶段时（首次领单，含从 `needs_input` / `reconcile` 恢复、daemon 重启恢复后的再次领单），若 `task.PRNumber > 0`，Daemon 在启动 Lead 会话前执行**一次只读 `GetPRLifecycle`** 并做严格 PR 身份核对：远端 PR 号 == `task.PRNumber`、PR head 分支 == `task.Branch`、PR base 分支 == `repo.BaseBranch`。该查询只取状态和身份字段，拒绝跨仓库 head，审查及合并仍使用原有 CI 门禁。三项全部匹配且远端 PR 已合并（`merged`）时，**不启动 Lead 会话、不创建新 PR**，直接按既有 `merged` 收敛路径收口（存在 Lead Actor 时关闭并清理其 Mailbox，沿用既有 CAS 乐观锁落库），并**清空过期的 `reconcile_reason` / `reconcile_action` / `pending_effect`**；任务随既有规则释放槽位并回收 worktree。此时 Issue 仍为 `open` 属预期：发现层按 `issue_key` 幂等去重，不会为终态任务重新建单。人同意的部分交付同属此类：收敛为 `merged` 时同样不读 Issue，任务上记录的部分交付决定原样保留。`task.PRNumber == 0` 的任务不新增任何远端 PR 查询（生命周期与读路径隔离，不向 discovery 准入热路径扩散）。热分离（hot detach）后新 daemon **接管仍在运行的 Lead 控制器属于同一阶段的延续，不重复预检**：checkpoint 中的最小 `startup_closed_pr` 标记延续已知的关闭 PR 启动快照，交付尝试时仍按该快照复核（老 checkpoint 无此字段时按无标记处理）。
- **失败不得误判（Failure Paths）**：
  - **PR 已关闭但未合并**（`closed` 且 `merged == false`）：不得标记为 `merged`，按明确失败/人工核对路径暂停在 `needs_input`，提示仅含当前状态合法的选择——重新打开同一 PR 后再要求交付，或单独回复「无需继续改动，结单」或「暂不修复」显式结单；**不提示通用取消**（`needs_input` 态不接受 `/cancel`，Feishu 通路会拒绝该指令）；
  - **`GetPRLifecycle` 查询失败**（网络 / 权限 / 5xx）：不得误标 `merged` 或 `cancelled`；保留单行、长度受限、已脱敏的底层错误原因，沿用既有失败处理进入 `reconcile_required` 暂停（状态随之进入 `reconcile` 等人工放行）；只读查询可按既有只读短退避重试（尊重 `ctx.Done()`），**不新增任何远端写操作，也不盲目重试**。
- **`ErrNoChanges` 分流收口**：Lead 提交 `done` 后，交付阶段提交发现主 worktree 相对 base 无改动（`ErrNoChanges`）时，**不再落入通用 `reconcile` 盲重试**（该路径从未推分支或写 PR，不属于「外部副作用不明」的 reconcile 场景）：Daemon 以同一只读 `GetPRLifecycle` 重查该任务已知 PR——已知 PR 已合入目标基线 → 按 `merged` 收敛（同上清理过期元数据）；查询成功且**无**已合并 PR → 暂停在 `needs_input`，向人工提出**具体修改请求或显式结单确认**，答复后恢复 Lead；提示中只出现当前状态合法的动作，**无待确认操作时不提示 `/resolve-unmerged`**；查询失败 → 无改动诊断与脱敏根因**两个诊断都保留**，在正常执行和热接管的交付路径上都直接落在 `needs_input`（提示仍只含具体改动或显式结单两种合法选择，不含 `/resume` / `/resolve-unmerged`）。
- **`no_changes` 显式结单协议**：人工经任一 HITL 通路在 `needs_input` 单独回复「无需继续改动，结单」或「暂不修复」后，收到该答复的 Lead 回合可运行 `cv-worker decide no_changes` 显式结单。控制器侧仅在同时满足以下条件时接受：最新 attention 已解决且原文与任务答复逐字相同，解决时间早于本轮开始、晚于上一轮开始（若有上一轮，则本轮须由人工输入触发），以及**无活跃（`running`）Worker**、Lead Mailbox **无未消费消息**；任一不满足即按违反终态协议处理（拒绝收单并投递 `system_nudge`），不静默放行。接受后 Daemon 先以**只读护栏**复核：主 worktree 无新增改动且 HEAD 未前移；该护栏失败**不是投递给 Lead 的 `system_nudge`**，而是保持任务状态不变并以脱敏原因沿用既有失败处理（`reconcile` 暂停）。护栏通过后**不做任何 PR 交付**（不推分支、不创建/更新 PR）：收单时若 `task.PRNumber > 0`，先用只读 `GetPRLifecycle` 核对既有 PR——已合入目标基线 → `merged`（关闭并清理 Lead Actor 与 Mailbox）；未合入或无 PR → `cancelled`（同一事务内关闭并清理 Lead Actor 与 Mailbox、清空 pending/reconcile 元数据，并记录人工授权与结单摘要作为终态依据）。终态事务在 PR 复查后重新核对任务版本、Lead 回合、授权、Worker 和 Mailbox，并在写入终态前再次检查主 worktree 干净且 HEAD 等于回合开始时的值。取消后的即时清理与周期清理共用 Git 的非强制 worktree 删除，保留最终检查后仍写入的 Lead 工作区改动。Worker 与审查 worktree 仍可强制清理。清理失败记录限长脱敏原因，任务保持 `cancelled`。未知 `status` 或缺少必填字段仍按严格 JSON 协议拒绝。
- **兼容性**：既有 `done` / `needs_input` 结论语义、HTTP Control API、SQLite Schema、配置文件均不变；不修改 GitHub Issue 关闭策略（本节的收敛路径不写 Issue；由 Daemon 执行的合并会显式关闭来源 Issue，人同意的部分交付除外，见 §6.3），也不修改 discovery 的无 PR 新任务准入逻辑；继续交付的新一轮会清空 `pr_number` 与 `branch`，因此启动预检按 `task.PRNumber == 0` 跳过，不会因历史已合并 PR 误收敛。

---

## 7. 双层可观测性设计（日志 + Run Tree + SSE）

同一份可观测性数据，同时服务于 **未来可视化看板（组件 4）**、**SSH 离线排障** 与 **Lead Agent 动态纠偏**：

### 7.1 双层存储
1. **SQLite 结构化树索引**：`actor_turns` 投影到 Run Tree，与独立阶段的记录一起通过 `parent_run_id` 表示 Lead、Worker 与 Reviewer 的关系。
2. **本地日志文件（完整过程归档）**：
   - 过程流归档到 `<state_dir>/logs/<owner>__<repo>/issue-<num>/run-<run_id>-<role>.ndjson`。事件字段为 `ts`、`type`、`detail`、`tokens_in` 和 `tokens_out`，类型包括 `turn`、`file_read`、`file_edit`、`bash`、`message`、`stderr` 和 `result`。`detail` 保留后端原生帧：Codex 的 `thread/tokenUsage/updated` 事件同时携带累计 `total` 与最近一次模型调用的 `last` token 用量，是 §6.5 Lead 会话轮换护栏判定上下文规模（`last.inputTokens`）的数据来源，也可用于离线排障。
   - Lead 给 Worker 的任务原文归档到 `<state_dir>/logs/<owner>__<repo>/issue-<num>/run-<run_id>-prompt.md`。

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
- **内置通路 ① `control_api`（始终启用）**：写 `attentions` 表并推送 `attention.changed` SSE，供 `apps/dsh-plugin` 或 `feishu-bridge` 消费并回传 `/reply` 或 `/actions/{action}`。
- **内置通路 ② `github_comment`** 由 Repo 级 `github_comment_feedback` 开关启用，默认关闭。启用后，Daemon 在原 Issue 发布带隐藏标记 `<!-- clickvibe:attention id=<id> rev=<rev> kind=<kind> -->` 的评论，轮询 `authorized_responders` 的回复并忽略机器人自身评论。关闭开关后，已发出的问题仍可通过原评论回复。
  - `authorized_responders` 随 `SIGHUP` 快照生效后，新处理的 GitHub 回复和控制评论在全部远端读取完成之后、受理事务之前按当前仓库快照重新校验授权名单，重载无法插在授权判定与受理落库之间；被移除作者的评论保持未消费（不写回执），后续轮询中来自当前授权回复人的合格评论仍可受理。已受理并持久化的操作保留现有记录，重载本身不重复执行已完成的操作。
  - 等待知会评论（§5.1）是本通路唯一的非待办发布：嵌入 `<!-- clickvibe:wait-notice ` 保留标记的评论（含引用转发）永远不是回复正文，不进入反馈回执；发布走同一观察循环，投递失败只记录带阶段与脱敏原因的诊断，不影响 Daemon 的自动恢复。
  - 自然语言任务回复先进入 Lead 邮箱。Lead 根据当前阶段、已确认的决定和执行证据判断是答疑、派发修改、核实外部事实还是请求独立复审。收到回复本身只证明送达。
  - `ready_to_merge` 的 `/approve`、`/merge` 和其他显式动作继续走现有授权和状态校验。自然语言回复交给 Lead 处理。
  - `reconcile_required` 持久化暂停阶段与故障原因。原因同时记录失败类别（`class`）：`waitable`（等待即可恢复：连接失败、超时、HTTP 5xx/429）、`needs_human`（凭据、权限、代理认证、证书）或 `deterministic`（其余失败，含无法识别的输出）。类别由 Git 与 GitHub CLI 的脱敏证据统一判定并随错误链透传，错误链不带外部失败证据时省略。类别决定处理方式：`waitable` 与 `needs_human` 不产生待办，任务按 §5.1 的 `external_wait` 等待并在到点自动恢复，`needs_human` 另产出按原因分组、列出成员的修复通知；`deterministic` 沿用现有 `reconcile` 暂停与恢复指令集合，缺少类别字段的旧记录也按确定性失败处理。GitHub 和 Feishu 用 `internal/reconcile` 从 `kind:identity` 记录选择指令并精确匹配回复，Daemon 用同一策略校验操作。已有运行须先完成对账。没有待确认操作时，`/resume` 继续暂停的阶段。记录损坏或类型未知时，只提示检查记录和 `/cancel`。
  - 对 `push`、`create_pr`、`update_pr_body` 和 `update_github_metadata`，`/resume` 先回查远端。操作已生效时直接推进，确认未生效且通过安全检查时补做。证据缺失或冲突时保留记录并暂停。可等待类失败触发的自动恢复复用同一「先读后补」语义（§5.1）：远端写入每次尝试只执行一次，确认未生效且通过既有门禁才补做；`merge` 的自动恢复只核对，PR 仍开放的既有合并需要显式人工恢复；`/resume --confirm`、`/retry-merge`、`/resolve-unmerged` 仍只能由人发出。对于 `merge`，`/resume` 只核对已记录的合并结果。确认匹配的 PR 仍开放时可用 `/retry-merge` 重试合并，历史指令 `/resolve-unmerged` 仍可用于这一操作。已知合并的核验和关闭源 Issue 阶段继续使用 `/resume`。
  - 恢复写入前先核对任务、配置基线和候选 HEAD（基线过期时原子作废意图并退回 Lead 重新同步，保留已发现的 PR 身份）。关闭未合并的 PR 保留记录，重开同一 PR 后可再次核对。合并写入仍受审批、审查 HEAD、CI 和冻结基线约束。推送确认后可继续正常交付，后续写入各自记录，授权只适用于当前操作。PR 正文按 CRLF 归一化并去首尾空白后比较；正文写入仅在网络或 HTTP 499/5xx 类不确定失败时，先经同号开放 PR 窄读确认目标正文仍缺失后按有界、感知 `ctx` 的退避重试，永久失败立即返回并保留脱敏限长原因。
  - PR 创建回执未落库时，按分支查找唯一 PR，再窄读身份、状态和正文。只有 PR 身份、任务分支、配置基线及候选 HEAD 一致才可结算。若已合并，Daemon 在同一事务中保存 PR 号与 URL、关闭 Lead 并清理其邮箱，任务进入 `merged`，清除待确认操作、对账及漂移状态。事务校验任务版本和操作记录，完成后清理过期 Lead checkpoint。这个路径没有远端写入。打开的 PR 正文一致时进入审查。正文有偏差时登记 `update_pr_body` 并暂停，等待针对正文再次回复 `/resume`。
- **多通路原子收敛**：任一通路收到首个有效回复，在单个 SQLite 事务内原子关闭 `attentions`（`WHERE id = ? AND status = 'open'`），推进任务并广播 `attention.changed`。
- **任务终结时关闭待办**：任务被保存为 `merged` 或 `cancelled` 的那次写入，在同一事务内关闭它仍开着的 `attentions` 并广播 `attention.changed`。关闭不记录通路和答复，不携带人工授权。已结束的任务上也不再打开或重新打开 `attentions`：同一事务里既终结任务又开待办的调用整体失败。无论经哪条路径终结（合并交割、合并队列落地、启动预检发现 PR 已合入或 Issue 已关闭、`no_changes` 结单），已结束的任务都不再有待办；否则 `github_comment` 轮询会持续读取它的评论，人对该评论的回复也会每轮被重新拒绝。人工用普通文字答复后，待办按设计保持打开直到 Lead 的下一次实质推进；Lead 若在此期间发现 PR 已合入，任务随这次保存终结。v33 升级一次性关闭此前遗留的此类记录，写法与运行时的关闭相同。
- `needs_input` 答复和 `ready_to_merge` 返工意见在同一事务的 `task.updated` 中附带可选的 `human_reply`。摘要先遮蔽凭据（包括显式私钥赋值和 PEM 私钥块），再折叠为单行，最长 120 个 Unicode 码点（含省略号）。Attention 和执行上下文保留原始答复。来源为 `web_console`、`github_comment` 或 `feishu`。受鉴权的 Control API 请求可用 `reply_source: feishu` 指定飞书展示来源，Attention 仍记录 `control_api`。普通任务查询和动作响应使用原任务形状。Bridge 遇到历史事件或缺少来源、摘要时显示通用的已收到答复提示。
- 从 `needs_input` 恢复的 Lead 回合先用一两句白话概括对答复的理解及工作边界。Codex、Pi、Claude 和 ACP 共用 `cv-worker reply-recap --turn ID --message-file PATH`，通过任务鉴权 IPC 将脱敏、单行、最多 160 个 Unicode 码点的复述发布到现有 `run.progress` 和飞书进度卡。Lead 提交后直接继续执行，失败时也继续，最终沿用严格 JSON 终态。Lead 识别邮箱答复，并在初始回合用本地 Attention 和回合历史识别没有邮箱消息的新答复。
- 复述提交前，普通活动写入私有日志，并照常记录 shim 回放检查点。复述成为该回合首条公开进度。控制器完成复述发布尝试后即可公开后续普通活动，发布失败时同样继续工作。如果没有请求到达控制器，则普通活动保持私有，回合可以直接结束。

#### Lead 决策与公开答复

自然语言回复按任务进入 Lead 邮箱。提交决策时，同一事务记录本轮消费边界、决策、已脱敏的用户答复及接受时间，并发布 `task.lead_reply`。后续动作通过具有相同 task、turn 和 decision ID 的 `task.lead_action` 报告进度。普通答疑保留既有 Attention 和审批版本。显式审批、取消、恢复继续走原授权校验。

任务详情从持久化的公开答复投影读取该任务最近 250 条，按时间顺序返回。终态任务也可以读回。SSE 保持原有窗口和消息形状。迁移只回填仍存在且与决策匹配的旧公开事件，已淘汰且未持久化的答复无法恢复。

#### Lead 协调已授权的 GitHub 更新

Lead 负责理解任务意图并决定 GitHub 上需要同步的已确认内容。Worker 实现实质性代码和测试改动，Lead 核对并集成。Daemon 将写入限定在任务绑定的 Issue、PR 和已授权字段，执行写前核对、意图记录、写入与回读。结果不明时先对账；部分成功时保留已确认结果，只恢复尚未结算的操作。Reviewer 使用当前验收契约与实际候选的快照独立审查。要求修改验收语义的回复先由 Lead 处理并落实，已失效的审查结果不得用于合并。

#### GitHub 审计里程碑

Daemon 在接受独立 Reviewer 结论的 SQLite 事务内保存审查事件，异步发布器按 reviewer run 持久认领后尝试投递。同一 run 只认领一次，重启后继续处理待认领事件，已认领事件和历史 Issue 评论保持原样。发布器只解析当前版本（v2）的证据，以其中的原始 PR 编号、完整 reviewed HEAD 和逻辑轮次发布 Review。早期 v2 事件可缺省位置和验证字段，发现仍可发布到 Review 正文。v0、v1 和未知版本的证据均不解析。此类事件及缺少有效 PR 或 SHA 的 v2 事件仅在源 Issue 发布状态元数据。

Daemon 使用仓库配置的 GitHub 身份在事件指向的 PR 上创建原生 Review。`APPROVE`、`REQUEST_CHANGES` 映射到相应的 Review 动作，`WAIT` 用 `COMMENT`。PR HEAD 已前移时，用 `COMMENT` 记录原结论及实际审过的提交。GitHub 明确拒绝自审动作时可以降级为 `COMMENT`。超时或回执异常时按提交和事件标记查询已有 Review，避免重复写入。里程碑评论与独立评审发布遇到可等待类外部失败时按同一外部等待机制处理（§5.1）：认领标记与已认领事件按持久化身份保留并复用，停泊到点后重试；再次投递前先按提交和事件标记读回远端，确认尚无对应评论或评审才重新发起单次 POST，每个标记在远端最多产生一条评论或评审。投递尝试进行中属于主动认领，不存在下次尝试时间；下次尝试时间只在停泊等待时存在。确定性拒绝（4xx）不重试，保留现有日志。脱敏并限量的摘要、发现和已有验证结果进入 Review。仅当文件路径通过隐私检查且位置能匹配已审 diff 的右侧行，才创建行内评论，其余发现留在 Review 正文。

源 Issue 只发布简短状态、轮次和 PR 链接，确认 Review 后附上基于返回 ID 构造的 Review 链接。伴随评论的状态区分三种结论：确认已发布（附 Review 链接）、远端明确拒绝、以及未知的回执（"Review publication could not be confirmed."）。原生 Review 提交返回携带已证实 HTTP 状态与完整结构化 API 诊断字段的类型化拒绝（`PRReviewRejectionError`，`Rejection()`）时，阶段按确定性拒绝终结：伴随评论在新鲜投递中直接报告固定措辞的拒绝状态 `GitHub refused the review submission (HTTP <status>): <脱敏结构化原因>`（无结构化原因时明说 `reason unavailable`），且拒绝阶段不做任何 Review 读回、也不重试该 POST。结构化原因先完整经过审计脱敏策略判定，再折行限量并转义；原始响应体、CLI stderr、私有输入与泛化的持久化原因绝不进入公开评论。类型化拒绝只要带有已证实状态即终结该阶段：显式 422 或权限 403 即使其 CLI 失败类为 needs_human 也按确定性拒绝终结，绝不停泊等待自动重发（可等待类仍按等待类停泊）。拒绝诊断以专用固定阶段名 `publish PR review refusal` 和完整精确信封（固定前缀、已证实 4xx 状态、非空脱敏原因）持久化在拒绝的尝试行中：重启后的伴随评论只有在阶段、状态、阶段名和信封全部匹配时才投影已持久化的拒绝证据（因此旧式拒绝、读回失败、确定性冲突或仅有松散文本前缀的持久化原因都不会被凭阶段或 HTTP 令牌抬升为明确的 POST 拒绝，它们的结论仍由对账时的 Review 读回裁决）；无法证明时保持未知回执文案；伴随评论在对账准备时若本地尝试查询失败，则保持挂起/延迟而不发布误导性的回退状态。不确定的回执（`PRReviewUncertainError`）始终优先于链上携带的任何确定性 CLI 证据：按未知处理并停泊等待标记读回，绝不判为拒绝；随后失败或冲突的精确标记读回只能按读回阶段/安全原因记账（或在确定性冲突时终结读回阶段），不得重放 Review POST、不得升级为明确 POST 拒绝、也不得由伴随评论宣称成功，诊断保持阶段/状态/有界脱敏且不含原始 CLI/API 响应体。发布异常记录阶段及脱敏原因，Review 和 Issue 写入各有超时预算。发布结果独立于内部审查状态、CI 检查和 ClickVibe 人工合并授权。合并待验收和异常对账继续在源 Issue 留痕，人工回复继续使用已配置的反馈通路。

### 8.2 Control HTTP API & SSE 契约
默认监听 `127.0.0.1:7857`。控制端点（含 SSE）接受机器 `Authorization: Bearer <CLICKVIBE_DAEMON_TOKEN>` 或 Web 会话 Cookie。显式 Bearer 优先，凭据无效时继续返回 `401 unauthorized` 和 `WWW-Authenticate: Bearer`。有效的机器凭据直接通过鉴权。控制写端点支持 `Idempotency-Key`。契约见 [OpenAPI](../contracts/daemon-api.openapi.yaml)。

Cookie 鉴权的 `POST`、`PUT`、`PATCH`、`DELETE` 需要 `Sec-Fetch-Site: same-origin` 或合法且匹配的 `Origin`。协议取自 TLS 或 `X-Forwarded-Proto: https`，主机取自请求的 Host，比较时忽略大小写并统一默认端口。任一头明确跨源或格式无效即返回 `403 csrf_rejected`。初始化和登录仅接收 `application/json`，两个来源头都缺失时允许非浏览器客户端调用。

`clickvibe_session` 设置 `HttpOnly`、`SameSite=Lax` 和 `Path=/`。TLS 或大小写不敏感的 `X-Forwarded-Proto: https` 启用 `Secure`。随机会话凭据为 32 字节，数据库持久保存其 SHA-256 摘要。会话有效期为 30 天，距上次刷新超过 24 小时后，在通过适用的 CSRF 检查后续期。认证端点设有 `Cache-Control: no-store`，错误使用脱敏 JSON。无效、过期、注销或已禁用账号的会话无法访问受保护端点。

| 分组 | 端点 | 说明 |
|---|---|---|
| **Web 认证** | `GET /api/v1/auth/status` | 无需凭据，返回 `initialized`、`authenticated`，有效 Cookie 会话附带公开的 `user`（`id`、`username`、`role`）。 |
| | `POST /api/v1/auth/setup` | 以 `{username,password}` 初始化首个管理员及会话，无需令牌。返回 `201` 和公开用户对象，重复初始化返回 `409 already_initialized`。 |
| | `POST /api/v1/auth/login` | 接收同样的 JSON，返回 `200` 和公开用户对象。不存在、已禁用或密码错误统一返回 `401 invalid_credentials`。TCP 按连接远端 IP 计数，代理专用 Unix 监听器按所选代理提供的 IP 计数。连续失败 10 次后冷却一分钟，返回 `429 rate_limited` 和 `Retry-After`。登录成功重置该来源的连续失败计数。 |
| | `POST /api/v1/auth/logout` | 需要有效 Cookie 和同源证据。撤销当前会话，清除 Cookie，返回 `204`。 |
| | `POST /api/v1/auth/password` | 需要有效 Cookie 和同源证据。接收 `{current_password,new_password}`，更新密码并原子撤销其他会话，保留当前会话，返回 `204`。 |
| **节点状态** | `GET /api/v1/node/info` | 节点 ID、版本、健康度、槽位 `used/capacity`、Drain 状态、活跃执行数、托管 Repo、可用后端探测 |
| **节点容量** | `PUT /api/v1/node/config` | 设置运行中的 `max_concurrent_tasks` 并持久化。调低容量后，已开始的任务继续执行 |
| **节点排空** | `POST /api/v1/node/drain`、`POST /api/v1/node/undrain` | 开始或结束排空。默认 `stage`，也可用 `{"mode":"task"}` |
| **彻底停机** | `POST /api/v1/node/shutdown?kill_runners=true` | 等待正在进行的远端写入收尾，关闭执行进程和 Daemon |
| | `GET / PUT /api/v1/repos/{owner}/{repo}/config` | Repo 级配置热读写（ETag 乐观锁） |
| **发现** | `POST /api/v1/discovery/scan` | 立即触发一轮发现扫描（仍走正常 FIFO） |
| **维护手册** | `GET /api/v1/maintenance/playbooks` | 返回 `200` 和内置手册数组 `playbooks`。 |
| | `POST /api/v1/maintenance/playbooks/preview` | 本地校验托管仓库并渲染草稿，返回 `200`、`title` 和 `body`。 |
| | `POST /api/v1/maintenance/issues` | 创建 Issue 并请求常规发现扫描，返回 `201`、`issue_number`、`issue_url`、`title` 和可选的 `scan_warning`。 |
| **任务与可观测性** | `GET /api/v1/tasks` | 任务列表（支持 `repo`、`state`、`needs_attention` 过滤） |
| | `GET /api/v1/tasks/{id}` | 任务详情（含完整 **Run Tree**、PR/Review 报告、依赖与当前 Attention） |
| | `GET /api/v1/tasks/{id}/runs/{run_id}/logs` | 读取指定 Lead / Worker / Reviewer 的 NDJSON 过程日志与任务书 |
| **人工交互** | `POST /api/v1/tasks/{id}/reply` | 提交 `needs_input` 答复 |
| | `POST /api/v1/tasks/{id}/steer` | 运行中追加 Steering 软约束 |
| | `POST /api/v1/tasks/{id}/actions/{action}` | `approve_merge` / `resume` / `resolve_unmerged` / `cancel` / `retry_now` / `review_takeover` / `continue` |
| **实时与统计** | `GET /api/v1/events/stream`（SSE） | 持久化单调 ID 流（`task.updated` / `run.started` / `run.progress` / `run.finished` / `run.resumed` / `attention.changed` / `node.heartbeat`），支持 `Last-Event-ID` 与 `resync` |
| | `GET /api/v1/stats?range=7d\|30d` | 吞吐、直通率、人机时间比、Review 轮次、**按 Role/Model 分类的 Token 成本统计** |
| **留言板观察（只读）** | `GET /api/v1/board/observe/projects` | 有留言活动且可见的项目名数组（无信封）；可见性为当前配置的托管仓库允许表，不访问远端 |
| | `GET /api/v1/board/observe/agents`、`GET /api/v1/board/observe/agents/{id}` | Agent 目录与详情（代表快照 + 发帖/读取/引用计数，含只读不发言的 Agent）；`q` 自由搜索 |
| | `GET /api/v1/board/observe/edges` | 有向关系边（读取 读者→作者、引用 引用作者→被引作者）；`kind`、`agent`/`peer`/`direction` 过滤，`through` 为包含式事件截点供回放 |
| | `GET /api/v1/board/observe/events` | 事件时间线，稳定服务器顺序（UTC 纳秒、post<quote<read、行 ID、引用位置），`total` 必返回；个人 `direction=own\|incoming`，双人 `peer` |
| | `GET /api/v1/board/observe/reads/{id}` | 单次读取的原始明细：实际返回的全部可见帖按原始 position 顺序，不受所选项目过滤 |
| | `GET /api/v1/board/observe/posts`、`GET /api/v1/board/observe/posts/{id}` | 帖子列表（有界正文预览 + 去重读取者计数，`sort=newest\|oldest\|readers`）与全文详情 |
| | `GET /api/v1/board/observe/posts/{id}/events?kind=before\|readers\|quotes` | 帖子锚定事件：作者会话先读、实际后续读取、出入向显式引用（含自引） |

仓库配置 PUT 可提交非空的 Git 短分支名 `base_branch`，在进程内校验与 Intake 和分支高亮兼容的名称语法。先前保存的分支名仍可读取，可携带当前 ETag 提交有效名称替换。显式值作为仓库默认目标分支持久化到 SQLite，并在后续省略该字段的 PUT 和重启后保留。未设置分支覆盖的仓库（包括旧的覆盖记录）沿用当前加载的文件配置，其他字段的 PUT 不会固化继承值。仓库配置 GET 返回生效的 `config.base_branch`，分支变化会更新 ETag。PUT 使用 `If-Match` 做乐观锁比较，带幂等键的成功更新与响应记录在同一事务提交，原样重放返回已保存的响应。GET 读取到无效的已保存覆盖或遇到存储错误时，分别返回固定的 `invalid_saved_repo_override` 或 `repo_config_storage_unavailable` 原因。Intake 在当前话题提示联系管理员，Bridge 对存储故障执行限时的读取重试。

任务列表、任务详情和携带任务快照的 `task.updated` 事件在任务对象顶层返回字符串 `default_base_branch`。读取任务或发送事件时，Daemon 使用仓库配置接口的同一生效配置（含运行时覆写）。历史任务和重放事件也使用读取时的配置。仓库已移除或配置无法读取时，该字段为空字符串，任务仍可读取。列表和每批 SSE 事件按仓库复用本地配置读取结果。事件游标和其他字段沿用持久化事件，任务已绑定的目标仍由 `effective_base_branch` 表示。

留言板观察端点（`/api/v1/board/observe/*`，Issue #484）是纯读 GET：控制鉴权与其他控制端点一致（显式 Bearer 优先，Console 会话 Cookie 同样可用），Agent 会话令牌只在 `/api/v1/board/posts` 有效，观察端点一律按普通控制凭据校验，故对 Agent 令牌返回原有 `401 unauthorized`。可见性注入来自热加载的本地已提交基线（`repos.Baseline().Repos`，等价于留言板服务的 `cfg.FindRepo` 大小写不敏感成员关系），读取时不做覆写查询、不调用远端、不触碰调度。所有观察响应（含错误与 405）均为 `Cache-Control: no-store`。`GET` 与 `HEAD` 同规则；未支持的方法返回 `405` 和 `Allow: GET, HEAD`。输入在 HTTP 边界先做有界化（repo ≤256 字节、搜索/Agent/peer ≤512 字节、cursor ≤2048 字节、截点 ≤256 字节、limit 必须为整数），再交给存储层；列表信封恒为 `{items, next_cursor?, total}`，空数组不省略。错误使用通用脱敏信封：无效参数返回 `400 invalid_request`，message 为「board observe <视图>:」阶段加固定单行原因，不回显原值；缺失与不可见统一 `404 not_found`；其余失败返回 `500 internal_error`，message 保留阶段并附脱敏、有界的单行具体原因，不含原始查询、SQL、密钥或路径。纯读瞬时失败可安全重试；观察不新增任何写端点、重试或对账。契约见 [OpenAPI](../contracts/daemon-api.openapi.yaml) 的 `board` 分组。

`POST /api/v1/tasks/{id}/actions/continue` 仅在任务处于 `merged` 且携带 `partial_delivery` 记录时可用，成功时将已完成轮次写入 `delivery_history`、把任务重置为全新 `queued` 任务并唤醒调度器（授权、CSRF 与 `Idempotency-Key` 语义与其他任务动作一致）。其余任何状态或无 `partial_delivery` 记录的已合并任务均返回 `409 continue_unavailable`，`message` 为固定单行：点名任务当前阶段的 `"Only a merged partial delivery can start another round; this task is <state>."`；已合并但无记录时为 `"Only a merged partial delivery can start another round; this task merged without a partial-delivery record."`；已合并部分交付的记录缺少 PR 身份（无 `pr_number`，或无 `pr_url` 且无法由仓库名推导链接）时为 `"Only a merged partial delivery can start another round; this task's partial delivery carries no pull request identity, so its finished round cannot be recorded."`。任务快照（列表、详情、动作响应与 `task.updated` 事件中的任务对象）可选携带顶层数组 `delivery_history`，按从旧到新列出已完成的部分交付轮次（`round`、`pr_number`、`pr_url`、`merged_at`，以及非空时的 `remaining`、`deferred`）；无历史轮次时省略。

维护预览和创建接收最多 1 MiB 的 JSON 请求，包含 `repo`、`playbook_id`、`target_scope` 和可选的 `non_goals`、`extra_constraints` 字符串数组。仓库名最多 140 字节，目标范围最多 200 字节，两个数组各最多 10 项、每项最多 500 字节。范围和条目遵守 OpenAPI 中的单行 UTF-8 规则。格式与字段错误返回 `400`，未托管的仓库返回 `404`，请求体超限返回 `413`。

维护创建端点强制要求一个 `Idempotency-Key` 值，由 1–128 个 ASCII 字母、数字、点、下划线、连字符或冒号组成。SQLite 日志的键与其他控制写端点共享，记录跨重启保留且无自动过期。相同方法、路径、原始请求体和 `If-Match` 重放已保存的 `201` 或 `502`，并附 `Idempotent-Replay: true`。不同请求复用键，或相同请求仍待确认，均返回 `409`。GitHub 写入在待确认记录提交之后单次执行。断线、崩溃或结果落库失败可能留下待确认记录，Daemon 保留该记录，发起任何新创建前应先检查 GitHub。结果落库无法确认时，响应附 `Idempotency-Status: unconfirmed` 并保留已知远端结果。GitHub 创建失败时返回 `502` 和单行、脱敏、有界的阶段原因，远端结果可能不确定。

已确认的精确重放优先于当前仓库配置和发现就绪检查。新建要求托管仓库已启用且发现扫描已经初始化该仓库的固定起点。仓库禁用时先启用，再发起首次扫描。尚无发现起点时请求 `POST /api/v1/discovery/scan`，等待起点初始化后使用原键重试。GitHub 的 `created_at` 为整秒，若起点晚于当前 UTC 整秒，则等待该起点所在秒结束后使用原键重试。这些就绪检查返回 `409`，发生在提交待确认记录及 GitHub 写入之前。发现起点读取错误返回 `500`，可查看 Daemon 日志并恢复本地存储后使用原键重试。

创建时使用解析后的托管仓库配置和凭据，且在同一 GitHub 请求中携带已配置的 `required_label`。创建确认后，Daemon 在发现可用时向目标仓库发出常规扫描信号，信号可合并，扫描异步执行。即时已知的发现问题可随 `201` 返回，包含 GitHub 响应的标签列表缺少准入标签的情况。扫描仍遵循仓库启用状态、准入标签、排除规则和现有 FIFO。确认 Issue 标签、仓库启用状态后，可调用 `POST /api/v1/discovery/scan` 让已创建的 Issue 重新参与扫描。三个端点是增量扩展，复用现有认证和数据库表。

---

## 9. 构建、部署与运维（`daming-ubuntu`）

- **交叉编译**：`CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o dist/clickvibe-daemon-linux-amd64 ./cmd/clickvibe-daemon`
- **部署清单**。含内置审查协议的单二进制 `/opt/clickvibe/bin/clickvibe-daemon`、配置 `/etc/clickvibe/config.json`（`0600`）、凭据文件 `/etc/clickvibe/env`、状态与日志目录 `/var/lib/clickvibe/`。Daemon 在 `state_dir/runtime/bin/` 维护 Lead 使用的 `cv-worker` 入口。
- **维护协议（仅适用于 `main` 分支）**：修改仓库根 `skills/` 或 `docs/issue-contract.md` 后运行 `scripts/sync-embedded-protocols.sh`。两个 Go 模块的测试核对内嵌资产与原文件的字节一致性。构建直接使用随源码提交的内嵌资产。
- **主机代理**：通过 §3.1 的顶层 `proxy` 为 Daemon 子进程配置代理。systemd `EnvironmentFile` 中已有的 `NO_PROXY` / `no_proxy` 条目会合并到绕过列表。
- **离线运维**。`--status` 只读查看状态与 Run Tree。`--resume <task-id>` 和 `--resolve-unmerged <task-id>` 支持离线恢复。`--resolve-unmerged` 专用于已记录的合并操作。

### 9.1 热升级与排空

`SIGTERM` 停止领单和轮询。Daemon 等当前远端写入及其确认落库后解除执行进程连接，随后释放 SQLite 实例锁。新进程先接管仍在运行的 Shim、处理已有退出记录和恢复槽位，再启动调度。首次从旧版启用 Shim 时，先等已有执行结束，再切换二进制和服务模板。

启动日志出现 `scheduler claims paused` 时，仍有未接管的旧执行，节点保留控制 API 并暂停领单。旧执行确认退出后自动恢复领单。运维需要结束残留执行时可使用下文的彻底停机接口。

Linux 使用 systemd 单元模板 `daemon/deploy/clickvibe-daemon.service`。更新单元后运行 `systemctl daemon-reload`。使用同目录的临时文件原子替换二进制，再重启服务。

```sh
install -m 0755 daemon/dist/clickvibe-daemon-linux-amd64 /opt/clickvibe/bin/clickvibe-daemon.new
mv -f /opt/clickvibe/bin/clickvibe-daemon.new /opt/clickvibe/bin/clickvibe-daemon
systemctl restart clickvibe-daemon
```

`systemctl reload clickvibe-daemon` 通过 `SIGHUP` 应用配置文件中的热字段：节点并发值、Pi 轮次上限、节点队列检查预算 `git_merge_queue_max_checks`、各托管 Repo 的文件上限与保护列表（`protected_paths`、`protected_branches`、`authorized_responders`），以及启用队列仓库的检查命令与合批参数。Daemon 先整体校验，再原子应用同一份快照；任一适用字段非法或应用、持久化失败时保留上一份完整生效配置，日志给出字段和脱敏限长原因，涉及 `repos[]` 条目时附条目序号。其余字段（如 `proxy`、`login_proxy`、`roles`）仍只在启动时读取。远端写入超过服务停止时限时，旧进程继续持锁，直到写入结算。查看服务日志即可确认当前等待状态。

macOS 使用 launchd 模板 `daemon/deploy/com.clickvibe.daemon.plist.example`。把服务用户、工作目录、配置和可用 CLI 路径替换为本机值，凭据文件须使用该服务用户可读的 shell 变量定义。原子替换后发送 `launchctl kill SIGTERM system/com.clickvibe.daemon`。确认旧 Daemon 退出，再执行 `launchctl kickstart system/com.clickvibe.daemon`。修改并发、保护规则或队列检查参数等热配置后发送 `launchctl kill SIGHUP system/com.clickvibe.daemon`。

宿主机维护前用 `POST /api/v1/node/drain` 排空，轮询 `GET /api/v1/node/info` 直到 `active_runners=0`。排空跨重启保留，恢复服务后调用 `POST /api/v1/node/undrain`。需要终止执行进程时，使用经过 Bearer 鉴权的 `POST /api/v1/node/shutdown?kill_runners=true`。

使用用户级 systemd 的节点可以把本机代理变量放在 `~/.config/clickvibe/proxy.env`，通过服务 drop-in 加载。文件中的变量用 `KEY=value` 格式。

```ini
[Service]
EnvironmentFile=-%h/.config/clickvibe/proxy.env
```

Reviewer 的 CI handoff 已提交、但本地清理尚未完成时，Store 暂停该任务的领单并将它排除在槽位、公平分配和合并优先级计数之外。运行期在提交路由前登记 hold，重启后用 SQLite 中的精确关联与冻结 continuation 重建。只有身份可验证的唯一 Reviewer 记录适用任务级 hold。未知、重复或冲突的存活记录继续暂停全局领单，同一任务存在未验证的存活 runner 时暂缓清理和后继执行。

进程退出后，hold 仍保留到 scratch 清理及 continuation 移除都完成。此前终态维护保留该任务的工作树和 Shim journal。清理失败会记录单行、限长、脱敏的本地原因，后续启动重新核验并清理。

---

## 10. 迭代升级清单与验收标准（面向 Coding Agent）

基于 `06cb061` 已落地的 Go Daemon 底座，升级到本规格需完成并验证以下 4 项核心交付：

1. **执行内核切换（`Lead Agent + cv-worker`）**：
   - 将 `roles.orchestrator` 收敛为 `roles.lead`，移除/替换静态 Wave JSON 编排路径；
   - 在 `cmd/clickvibe-daemon` 接通 `cv-worker` 的任务级端点。命令和运行中 Worker 的并发规则见 [Actor 编排规格](./actor-orchestration.md)；
   - Lead 提示词明确「省强模型原则」：所有源码/测试修复（含极小冲突）都通过 `cv-worker` 委派给便宜 Worker，Lead 只做协调、决策、集成与验证；Lead 可自由用 `cv-worker talk` 沟通，只有接口或依赖等实质变化需主动通知受影响 Worker，逆风时按需查 `cv-worker logs` 纠偏。
2. **双层日志与 Run Tree 可观测性**：
   - `task_runs` 增加 `parent_run_id`、`label`、`prompt_path`、`target_files_json`、`changed_files_json`、`log_path`；
   - Lead / Worker / Reviewer 过程流落盘为规范 NDJSON 文件，并实时发布 `run.started` / `run.progress` / `run.finished` / `run.resumed` SSE 事件；
   - `GET /api/v1/tasks/{id}` 返回完整 Run Tree，新增 `GET /api/v1/tasks/{id}/runs/{run_id}/logs` 端点，同步更新 `docs/contracts/daemon-api.openapi.yaml`。
3. **测试验证**：
   - 离线 Mock Lead + Mock Worker 集成测试：验证 Lead 并行 `cv-worker spawn` 多个 Worker、由任意完成事件唤醒、读取失败日志并用 `cv-worker send` 修复、最终经独立 Reviewer 通过并合并的完整链路；
   - 验证 `task_runs` 的 `parent_run_id` 树形结构、NDJSON 日志文件、`GET /runs/{run_id}/logs` 与 SSE 事件顺序完全一致；
   - 验证强模型与便宜模型 Token 统计按 `role` / `model` 准确拆分。
4. **`daming-ubuntu` 实机验收**：
   - 交叉编译静态单二进制部署至 `daming-ubuntu`，在真实仓库用 `lead=codex` + `worker=pi(glm-5.3-flash)` + `reviewer=codex` 跑通 1 个完整 Issue 到 PR 交付。
