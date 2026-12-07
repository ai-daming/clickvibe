# 组件 3：`apps/feishu-bridge`（飞书需求入口与人机反馈桥接）详细设计

> **文档定位**：组件 3 的独立详细设计规格书（总纲见 [architecture-and-daemon-design.md](../architecture-and-daemon-design.md)，组件 2 见 [daemon.md](daemon.md)）。  
> **核心场景**：面向非技术协作者（如 `1b-coach/mr-1b` 团队）的完整飞书交互闭环——**在飞书群里聊天/发截图提需求 → 自动建 GitHub Issue → 驱动 `apps/daemon` 无人值守改代码 → 精简汇报进展、追问、返工与审批合并（或 `auto-if-green` 自动合并交付）**，全程无需接触 GitHub 或命令行。  
> **实施原则**：本文档已将飞书长连接、图文附件、防连发抢答、防重复建话题、审批防误伤、断线重放防刷屏等**实战必踩坑**全部定死为硬规格，Coding Agent 必须严格按规格落地，不得自行猜测或省略。

---

## 1. 定位与解耦边界

`apps/feishu-bridge` 是一个**独立运行的 Go 单二进制服务**，同时承担两个角色，且对 `apps/daemon` **零代码侵入、零共享数据库**：

1. **上游需求入口（Feishu Intake → GitHub Issue）**：
   - 继承原 `issue-pipeline`（小苹果）的飞书多轮需求收集体验（群内 `@Bot` 开话题、支持文字/图文混排/截图/文件附件、只读预研目标代码库、自然语言意图判断、查重总结建单）；
   - 建单产物直接落到 **GitHub Issue**，先落库话题绑定，再调用 `POST /api/v1/discovery/scan` 唤醒归属节点的 `apps/daemon` 秒级领单。
2. **下游反馈与审批通路（Daemon SSE ↔ 飞书话题）**：
   - 订阅一个或多个 `apps/daemon` 节点的 `GET /api/v1/events/stream`（`Last-Event-ID` 断点续传）；
   - 按 `quiet / compact(默认) / verbose` 三档通知模式将进展推回对应飞书话题（**1 Issue = 1 话题**），并将群成员在话题内的回复翻译为 Daemon Control API 调用（`/reply`、`/steer`、`/actions/*`）。

```mermaid
flowchart LR
  User["飞书群成员 (含非技术人员)"] <-->|"WebSocket 长连接 (无需公网域名)"| Bridge["apps/feishu-bridge (Go 单二进制)"]
  Bridge -->|"只读预研 + 附件整理 -> 创建 Issue"| GH["GitHub Issues"]
  Bridge <-->|"SSE 订阅事件 + HTTP 动作 (scan/reply/steer/approve)"| Daemon["apps/daemon (N 台节点)"]
  GH <-->|"自动发现 / 交付 PR / 自动或人工合并"| Daemon
```

---

## 2. 技术选型、包结构与工程不变量

### 2.1 技术选型
- **语言**：Go `1.23+`（与 `apps/daemon` 同构，交叉编译单静态二进制，零 Python 依赖）。
- **飞书接入**：官方 Go SDK `github.com/larksuite/oapi-sdk-go/v3`（WebSocket 长连接模式，直接部署在 `daming-ubuntu`，无需公网 IP/域名/Webhook）。
- **存储**：纯 Go SQLite（`modernc.org/sqlite`，**零 CGO**，WAL 模式），独立数据库文件，启动即对 `<database>.lock` 加 `flock` 单实例独占锁。

### 2.2 包结构（`apps/feishu-bridge/`）

```text
apps/feishu-bridge/
├── cmd/clickvibe-feishu/
│   └── main.go                  # CLI：常驻服务 / --config / --status / --resolve-promotion
├── internal/
│   ├── config/                  # 配置解析、校验、环境变量密钥读取
│   ├── store/                   # 独立 SQLite（flock / intakes / bindings / processed_events / sse_cursors / outbox）
│   ├── feishu/                  # WebSocket 监听、消息解析(text/post/image/file)、防自回环、发消息/建话题/表情、附件下载
│   ├── intake/                  # 单话题串行队列 + 防抖、只读代码缓存、多模态/文本预研、意图分类、查重与幂等建单
│   ├── bridge/                  # 多节点 SSE 消费、三档通知策略、防刷屏重同步、话题回复意图与权限路由
│   └── daemonclient/            # 对接 daemon-api.openapi.yaml 的 HTTP + SSE 客户端（含 Idempotency-Key）
├── deploy/
│   ├── clickvibe-feishu.service # systemd 单元模板
│   ├── config.example.json
│   └── build-linux.sh
└── go.mod
```

