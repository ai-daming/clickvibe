# 飞书机器人（`clickvibe-feishu`）开放平台配置与权限清单

> 本文记录 v1.x 设计，旧版源码路径相对于 [main 分支的 apps 目录](https://github.com/ai-daming/clickvibe/tree/main/apps)。

> 本文档列出 `feishu-bridge` 运行与运维所需的**全部飞书开放平台应用能力、权限（Scopes）、事件订阅与一键批量导入 JSON**，新建机器人或迁移新租户时直接照此核对即可。

---

## 一、应用能力（必开）

在飞书开放平台左侧 **添加应用能力** 中开启：
- **机器人**（Bot）

---

## 二、应用身份权限清单（Tenant / Bot Scopes）

在左侧 **权限管理 → 应用身份权限** 中开通以下权限：

| 权限 Scope | 级别 | 用途说明 | 对应接口 / 场景 |
|---|---|---|---|
| `im:message` | **必开** | 获取与发送单聊、群组消息的基础权限 | `POST /im/v1/messages`、`POST /im/v1/messages/{id}/reply` |
| `im:message:send_as_bot` | **必开** | 以机器人身份在群内发消息与话题回复 | 建话题、推送进展/追问/审批通知 |
| `im:message.group_msg` | **必开** | 获取群组中所有消息（含非 `@Bot` 消息） | 话题内多轮需求补充、答复追问、审批合并、Steering 插话（**漏开会收不到话题回复**） |
| `im:resource` | **必开** | 获取消息中的图片、文件资源 | `GET /im/v1/messages/{id}/resources/{key}` 下载群内截图与附件 |
| `im:message.reactions:write_only` | **必开** | 给消息添加/删除表情回复 | `POST /im/v1/messages/{id}/reactions`（收到 Steering/回复时点表情确认） |
| `im:chat:readonly` | **推荐** | 读取机器人所在群列表与群成员信息 | `GET /im/v1/chats`、`GET /im/v1/chats/{id}/members`（配置新项目群时自动查 `chat_id` 与审批人 `open_id`，免手工抓 ID） |

### 一键批量导入 JSON（直接粘贴到「权限管理 → 批量导入/导出权限」）

```json
{
  "scopes": {
    "tenant": [
      "im:chat:readonly",
      "im:message",
      "im:message.group_msg",
      "im:message.reactions:write_only",
      "im:message:send_as_bot",
      "im:resource"
    ],
    "user": []
  }
}
```

---

## 三、事件与回调配置（必配）

在左侧 **事件与回调** 中配置：

1. **订阅方式**：选择 **使用长连接接收事件**（WebSocket 模式，无需公网 IP / 域名 / Webhook）。
   > ⚠️ **注意**：飞书点击「保存」长连接时会实时检测线上客户端是否已连上。请先在目标服务器（如 `daming-ubuntu`）填好 `app_id` 和 `FEISHU_APP_SECRET` 并启动 `clickvibe-feishu.service`，再回来点击「保存」。
2. **添加事件**：搜索并订阅 **`im.message.receive_v1`**（接收消息 v2.0）。

---

## 四、发布与拉群检查清单

1. **凭证与基础信息**：记录 `App ID`（`cli_xxx`）与 `App Secret`（写入 `feishu-bridge.env` 的 `FEISHU_APP_SECRET`，权限 `0600`）；机器人 `open_id` 可通过 `GET /open-apis/bot/v3/info` 自动获取。
2. **版本管理与发布**：创建版本（如 `1.0.0`）并申请线上发布；**每次新增权限或修改事件订阅后，都必须重新发一个新版本才会生效**。
3. **拉群与绑定路由**：
   - 将机器人拉入目标项目群（支持多个项目共用同一个 Bot，1 个群对应 1 个 GitHub Repo）；
   - 通过 `GET /open-apis/im/v1/chats` 与 `/members` 获取群 `chat_id`（`oc_xxx`）和管理员 `open_id`（`ou_xxx`）；
   - 在 `feishu-bridge.json` 的 `routes` 与 `daemon.json` 的 `repos` 中配置相同的 `repo`。在 Daemon 中设置 `base_branch`，升级时删除 Bridge 配置中的 `routes[].base_branch`，保留 `gh_config_dir`。先启动支持仓库配置读取接口和任务 `default_base_branch` 字段的 Daemon，再启动 Bridge。
