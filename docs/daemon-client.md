# Fusion v2 多节点 Daemon 接入与旧版切换（#193）

Fusion v2 宿主不再内置 WishEngine 本地执行：任务由外部 Daemon 节点执行，本机进程作为多节点控制台客户端（节点快照聚合、SSE 事件代理、只读旧版历史、按 Repo 归属路由写操作）。

## 节点配置引导

在 `~/.clickvibe/daemon-nodes.yaml` 登记节点（与 `config.yaml` 分离，token 永不出现在任何响应或日志中）：

```yaml
nodes:
  - id: fusion-node-a
    name: 节点 A
    base_url: http://10.0.0.1:8787
    token: <node-a-token>
    declared_repos: ["clickvibe/fusion"]   # 该节点权威托管的 Repo，必须全网唯一
  - id: fusion-node-b
    name: 节点 B
    base_url: http://10.0.0.2:8787
    token: <node-b-token>
    declared_repos: ["clickvibe/other"]
```

规则：

- 每个 Repo 只能由一个节点声明/持有；两个节点同时声称同一 Repo（含离线节点的旧声明）时，写操作返回 **409 ambiguous**，绝不自动选择；
- 唯一归属节点离线或不健康时返回 **503**，不故障转移到其他节点（避免重复执行）；
- 归属无法验证（节点从未在线且无声明）时写操作一律 fail closed；
- 节点 `id` 与其上报的 `node_id` 必须一致，否则该节点视为不可信。

## 旧宿主切换前置条件（部署要求）

1. **先停掉旧 DSH 宿主进程**再启动 Fusion v2 宿主；新宿主对旧 `state.sqlite` 只读打开，从不写入或迁移。
2. 旧记录可继续查阅（`/clickvibe/api/legacy/wishes` 与 `/legacy/wishes/detail`）；**本地任务不会在新宿主下续跑**，在途任务需在旧宿主停止前收尾或在对应 Daemon 节点上重新发起。
3. 若旧库中存在仍在执行（或在途状态）且关联某 GitHub Repo 的 Wish，对该 Repo 的写操作会被拒绝（`legacy_in_flight`）以防同一 Issue 双重推进；旧库损坏时明确报错并拒绝写入，不做静默放行。

以上为部署前置要求说明；多节点声明配置本身不构成分布式锁，写入安全由宿主的新鲜归属探测与 fail-closed 策略保证。
