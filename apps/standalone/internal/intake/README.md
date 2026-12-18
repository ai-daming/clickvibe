# intake

Web 控制台、飞书长连接和 Webhook 共用同一个对话引擎。提出人可以先问现状，讨论实现和取舍，随时修订范围。明确说可以开工后，Server 才通过 `protocol.Desk` 提交 Issue。确认开工与批准合并分别处理。

## Web / API

独立版由 Server 验证 Web 管理员的 Basic 凭据。飞书入口独立核对事件令牌与用户白名单。Worker 的令牌不能进入 Web Console。

主要端点（请求体均为 `application/json`，拒绝多余尾部内容）：

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/api/projects` | 项目列表与 `model_enabled` |
| GET | `/api/items?project=` | 工单列表 |
| GET | `/api/conversations` / `/api/conversations/{id}` | 本人会话列表 / 详情 |
| POST | `/api/conversations/talk` | 发送一条需求消息 |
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

- 消息：项目 + 正文，可附附件引用；每条附件必须**同时**提供名称与可核实地址（仓库路径或 URL），缺一即 400。
- 日常消息返回自然语言。请求预览或查到疑似重复时可返回草稿和候选。建单成功后返回实际工单编号和可用链接。
- 附件内容不会被自动下载或转发原文，仅作为引用随对话传递。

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
