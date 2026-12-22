# 工单历史与成果归档（#599）维护说明

面向维护者：说明工单事件与成果归档的真实终态、时间边界、分类约定、
pending 与 pin 的语义、故障恢复行为和当前的真实限制。实现位于
`apps/internal/server/{archive,issuearchive,artifactgc,collaboration}.go`
与 `apps/internal/team/archive.go`。

## 真实终态（phase）

每个已结束工单的查询状态由 `IssueArchiveStatus` 给出，取以下之一：

| phase | 含义 |
| --- | --- |
| `""` | 工单活动或受保护，没有任何结束标记 |
| `online` | 已确认结束，详细事件仍在线（前 30 天窗口内） |
| `compressed` | 30 天窗口已过，在线事件已打包进单个 gzip 归档文件 |
| `compacted` | 仅指 #599 旧版按年龄精简的包（缺失事件与正文以未知呈现，按原样读）；#636 起的归档写入交付摘要后永久保持 `compressed` |
| `corrupt` | 归档损坏或范围不符，本轮清扫保守停止 |

查询（`LogsQuery`）把在线记录与归档记录合并到同一次读取：已打包但源
文件残留（回收中断）的事件按原始指纹去重，归档原件优先；同 ID 不同内
容是冲突，整个查询失败而不是静默截断。`limit` 裁剪在两次稳定排序之
间最多持有 2*limit 条记录，残留副本永远不会越界或替换错误记录。

## 旧数据保护

- 只有真实"已关闭、已合并、无在途事项"的 decision 终态才确认结束标记；
  活动、等待人工、暂停、挂起、部分交付、未合并的记录永不标记。
- 外部重开的工单（host 读取发现未关闭）撤销标记，全部数据保留。
- 无时间戳的旧版结束标记：第一次可信确认时打上当时的时间戳，从不从
  目录 mtime 推导时钟。
- 无 managed 分类（见下）的成果一律保守永久保留。
- 归档损坏（CRC、指纹、范围、重复 ID）是显式错误：查询报
  `工单归档损坏`，清扫停止，不删任何源文件。
- 未成单、跨 scope 的归档头部（project/issue 与目录哈希不符）永不读取
  为另一个工单的数据。

## 时间边界（全部用 `!now.Before(...)`，边界时刻即到期）

以工单确认结束时间 `EndedAt` 为基准：

- **30 天**：在线窗口结束。此后在线事件打包进压缩归档（`compressed`）。
- **30+180 = 210 天**：写入当次交付的 summary 证据事件（摘要可重建、
  绑定自己的周期，每周期一次，`summarized` 头字段闸住清扫重做；重开
  新周期时重置）。#636 起归档不再按年龄删除或精简任何事件，头部保持
  `compressed`：执行原件、命令输出与对话正文永久保留；旧版（#599）
  已精简包仍按原样可读，被精简的缺失正文与缺失的 guardrail 事件以
  未知呈现，永不从摘要猜测。归档头 `reduced` 字段记录旧精简周期留下
  的事件 ID（首次由新代码重写旧包时盖戳）：这些事件的查询投影保持
  `compacted`，recap 据此把旧精简周期的三项 guardrail 计数显示为未
  知；完整记录的缺失就是真实的 0，照常可证。
- **成果：30 天** —— `temporary/`、`tests/`、`screenshots/` 下的临时截
  图与测试产物到期：校验后写 tombstone，下载回答 410 Gone。
- **成果：压缩在 30 天，到期在 180 天** —— `acceptance/`、`delivery/`
  下的正式材料在 30 天压缩为 `archive/<digest>.gz`（压缩不缩短寿命，
  仍可下载解压后的原字节），180 天到期后经完整校验回收。
- **重新交付**：新的确认结束时间开启一个新的保留周期。归档在新周期
  首次打包时重新绑定结束时间：旧摘要与全部原始指纹完整保留，新周期
  增量重新享受 30 天在线窗口，210 天写入自己的摘要；旧周期的全部原
  始记录由指纹判定重放去重。控制台的阶段显示跟随新周期
  自身的窗口，而不是旧记录的过期阶段。

## 成果分类约定

- 分类只来自事件记录的 managed 相对路径首段：`temporary/`、`tests/`、
  `screenshots/` 为临时类；`acceptance/`、`delivery/` 为正式类。
- 其余一切——legacy 顶层文件、未记录引用的文件——保守永久保留。
- 一个 digest 被多条路径引用时按最长保留期取值；一条过期截图引用永不
  回收同一 digest 的交付内容。
