# 独立版对话与渠道接入

[Server 渠道层](../connector)负责 Web、飞书、会话与材料存储、绑定和工单对话。独立的 `clickvibe-intake` 只运行建单前的讨论、草稿、意图核验和语义查重。启动方法见[运行手册](../../README.md)。关闭 Intake 后，Web 暂时无法讨论和建单，仍可收发已有工单的开发消息和操作审批。

Server 将未绑定的讨论通过 `POST /v1/discuss` 发给 Intake。双方用独立的 `CV_INTAKE_TOKEN` 做 Bearer 鉴权。每轮分配一个临时标识，Intake 通过 Server 的 `/api/v1/intake/` 接口列项目、查询指定项目工单、读取目标分支和本会话的材料、用草稿的 `request_id` 创建 Issue。Server 在返回建单结果前保存绑定。确认响应丢失后，再次确认相同版本会返回原工单。建单后的消息不经过 Intake。

讨论模型由 `intake.json` 的 `model` 配置。执行 Lead 使用 Runner 的 `models.lead`，领取后依据 Issue 开工。私聊内容、历史草稿和附件原件不会自动交给 Team。

### 每次模型调用的永久留证

每次实际模型调用（讨论、草稿授权核实、开工意愿核实、确认前查重）都在响应前写入调用者的本地耐久 spool，再通过 Server 私有归档接口按原会话保存：原始输入输出、工具调用与结果、所读材料的引用与原件 digest、可取得的原生会话原件、用量、判断结果、失败阶段与脱敏原因，并关联触发消息、草稿版本和实际 Issue。留证是内建行为，没有关闭、抽样或绕过配置；归档暂不可用时讨论照常返回，本地保留原件并在重启或下一次请求时补送，补送只重发已捕获的记录与附件，不重跑模型或重复建单。

- 调用目录无法创建、已被占用或原始输入未能持久化时直接失败，不启动模型；输出持久化暂不可写时保留完整待恢复记录，恢复后补写归档。已有调用目录的重试只会回放本地留证，不会启动第二次模型。
- 支持 Codex、Claude Code、Pi 的原生会话白名单采集；旧 `intake.json` 中的 `--ephemeral`、`--no-session-persistence`、`--no-session`（含 `=true`）在启动前自动移除，无需人工改配置，显式 `=false` 与 `--` 之后的参数保持不变。
- 私有 CLI 状态目录位于调用 spool 内，原生会话字节复制并持久化后才删除；进程在调用或归档中途退出时，下次启动从同一 spool 打捞已写出的原件并如实标记中断阶段与缺失。
- `data_dir` 为可选配置，指定 Intake 状态根目录；省略时使用当前用户的配置目录（如 `~/.config/clickvibe-intake` 或 macOS `Application Support/clickvibe-intake`），旧配置无需改动。

### 进程间接口

Intake 的 `POST /v1/discuss` 只接受 Server 发起的单轮讨论或草稿确认。Server 的回调接口在 `/api/v1/intake/` 下，除了 Bearer 还要携带本轮的 `X-Intake-Scope`。本轮结束后标识失效，错误响应不回传服务端原始诊断。

| 方法 | 相对路径 | 用途 |
| --- | --- | --- |
| GET | `projects` | 只列项目名称 |
| GET | `items`、`item` | 查询本轮项目的工单列表或单张工单 |
| POST | `source` | 首次打开目标分支快照，后续按同一提交查文件、搜索或读取 |
| GET | `material` | 只按当前会话已有的附件 ID 返回原件 |
| POST | `create` | 使用项目、标题、正文、`request_id` 建单，成功后由 Server 保存绑定 |
| POST | `archive` | 写入本次模型调用留证记录（Bearer + 持久化归档凭证/本轮 scope） |
| POST | `archive/attachment` | 按会话归档原生会话等原件字节，返回 digest 与大小 |
| GET | `archive/records`、`archive/attachment` | 仅在原会话权限内回读归档记录和原件 |

## Web / API

独立版由 Server 验证 Web 管理员的 Basic 凭据。飞书入口独立核对事件令牌与用户白名单。Runner 的令牌不能进入 Web Console。

