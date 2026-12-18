<p align="left">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/clickvibe-logo-dark.svg" />
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/clickvibe-logo-light.svg" />
    <img src="docs/assets/clickvibe-logo-light.svg" alt="ClickVibe" height="48" />
  </picture>
</p>

# ClickVibe 1.0

独立运行版可从 [启动与验收说明](apps/standalone/README.md) 进入。它使用本地 Git 和 GitSocial，也可接入 GitHub。职责、状态归属和决策记录见[统一架构设计](docs/design/standalone.md)。当前独立版启动 `clickvibe-server` 和 `clickvibe-runner`。Runner 主动领活并托管 Team，Worker 指 Team 里负责实现的 Agent。下文介绍原有版本，旧版 `clickvibe-daemon` 保持原名。

> **Wish-to-Delivery（从许愿到交付）**：把「写代码、修 CI、做审查、合并交付」沉到水面以下，做成 7×24 无人值守的异构多 Agent 自治工程生产线——让人类回收注意力，只保留契约与业务判断力。

## 为什么做 ClickVibe？

AI 写代码越来越快，但同步盯屏反而让人更累：频繁切上下文、高频微决策、疲惫后沦为“橡皮图章”。ClickVibe 选择从 **Human-in-the-Loop** 转向 **Human-on-the-Loop**：

1. **讨论即技术体检（Intake & Contract Lock）**：在飞书群（「点点」Bot）用自然语言讨论需求；Agent 边听边只读查代码库，补齐缺失边界与验收标准，锁定结构化 GitHub Issue 契约（见 [docs/issue-contract.md](docs/issue-contract.md)）后人即可彻底撒手。
2. **后台黑盒自治交付（Hands-Off Delivery）**：常驻 Go Daemon 驱动异构多 Agent 团队在独立 Git worktree 中并发施工、自动修复 CI、经过独立对抗式 Review 与真浏览器 QA 门禁，验证全绿后自动合并并关闭源 Issue。
3. **严格隔离「工程问题」与「业务问题」**：依赖冲突、编译报错、单测失败、Worker 重试等工程脏活全部在后台自愈；只有真正的业务歧义或外部环境阻塞才暂停请求人工决策。

---

## 核心组件（v1.0.0）

| 组件 | 路径 | 职责 |
| :--- | :--- | :--- |
| **Go Daemon** | `apps/daemon/` | 单二进制常驻调度器：多仓轮询与依赖门控（`Depends-on` / Sub-Issues）、Actor + Mailbox 编排、Codex 贴身监督 Pi Worker、冲突感知文件护栏、CI 失败自动诊断与有界修复、独立 Reviewer 严格基线门禁、无头 Playwright Browser QA、热升级 `shim` 无损接管与崩溃对账。 |
| **Web Console** | `apps/web-console/` | Vite + React 19 控制台 SPA，编译后通过 `//go:embed` 内嵌进 `clickvibe-daemon`：实时任务看板、SSE 日志流、Actor/Mailbox 观测、多仓库热配置、节点容量与统计视图。 |
| **Feishu Bridge** | `apps/feishu-bridge/` | 飞书机器人「点点」：需求澄清与自动建单、按 Actor 分组的实时进度卡片、合并态交付统计（总耗时/角色轮次/真实模型 Token）、群内置顶待处理汇总卡、管理员审批与对账指令。 |
| **Skills** | `skills/` | 内置 `clickvibe-grill`、`clickvibe-pr-analyze`、`clickvibe-dev-avatar` 等可复用协作与评审协议。 |

---

## 快速构建与部署

### 1. 构建 Web Console + Go 二进制

```sh
# 1) 构建内嵌 Web Console（产物输出到 apps/daemon/internal/webui/dist）
pnpm --dir apps/web-console install --frozen-lockfile
pnpm --dir apps/web-console build

# 2) 构建 Daemon 与 Feishu Bridge（可按需注入版本号）
cd apps/daemon && go build -trimpath -ldflags="-s -w -X main.version=v1.0.0" -o dist/clickvibe-daemon ./cmd/clickvibe-daemon
cd ../feishu-bridge && go build -trimpath -ldflags="-s -w -X main.version=v1.0.0" -o dist/clickvibe-feishu ./cmd/clickvibe-feishu
```

Linux 交叉编译脚本见 [apps/daemon/deploy/build-linux.sh](apps/daemon/deploy/build-linux.sh)，systemd 单元与配置样例见 [apps/daemon/deploy/](apps/daemon/deploy/)。

### 2. 运行测试

```sh
# Daemon 全量测试
cd apps/daemon && go test ./...

# Feishu Bridge 全量测试
cd apps/feishu-bridge && go test ./...

# Web Console 类型检查与单测
pnpm --dir apps/web-console check
```

---

## 设计与契约文档

- Issue 数据契约：[docs/issue-contract.md](docs/issue-contract.md)
- Daemon 详细设计：[docs/design/daemon.md](docs/design/daemon.md)
- Actor + Mailbox 多 Agent 编排：[docs/design/actor-orchestration.md](docs/design/actor-orchestration.md)
- 飞书桥接设计：[docs/design/feishu-bridge.md](docs/design/feishu-bridge.md)
- Web Console 说明：[原版控制台](apps/web-console/README.md) · [独立版控制台](docs/design/standalone.md#web-console-的两部分)
- 无头浏览器 QA：[docs/design/browser-qa.md](docs/design/browser-qa.md)
- 热升级设计：[docs/design/hot-upgrade.md](docs/design/hot-upgrade.md)
- Control API & SSE OpenAPI 契约：[docs/contracts/daemon-api.openapi.yaml](docs/contracts/daemon-api.openapi.yaml)
