# intake

Standalone 服务的收入口：Web 控制台（`console.html`）与飞书 Webhook 共享同一个对话引擎，把自然语言需求收敛为符合契约的 Issue，或直接建单。服务器保存会话与去重记录，Issue 经 `protocol.Desk` 落地，模型只能提议，不能直接创建。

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

配置 `model` 后，模型从标准输入接收可读的 Markdown，包含项目、契约、需求、历史和附件引用。追问直接用自然语言。信息充分时调用 `cv_draft`，提交标题和 Markdown 正文。工具只能提议，用户确认对应版本后才会建单。即使模型在回复里写出一份看似完整的 JSON，系统也只把它作为聊天内容。模型关闭时，直接建单与查询仍然可用。

例如，可将 `model` 设为以下命令。

```json
["codex", "exec", "--skip-git-repo-check", "--sandbox", "read-only", "-"]
```

## 输入内容

- 消息：项目 + 正文，可附附件引用；每条附件必须**同时**提供名称与可核实地址（仓库路径或 URL），缺一即 400。
- 输出：Issue 标题 + 契约格式正文（见 `issue-contract.md`），以及相似 Issue（duplicates）与确认记录（history）。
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

同一话题内（话题根决定会话）：

- `确认 v1` / `确认新建 v1`：确认该版本草稿并新建 Issue
- `沿用 v1 <issue-id>`：确认时改为沿用已有相似 Issue
- `批准 <issue-id> <head>`：批准候选（head 需与当前候选一致）
