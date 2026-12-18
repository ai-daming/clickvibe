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

在仓库根目录构建三个程序到 `apps/dist/`：

```sh
cd apps
./build.sh
```

留在当前目录试用（前置 Go 版本见 [go.mod](apps/go.mod)，需要 Git、Python 3，以及已登录的模型 CLI，`codex` 或 `pi`）：

```sh
python3 try-local.py codex
# 或
python3 try-local.py pi
```

## 文档入口

- [apps/README.md](apps/README.md)
- [独立版设计](docs/design/standalone.md)
- [独立版团队设计](docs/design/standalone-team.md)
- [Issue 契约](docs/issue-contract.md)
