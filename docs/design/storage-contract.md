# #643 存储与回收共享契约

`GET /api/storage` 继续使用管理员鉴权与 `no-store`。第一波定义可选响应字段。发布数据源接线后，客户端可按下表读取新字段；字段缺席表示该服务端未提供该段的数据。

| 字段 | 数据来源与含义 |
| --- | --- |
| `inventory` | 采集完成时间 `at`、过期标记 `stale`、明细截断标记 `truncated`。`groups` 按来源、项目和类型给出去重实占与增长。`entries` 提供各项目和类型中实占最大的工单明细，以及对应留存原因、大小、积压与到期。分组总量来自对应完整范围，独立于返回的明细条数。 |
| `log_budget` | Server 本机日志预算与实测数据。默认 100 GiB，实占达到 80% 或预计 30 天内触线时给出规划提醒。该阈值只用于提醒和回收建议，在途数据、待补送数据与唯一原件继续受留存规则保护。整机空间、inode 和缓存仍按现有读数分别报警。 |
| `failures` | 带时间与受影响范围的当前观察，包括采集过期、读取失败、无权限、磁盘或 inode 压力、写入或回收失败，以及历史读取失败。可附下一步安全操作和已知待补送条数。 |
| `history` | 已持久化的版本、配置变化、进程故障、归档缺口、补送、恢复、回收事实。响应中的 `truncated` 只标识本次历史投影的截断，历史留存独立于该视图。 |
| `retention` | 复用 #640 的 `batches` 预览和 `runs` 执行事实。在批次和条目增加可选的 `estimated_allocated_bytes` 和 `released_allocated_bytes`。 |

- `scope.source` 是安全的来源标识，例如 `server` 或 Runner 的匿名 ID。`project` 和 `issue` 用现有标识，只在来源明确时提供。告警可带同形的 `scope`，用于定位所在范围的预览和历史。`history.events[].cleanup_batch` 可用现有批次标识定位回收记录。
- `logical_bytes` 是压缩前的逻辑长度，`stored_bytes` 是当前文件长度，`allocated_bytes` 是实际分配的字节数。未知值用 `null`，实测零用 `0`。同机硬链接或嵌套目录的实占只归属一次。预算只汇总 Server 本机在线事件、工单日志归档、原生会话记录和系统留证；索引、成果材料、工作区、缓存和独立临时副本按各自类型列出。远端 Runner 不计入本机日志预算。
- `inventory.entries[].retention` 的留存分类是 `permanent`、`expiring`、`rebuildable` 或 `unknown`。`expires_at` 只随可确认的到期事实提供，实际可回收性与是否已验证释放以 #640 的预览和执行记录为准。现有 `estimated_bytes`、`released_bytes` 仍表示内容字节。物理释放量只有实测核实后才能填，`0` 表示核实未释放任何空间。待补送条数 `pending_supplement` 缺席表示未知，`0` 表示已确认没有积压。
- `growth.days_7` 与 `growth.days_30` 提供可比较的实测日数和有符号日均实占增量。读数过期或采集失败时由 `failures` 指明范围；预算实占缺少新鲜完整读数时用 `null`。样本不足时 `bytes_per_day` 用 `null`。只有新鲜实测支持触线预测时才提供 `projected_limit_at`。
- 诊断与历史文本只携带有界、脱敏的事实。版本用 `version`；可公开的配置变更摘要用 `detail`。未写入的证据由当前失败与待补送状态表达。历史事件以已经持久化的事实为准，`outcome` 描述该事实的业务结果，例如 `failed`、`interrupted` 或 `completed`。

## 接线位置

- 物理计量在 `apps/internal/server/storage_collect.go` 的后台采集发布完整快照。计量与趋势共用 `serverStorageScope.LocalLogAllocatedBytes` 和该快照的 `At`。只在本机日志预算范围已完整实测时赋值，快照发布后按只读处理。Runner 的严格上报协议继续使用原格式。
- `apps/internal/server/storage_trend.go` 从新鲜采集快照读取实占，供后续接入 7 天与 30 天日志增长、预算和规划提醒。现有七天整机历史及旧样本继续保留原语义。
- `apps/internal/server/storage.go` 的 `storageSnapshot` 汇总当前采集、预算、失败、持久化历史和 #640 回收投影。该入口只读。前端在 `apps/web/src/api/types.ts` 读取相同的可选结构，运维页通过现有 `GET /api/storage` 消费。
