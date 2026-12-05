# clickvibe-feishu (apps/feishu-bridge)

ClickVibe 的飞书需求入口与人机反馈桥接：一个独立运行的 Go 单二进制服务，零 Python、零 CGO、单 SQLite 文件，对 `apps/daemon` 零代码侵入、零共享数据库。详细设计见 [docs/design/feishu-bridge.md](../../docs/design/feishu-bridge.md)。

## 功能

- **飞书 WebSocket 长连接接入**：使用飞书官方发布的能力，无需公网 IP/域名/Webhook。完整的飞书开放平台权限清单与一键批量导入 JSON 见 [docs/design/feishu-bot-setup.md](../../docs/design/feishu-bot-setup.md)（核心需开 `im.message.receive_v1` 长连接事件及 `im:message`、`im:message:send_as_bot`、`im:message.group_msg`、`im:resource`、`im:message.reactions:write_only`、`im:chat:readonly`）。
- **防自回环 / 防重放**：`sender_type == "app"` 与 Bot 自身 open_id 的消息直接丢弃；所有事件按 `event_id`/`message_id` 在底层 SQLite 表 **`inbound_events`** 中原子去重（状态查询/排障可直接查该表）。
- **收到回执**：群里 @点点，或在点点接手的需求、任务话题里发言，收到后会在原消息上加一个 `OK`。后续卡片和正文提供处理进度与答复。
- **多轮需求收集（Intake）**：群内 @Bot 开话题，文字 / 图文混排 / 截图 / 文件附件均支持；按话题串行 + 防抖合并，只读代码预研 + 截图转述，查重后幂等建 GitHub Issue。运行时默认 Pi 模型为 **`zai/glm-5.3-flash`**（`intake_agent.model`）。
- **需求处理进度**：Pi 开始查阅仓库或处理超过 20 秒时，点点在原话题发一张共享卡片。工具动作和思考摘要陆续更新到同一张卡，等待时显示用时。完成后自动收起处理过程，卡片正文显示最终回复或 Issue 链接。
- **绝不重复建单 / 绝不重复建话题**：建单前先落库 `promoting`；中断后转 `promotion_unknown` 等待人工核对；拿到 Issue 号后先写 `thread_bindings` 再唤醒 Daemon。
- **下游反馈通路**：订阅 Daemon SSE（`Last-Event-ID` 断点续传），按 quiet/compact/verbose 三档把进展推回话题，并把话题内回复翻译为 Daemon Control API（reply/steer/actions），短审批词精确匹配防误伤。
- **话题内只读前台助手**：绑定话题的自然语言消息先经只读模型分诊——提问直接回答，明确指令才落到 Daemon；已知指令的畸形/误置形式与问句形式绝不改写为动作，特权动作（批准/恢复/收尾/取消）要求发信人授权且消息不带 @他人/附件。分诊读取任务报告引用的本地文件默认关闭：按需配置顶层 `front_desk_report_dirs` 白名单目录（绝对路径或 `~/` 开头，禁止相对与穿越路径）后开启，目录外的文件永不读取。
- **话题内取消**：排队或等待依赖时，`/cancel` 只提供进展提示，自然语言仍可查询任务。对账阶段由项目管理员使用有效的 attention ID 和版本执行取消，Daemon 核对未收尾的执行进程。
- **发送幂等 outbox**：所有飞书发送走 outbox 表 + 稳定语义键 + 客户端生成 UUID；超过 **55 分钟** 未确认自动 park，绝不重复刷屏。parked 的条目不阻塞其他话题的投递。

## 运行环境

- **Go 1.27.4**，`CGO_ENABLED=0` 交叉编译为静态单二进制（amd64/arm64）；
- SQLite 为纯 Go 实现（`modernc.org/sqlite`，WAL 模式），数据库文件自动 `0600`，并以 flock 单实例互斥；
- `gh`（GitHub CLI）与 `pi`（编码代理 CLI）需在 PATH 中；每个 route 使用**独立隔离的 GitHub 配置目录**（`gh_config_dir`），桥接进程会剥离 `GH_TOKEN`/`GITHUB_TOKEN` 等通用凭据环境变量，只使用 route 自己的账号；
- Pi 进程环境为白名单制，透传默认 `zai` 的 **`ZAI_API_KEY`**、显式选择 `zai-coding-cn` 时使用的 **`ZAI_CODING_CN_API_KEY`**，以及专用授权目录 **`PI_CODING_AGENT_DIR`**。应用与 Daemon 的 token 永不转发给子进程；
- 密钥通过环境变量注入：配置中的 `*_env` 字段（如 `FEISHU_APP_SECRET`、`CLICKVIBE_DAEMON_TOKEN`）只在启动时读取，绝不写日志。

