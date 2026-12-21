# 模型原生会话留存：三种 CLI 的配置与迁移

Issue #637。目标是在 Team 的实际执行入口采集 Lead、Worker、Reviewer 可取得的原生会话原件与原始事件流，保留真实的工具请求和结果、用量字段、错误、切换及结束原因，并供 Intake 复用调用记录与关联方式。本文说明三种 CLI 已核实的会话行为、Runner 现有配置的迁移路径、调用记录的关联方式和验收用的覆盖矩阵。

范围之外：不改变模型选择、冷却、切换或团队权限；不持久化整个 CLI 家目录、认证文件和环境变量。

## 现状（基线 4ae2754c 已核实）

- 每次模型调用前，Runner 按可执行名识别 CLI（`apps/internal/team/clistate.go` 的 `privateCLI`），把白名单内的配置文件（`auth.json`、`config.toml`、`settings.json`、`skills` 等）以符号链接（Pi 的 `auth.json` 为内容拷贝）放入一次性临时目录，并设置 `CODEX_HOME` / `CLAUDE_CONFIG_DIR` / `PI_CODING_AGENT_DIR` 指向它。调用返回后该目录被整体删除——CLI 写在里面的原生会话随之丢失。
- `apps/examples/runner-pi.json` 的每个角色都带 `--no-session`，即 Pi 侧显式关闭了会话保存；Codex 示例未传 `--ephemeral`，CLI 本身默认持久化，但被上述临时目录清扫吞掉。
- `model_in` / `model_out` 只记录 ClickVibe 与 CLI 边界（含超限分段），Claude 流解析（`claude_stream.go`）只提取文本；不覆盖 CLI 内部的原生工具请求、结果与用量字段。

## 已核实的 CLI 行为

以下为本机对已安装 CLI 的离线核实（仅 `--help` 与目录结构观察，未发起真实推理调用）。版本差异以括号标注。

### Codex CLI（codex-cli 0.178.0）

- 会话（rollout）文件持久化在 `$CODEX_HOME/sessions/`，按 UUID 会话 id 组织；这是默认行为。
- `--ephemeral`：本次运行不把会话文件落盘。Runner 不得使用它。
- `codex exec resume <SESSION_ID>` 可按 UUID（或 `--last`）复取会话；`codex exec fork` 派生。
- 事件侧：`--json` 把事件以 JSONL 打到 stdout；`-o/--output-last-message <FILE>` 单独写出最终消息。
- `--ignore-user-config` 跳过 `$CODEX_HOME/config.toml`（认证仍走 `CODEX_HOME`）；`--trust` 的信任标记即使配合 `--ephemeral` 也会落盘——迁移时注意临时目录清扫不能假设"无会话文件即无写入"。
- 无法取得的字段：服务商内部请求号与真实计费用量若 CLI 未写入 rollout 文件，ClickVibe 侧不推测、不填零。

### Claude Code（2.1.222）

- 会话 transcript 按当前工作目录的 slug 存放：`$CLAUDE_CONFIG_DIR/projects/<cwd-slug>/<session-uuid>.jsonl`；`-p`（print）模式同样落盘。
- 相关入口：`--session-id`（固定会话 id）、`--resume` / `--continue`、`--fork-session`、`--output-format stream-json`、`--include-partial-messages`、`--verbose`。
- `--fallback-model` 是 CLI 内部的模型降级入口——若启用，一次 CLI 调用内部可能发生多次模型尝试；这些尝试只能从 transcript/stream-json 事件区分，`model_in` / `model_out` 看不到。
- 无法取得的字段：transcript 之外的供应商侧元数据不可得，未知字段留空。

### Pi（1.7.0）

- `--session-dir <dir>`：显式指定会话存储与查找目录，优先于 `PI_CODING_AGENT_SESSION_DIR` 环境变量与 settings 的 `sessionDir`。会话目录可以独立于 agent 配置目录，这是三者的关键差异。
- `--no-session`：完全不保存会话（临时）。迁移时必须移除。
- 其他入口：`--session-id`、`--resume`/`--continue`、`--fork`、`--export <file>`（把会话文件导出为 HTML）、`--agent-dir <dir>`（覆盖 `PI_CODING_AGENT_DIR`）。
- Pi 对 `auth.json` 要求持有相邻锁文件，因此 Runner 现有实现对该文件做内容拷贝而非符号链接；会话目录与 agent 目录分离后此约束不变。

## 配置与迁移

原则：配置与凭据继续走一次性临时目录隔离不变；原生会话改写到 per-launch 的持久目录，清扫前确认移交完成（fail-closed），采集失败不重发推理（fail-open），不把中断说成完整。

