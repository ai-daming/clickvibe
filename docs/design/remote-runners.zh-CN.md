# ClickVibe 统一跨机 Runner 架构设计

[English](remote-runners.md) · [独立版架构](standalone.md) · [v1.22+ 破坏性迁移指南](../migration-remote-runners.zh-CN.md) · [运维指南](../operations.zh-CN.md)

## 1. 背景与目标

在 ClickVibe 独立版 v1.21 及之前版本中，`clickvibe-server` 与 `clickvibe-runner` 强耦合在同一台主机的本地文件系统上：

- `Job.Project.Path` 直接把 Server 的本地项目仓库路径传给 Runner 与 Team（直接执行 `git clone --shared`、`update-ref` 并在 `.git/` 下创建 `.team.lock`）。
- `Job.ArtifactDir` 直接把 Server 的本地产物与原件目录暴露给 Team 进程写入。
- 租约到期会直接删除 `leases/<claim>.json`，即使没有任何其他 Runner 接手该单，原执行现场也会被强制作废。
- Web Console 的「运行态」分别罗列 Runner 列表和 Team 列表，缺少 Runner 可读名称以及“每个 Team 跑在哪台 Runner 上”的归属关系。

从 **v1.22+** 起，ClickVibe 改为**所有 Runner 统一走同一套 HTTP 执行协议**——不保留“同机直连 / 跨机 HTTP”两套双轨逻辑。无论是与 Server 同机的常驻 Ubuntu Runner（走 `127.0.0.1` 回环），还是位于 NAT 后、只能通过 SSH 连通且随时可能合盖休眠的远端 Mac Runner，全部走完全一致的协议。

### 目标

1. **统一协议，不留双轨。** 移除 `Job.Project.Path`、`Job.ArtifactDir` 与项目仓 `.git/*.team.lock`。Ubuntu 本机 Runner 通过回环地址使用同一条 HTTP 链路。
2. **纯主动拉取（Pull-only）。** 永远由 Runner 主动向 Server 发起 HTTP 请求；远端 Mac 位于 NAT 后或只能 SSH 到 Ubuntu 时，无需 Server 反向连通 Mac。
3. **自然适配时上时下与多 Runner 并发。** 支持 2 台、3 台乃至 N 台 Runner 共享任务池，彼此不阻塞；Mac 合盖期间若无人抢走其任务，开盖后可直接无缝续干，不浪费进度与 Token。
4. **日志、产物与观测全量汇总到 Server。** 结构化事件、大日志原件、审查对象、共享产物及 Team/Runner 诊断日志统一汇总到 Server；Web Console 一目了然展示多台 Runner 及各自承载的 Team。
5. **守住单写者与跨时区时钟安全。** Server 始终是项目 Git 仓库的唯一写者，也是跨机生命周期判定的唯一时钟权威。

### 非目标（明确暂不做）

- **按 Runner 限制项目白名单 / 多套 Runner 权限体系。** 所有 Runner 继续共用同一个 `CV_SERVER_TOKEN` 和完整项目池；待未来出现平台独占项目时再扩展。
- **项目检查命令（`checks`）的跨平台适配。** 暂不改造 `server.json` 中 `checks` 的跨系统兼容问题，留作后续事项。
- **与 v1.21 旧版 Runner / Server 的向后兼容。** v1.22+ 允许破坏性升级，不要求旧版 Runner 与新版 Server 混跑。

---

## 2. 拓扑与网络连接模型

```text
                       clickvibe-server（Ubuntu，127.0.0.1:8787）
                      项目 Git 仓库与 data_dir 的唯一写者
                         ▲                        ▲                     ▲
                         │ 本机回环 HTTP          │ SSH 本地端口转发    │ HTTPS / 内网隧道
                         │ (CV_SERVER_TOKEN)      │ (-L 18787:...:8787) │ (CV_SERVER_TOKEN)
                         │                        │                     │
              clickvibe-runner #1        clickvibe-runner #2    clickvibe-runner #N
               （Ubuntu，常驻）          （Mac，合盖离线/开盖上线） （任意新增节点）
              本地 bare 仓库缓存         本地 bare 仓库缓存      本地 bare 仓库缓存
              + runtime/<claim>          + runtime/<claim>       + runtime/<claim>
```