## 部署（systemd）

### 1. 服务账号与持久目录（首次部署，一次性）

```sh
# 专用服务用户（必须存在；systemd User= 不创建用户）
sudo useradd --system --home /var/lib/clickvibe --shell /usr/sbin/nologin clickvibe
sudo install -d -o clickvibe -g clickvibe -m 0750 /var/lib/clickvibe
```

### 2. 服务专属 GitHub 配置与 Pi 授权目录（每个 route 一份）

```sh
# 每个 route 的隔离 gh 配置目录（owner 可读即可；密钥由 gh 自己存放）
sudo install -d -o clickvibe -g clickvibe -m 0700 /etc/clickvibe/gh-1b /etc/clickvibe/gh-default
sudo -u clickvibe env GH_CONFIG_DIR=/etc/clickvibe/gh-1b gh auth login   # 按 route 登录

# Pi 专用授权目录：由 systemd 以 Environment=PI_CODING_AGENT_DIR 注入，
# 不覆盖 HOME。凭据由管理员以受保护方式预置到该目录（0700，属主 clickvibe）：
sudo install -d -o clickvibe -g clickvibe -m 0700 /var/lib/clickvibe/pi
# 例如（已安装的 pi 自带鉴权命令；--api-key 不带值时 CLI 会交互式提示输入，
# 不会出现在命令行或 shell 历史中，请勿在文档或脚本里携带真实密钥）：
#   sudo -u clickvibe env PI_CODING_AGENT_DIR=/var/lib/clickvibe/pi pi auth login zai --api-key
```

### 3. 二进制、配置与启动

```sh
# 交叉编译静态二进制（amd64/arm64）：始终从仓库根目录进入本模块目录执行，
# 使下方相对的 dist/ 与 deploy/ 安装命令保持一致
cd apps/feishu-bridge
./deploy/build-linux.sh
sudo install dist/clickvibe-feishu-linux-amd64 /usr/local/bin/clickvibe-feishu

# 配置：属主 root、组 clickvibe、640 —— 服务账号可读，其他用户不可见
sudo install -d /etc/clickvibe
sudo install -o root -g clickvibe -m 640 deploy/config.example.json /etc/clickvibe/feishu-bridge.json  # 按需修改
# 密钥放 /etc/clickvibe/feishu-bridge.env（EnvironmentFile），例如：
#   FEISHU_APP_SECRET=...
#   CLICKVIBE_DAEMON_TOKEN=...
#   ZAI_API_KEY=...             # 可选：也可通过 Pi 专用授权目录提供凭据

sudo install -m 644 deploy/clickvibe-feishu.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now clickvibe-feishu
journalctl -u clickvibe-feishu -f
```

服务单元设置 `WorkingDirectory=/var/lib/clickvibe`、`StateDirectory=clickvibe`，并以
`Environment=PI_CODING_AGENT_DIR=/var/lib/clickvibe/pi` 提供专用 Pi 授权路径；
`ProtectHome=true` 因此不会遮蔽所需的二进制或配置（Pi 不再读 HOME）。

## 运维 CLI

- **状态查询（服务运行中可用，只读、无锁、不读密钥）**：

  ```sh
  clickvibe-feishu --config /etc/clickvibe/feishu-bridge.json --status
  ```

  输出未知晋升（`promotion_unknown`）与已 park 的 outbox 条目（仅 ID 与元数据，不含 payload/text）。

- **人工核对后解决未知晋升（必须先停服务；写入模式受 flock 保护）**：

  ```sh
  # 确认 Issue 已创建（必须与原 intake 同仓库、原状态为 promotion_unknown、
  # Issue 号为正整数；其他仓库的 Issue 会被拒绝）：
  clickvibe-feishu --config ... --resolve-promotion <intake-id> --issue owner/repo#123
  # 原子提交：话题绑定 + 回执（含 https://github.com/owner/repo/123 可点链接）+ durable discovery scan

  # 或确认未创建、重新收集：
  clickvibe-feishu --config ... --resolve-promotion <intake-id> --reopen
  ```

- **晋升结果未知时的话题处理顺序**：某仓库出现 `promotion_unknown` 时，请先人工释放（--issue 或 --reopen）该仓库的未知晋升，再让该仓库接收新的无关话题通知；桥接会用该 intake 原始 bot/chat 路由提醒，不会误用新配置聊天的审批人。

## 开发

```sh
cd apps/feishu-bridge
go vet ./...
go test -race -count=1 ./...
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build ./cmd/clickvibe-feishu
```

本地离线测试（`go test`）只验证行为，不访问外部网络。
