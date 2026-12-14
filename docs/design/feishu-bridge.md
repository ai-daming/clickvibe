# 组件 3：`apps/feishu-bridge`（飞书需求入口与人机反馈桥接）详细设计

> **文档定位**：组件 3 的独立详细设计规格书（总纲见 [architecture-and-daemon-design.md](../architecture-and-daemon-design.md)，组件 2 见 [daemon.md](daemon.md)）。  
> **核心场景**：面向非技术协作者（如 `1b-coach/mr-1b` 团队）的完整飞书交互闭环——**在飞书群里聊天/发截图提需求 → 自动建 GitHub Issue → 驱动 `apps/daemon` 无人值守改代码 → 精简汇报进展、追问、返工与审批合并（或 `auto-if-green` 自动合并交付）**，全程无需接触 GitHub 或命令行。  
> **实施原则**：本文档已将飞书长连接、图文附件、防连发抢答、防重复建话题、审批防误伤、断线重放防刷屏等**实战必踩坑**全部定死为硬规格，Coding Agent 必须严格按规格落地，不得自行猜测或省略。

---

## 1. 定位与解耦边界

`apps/feishu-bridge` 是一个**独立运行的 Go 单二进制服务**，同时承担两个角色，且对 `apps/daemon` **零代码侵入、零共享数据库**：

1. **上游需求入口（Feishu → Daemon Intake）**
   - 群内 `@Bot` 开话题，可继续补充文字、图文混排、截图和文件。Bridge 转发消息和可信送达回执，在原话题呈现 [Daemon Intake](intake.md) 的澄清、确认、恢复状态和 Issue 链接。
   - Daemon 托管授权、模型调用、仓库读取、查重和建单。Bridge 保存 GitHub Issue 与原话题的绑定，沿用既有任务发现及通知机制。
2. **下游反馈与审批通路（Daemon SSE ↔ 飞书话题）**：
   - 订阅一个或多个 `apps/daemon` 节点的 `GET /api/v1/events/stream`（`Last-Event-ID` 断点续传）；
   - 按 `quiet / compact(默认) / verbose` 三档通知模式将进展推回对应飞书话题（**1 Issue = 1 话题**），并将群成员在话题内的回复翻译为 Daemon Control API 调用（`/reply`、`/steer`、`/actions/*`）。

```mermaid
flowchart LR
  User["飞书群成员 (含非技术人员)"] <-->|"WebSocket 长连接 (无需公网域名)"| Bridge["apps/feishu-bridge (Go 单二进制)"]
  Bridge <-->|"HTTP Intake、Control API 与 SSE"| Daemon["apps/daemon (N 台节点)"]
  Daemon -->|"授权后查重、创建 Issue"| GH["GitHub Issues"]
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
│   ├── intake/                  # 单话题串行与防抖、轻量业务澄清、授权后只读总结、查重与幂等建单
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
  "web_console_base_url": "",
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
      "gh_config_dir": "/etc/clickvibe/gh-1b",
      "notify_mode": "compact",
      "allow_intake": true,
      "merge_approvers": ["ou_your_open_id"]
    },
    {
      "bot": "main-bot",
      "chat_id": "oc_clickvibe_group_id",
      "repo": "ai-daming/clickvibe",
      "gh_config_dir": "/etc/clickvibe/gh-default",
      "notify_mode": "compact",
      "allow_intake": true,
      "merge_approvers": ["ou_your_open_id"]
    }
  ]
}
```

**`intake_agent` 后端选择（issue #358，可选 Codex）**：
- `backend` 缺省为 `pi`，`model` 缺省 `zai/glm-5.3-flash`：现有 Pi 默认全部保持不变；只有显式 `"backend": "codex"` 才启用 Codex 后端，其他取值启动即报错。
- `model` 语义随后端而变：`pi` 用带服务商前缀的模型 ID；`codex` 填显式的 Codex 模型名，缺省解析为哨兵值 `default`（由 Codex CLI 自选默认模型），绝不继承 Pi 的模型或其服务商密钥。
- `timeout_seconds`、`work_cache_dir` 与 `fetch_min_interval_seconds`（含只读仓库缓存与节流抓取）由两个后端共用，运行规格见第 6.6 节。
- 启用 `codex` 时，在桥接服务环境配置 OpenAI API 密钥 `OPENAI_API_KEY`（缺省时读取 `CODEX_API_KEY`）。Bridge 将密钥写入本轮私有的 `auth.json`（0600），由 CLI 内置 OpenAI provider 使用。CLI 环境仅包含私有目录、`PATH` 和可选的 `SSL_CERT_FILE`/`SSL_CERT_DIR`。

> **节点自动路由**：启动时向 `daemons` 中每个节点拉取 `GET /api/v1/node/info`，建立 `repo → daemon_node` 映射（大小写不敏感），支持跨多台服务器统一接入同一个飞书 Bot。

可选的 `web_console_base_url` 指向群成员可访问的 Web Console。Console 部署在站点根路径，配置使用绝对 HTTP(S) 源地址，可指定端口并加末尾的 `/`，例如 `https://console.example.com` 或 `http://console.example.com:8080/`。配置拒绝部署路径前缀、用户信息、查询参数和片段。执行卡片用已绑定的任务 ID 构造 `/tasks/:id?tab=logs` 链接，移动端打开日志标签，桌面端沿用三列布局。配置为空或旧快照缺少有效任务 ID 时省略日志按钮。

Feishu Bridge 内置 `clickvibe-grill` 和 [产品 Issue 契约](../issue-contract.md)，分别用于阶段 1 的轻量澄清和阶段 2 的业务草稿整理。可选的 `skills_dir` 支持分别覆盖 `clickvibe-grill/SKILL.md` 和 `issue-contract.md`，缺省资产使用内置版本。配置目录不可读，或提供的覆盖资产缺失、不可读或无效时，启动报错。Pi 后端使用 `--no-skills`，以只读方式处理需求素材；Codex 后端把同样的内置协议文本直接嵌入提示，并以私有 HOME/CODEX_HOME 与生成配置启动 CLI，绝不读取操作者自己的 Codex 配置、鉴权或指令档案（详见第 6.6 节）。收到有效授权和草稿后，Bridge 负责校验、查重和渲染，由 Go 执行 GitHub 建单和回读。

---

## 4. 三档通知模式（默认 `compact` 精简模式）