### 2.3 必须守住的 6 条硬不变量
1. **单实例互斥**：同一数据库仅允许一个 `clickvibe-feishu` 进程运行（`flock`）。
2. **严防自回环**：任何 `sender_type == "app"` 或 `sender_id == bot.open_id` 的消息必须第一时间丢弃，绝不触发 Intake 或 Daemon API。
3. **消息事件严格去重**：飞书 WebSocket 重连会重推旧事件，必须先按 `event_id` / `message_id` 写入 `processed_events` 原子去重。
4. **绝不重复建 Issue**：`gh issue create` 前先落库 `state = 'promoting'`；进程中断导致结果不明时进入 `promotion_unknown` 等待人工核对，禁止盲目自动重试。
5. **绝不重复建话题**：飞书建单拿到 Issue 号后，必须**先写 `thread_bindings` 再调 `/discovery/scan`**；SSE 消费侧必须先按 `issue_key` 查绑定复用已有话题。
6. **严防审批误伤**：只有精确匹配短审批词且发信人在 `merge_approvers` 才触发 `approve_merge`；任何带附加修改要求的句子一律走修改意见打回返工。

---

## 3. 配置模型（支持多 Bot、多群、多 Repo、多 Daemon）

```json
{
  "database": "/var/lib/clickvibe/feishu-bridge.sqlite",
  "attachment_dir": "/var/lib/clickvibe/feishu-attachments",
  "max_attachment_mb": 20,
  "intake_debounce_ms": 2500,
  "skills_dir": "",
  "daemons": [
    {
      "node_id": "daming-ubuntu",
      "base_url": "http://127.0.0.1:7857",
      "token_env": "CLICKVIBE_DAEMON_TOKEN"
    }
  ],
  "intake_agent": {
    "backend": "pi",
    "model": "zai/glm-5.3-flash",
    "timeout_seconds": 1200,
    "work_cache_dir": "/var/lib/clickvibe/intake-repos",
    "fetch_min_interval_seconds": 60
  },
  "bots": {
    "main-bot": {
      "app_id": "cli_xxxxxxxx",
      "app_secret_env": "FEISHU_APP_SECRET",
      "open_id": "ou_bot_open_id",
      "domain": "https://open.feishu.cn"
    }
  },
  "routes": [
    {
      "bot": "main-bot",
      "chat_id": "oc_mr1b_group_id",
      "repo": "1b-coach/mr-1b",
      "base_branch": "main",
      "gh_config_dir": "/etc/clickvibe/gh-1b",
      "notify_mode": "compact",
      "allow_intake": true,
      "merge_approvers": ["ou_your_open_id"]
    },
    {
      "bot": "main-bot",
      "chat_id": "oc_clickvibe_group_id",
      "repo": "ai-daming/clickvibe",
      "base_branch": "v2",
      "gh_config_dir": "/etc/clickvibe/gh-default",
      "notify_mode": "compact",
      "allow_intake": true,
      "merge_approvers": ["ou_your_open_id"]
    }
  ]
}
```

> **节点自动路由**：启动时向 `daemons` 中每个节点拉取 `GET /api/v1/node/info`，建立 `repo → daemon_node` 映射（大小写不敏感），支持跨多台服务器统一接入同一个飞书 Bot。

飞书需求澄清使用二进制内置的 `clickvibe-grill` 和 [产品 Issue 契约](../issue-contract.md)。可选的 `skills_dir` 支持分别覆盖 `clickvibe-grill/SKILL.md` 和 `issue-contract.md`，缺省资产使用内置版本。无效目录或不可读的覆盖文件会使启动报错。Pi 使用 `--no-skills`，只做只读预研和草稿生成。需求提出人确认后，Bridge 校验并渲染草稿，由 Go 执行 GitHub 建单和回读。

