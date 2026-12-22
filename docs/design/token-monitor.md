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

## 验证边界（真实渠道缺口）

以下为 2026-12-23 本机离线实测结论（tokscale 4.24.0 / Token Monitor 0.104.0 / Pi CLI 1.7.0；详见 `CV_ARTIFACT_DIR/monitor-research/`）：

- 三种 CLI 真实会话原件入同一入口目录后，tokscale `--offline` 读数与原始逐请求 usage 一致（pi/claude 逐项相等；codex 差值恰为 cached input 与 reasoning 的拆分）。
- 重扫幂等、双来源（默认目录+入口目录）不翻倍、同会话改名不翻倍、SIGKILL 中断后恢复读数不变。
- Headless Agent 链路已代码核实（collector 经 `TOKSCALE_EXTRA_DIRS` 透传）并以真实 `agent --once --dry-run` 验证入口目录贡献被计入。
- **未实测**：隔离 Hub 写入读数、Mac 端、生产多端同步；上线时需按 #645 验收在真实渠道补齐。