主要端点默认接收 `application/json`，带文件的会话消息使用 `multipart/form-data`。

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/api/projects` | 项目列表与 `model_enabled` |
| GET | `/api/items?project=` | 工单列表 |
| GET | `/api/issues/discussion?project=…&issue=…` | 当前工单、Issue 评论和本会话的状态通知，附件仅原会话可见 |
| GET | `/api/conversations` / `/api/conversations/{id}` | 本人会话列表 / 详情 |
| POST | `/api/conversations/talk` | 发送消息，可带图片、文件或引用。需求会话用 `conversation_id`，开发对话用 `project` 和 `issue` |
| GET | `/api/conversations/{id}/materials/{mid}` | 本人会话中的附件。图片可内联查看，追加 `?download=1` 下载原件 |
| POST | `/api/conversations/confirm` | 确认草稿（`ack` 勾选相似单，或 `reuse` 沿用已有单） |
| POST | `/api/actions` | `reply` / `partial` / `approve`（需与当前候选一致的 `head`）/ `pause` / `resume` / `cancel` |
| GET | `/api/logs`、`/api/logs/export`、`/api/posts` | 日志、NDJSON 导出、留言板 |
| POST | `/feishu/webhook` | 飞书事件（自行校验 verification token） |

## 模型

模型读取 Markdown 格式的会话、项目和 Issue 契约。自然语言回复只用于讨论，即使回复中出现“已创建”或 JSON，也不能触发写入。用户要求预览时，可用 `cv_draft` 展示草稿，任何后续修改都会让旧版失效。模型关闭后仍可查看工单和讨论，经需求会话用户明确授权后仍可建单和查询。

用户明确要求开始时，`cv_create_issue` 提交商定的标题和正文。Intake 单独用当前提出人的本轮原话核对开工意愿，核对时不提供项目、历史、提案和仓库读取工具。仅当这次调用明确使用 `cv_authorize_issue` 才进入原有建单流程。出现相似工单时先让用户选择。普通开工不需要再确认一次。自然语言判断仍有误判可能。发送者、项目、查重和写入权限由程序核实。

会话标识用来续聊。建单请求有独立的重试标识，保存后才提交。只有 GitHub 或 GitSocial 实际创建后才有 Issue 编号。

### 项目代码

`cv_files` 按路径查文件，`cv_search` 按文本查找，`cv_read` 从指定行读取。只读项目中的已提交普通文件。模型不能传入仓库地址、项目名或版本。单次输出最多 16 KiB，读取的单个文件最多 2 MiB。工具范围和模型 CLI 自带的文件或命令权限分开设置。

每轮讨论首次查询代码时，同步项目 `base` 分支的最新提交。本轮后续查询都读取同一提交。同步失败会返回错误，不会改读部署版本、工作区或上一轮的代码。

例如，可将 `model` 设为以下命令。

```json
["codex", "-c", "features.shell_tool=false", "-c", "features.unified_exec=false", "exec", "--skip-git-repo-check", "--sandbox", "read-only", "-"]
```

## 输入内容

- 选择项目后可发文字、附件或两者一起发。手工填写的材料引用须同时提供名称与地址（仓库路径或 URL）。
- 日常消息返回自然语言。请求预览或查到疑似重复时可返回草稿和候选。建单成功后返回实际工单编号和可用链接。
- 外部引用只作为文本传给模型。原件和生成物在 Server 的 connector 数据目录保存，消息记录只存元数据。附件不会随建单自动发布到 GitHub。

### 图片和文件

Web 可以选择多个文件、拖放文件或粘贴截图。上传时 `payload` 是原会话请求的 JSON 字符串，`files` 可重复。每次含引用最多 10 项，文件总计最多 50 MiB。返回的 `attachments` 及会话历史包含文件名、类型、大小和会话内链接。PNG、JPEG、GIF、WebP 可在网页中放大，HTML 等其他文件仅供下载。

飞书群首次 @ 机器人，可发图文消息。随后由原提出人在同一话题发送图片或文件，单条消息最多 10 件、文件总计 20 MiB。机器人需具备接收消息、读取消息资源、上传图片与文件及回复的权限。服务将媒体索引与事件一并入队，下载成功才进入讨论。图片和文件逐件上传并回复到原话题，发送结果不明时提示核对，不自动重复发送。

`cv_material` 从当前会话按 ID 读取图片或 UTF-8 文本，文本最多返回前 64 KiB。其他二进制文件可原样收发。通过 `cv_attach` 可直接回传原件，也可生成 Markdown、纯文本、净化后的离线 HTML 和 PNG 示意图或标注图。文字正文不会触发附件发送。生成的文本文件源内容最多 512 KiB。PNG 标注复用原来的框选渲染器，接受 1 到 20 个归一化标注框。

## 飞书最小设置

```json
{
  "feishu": {
    "app_id": "cli_示例",
    "app_secret": "<占位符，勿填真实值>",
    "verification_token": "<占位符，勿填真实值>",
    "project": "demo",
    "allowed_users": ["ou_示例", "ou_示例审批人"],
    "approvers": ["ou_示例审批人"]
  }
}
```

字段含义见 [config.go](../connector/config.go)；任一字段出现即视为启用，缺项在启动时报错。注意：**审批人必须同时出现在 `allowed_users` 中**，否则 Webhook 会先按白名单拒绝，`approvers` 永远不会生效。

草稿版本、确认记录与事件去重（event_id / message_id）持久化在Server 的 `data_dir/connector/connector-state.json`，长连接按群和项目分目录。旧的 `intake-state.json` 不迁移。

Webhook 仅在消息和去重键都写入后才确认接收。服务重启会恢复尚未处理的消息。已开始执行的消息可能已经产生外部效果，遇到异常退出时先核对项目状态。

## 建单前后如何对话

在飞书群里首次 @ 机器人，原提出人可以在同一话题继续聊。建单后，这个话题跟随工单。私聊也会继续当前工单。Web 建单后收起需求输入框，在对应的工单详情里继续开发对话。其他渠道建的工单也可以在 Web 打开。

### 消息分发与通知

按会话关联到的项目和 Issue 分发。同一个飞书群可同时有多个不同阶段的话题。未关联 Issue 时由可选的 Intake Agent 讨论，建单后结束。已关联 Issue 时，有活跃 Team 就交给当前 Lead，包括进度询问。没有活跃 Team 就由 Server 用已有状态和事实回复，普通文字不触发操作。需要操作时走飞书卡片或 Web Console 的明确入口。

Server 在建单成功、Team 确认启动和本次执行结束时向原会话发固定通知。未启动不报开工，热升级不重报，Team 交回不等于 Issue 完成。Web 工单对话自动刷新。飞书使用话题回复，操作卡片依赖应用订阅 `card.action.trigger`。

批准、恢复执行和提交补充要求共用同一套飞书反馈。通过身份、话题和去重校验后，原卡片立即显示处理进度并移除按钮。Server 随后按实际结果[更新原消息](https://open.feishu.cn/document/server-docs/im-v1/message-card/patch)，不会改写话题首条消息。若批准时检查还没结束，卡片先显示等待检查，Server 核实交付结果后再更新。只有原卡片更新未获确认时才在原话题用文字告知结果，不会重做工单操作。需要再次操作时，先在原话题查询当前状态或打开 Web Console。

### 当前的公开范围与会话隔离

建单前的对话不会公开。建单后，飞书和 Web 的开发对话按原话写入 Issue 评论，有工单访问权的人都能看到。附件仅原会话本人可见。沿用他人的工单可以讨论，不能替原提出人操作。未配置模型也能从工单页直接回复 Lead，暂停或批准请使用相应按钮。

- 预览时由模型按语义指出可能重复的开放工单，Intake 用 Server 的工单列表校验候选。用户说清要沿用还是另建后，模型用 `cv_use_draft` 请求操作。系统自行关联草稿版本。确认时如开放工单内容已变化，先重新查重。
- 恢复、补充要求和批准通过飞书卡片或 Web 按钮提交，操作前核对工单和当前状态。批准要核实当前候选版本，飞书还要核对审批人。Lead 和 Server 的回复不授予任何权限。
- Lead 在下一轮看到新要求。运行中的 Worker 不会因单纯追加要求被终止。交付时若仍有未传给 Lead 的新要求，Server 保留已有任务分支，交回开发处理。