| 通知事件 | `quiet`（安静） | **`compact`（精简 · 默认）** | `verbose`（详细） |
|---|---|---|---|
| 新 Issue 领单开始（建话题） | 不发 | **发 1 条短消息**（建立话题 + Issue 链接） | 发（建立话题 + Issue 链接） |
| 开发、独立审查与合并进度 | 不发 | 在原话题更新当前进度卡片，人工处理后恢复执行时发新卡 | 同样更新进度卡片；无卡片时兼容旧版无时间戳的聚合汇报 |
| 独立 Review 打回 & 自动热修 | 不发 | 不发（自动修好不打扰） | 发简短摘要 |
| `needs_input`（需人工追问） | **发** | **发**（@提出人，说人话提问） | **发** |
| `ready_to_merge`（PR 就绪待批） | **发** | **发**（人话改动摘要 + PR 链接 + 提示可回「批准」或直接提修改意见；部分交付时抬头先写明合并后不关闭来源 Issue、本轮未交付的验收事项见 PR 描述，并列出人同意本轮不要求的验收证据） | **发** |
| `merged`（已合并交付） | **发** | **发**（1 句话交付确认 + PR 链接；兼容 `auto-if-green` 自动合并；部分交付时改为「PR 已合并，本轮为部分交付：源 Issue 保持打开，剩余事项见 PR 描述；如需开始下一轮，请回复 /continue。」，不说需求完成；下一轮经 `merged → queued → running` 重新进入执行，漏看 `queued` 帧时 `merged → running/reviewing` 同样算开始） | **发** |
| `reconcile_required`（异常核对） | **发** | **发**（@话题中发起该需求的人） | **发** |
| 外部失败自动等待（`queued` + `external_wait` 覆盖层，issue #455） | 不发（无卡片无知会） | **不发新消息**：原进度卡片保持打开并原位 PATCH，顶部摘要行显示「自动等待中：<脱敏原因> · 第 N 次 · 下次 HH:MM（北京时间）」；根消息表情保持执行中 `StatusInFlight`，不用 `ERROR`，不产生 @ 待办 | 同 compact |

**外部失败自动等待的展示与知会（issue #455）**：Daemon 持有任务与等待的事实（§5.1 的 `external_wait` 覆盖层），Bridge 只负责呈现与投递。

- **停泊与恢复都走原卡**。停泊事件（`task.updated` 携带覆盖层）原位 PATCH 原打开的执行卡：卡片不关闭（`Finished=false`），顶部摘要行（`wait_summary`/`wait_since`/`wait_episode` 随卡片快照持久化）承载等待事实，时间线、Worker 行与合并阶段上下文（#382）原样保留；停泊自合并交付阶段时追加一条「合并交付阶段等待外部恢复」步骤，与普通「排队等待」可区分。#455 明确要求原进度卡保持打开：即使卡下方已出现新的可见话题消息，停泊补丁仍留在原卡锚点原位更新（该补丁是任务自身生命周期的进度，不是跳到会话上方的新活动；#417 的卡下可见规则继续约束其余全部更新）。再次停泊、重试提前（`retry_now` 推进 `next_attempt_at`）都原位更新同一张卡的摘要行。领单恢复（覆盖层消失、回到活跃阶段）时原卡继续原位更新，时间线追加一条「已自动恢复，等待 X 分钟」（X 自覆盖层的 `first_failed_at` 起算），不另发消息；普通 queued→running 的生命周期起点消息在自动恢复转移上不触发（卡内已宣告）。已冻结的卡（此前 pauses 关闭）不受影响：等待仍以新的 resume 锚点开新卡，绝不重绘历史（#417）。
- **自动恢复的判定只用可信证据，且每期恰好一条恢复线**。判定依据是同一任务卡片快照中持久化的停泊观察；终态（`merged`/`cancelled`）、`reconcile`、以及仍停泊的 retry-now 帧（覆盖层仍在、仅修订号推进）都不判为恢复；迟于已应用修订号的旧帧被丢弃。卡片快照携带停泊期的精确 episode 身份（RFC3339Nano 的 `first_failed_at`）：同一 episode 内的重试、再次停泊与再次领单不再重复「已自动恢复」时间线行——重复尝试由停泊摘要的「第 N 次」如实区分；真正的新 episode（身份不同）恢复时重新宣告。终态与人工交接收口时清除全部等待簿记，终态与旧格式卡片（无等待字段）永不出现恢复文字。
- **满 1 小时知会一次（对 #440 方向的明示例外）**。同一等待期累计满 1 小时，Daemon 产出一条 `task.wait_notice`；Bridge 在原话题发一条**不 @ 任何人**的文字，含 Issue 编号、已等待时长、已尝试次数、下次尝试时间和「不需要操作，恢复后自动继续」。#440 确定「进度用卡片、需要人行动才发文字」；本知会是文字但不要求任何行动，属于产品确定的例外，在本单写明，不改 #440。约定在活跃尝试进行中时 `next_attempt_at` 缺省，文案如实写「当前尝试进行中，暂无计划时间」，绝不发明下次触发时刻。
- **知会按 episode 身份双重把关**。投递身份为 `wait-notice:<issue_key>:<节点>:<task_id>:<first_failed_at 的 UnixNano>`（节点与全精度时间戳进入键空间：同一等待期的重放、重连、重启收敛为一次发送；新等待期或另一节点重新知会）。行载荷持久化该身份（`wait_notice` 日志），并在两个边界与 Daemon 的权威证据比对：入队时与首次出站发送前。权威证据是任务详情的只读投影 `external_wait_episode`——`{}` 表示当前无等待期，`{first_failed_at}` 表示存在（含活跃尝试进行中），对象缺省表示旧版 Daemon。身份不一致或已结束（含 `merged`/`cancelled`/`reconcile` 终态、活跃状态下无等待期）的行在入队时即被抑制；滞留在 outbox 中跨过已确认恢复的行在首次发送前被静默完结，绝不发送。读失败是未决证据：入队侧照常落行（持久行及其发送前闸门负责把关，绝不因此扣住 SSE 游标），发送前闸门保持 pending 由既有重试期限停车，两种读失败都不放行发送。旧版 Daemon 的降级边界：终态与停泊覆盖层身份可安全比对；活跃尝试与已恢复不可区分，知会可能补发一次（如实披露的兼容限制）。两类等待文字（一小时知会与人工处理类组通知）各自持有持久单次派发检查点（`wait_notice_dispatching` 标记，发送前一个事务内认领）：同一 UUID 只是去重保证、不是副作用缺失的证明，因此结果不明（响应丢失、 torn、超时）或带先前检查点的重启/重放一律本地停车（status=parked，行与日志保留检查点与单行脱敏原因，供运营核对），绝不二次远端写；确定性拒绝同样是确定性结果，同样停车并如实记录拒绝状态码。文字发送端单次 POST 无内部重试；停车不影响其余 outbox 行种类，也不阻塞 Daemon 侧恢复。
- **需要人工处理类按原因组合一次**。`task.wait_needs_human`（组创建）与 `task.wait_needs_human_members`（成员变化携带全量名单）按组落一份持久状态。组哈希是对原因的 SHA、跨 Daemon 节点相同，而 SSE 事件号是节点本地计数——持久状态键与全部投递键因此都按 `节点 × 组 × 创建事件 × 路由` 限定：`wait-group:<节点>:<组>:<创建事件>:<bot>:<chat>`，重叠的节点本地事件号不会串线，路由只能看到自己节点的任务。每组每个绑定路由恰好一条通知，文本写明修什么的白话原因与受影响任务（仅本路由绑定的任务，按 Issue 号列出），并 @ 本路由配置的合并审批人（他们对该路由任务有处置权）；无审批人配置时降级为无 @ 的通知。组状态带单调事件锚（最近处理的节点本地事件号）：迟于锚的重放或乱序事件完全惰性——乱序的旧创建不回退成员、乱序的旧解散不解散活组、也绝不重新派发通知；新解散静默完结从未派发的行并删除组状态，同组之后真实重建按新事件重新通知一次。未派发的通知行在成员变化时按全量名单重渲染（先落库后发送、首次派发前才允许改写，路由列固定原话题不变）；已派发的纯文本无法编辑——后续加入/离开不再改写已送达消息，也不重发第二条（Feishu 编辑限制，明示）。持久化含义：ee0e3f8a 候选（未发布）建库的旧形状行没有节点作用域与事件锚，升级后按新键视为未知组、旧行不再读取（未发布候选无生产库，不做迁移）。
- **通知 I/O 失败不阻塞 Daemon 恢复**。知会与人工通知都走既有 `outbox` 停车/对账规则，投递失败或结果不明只保留记录，绝不影响任务自身的等待与自动恢复。

