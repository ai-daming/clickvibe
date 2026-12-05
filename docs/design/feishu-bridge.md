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

绑定话题内的每条消息按任务当前状态路由。有效的显式斜杠指令绕过模型直达 Daemon（动作先持久化为不可变计划，记录发送尝试后才发出 POST。新计划持久化发送日志版本 `journal_version: 1`。重投递时优先消费已记录结果，仅当前版本且尚无尝试记录的计划按原端点、请求体及幂等键执行；取消类计划必须携带有效的正数 attention id 与 revision 才允许发出，该核对通过后才记录发送尝试。缺少该凭据的未决取消计划（含旧版仅传任务 revision 的排队取消）与已尝试而缺少结果、无版本或版本不受支持的计划一样，只读取任务现状并原子记录未确认提示和操作结果。任务现状仅用于说明阶段，无法证明该指令是否生效）；其余自然语言先经**只读前台分诊**（`AllowedActions` 严格限定在当前阶段）：提问直接回答，只有分类明确且通过 Go 侧阶段、授权与时序校验的动作才会落到 Daemon。动作被 Daemon 接受后在话题内给出确认（恢复/批准/返工重新排队时按已完成的跃迁措辞，队列快照读取失败不影响基础确认）。

入站调度提供 8 个通用处理名额和 1 个斜杠指令预留名额。通用名额用满时，仍持续轮询，使用本地 SQLite 确认话题已绑定任务，并按 Bridge 的指令解析结果将确定性处理的斜杠指令（含确定性拒绝）放入预留名额。可能进入模型分诊的文本和未绑定任务的话题使用通用名额。同一 Bot 和群内，根消息 ID 与线程 ID 的别名共享同一话题队列，每次只处理一条，按持久化入站顺序推进。独立话题可使用空闲名额。停机时停止接纳新消息，已接纳的消息继续在宽限期内完成处理和确认。处理成功但确认失败时，当前进程的后续尝试只补确认。

| 任务当前状态 | 用户在话题回复的内容 | Bridge 动作 |
|---|---|---|
| `running` / `reviewing` | `/steer <修改意见>` | 调 `POST /api/v1/tasks/{id}/steer` |
| `running` / `reviewing` | 其他自然语言 | 只读分诊：提问直接回答；明确的修改意见才调 `steer`；`/cancel` 不被接受并确定性提示 |
| `needs_input` | `/reply <答复>` | 调 `POST /api/v1/tasks/{id}/reply`（带 `Idempotency-Key`），推动任务继续 |
| `needs_input` | 其他自然语言 | 只读分诊：提问直接回答；明确答复才调 `reply`（需匹配的 open attention，否则消耗并提示已过期） |
| `ready_to_merge` | **精确匹配短审批词**且发信人 ∈ `merge_approvers`（无 @他人/附件、非问句、消息时间不早于当前 open attention） | 调 `POST /api/v1/tasks/{id}/actions/approve_merge` |
| `ready_to_merge` | 精确匹配短审批词但发信人 ∉ `merge_approvers` | 温和提示「已收到，最终合并需由项目管理员确认」 |
| `ready_to_merge` | **非短审批词的任意文本**（含「合并之前把按钮改蓝」等修改意见，任何人） | 只读分诊：提问直接回答；明确返工意见才调 `reply` 打回 `running`；自然语言的批准意图须再过同一组审批防误伤校验（授权、无 @他人/附件、非问句、open attention、时间戳新鲜）才调 `approve_merge` |
| `reconcile` | `/resume`（仅 `merge_approvers` + 匹配的 open 对账 attention；仅当共享效果策略允许回查恢复时是动作） | 调 `/actions/resume` |
| `reconcile` | `/resume --confirm`（仅 `merge_approvers` + 有效对账 attention；仅当挂起效果为交付类写入 `push:` / `create_pr:` / `update_pr_body:` 时按共享效果策略接受；必须原样精确匹配该字面命令，且消息时间不早于当前 open attention 的可信时间戳，否则确定性提示） | 调 `/actions/resume`（带显式授权） |
| `reconcile` | `/resolve-unmerged`（仅 `merge_approvers` + 有效对账 attention + 挂起效果为 `merge:` + 可信消息时间不早于该 attention） | 调 `/actions/resolve_unmerged` |
| `reconcile` | `/cancel`（仅 `merge_approvers` + 有效对账 attention） | 调 `/actions/cancel` |
| `reconcile` | 其他自然语言 | 只读分诊：提问直接回答；模型路径只允许共享效果策略许可的普通恢复动作（回查、取消）；收尾与交付写入的显式授权仅接受用户原样发送的命令；已知指令的畸形或效果不兼容形式走确定性拒绝 |
| `queued` / `waiting_deps` | `/cancel`（任何发信人） | 确定性只读提示「排队中的任务暂不支持在话题内取消」。不调用模型、不记录动作计划、不发送写请求 |
| `queued` / `waiting_deps` | 自然语言 | 只读分诊，直接回答提问。`AllowedActions` 为空，收到动作意图时走只读恢复提示 |

