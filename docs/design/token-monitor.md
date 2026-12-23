# Token Monitor 兼容导出（#645）

ClickVibe 的权威用量记录始终是 Server 归档（Team journal 原件 + Intake call 附件）。本兼容导出只是把这些**已归档的完整原件**物化到一个稳定、可被外部用量监视器（Token Monitor / tokscale）读取的入口目录，不复制任何消费记录、不引入独立同步存储、不改用户设置。

## 入口目录

```
<server root>/logs/sessions/<cli>/<sha256>.jsonl
```

- `<cli>` ∈ {`pi`, `codex`, `claude`}（tokscale 支持的自定义扫描客户端；其他 CLI 记为具名缺口，不猜测归档）。
- 文件名是内容 SHA-256 + 原件扩展名，导出前逐字节校验 digest，因此：
  - 同内容只写一次；重复同步、重启、被杀的 sweep、压缩归档后的完整重扫都不会翻倍（tokscale 侧再按消息/会话身份去重，双保险）。
  - 在线事件被压缩进 `issuearchive/*/archive.json.gz` 后，原件仍可从压缩归档读回并重新导出（完整重扫语义）。
- sweep 生命周期：Server 启动时一轮，之后每小时一轮（`MaintainMonitorExport`）。失败是有限行诊断 + 具名缺口（原件缺失、不支持扩展名、digest 不符），从不删除、不把缺报当零。
- 缺口诊断的来源与时段：每条缺口以 `[来源]` 命名其归档记录（如 `project <p> issue <n> <member> <role> launch <n>`，Intake 为 `intake <会话>/<调用>`），并在归档自身证明时附上受影响时段（Team 用 launch 自己的 `StartedAt..EndedAt`，Intake 用调用记录自身时间）。归档未证明的边界留空——不用扫描或同步时间顶替未知边界，未知窗口就是未知窗口，绝不是零。

### 可观测性边界（Server 侧能看到与看不到的）

- **可观测：外部目录不受支持。** 非 `pi/codex/claude` 的 CLI、非受管 native 路径、不支持的扩展名，sweep 每轮都记为具名缺口并附来源与已证明时段；恢复支持后重扫自动补齐，不重计。
- **可观测：部分记录缺字段。** 原件缺失、摘要缺时间边界、缺 digest 等都具名上报，边界缺什么就留什么空，不猜。
- **不可观测：外部采集暂停。** Server 只能写入口目录；tokscale/Token Monitor 是否在扫、何时扫、扫到哪，Server 看不到。因此 Server 从不声称某时段"外部已采"或"外部为零"——入口目录有文件不代表已采集，缺口为空也不代表无缺口。核对"外部恢复后补齐"必须以外部读数对照 Server 归档总量为准，不能以 Server 侧日志推断。
- **不可观测：外部读数本身。** 各端读数差异（口径、去重、双来源）只能在外部进程内核对（见下文验证记录），Server 侧的查询结果只保证归档侧口径。

## 外部连接配置（只影响同步，不影响采集）

1. **Widget / 桌面端**：`~/.config/tokscale/settings.json`
   ```json
   {"scanner":{"extraScanPaths":{
     "pi":["<server root>/logs/sessions/pi"],
     "codex":["<server root>/logs/sessions/codex"],
     "claude":["<server root>/logs/sessions/claude"]
   }}}
   ```
2. **Headless Agent（无 settings.json）**：在 agent 的 systemd unit（或启动环境）设置
   ```
   Environment=TOKSCALE_EXTRA_DIRS=pi:<server root>/logs/sessions/pi,codex:<server root>/logs/sessions/codex,claude:<server root>/logs/sessions/claude
   ```
   （逗号分隔、`id:dir`、路径不得含逗号；tokscale 4.24.0 已实测识别该 env。）

**可达性条件**：tokscale 扫的是文件系统路径，仅当 Token Monitor（widget/agent）与 Server 同机（或共享挂载）时可用。设备归属按运行 Token Monitor 的机器计——跨机部署时不要把集中归档算进错误设备。本机（standalone 单机）Server root = `~/.local/clickvibe/state`。

## 验证记录（2026-12-23，本机隔离实测；详见 `CV_ARTIFACT_DIR/monitor-research/token-monitor-compat-wave2.md`）

版本：Pi CLI 1.7.0、Token Monitor 0.104.0（git 563d226）、tokscale 4.24.0（linux-x64-gnu 原生）、ClickVibe 基线 b6db88a3。

### 三种 CLI 原始计数与可比读数（tokscale `--offline`，隔离入口目录）

| CLI | 原始样本 | 入口原始逐请求求和（in/out/total） | tokscale 读数 | 口径差异 |
|---|---|---|---|---|
| pi | 11 msgs | 16405 / 1115 / 23168 | 逐项相等 | 无 |
| claude | 7 unique message ids | 72633 / 1419 / 144192 | 逐项相等（按 message id 去重后） | 无 |
| codex | 19 token_count 条 | last_token_usage 求和：in 85406（含 cached 877079 部分）、out 3133、total 791673；reasoning 3166 | 85406 / 3133 / 791673 | 差值恰为 cached input 与 reasoning 拆分，非重复非缺失 |

### 隔离验证结论

- 完整重扫幂等（两次读数逐位相同）；压缩归档移走源文件后仅入口目录全量重扫读数不变。
- 双来源（默认目录+入口目录）不翻倍；同会话改名不翻倍；改写 session id 的克隆与原件共存时 pi/claude 按消息身份去重不翻倍（codex 按会话身份，需唯一 session id）；SIGKILL 中断后恢复读数不变。
- Headless Agent：真实 `agent --once`（TOKEN_MONITOR_* 全隔离，端口 17431）。dry-run 对照下入口唯一克隆使 allTime 恰 +880,245，证明 collector→`TOKSCALE_EXTRA_DIRS`→tokscale 透传链生效。
- 隔离 Hub：agent POST `/api/ingest` 落盘 devices.json，allTime=9674128453 与 dry-run 完全一致；杀 Hub 重启 + 同设备重复同步后仍 1 台设备、allTime 不变（断连恢复不重计）。
- 生产配置未发布：生产 Headless Agent systemd unit 未配置 `TOKSCALE_EXTRA_DIRS`，生产 Server 真实归档上的首轮 sweep 未运行；发布属禁令，需授权方按上文配置落地。

### 仍待验证（无证据，保留未知）

- 生产 Server（真实归档数据）首轮 sweep 读数；Mac 端读数与多设备 Hub 汇总读数（无环境）。
- widget/桌面端经 settings.json 的真实 widget 进程读数（当前为 tokscale 离线实测 + 源码核实）。
- tokscale 对 Pi `type:"usage"` 非消息条目的计入规则（样本未出现）。
