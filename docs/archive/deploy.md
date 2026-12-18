# ClickVibe 部署与备份操作手册

> **历史归档**　旧版 Daemon 和飞书 Bridge 的发布记录。下文的服务名、排空步骤和 SQLite 备份仅适用于当时的部署。独立版 Server 与 Runner 的升级请看[运行手册](../../apps/standalone/README.md#运行升级和恢复)。

> 把 `ai-daming/clickvibe` 的正式 GitHub Release 部署到生产主机 `example-host`：候选校验、排空、备份、原子切换、验收、解除排空与回滚。
> 上游发布流程见 `clickvibe-release` 技能（CI 全绿、干净构建、四资产）；本文只消费已发布的 Release。
> 脚本名沿用当时的本地部署工具。主机别名和站点地址已替换为示例。

## 1. 前置条件

- 已授权 SSH 别名 `example-host`（BatchMode，`ConnectTimeout=5`）
- 本地：`gh`（有权读取目标仓库的 Release）、`curl`、`shasum`、Python 3.11+
- 服务器：Python 3.11+、用户级 systemd、`sqlite3`、`flock`、`gh`
- 发布资产四个：`clickvibe-daemon-linux-amd64`（内嵌 Web Console）、`clickvibe-feishu-linux-amd64`、`release.json`（version/revision/console_asset）、`SHA256SUMS`

## 2. 环境与组件

| 组件 | 服务 | 二进制 | 状态库 |
| --- | --- | --- | --- |
| Daemon + 内嵌 Console | `clickvibe-daemon.service` | `~/.local/clickvibe/bin/clickvibe-daemon` | `~/.local/clickvibe/state/daemon.sqlite`（WAL） |
| 飞书 Bridge | `clickvibe-feishu.service` | `~/.local/clickvibe/bin/clickvibe-feishu` | `~/.local/clickvibe/state/feishu-bridge.sqlite`（WAL） |

- Daemon API 仅监听本机，探针使用受控的服务凭据。
- 公网控制台：`https://console.example.com/`
- 单元均为 `Type=simple`、`WatchdogUSec=0`、`KillMode=mixed`；根分区 ext4 on LVM

## 3. 探针脚本 `node.py`

调用方式：`ssh host "python3 - <子命令> [参数]" < node.py`。

| 动作 | 检查内容 |
| --- | --- |
| `status` | PID、版本、健康、drain、slots、runners、schema、pending_effects、running_turns、任务状态分布、bridge PID/SSE/cursor/outbox |
| `ready` | 健康 + `drain_mode=stage` + 活跃 runner/未接管 runner/占用槽位/pending_effect/运行中 turn 全部为零 |
| `bundle --stage` | `release.json` 与 daemon 二进制 SHA-256 均与 `SHA256SUMS` 一致；输出版本/revision/console_asset/daemon_sha256 |
| `verify --stage` | 运行版本 == release 版本；`/proc/<pid>/exe` 哈希 == 候选哈希；首页入口 JS、入口 JS 可取、manifest 完整、SSE retry 帧 |
| `drain --pid --key` | PID 与健康校验、无既有 drain/未接管 runner → `POST /api/v1/node/drain`（`{"mode":"stage"}`，Idempotency-Key） |
| `undrain --pid --key` | 校验处于本次 stage drain → 解除 |

## 4. 部署四步

### 4.1 读取与校验

```bash
gh release view "$tag" --repo ai-daming/clickvibe --json isDraft,isPrerelease,tagName,url,assets
git ls-remote https://github.com/ai-daming/clickvibe.git "refs/tags/${tag}*"
```

- 注释标签用 `^{}` 解引用；以远端 tag 指向的提交核对下载的 `release.json`
- 按"运行版本 → 目标版本"的实际差异确定要换的服务：daemon 必换；bridge 看非测试代码变更；schema 差异记入迁移预算（旧二进制拒绝更新版本的库，回滚需连快照一起恢复）

### 4.2 暂存与排空

```bash
ssh_opts=(-T -o BatchMode=yes -o ConnectTimeout=5 -o ServerAliveInterval=5 -o ServerAliveCountMax=2)
host=example-host
remote_stage=$(ssh "${ssh_opts[@]}" "$host" \
  'umask 077; mkdir -p "$HOME/.local/clickvibe/releases"; mktemp -d "$HOME/.local/clickvibe/releases/release.XXXXXX"')
ssh "${ssh_opts[@]}" "$host" "gh release download $tag --repo ai-daming/clickvibe --dir '$remote_stage' --clobber"
ssh "${ssh_opts[@]}" "$host" "cd '$remote_stage' && sha256sum -c SHA256SUMS"
ssh "${ssh_opts[@]}" "$host" "python3 - bundle --stage '$remote_stage'" < node.py

probe() { ssh "${ssh_opts[@]}" "$host" "python3 - $1" < node.py; }
probe "drain --pid $old_pid --key $operation_id-drain"
probe ready   # 间隔轮询，清零后才允许切换
```

- **顺序不可反：候选包先落服务器并完成哈希验证，然后才 drain**
- drain/undrain 均为幂等写入（Idempotency-Key），pid 不匹配即拒绝
- 清零门槛以 `ready` 全过为准；轮询间隔约 60s；**90 分钟未清零为红线**
- 久未推进时定位活跃 actor：`actor_turns.last_action` 与运行日志 mtime（区分"活跃推进"与"卡死"）
- 已被其他操作持有的排空需先对账

### 4.3 备份、切换、验收

```bash
ssh "${ssh_opts[@]}" "$host" "bash -s -- '$remote_stage' '$old_pid' '$daemon_sha256'" \
  < switch-daemon.sh
probe "verify --stage '$remote_stage'"
```

`switch-daemon.sh` 流程（bridge 脚本同构）：

1. `flock` 互斥（`releases/.daemon-switch.lock` / `.feishu-switch.lock`）
2. 复验候选二进制 SHA-256
3. 校验 live PID == 期望 PID 且 `/proc/$pid/exe` 即当前 live 二进制（防 TOCTOU）
4. **备份**：`previous*/` 下 `cp -a` 旧二进制 + `sqlite3 .backup` 在线快照 + `PRAGMA quick_check` 验证（失败即中止，不切换）
5. 原子替换：`mktemp` → `install -m 0755` → `mv -fT`
6. `systemctl --user restart` + 输出单元状态（ActiveState/MainPID/NRestarts）

验收清单：

- `verify` 全过：版本、进程哈希、首页入口 JS、manifest、SSE retry 帧
- Bridge：新 PID、`local_sse_connected`、cursor 推进、outbox 与部署前对比
- 公网三连查：首页引用入口 JS → 入口 JS 本体可取（核对大小）→ manifest（走 Cloudflare Access 时用受权会话）
- **切换全程排空保持生效**

### 4.4 解除排空与记录

```bash
probe "undrain --pid $new_pid --key $operation_id-undrain"
probe status
curl -sS https://console.example.com/ -o /tmp/home.html   # 首页→入口JS→manifest
```

确认 capacity 恢复、排队任务实际恢复调度、bridge SSE 重连；记录前后版本/PID/schema/备份目录/验收结果/未覆盖项。**任何不确定的写入，先读回状态再决定下一步。**

## 5. 备份机制

**位置**：服务器本地磁盘，本次部署 staging 目录下的 `previous*/`，每次部署回滚物料自成一套：

```
~/.local/clickvibe/releases/release.XXXXXX/
├── previous/            # daemon：旧二进制 + daemon.sqlite 快照
└── previous-bridge/     # bridge：旧二进制 + feishu-bridge.sqlite 快照
```

**方式**：`sqlite3 .backup` 在线备份 + `PRAGMA quick_check` 验证，**不是 `cp`**。源库在备份期间仍是活库（旧进程未停，cursor/outbox 持续写入），`cp` 活文件会得到撕裂快照；`.backup` 逐页经 b-tree 层导出并 fsync，`quick_check` 可证明一致性。代价是 fsync/锁等待主导（feishu 库 ~500MB 实测十几分钟、0.3–1 MB/s）——速度是次要的，**可证明的正确性才是目标**。

**提速方案（已实施 2026-12-08）——freeze-copy-verify**：

已核实的前提：两库均为 WAL 模式；单元无 watchdog（`WatchdogUSec=0`），SIGSTOP 冻结不会被 systemd 杀掉；只有 bridge 进程写 `feishu-bridge.sqlite`（daemon 不碰它）。

流程（已落进 `switch-daemon.sh` 与 `switch-feishu.sh`，后者现收敛在技能目录 `scripts/` 下）：`SIGSTOP` 冻结进程 → `cp` 主库 + `-wal`（冻结窗口内文件集合稳定，天然一致；WAL 恢复丢弃未提交帧，零丢失）→ `SIGCONT` → 对副本 `PRAGMA quick_check` → 通过后才切换二进制；验证失败自动回退在线 `.backup`。`trap EXIT` 保证脚本任何路径退出都会 CONT，进程绝不滞留冻结态。

实测（feishu 库 523MB，2026-12-08）：冻结拷贝窗口 **17.2s**（约 30MB/s，纯顺序拷贝；旧方案 15–25 分钟），副本 `quick_check` **13.4s = ok**，全程 ~30s，快约 60–90 倍；SSE 由内核缓冲吸收，服务无感知。

## 6. 回滚路径

- 旧二进制：从 `previous*/` 原子替换回去 + `systemctl --user restart` + 重新验收
- 涉及 SQLite：schema 只进不退，旧二进制会拒绝新版本的库——先恢复对应快照，依据切换后的写入评估可能丢失的数据，取得授权后执行
- 回滚中出现活动 runner 或远端写入时，先核对其状态

## 7. 中断恢复

- 按已记录的旧 PID、候选哈希、当前进程哈希、API 版本、drain 状态判断已完成阶段：
  - 新版本已健康且排空仍在 → 从验收和解除排空继续
  - 已排空但未换包 → 沿用本次暂存目录与幂等键
- SSH/systemd 返回不确定：核对磁盘二进制、`/proc/<pid>/exe`、服务日志、实例锁状态；进程尚在正常停止则继续观察
- 新进程无法恢复服务：先核对旧版 schema 兼容性；兼容则排空状态下回滚并重启，再重新验收、解除排空

## 8. 网络与写入纪律

- 读操作可短退避重试；**写操作永不盲目重试**
- 写返回不确定（超时/TLS 中断）→ 先读回远端状态（tag、release、资产、drain 状态）再决定
- 本机上传链路持续无进度 → 改用有发布权限的可信主机上传已核对哈希的同一批文件

## 9. 无人值守红线（每日 02:35 定时任务）

1. drain 后 **90 分钟**未清零 → undrain 恢复生产、跳过本次部署，定位活跃 actor 与最近进度一并报告
2. 需人工显式确认的对账（如不确定写入的 `/resume --confirm`）→ 绝不代替用户授权，报告任务 ID、attention、pending effect 与已核实事实
3. 发布、校验、验收任一环节失败 → 不部署半成品，线上保持原状
4. 纯文档变更不算新版本；上一版已发布未部署时，下一轮比对"最新 release vs 线上运行版本"补部署