消息确认路由后，桥接在原用户消息上加 `OK` 表情，表示已收到。进度、答复和操作结果仍按其正常消息通道发送。

**阶段门禁（显式指令与自然语言一致，防误伤细则）**：
- 已知指令的畸形或误置形式——问号形式（`/resume?`、`/cancel?` 等）、带多余参数、`@他人` 或带附件的指令——一律确定性提示当前阶段真正可用的指令，绝不调用模型、绝不改写为动作；
- 问句形式的自然语言（如「能恢复吗？」「合并？」）在任何返回的动作意图下都保持只读，绝不下写；
- `@他人` 或带附件的消息永远不触发特权动作（批准/恢复/未合并收尾/取消）；
- 排队或等待依赖时，恢复提示不列出任何指令。只有具备有效对账 attention 的项目管理员可在对账阶段发出取消指令。
- 交互拒绝、分诊失败和对账通知共用指令资格与格式。提示使用与话题绑定的 Daemon 节点、任务、仓库和 Issue，以及当前阶段、精确匹配的 open attention、权限、挂起效果和执行记录。分诊返回后仅在生成恢复提示时限时重读任务并核对话题绑定。阶段或 attention 变化、读取失败或绑定不一致时保留脱敏原因并省略指令。同步拒绝可使用本次请求已核对的任务详情。正常答复、指令提交和确认沿用各自的读取路径。
- Daemon 在事务内拒绝仍有活跃执行记录的对账动作。Bridge 仅在任务详情确认所有执行记录均为已知终态时提示对账指令。显式空列表满足条件，缺失、`null`、活跃或未知状态均省略指令。显式交付确认 `/resume --confirm` 还要求 `attention.revision == task.revision`，Daemon 在事务内复核该等式。两种显式授权指令仍须通过消息时间戳校验。
- 对账广播在实时事件和快照重同步路径核对当前任务与 open attention，按共享效果策略向项目管理员（`merge_approvers`）列出适用命令。已知合并后的检查阶段（`verify_merge`、`close_issue`）在满足上述条件时提供 `/resume` 回查。通知按挂起效果标注阶段。原因缺失时回退到 attention 提示文本并去掉旧版命令后缀。渲染前脱敏配置凭据及常见密码、Bearer、令牌，再压成有长度上限的单行。冲突和未确认结果保留诊断，不提供重试指令。
- 修改类动作响应的任务 ID / 仓库与绑定不一致时视为不可信结果：不据此发确认，按未能确认处理。

> **短审批词精确匹配规则（防误伤）**：将消息去掉 `@Bot`、首尾空白与中英文标点并转小写后，**整句完全等于**以下集合之一才算批准合并：`{"/approve", "/merge", "approve", "merge", "lgtm", "ok", "批准", "合并", "同意合并", "可以合并", "通过"}`。问句形式（如「合并？」「approve?」）是提问，只走只读分诊，绝不作为审批词；凡带有额外描述或修改要求的句子，一律按修改意见走返工，绝不误合并。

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
