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
| `compacted` | 30+180 天后，归档精简为持久证据（目标、结果、审批、提交、评审、PR、成果引用、model 元数据） |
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
- **30+180 = 210 天**：归档精简（`compacted`），只留持久证据；每次精
  简为当次交付写入一条系统署名的 summary 事件，摘要 ID 绑定实际交付
  周期，`Time` 即该次确认的结束时间，不同交付永不互相覆盖。
- **成果：30 天** —— `temporary/`、`tests/`、`screenshots/` 下的临时截
  图与测试产物到期：校验后写 tombstone，下载回答 410 Gone。
- **成果：压缩在 30 天，到期在 180 天** —— `acceptance/`、`delivery/`
  下的正式材料在 30 天压缩为 `archive/<digest>.gz`（压缩不缩短寿命，
  仍可下载解压后的原字节），180 天到期后经完整校验回收。
- **重新交付**：新的确认结束时间开启一个新的保留周期。归档在新周期
  首次打包时重新绑定结束时间：旧摘要与全部原始指纹完整保留，新周期
  增量重新享受 30 天在线与 180 天详细压缩，210 天才精简；旧周期被精
  简掉的非保留事件仍由指纹判定重放去重。控制台的阶段显示跟随新周期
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

## 真实限制

- Connector 会话材料、飞书群材料的独立归档与孤儿附件回收不在本文档范
  围内，由 Connector 侧单独负责与核对。
- 归档是单文件 gzip JSON，重放判定依赖其中的原始指纹表；直接手改归档
  文件会被指纹/范围校验发现，但校验只保证一致性，不防有写权限者重写。
- 未结束工单的在线事件无限增长：只有确认结束才触发打包与压缩。
- `limit` 查询在两次稳定排序之间最多持有 `2*limit` 条记录；超大 limit
  由客户端参数上限约束，不设服务端硬截断。
- 到期精简后可查的是工单目标、最终结果、PR、提交、人工审批、关键决策
  与验收摘要；普通命令输出、对话正文等细节在 210 天后不可恢复。
