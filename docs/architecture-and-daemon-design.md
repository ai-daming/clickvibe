# ClickVibe 整体架构总纲

> 本文记录 v1.x 设计，旧版源码路径相对于 [main 分支的 apps 目录](https://github.com/ai-daming/clickvibe/tree/main/apps)。

> **文档定位**：ClickVibe 整体架构说明与模块索引；各独立组件的详细设计与实施规格分别维护在 `docs/design/` 下的独立文档中。  
> **适用仓库**：`ai-daming/clickvibe`（单仓 `/apps/` 分模块）

---

## 1. 核心设计原则

ClickVibe 不是一个把聊天、队列、调度、编码、看板揉在一起的单体系统，而是**以 GitHub Issues / PRs 为唯一总线的 4 个独立可交付组件**：

1. **GitHub Issues 是唯一真源与队列（无私有队列）**：
   - 不在 Daemon 内维护需求聊天记录（Intake）或私有草稿队列；
   - 不做优先级与「现在开始 / 插队」复杂度，只有极简的「进入队列，按多 Repo 公平轮询 + FIFO + 依赖顺序消化」。
2. **默认全抓（Opt-out，而非 Opt-in）**：
   - 无论在 DSH 对话、Codex、Claude Code 还是 GitHub 网页手写 Issue，作者都不需要记住内部标签；
   - 托管仓库中**所有新创建的 Open Issue 默认进入队列**，只有明确标记排除（如 `clickvibe:ignore` / `draft` 标签）的才跳过。
3. **无头自治，零前端/零飞书硬依赖**：
   - 调度与执行引擎以**单一静态二进制（Go）**跑在任意服务器（如 `daming-ubuntu`），独立完成领单、执行、独立 Review、提 PR 与合并；不依赖 DSH，不依赖飞书。
4. **省强模型额度的异构动态调度**：
   - 强模型（Codex / Gemini 4 Neon）只做高杠杆工作（单 Issue **Lead 总控** + 外层独立 **Reviewer**）；
   - 大量编码、写单测、返工通过内置 **`cv-worker`** 动态并行派发给便宜管够的模型（如 `pi` + `glm-5.3-flash`）；
   - 双层可观测性日志与 Run Tree **同时服务于看板（人）与 Lead Agent（按需钻取日志动态纠偏）**。
5. **按需单通路人工介入（HITL）**：
   - 描述清晰的 Issue 全程静默跑通，零打扰；
   - 仅当卡住（关键歧义、`manual` 合并审批、异常待核对）时，通过任意一个反馈通路（GitHub 评论 / 飞书 / DSH 看板）找人并收回复。
6. **多机静态归属**：
   - 单机跑 1 个 Daemon 托管 N 个 Repo；多机扩展时每个 Repo 静态归属一台 Daemon，不做分布式锁。

```mermaid
flowchart LR
  subgraph C1["组件 1: 需求澄清与建单 (skills/)"]
    DSHChat["DSH 对话"]
    Codex["Codex / Claude / 网页手写"]
  end

  GH["GitHub Issues & PRs (唯一真源 / 队列 / 交付物)"]

  subgraph C2["组件 2: 自治调度与执行引擎 (daemon · Go 单二进制)"]
    Discover["Opt-out Issue 发现 & 多 Repo 公平调度"]
    Lead["Lead Agent (强模型动态总控) + cv-worker (便宜并行)"]
    Gate["独立 Review 门禁 & 合并守卫"]
    API["Control API + SSE + 双层日志/Run Tree"]
  end

  subgraph C3["组件 3: 人机反馈通路 (HITL)"]
    GHComment["GitHub 评论 (内置零依赖兜底)"]
    Feishu["feishu-bridge (可选)"]
  end

  subgraph C4["组件 4: 可视化控制台 (apps/dsh-plugin)"]
    Board["多节点看板 / Run Tree 实时流 / 热配置"]
  end

  DSHChat -->|"直接创建标准 Issue"| GH
  Codex -->|"直接创建标准 Issue"| GH
  GH <-->|"自动抓单 / 提 PR / 合并"| Discover
  Discover --> Lead --> Gate --> API
  GH <-->|"仅阻塞/审批时交互"| GHComment
  API <-->|"SSE + HTTP (可选)"| Feishu
  API <-->|"SSE + HTTP (可选)"| Board
```

---

## 2. 四个独立组件与模块文档索引

| 组件 | 仓内路径 | 核心职责 | 独立可交付 Output | 详细设计文档 |
|---|---|---|---|---|
| **组件 1：需求澄清与建单** | `skills/` | 跨仓预研、澄清需求、拆分 Sub-Issues 与 `Depends-on` 依赖 | **标准化的 GitHub Issue**（工具无关，DSH / Codex / Claude 通用） | `docs/design/skills.md`（待编写） |
| **组件 2：自治调度与执行引擎** | `daemon/` | Go 单二进制常驻引擎：多 Repo 发现与公平调度、Lead + `cv-worker` 异构动态调度、独立 Review 门禁、双层日志/Run Tree、崩溃恢复、Control API + SSE | ① **GitHub PR / 合并代码**<br>② **Control HTTP API + SSE**<br>③ **单静态二进制 + systemd 服务** | **[docs/design/daemon.md](design/daemon.md)**（已定稿） |
| **组件 3：外部人机反馈桥接** | `feishu-bridge/`（可选） | Go 单二进制独立薄服务：支持非技术人员在飞书群多轮聊天/发截图建 Issue（继承小苹果体验），并订阅 Daemon SSE 按 `quiet / compact(默认) / verbose` 三档推送进展、收回复/插话/审批合并 | ① **飞书多轮建单 → GitHub Issue**<br>② **人类回复 / 审批 / Steering 指令** | **[docs/design/feishu-bridge.md](design/feishu-bridge.md)**（已定稿） |
| **组件 4：可视化控制台** | `apps/dsh-plugin/` | DSH 插件前端：多节点全局看板、Lead/Worker Run Tree 实时过程流、Steering 插话、Repo 级模型与策略热配置、统计 | **多节点观测与控制 UI**（纯无状态消费者，关闭不影响后台） | `docs/design/dsh-plugin.md`（待编写） |

---

## 3. 单仓 `/apps/` 目录结构规划

```text
clickvibe/
├── apps/
│   ├── daemon/                      # [组件 2] Go 单二进制自治调度与执行引擎（内置 cv-worker）
│   ├── feishu-bridge/               # [组件 3 - 可选] 飞书反馈通路薄服务（消费 Daemon API/SSE）
│   └── dsh-plugin/                  # [组件 4] DSH 控制台插件（TypeScript / React）
├── skills/                          # [组件 1 + 审查协议] 跨工具共享（grill / manage-issues / clickvibe-pr-analyze）
└── docs/
    ├── architecture-and-daemon-design.md  # 本文档：整体架构总纲与模块索引
    ├── issue-contract.md                  # Issue 契约（供 $manage-issues、Lead 与 Reviewer 共用）
    ├── design/
    │   ├── daemon.md                      # 组件 2 详细设计
    │   └── feishu-bridge.md               # 组件 3 详细设计（后续各模块按此目录递增）
    └── contracts/
        └── daemon-api.openapi.yaml        # 组件 2 与组件 3/4 之间的唯一 HTTP + SSE 契约
```

---

## 4. 相对旧 `v2-fusion` 方案的关键减法

1. **砍掉 Daemon 侧 Intake 对话托管**：移除 `intakes` 表、聊天同步与 `/api/v1/intakes/*`，建单归上游任意工具。
2. **砍掉优先级与「现在开始」插队**：无 `priority`、无 `now_label`，统一多 Repo 公平轮询 + FIFO。
3. **砍掉飞书强耦合**：`daemon` 零飞书 SDK 依赖，飞书降级为独立可选的 `feishu-bridge`。
4. **砍掉 Go 侧静态 Wave 编排器**：由强模型 **Lead Agent** 通过内置 **`cv-worker`** 动态调度便宜 Worker（`glm-5.3-flash` 等），外层 Go 只守确定性骨架与独立 Review/合并门禁。
5. **Daemon 切换为 Go 单二进制**：零 CGO 纯 Go SQLite，一条命令交叉编译分发至多台服务器。

---

## 5. 自举交付路线图

1. **Stage 1（优先）**：交付并部署 **组件 2（[docs/design/daemon.md](design/daemon.md)）** 至 `daming-ubuntu`，跑通 `lead(强模型) + cv-worker(便宜模型) + reviewer(独立强模型)` 闭环。
2. **Stage 2（进入自举）**：后续的 **组件 1（`skills/`）**、**组件 3（`feishu-bridge`）** 与 **组件 4（`apps/dsh-plugin`）** 均可直接通过建 GitHub Issue 交给 `daming-ubuntu` 上的 `clickvibe-daemon` 自主开发交付。
