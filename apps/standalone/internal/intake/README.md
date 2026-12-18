# intake

Web 控制台、飞书长连接和 Webhook 共用同一个对话引擎。提出人可以先问现状，讨论实现和取舍，随时修订范围。明确说可以开工后，Server 才通过 `protocol.Desk` 提交 Issue。确认开工与批准合并分别处理。

独立版讨论使用 Server 配置的 `intake.model`，每轮带入当前会话上下文。执行 Lead 使用 daemon 配置的 `models.lead`，领取后依据 Issue 开工。即使两个角色都用同一款 CLI，执行阶段也不会自动获得讨论原文或附件原件。

## Web / API

独立版由 Server 验证 Web 管理员的 Basic 凭据。飞书入口独立核对事件令牌与用户白名单。Worker 的令牌不能进入 Web Console。

主要端点默认接收 `application/json`，带文件的会话消息使用 `multipart/form-data`。

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/api/projects` | 项目列表与 `model_enabled` |
| GET | `/api/items?project=` | 工单列表 |
| GET | `/api/conversations` / `/api/conversations/{id}` | 本人会话列表 / 详情 |
| POST | `/api/conversations/talk` | 发送一条消息，可带图片、文件或引用 |
| GET | `/api/conversations/{id}/materials/{mid}` | 本人会话中的附件。图片可内联查看，追加 `?download=1` 下载原件 |
| POST | `/api/conversations/confirm` | 确认草稿（`ack` 勾选相似单，或 `reuse` 沿用已有单） |
| POST | `/api/issues` | 直接建单（模型关闭时仍可用） |
| POST | `/api/actions` | `reply` / `partial` / `approve`（需与当前候选一致的 `head`）/ `pause` / `resume` / `cancel` |
| GET | `/api/logs`、`/api/logs/export`、`/api/posts` | 日志、NDJSON 导出、留言板 |
| POST | `/feishu/webhook` | 飞书事件（自行校验 verification token） |

## 模型

模型读取 Markdown 格式的会话、项目和 Issue 契约。自然语言回复只用于讨论，即使回复中出现“已创建”或 JSON，也不能触发写入。用户要求预览时，可用 `cv_draft` 展示草稿，任何后续修改都会让旧版失效。模型关闭后仍可直接建单和查询。

用户明确要求开始时，`cv_create_issue` 提交商定的标题和正文。Server 单独用当前提出人的本轮原话核对开工意愿，核对时不提供项目、历史、提案和仓库读取工具。仅当这次调用明确使用 `cv_authorize_issue` 才进入原有建单流程。出现相似工单时先让用户选择。普通开工不需要再确认一次。自然语言判断仍有误判可能。发送者、项目、查重和写入权限由程序核实。

会话标识用来续聊。建单请求有独立的重试标识，保存后才提交。只有 GitHub 或 GitSocial 实际创建后才有 Issue 编号。

### 项目代码

`cv_files` 按路径查文件，`cv_search` 按文本查找，`cv_read` 从指定行读取。首次读取时固定本轮提交，只读项目中的已提交普通文件。模型不能传入仓库地址、项目名或版本。单次输出最多 16 KiB，读取的单个文件最多 2 MiB。工具范围和模型 CLI 自带的文件或命令权限分开设置。

默认看项目目标分支。一个仓库有多套应用，或实际部署的代码尚未合入目标分支时，可选配 `intake.sources`。例如在 `intake` 下设置 `"sources": {"demo": {"entry": "apps/console/index.html"}}`。同一项目条目可选 `revision`，指定本机项目 Git 已有的完整部署提交号。升级时同步更新该值，恢复跟随目标分支时移除它。此设置只影响讨论，任务的执行基线仍由项目的 `base` 决定。

例如，可将 `model` 设为以下命令。

```json
["codex", "-c", "features.shell_tool=false", "-c", "features.unified_exec=false", "exec", "--skip-git-repo-check", "--sandbox", "read-only", "-"]
```

## 输入内容

- 选择项目后可发文字、附件或两者一起发。手工填写的材料引用须同时提供名称与地址（仓库路径或 URL）。
- 日常消息返回自然语言。请求预览或查到疑似重复时可返回草稿和候选。建单成功后返回实际工单编号和可用链接。
- 外部引用只作为文本传给模型。原件和生成物在 Server 的 Intake 数据目录保存，消息记录只存元数据。附件不会随建单自动发布到 GitHub。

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

字段含义见 `config.go`；任一字段出现即视为启用，缺项在启动时报错。注意：**审批人必须同时出现在 `allowed_users` 中**，否则 Webhook 会先按白名单拒绝，`approvers` 永远不会生效。

草稿版本、确认记录与事件去重（event_id / message_id）持久化在服务器侧的 `intake-state.json`（`data_dir` 目录，原子写入）；Issue 的创建与操作全部经由 `protocol.Desk` 完成，本包自身从不直接写 Issue。

Webhook 仅在消息和去重键都写入后才确认接收。服务重启会恢复尚未处理的消息。已开始执行的消息可能已经产生外部效果，遇到异常退出时先核对项目状态。

## 群聊文本命令

群聊首次 @ 机器人，之后可在同一话题继续讨论并自然表达开工意愿。显式操作仍可使用以下命令。

- `确认 v1` / `确认新建 v1`：确认该版本草稿并新建 Issue
- `沿用 v1 <issue-id>`：确认时改为沿用已有相似 Issue
- `批准 <issue-id> <head>`：批准候选（head 需与当前候选一致）
