<p align="left">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/clickvibe-logo-dark.svg" />
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/clickvibe-logo-light.svg" />
    <img src="docs/assets/clickvibe-logo-light.svg" alt="ClickVibe" height="48" />
  </picture>
</p>

# ClickVibe 2.0

> **Wish-to-Delivery（从许愿到交付）**：让业务专家专注定义问题，把「写代码与交付」沉到水面以下变成无人值守的异构多 Agent 闭环。

## 愿景与核心理念

我们不希望人被困在「写代码、盯进度、处理工程琐事」里，而是让**业务专家在日常沟通工具（如飞书）里把需求讨论明白，聊完就彻底撒手，直接进入下一个业务点**——就像身边坐着一位懂技术的 CTO 与一支随时待命的研发小队：

1. **讨论即技术把控（Intake & Guardrails）**：业务人员在飞书群（如「点点」Bot）或 DSH 对话中讨论诉求；Agent 边听边默默读代码库做技术体检，用纯业务语言追问缺失的边界与验收标准，把坑在讨论阶段填平；
2. **聊明白就撒手（Contract Lock）**：需求对齐后自动沉淀为结构化 Issue / 契约，业务人员无需再盯实现细节，立刻切去推进下一个业务点；
3. **后台黑盒自治交付（Hands-Off Delivery）**：常驻调度器驱动异构多 Agent 团队（强模型 Lead 统筹 + 便宜高速 Worker 池并发施工 + 独立 Reviewer / 真实环境自验）异步完成编码、纠偏、测试与合并；
4. **严格隔离「工程问题」与「业务问题」**：依赖冲突、编译报错、Worker 重试等工程脏活在后台内部自愈（极端异常仅通知管理员），绝不拿底层技术术语打扰业务人员；只有真正的业务歧义才翻译成业务语言回问，最终把可看、可点的成品交回业务验收。

## 单一插件 + 图形化角色配置

用户只需安装一个 `clickvibe` 插件，即可在 ClickVibe Web 面板的 **「角色设置」** 中通过下拉框（或编辑 `~/.clickvibe/config.yaml`）自由为每个角色指定后端与模型，免重启热生效：

- **`planner`**（需求澄清与编排大脑）：可绑定任意 ACP Agent（如 `agy acp` / Gemini 4 Neon）、Codex、Claude Code 或 DSH 内置模型；
- **`executor`**（静默干活 Worker）：可绑定 DSH 内置模型（DeepSeek）、Pi、Codex、Claude Code 或 ACP；
- **`reviewer`**（验收把关）：默认继承 `planner`，也可单独配置交叉审查模型。

预设配置模板见 [`presets/`](presets/)。

## 常驻 Daemon（Go）

常驻服务由 [`apps/daemon/`](apps/daemon/) 构建为 Go 单二进制。它负责发现 GitHub Issue、跨仓调度、PR 交付和崩溃恢复，可独立于 DSH 运行。

- 组件边界和交付路线见 [ClickVibe 架构总纲](docs/architecture-and-daemon-design.md)，执行、配置和运维见 [Daemon 详细设计](docs/design/daemon.md)，事件驱动多 Agent 调度见 [Actor + Mailbox 调度重构设计](docs/design/actor-orchestration.md)。
- 配置见 [配置样例](apps/daemon/deploy/config.example.json)。Linux 部署使用 [systemd 单元](apps/daemon/deploy/clickvibe-daemon.service)，构建可运行 `./apps/daemon/deploy/build-linux.sh`，产物写入 `apps/daemon/dist/`。
- 在节点上用 `clickvibe-daemon --config /etc/clickvibe/config.json --status` 查看任务和待核对记录。
- 客户端接口见 [Control API 和 SSE 契约](docs/contracts/daemon-api.openapi.yaml)。

## 开发与校验

```sh
pnpm run build
pnpm run check
pnpm test
```

Go Daemon 在独立的 CI job 中校验。本地可运行：

```sh
cd apps/daemon
go vet ./...
go test ./...
```