- 已确认评审对象的 digest 与交付证据中出现的确切 64 位十六进制摘要
  也按正式类对待并同步提升回收分类，即使某条事件曾把它们记录在临时
  路径下；压缩副本在 180 天同样到期回收。

## 大原件流式原文（original）

大于单事件传输限制的原件（如超长模型正文）不再拆成 part 事件：Team 把
原文按 32 MiB 原始字节分段流式写入共享成果库
`originals/<digest>/`（`seg-NNNNNN` + `manifest.json`，清单含整体
digest、总字节数与各段范围/字节数/校验，类型与校验规则在
`protocol/original.go`），并以预分配原 ID 记一条 `Kind="original"` 事件
（To=整体 digest，Text=相对路径）。实现位于
`internal/team/original.go`、`internal/server/original.go`。

- **永久保留**：originals/ 不在任何 managed 分类，也不被 artifactRefs
  收集，永不按年龄压缩或回收；摘要可重建，原件不设期限。
- **pending 保护**：与成果同一套身份绑定（digest、相对路径、会话标
  记、预分配事件 ID），Server 持久归档该事件后才解除。
- **补送与冲突**：事件经 Runner pending-*.json 暂存、断联后由 drain
  按原 ID 补送；重发由 archiveEvent 指纹去重，同 ID 异内容显式
  `event ID conflict`，重复补送只出现一条。
- **读取**：`GET /api/logs/artifact?digest=` 命中 manifest 目录时先逐
  段校验再整件回源，损坏段是显式 500，缺失 404；控制台投影只报真实
  内容状态（online/missing），不预写校验结论。

## pending 与 pin

- **pending**：Team 写入者保存成果时、Server 归档该成果事件之前设置
  的崩溃后持久保护标志，绑定该次发布的完整身份（digest、相对路径、
  会话标记、预分配事件 ID，命名见 `protocol.ArtifactPendingName`）。事
  件 ID 在发布前分配、随事件原样上报；Server 只在“完全相同身份”的事
  件持久归档后清除标志。崩溃在重命名与日志之间只留下可回收的受保护
  临时目录；标志目录损坏、不可读或是链接时按受保护处理，永不视为未
  标记。reflock 与 keeps、pending、archive、expired 父目录都不跟随符
  号链接或 FIFO，异常即拒绝回收并保全原件。
- **pin**：经认证的 `POST /api/logs/artifact/pin` 写入长期保留标记
  （`keeps/<digest>`）。pin 幂等、绑定本工单已有引用的 digest；过期
  digest 拒绝为 gone，损坏归档拒绝为 corrupt。
- 回收与 pin 共用同一目录 reflock：pin 先落盘则 pin 赢，pin 输了竞争
  只会看到 tombstone，永不出现半保留半回收的状态。
- 查询与协作投影共用同一函数：控制台同时显示保留状态与内容状态——
  `artifact_status` 始终反映真实内容状态（online / archived / expired /
  corrupt / missing），`artifact_pinned` 只反映长期保留标记——内部
  "keep" 永不掩盖压缩、损坏或缺失。有 pin 的压缩成果显示
  `archived` + `pinned: true`。

## 故障恢复

- **先验证后回收**：正式成果先压缩、暂存副本全量解压并核对 digest 后
  才原子替换、删除原件；临时成果先就地校验再写 tombstone、再删除。
- 暂存（tempwrite）、归档保存（saveArchive）任何一步失败，源文件与旧
  归档原样保留；重启或重试不会重复归档、误删或伪报过期。
- packOnline 先读齐并判定全部源文件（含同 ID 冲突），再持久化、再删
  源；中断留下的在线副本是可去重的残留，不是新数据。
- 过期 tombstone 先写、内容后删：下载回答 410 之前内容经完整校验确
  实消失，永不伪造。tombstone 按有效 JSON、本摘要、非空时间核验；损
  坏、不可读或指向其他 digest 的标记不当作过期，而是明确的独立失败，
  保守保护残余内容。已过期或已无可操作副本的 digest 不再唤醒清扫与
  主机读取；已 pin 的压缩件与未到期的压缩件同样不唤醒。
- `packOnline` 校验每条事件的 Project/Issue 与目标一致、ID 非空；不符
  即异常停止、不删原件。
- 诊断单行、脱敏（`Safe`），不暴露消息正文、附件内容或凭据。

## 非产物独立副本的保留与回收（#640）

Server 侧除工单事件、归档和成果原件外，还存在若干非产物文件。清理只
处理能证明归属、时间与冗余性的 Server 自有独立副本，不按磁盘压力缩
短正式材料寿命，不改既有 Git、发布包和构建缓存的独立策略；原始记录
中已内嵌的片段和关键故障事实一律保留。

