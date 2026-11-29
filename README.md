# ClickVibe 2.0

> **Wish-to-Delivery（从许愿到交付）**：基于 DeepSeek Harness（DSH）的开源多模型分层编排与异步交付控制面。

## 核心理念

把人 90% 的精力还给「想清楚我要什么」（讨论诉求、拍板关键取舍），把实施、自检、返工与交付彻底交给无人值守的多 Agent 闭环：

1. **随处讨论与许愿（Wish）**：在 DSH 主对话、面板或外部渠道提出目标；
2. **协调者主动调研 + 决策包（Investigate & Grill）**：`planner` 先只读调查现场，只把真正需要人类拍板的歧义整理成精简的 Decision Package；
3. **零歧义契约锁定（Contract Lock）**：人类拍板后生成带内容指纹的自包含 Contract + 任务 DAG；
4. **静默自治执行（Hands-Off Execution）**：`executor` 按 DAG 异步施工并自检，`reviewer` 对照契约把关并自动打回返工，仅契约外例外才打扰人。

## 单一插件 + 图形化角色配置

用户只需安装一个 `clickvibe` 插件，即可在 ClickVibe Web 面板的 **「角色设置」** 中通过下拉框（或编辑 `~/.clickvibe/config.yaml`）自由为每个角色指定后端与模型，免重启热生效：

- **`planner`**（需求澄清与编排大脑）：可绑定任意 ACP Agent（如 `agy acp` / Gemini 4 Neon）、Codex、Claude Code 或 DSH 内置模型；
- **`executor`**（静默干活 Worker）：可绑定 DSH 内置模型（DeepSeek）、Pi、Codex、Claude Code 或 ACP；
- **`reviewer`**（验收把关）：默认继承 `planner`，也可单独配置交叉审查模型。

预设配置模板见 [`presets/`](presets/)。

## 常驻 Daemon（`daemon/`）

`daemon/` 是从 `issue-pipeline` 整体吸收迁入的 Python 常驻自治引擎（GitHub Issues 自动抓单、SQLite WAL 持久化、进程恢复对账、多服务器独立部署），可独立于 DSH 和 Node.js 运行。入口与文档：

- 本地搭建、配置解析、`--status` 核对入口：[`daemon/README.md`](daemon/README.md)；
- 回归测试：`cd daemon && python3 -m unittest discover -s tests`（详见 daemon README）；
- Linux 部署与 systemd：单元模板 [`daemon/deploy/clickvibe-daemon.service`](daemon/deploy/clickvibe-daemon.service)，含有界停机、reload/restart 与接管/回退语义；
- 面向本仓库 `v2` 分支的执行器示例：[`daemon/docs/runner-example-clickvibe.json`](daemon/docs/runner-example-clickvibe.json)；
- 迁移接管离线演练：`daemon/scripts/migration-smoke.py`。

## 开发与校验

```sh
pnpm run build
pnpm run check
pnpm test
```

TypeScript 侧校验命令在 v2 分支以 `package.json` 现有脚本为准（`typecheck`、`build`、`test`、`lint`、`format:check`、`check:size`、`check:layers`）；迁入的 Python 检查见 daemon README，二者在 CI 中分开运行（`.github/workflows/ci.yml`）。