- **连接方向**：严格为 Runner → Server。若 Mac 只能通过 SSH 访问 Ubuntu，在 Mac 上用 `launchd` 常驻一条 SSH 本地端口转发（见[远端 Mac 运维说明](../operations.zh-CN.md#8-通过-ssh-隧道运行远端-mac-runner)），Mac 的 `runner.json` 把 `"server"` 指向 `http://127.0.0.1:18787` 即可。
- **无中心推送调度**：Runner 按普通 Team 和队列重验槽位主动轮询 `POST /api/v1/exec/claim`、`/api/v1/exec/claim/work` 或 `/api/v1/exec/claim/queue`；中途随时加入第 3 台、第 N 台 Runner 无需改动 Server 配置。

---

## 3. 租约生命周期、选单优先级与未被挤掉续回

本设计**不引入**“最后一次过期 claim”等新概念，直接复用现有 `lease`（`leases/<claim>.json`），只调整一条核心语义：

> **租约过期只是解除独占保护（允许其他 Runner 抢占），而不等于永久作废。**

### `lease` 的删除时机

一个 `lease` 仅在真正终结时删除：
1. 本轮正常交回完成；
2. 人工暂停、取消或显式撤销；
3. **被新的领单挤掉**（另一台 Runner 领走了这张单，Server 删除旧 `lease` 并写入新 `lease`）；
4. 工单已关闭或不再满足项目准入条件（在领单扫描时顺手清理，避免无限堆积）。

自然过期（`now >= l.Until`）**本身不删除 `lease`**，Server 重启时也照常保留加载。

### 领单排序（两档优先级）

Runner 请求 `/api/v1/exec/claim` 时，Server 按两档优先级挑选可领工单：
1. **第一档（优先）**：当前**没有**过期 `lease` 的正常待领工单（新单或正常交回待继续的单），按创建时间从早到晚。
2. **第二档（兜底）**：挂着**已过期 `lease`** 的工单（例如 Mac 合盖掉线释放出来的单）。

由此自然达成的多机协作效果：
- Mac 在线时，其有效租约防止其他 Runner 抢单。
- Mac 合盖 90 秒后租约过期，只要池子里还有第一档的普通待领单，Ubuntu 和新来的第 3 台 Runner 会优先干普通单，不打扰 Mac 的单。
- 一旦第一档普通单领完（包括剩下的单全部被 Mac 那张单通过 `Depends-on` 阻塞的情况），可领池里只剩第二档的过期单，Ubuntu（或第 3 台 Runner）立刻接手做完，疏通整条流水线，绝不死等 Mac 回来。

### Mac 醒来后的未被挤掉续回（`tick`）

Mac 合盖几分钟或几小时后开盖，被冻结的旧 Team 会拿着原 `claim` 调用 `/api/v1/exec/tick`。Server 在工单锁下核对以下四个条件。
1. 当前没有其他有效租约持有该工单；
2. 该 `claim` 对应的 `lease` 依然存在（证明期间从未被别的 Runner 挤掉过，即使后来那次领单已结束也绝不复活旧 `claim`）；
3. 工单未被人工暂停、取消或关闭；
4. 工单仍满足项目准入条件，交付策略仍与领取时一致。

- **4 条全满足**：Server 原地把 `l.Until` 续期为 `now + ttl` 并持久化。Mac 上的旧 Team 直接带着原工作区、本地改动和上下文无缝接着干（下一轮照常读取新评论、同步最新基线）。
- **任一不满足**：Server 返回 HTTP 409，Runner 将被撤销的领取权识别为 `ErrRevoked`。Mac 旧 Team 立即退出，绝不覆盖新成果或发重复评论/PR，本地残留目录按宽限期自动回收。

### Team 本地计时

无进展看门狗和执行预算使用本机单调时钟，macOS 与 Linux 的该时钟在系统挂起时停止。Team 保留现场时，可以在唤醒后续期。主机持续运行但网络长期断开时，Team 仍受续期和执行超时限制。

---

## 4. 统一 Git 传输与 Runner 本地 bare 缓存

从执行契约中移除 `Job.Project.Path`。

### Runner 本地 bare 镜像缓存

- 每台 Runner 在自己的运行目录下按项目自动维护一个裸仓缓存：`<runtime>/repos/<sha256>.git`。
- 文件名是项目名的 SHA-256 十六进制摘要。首次领取时初始化，后续复用并增量更新，删除后可自动重建。每次领取建立独立的 `<runtime>/<claim>/repo.git`。
- 裸仓缓存纳入 Runner 存储统计。
- Team 内部的 `git clone --shared`、各成员独立工作区、Lead `integrate`、`git diff` 以及 `queueverify` 合成全部基于本次领取的本地仓库执行。需要同步新基线时才从 Server 再拉取对象。

### Server → Runner：只读 Git Smart HTTP 拉取

- Server 提供只读 Git Smart HTTP，底层调用 `git upload-pack --stateless-rpc`。使用 `GET /api/v1/exec/git/info/refs?service=git-upload-pack` 和 `POST /api/v1/exec/git/git-upload-pack`。Server 按活跃 `claim` 选择对应项目仓库。
- 开工领单时，以及运行中目标分支推进触发 `sync` 时，Runner 均通过该端点增量 `git fetch` 所需的 `base` 与 `head` 提交到本地 bare 缓存。
- GitHub 项目与本地 GitSocial 项目完全走同一套拉取逻辑；远端 Mac 无需配置 GitHub 凭据或登录 `gh`。

### Runner → Server：增量 `git bundle` 上传交回

- 交回候选代码（普通 Team 交付或 `queueverify` 机械合成提交）时，Runner 将新候选打包成增量 `git bundle`，排除基线及已交回的任务提交，通过 `POST /api/v1/exec/git/bundle` 交付，multipart 字段为 `result` 和有新对象时的 `bundle`。Git 与产物传输均使用执行 Bearer 令牌 `CV_SERVER_TOKEN` 和 `X-ClickVibe-Claim` 请求头。
- Server 在工单锁下核验领取权和交付。
  1. `claim` 租约当前有效；
  2. 将 bundle 安全解包至隔离对象区，不直接改动项目引用；
  3. 核验父提交关系、基线与树级变更（含 `queueverify` 的原始树一致证明）；
  4. 全部通过后，由 **Server 单写者**执行项目分支 `update-ref`，再进入 PR 发布、检查、审批与合入流程。

---

## 5. 产物、大日志原件与诊断日志全量汇总到 Server

移除 `Job.ArtifactDir` 以及项目仓下的 `<project>/.git/*.team.lock`。

### 锁边界

- Runner 本地锁（`runner.lock`、`<hash>.team` 槽位锁、`spool.lock`）全部留在各自 `runtime` 目录内。
- 跨 Runner 的工单互斥完全以 Server 租约为唯一权威。

### 全量日志与产物汇总

所有用于 Web Console 展示、独立审查核验、审计导出与排障的记录全部汇总到 Server：

| 类别 | 传输方式 | 说明 |
|---|---|---|
| **Team 结构化执行事件**（模型输入输出、对话、派工、审查） | 沿用 `POST /api/v1/exec/event` | 原本已走 HTTP，Server 去重归档并写入 SQLite 索引。 |
| **大日志原件（`originals/<digest>`）** | `PUT /api/v1/exec/artifact?kind=original&digest=…&event=…&path=…`，下载使用 `GET` 和 `kind`、`digest` | 内容寻址、幂等写入、有大小上限，替代直接写 `ArtifactDir`。 |
| **非代码审查对象（`object`）与共享产物** | 复用同一产物端点，`kind=artifact` | 支持 Team 上传与重领/返工/复核下载，Server 交付时按 digest 校验。 |
| **Team 兜底诊断日志（`team.log`）与 Runner 故障日志** | `POST /api/v1/exec/diagnostic`（Team 用领取权，Runner 用 `X-ClickVibe-Runner-ID`） | 无需 SSH 登录远端 Mac，在 Server 侧即可查看崩溃与异常排障信息。 |

事件、产物和诊断可经本地暂存队列补传。普通 Git bundle 交付是单独的请求，回执不明时应先查 Server 的交付事实。管理员通过 `GET /api/logs` 查询事件，通过 `GET /api/logs/artifact?project=…&issue=…&digest=…` 下载原件及审查对象，通过 `GET /api/logs/review?project=…&issue=…` 查看审查绑定。Team 诊断按 `kind=team_diagnostic` 筛选。Runner 诊断通过 `GET /api/diagnostics?runner_id=…` 查询，每个 ID 保留最近 100 条。

---

## 6. 合并队列机械重验（`queueverify`）

合并队列排序、策略核对与分支/PR 写入始终由 **Server 统一管理**：

- 队首候选合入并推进目标分支后，Server 将后续候选的“机械合并 + 重跑检查”包装为无模型的 `QueueVerify` 任务放入 `/api/v1/exec/claim`。
- **任意空闲 Runner**（Ubuntu、Mac 或第 3 台节点）领到后，从 Server 增量拉取新 `base` 与原审查候选，在本地 bare 缓存上合成并跑完 `checks`，将增量 `git bundle` 与检查证据交回 Server，由 Server 完成原始树证明并合入。

---

## 7. 缺失平台补验（`cv_platform_verify`）

当工单明确需要当前 Team 所在平台无法提供的验收证据（如 #805 的 Mac 实测在 Ubuntu 评审时缺失）时，Lead 可用 `cv_platform_verify` 把**缺失的那部分**交给同项目内另一台空闲且已授权的 Runner 补跑。普通审查、检查、交付与工单归属不受影响；默认不做全平台验证。

- **触发**：仅 Lead 调用（`cv_platform_verify`，指定目标 GOOS、可选 GOARCH、验收命令 argv 向量和范围声明）。请求绑定 Team 当前已上传的候选；默认等待 300 秒，硬上限 1800 秒。
- **匹配与授权**：有空闲 Team 槽位的 Runner 携带自身 `runtime.GOOS/GOARCH` 轮询 `POST /api/v1/exec/platform-verify/claim`。Server 只把同项目内目标匹配、持有效 Runner 身份的 pending 请求交给它。托管原 Team 的 Runner 被排除在自身请求之外；同一平台的另一台独立 Runner 可以承接。无匹配时回答 204，请求在有界截止前保持 pending。
- **精确取回与隔离执行**：领取返回短时验证租约（`X-ClickVibe-Verify`，TTL 2 分钟，且不超过请求截止）。Runner 经既有只读 Git Smart HTTP 通道取候选；租约限定通道只接受一次且 want 行必须为绑定精确 Head 的 upload-pack 会话。命令在 `<runtime>/platform-verify/<request>-<attempt>` 隔离工作区、剔除凭据型变量的环境中执行，每条命令有独立上限（单命令上限 10 分钟）。
- **回执绑定**：回执绑定请求、原领取权会话（`RunSession`，绝不携带领取权原文）、项目、工单、候选 Head、基线、需求版本与进度版本、租约 attempt、执行进程真实 `runtime.GOOS/GOARCH` 及入口词（`platform-verify`）。每条请求命令恰好出现一次，结果为 passed、failed 或带脱敏原因的 untested。
- **失败与恢复**：截止到期且无接受回执 → 明确 `untested`，区分 `no-matching-runner`（从未匹配）与 `no-result`（匹配过但无结果）——不误报通过、不无限等待。Runner 中途离线或回传中断时租约过期，请求回到 pending 直至截止，下一次尝试在新工作区重跑。重发完全相同的回执幂等（`duplicate`）；迟到或冲突的回执只得到 `stale`/`conflict` 应答，不覆盖当前结论。候选、基线、需求或领取变化后，已记录结果标记为不适用（`stale_reason`），只作历史不作当前证据。验证租约不是领取权：不续期工单、不写结果、评审、审批或合并。
- **兼容性**：旧 Server 回答 404；Runner 一次性停用轮询，Team 侧降级为明确的「平台补验不可用」，缺失平台项保持未测。单 Runner 的普通工单完全不经过这些端点。
- **限制**：证据目前以工具结果返回给 Lead，正式纳入 Reviewer 交接与证据核对仍是后续工作。回执的实际平台只证明执行主机自身的 GOOS/GOARCH——交叉编译与单机多进程模拟能验证协议与失败路径，不能证明真实异构平台行为。

## 8. Web Console 多 Runner 与按 Runner 分组展示

为了能一眼看清多台 Runner 状态（例如合盖前确认 Mac 上有哪些在途任务）：

- **Runner 可读展示名**：`runner.json` 增加可选字段 `"name"`（如 `"ubuntu"`、`"mac"`），缺省取 `os.Hostname()`，脱敏后随心跳与领单/续期上报。
- **租约记录归属**：`lease` 记录 `runner_id` 与 `runner_name`；`GET /api/status` 的每个 `teamView` 附带所属 `runner_id` 与 `runner_name`。
- **Web Console「运行态」**：按 Runner 分组直观展示：
  - 当前共有几台 Runner、各自在线/失联状态、容量占用（如 `ubuntu 2/3`、`mac 1/2`）、版本与最近心跳时间；
  - 每台 Runner 底下具体跑着哪几张工单的 Team 及其阶段、TTL 和待答状态。
- **主动通知**：Team 启动通知带上 Runner 展示名（如 `✅ Issue #541 已由 mac 上的 Team 领取，开始干活了。`）。

---

## 9. 时区与时钟偏差不变量

不同机器的时区设置可能不同（如 Ubuntu 用 UTC、Mac 用 UTC+8），且 Mac 刚唤醒时在 NTP 校时前可能存在短暂系统时钟偏差：

1. **所有生命周期判定只信 Server 时钟**：租约到期（`l.Until`）、Runner 在线判定（`lastSeen`）及存储上报新鲜度全部以 Server 自身时钟为准。
2. **跨机传输与落盘时间统一 UTC**：所有 JSON 字段、事件归档与 SQLite 索引时间戳统一调用 `.UTC()` 序列化为 RFC3339（`Z` 结尾），防止字符串排序和按日分桶错乱。
3. **耗时由本机单调时钟计算**：每轮耗时、空闲时长与剩余预算均在发起端本机计算后以时长字段上报，绝不做跨机时间戳相减。
4. **容忍唤醒时钟偏差**：如 `/api/v1/exec/storage` 等接口以 Server 接收时间判断新鲜度，避免 Mac 刚开盖因几秒时钟漂移被误拒。

---

## 10. 实施记录

此次切换由以下四个按依赖排序的 Issue 跟踪。

1. **#754 — 多 Runner 身份、租约归属、过期降级优先与未被挤掉续回、控制台分组展示**（含 UTC/时钟规范）。
2. **#755 — 移除项目 `.git` 文件锁，产物、大日志原件与诊断日志统一经 HTTP 汇总到 Server**（移除 `Job.ArtifactDir`；`Depends-on: #754`）。
3. **#756 — 统一 HTTP Git 传输（Smart HTTP 拉取 + Bundle 上传）与 Runner 本地 bare 缓存**（移除 `Job.Project.Path`；`Depends-on: #755`）。
4. **#757 — 多 Runner 与 macOS（`sandbox-exec` / SSH 隧道）端到端验证及文档切换**（`Depends-on: #756`）。