### 实际落点与处置

| 类别 | Server 之外/之内的实际落点 | 处置 |
| --- | --- | --- |
| 普通心跳 | Runner `/api/v1/exec/heartbeat` 只进入 Server 内存 `runners`（24 小时后由新到达 ID 回收），不落盘；Team `/api/v1/exec/tick` 的租约文件 `leases/<claim>.json` 是活动领取的生命周期协调状态，每次续期覆盖，不是历史副本 | 无独立历史副本可清；保留既有租约过期回收入口与 90 秒 TTL，不延长租约寿命、不新增租约清扫策略 |
| 重复快照 | Team 执行快照只挂在内存 lease 上，每次 tick 整体替换，不落盘；`storage/trend.json` 是 Server 自己持久化的重复容量采样（10 分钟桶，按 UTC 日保留今天及前 6 天，最多 2016 点） | 超过 UTC 七天窗口的旧采样可由维护清扫从磁盘剪除；只读 GET 不写盘；无时间、未来时间、损坏或不可读的采样保守保留。预览给出旧采样的可回收时间与预计字节，执行记录给出实际释放的文件字节差 |
| 普通访问/调试 | 工具调用、命令与调试输出写入 canonical 在线事件并进入工单归档（#636 永久原件）；Server 不另存独立副本 | 保留内嵌片段，不删 canonical 原始记录；无合格 Server 侧独立副本 |
| 冗余成功构建 | 项目检查的成功/失败摘要写入 canonical `check` 事件；Go 构建缓存是 Runner 侧既有独立策略；Team 工作区里的本地成果副本在共享 `ArtifactDir/.reflock` 内逐文件确认本地 digest 与 Server 在线内容或 `archive/<digest>.gz` 同内容可读且该 digest 无 `.pending` 标记后，才由 Runner 回收 | 保留内嵌检查事实；构建缓存与本地成果的确认/回收沿用 Runner 既有入口（无路径、缺失、待补送、未确认或归档损坏时保留整个工作区并报固定原因）；Server 侧无独立可回收副本 |
| 临时 Team 诊断 | 死 Team 的 `team.log` 与轮转历史位于 Runner runtime 的 claim 目录；Runner 在确认 Team 死亡、无未归档 pending 后把校验归属与 gzip 来源的成功-only 诊断文件封存到 `runtime/diagnostics/<session>`，从封存时间起保留 30 天，再经完整校验后回收；含关键故障事实（WARN/ERROR/status failed/err）或内容/时间不可核实的诊断保守保留并预览固定原因（无 `eligible_at`/`estimated_bytes`，pending 为空本身不足为证）。Server 只收到 canonical `failure`/`note` 等事件 | Server 侧无独立诊断副本，保留 canonical 故障事实；Runner 侧 30 天预览/回收由 Runner 保留策略负责 |

其余 Server 持久文件按契约保守保留：`events/`、`issuearchive/`、
`artifacts/`（含 `originals/`）是正式记录与成果；`origins/` 与
`requests/` 是事件路由与建单幂等凭据且没有可靠时间戳；`ends/` 是归档
时钟；`storage/git.json`、`storage/deploy.json` 与 `enrolled-*` 是调度
或失败事实的唯一持久状态；`board/` 是用户内容；`hosts/*/gitsocial`
是可重建缓存但无可靠期限证据；Connector 会话材料与孤儿附件沿用 #599
的既有保留/核验策略（含 7 天无引用确认窗口与 90 天空闲会话归档），
不在此模块内改动。

### 清理预览与执行记录

- 只读入口仍是 `GET /api/storage`。响应新增可选顶层 `retention`：
  `batches` 是同一批清理预览（工单产物与 `server_copy` 批次按
  `scope`/`kind` 区分，只扫描一次，不重复计量），`runs` 是实际执行
  记录。字段沿用 `protocol` 的清理类型：归属与范围（`scope`、
  `owner`、`project`、`issue`）、对象（`target`、`kind`、`path`）、
  固定原因（`reason`）、动作（`action`）、当前可回收判定
  （`reclaimable`）、可靠的最早可回收时间（`eligible_at`，未知或受
  保护时为空）、预计字节（`estimated_bytes`，按内容/序列化存储字节
  口径）、实际释放字节（`released_bytes`，按文件改写前后大小差）与
  失败原因（`failure`）。GET 保持纯只读，不写文件、不建锁。