**防刷屏与消息限流硬规则**：
- 单条飞书文本严格截断在 **≤ 3500 字符**（超长尾部附 GitHub Issue/PR 链接）；
- 进度卡片在顶部显示 Worker 编号、最近动作及北京时间。可展开的时间线用 🧑‍✈️ Lead、🛠️ Worker 和 🔍 Review 标记动作，最多保留最近 16 组有效动作，连续重复动作合并为时段与次数。`rg`、`grep`、`ls`、`find` 等文件查找动作显示搜索命令与参数，较长命令会截断。模型提供公开分析摘要或进度说明时，会显示在时间线里。卡片在 `needs_input`、`ready_to_merge`、`reconcile`、`merged` 或 `cancelled` 中结束后即冻结（issue #417）：首次关闭活跃卡的更新照常写入，之后的迟到 Worker/用量事件、生命周期变化与重放不再改写旧卡，用量与运行证据只进本地检查点；等待答复、待合并或核对期间的后台 Worker 动作也不再回写已关闭的卡。答复补充问题、人工核对后恢复、待合并时要求返工或批准后，任务重新进入活跃阶段会在原话题发一张新卡。新卡展示仍在运行的 Worker 和恢复后的进度，此前的执行记录保留在上一张卡里；
- 已绑定任务的人工答复事件可带 `human_reply`。Bridge 校验所属节点、话题绑定和任务版本后，带已接受答复的排队恢复不再改写已关闭的卡，而是原话题发一张新卡：新卡携带渠道标签与脱敏、单行化、最多 120 字符的摘要，排队阶段显示「等待调度」，随后的 running/reviewing 更新原位改写这张新卡（issue #417）。Bridge 在折叠和截断前遮蔽历史元数据中的显式私钥赋值及 PEM 私钥块，发送前也过滤已有执行卡快照的显示字段。缺少可用摘要时沿用「已收到回复，继续执行」。卡片在场且接管状态汇报时，接受答复的重复成功文本不再另发（动作的持久完成记录保留，重放不重发），安静路由、纯讨论转达、拒绝与不确定结果仍按原文案投递。飞书明确拒收回复卡的建卡请求时（确定性的 HTTP 400/403/404 或已知卡片拒绝码），同一事务内完成两件事：被拒行保留原键与载荷、无回执地标记为已完结（sent 状态本身即阻断再次派发，载荷留作核查证据），并派生一行幂等纯文本兜底（独立确定性投递身份 `execution-fallback:<原键>`，位于执行卡投影键空间之外，绝不挤占较新的 running/reviewing/终态投影，也不复用被拒建卡的 UUID），先选定折叠来源（同一锚点/任务下已排队的最新生命周期快照，无则用被拒行自身快照），再按来源阶段在所有路径上推导措辞——排队、执行中与终态各有明确文案；答复确认仅在显式凭据（被拒行或折叠快照带回复标记）时出现，终态不再误报已收到答复；被拒锚点已死、其后备行原本只能静默完结；首次派发前折叠是让该状态可见的途径之一，转换事务内按索引范围（仅本锚点 update 键段、任务一致）重新校验最新行，期间新到的行中止本次转换、下一轮以更新状态重渲染，陈旧声明不会覆盖既有积压。转换先行落库使崩溃或重投既不重复发文本也不重试被拒建卡，也不 PATCH 冻结的旧卡；持久化失败时该行保持 pending，由重试期限停车兜底。转换提交之后、兜底文本首次派发之前入队的行，仍在首次派发边界按同样的作用域与一致性校验重渲染（先落库后发送）；无新到的适用生命周期行时，首次派发原样复用已暂存文本，绝不把已渲染文本再喂回渲染器（排队确认与答复摘要各恰好一份）。派发一旦开始文本即不可变——重试保持同一载荷与 UUID，不确定发送绝不改写。首次派发之后到同一死锚点/任务的终态与等待行（cancelled、merged 及 needs_input、ready_to_merge、reconcile 等关闭/等待状态；普通 running/reviewing/queued 进度行保持原静默完结契约）不再无回执消失：派发该行时按序判定——先读锚点自身的 `execution-fallback:<锚点>` 行作为拒绝链持久凭据，凭据识别同时校验任务与有效接收方/话题（仅凭缺失消息 ID 绝不推断拒收；异任务、异话题或异接收方行绝不折叠或落底，保持原静默契约，作用域仅限本锚点 update 键段）；初始兜底行仍为 pending（无论是否已尝试派发）时，闭包行保持 pending 不作决定——pending 不是送达凭据，其载荷仍可能被首次派发重渲染改写、其发送仍可能在途；出站按行序每轮先重试初始行，等待以其自身重试期限（停车）为界；初始行持久落定（已发送回执或停车处置）后再判定：持久载荷已等于该闭合同源渲染（即首次派发重渲染已把它折叠为最新来源）时，该状态已随那份文本可见一次，或随停车记录可恢复一次，行静默完结，不重发不落底；停车载荷仍只带旧状态时不吞闭包，闭包按自己的独立键落底；若同一键段存在更新的合格关闭/等待行，旧行让位静默完结，过时状态绝不落在较新状态之下，也绝不在已送达终态之后补发过时的排队文本；跨回合围栏（issue #417 评审 F5）：同一会话（首个锚点）更新回合的持久行——由结束该等待的已接受答复或恢复的执行开启——带着合格取代证据时永远排在该拒绝链遗留等待/闭包之上，两处边界用同一有界键段读（`<firstAnchor>/resume/` 范围内、键形恰为回合建卡、任务空白兼容、有效接收方/话题按实际投递路由经 thread_bindings 归并后比较，心跳与检查点行从不算回合，绝不全表扫描、绝不做逐行 SQL JSON 提取）判定：合格取代证据只有两种——回合建卡行带真实飞书回执（确认送达），或建卡被确定性拒收且其匹配的持久兑底行（`execution-fallback:<回合键>`、归档快照锚定同一回合）已对较新状态负责；仅仅 pending（含停车 pending）的回合、以及无回执且无兑底的 sent 空完结（普通进度建卡走静默拒绝契约）都不是证据，较新的 pending 回合也绝不遮蔽较旧的已确认回合（范围内任一合格行即计数）；暂存边界只对合格证据静默让位（该回合的回执或兑底文本必然排在派生行之上），回合仅是入队或尚未落定时绝不抹去仍然有效的等待——闭包照常持久落底，保留其原有恢复路径；派发边界在首次发送前与每次重试前重判：合格证据在场时暂存文本以无回执完结（不改 UUID 与载荷，绝不把未证实的回合发送当作已确认），否则保持派发资格——pending 回合在场时行序仍使该文本先于回合落底，时序正确，回合最终只有失败而无可见或可恢复替代时等待照常送达；围栏游标取闭包/文本自身回合建卡行的 id，而非闭包行或判定行自身 id，闭包行入队前开启的回合（SSE 事件顺序）、暂存决定与派生行插入之间入队的回合（SSE 竞态）及旧版本二进制暂存的存量行同样被围栏；围栏任何读失败（锚点探测、证据走查、完结写入）一律保持 pending 不发送并记单行有界脱敏的持久原因，绝不放行未被决定的发送，下一轮确定性重判；外任务、异话题或无路由（无绑定且无收件方）的回合不是本会话的排序证据，不围栏；否则在同一事务内完成该行的无回执完结，并原子派生一行幂等底部文本（独立稳定身份 `execution-fallback:<该行键>`，insert-or-hit，每个后续终态各一枚稳定 UUID，绝不复用该行原 UUID），使闭包恰好一次出现在话题底部；初始已发送文本永不改写，旧卡零 PATCH；派生落库失败时闭包行保持 pending，下一轮确定性重试（insert-or-hit 保证重投/重启不重复）；重新轮询与重启无需新元数据——凭据读取与折叠比对全部基于既有行键与持久载荷，历史存量兑底行行为不变。带回复或终态的锚点建卡才转换，普通进度建卡与普通 Intake/Attention 行为不变；结果不确定（5xx、连接中断）时保持既有 pending 与稳定 UUID 重试契约，绝不把不确定结果变成额外写入。静默路由继续按原规则投递；
- 话题时间线单调（issue #417）：卡片消息的位置由其首次投递确定，PATCH 回执不产生新时间线位置；当卡片下方出现更新的可见非进度话题消息（Lead 公开回复、Attention 卡、普通提示文本或用户答复）时，任何执行进度卡行都不再原位 PATCH 旧消息：普通进度检查点等待符合条件的进度（新卡继承已持久化快照，内容不丢）；终态关闭快照与已接受的排队答复在首次领取事务内原子替换为幂等的底部卡片创建（同一行身份派生键，重试不会重复建卡），终态状态与答复无需后续事件即可在对话下方可见；卡片仍在底部时，首次关闭快照照常原位 PATCH。仅用量刷新只落检查点，不改写被覆盖的卡。证据来自 Bridge 自己投递或收件的消息：outbox 完成时与入站收件时落库的 `topic_messages`，按 bot/chat/话题别名作用域，静默未投递行、表情、检查点与 PATCH 回执不入表；只有执行卡的锚点创建持卡位，普通 Intake 卡创建视为可见消息。每行在本地观察时刻之外可携带可比较的服务器创建事实（issue #417 review）：入站行记录规范化的飞书 CreateTime，执行卡锚点行记录建卡回执响应中的 create_time；两者齐备时按服务器时刻定序（同毫秒按保守方向计入卡下），且该定序与观察先后无关——迟到的回调不能为服务器早已创建的消息冻结卡片，服务器晚于卡片创建的消息也不会因先于完成被记录而漏判；首次建卡失败后成功重试恢复的卡不会被本地尝试时刻误判，重试回执经稳定 UUID 返回的原始服务器时刻保证真实卡下对话仍被识别。观察顺序（时间线 id）仍决定无服务器事实的行：outbox 投递行按投递顺序、仅本地收件时刻的入站行另受首次派发尝试下界约束。缺失任一服务器事实时（旧数据、回执未含时间戳、事件无 CreateTime）保留既有下界：已投递锚点以首次派发尝试时刻为下界，此后观察到的可见消息一律视为卡下；投递尝试之前已观察的消息视为卡上——此方向不可证明时保守不原位 PATCH，代价是偶发的底部新卡。无法观察的消息：Bridge 停机期间进入话题、未配置会话、飞书未推送的消息均无凭据，这部分时间线缺口无法补齐。所有探查走别名覆盖索引的点查或有界范围（EXPLAIN 断言无表扫描、无逐行 JSON 提取）。无新消息介入时，45 秒心跳合并与冷却完全保持现状，包括仅用量刷新；
- 已有活跃执行卡的任务按单任务至少间隔 **45 秒**合并普通 `run.progress` 并原位更新（卡片下方有新可见话题消息时改为发新卡，见上条）。协调器定时提交突发后的最后一批变化，即使没有后续帧。Lead、Worker 和 Reviewer 的运行耗时取开始时间到最近观察时间，或使用有效的 `elapsed_ms`；最近活跃时间取 Daemon 事件时间并显示为北京时间。仅有活跃证据时保留上一条可读动作。静默、重复或更早的观察不会触发心跳。没有事件时间的帧无法更新最近活跃时间；
- Bridge 重启后从已持久化的执行快照继续。SSE 重同步跳过 `run.started` 时，现有活跃卡可以用新进度帧的事件序号、时间与执行单元身份补认该回合。遇到已结束、已被新回合取代或早于保留边界的执行记录时，忽略对应的迟到帧。进程中断时，尚未提交到 outbox 的内存合并批次可能丢失，下一条有效观察可继续刷新；
- 同一任务的两次心跳 PATCH 调度至少间隔 **45 秒**，从已有出站记录的调度时间计算，恢复后换卡也沿用此间隔；卡片下方出现新的可见话题消息时，合并中的心跳突发改为发新卡，间隔与冷却不变（issue #417）。冷却期间，未调度的心跳留在 outbox，只有最新快照可继续调度。生命周期和终态更新可以立即发送。已调度的心跳不会重放，明确的飞书限流拒绝也计入冷却；
- 开始、完成和阶段转换及时更新。任务离开活跃阶段后停止心跳；已有的人机交互和恢复卡保持原投递方式。心跳只更新同一任务和阶段的现有卡片。已有卡片时，`verbose` 的普通进度随卡片合并。飞书的 PATCH 继续采用单次调度和持久化确认记录；结果不明确时保留待核对记录，后续最新快照仍可更新同一条消息；
- 所有发送走 `outbox` 表按语义幂等键（如 `notify:<issue_key>:<state>:<attention_id>`）去重；
- 收到 Daemon SSE `resync` 时，拉取 `GET /api/v1/tasks` 快照并比对 `thread_bindings.last_notified_state`，**只对状态发生新跃迁的任务补发通知**，严禁重连时重刷历史旧任务。
- 每个绑定话题的根消息由 Bot 维护一枚状态表情：执行中为 `StatusInFlight`，等待人工输入（`needs_input` / `ready_to_merge`）为 `OneSecond`（等待），异常核对为 `ERROR`，已合并为 `DONE`，取消则移除 Bot 自有表情；`emoji_type` 取值以[官方表情列表](https://open.feishu.cn/document/server-docs/im-v1/message-reaction/emojis-introduce)为准。表情期望值仅本地落库，由独立的动态 reaction 投递循环幂等送达，与文本/进度卡的 `outbox` 发送互不阻塞；需求路由确认所用的静态 `OK` 表情不受影响。

任务通知直接从任务对象的 `default_base_branch` 判断是否突出显示目标分支。已绑定任务使用 `effective_base_branch`，未绑定任务使用 Issue 中声明的 `base_branch` 并保留待验证标记。任一分支缺失或无效时省略提示。渲染使用已有任务数据。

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
   - 是 → 开启新的 Intake 收集会话，在该消息下建话题并立即回执（见第 6.1 节）；
   - 否 → 直接忽略（绝不干扰群内正常闲聊）。

### 5.3 原子入站去重与话题时间线证据（issue #417）

入站回调（`onMessage`）在一次 SQLite 写事务（`Store.Change` → `AdmitInboundObserved`）内同时完成去重行插入和 `topic_messages` 时间线证据写入；规范化后的飞书服务端创建时间（CreateTime）与根/线程别名随行保留，两行共用同一个本地观测时刻。时间线写入失败会把整个准入回滚，回调在 SDK ACK 之前返回**带阶段名（`inbound admission before inbox ack`）、单行有界且脱敏**的原因（复用 `store.RootReactionPersistenceCause` 分类，原始驱动或触发器文本不外泄）；飞书对该事件的重投递随后原子地补齐两行。收件箱消费因此永远不会观察到"已准入但缺证据"的事件——旧执行卡片不会再 PATCH 到可见回复之上。

无根/线程别名的消息（无话题可比）沿用原准入行为：只写去重行，不写证据，也不引入新的失败面。两种去重身份（bot+event_id、bot+message_id）保持不变；同一 event_id 携带不同 message_id 的异常重投递不发明任何观测，也不重复准入。

**旧数据修复边界（仅限重投递驱动，无批量修复）**：对旧两步实现留下的"有去重行、无证据"缺口，只有当重投递事件与存储行在 bot、event_id、message_id 三者完全一致时才补写一次证据：本地观测时刻沿用原准入行的存储时刻（重投递时刻不是原收件证据），服务端创建时间取自重投递本身；已有观测一律不改写（first-write-wins），已完成事件只补证据、绝不重新入队或复活。无重投递的存量缺口不做批量回填、不改历史卡片、不动表结构、也不新增远端阶段；上游是否真的重投递不归本进程保证，未见过流量无修复承诺。

---

## 6. 飞书多轮需求收集与建单（Intake 详细规格）

新入口以 [Daemon Intake](intake.md) 和 [Control API](../contracts/daemon-api.openapi.yaml) 为准。切换后，旧会话、授权和草稿留在原处。旧话题不能继续建单。已有 Issue 的话题绑定继续承担执行通知。以下 Bridge 本地 Intake 细节用于理解旧版行为和核对历史写入。

### 6.1 开场回执、持续收集与防抖

- Intake 开启后立即在原话题发一条简短回执，告知可以用文字、截图或文件补充，原提出人补充完毕后可请 Bot 创建 Issue。回执不等待防抖、模型调用或仓库读取，按会话幂等投递，重复事件或重放不会多发。
- 原提出人和其他群成员可继续在该话题发送文字、截图和文件，无需再次 `@Bot`。同一话题的处理串行执行，按 `intake_debounce_ms`（默认 2500ms）合并连发的消息与附件，避免逐条抢答。

### 6.2 阶段 1：轻量业务澄清与建单授权

- 阶段 1 的 Intake 提示（两个后端共用同一提示构建）包含内置或配置覆盖的 Grill，用于理清问题、期望行为和业务范围。阶段约束由外层提示规定，Go 校验输出及授权。依据对话和可读附件，只有关键业务歧义才追问，每次一个简短问题。普通补充用 `supplement`，需要澄清含义时用 `unclear`，对「先等等」等暂停信号用 `hold`。完整 Issue 契约和结构化草稿进入阶段 2。
- 范围清楚时输出 `supplement`，用 `scope_restatement` 简要复述目标与已商定的排除范围，在 `reply` 中请原提出人明确确认建单。无需仓库快照也可依据对话与附件完成确认。
- `complete` 仅表示原提出人已明确授权建单。授权有两种情形。与本次请求相关的助手回复实际送达后，原提出人明确确认建单。范围确认按整条消息匹配，忽略首尾空白、大小写和既有句末标点。规范用语为「确认建单」，也支持「按刚才说的范围建 Issue」。原提出人也可在同一条消息说明需求并明确要求直接建单。开场收件回执本身、沉默、「先这样」或泛泛、过早的「继续」「好的」「ok」均不构成授权。
- 其他群成员可补充事实。原提出人的明确 `cancel` 才能结束收集并取消建单。预检待定时，`complete` 和 `cancel` 还须符合第 6.3 节的送达与时序要求。
- 直接建单指令含有明确的暂缓或否决时，继续收集需求并提示原提出人在准备好后核对范围。

### 6.3 已满足结论与预检待定保护

- 阶段 1 只有在诉求体现具体修改意图时，才可针对该改动进行只读核查并以确凿证据给出 `already_satisfied`。阶段 2 可根据只读核实的证据给出同一结论。相关代码的存在、含糊的诉求或缺少反例都不足以证明已满足。
- 回复用业务语言说明已覆盖的行为，并附实际打开核实的仓库相对路径和具体事实。基线分支的证据只说明该分支现状，线上是否发布或生效需有另外的证据。该结论不附草稿、建单或取消授权、查重选择，也不进入查重或建单。
- 结论进入预检待定后，以对应 Feishu 通知的已确认送达为准。只有能证明在实际送达之后发出并进入会话的原提出人消息，才可作为取消、继续建单或引用业务差异的依据。送达前已发出或排队的消息，以及待投递、停放或无法核实送达期间的消息，均不能用于这些决定。
- 原提出人看到结果后可明确取消。继续建单须由原提出人指出仍未覆盖的具体业务差异并明确授权。差异证据原样摘自本人在通知送达后、最迟与授权同时发出的消息。仅有确认、应答或泛泛的推进语句无法满足差异要求。
- 原通知停放时，仅对符合恢复条件的通知幂等安排一次有界的纯文本补发。补发也须有已确认送达的凭据。通知及恢复无法核实送达时保持待定。投递终止或证据超限时，停止自动处理并提供投递阶段和限长、脱敏的原因。投递终止且对应项已停放时，由管理员用 `--status` 核对 `parked_outbox` 中的对应项并将状态报告给维护人员。

### 6.4 阶段 2：授权后只读总结

- Intake 需要核对仓库或生成建单摘要时，向仓库所属 Daemon 读取生效配置（含运行时覆盖）。同一轮使用该默认分支准备快照，并仅在目标分支与它不同时写入 `Base Branch:`。读取失败或默认分支无效时停止本轮，先恢复 Daemon 仓库配置再继续。
- 获得有效授权后，才将已确认的业务范围、对话、可读附件及核实过的事实整理成 Issue 草稿。Intake 模型仅使用只读工具查看提供的素材。需要核对仓库时，使用目标基线分支的临时只读快照，按 `fetch_min_interval_seconds` 节流更新仓库缓存，调用结束后清理快照。按 `timeout_seconds` 限制执行时间。
- 草稿按 [产品 Issue 契约](../issue-contract.md) 的最小业务要求提炼背景与证据、目标与非目标、可验证的验收标准、直接依赖。准确转述截图和文件中与需求有关的界面、文案、报错或标注，便于下游在 GitHub 中理解。未读到的附件内容和未核实的事实按未知处理。
- 只有妨碍形成合格业务草稿的问题才需要返回话题追问。超时、格式错误或草稿不完整时，会话保持 `collecting`，保留对话和附件，提示当前阶段及限长、脱敏的原因。普通建单在摘要超时后，原提出人可发送一条与上次完全相同的新授权消息以重新生成摘要。摘要结果格式错误或校验失败后，原批次停止分析。原提出人可补充信息，等新的范围回复送达后再确认。预检待定时，补充内容须说明预检尚未覆盖的具体差异。补充需求或加入附件后，须按当前范围重新确认。取得合格草稿后才进入建单。
- 明确无架构影响时可写 `Architecture impact: none`，缺少依据时写 `unknown`。技术方案、模块锚点和适用的架构约束交由 Lead 补齐。项目启用 `require_spec` 时，建单后由 Daemon 独立分析 Spec；飞书 Bot 按实例及原话题续接补充和确认，不能按机器人的显示名称路由。

### 6.5 查重与幂等建单

- 校验通过后读取目标仓库近期 Open Issues（`gh issue list`）查重。高度重复时暂停，请原提出人明确选择「沿用已有 Issue #N」或「新建」。查重未完成时不建单。
- 新建前原子更新 `intakes.state = 'promoting'`，再调用 `gh issue create` 写入结构化 Issue，并保留飞书提出人署名。成功后在同一事务内标记 `promoted` 并保存 `thread_bindings(issue_key, thread_id, root_message_id)`，随后在话题回复 Issue 链接并调用 `POST /api/v1/discovery/scan`。
- 若超时或进程崩溃导致建单结果不明，进入 `promotion_unknown`，通知管理员通过 `--resolve-promotion` 核对，禁止自动重放创建。

### 6.6 可选 Codex 后端

`intake_agent.backend = "codex"` 用 `PATH` 中的 Codex CLI 执行阶段 1 澄清（6.2）、阶段 2 总结（6.4）与查重（6.5）的模型调用；两个后端共用 Go 的授权、结果校验和 `already_satisfied` 证据核查，以及同一组业务提示。Codex 提示补充「只可用 read/ls、文本附件按 `attachment:N` 标识、截图已作为图像提供」的工具说明。

**信任与版本锚定**：
- 在 Linux 部署中安装可信的 `codex-cli 0.174.0`。其动态工具协议和策略回读是版本约束。每轮在 5 秒以内执行 `codex --version`，只有确认版本匹配才启动会话。
- 会话通过 `codex app-server --listen stdio:// --strict-config`（stdin/stdout JSON-RPC）驱动；CLI 与进程组内后代在调用完成、失败或取消后清理。调用受 `timeout_seconds` 和调用者的 context 限制。

**私有运行环境（不加载操作者档案）**：
- 每次调用创建一次性私有临时目录，`HOME`、`CODEX_HOME`、`TMPDIR` 全部指向其中，调用结束整体删除；操作者自己的 `~/.codex` 配置、登录态与指令档案永不加载。
- CLI 配置由桥接生成（0600）：`approval_policy = "never"`；权限 profile `intake` 无继承，文件系统配置只含 `":root" = "none"`（CLI 策略回读为 `deny`），网络禁用；`web_search` 关闭；MCP、插件、子代理置空；shell/统一执行、图片查看、浏览器、记忆、更新检查与分析等全部关闭；`project_doc_max_bytes = 0` 且 `project_root_markers` 为空，快照目录注册为 `trust_level = "untrusted"`；鉴权凭据固定为私有目录内的文件存储。
- 握手即验证：`initialize` 必须确认 CLI 使用私有 HOME；`config/read` 与 `thread/start` 必须确认审批永不询问、`intake` profile 只含上述拒绝项、只读沙箱无网络访问、无任何附加指令来源。任一不符立即按静态原因失败。

**桥接供给的动态工具与素材边界**：
- 澄清与总结轮只暴露 `read` 和 `ls` 两个动态工具，由桥接代答：`read` 按快照相对路径或 `attachment:N` 附件标识返回 ≤ 64 KiB 的 UTF-8 文本（含 NUL 即拒绝）；`ls` 列出快照目录 ≤ 512 个条目。除此之外无 shell、无写入，读取仅限快照与选中的附件；每轮工具调用 ≤ 64 次，越界路径返回固定拒绝信息，意外工具请求或耗尽调用预算时终止当前轮。
- 选中的文本附件以 ≤ 64 KiB 的 UTF-8 文本进入素材；PNG/JPEG/GIF 截图先检查格式与预算，再验证可解码性后作为图像输入直接提供（单边最多 25000 像素，单张最多 2500 万像素，GIF 解码前按每帧至少 4096 像素累计检查同一像素预算，图像附件合计最多 20 MiB，文本与图像合计最多八个附件）；不支持格式、损坏、超预算、非 UTF-8 或不可读的附件一律跳过，并在提示中列名告知模型未看到其内容，不得编造。
- 查重轮运行在空临时范围内，完全不提供动态读取工具。

**进度与错误呈现**：
- 进度只有与 Pi 共用的三段固定提示（正在分析这条需求 / 正在只读查看仓库 / 正在整理回复），没有模型自述的分析摘要或进度文本。
- 所有失败都是带阶段名的单行静态原因（如 `codex summary: CLI did not confirm the read-only policy`），不含主机路径、CLI 原始输出或服务商细节；快照准备失败也保持静态边界，不透传文件系统诊断。
- 当前线程与轮次的 app-server 错误事件或失败终态报告结构化 HTTP 401 时，桥接记录固定的模型服务认证错误并立即清理 CLI 进程组。回环验证中，在 CLI 报告首个 401 后终止调用，将 HTTP Responses 请求从六次减至一次。诊断不包含服务商响应正文。澄清、已授权摘要和查重会在飞书提示需求方联系管理员检查 Codex 服务密钥。预检通知待送达时先等待送达，已送达时仍按预检差异和新的范围确认流程处理建单。

**快照与缓存复用**：
- Codex 复用 Pi 的仓库准备路径：同一 `work_cache_dir` 下的每仓库 bare 缓存、同一 `fetch_min_interval_seconds` 节流的 `git fetch`、同一安全归档展开与调用后快照清理；显式分支覆盖仍强制刷新，拉取失败时拒用旧缓存。Codex 将已确认无效或不存在的显式分支提示为分支更正；代理认证等快照读取故障保留阶段和有界脱敏原因。恢复后可重发需求；普通已授权的摘要可原样重发确认或建单指令以重试。CLI 非零退出仅附可用的数字状态和阶段原因。

**服务密钥与出站网络**：
- 部署需允许 CLI 访问 OpenAI 模型端点。会话工具的网络访问关闭。缺少服务 API 密钥时，Bridge 会返回该阶段的固定错误。

在 `apps/feishu-bridge` 运行验证。最后一条使用本机 CLI 和回环地址上的模拟 Responses 服务。

```sh
go vet ./...
race_tmp="$(mktemp -d /tmp/clickvibe-feishu-race.XXXXXX)"
TMPDIR="$race_tmp" go test -race -count=1 ./...
rmdir "$race_tmp"
CLICKVIBE_TEST_CODEX_BIN="$(command -v codex)" go test -count=1 -run '^TestCodexRealCLI(ReadPolicy|ProviderAuth)$' ./internal/intake
```

Go 1.27.4、Linux amd64 上，`go vet ./...` 与全量 race 测试通过（9 个包）。默认临时目录中的 race 测试执行缓慢，使用 `/tmp` 重跑后通过。CLI 实测确认，模型可读快照及选中的文本附件并收到截图图像。绝对路径越界和快照内指向外部的符号链接均被拒绝。快照内的 MCP 配置和 `AGENTS.md` 未启用，发给模型的工具列表无 shell、文件写入、网络或外部工具。回环服务只接收测试用 API 密钥。本验证覆盖实际 CLI 和本地策略，未调用线上模型或飞书服务。

---

## 7. 话题内全生命周期交互路由与审批防误伤

绑定话题在 Go 中按当前任务阶段和精确指令路由。收件箱最多并行处理八个普通话题，并为绑定任务的显式指令保留一个名额。同一话题按持久化顺序处理，根消息和话题 ID 共享该顺序。桥接读取已绑定的任务详情以判断阶段和待办。未绑定话题的需求收集及查重继续使用配置的 Intake 后端（Pi 或 Codex）。

| 任务阶段 | 可执行动作与其他文字的处理 |
|---|---|
| `running` / `reviewing` | `/steer <意见>` 转达给 Lead。其他文字收到阶段提示及可用指令。 |
| `needs_input` | 普通文字（含问句）和 `/reply <答复>` 均提交 `reply`，携带当前开放待办的 ID 和版本。普通文字保留原文，显式指令提取答复内容。待办缺失、关闭或与任务不匹配时，提示待办已失效。已知但不适用的指令收到确定性提示。 |
| `ready_to_merge` | `/reply <意见>` 提交返工。批准须由项目管理员发送精确短审批词，且消息时间不早于当前开放待办。讨论收到阶段提示及可用指令。 |
| `reconcile` | 项目管理员可按当前开放待办和挂起操作记录发送精确的恢复、收尾或取消指令。其他文字收到阶段提示，指令列表受发信人权限、待办和运行记录约束。 |
| `queued` / `waiting_deps`（无 `external_wait` 覆盖层） | 普通文字收到排队或等待依赖的阶段提示，不显示任何指令。`/cancel` 回复当前限制。 |
| `queued`（确认停泊：`external_wait` 覆盖层在场，issue #455） | 任意群成员的非指令文字提交一次「立即重试」（`retry_now`，按消息幂等键去重，重投不重发），并回复等待阶段反馈；带 @ 他人或附件不改变该语义（重试不是特权操作）。`/cancel` 仅接受精确字面量，且仅当 Daemon 任务详情带 `external_wait_episode` 标记（原子等待期守卫的能力信号）时对项目管理员（`merge_approvers`）可用：计划绑定停泊观察到的精确等待期身份（RFC3339Nano `wait_first_failed_at`）随计划日志保存，派发前核对同一身份仍在停泊，Daemon 原子要求同一等待期仍未领单——竞态领单（409）或新等待期（覆盖层身份不同）都以精确的阶段措辞拒绝且绝不落写；旧版 Daemon 无该标记时不做无守卫回退，按当前阶段如实解释并隐藏不可用指令。其他成员收到仅项目管理员可取消的提示。其余斜杠指令一律拒绝且不提供 `/resume`——等待自行恢复，无需指令。 |
| `merged`（带部分交付记录：`partial_delivery` 在场，issue #478） | 精确的 `/continue` 字面量（大小写不敏感，仅容忍首尾空白）开始同一 Issue 的下一轮：按消息幂等键走与其他动作相同的持久计划（重投与重放绝不产生第二个不同请求），成功后按返回快照的 `delivery_history` 回执「任务已重新排队，即将开始第 N 轮」并列出此前各轮 PR（该动作只让任务重新排队，轮次真正开始时另有开始通知）。Daemon 以 409 `continue_unavailable` 拒绝时，桥接限时回读任务，按当前阶段如实回答并以该阶段的有效指令收尾；回读失败保留限长脱敏原因。带 @ 他人或附件使其失效，其余文字收到终态提示（含 `/continue` 提示，不宣称需求已完成）。无 `partial_delivery` 的已合并任务保持终态提示，不接受任何指令。 |

**#245 AC2 的排队阶段取消边界**适用于无覆盖层的 `queued` 和 `waiting_deps`。这两个阶段的话题内 `/cancel` 只回复提示。现有 Control API 的无条件取消也可作用于刚被领走的任务，重复读取也无法消除状态检查与取消请求之间的竞态。对账阶段的取消仍须由项目管理员针对当前有效待办提交。停泊等待中的取消按上一表执行：授权沿用现有规则（项目管理员），并受 Daemon #454 的等待专属挂起操作限制约束（真正停泊中的任务即使带未确认远端操作也可取消，其余形状由 Daemon 拒绝并反馈阶段原因）。取消命令绑定停泊观察到的 `wait_first_failed_at` 等待期身份（入站详读 → 计划日志 → 派发前核对一路保持一致），与 Daemon 的原子守卫共同消除 GET-to-POST 领单竞态；恢复执行、新等待期与旧版 Daemon 三种形态都在本地精确拒绝，零远端写。

对账时，`/resume` 按待核对操作回查状态。对投递操作 `push:`、`create_pr:`、`update_pr_body:`，普通恢复及精确的 `/resume --confirm` 都要求可信消息时间。显式确认还须绑定当前任务版本与 attention 版本。合并核对中的 `/retry-merge` 仅接受精确命令（忽略首尾空白和大小写），以 `/resolve-unmerged` 提交；历史精确别名继续可用。该指令要求新鲜时间戳，仅适用于有效的 `merge:` 记录。已知合并后的 `verify_merge:` 和 `close_issue:` 走普通 `/resume`。待办必须匹配当前阶段，Daemon 在写入时核对未收尾的运行记录。

**部分交付后的下一轮（issue #478）**：合并确认与终态提示如实说明本轮为部分交付、来源 Issue 保持打开，并给出 `/continue`。`/continue` 被接受后，任务回到 `queued`，桥接随后按普通流程发出该轮的开始通知——通知标题标注「第 N 轮」（N = `delivery_history` 长度 + 1）并列出此前各轮 PR，使读者能区分继续轮与重复任务。带历史的任务的每轮通知（开始、合并、返工）使用按轮区分的 outbox 键，避免被第 1 轮已交付的同名键静默吞掉；无历史的任务的通知文本与键保持逐字节不变。Daemon 快照的 `delivery_history` 为可选字段，旧版 Daemon 省略时全部行为不变。

会话确认以 OK 表情标记已收件。Daemon 接受动作后，桥接通过话题 outbox 回执，仅在动作结果确认任务重新进入排队阶段后，尽力附上同节点槽位和队列信息。已尝试或发送历史不明的旧计划进入只读核对，当前格式且确认从未尝试的计划沿用不可变端点、请求体和幂等键。

主动对账通知和交互提示共用恢复策略。对账建议要求已知的运行记录均已结束。等待答复阶段的回复遭明确输入拒绝时，桥接限时复核任务、话题绑定和待办 ID 与版本。仅在同一待办仍开放时提示可发送修正后的 `/reply`。阶段变化、待办替换、无法验证或写入结果不明时，提示保留阶段与限长脱敏原因，省略命令。诊断中的历史命令会被移除或转写。写入结果不明时，原消息的交付重试只核对记录。

已接受的 Lead 公开答复使用原 Daemon 节点、任务和话题绑定投递。Bridge 冷启动或 SSE 游标过期时，用任务清单的游标作为边界，只读回已绑定任务的详情，包括期间进入 `cancelled` 或 `merged` 的任务。快照答复按接受时间检查话题建立时间，按节点、任务、决策 ID 写入已有 outbox，再推进 SSE 游标。实时事件与读回共用同一去重键。发送前复核节点、任务、仓库和原话题，失败或回执不明只保留投递记录。55 分钟窗口内沿用同一 Feishu UUID，过期后停发并保留行。答复投递无 Attention 写入。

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
| `wait_cause_groups` (issue #455) | `group_key (PK)`, `class`, `cause`, `members_json`, `creation_event`, `notice_keys_json`, `updated_at` | 需要人工处理原因组的本地状态：全量成员、首次通知事件身份（派生稳定投递键）与已派发路由键；成员变化在未派发前重渲染，解散后删除以便真实重建重新通知 |

---

## 9. 验收标准与 CI 要求（面向 Coding Agent）

1. **静态构建与 CI 覆盖**：
   - `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build ./cmd/clickvibe-feishu` 产出单个静态二进制；
   - 在 `.github/workflows/ci.yml` 新增 `apps-feishu-bridge` job，执行 `go vet ./...`、`go test -race -count=1 ./...` 与静态构建；
   - **默认单测严禁依赖宿主机真实飞书密钥、外部网络、`gh`、`pi` 或 `codex`**（使用本地 mock HTTP/SSE Server 与 `t.TempDir()` + `t.Setenv("PATH", ...)`）。
2. **核心功能离线集成测试必覆盖**：
   - **去重与防自回环**：重复 `event_id` 不重复处理；机器人自身 `open_id`/`sender_type=app` 直接忽略；`post` 图文混排能同时提取文字与下载全部图片。
   - **多轮 Intake 与授权**：开场回执先于模型调用且重放不重复，连发文字、截图和文件按话题合并。范围清楚时复述并请求明确授权。泛泛、过早的应答和其他成员的授权均无效。覆盖原提出人有效确认和单条明确直接建单两种路径。
   - **总结、预检与建单失败路径**：阶段 2 输出超时、格式错误或不完整时仍可收集并安全重试。覆盖待定预检的实际送达、停放和恢复时序。先写 `thread_bindings` 再调 `/discovery/scan`，随后到达的 SSE 不建重复话题。`promoting` 崩溃导致结果不明时进入 `promotion_unknown`。
   - **Codex 后端边界（启用时）**：CLI 版本不符、生成配置或握手回读不符、私有 HOME 不符均按带阶段名的静态原因失败；文本附件按 UTF-8 有界读取、PNG/JPEG/GIF 解码后作为图像输入、超预算或不可读附件在提示中列名跳过；查重轮无动态读取工具；进度仅三段固定提示。
   - **三档通知矩阵**：同一组 SSE 事件序列下，验证 `quiet` / `compact`（默认）/ `verbose` 发出的飞书消息完全符合第 4 节，且 `verbose` 节流生效、`resync` 不重刷旧状态。
   - **审批防误伤与权限**：`ready_to_merge` 下非管理员发「合并」被拒；管理员发「合并之前改一下标题」走修改意见打回 `running` 而非合并；管理员发「合并」触发 `approve_merge`；`running` 态回复转 `/steer`。