---

## 4. 三档通知模式（默认 `compact` 精简模式）

| 通知事件 | `quiet`（安静） | **`compact`（精简 · 默认）** | `verbose`（详细） |
|---|---|---|---|
| 新 Issue 领单开始（建话题） | 不发 | **发 1 条短消息**（建立话题 + Issue 链接） | 发（建立话题 + Issue 链接） |
| 开发、独立审查与合并进度 | 不发 | 在原话题更新当前进度卡片，人工处理后恢复执行时发新卡 | 同样更新进度卡片，并按 ≥ 45 秒聚合汇报执行单元与耗时 |
| 独立 Review 打回 & 自动热修 | 不发 | 不发（自动修好不打扰） | 发简短摘要 |
| `needs_input`（需人工追问） | **发** | **发**（@提出人，说人话提问） | **发** |
| `ready_to_merge`（PR 就绪待批） | **发** | **发**（人话改动摘要 + PR 链接 + 提示可回「批准」或直接提修改意见） | **发** |
| `merged`（已合并交付） | **发** | **发**（1 句话交付确认 + PR 链接；兼容 `auto-if-green` 自动合并） | **发** |
| `reconcile_required`（异常核对） | **发** | **发**（@话题中发起该需求的人） | **发** |

**防刷屏与消息限流硬规则**：
- 单条飞书文本严格截断在 **≤ 3500 字符**（超长尾部附 GitHub Issue/PR 链接）；
- 进度卡片在顶部显示 Worker 编号、最近动作及北京时间。可展开的时间线用 🧑‍✈️ Lead、🛠️ Worker 和 🔍 Review 标记动作，最多保留最近 16 组有效动作，连续重复动作合并为时段与次数。`rg`、`grep`、`ls`、`find` 等文件查找动作显示搜索命令与参数，较长命令会截断。模型提供公开分析摘要或进度说明时，会显示在时间线里。等待人工输入期间，后台 Worker 的动作继续更新在当前进度卡。答复补充问题、人工核对后恢复、待合并时要求返工或批准后，任务重新进入活跃阶段会在原话题发一张新卡。新卡展示仍在运行的 Worker 和恢复后的进度，此前的执行记录保留在上一张卡里；
- 已绑定任务的人工答复事件可带 `human_reply`。Bridge 校验所属节点、话题绑定和任务版本后，将渠道标签与脱敏、单行化、最多 120 字符的摘要作为纯文本追加到现有进度卡的 outbox 快照。Bridge 在折叠和截断前遮蔽历史元数据中的显式私钥赋值及 PEM 私钥块，发送前也过滤已有执行卡快照的显示字段。排队时卡片显示「等待调度」，恢复执行的新卡沿用同一条记录。缺少可用摘要时沿用「已收到回复，继续执行」。静默路由继续按原规则投递；
- `verbose` 模式严禁逐条转发 `run.progress` SSE，必须按单任务 ≥ 45 秒聚合合并；
- 所有发送走 `outbox` 表按语义幂等键（如 `notify:<issue_key>:<state>:<attention_id>`）去重；
- 收到 Daemon SSE `resync` 时，拉取 `GET /api/v1/tasks` 快照并比对 `thread_bindings.last_notified_state`，**只对状态发生新跃迁的任务补发通知**，严禁重连时重刷历史旧任务。
- 每个绑定话题的根消息由 Bot 维护一枚状态表情：执行中为 `StatusInFlight`，等待人工输入（`needs_input` / `ready_to_merge`）为 `OneSecond`（等待），异常核对为 `ERROR`，已合并为 `DONE`，取消则移除 Bot 自有表情；`emoji_type` 取值以[官方表情列表](https://open.feishu.cn/document/server-docs/im-v1/message-reaction/emojis-introduce)为准。表情期望值仅本地落库，由独立的动态 reaction 投递循环幂等送达，与文本/进度卡的 `outbox` 发送互不阻塞；需求路由确认所用的静态 `OK` 表情不受影响。

---

## 5. 飞书消息解析与路由判定（防踩坑细则）

### 5.1 支持的 `msg_type` 与附件落盘
| `msg_type` | 处理方式 |
|---|---|
| `text` | 解析 JSON `text`，剥离 `@_user_N` 占位符，保留纯文本。 |
| `post`（图文混排，非技术人员高频使用） | 递归遍历 `content` 段落：拼接全部 `text`/`a` 文字，并提取所有内嵌 `image` 的 `image_key` 全部下载落盘！ |
| `image` | 调用飞书 `im/v1/messages/{message_id}/resources/{image_key}?type=image` 下载至 `<attachment_dir>/<intake_id>/<message_id>/`。 |
| `file` | 下载文件（校验 ≤ `max_attachment_mb`，超限回复人话提示不崩溃）。 |
| 其他（语音/合并转发/未知卡片） | 在话题内温和回复「暂不支持该消息格式，请用文字、截图或文件描述」，不静默丢弃、不报错退出。 |

### 5.2 群消息 vs 话题消息路由规则
收到已通过去重和防自回环校验的群消息后，按以下精确优先级判定：
1. **查 `root_id` / `thread_id` 是否命中 `thread_bindings`** → 命中：直接进入 **第 7 节（Daemon 生命周期交互）**，**不需要 `@Bot`**；
2. **查 `root_id` / `thread_id` 是否命中进行中的 `intakes`** → 命中：直接进入 **第 6 节（Intake 多轮收集）**，**不需要 `@Bot`**；
3. **均未命中**：检查消息是否显式 `@Bot`（`mentions` 包含 `bot.open_id`）且所在 `chat_id` 的路由配置 `allow_intake == true`：
   - 是 → 开启新的 Intake 收集会话并在该消息下建话题；
   - 否 → 直接忽略（绝不干扰群内正常闲聊）。

---

## 6. 飞书多轮需求收集与建单（Intake 详细规格）

### 6.1 单话题串行与防抖（解决连发多条消息/多张图）
- 按 `intake_id` 维护串行处理，**绝不并发调用 `intake_agent`**；
- 新消息入库后等待 `intake_debounce_ms`（默认 2500ms），合并窗口内同一话题连发的多条文字与多张截图，再统一调一次 `intake_agent`，避免机器连回 5 条刷屏。

### 6.2 只读代码预研与附件理解（解决截图不能直接贴 GitHub 的问题）
1. **只读代码缓存安全**：
   - 在 `<work_cache_dir>/<owner>__<repo>/repo.git` 维护裸仓缓存，按 `fetch_min_interval_seconds`（60s）节流更新；
   - 每次调 `intake_agent` 前用 `git archive` 或临时只读目录检出最新 `base_branch`（调用结束即清理），**强制只读执行**（如 `pi --tools read,grep,find,ls --no-session` 或 `codex --sandbox read-only`），配置 `timeout_seconds`，默认 1200 秒（20 分钟）。
2. **截图与附件转述（核心保底）**：
   - 飞书内网图片无法直接外链到 GitHub Issue；
   - `intake_agent` 必须读取本地落盘的截图/文本附件，并在最终生成的 Issue 正文中**详细、准确地转述截图里的界面元素、文案、报错信息与用户标注**，确保下游 `apps/daemon` 即使无图也能 100% 准确改代码；
   - 本地附件路径记录在 `attachments` 表中备查。

### 6.3 意图分类、提出人确认与查重幂等建单
1. **五类意图**（输出严格 JSON `{"intent":"complete|cancel|hold|supplement|unclear","reply":"..."}`）：
   - `supplement`：继续补充信息 → 结合代码库自然回应，仅在存在关键歧义时**一次问一个**简短人话问题；
   - `hold`：表示还没说完/先等等 → 尊重等待，不催促；
   - `unclear`：含义不清 → 简洁确认是否还有补充；
   - `cancel`：明确取消 → 关闭 Intake，不建 Issue；
   - `complete`：明确表示已说完可以开始（如「说完了」「就这样开始吧」「可以了」）→ 触发建单。
   - **硬约束**：不得从沉默或「先这样」误判为 `complete`。
2. **提出人锁定**：
   - 群内其他人可在话题内 `supplement` 补充细节，但仅原提出人（`requester_open_id`）的 `complete` / `cancel` 生效；若他人发 `complete`，温和回复「请需求提出人确认是否已经说完」。
3. **查重与幂等建单**：
   - `complete` 后先读取目标仓库近期 Open Issues（`gh issue list`）做查重；若高度重复，先暂停建单并询问「沿用已有 Issue #N 还是新建」；
   - 确认新建时：先原子更新 `intakes.state = 'promoting'` → 调用 `gh issue create` 生成结构化 Issue（含目标、背景、验收标准、截图细节转述、飞书提出人署名）→ 成功后在**同一事务**内标记 `promoted` 并写入 `thread_bindings(issue_key, thread_id, root_message_id)` → 在话题回复 Issue 链接 → 调用 `POST /api/v1/discovery/scan` 唤醒 Daemon。
   - 若 `gh issue create` 期间超时或进程崩溃，重启恢复时标记为 `promotion_unknown` 并通知管理员用 `--resolve-promotion` 核对，绝不重复建单。

---

## 7. 话题内全生命周期交互路由与审批防误伤

绑定话题在 Go 中按当前任务阶段和精确指令路由。收件箱最多并行处理八个普通话题，并为绑定任务的显式指令保留一个名额。同一话题按持久化顺序处理，根消息和话题 ID 共享该顺序。桥接读取已绑定的任务详情以判断阶段和待办。未绑定话题的需求收集及查重继续使用 Pi。

| 任务阶段 | 可执行动作与其他文字的处理 |
|---|---|
| `running` / `reviewing` | `/steer <意见>` 转达给 Lead。其他文字收到阶段提示及可用指令。 |
| `needs_input` | 普通文字（含问句）和 `/reply <答复>` 均提交 `reply`，携带当前开放待办的 ID 和版本。普通文字保留原文，显式指令提取答复内容。待办缺失、关闭或与任务不匹配时，提示待办已失效。已知但不适用的指令收到确定性提示。 |
| `ready_to_merge` | `/reply <意见>` 提交返工。批准须由项目管理员发送精确短审批词，且消息时间不早于当前开放待办。讨论收到阶段提示及可用指令。 |
| `reconcile` | 项目管理员可按当前开放待办和挂起操作记录发送精确的恢复、收尾或取消指令。其他文字收到阶段提示，指令列表受发信人权限、待办和运行记录约束。 |
| `queued` / `waiting_deps` | 普通文字收到排队或等待依赖的阶段提示。`/cancel` 回复当前限制。 |

**#245 AC2 的排队阶段取消边界**适用于 `queued` 和 `waiting_deps`。这两个阶段的话题内 `/cancel` 只回复提示。现有 Control API 的无条件取消也可作用于刚被领走的任务，重复读取也无法消除状态检查与取消请求之间的竞态。对账阶段的取消仍须由项目管理员针对当前有效待办提交。

对账时，`/resume` 按待核对操作回查状态。对投递操作 `push:`、`create_pr:`、`update_pr_body:`，普通恢复及精确的 `/resume --confirm` 都要求可信消息时间。显式确认还须绑定当前任务版本与 attention 版本。合并核对中的 `/retry-merge` 仅接受精确命令（忽略首尾空白和大小写），以 `/resolve-unmerged` 提交；历史精确别名继续可用。该指令要求新鲜时间戳，仅适用于有效的 `merge:` 记录。已知合并后的 `verify_merge:` 和 `close_issue:` 走普通 `/resume`。待办必须匹配当前阶段，Daemon 在写入时核对未收尾的运行记录。

会话确认以 OK 表情标记已收件。Daemon 接受动作后，桥接通过话题 outbox 回执，仅在动作结果确认任务重新进入排队阶段后，尽力附上同节点槽位和队列信息。已尝试或发送历史不明的旧计划进入只读核对，当前格式且确认从未尝试的计划沿用不可变端点、请求体和幂等键。

主动对账通知和交互提示共用恢复策略。对账建议要求已知的运行记录均已结束。等待答复阶段的回复遭明确输入拒绝时，桥接限时复核任务、话题绑定和待办 ID 与版本。仅在同一待办仍开放时提示可发送修正后的 `/reply`。阶段变化、待办替换、无法验证或写入结果不明时，提示保留阶段与限长脱敏原因，省略命令。诊断中的历史命令会被移除或转写。写入结果不明时，原消息的交付重试只核对记录。

旧配置中的顶层 `front_desk_report_dirs` 字段已弃用，仍可解析，值会被忽略。

> **短审批词精确匹配规则**：去掉 @Bot、首尾空白与中英文标点并转小写后，整句须等于 `/approve`、`/merge`、`approve`、`merge`、`lgtm`、`ok`、`批准`、`合并`、`同意合并`、`可以合并` 或 `通过`。问句保持只读，@他人或附件使特权指令失去效力。

---

## 8. SQLite 核心表结构（独立于 Daemon）

| 表名 | 核心字段 | 用途 |
|---|---|---|
| `processed_events` | `event_id (PK)`, `message_id (UNIQUE)`, `created_at` | 飞书事件幂等去重 |
| `intakes` | `id (PK)`, `bot`, `chat_id`, `repo`, `root_message_id (UNIQUE)`, `thread_id`, `requester_open_id`, `state (collecting/promoting/promoted/promotion_unknown/cancelled)`, `issue_key`, `created_at`, `updated_at` | 进行中与历史飞书需求收集会话 |
| `intake_messages` | `id (PK)`, `intake_id`, `message_id (UNIQUE)`, `sender_open_id`, `role (user/assistant)`, `text`, `intent`, `created_at` | 多轮收集对话记录 |
| `attachments` | `id (PK)`, `intake_id`, `message_id`, `file_type (image/file)`, `file_name`, `local_path`, `size_bytes`, `created_at` | 截图与文件附件索引 |
| `thread_bindings` | `issue_key (PK, owner/repo#num)`, `daemon_node_id`, `task_id`, `bot`, `chat_id`, `root_message_id`, `thread_id (UNIQUE)`, `requester_open_id`, `last_notified_state`, `last_attention_id`, `updated_at` | 话题 ↔ Issue ↔ Daemon Task 唯一绑定与重同步游标 |
| `sse_cursors` | `daemon_node_id (PK)`, `last_event_id`, `updated_at` | 各 Daemon 节点 SSE 断点 |
| `outbox` | `idempotency_key (PK)`, `bot`, `chat_id`, `thread_id`, `payload_json`, `status (pending/sent)`, `feishu_message_id`, `created_at` | 飞书发送幂等防重复刷屏 |

---

## 9. 验收标准与 CI 要求（面向 Coding Agent）

1. **静态构建与 CI 覆盖**：
   - `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build ./cmd/clickvibe-feishu` 产出单个静态二进制；
   - 在 `.github/workflows/ci.yml` 新增 `apps-feishu-bridge` job，执行 `go vet ./...`、`go test -race -count=1 ./...` 与静态构建；
   - **全部单测严禁依赖宿主机真实飞书密钥、网络、`gh` 或 `pi`**（使用本地 mock HTTP/SSE Server 与 `t.TempDir()` + `t.Setenv("PATH", ...)`）。
2. **核心功能离线集成测试必覆盖**：
   - **去重与防自回环**：重复 `event_id` 不重复处理；机器人自身 `open_id`/`sender_type=app` 直接忽略；`post` 图文混排能同时提取文字与下载全部图片。
   - **防抖与多轮 Intake**：连发 3 条短消息 + 1 张图合并为一次 `intake_agent` 调用；非提出人说「开始吧」被拦截；提出人确认后先写 `thread_bindings` 再调 `/discovery/scan`，随后到达的 SSE 不建重复话题；`promoting` 崩溃重启转 `promotion_unknown` 不重复建单。
   - **三档通知矩阵**：同一组 SSE 事件序列下，验证 `quiet` / `compact`（默认）/ `verbose` 发出的飞书消息完全符合第 4 节，且 `verbose` 节流生效、`resync` 不重刷旧状态。
   - **审批防误伤与权限**：`ready_to_merge` 下非管理员发「合并」被拒；管理员发「合并之前改一下标题」走修改意见打回 `running` 而非合并；管理员发「合并」触发 `approve_merge`；`running` 态回复转 `/steer`。