- 趋势维护在 Server 维护循环中启动时及每小时运行一次：只移除按 UTC
  七天窗口已到期的旧采样，先完成新内容序列化校验，再经 `tempwrite`
  原子替换，并将文件改写前后的大小差记为实际释放字节；写入失败保留
  原文件并记录脱敏诊断。执行记录原子写入 `storage/copycleanup.json`
  （与产物执行记录 `artifactcleanup/` 分开，避免覆盖）。重启后读取并
  校验该记录，再次清扫已干净的数据只报告 0 字节，不重复累计先前释放
  量。
- Runner 上报的 `StorageEntry` 可带可选的 `eligible_at` 与
  `estimated_bytes`，Server 严格校验（时间非零、字节非负、原因归入
  固定词表）后透传给现有 `/api/storage` 视图与控制台；Runner 的
  `freed_bytes`、`last_reclaim_at`、`last_failure` 继续作为其执行记
  录。

## 真实限制

- Connector 会话材料、飞书群材料的独立归档与孤儿附件回收不在本文档范
  围内，由 Connector 侧单独负责与核对。
- 归档主体是单文件 gzip JSON，另加大正文的分段 Zstandard 存储；重放
  判定依赖其中的原始指纹表；直接手改归档
  文件会被指纹/范围/校验发现，但校验只保证一致性，不防有写权限者重写。
- 未结束工单的在线事件无限增长：只有确认结束才触发打包与压缩。
- `limit` 查询在两次稳定排序之间最多持有 `2*limit` 条记录；超大 limit
  由客户端参数上限约束，不设服务端硬截断。
- 到期后可查的是全部执行原件：工单目标、最终结果、PR、提交、人工审
  批、关键决策、验收摘要，以及命令输出、对话正文、模型正文等永久保
  留的原文；只有旧版已精简包中的缺失正文不可恢复，显示为未知。

## 分段正文存储（#636）

大正文（`segBodyMin` = 512 KiB 起）不放在工单 gzip 归档的记录内，而
是按归属写入 `issuearchive/<hash>/segments/` 下的分段文件：Zstandard level 3 无损压缩，单段原始字节以 32 MiB 为试
算上限，长任务自动分段。归档头自描述每一段：文件名、归属 scope、覆
盖的事件 ID 范围、原始与实际字节数、原始字节的 SHA-256——没有可漂移
的独立索引。

- 段文件与归档走同一「暂存—全量校验—原子 rename」发布；头永远只引
  用已完整落盘的段。写失败保留全部源件与旧归档，重试幂等。
- 打包期大正文是该存储的唯一生产入口；超过单事件传输限制的流式原件
  走上面「大原件流式原文」的 `originals/<digest>` 成果库路径（清单校
  验、pending 握手、`/api/logs/artifact` 重组装），两条路径不共享暂
  存/发布通道，各自独立校验与保留。
- 读取端到端校验每一段（大小、字节计数、SHA-256、范围一致）：损坏或
  缺失段是显式错误（`工单归档损坏`），清扫保守停止，永不静默截断。
- 查询时段正文按事件 ID 回填到记录，结果与在线期逐字节一致；事件 ID
  为 Server 侧 ID（`hash(claim, authored ID)`）。

## recap 计数的零/未知区分

三项 guardrail 计数（看门狗中止、上下文轮换、熔断）只有在对每一次执
行都有 runner start 证明、且没有任何周期被旧精简丢过事件时才能确认
零：旧 `compacted` 投影的事件（`reduced` 名单或旧包头部）只要出现一
条，计数即显示未知——一条被剥掉的周期足以丢掉一次触发；正值计数不受
影响，始终真实。#636 之后的完整记录（含 210 天摘要后的记录）零照常
可证，第 1、31、211 天的读数一致。

## 分段低频归档转存（#644）

