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
- **绑定话题交互**：等待答复时，普通文字（含问句）和 `/reply <答复>` 都提交到当前开放待办。其他阶段按精确指令和审批词处理，普通文字收到阶段提示与可用指令。批准、恢复、收尾和取消受权限、消息形态和阶段约束。旧配置的 `front_desk_report_dirs` 已弃用，保留解析兼容。
- **话题内取消**：排队或等待依赖时，`/cancel` 只提供进展提示，自然语言仍可查询任务。对账阶段由项目管理员使用有效的 attention ID 和版本执行取消，Daemon 核对未收尾的执行进程。
- **发送幂等 outbox**：事件驱动的飞书通知走 outbox 表 + 稳定语义键 + 客户端生成 UUID；超过 **55 分钟** 未确认自动 park，绝不重复刷屏。parked 的条目不阻塞其他话题的投递。
- **工作时段注意力汇总（可选，默认关闭）**：按顶层可选 `attention_reminder` 策略，在每个触发窗口内只读扫描各 route 对应 daemon 的未关闭 open attention，仅当存在超过最小滞留时长的阻塞任务时，在该 route 的群会话发送 **一张** Schema 2.0 汇总卡片（含任务标识、人工阶段、滞留时长、同仓库安全 GitHub Issue/PR 双链接、恒展示的下游 `waiting_deps` 阻塞计数、独立的部分可见性告知与溢出计数、收尾指路行；无任何变更指令，无空日报）。详见下文 [工作时段注意力汇总](#工作时段注意力汇总attention_reminder)。
- **群注意力看板（可选，默认关闭）**：按 route 可选 `attention_dashboard` 开关，为每个启用的 bot/群维护 **一张** 常驻 Schema 2.0 看板卡片：只在存在待人工介入任务（needs_input / ready_to_merge / reconcile）时创建并置顶，之后原地更新；全部解决后显示绿色空态，超出飞书编辑窗口时安全换卡。详见下文 [群注意力看板](#群注意力看板attention_dashboard)。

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

先升级并启动各仓库所属的 Daemon。此版本的 Bridge 需要 Daemon 提供仓库配置读取接口 `GET /api/v1/repos/{owner}/{repo}/config`，以及任务列表、详情和 SSE 任务对象中的 `default_base_branch`。升级时从已部署的 `feishu-bridge.json` 删除 `routes[].base_branch`，保留各路由的 `gh_config_dir`。在 Daemon 中维护仓库的 `base_branch`，Intake 读取包含运行时覆盖的生效值。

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

## 查询受保护路径审批证据

受保护路径审批卡片和纯文本通知在审查摘要前列出匹配路径，保留文件名中的可见空格。特殊字符以字面转义形式展示。若完整列表超出通知预算，通知会给出省略数量以及查询命令。

在该审批的绑定话题中发送 `/approval-paths <revision>`，再按回复中给出的续页命令查看全部证据。续页参数是从 1 开始的文件序号，超长文件名会分段，并附加字面文本的续读偏移量。查询仅适用于当前开放的审批，仍可在 `github_comment_feedback` 关闭时使用。审批结束后，可请 Daemon 操作者按原审批 revision 从 Control API 取回 JSON。旧审批若只保存了截断的提示，会标明列表可能不完整。

## 工作时段注意力汇总（attention_reminder）

`attention_reminder` 是可选的顶层配置。省略、设为 `null` 或保持 `enabled: false` 都会关闭汇总，旧配置可直接使用。下面的对象展示启用方式和各调度字段的默认值。将该字段加入现有配置。

```json
{
  "attention_reminder": {
    "enabled": true,
    "timezone": "Asia/Shanghai",
    "workdays": [1, 2, 3, 4, 5],
    "window_start": "09:00",
    "window_end": "19:00",
    "trigger_times": ["10:00", "16:00"],
    "min_age_minutes": 60
  }
}
```

| 字段 | 默认值与约束 |
| --- | --- |
| `enabled` | 默认 `false`。关闭时忽略其他字段的调度值。 |
| `timezone` | 启用时必填。使用 IANA 时区名称，例如 `Asia/Shanghai` 或 `UTC`。 |
| `workdays` | 省略或为空时使用周一至周五。ISO 编号从周一的 1 到周日的 7，不得重复。 |
| `window_start` / `window_end` | 默认 `09:00` 和 `19:00`。使用本地 `HH:MM`，同一天内起点须早于终点。 |
| `trigger_times` | 省略或为空时使用 `["10:00", "16:00"]`。接受 1 到 48 个本地 `HH:MM`，重复时刻合并。触发时刻须在工作窗口内，包含起点，排除终点。 |
| `min_age_minutes` | 省略或为 0 时使用 60。有效正值为 1 到 5,256,000。滞留时长从仍开放的 `attention.CreatedAt` 起算。 |

启用时，汇总阶段在启动后立即检查一次，之后每 30 秒检查。每个触发窗口从该触发时刻开始，到下一个触发时刻或当天的 `window_end` 结束，终点不含在内。非工作日、第一个触发之前和窗口之外均为静默时段。只有达到滞留阈值的任务才会进入汇总。

春季跳时后，如果第一个实际存在的本地分钟仍属于某个触发窗口，该窗口即可派发。完全被跳过的窗口保持静默。秋季重复的本地时段共用同一个窗口身份，由本地日期和触发时刻确定。

- **派发**。每个 bot、群、仓库和窗口组合最多派发一份非空汇总。派发前写入 SQLite claim，并在 HTTP POST 前再次确认仍在该窗口。飞书明确拒收卡片时，允许在同一窗口内以独立 UUID 尝试一次文本回退。每种格式使用确定性的 Feishu UUID。claim 写入后，限流、结果不明或进程中断都会结束该窗口的派发尝试。
- **只读扫描**。各节点并行读取任务快照，各 route 独立核对所属节点的明细。明细读取有请求超时、60 秒总时限和 200 项上限。daemon 失败会记录单行脱敏日志。部分节点不可见时，下游数量按可见节点统计。任务明细不完整时另行标注。
- **展示与提及**。每行包含任务编号、人工阶段、滞留时长、可用的 GitHub Issue 和同仓 PR 链接，以及直接依赖该任务的不同 `waiting_deps` 任务数，含 0。跨仓任务按快照中的规范 `DependsOn` 键匹配。审批项提及 route 的合法审批人。其他项提及匹配当前 bot、群、仓库及已绑定的任务和节点的 requester，缺少有效 requester 时按项使用审批人。两种格式都按预算整行取舍，遗漏的任务或提及人数单独标注。处理请进入对应任务话题。
- **数据库兼容性**。SQLite schema v2 增量创建 `digest_claims`。升级前自动生成数据库快照。旧版二进制会拒绝打开较新的 schema。

## 群注意力看板（attention_dashboard）

`attention_dashboard` 是可选的 per-route 布尔开关，默认 `false`，旧配置可直接使用。为某个 route 启用后，桥接进程为该 bot/群组合维护恰好一张常驻看板卡片：

```json
{
  "routes": [
    {
      "bot": "main-bot",
      "chat_id": "oc_clickvibe_group_id",
      "repo": "ai-daming/clickvibe",
      "attention_dashboard": true
    }
  ]
}
```

- **触发与节流**。启动快照、SSE resync、`task.updated`、`attention.changed` 事件通过一个容量为一的非阻塞信号唤醒监督下的串行刷新循环（run 进度、心跳等无关帧不触发）；信号在去抖窗口（约 2 秒）内合并，刷新进行期间到达的信号保留到下一轮。刷新并行读取已配置节点的快照以统计下游阻塞，同时向 route 所属节点核对未关闭的 attention（与定时汇总共用 #242 的快照/明细原语，无最短滞留门槛、无提及、无绑定读取），仅列出 `needs_input` / `ready_to_merge` / `reconcile` 三种开放状态。
- **只建一张卡，只对可行动工作建卡**。群内没有看板卡且存在待介入任务时才创建（稳定 UUID）；创建成功后用官方 [Pin 接口](https://open.feishu.cn/document/server-docs/im-v1/pin/create)（`POST /open-apis/im/v1/pins`，body 为 `message_id`）尽力置顶一次。任务全部解决后更新为绿色空态，新任务出现后更新为橙色。飞书明确确认旧消息已消失或已进入安全换卡流程时，才会创建替换卡片。
- **展示内容**。每行为稳定 Issue 标识、人工阶段、固定中文安全原因（needs_input/ready_to_merge 为固定文案；reconcile 优先显示受信任的 `pending_effect` 枚举映射标签，如「核对原因：待确认合并结果」，原始 SHA/prompt 永不上卡）、精确的直接 `waiting_deps` 下游阻塞任务数与最多若干个有序依赖标识（超出行内「等 N 个」披露）、同仓库且经严格校验的 GitHub Issue/PR 双链接。卡片正文不含时间戳、不含提及、不含任何私有字段；行数与卡片组件数受飞书上限约束，溢出以「另有 N 项未展示」显式披露。
- **派发安全**。创建、更新、置顶和取消置顶都在传输准备完成后持久记录派发状态。关停时中断读取和去抖，停止接纳新的写请求，已通过持久化派发门的请求可在关停宽限期内完成，并记录回执或隔离原因。飞书以有效的 HTTP 200 响应明确拒绝创建或 PATCH 所用的凭证（业务码 `99991663` 或 `99991671`）时，桥接释放该次派发记录并清除对应的缓存令牌，将重试留给独立的后续刷新，例如凭证恢复后的启动刷新。
- **隔离核对**。创建结果未知时跨重启隔离，由人工核对。PATCH 结果未知时，桥接通过[读取单条消息接口](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/im-v1/message/get)请求 `card_msg_content_type=user_card_content`，并为该路由每隔约 30 秒安排一次只读核对，最多五次。启动时也会核对遗留记录。只有远端内容与待写内容一致，或 GET 确认指定旧消息已删除，才会解除隔离。GET 的 HTTP 400 业务码 `230110` 或成功响应中该消息的 `deleted: true` 均可确认删除。读到旧内容或 GET 失败时维持隔离。如需人工恢复，请由有权限的群管理员在群设置允许时撤回警告中指定的看板，再重启桥接以核实该消息确已消失。
- **换卡**。根据[官方 PATCH 错误码](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/im-v1/message/patch)，结构有效的 HTTP 400 / `230011`（撤回）或 `230110`（删除）可直接换卡。HTTP 400 / `230031` 表示发送已超过 14 天编辑窗口。桥接会记录换卡状态，如果旧卡的 Pin 已发送且未明确拒绝，就对旧消息调用一次[取消 Pin 接口](https://open.feishu.cn/document/server-docs/im-v1/pin/delete)（`DELETE /open-apis/im/v1/pins/:message_id`）。确认取消后再建卡，并保留聊天中的旧消息。旧 Pin 从未派发或已被明确拒绝时，可以直接换卡。若取消结果不明、受权限限制或回执未能入库，桥接暂停换卡，后续刷新仅核对该消息是否消失。管理员可撤回警告中指定的旧看板，再等待下次刷新或重启桥接。通用 403/404/429/5xx、鉴权失败、畸形回执和超时均不构成换卡依据。
- **置顶一次性**。置顶持久标记（pending → pinning）同样在传输层 after-prep 门内提交；一旦离开 pending（含崩溃遗留的 pinning）绝不再试同一置顶。置顶失败（含无权限）只记录单行脱敏警告，卡片仍可正常 PATCH。崩溃发生在回执之后、置顶之前时，pin_state 仍为 pending，下一个刷新会补做这唯一一次置顶。
- **读失败恢复与展示上限**。快照或必需明细读取失败时保留上一张已确认视图，仅对受影响的路由约每 30 秒重新读取，恢复后再用当前视图决定是否更新。每轮按稳定标识核对最多 200 个候选任务。超出的候选数在卡片中单独提示；仍有未核对候选时保留橙色提示。卡片大小造成的展示溢出另行计数。渲染指纹未变化时跳过 PATCH。
- **数据库兼容**。schema 仍为 v2；看板表 `dashboard_cards` 随 baseSchema 增量创建（`CREATE TABLE IF NOT EXISTS`），旧版二进制打开不受影响；已盖章 v2 的存量库由启用看板的 worker 在启动时调用幂等的 `EnsureDashboardSchema` 补建，不触碰任何既有行。
- **权限**。卡片创建/更新沿用现有 `im:message`、`im:message:send_as_bot` 发送权限；更新卡片也可使用 `im:message:update`。置顶和取消置顶支持 `im:message`、`im:message:send_as_bot`、`im:message.pins:write_only` 中任一权限，并受群设置限制。PATCH 隔离核对使用 [读取单条消息接口](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/im-v1/message/get)，需要 `im:message:readonly` 或 `im:message`。

### 本地 QA

从 `apps/feishu-bridge` 运行以下命令，从离线测试导出实际生成的 Schema 2.0 卡片内容到 Git 之外的目录。

```sh
digest_qa_dir=$(mktemp -d)
CLICKVIBE_DIGEST_EXPORT_DIR="$digest_qa_dir" go test -count=1 -v ./internal/feishu -run '^TestDigestCardQAExport$'
python3 -m json.tool "$digest_qa_dir/attention-digest-card.schema2.json"
```

看板卡片的对应导出（`blocked.json` 为被飞书明确拒收的建卡请求实际内容，`empty.json` 为绿色空态 PATCH 实际内容；均为离线测试中的假数据）：

```sh
dash_qa_dir=$(mktemp -d)
CLICKVIBE_DASHBOARD_EXPORT_DIR="$dash_qa_dir" go test -count=1 -v ./internal/app -run '^TestDashboardCardQAExport$'
python3 -m json.tool "$dash_qa_dir/blocked.json"
python3 -m json.tool "$dash_qa_dir/empty.json"
```
