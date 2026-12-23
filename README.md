<p align="left">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/clickvibe-logo-dark.svg" />
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/clickvibe-logo-light.svg" />
    <img src="docs/assets/clickvibe-logo-light.svg" alt="ClickVibe" height="48" />
  </picture>
</p>

# ClickVibe

> **Wish-to-Delivery（从许愿到交付）**：把「写代码、修 CI、做审查、合并交付」沉到水面以下，做成 7×24 无人值守的异构多 Agent 自治工程生产线——让人类回收注意力，只保留契约与业务判断力。

## 当前开发版（dev）

当前开发版以独立运行方式工作，本地 Git 项目使用 GitSocial 承载需求与交付记录，也可另行接入 GitHub。`clickvibe-server` 与 `clickvibe-runner` 部署在同一主机：

- **`clickvibe-server`**：负责 Web Console 和飞书接入、项目与交付，不调用模型。
- **`clickvibe-runner`**：主动领单并托管团队。Lead 协调 Worker 实现，Reviewer 独立评审。
- **`clickvibe-intake`**（可选）：负责建单前的需求讨论。

v1.x 版本保留在 [`main` 分支](https://github.com/ai-daming/clickvibe/tree/main)。

## 快速试用

准备 Git、可用的模型 CLI 和一个独立的本地仓库。按[本地项目配置与启动说明](apps/README.md#跑一个本地项目)运行 Server 和 Runner。从源码构建还需要 [Go](apps/go.mod)。

在 Web Console 的「需求会话」讨论需求、预览草稿，经你明确确认后建单；未启用 Intake 时页面会提示暂时无法讨论，已有工单仍可查看和讨论。示例项目默认需要人工批准候选才会合入。

## 文档入口

- [apps/README.md](apps/README.md)
- [独立版设计](docs/design/standalone.md)
- [独立版团队设计](docs/design/standalone-team.md)
- [原生 Windows 适配设计（提案）](docs/design/windows-native.zh-CN.md)
- [Issue 契约](docs/issue-contract.md)
- [运维指南（中文）](docs/operations.zh-CN.md) / [Operations Guide (EN)](docs/operations.md)