实现位于 `apps/internal/server/tier.go`，运维入口见
[apps/README.md](../../apps/README.md#独立备份恢复核验与低频归档转存)。
默认本地永久留存；只有显式配置的授权目的地（Server 环境
`CV_TIER_DEST`，授权挂载文件系统上的绝对目录）启用转存，且只有另设
`CV_TIER_RELEASE=1` 加一份经独立核验的备份凭证才允许释放本地冗余分
段副本。转存与独立备份是两回事：仅一份转存副本永远不构成删除本地原
件的依据。

- **登记（catalog）**：`<data_dir>/tier/catalog.json` 按分段原始路径
  逐条记录已核验副本的位置、压缩字节摘要与状态（`offloaded`/
  `released`）。条目以原始路径为主键，重试永不产生重复记录。
- **转存**：`offload` 增量且可续传——已登记且目的地副本核验过的分段
  跳过，中断只留下目的地暂存 `.new` 文件由下一轮替换；失败轮次不改
  头部、不改登记状态、不删来源。目的地布局镜像
  `<dest>/issuearchive/<hash>/segments/<file>`。
- **按需取回**：`retrieve` 核验目的地摘要后经与归档相同的暂存改名路
  径还原。取回接在分段解码的唯一入口上，本地缺失已转存段时查询、搜
  索、索引重建等所有读路径按原标识自动取回，投影无感。
- **释放门禁（fail closed）**：`release` 要求 `CV_TIER_RELEASE=1`
  （依赖 `CV_TIER_DEST`）、存在独立备份凭证
  `<data_dir>/tier/backup-proof.json`（由 `clickvibe-backup mark` 写
  入：`{version, backup_dest, manifest, verified_at, ok,
  source_data_dir}`），并复用 backup 包的共享实现而非在 Server 侧另
  写一套：`backup.ReadProof` 读出凭证；`backup.CheckIndependent`
  要求凭证的备份目的地与转存目的地可证独立——路径不相交（相同或嵌
  套即同一存储）且位于不同文件系统设备，同设备普通目录或任一路径无
  法 stat 一律关闭失败；`backup.VerifyReleaseProof` 要求凭证绑定本
  `data_dir` 与本次备份目的地、所指清单仍存在且按待释放分段的现行
  字节（与本地 catalog 记录的 digest/尺寸一致）逐段覆盖、对应对象在
  备份目的地现地重新校验通过，校验内容绑定、不设凭证时限。此外本
  地分段字节须与 catalog 摘要一致、转存目的地副本复核通过。任一存
  疑即固定原因失败（`tier_release_disabled`、
  `independent_backup_unverified`、`backup_destination_not_independent`、
  `independent_backup_proof_mismatch`，具体原因在错误消息内；以及
  `tier_digest_mismatch`、`tier_dest_copy_missing`、
  `tier_destination_unset`、`tier_destination_unusable`、
  `tier_copy_failed`、`tier_catalog_failed`、`tier_not_offloaded`），
  HTTP 422 且本地原件原样保留；通过后只删除登记为 `offloaded` 的本
  地分段文件，登记翻为 `released`；对已释放段重复 release 是空操作，
  不产生新记录。
- **释放后的快照与离线恢复**：释放不动备份目的地。覆盖哪些分段由来
  源权威元数据 `<data_dir>/tier/catalog.json` 决定（原标识、digest、
  尺寸与状态），备份清单只是副本索引：首次备份到空目的地、切换目的
  地、父清单早于某次释放缺段，快照都按 catalog 补齐；优先从共享目的
  地按记录尺寸与 digest 现地核验复用，取不到时按 `-fallback`（可重
  复）依次补齐，fallback 既认内容寻址的备份目的地对象，也认按原标
  识镜像布局的转存目的地；fallback 字节先验 digest 再校验拷入主目的
  地（`status` 的 `catalog_files`/`catalog_bytes` 显示补齐量）。归档
  合并回收、工件压缩与到期、临时状态消失等正常生命周期删除如实反映
  为当前状态（`status` 的 `dropped_files`），不再让后续备份永久失败；
  但父清单记录过的分段已离开本地且 catalog 无记录，或 catalog 损坏、
  重复、摘要非法，拒绝发布不完整快照、不写清单。备份证明不进快照，
  恢复出的安装自包含：移除或隔离转存目的地后，离线恢复、日志索引重
  建与按原标识查询全部成立；需要再次释放时在本机重跑 `mark` 重新生
  成证明。
- **状态**：`GET /api/tier`（控制台基本认证）返回目的地容量
  （statfs）、已转存/已释放字节、最近操作与失败原因；`POST /api/tier`
  以 `op` 区分 `offload`/`retrieve`/`release`。维护循环不自动转存，
  全部为运维显式触发。
- **边界**：增量、断点续传、独立恢复、转存取回以及
  `TestTierReleaseThenOfflineRestore` 覆盖的释放→释放后新增量（已释
  放段复用既有对象、不重写）→销毁转存目的地→离线恢复字节一致、索
  引重建并按原标识查询完整链路，均在隔离目的地验证（其中以
  `/dev/shm` 上的目录冒充独立挂载）；真实异机（另机、云挂载等）的
  释放与 fallback 启用尚未验证，是运维动作，程序不区分目的地来源，
  也不验证远端可达性、带宽或留存策略。无授权目的地时只有本地留存与
  容量提醒。
