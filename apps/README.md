# ClickVibe 独立运行版

[人工安装](../docs/install.zh-CN.md) / [Manual installation](../docs/install.md) · [Agent 安装](../docs/install-agent.zh-CN.md) / [Agent instructions](../docs/install-agent.md)

[统一架构](../docs/design/standalone.md) · [Issue 契约](../docs/issue-contract.md) · [团队命令协议](internal/team/README.md)

独立版支持在 macOS、Linux 和 Windows 11 x64 登录桌面上运行。`clickvibe-server` 内置 Web Console 和飞书接入，管理项目、授权和执行记录，不运行模型。可选的 `clickvibe-intake` 独立进程提供建单前的需求讨论。`clickvibe-runner` 主动领活并托管 Team，替换 Runner 主进程时，活跃 Team 可继续运行。Worker 指团队中负责写代码的 Agent。从 v1.22 起，同机和跨机 Runner 统一通过 HTTP 从 Server 领单、拉取 Git 对象、上传候选和归档执行记录。项目路径与 `data_dir` 由 Server 使用，每台 Runner 使用自己的 `runtime`。下文以本机回环部署为例，可用现有本地 Git 仓库开始。

## Windows 11 x64 原生构建与运行

请按[安装指南的 Windows 章节](../docs/install.zh-CN.md#windows)准备四个程序、Git 和 MXC，按[PowerShell 启动说明](../docs/install.zh-CN.md#windows-用-powershell)分别启动服务。混合运行见[跨机部署](../docs/install.zh-CN.md#跨机部署)。

备份前暂停领取，等任务完成、归档确认后停止各进程。用各自控制台的 Ctrl+C 停止 Runner 和 Server。备份、校验、恢复在独立窗口运行，恢复目标使用与源目录和备份目录分开的空目录。以下命令在安装指南中的 `cv-demo` 目录执行。

```powershell
.\bin\clickvibe-backup.exe backup -config .\server.json -dest D:\CVBackup
.\bin\clickvibe-backup.exe verify -dest D:\CVBackup
.\bin\clickvibe-backup.exe restore -dest D:\CVBackup -into C:\CVRestore
```

启动恢复副本前，将恢复配置中的 `data_dir` 和项目路径改到恢复目录。仅备份成功不足以释放本地原件，同卷、路径重叠或无法核实卷身份时应保留原件。试点范围见[第五阶段验收记录](../docs/design/windows-native-stage5-acceptance.zh-CN.md)。

## 跑一个本地项目

准备 Git 和已经可用的模型 CLI。模型调用会消耗对应账号的配额。从源码构建需要 Go（版本见 [go.mod](go.mod)）、[Node.js](../.node-version) 和 npm。使用预编译程序可省略构建步骤。下文按源码构建的 `dist/` 布局举例，按[安装指南](../docs/install.zh-CN.md)布置的程序在 `bin/` 下。服务运行在可信主机，模型和项目检查能执行本地代码。先使用独立的、已有初始提交且工作区干净的普通仓库。为仓库配置 Git 提交身份。数据、运行目录都放在项目之外。

```sh
cd apps
./build.sh
cp examples/server.json server.json
cp examples/runner.json runner.json
cp examples/intake.json intake.json
```

1. 编辑 [server.json 示例](examples/server.json)。设置绝对路径 `data_dir` 和 `projects[].path`，把 `base` 设为项目的目标分支，讨论和开发都跟随它。`intake` 指向可选的讨论服务，填 `url` 和 `timeout`（Server 等待 Intake 一轮回复的秒数）；不需要讨论时删除整个 `intake` 块。升级旧配置时请删除 `intake.sources` 和 `intake.model`，把 `intake.feishu` 移到顶层 `feishu`（`feishu_socket` 不变）；连接状态改存 `data_dir/connector/connector-state.json`，旧数据不自动迁移。把 `checks` 改为该项目的测试命令参数数组。示例只检查最近一次提交的格式，不能证明业务正确。示例使用 `manual: false`，省略该字段效果相同。未命中保护规则时，独立评审和必需检查通过后自动合入。要对全项目启用人工批准，设为 `manual: true`。
2. 编辑 [intake.json 示例](examples/intake.json)。`listen` 是 Intake 监听地址，需与 server.json 的 `intake.url` 一致；`server` 指回 Server 地址。`model` 是讨论使用的模型 CLI，每个参数独占数组一项；`model_timeout` 限制单次模型调用（秒，默认 90），应小于 `intake.timeout`。`transcribe` 是可选的语音转写后端命令行（数组每项一个参数）：配置后音频与录屏音轨的按段转写会作为有来源与覆盖的非可信材料进入讨论，与用户更正冲突时以更正为准；留空则保持无转写能力，语音内容以人工回听为准。只监听本机即可，无需对外开放端口。
3. 编辑 [runner.json 示例](examples/runner.json)。设置绝对路径 `runtime`，将 `server` 指向 Server 地址。可选的 `name` 用于区分运行态中的 Runner，默认使用主机名。Linux 需安装 bubblewrap（Ubuntu 使用 `sudo apt install bubblewrap`）并允许 Runner 用户运行 `/usr/bin/bwrap`，macOS 需有 `/usr/bin/sandbox-exec`。隔离不可用时执行失败。三个角色各自拥有可写的 Git 副本、临时目录和产物目录，主仓库与同伴副本只读。网络仍按项目授权使用。Codex 示例的 `--sandbox runner` 仅用于 Runner 配置，由 Runner 承担文件写隔离，不能直接用于 Codex CLI 或 Intake。原有 `read-only` 和 `workspace-write` 配置会继续叠加原生限制，不支持嵌套沙箱时需更新配置。在 `--sandbox runner` 配置下，Codex 会话自动改走 Codex App Server（`app-server --stdio`），支持运行中对活动轮的追加输入（turn/steer）；其他 Codex 配置或协议不可用时保持原有 `exec` 路径。也可以使用 Pi 或 Claude Code。每个参数独占数组一项。Agent 用自然语言沟通，派工、发信、读写留言板、交付和正式评审调用工具。自定义命令需要接入[团队工具](internal/team/README.md)。单纯打印文字或 JSON 无法请求操作。
4. Server 与 Runner 通过环境变量共享一个随机值 `CV_SERVER_TOKEN`；Server 与 Intake 共享另一个独立随机值 `CV_INTAKE_TOKEN`，它与 Runner 令牌、控制台密码互不相同，也不传给 Runner；只有 Server 需要 `CV_ADMIN_PASSWORD`。若上一个终端 `export` 过这些变量，本终端的子进程会继承旧值并传给错误的进程，因此示例先用 `unset` 清空再读入。每个值只传给需要的进程，进程均不要求把凭据写入 JSON。

项目自行声明依赖准备。正式检查按 `projects[].checks` 的顺序在同一工作树中运行，宿主检查共享项目托管 HOME。以前依赖自动还原 npm 锁文件的项目，可把 `[["npm", "ci"], ["npm", "test"]]` 写入 `checks`，或把安装和测试放进一个项目脚本。其他包管理器也使用项目自己的命令。Runner 的 `toolchain_paths` 可提供受信任的工具目录，例如预装的 Node.js 或 JDK 的 `bin` 目录。这些目录在任务沙箱中只读。

```bash
unset CV_SERVER_TOKEN CV_INTAKE_TOKEN CV_ADMIN_PASSWORD
read -rs -p 'Runner token: ' CV_SERVER_TOKEN
echo
read -rs -p 'Intake token: ' CV_INTAKE_TOKEN
echo
read -rs -p 'Console password: ' CV_ADMIN_PASSWORD
echo
CV_SERVER_TOKEN="$CV_SERVER_TOKEN" CV_INTAKE_TOKEN="$CV_INTAKE_TOKEN" \
  CV_ADMIN_PASSWORD="$CV_ADMIN_PASSWORD" ./dist/clickvibe-server -config server.json &
server_pid=$!
CV_INTAKE_TOKEN="$CV_INTAKE_TOKEN" ./dist/clickvibe-intake -config intake.json &
intake_pid=$!
CV_SERVER_TOKEN="$CV_SERVER_TOKEN" ./dist/clickvibe-runner -config runner.json &
runner_pid=$!
```

使用 Bash 运行这段示例。打开 [本机控制台](http://127.0.0.1:8787/)。控制台登录默认关闭：不设置 `console_login` 时，能访问本机端口的访客无需凭据即可直接使用控制台（也不会出现浏览器认证弹窗），且保持普通访客身份、受原提出人与审批规则约束；只有发送与配置一致的 Basic 凭据（`admin` 用户名和 `CV_ADMIN_PASSWORD`）的调用方才具备控制台操作者权限。在 server.json 中设 `"console_login": true` 并配置 `admin` 用户名后，打开控制台会先进入站内登录页，用该用户名和 `CV_ADMIN_PASSWORD` 登录；开启时未登录或凭据错误的访问无法使用控制台及其配套接口。开启登录必须同时配置两项控制台凭据，且 `CV_ADMIN_PASSWORD` 不得与 `CV_SERVER_TOKEN` 相同；开关关闭时启动不要求控制台凭据。默认只监听本机。若通过反向代理开放访问，自行配置 HTTPS，限定访问范围。执行令牌只可访问执行接口。Intake 令牌只用于 Server 与 Intake 之间的调用。

Intake 只通过 Server HTTP 接口获取项目名称、开放工单、目标分支快照及会话附件。请用无 Git 凭据、无需访问项目目录的账号运行 Intake。进程会清除 Git、GitHub、SSH 和 ClickVibe 的凭据环境变量，模型 CLI 也收不到 `CV_INTAKE_TOKEN`。环境变量过滤无法隔离同一系统账号保存在磁盘上的凭据。

缺少 `CV_INTAKE_TOKEN` 时 Server 关闭讨论并继续运行。令牌与管理员密码或 Runner 令牌相同时，Server 拒绝使用这份配置。不需要讨论时，删除 `server.json` 中的 `intake` 块，省略 `intake.json`、Intake 令牌和启动命令。Server 用 `data_dir/connector/connector-state.json` 保存绑定和会话，飞书长连接按群与项目分目录。旧的 `intake-state.json` 不迁移，升级前的会话与绑定需要重建。

建单前的需求讨论由可选的 Intake 进程按 `intake.json` 的 `model` 运行；Server 不运行模型，只按轮次转发会话并授权 Intake 读取项目和材料。持续对话是 Web 与飞书唯一的正常路由：建单、沿用、合并或关闭后，原会话的普通消息一律按轮交给 Intake 理解和答复，普通提问不写公开工单评论；Intake 不可用时保留输入并提示，不退化为公开评论。需求对话对已关联工单只读：不发表评论、不改正文；明确的工单评论走各自的显式评论入口，由 Connector 核对发送人权限；工单有待答问题时，普通消息不会当作答复清掉待答问题或选项。旧配置里残留的 `web_discussion`、`feishu_discussion` 字段启动时容忍忽略并记录废弃告警，不阻断启动。建单、Team 启动和本次执行结束都会通知原会话。Intake 未启动、中途退出或单轮回复超过 `intake.timeout` 时，讨论不可用但已输入的内容保留、不退化为公开评论；工单记录查看、明确操作、审批和交付照常。

在「需求会话」中先一起看代码、聊需求，明确说可以开工后才建单。需要预览时可以直接提出。已有有效 Issue 可以跳过 Intake，未配置 `intake` 或未启动 Intake 进程时也能领取。刷新查看执行情况，点开待批准的单核实版本后批准。审批针对页面中显示的提交。若需求、基线或候选变化，须重新检查、评审。建单后，明确的工单留言写入项目 Issue 评论，项目中有评论阅读权限的人可以看到原话；普通提问留在原会话由 Intake 回答，不写评论。追加要求先结合现状讨论，不擅改正文、重开或新建工单。Lead 提问时会保留工作区等回复，也可以继续安排其他工作。等人时仍占一个 Team 名额。部分交付需写明剩余内容，合入后原单保留，明确继续才会创建下一条分支。取消或暂停会撤销当前领取权。

也可用 [Pi 配置示例](examples/runner-pi.json) 替换 Runner 配置。示例对三个角色均提供 `read,bash,edit,write,grep,find,ls` 工具，并保留 `--no-extensions`。Lead 不得亲自改交付代码，任何小修改、返工和冲突都派给 Worker。成员的临时文件和供复核的材料分别放在私有的 `TMPDIR` 和 `CV_ARTIFACT_DIR`（见[团队工具](internal/team/README.md#cli-integration)），工作区本身按角色职责可读写。Pi 工具列表本身不构成系统权限隔离，敏感边界需自行用系统权限控制。模型服务需要单独准备，独立运行指无需代码托管平台。

### 查看运行态

在控制台打开「运行态」，或用控制台管理员凭据读取 `GET /api/status`。这里汇总在线 Runner 的容量、各项目有效租约的剩余秒数和待答情况、按顺序排列的合并队列及项目配置摘要。队列读取失败时该项目显示未知。查看总览不会触发领单、续期、队列推进或外部探测。

### 接入远端 Runner

各 Runner 共享 Server 配置的项目池与 `CV_SERVER_TOKEN`。远端 Mac 可通过 SSH 本地端口转发访问 Ubuntu Server，同机 Runner 可使用回环地址。Server 负责项目 Git 写入和归档。远端 Runner 的 Git 缓存位于 `<runtime>/repos/<sha256>.git`，项目检查在实际执行的 Runner 上运行。

部署见[远端 Mac 运维说明](../docs/operations.zh-CN.md#8-通过-ssh-隧道运行远端-mac-runner)。从 v1.21 切换请按[迁移指南](../docs/migration-remote-runners.zh-CN.md)同时升级 Server 和所有 Runner。

### 查看存储与回收

在控制台打开「存储与回收」，或用控制台管理员凭据读取只读的 `GET /api/storage`。页面汇总全局总占用、Server 安装目录和各 Runner 运行目录的明细，按最近 7 个日历日展示趋势，并列出回收事实（最近时间、实际释放、预计可回收、连续失败与原因）。

总量超过 30 GiB、专用构建缓存超过 10 GiB、单任务工作区超过 5 GiB、确认失效残留超过 2 小时、自动回收连续失败达到 3 次，或整盘空间与 inode 使用率超过 80% 时，页面给出含具体对象与实测值的告警。告警仅提示，不改变交付、并发、审批或队列判定。后端每十分钟上报一次采集，失败时可能更早提醒；空间与 inode 阈值各自独立触发。

测量失败、缺失、被排除或已过期的部分如实标注状态与原因，区分实测、估算与未知，不伪装成健康。查看不触发任何清理或写入；视图受控制台鉴权保护，不显示凭据或越权项目。

打开工单详情，顶部摘要显示当前阶段、最近进展和是否需要你操作。已投入时长来自本次执行的时间预算，最近进展按快照接收时间和活跃成员的空闲时长估算。没有可用快照时显示时间未知。点击「展开工程细节」可查看最新归档事件、成员活动、本轮耗时、看门狗余量、上下文轮换和整单时间预算。等待人工回答时，预算暂停计时。工具调用期间，看门狗不按空闲时长终止该轮。活动摘要只保留已识别的工具名或命令名和常用子命令，不显示参数和输出。

Team 约每 12 秒随续期上报一次快照。「运行态」和单工单协作视图读取同一份内存快照。Server 重启后要等下一次上报，旧 Team 仍能正常续期。工单详情通过控制台鉴权的 `GET /api/events/stream?project=…&issue=…` 接收更新通知，再读取 `GET /api/logs/collaboration`。反向代理需支持 SSE 并关闭该路径的响应缓冲。连接失败或中断时，页面提示已回退到定时刷新。没有活跃 Team 时仍可查看归档。

「日志」与 NDJSON 导出共用筛选条件。`GET /api/logs` 和 `GET /api/logs/export` 支持 `project`、`issue`、`profile`、`kind`、`agent`、`session` 精确匹配。`since` 为包含起点的 RFC3339 时间，`limit` 取最近 N 条并按时间正序返回，省略或填 0 不限条数。归档可能含模型输入和用户材料，请妥善保管导出文件。

日志读取由可重建的 SQLite 索引提供常规列表、分页、筛选和正文搜索；索引只保存元数据与摘要，不复制全量正文。未带索引分页或新增条件的旧请求（包括只带原筛选与正数 `limit`）继续走原读取入口并返回完整正文。指定 `page=1`（首屏配合 `limit`）、`cursor`、`until`、`q` 或新增标识条件时进入索引模式：`until` 为包含上界的 RFC3339 时间，`call`、`provider`、`model`、`result`、`pr`、`candidate`、`commit`、`to`、`digest`、`message_id`（兼容别名 `messageId`）与正整数 `delegation` 按事件已记录的显式标识精确匹配（旧数据缺少该字段时不命中，仍可在不带该条件时读取；`call`/`result` 在字段为空时分别回退审计记录中的请求标识/结果，`commit` 同时匹配候选和已记录提交；`to` 只匹配记录的目标/工具名/交付阶段，`digest` 只匹配 `artifact`/`original` 事件自身记录的内容摘要，`message_id` 只匹配 `audit.message_id`，`delegation` 只匹配已记录的派工轮次）。`page` 仅接受 `1`，续页携带同一筛选条件并传 `cursor`。索引结果按时间和项目、工单、事件身份稳定升序排列：首屏取最近 N 条升序，`cursor` 续取更早的一页，重复翻页无重无漏；游标固定首次查询的覆盖快照。`GET /api/logs` 索引响应包含 `events`、`next_cursor`、`coverage`（快照与覆盖时间 `through`）、`complete` 和 `incomplete`（范围与原因）；常规列表只返回元数据、摘要和原文位置，不返回完整正文，也不解压归档分段。

正文搜索用 `q`（需同时限定 `project` 或 `issue`），与相邻范围条件组合；客户端取消即停止扫描，返回取消状态（499）或带未完成 `incomplete` 范围和原因的未完成结果。索引落后、搜索被取消或范围内归档损坏时返回 `complete=false` 与明确的 `incomplete` 范围/原因，不把未扫完的结果显示为完整；索引缺失或整个范围损坏返回明确的非 200 诊断，不静默退回旧读取。未知或越权项目、工单与其他范围沿用原有鉴权和隔离，不返回正文或命中。`GET /api/logs/event?project=&issue=&id=` 按事件标识定位原文，只解压所需来源或分段并返回完整事件、原文位置与去重附件；缺失或越权为 404，损坏为带脱敏范围的 500。对 `kind=journal` 的摘要事件，详情额外返回只读 `journal` 投影：按 `JournalSummary.Kind` 区分 CLI 启动与共享证据生产者（lifecycle/message/tool/check/scene），保留派工/运行实例/序号等关联、起止时间、结果、原因与逐字 `gaps`；`files` 沿用摘要的文件列表，每个条目给出摘要 `digest`、大小和原件状态（`online` 仅在日志索引已有该摘要的原件事件且清单与分段可读时成立，缺失为 `missing`，损坏为 `corrupt`），仅 `online` 时给出经过校验的下载链接。列表行与现有精简展示不变；中断按结构化 `outcome=interrupted` 与 `gaps` 识别，不从文案推断。

**升级或恢复后核对日志索引**

Server 启动时不会自动回填历史。用控制台管理员凭据访问 `GET /api/logs/index/status`，检查 `state`、`diagnostic`、`snapshot` 和 `through`。

- 新安装没有历史事件时，`missing` 属正常。首次写入会创建索引并写入该事件。
- 带旧事件升级或从备份恢复时，若索引缺失，可立即重建。备份排除了 `data_dir/index/`。如果先写入新事件，Server 只增量索引新事件，历史缺口会留下全局 `dirty` 标记，状态为 `stale`。能查到新事件不能证明历史已完整。
- 有历史而索引为 `missing`、`stale` 或 `corrupt` 时，先检查诊断及原件。原件可用后，同站发送 `POST /api/logs/index/rebuild`，使用 JSON 请求体 `{}`。重建会读取原件和清单，等临时库建好后原子替换。失败或响应中断时重查状态，保留原件及缺口标记。原件损坏或缺失时先从可信备份核验和恢复，重建无法找回已丢失的原件。

重建后确认 `state=ready`，再逐项核对同一范围。

1. 用 `GET /api/logs?project=P&issue=I` 取原件基准，不带分页参数或数量限制。
2. 同一查询增加 `page=1&limit=N`，后续用返回的 `next_cursor` 作为 `cursor` 替换 `page=1`，直到没有下一页。每页都应为 `complete=true`。按 `(project, issue, id)` 检查重复项及与基准的集合差异。若出现 `incomplete`，按其中的范围和原因排查。
3. 用 `GET /api/logs/export?project=P&issue=I&page=1&limit=N` 导出，续页同样用 `X-ClickVibe-Logs-Next-Cursor` 的值作为 `cursor` 替换页码。每页 `X-ClickVibe-Logs-Complete` 应为 `true`，NDJSON 中的事件 ID 应与对应索引页一致。
4. 核对各页 `coverage.snapshot` 与导出的 `X-ClickVibe-Logs-Snapshot`。原件读取不绑定索引快照。若期间有并发写入或重建造成范围变化，选择稳定的工单或静止时段重新取基准，避免混用不同批次。

索引模式下的 `GET /api/logs/export` 与同条件查询使用相同筛选、排序和快照范围，按同序输出完整事件的 NDJSON，并在响应头给出 `X-ClickVibe-Logs-Mode`、快照、覆盖时间、完整性、未完成计数与下一页游标。`GET /api/logs/export/manifest` 返回覆盖范围、完整性、同批事件清单与按摘要去重的原件引用；`GET /api/logs/export/bundle` 以 gzip tar 返回逐字节一致的 `logs.ndjson`、`manifest.json` 和每个摘要一份的 `originals/<digest>`。

单工单复盘按角色累计同一会话、同一成员配对的模型调用耗时。并行成员的耗时会相加，不能当作工单总用时。协作视图另返回已记录的人工批准凭据（当前链 `delivery.approval` 与保留的历史 `delivery.approvals`，不含受保护差异字节）、排队候选记录 `lane`（含其审批链）及当前持久化等待事实 `wait`（起算、计划重试、有界原因和各类型标记；计划时间不是结束时间，历史等待的结束只以后续已记录事件为准）。队列 drift 取决策记录中的当前连续次数。缺少可核实的记录时显示「未知」。`GET /api/usage` 的逐请求明细在 `record_channel/record_conversation/record_key/record_kind/record_time` 与 `fact.file/line` 之外，给出归档事实证实的 `record_event_id`（团队 journal 摘要事件）、`record_digest`、`record_rel` 与 `record_attempt`；缺失时留空，不猜。私有会话归档只对原会话语义属主开放，支持在既有 `GET /api/conversations/{id}/archive` 上以 `key` 精确筛选该会话内的记录，不跨会话查询。

三个进程向标准错误输出 JSON 日志。可按响应头 `X-Request-ID` 对应的 `req_id` 查找 Server 请求及外部调用，按 `session` 关联 Team 归档或同一轮需求讨论的 Server 和 Intake 记录。

常驻 Runner 每 10 秒独立上报一次，活跃数取自最近一次领单轮询统计的 Team 锁。轮询间隔较长时，已退出的 Team 要到下次统计才会释放显示的名额。连续 35 秒没有新上报即标为失联。新节点首次上报时会移除超过 24 小时没有上报的旧节点记录。失联节点的容量不计入可用名额。原 Team 可能仍在续期，请同时核对活跃租约的归属。节点和渠道记录只保存在内存中，Server 重启后随新事件更新。Intake 显示最近一次讨论调用的结果，飞书长连接显示 SDK 报告的连接状态，Webhook 仅表示已配置。

Server 和可选的 Intake 均可通过各自监听地址的 `GET /healthz` 检查进程存活。此接口无须登录，正常返回 HTTP 200 和 `ok`，不检查模型、项目平台或其他进程。

### Ubuntu 安装目录与迁移

Ubuntu 标准安装目录为 `~/.local/clickvibe/`，服务名沿用 `clickvibe-standalone-{server,runner,intake}.service`。程序从配置读取绝对路径。已有安装从 `~/.local/clickvibe-standalone/` 迁入时，保留原版本并按以下顺序切换。

1. 持有两处的 `switch.lock`，备份程序、配置和 systemd 单元及其覆盖配置。核对 Runner 的 `KillMode=process`，执行 `systemctl --user stop clickvibe-standalone-runner.service` 停止领单。保持 Server 在线，核对实际持锁的 Team、租约和讨论请求，等在途工作交回后再停 Server 和 Intake。
2. 停写后逐项迁移仓库、业务状态、运行目录与发布文件。保留目标目录里代理的 `etc/clickvibe-proxy.yaml` 和 `state/proxy/`，勿整目录覆盖。更新 `data_dir`、`projects[].path`、`runtime`、模型命令及 systemd 中的绝对路径。
3. 项目路径参与[接入标记](internal/server/enroll.go)的[哈希计算](internal/server/project.go)。核对项目与仓库身份后，将已有标记原样转存至新数据目录，以新路径计算文件名。名称为 `enrolled-` 加上 `name + "\x00" + path + "\x00" + repo` 的 UTF-8 字节的 SHA-256 小写十六进制值。缺省 `repo` 取空串。设置了 `required_label` 的项目跳过自动登记。遇到应有标记缺失或目标冲突时先查明原因，避免重新登记。标记内容为 Server 自写的 JSON `{"enrolled_at":"<RFC3339 UTC>"}`。旧版内容为纯 `true` 的标记不携带时间，保持原有运营行为（补领 Prior、暂停合成、领单跳过规则不变）。仅当有可核实依据（如原始批量暂停记录）把接入时间钉到确切时刻时，才把整个标记改写为 JSON `{"verified_enrolled_at":"<RFC3339 UTC>"}`——绝不使用文件修改时间或当前时间推定；该字段只作为项目工单列表的展示边界（#974），不激活运营接入，也不回填生产数据。
4. 比对 Git 决策引用、租约、会话及附件。执行 `systemctl --user daemon-reload`，按依赖启动已配置的 Intake、Server，核对项目和鉴权后再启动 Runner。回退时保留切换后产生的数据。部署验证成功后，按 [`../docs/release-gc.md`](../docs/release-gc.md) 的接入示例，在释放 `switch.lock` 后调用 `python3 scripts/release-gc.py gc --verify-stage …`，由该命令自动回收不再引用的历史发布与预检现场。

## 讨论中收发图片和文件

在飞书同一话题里发送截图，或在 Web「需求会话」粘贴截图、拖入文件。可以请助手“在截图上圈出入口，再把方案整理成 Markdown 附件发回来”，也可以让它回传之前的原件。Web 支持点击放大和下载。大文件按原件传递，模型可直接查看图片和 UTF-8 文本。详细限制见 [Intake 附件说明](internal/intake/README.md#图片和文件)。

## 配置边界

- Go 专用编译缓存：同一安装下的团队与检查任务默认共用 `~/.local/clickvibe/cache/go-build/`（可用 `go_build_cache` 指定绝对路径），并以共享租约守护——运行中的团队进程持有租约，Runner 的周期回收以非阻塞方式尝试独占加锁，任一团队存活即跳过本轮清理，绝不影响运行中的构建；显式继承的 `GOCACHE` 保持原有行为，永不纳入清理，只有带本安装归属标记的缓存才会被回收；租约文件与归属标记均校验为普通单链接文件（软链、FIFO、硬链接一律拒绝且不阻塞），回收严格针对超过 14 天的条目，且在任一领单仍在宽限期内、spool 锁被持有或崩溃团队残留会话组仍存活时整轮跳过（复用领单 sweep 的锁与会话事实），团队首次 Ensure 或取租约失败会以脱敏单行原因记录并回退团队本地缓存。清理按留存期与容量目标进行（`go_build_cache_retain_days` 默认 14 天、`go_build_cache_max_mb` 默认 10240，负值在加载时拒绝）：优先回收超期未用的冷条目，仍超容量时报告受保护的占用；逐条失败保留现场供下轮重试，实际回收字节数与原因以脱敏单行日志（`gocache:`）记录；符号链接不跟随、不删除，锁文件与归属标记永不动，全程不阻塞领单与交付。
- 项目托管 HOME 沿用 Runner 的工具缓存目录和清理租约。Linux 通过 bubblewrap 的原生 overlayfs 从项目基线读取，写入私有 upper 目录。macOS 在同一 APFS 卷上使用 clone。宿主机无法建立写时复制时，任务使用私有 HOME，并记录脱敏原因。只有项目配置的整批正式检查通过后，符合条件的下载缓存才会回流到项目基线。
- Linux Runner 默认给每个新 Team 建立独立的 systemd 用户 scope，CPU 权重相同，空闲时可借用算力，无固定配额。需要 cgroup v2、CPU 控制器、systemd 用户总线和 `busctl`。省略 `memory_pool_mib` 或设为 0 仅关闭内存池。此时若无法建立 CPU 调度组，Runner 会在 Team 日志中告警并继续运行。
- 可选共享内存池还需要内存控制器和 `systemctl`。例如 `"capacity": 6, "memory_pool_mib": 36864` 让同一 Runner 的 Team 共享 36 GiB，达到池容量的 8/9 时开始回收。每个 Team 优先保护池容量除以并发数的用量，可借用空闲内存，达到池上限仍可能换页或触发 OOM。建池失败时不领单，无法进入已配置的池时该任务报告失败。以上策略覆盖 Team 进程及其后代，不覆盖外部服务代启的容器。已运行的 Team 不自动迁移，非 Linux 环境沿用原行为。
- `capacity` 限制同一台 Runner 同时活跃的团队，`max_workers` 限制一张单内的并行 Worker。每个 Runner 另有一个固定的合并队列重验名额，无模型重验不占团队容量，也不计入活跃团队数。团队满员时，只要重验名额空闲，Runner 仍会轮询队首并推进托管 CI 和交付回执核对。角色不设轮数上限。升级时请从 Runner 配置删除旧的 `models.max_rounds`，保留单次调用超时 `timeout_seconds`。普通启动常驻轮询。临时验收可用 `-once` 前台领取至多一单。前台模式与常驻进程共用运行目录时互斥。
- 无人值守硬护栏（`models` 下的可选项，留空用安全默认值，负值在加载时拒绝）：`max_run_seconds` 限制一张工单的实际工作总时长（等待人工答复不计入），留空或显式为 `0` 表示不设总时长上限——异常停线由连续不收敛熔断与成员看门狗负责；设为正整数时预算到点会中断仍在进行中的模型会话、Worker 轮次、评审与项目必跑检查（终止其整个进程组）并立即转人工；`max_consecutive_reviews` 限制连续未获批准的独立评审轮数（同一邀请轮的多位评审员合为一轮，有人批准不抵消他人拒绝，咨询意见永不计入；只提出设计重置、不含普通阻塞的轮计入重置上限而非本上限），`max_consecutive_resets` 限制未获评审解除的设计重置轮数（按独立评审轮计：同一轮的多项新重置或同一邀请多位评审员提出的重置合为一轮，正式评审以 changes/wait 附带新重置同样计轮，同一重置的进度陈述不算新一轮；专项通过不解除重置，只有正式评审按结算规则解除后才截断；三项也可按项目在 server.json 的 `projects[].guardrails` 里覆盖节点值）。触线时工单自动暂停转人工决策：生成包含触发原因、当前卡点、未解阻塞、已尝试路径与建议选项的脱敏停线摘要，作为 needs_input 结果交付，Runner 并发槽位随团队进程退出立即释放（外部撤销仍按取消语义处理），人工回复后工单重新领取且不会因既有历史立即再次熔断。`no_progress_seconds` 是成员看门狗：单轮会话内既无工具调用、也无持续 stdout/stderr 输出、也无命令活动超过该阈值时，终止该成员整个进程组并向 Lead 报告，团队与其余成员成果不受影响；工具调用进行中或进程持续产出均视为进展，不会被误杀；单轮硬超时（`timeout_seconds`）会明确提示超时原因与进程组已终止。`rotate_context_kb` 是成员上下文轮换阈值：整轮输入（含 inbox、diff 等尾部段）接近阈值时下一轮自动换成干净会话，持久化事实（最新 Issue、适用 Spec、未解发现、重置状态与成果版本）照常重建，只丢弃陈旧聊天记录，且正在结束的调用不会把旧输出写回新会话；进入设计重置时全部成员的下一轮会话同样轮换。Runner 还会定期回收已确认死亡的残留：仅回收 48 hex 领单格式的目录，超过 `sweep_after_seconds`（默认 1800）且其锁为普通文件无人持有（团队已退出或崩溃）时先终止按记录登记的残留进程组、释放其中的 integrate 临时 worktree 登记再删除；目录内仍有未归档 `pending-*.json` 事件时保留（由 drain 先归档），持锁中的团队（含热升级保活中的工作区）绝不触碰，会话日志不可读、kill 失败或清理遇权限/占用错误时保留该目录并以脱敏标签告警，成功回收亦有记录可查，全程不阻塞领单与交付，且绝不全仓 prune。

运行根里的闲置任务锁（`<64 hex>.team`）也会回收：仅回收超过 30 天、锁无人持有，且持锁后再次确认 mtime 仍严格超过 30 天（目录列表快照后若锁被重新领取又归还则保持原状）、同一 inode 仍指向同文件的普通文件；持有中的锁（活团队继承的描述符）绝不移除，`runner.lock`、`queue.lock`、`spool.lock`、其他名称永不触碰。不同 Runner 的工单互斥由 Server 租约判定。新领单加锁允许创建尚不存在的锁文件（`O_CREATE | O_NOFOLLOW`，绝不跟随符号链接），取得 flock 后核对同一 inode 才认领；活跃数探测和回收只打开已存在的锁文件，同样不跟随符号链接；探测无法打开的锁按未知报错而非静默当 0 活跃，避免容量漏计；探测活跃数不刷新锁的时间戳，真实重新领取会刷新，回收量与失败原因均以单行脱敏记录上报，与领单、探测并发时互斥不被破坏。

pending 事件改由共享原子写入机制落盘：因 pending 长期保留的 claim 在其自身锁下回收其中断写入残留（仅回收有实例标记、超过 24 小时且确认无写者的目录），来源不明的同名对象保持原状。
- 初次启动时，Local 仓库中此前未接管的开放单先暂停，可在列表里逐一恢复。显式指定 `required_label` 的项目只接管带该标签的单，已有带标签的单也在范围内。Server 建单会带上项目标签。仅按工单状态和显式标签过滤，不解析标题。以前靠 `[WIP]`、`[Draft]` 暂缓的单，请在升级前添加 `draft` 或 `clickvibe:ignore` 标签。正文独立一行 `Depends-on: #ID other-project#ID` 或 `Dependencies: #ID` 可声明直接依赖。普通任务按创建时间从早到晚领取，跳过暂不可执行的工单。GitHub 按页读取工单及原生阻塞关系，在派发前和提交成果时复核。
- `protected_branches` 按目标分支匹配，`protected_paths` 支持具体路径、目录前缀及文件名匹配。命中时要求人工批准。开启 `require_spec` 要求 Lead 提供实施说明，说明随工单决定引用保存并绑定当时的正文版本：新团队接手时 Lead 和 Reviewer 读到同一份适用说明，正文变更后旧说明只作上下文，重新记录前不得送审。每个候选都在单独检出的工作区执行项目检查与独立审查。并行完成的不同任务按当前目标分支逐一校验，基线移动会使之前的检查失效。同一项目内所有已审候选按严格 FIFO 串行合入：队列序位、阶段、关联工单与任务分支保存在工单决策记录（git ref）里，Server 用一次 for-each-ref 加一次 cat-file --batch 从这些记录重建队列，不依赖工单列表（即使工单已从开放列表消失也不会漏位、乱序），序号只在候选实际进入队列时分配，退回再提交或审批后再入队一律取新位；队首候选等待托管 CI 时后到者不可合入；队首合入推进基线后，后续无冲突且未触及受影响范围的候选由 Runner 以无模型任务在最新基线上机械合成并重跑全部项目检查与托管 CI，验证全绿后按序合入，无需唤醒模型返工；候选自身已是早先合成结果时（复合重验）Runner 先证明它仍完整携带被审补丁，再向更新基线合成并重跑全部检查。机械合成受到完整证明约束：Runner 只在私有克隆内合成并仅导入对象、不动任何引用，Server 在验收时证明合成提交恰好以当前基线与被审候选为两个父提交、且树级变更与从原始审查基线到原始候选的补丁逐字节一致（raw、无重命名检测），并把任务分支以一次比较交换从被审候选推进到合成提交；派发前记录 PR 真值（PriorPR），验收在比较交换与发布前重读 PR，凡重验期间被外部建立、改动、合入或关闭一律退回不覆盖；原审查记录始终指向原始候选与原始基线，不为合成提交伪造任何审查或评审人身份，派生链（原始候选、合成提交与各自基线）记录在决策的队列溯源中，退回 Lead 时交接单同时呈现原始审查事实与机器重验的实际 head/base；等待人工批准的候选不占用队首，旧候选的批准在基线推进后被拒绝，合成新提交后必须重新批准；交付规则只有一个快照事实来源：派发与验收前都按完整 policy 快照（Manual、保护分支与路径、必跑检查、require_spec、目标分支等）核对，任一变更即脱离队列交回真实团队轮，绝不等到合成发布后才发现；发布的精确基线一经验证不再被实时查询覆盖，确认读取发现基线漂移即重新排队重验；工单版本、未决正文提案、准入资格、审查历史就绪性（正式专项范围与 Design Reset 结算不随合成沿用，被取代即退审）与未读人工留言（以入队时已核实的已读摘要为基线，系统自身通知不计入）在派发与验收前逐一核对；已挂起 checks 或待合入的候选遇 PR 被外部改动或关闭即释放序位并退回独立核对，合入回执未核实只读回、绝不重复外写，根因以脱敏、单行、有界且可查询的诊断呈现；出现冲突、重验/CI 失败、Issue 变更或基线新改动触及候选自身路径（受影响范围，以原始审查基线为范围根）时退回 Lead 独立重审并即时让位，诊断一律脱敏、单行、有界；同一基线下合并队列连续失败 3 次时暂停等待人工协调，不消耗审查轮次。仅机械重验失败、重验任务在 Runner 上中断、队列合成候选被远端明确拒绝合入计入连续失败。目标分支推进（含触及受影响范围退回重审）、机械重验通过、确认合入或人工恢复时清零，托管 CI 失败另有独立的 CI 修复轮次上限（见下文故障恢复）；一次领取内每条记录至多恢复一次，已入租约的任务即使其他记录恢复失败也照常返回给 Runner（HTTP 正常领取优先），领取以跨项目 TryLock 进行，不阻塞心跳；队列等待与合并写入不阻塞其他项目的领取、心跳与交付。
- 独立审查的每条正式结论按轮次随工单保存：程序绑定轮次、评审人身份与专业指导版本、候选、基线和需求版本，Reviewer 用结构化字段陈述范围、验收、验证依据、架构判断和分级发现（blocker/suggestion/gap）。发现跨轮追踪：未提及不关闭，解决与推翻需本轮依据，首次记录的严重级别不会被后续复述降级；批准前必须逐项处理 open 的阻塞与缺口。Lead 可用 `cv_review` 组织真实评审阵容：整个阵容在任何会话开始前作为一条原子邀请入库（每条结论回答该邀请轮次），并行邀请多名具名 Reviewer（各自成员 ID、独立工作区和可选专业定义），每条结论以 kind 区分——空 kind 为可发布的完整交付审查，`specialist` 为交付必须满足的正式专项审查（专项范围只来自已确认的用户要求、项目规则或 Lead 明确纳入本次交付），`consult` 为不新增任何门禁的咨询；`object` 让设计、原型等非代码成果以归档内容摘要为对象送审，无需虚构提交且永不触发发布。本次阵容没有完整交付 Reviewer 时结论照常入库但绝不触发交付，由 Lead 补齐完整交付审查；同一具名 Reviewer 换 kind 再审，专业身份冻结不变，受邀身份严禁转任 Worker。运行中的结论即入库且只接受下一连续轮次，同记录幂等重交、改写与凭空轮次一律拒绝；历史已被更新的邀请或独立结论取代后，旧阵容的迟到回票一律拒绝，避免覆盖后到的否决。交付时 Server 按共享就绪规则对完整历史复算：最近一条交付审查须批准完整候选，阵容内每位交付 Reviewer 都已表态（缺票具名并阻塞），任何 open 的正式阻塞与缺口都使交付受阻，咨询结论永不取代或阻塞交付，且一条有效阻塞不能被任何其他通过意见抵消，独立复核可凭本轮依据解决或推翻。控制台 `GET /api/logs/review` 带 `decision=1` 时按同一规则只读返回就绪判定、全部阻塞原因与可发布轮次，纯咨询或对象邀请不会取代批准所绑候选。正式记录能力不可缺省，缺少记录能力即失败关闭。正式结论与重置记录在工具接受边界同步持久化：Server 确认精确记录（或权威历史已持有）后工具才确认已接受。确认后的记录跨进程中断与跨 Runner 重新领取从 Server 持久历史恢复，不依赖原机器本地文件；确认前中断的结论未被接受、不产生记录，由下次评审重新给出；校验拒绝、文字、工具错误和内部通知不进入正式结论或待恢复结论。记录失败或结果不明先按有效领取权核对 Server 已记录事实：已生效则采纳不重写，确认未写入且仍为下一连续轮次才按原记录重交一次；仍无法确认则在当前领取内暴露带轮次的可见缺口，批准未确认则不发布、不可沿用，不预支编号也不跳过缺口；进程结束后下次接手只认 Server 实际持久化记录。旧领取的批准只作历史上下文，不进入新领取交付依据，也不沿用到变化后的候选。更换评审人或重启后新认领自动恢复完整审查历史；仅有旧交接事实时不伪造轮次，编号保持连续。未知、冲突或错版对象拒绝，局部通过不等于候选批准。审查历史仅存在工单记录与执行日志中，不写入对外公开评论，管理员可在控制台以 `GET /api/logs/review?project=&issue=` 只读查询。
- `board` 控制团队能否读写同一 Server 已配置项目的留言板。当前信任边界是一个管理域。不要把互不应看到彼此帖子的项目放入同一实例。日志、模型输入和回复可能含用户材料，应保护数据目录及导出文件。仅用于查询的日志不参与恢复授权。
- 可以在项目下设置 `"worker_profiles":{"api":{"id":"backend","name":"服务端开发","description":"负责 Go 服务"}}`。Lead 选用 `api` 时，Server 会把该次派工的身份快照记入日志和帖子。多个项目可使用相同档案 ID。日志页支持按 ID 筛选及导出。未配置映射的临时角色不会凭同名自动合并。
- Runner 配置的 `models` 可包含 `specialists` 和 `bindings`：`specialists` 是按 `id` 引用的专业定义，`bindings` 把定义静态绑定到 `lead`、`worker` 或 `reviewer` 角色，替代该角色的内置专业说明（通用工程师、独立评审）。定义按 `id` 解析，显示名相同不合并；未绑定的角色保持内置默认。不使用 `bindings` 时，Lead 也可以在 `cv_assign` 派工里按 `id` 为每个新成员选用任一定义：同一专业可有多个实例，用成员 ID 区分；成员 ID 在一次执行中保持同一专业，需要换专业时停止该成员并用新 ID 另派；成员人数可以超过 `max_workers`，排队成员在容量释放后依次运行，停止排队或运行中的成员立即生效且已整合成果保留。
  - 每轮模型输入和执行日志都记录定义 ID 与内容版本，可追溯每轮采用的指引。
  - `model` 是该角色实际运行的命令，配置后可省略对应角色的默认命令；同一定义可绑定多个角色，角色决定权限。
  - `skills` 引用 Runner 本机技能文件，内容在团队启动时载入并冻结，之后修改定义、技能或模型只影响新启动的团队。技能内容会完整进入模型输入和执行日志，不要在技能文件里放密钥、令牌或私人路径。
  - `tools` 只能收窄该角色本就拥有的工具（留言板、备用 Shell 可省）。移除沟通或正式交付工具、声明角色没有的工具、未知引用或缺失技能文件都会让启动失败，失败原因只报技能文件名，不含完整路径。

```json
{
  "models": {
    "lead": ["codex", "exec", "--skip-git-repo-check", "--sandbox", "runner", "-"],
    "reviewer": ["codex", "exec", "--skip-git-repo-check", "--sandbox", "runner", "-"],
    "max_workers": 3,
    "timeout_seconds": 1800,
    "specialists": [
      {
        "id": "designer",
        "name": "设计师",
        "description": "界面与视觉实现",
        "prompt": "以栅格系统为先，遵循现有设计语言。",
        "model": ["codex", "exec", "--skip-git-repo-check", "--sandbox", "runner", "-"],
        "skills": ["/opt/clickvibe/skills/design-checklist.md"],
        "tools": ["cv_team", "cv_talk", "cv_inbox", "cv_done"]
      }
    ],
    "bindings": {"worker": "designer"}
  }
}
```
- GitHub 项目设置 `kind: "github"`、`repo: "owner/name"`，并配置相应本地仓库及指向它的 `origin`。Server 侧需可用的 Git 认证与已登录的 `gh`。启动前建好接管标签，默认 `clickvibe`。申请审批和合入前都核对当前候选在 PR 上的全部检查和提交状态。首次未发现检查时约 30 秒后复查，仍为空且没有必需检查时可以继续。缺少分支保护的仓库也可在目标分支的 `.github/required-checks` 中每行列出一个 `工作流名 / 任务名`。Server 从已核对的基线提交读取清单，逐项等待成功，空文件或读取错误会阻止合入。GitHub 分支规则指定的必需检查需要当前候选和可信来源的成功结果。可选检查允许跳过或返回中性，必需检查跳过或返回中性时会暂停。取消或超时也会暂停交付，重跑后可恢复。GitHub 分支保护照常生效。升级前需从项目配置移除旧的托管检查名称列表，Server 会拒绝未知字段。交付规则变化的在途候选按新规则重新核验。独立 Reviewer 的记录以关联提交的 PR 评论保存，不能替代平台要求的人员 Review。
- GitHub 项目默认按 `clickvibe` 标签接管。若原来没有标签约定，可在项目上设置 `all_new_issues: true` 并省略 `required_label`，首次接入以 Server 当前 UTC 时间与已有开放单最晚创建时间中较晚的一个为界。仅自动接管创建时间严格晚于该时刻的工单，较早或同一时刻的工单可逐一恢复。已有决策和待核实的交付回执继续生效。旧版已接入的项目沿用原暂停记录，不重新划界。初次切换要在启动 Runner 前核对实际待办数量，确保没有旧任务留在可领取状态。
- 从飞书建单后，团队确认开工时会在原话题发一张只读进展卡。后续更新沿用同一张卡，更新失败不会另发新卡。待答复时先在原话题发文本提醒，再发一张签名答复卡：在卡片输入框提交明确答复才会结束该问题；原话题的普通文字和图片按轮交给 Intake 理解和答复，不当作答复清掉待答问题或选项，待答期间留言后可能再收到一张答复卡提醒；普通讨论不写工单评论，明确的工单评论走各自的显式评论入口。卡片未启用或未显示时，到 Web Console 这张工单答复。审批、恢复执行和正文提案仍用各自的操作卡片。
- 飞书单项目 Webhook 使用 `POST /feishu/webhook`。在顶层 `feishu` 下配置 `app_id`、`project`、`allowed_users` 和 `approvers`（用户 open_id 列表），Server 环境设置 `CV_FEISHU_SECRET`、`CV_FEISHU_VERIFICATION_TOKEN`。已关联工单的话题里的普通文字作为讨论轮次由 Intake 理解和答复，不写工单评论；同一群话题共享可披露的群讨论上下文并保留每条消息的真实发言人，个人私聊、私有附件和其他话题的内容严格隔离，不会随关联工单带入群聊，成员在群里的建议也不改变提出人已确认的范围，开工与审批仍按原发言人权限校验。卡片只提供与其状态对应的明确操作：待答和已暂停的卡片提供「恢复」与「答复」，运行中的卡片只提供「答复」（答复绑定卡片显示的当前 Lead 提问），审批卡片提供「批准」与「答复」，正文提案卡片提供采纳或拒绝提案。暂停、取消等其他操作沿用对应卡片或 Web 工单页。普通文字和图片不执行以上任何卡片操作，也不作为答复清除待答问题，更不写工单评论。使用飞书卡片需在应用中订阅 [卡片回传交互](https://open.feishu.cn/document/event-subscription-guide/callback-subscription/receive-and-handle-callbacks)（`card.action.trigger`），也可在 Web 工单页操作。飞书和 Web 都支持收发图片和文件，发送材料不会自动开工。Web 也支持手工填入材料引用，不自动下载链接。旧版飞书服务无需同时接入同一事件。

- 使用飞书长连接时，在 Server 配置顶层添加 `feishu_socket`，与上述 Webhook 二选一。设置 `CV_FEISHU_SECRET` 后，每个群按 `chat_id` 路由到指定项目。群成员通过 @ 机器人发起需求，原提问者可以在同一话题继续发文字、图片或文件。审批名单只对该群有效。切换前停止同一机器人的旧连接，核对连接日志中的群数量。

```json
{
  "feishu_socket": {
    "app_id": "cli_example",
    "open_id": "ou_bot",
    "groups": {
      "oc_example": {"project":"demo","approvers":["ou_reviewer"]}
    }
  }
}
```

### 正式检查使用临时容器服务

在 `server.json` 的项目配置中声明 `services`，并把需要这些服务的检查写成
`["@services", "<检查镜像>", "<程序>", "..."]`。例如，仓库中的
`scripts/integration.sh` 可以从测试参数读取服务地址 `cache:6379`。

```json
{
  "services": {
    "cache": {
      "image": "redis:7-alpine",
      "healthcheck": ["redis-cli", "ping"]
    }
  },
  "checks": [
    ["@services", "redis:7-alpine", "sh", "scripts/integration.sh", "cache:6379"]
  ]
}
```

- 服务名是同一检查网络中的 DNS 名。可用 `env` 设置测试环境变量、`command`
  覆盖镜像的 CMD、`healthcheck` 声明容器内的探测命令。未声明探测时，
  Runner 使用镜像的 HEALTHCHECK，或确认服务容器已启动。
- 检查镜像提供测试工具、依赖及所需的可写工作路径。程序在候选提交导出的
  `/clickvibe-source` 中运行，使用镜像内的环境和任务网络内的依赖。
  检查可混用普通主机命令。容器检查的标准输出、标准错误和退出状态进入
  现有正式检查证据。该条目暂不支持 `check_evidence` 的结构化计划和结果文件。
- 常驻 Runner 自动报告本地运行时能力。运行此类项目需要 macOS 或 Linux
  Runner 能通过本地 Unix socket 使用启用 seccomp 的 Linux Docker Engine 28
  或更新版本。使用 Docker Desktop 或系统的标准 Docker socket，Linux 也支持
  `/run/user/<uid>/docker.sock`。镜像由 Runner 拉取，容器网络不发布宿主端口。
  每条容器检查有独立的网络、容器和镜像声明卷，Runner 在检查结束时回收，
  并在重启后的周期清理中重试回收已退出任务的残留。
- Worker 和 Reviewer 通过候选提交的正式检查获取集成结果。成员进程与检查容器
  都没有任务授予的宿主 Docker API 或路径挂载。配置中应使用测试专用的值。
  项目原有托管 CI 门禁照常执行。

## 运行、升级和恢复

在执行协议兼容的版本之间，热升级保留同一次领取、同一个 Team 进程和它的工作区。构建好新程序，原子替换二进制文件。保持 Server 地址、令牌、`data_dir`、`runtime`、项目路径和交付规则不变。

- **换 Runner**。只向常驻领活主进程发 `SIGTERM`，退出后启动新版本。原 Team 继续执行和续期，新 Runner 根据已占用的名额领活。systemd 使用 `KillMode=process`。前台单次执行的 `-once` 与常驻模式不同，它自己就是执行进程。
- **换 Server**。向 Server 主进程发 `SIGTERM`，让它处理完正在执行的请求，期间仍可续期。旧进程退出后立即在原地址启动新版本。Team 在切换期间等待重连。systemd 使用 `KillMode=mixed`，`TimeoutStopSec` 给正在执行的交付留足时间（例如 `32min`），避免把 Git 和检查子进程一起终止。
- **从 v1.21 切换到 v1.22+**。停止旧 Runner 领单，保持 Server 在线，等旧 Team 交回并退出后，按[迁移指南](../docs/migration-remote-runners.zh-CN.md)整体切换。
- **验收**。切换后原 Team 仍持有同一份领取权，续期和日志连续，任务能继续沟通、评审和交回，开工通知不重复。服务不可用超过续期容限、撤权或变更项目交付规则仍会中止原执行。

### 备份、独立恢复与释放后新快照

`clickvibe-backup` 在停机状态下把 `server.json` 指向的数据目录和项目仓库（含 `refs/clickvibe/decisions/*`）备份到操作者指定的文件系统目的地，并支持离线独立恢复。详见 `clickvibe-backup -h`：

- **每日增量**。`clickvibe-backup backup -config server.json -dest DIR`。第一次备份写入全部对象，之后仅新增或变更内容产生新字节；目的地按内容寻址去重、传输可断点续传（对象写临时文件、校验后原子改名）。`status -dest DIR -config server.json` 查询最后成功时间、覆盖范围、未备份区间和实际字节。
- **定期抽样恢复**。`mark -dest DIR -data-dir DIR -proof-into DIR` 校验整库并做一次完整隔离恢复，在数据目录写入 `tier/backup-proof.json` 释放证明（绑定来源与 manifest）；随后运维才能按明确配置释放多余本地副本。该 marker 指向备份目的地，属运维状态：它不进入任何快照，恢复出的安装不携带指向原目标的运行配置，需要时 `mark` 会重新生成。
- **释放本地副本后的新快照**。哪些已释放段必须被每个快照覆盖由来源自己的转存元数据（`data/tier/catalog.json`，转存侧唯一权威记录，含原标识、digest、大小与状态）决定，备份 manifest 只是副本索引：无论是首次备份到空目的地、切换目的地，还是父 manifest 未覆盖某已释放段，下次备份都会按 catalog 记录补齐这些段——优先从共享目的地按 digest 核验取回，也可用 `-fallback DIR`（可重复）指定独立备份目的地（内容寻址对象）或转存目的地（按原标识镜像布局），其字节同样先验 hash、再校验拷入主目的地后使用；`status` 中 `catalog_files`/`catalog_bytes` 显示补齐量。
- **失败契约**。任何一段无法从可核实的副本取得（对象丢失、损坏、无可核实 fallback，或段已离开本地但 catalog 无记录），本次备份拒绝发布、不写 manifest，绝不残缺快照或谎报成功；catalog 文件本身损坏时同样拒绝。归档压缩合并回收线上事件、工件压缩与到期、临时状态消失等属正常生命周期：快照如实反映来源当前状态，`status` 中 `dropped_files` 显示退出数量，不会导致后续备份永久失败。`verify -dest DIR` 全库校验，`restore -dest DIR -into DIR` 原子恢复出与 manifest digest 一致的字节，重试不产生重复记录。
- **限制**。以上验证均在隔离目的地与模拟释放上完成；真实异机、独立挂载存储上的释放与 fallback 启用需运维首次接入时按同一流程抽样核实。

### 故障恢复

- **自动等待与重试**。外部服务瞬时故障、托管 CI 进行中或 GitHub 合并状态待定时，任务进入自动等待，释放 Runner 槽位。工单显示脱敏原因、次数和下次重试时间，重启后按持久化记录继续。外部故障最多自动重试 6 次，退避从 30 秒起翻倍，最长 16 分钟。托管 CI 和合并状态复检最多自动执行 30 次，检查阶段的退避最长 2 分钟。排队时间不消耗重试次数，服务方给出的有效 `retry_at` 仍受 6 小时上限约束。不同交付步骤的连续外部故障累计计数。确认交付阶段完成、恢复执行满 10 分钟后再次遇到模型故障，或人工恢复时，下一次故障从第 1 次开始。耗尽重试后工单暂停，人工可恢复或取消。恢复时先核对未确认的远端写入结果。
- **确定性错误不自动等待**。认证失败、权限不足、仓库配置无效、计费拒绝等确定性外部错误立即显式暴露脱敏根因，不进入退避，也不无限占位：合入链中的此类拒绝即时释放序位，等待中的陈旧记录被真实拒绝覆盖时不再显示“无需人工介入”。
- **外写回执未知时只读核实**。发布、评审、合并、关单的写入已发出但结果丢失时，回执标记保留，系统按退避计划只读回查，绝不盲目重放外写；回查读取失败同样按退避等待，读到写入已落地才继续交付链。一次空读不能证明未落地：或带边界原因暂停交人工（如发布回执查无 PR、关单后工单仍开放），或按退避继续只读核对直到窗口耗尽。等待原因本身绝不是“写入未发生”的证明：可重试的预写证明只来自写入前失败的类型标记，并在重发写入前持久清除，重试中断后零重复写入。
- **托管 CI 失败的修复闭环**。托管 CI 失败时向 Lead 返回绑定当前候选提交的结构化失败作业列表与脱敏后的尾部原因；诊断读取失败或指向其他候选时保留门禁已判定的失败作业与脱敏原因，不阻断退回，作业名逐条脱敏、有界去重。CI 修复按独立轮次计数（上限 3 轮，不消耗审查轮次、不计入合并队列连续失败，确认合入或人工决定才清零），达到上限暂停交人工，由恢复入口或人工决定继续。
- 飞书先持久化已接收消息，再返回成功。只恢复同一应用、同一项目、仍有权限且尚未开始处理的消息。已开始处理的请求突然中断时先查工单，确认结果后再决定是否重发，详情见 [Intake 说明](internal/intake/README.md)。
- 使用相同的 `data_dir` 重启 Server。自然到期的领取权仍会保留。原 Team 仍在且工单未被接手、仍可执行时，可以通过续期恢复；空闲 Runner 优先处理普通待领工单，其次接手过期工单。已交回的分支、Issue 及评论、PR、评审与人工决定会被重新检查，未交回的工作可能重做。暂时没送达的日志在运行目录排队，重启会补送。大日志原件、审查对象和共享产物通过带租约的 `PUT /api/v1/exec/artifact` 发布，按摘要读取。每个文件上限 256 MiB，单次传输上限 60 秒。Team 的托底诊断随工单日志归档，可按 `team_diagnostic` 筛选。Runner 故障从控制台认证后的 `GET /api/diagnostics?runner_id=…` 查询，每台保留最近 100 条。上传失败会排队补送。Team 本机的 `runtime/*/team.log` 仍保留轮转历史以供故障恢复。每份写满 50 MiB 自动轮转：当前日志压缩为 `team.log.1.gz`，最多保留 7 份压缩历史，更早的自动淘汰；轮转前后输入逐行连续，不丢诊断。轮转先把日志压缩成同目录唯一临时文件、成功后才安装并删除原文件，中断或压缩失败时保留全部现有对象、继续向原文件追加（不阻塞交付与续期），日志再增长一个上限后自动重试；每次轮转（含延后与退避）都会通过同一 obs 边界把含阶段、时间与实际回收量的脱敏单行记录写进当前可用的 team.log 本身（不递归、不写标准错误——团队子进程并不继承可读的 stderr），运维在日志文件里即可定位。轮转按文件容量触发，最多保留 7 份压缩历史（按容量而非天数计，7 份不等于 7 天），更早的自动淘汰。轮转路径上的符号链接、硬链接、特殊文件及缺少本程序 gzip 来源标记的同名对象（任意来历不明的 `team.log.N.gz`）绝不被移动、覆盖或写入，遇此类对象轮转延后并告警，打开日志一律 `O_NOFOLLOW`。仍在写入的热升级旧 Team 持有原文件描述符不受影响，退出且待送事件清空后随过期运行目录（含压缩历史）一并回收。目录名含领取密钥，排障时不要分享完整路径。
- GitSocial 在项目仓库中写入 Issue 与 PR。Git 下的 `refs/clickvibe/decisions/*` 保存少量控制决定和待核实操作。GitSocial 的 SQLite 索引位于 Server 侧，可以重建。迁机时保存整个项目仓库（含本地引用）和 Server 数据目录。普通 clone 不保证包含这些引用。每个仓库只启用一个 Server 写入者。遇到不确定写入先查项目事实，恢复操作不会盲目重发。
- 旧版和独立版可分项目试运行。切换前先核实进行中的单、停止原项目的写入者。回退时停止新领取、等团队交回再停止 Server，核实项目上的分支和记录后恢复旧入口。无自动迁移、覆盖或删除旧数据。

### 独立备份、恢复核验与低频归档转存

同机留存不能覆盖整机丢失。`clickvibe-backup` 把一份 Server 安装完整备份到运维自行指定的文件系统目的地（任何可写目录，包括独立挂载的存储路径），归档转存把低频访问的工单归档分段转存到另一处显式授权的目的地。两者相互独立：只把文件挪走不算备份，只有经独立空环境恢复核验的备份副本才允许作为释放本地冗余副本的依据。

**每日增量备份**。备份是离线操作，不联系任何 Server 进程：先停止 Server 与 Runner（核对 `data_dir/leases` 已无活动租约），再执行：

```
clickvibe-backup backup -config server.json -dest /mnt/backup/clickvibe
```

目的地是内容寻址对象库（`objects/<xx>/<sha256>`）加逐次原子清单（`manifests/manifest-<id>.json`，含 `parent` 血缘与每次的覆盖统计）。首次备份写入全部对象；之后每天重复同一命令，只有新增或变更的文件产生新对象，其余与既有清单共享。覆盖范围是 Server 数据目录、各项目仓库（含 `.git`，`refs/clickvibe/decisions/*` 随仓库逐文件带走）与 `config/server.json`；只有可重建的 SQLite 日志索引（`data_dir/index/`）被排除，恢复或升级后按上文回填说明重建。备份拒绝在仍有活动租约文件时运行并点名这些文件，`-allow-active` 是显式覆盖（会产生撕裂快照）。中断的运行不留下新清单，重跑续用已校验对象；源目录永不写入，符号链接与非普通文件直接拒绝。传输中断重跑不会重复归档，重试不产生重复记录。

用 `status` 查看最后成功时间与未备份区间：

```
clickvibe-backup status -dest /mnt/backup/clickvibe -config server.json
```

报告各次备份的时间、标识、覆盖统计与去重后的对象总量；带 `-config` 时额外列出相对最新清单的新增、变更与删除（未备份区间及实际字节），默认逐文件哈希精确判定，`-size-only` 按大小近似加速；`-json` 输出机器可读结果。`verify -dest` 重新哈希全部对象，损坏时非零退出并列表。

**定期独立恢复抽样**。选定一个较早的清单，恢复到独立空目录：

```
clickvibe-backup restore -dest /mnt/backup/clickvibe -manifest <ID> -into /srv/restore-check
```

恢复前先逐对象预校验，全部通过后才写目标；拒绝非空目标（除非显式 `-overwrite`），拒绝与记录的任何源路径重叠的目标。恢复出完整 `data/`、`project/<name>/`（整仓 `.git`，建议对恢复出的仓库跑 `git fsck`）与 `config/server.json`。恢复本身不重放任何业务写入：在独立环境启动 Server 后按上文流程重建并核对日志索引，工单事件、归档与成果原件、成员关联、人工决定与材料摘要即可按原有只读接口核对，私有可见范围不变。

建议周期：每日一次增量 `backup`，定期（例如每周或每月）用旧清单做一次 `restore` 抽样核对。`mark -dest … -data-dir … -proof-into …` 在 `verify` 之后追加一次完整隔离恢复核验，并把 `{version, backup_dest, manifest, verified_at, ok, source_data_dir}` 写入 `<data_dir>/tier/backup-proof.json`——这是转存释放门禁消费的备份凭证。

**低频归档转存**。归档正文分段默认永久留在本地。设置 Server 环境变量 `CV_TIER_DEST`（授权挂载文件系统上的绝对目录）后，经控制台基本认证调用 `POST /api/tier` 触发转存：`{"op":"offload"}` 全量增量转存（可带 `project`/`issue` 只转一单），`{"op":"retrieve","project":…,"issue":…,"file":…}` 按需取回。已核验的副本跳过、中断留下的暂存文件由下一轮替换，失败轮次保留来源、不改目录头与登记状态。取回核验目的地摘要后经与归档相同的暂存改名路径还原；本地缺失已转存分段时，查询、搜索、索引重建等全部读路径按原标识自动按需取回，操作者无感知。`GET /api/tier` 查看容量、已转存/已释放字节、最近操作与失败原因。

**释放本地冗余副本**。仅当同时满足：设置 `CV_TIER_RELEASE=1`（依赖 `CV_TIER_DEST`）、存在经独立核验的备份凭证（`backup-proof.json`），且凭证的备份目的地必须与转存目的地可证独立，才执行 `POST /api/tier` `{"op":"release","project":…,"issue":…}`，删除的只是登记为已转存的本地分段文件。释放门禁直接复用 `clickvibe-backup` 的共享校验而非另写一套：`backup.ReadProof` 读出凭证并绑定本 `data_dir`；`backup.CheckIndependent` 要求备份目的地与转存目的地路径不相交（相同或嵌套即同一存储）且位于不同的文件系统设备上，同一设备上的两个普通目录或任一路径无法 stat 都按无法证明独立处理、关闭失败；`backup.VerifyReleaseProof` 要求凭证绑定本来源与本次备份目的地、所指清单仍存在且按待释放分段的现行字节（digest 与尺寸与本地 catalog 记录一致）逐段覆盖、对应对象在备份目的地现地重新校验通过——校验内容绑定，不设凭证过期时限。随后还要求本地分段字节仍与 catalog 摘要一致、转存目的地副本复核通过。任一条件存疑即关闭失败（HTTP 422，状态记录固定原因：`tier_release_disabled`、`independent_backup_unverified`、`backup_destination_not_independent`、`independent_backup_proof_mismatch`（具体原因在错误消息内），以及 `tier_digest_mismatch`、`tier_dest_copy_missing`、`tier_destination_unset`、`tier_destination_unusable`、`tier_copy_failed`、`tier_catalog_failed`、`tier_not_offloaded` 等），本地原件原样保留；对已释放段重复执行 release 是空操作，不产生新记录。没有已授权目的地时不做任何外移，只保留本地留存与容量提醒；唯一备份副本永不作为可回收缓存。

**释放后的新快照与离线恢复**。释放只删除已转存分段的本地文件，备份目的地不受影响。之后的每次 `backup` 以来源自己的转存元数据 `data/tier/catalog.json` 为权威覆盖清单（每条记录分段的原标识路径、digest、尺寸与状态），备份清单只是副本索引：无论是首次备份到空目的地、切换目的地，还是父清单早于某次释放、缺了已释放段，快照都会补齐 catalog 要求覆盖而本地已不存在的分段。补齐优先从共享备份目的地按记录尺寸与 digest 现地核验后复用既有对象；取不到时按 `-fallback DIR`（可重复）依次尝试，fallback 既可以是内容寻址的独立备份目的地，也可以是按原标识镜像布局（`<dir>/issuearchive/<hash>/segments/<file>`）的转存目的地——两种形态都先验 digest，再经校验拷入主目的地后使用（计入 `new_objects`/`new_bytes`）。`status` 的 `catalog_files`/`catalog_bytes` 显示从 catalog 副本补齐的分段量与字节。归档压缩合并回收线上事件、工件压缩与到期、临时状态消失等正常生命周期删除如实反映为来源当前状态，`status` 的 `dropped_files` 显示退出条目数，不会让后续备份永久失败；但父清单记录过的分段已离开本地而 catalog 无记录，或 catalog 文件本身损坏、重复、摘要非法，本次备份都拒绝发布、不写清单——绝不残缺快照或谎报成功。快照不携带 `tier/backup-proof.json`，恢复出的安装是自包含的：把转存目的地移除或置于不可达状态，用任一完整清单离线恢复后，Server 仍能重建日志索引并按原标识查询全部归档记录；需要再次释放时，在本机重跑 `mark` 重新生成证明即可。

**测试覆盖与真实异机启用的边界**。上述增量、断点恢复、独立恢复、转存取回，以及“释放→释放后新增量（已释放段复用既有对象、不重写入）→销毁转存目的地→离线恢复字节一致、索引重建并按原标识查询”的完整链路，均由自动化测试在隔离目的地与模拟释放上验证过（`TestTierReleaseThenOfflineRestore` 以 `/dev/shm` 上的目录冒充独立挂载）；**真实异机存储（另一台机器、云挂载等）上的释放与 fallback 启用尚未验证**，属运维动作，程序不区分目的地来源，也不替运维验证远端可达性、带宽或留存策略——首次接入真实目的地时，请自行完成一次全量 `verify` 与一次 `restore` 抽样后再依赖它；启用释放前同样先在该目的地完成一次 `mark` 核验。

## 验收目标

从仓库根目录进入 `apps/web`，用 `npm test -- src/api/client.test.ts` 运行目标用例。测试只使用项目本地工具。若提示缺少依赖，先运行 `npm ci --no-fund --no-audit`，安装成功后重试原命令。安装失败时查看 npm 的错误和退出码。依赖已就绪的工作区无需重装，避免用 `npx` 临时下载测试工具。

[独立版验收重点](../docs/design/standalone.md#验收重点)列出从需求讨论到合入、异常恢复和记录查询的预期结果。[CI 工作流](../.github/workflows/ci.yml)列出自动检查的范围。