### Codex

- 示例配置（`apps/examples/runner.json`）无需新增关闭类参数；确保永不加 `--ephemeral`。
- 会话落点由 `CODEX_HOME` 决定。迁移后 Runner 为每次 CLI 启动设置指向持久目录的会话位置（实现层可沿用 `privateCLI` 结构，但把 `sessions/` 指向可回收后仍可下载的归档位置），配置白名单文件仍符号链接回宿主。
- 反查链：CLI 启动记录（argv、stdin 提示）→ `codex exec` 会话 UUID → rollout 文件。`-o <file>` 可作为最终文本的独立佐证。

### Claude Code

- 用 `-p` 启动即落 transcript；由 Runner 为本次启动设置 `CLAUDE_CONFIG_DIR` 的会话位置或事后从 `projects/<cwd-slug>/` 按 `--session-id` 收集。
- 注意成员并发：cwd-slug 相同（同一 checkout）时会话仍按 UUID 分文件，不混淆；Runner 侧需把会话 UUID 与成员派工轮次绑定记录。
- 若配置启用 `--fallback-model`，一次调用内的多次模型尝试从 transcript 与 stream-json 事件区分，各自带原因。

### Pi

- 迁移步骤：从 `apps/examples/runner-pi.json` 各角色 argv 中删除 `--no-session`，加入 `--session-dir <per-launch 持久目录>`。旧配置（仍带 `--no-session`）不受影响、行为不变，Runner 应给出可观察提示说明该角色当前无原生会话可采。
- 反查链：CLI 启动记录 → `--session-dir` 下的会话文件（含 id）→ 工具交互与最终文本。

### 通用约束

- 归档原文与供成员读取的摘要分开存放；已取得片段运行中持续保全（参考 #636 原件/归档通道）。
- 清扫（`apps/internal/node/sweep.go`）不得抢先删除未移交的会话目录；恢复后不重复执行工具或推理、不重复记账（沿用既有请求号/事件 ID 去重）。
- 旧 Runner 与已有 `model_in` / `model_out` 摘要保持可读；新字段在证据缺失时如实留空，不填零。

## 调用记录关联方式

复用既有标识，不新增平行体系：

```
Team session → member（角色 id）→ 派工轮次（dispatch round）
    → CLI 启动（argv + stdin 提示 + 起止时间 + 终止状态）
        → 原生会话（Codex UUID / Claude session uuid / Pi 会话文件 id）
            → 单次模型请求（含 fallback 切换、用量、结束原因）
```

- `model_in` / `model_out` 继续作为边界记录并携带关联键；原生会话记录是对每次 CLI 启动的补全，不是替代。
- Intake 复用：Intake 的模型调用记录采用同一"启动 → 原生会话 → 请求"结构与关联键，与 Team 的归档通道一致。
- 同一成员一次调用中多次推理（工具循环）、首选失败后切换、只调工具无最终文本，都以"单次模型请求"粒度区分并记录原因。

## 验证矩阵

区分真实 CLI 与替身（stand-in）覆盖；真实样本按 Codex、Claude、Pi 分列归档回读证据。

| 场景 | 真实 CLI | 替身 |
| --- | --- | --- |
| 正常调用：提示反查、原生记录、最终文本、时间、终止状态 | 三种 CLI 各一 | argv/stdin/stdout 采集管道 |
| 一次调用多次推理（工具循环） | 至少一种 CLI 实测 | 替身多轮脚本 |
| 首选失败后切换 | fallback 路径（Claude `--fallback-model` 或 Runner fallback.go） | 注入失败替身 |
| 只调工具无最终文本 | 真实 CLI | 替身 |
| 并发成员会话互不混淆 | 真实 CLI 双成员 | 替身并发 |
| 超时 / 强制终止 / CLI 不产生日志 | 信号与超时注入 | 替身 |
| 归档暂不可用、清扫竞态、恢复后不重做 | 归档注入故障 | 替身 |
| 旧配置兼容（`--no-session` 残留、旧 Runner） | 配置迁移核对 | — |

每格记录：覆盖方式、证据位置（真实/替身）、未覆盖项如实标注。

## 缺口与未验证项

- 本文的 CLI 事实来自版本 `codex-cli 0.178.0`、`Claude Code 2.1.222`、`pi 1.7.0` 的本机离线核实；未发起真实推理调用，会话文件内部的字段级证据（用量、请求号、结束原因）待 capture 接线后在授权环境补做。
- Runner 侧 per-launch 会话目录的具体接线（flag vs 环境变量、目录命名）由 launch/journal/native 工作项定案后回填本文与 `apps/examples/*`。
