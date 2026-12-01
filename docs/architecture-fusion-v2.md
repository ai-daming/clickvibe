# ClickVibe v2 × 小苹果（`issue-pipeline`）融合架构设计定稿与 Issues 拆解

> **历史归档**：本文记录 #185–#199 的 Fusion v2 方案和交付范围，下面的 Python 路径、命令和部署说明均为当时的记录。现行架构和运维入口见 [ClickVibe 架构总纲](architecture-and-daemon-design.md) 和 [Go Daemon 详细设计](design/daemon.md)。
>
> **文档定位**：原架构定稿与标准化 Issues 拆解、依赖路线图。
>
> **核心理念**：把人 90% 的精力留给「无仪式感讨论需求、跨仓预研对齐、拍板关键取舍」；一旦人放行（`"全做"` / `"去干活吧"`），人彻底撒手，由常驻在 N 台服务器上的无人值守流水线完成 Wave 并发实施、强模型逐行 Review 门禁、秒级热修与交付。  
> **GitHub Epic**：[#185](https://github.com/ai-daming/clickvibe/issues/185)（以下 14 个 Issue 已全部创建并挂载为 GitHub 原生 Sub-Issues：`#186`–`#199`）
> **当时的仓库定位**：把原 `issue-pipeline` 吸收到 `ai-daming/clickvibe` 的根目录 `daemon/` 中。

---

## 第一部分：融合架构设计定稿

### 1. 三层合龙总架构

本方案将经过实战验证的三块最佳实践合龙为 `clickvibe` 内的统一体系：

1. **交互层体感**：无表单仪式感起手、强模型跨仓深度预研并说人话汇报、极简拍板放行（`"全做"`）、执行中途允许顺手插话加约束（Steering）。
2. **常驻编排与持久层（吸收原 `issue-pipeline` 至 `daemon/`）**：GitHub Issues + 原生 Sub-Issues 为唯一需求真源、自动抓单、SQLite WAL 持久化、进程 `process_marker` 存活校验与 `unknown` 待核对状态机、多服务器联邦常驻（关掉 DSH 照样自治运行）。
3. **无人值守执行内核（实战 v2.1 SOP）**：强模型总控（拆 Wave + 签名落桩 + 逐行 Diff Review 门禁）+ 便宜高速 Worker（`pi` 并发编码、单任务 ≤ 2 文件 / ≤ 400 行、`--thinking` 分级、`--session-id` + `--resume` 秒级热修、`--mode json` NDJSON 实时流、`AGENTS.md` 硬红线）。

```mermaid
flowchart TB
  subgraph Channels["交互层（多入口 · 飞书为可选适配器）"]
    Feishu["飞书 Bot（可选）<br/>1 Thread = 1 Issue<br/>轻量聊天入口"]
    subgraph DSH["DSH ClickVibe 插件（主控台 · src/）"]
      Chat["无仪式感对话会话<br/>DSH 原生强 Agent 预研 + 一键甩后台<br/>+ 执行中顺手插话 Steering"]
      Tree["Sub-Issues 任务树<br/>AI 辅助拆分 / 依赖 / 批量入队"]
      Boards["三大看板<br/>全局看板 · 过程看板 · 统计看板"]
      Settings["多节点管理 + Repo 级角色/模型热配置"]
    end
  end

  subgraph Daemons["常驻执行层（N 台服务器 · 联邦模式 · daemon/）"]
    subgraph Node1["Node A（本机或远端服务器）"]
      API1["Control HTTP API + SSE 事件流"]
      Core1["状态机：Intake / Discovery / 并发调度 / 恢复对账"]
      Router1["Repo 级 RoleRouter<br/>intake / orchestrator / worker / reviewer"]
      Exec1["Wave 并发引擎 + pi-run (NDJSON / --resume / worktree)"]
      DB1["SQLite (WAL)"]
    end
    Node2["Node B … Node N<br/>独立常驻 Daemon（各自绑定本地环境/仓库）"]
  end

  GH["GitHub Issues & 原生 Sub-Issues + PR / CI<br/>唯一需求、父子任务与交付真源"]

  Feishu -.可选.- Core1
  DSH <-->|"HTTP + SSE (本地 / Tailscale / SSH Tunnel)"| API1
  DSH <-->|"HTTP + SSE"| Node2
  Core1 <--> GH
  Node2 <--> GH
```

---

### 2. 单仓目录结构规划（`ai-daming/clickvibe`）

```text
clickvibe/
├── daemon/                         # 吸收自 issue-pipeline 的常驻自治引擎（Python，可独立部署到 N 台服务器）
│   ├── pipeline/                   # 核心状态机、控制面 api/、RoleRouter、Wave 执行引擎、可选 channels/feishu/
│   ├── bin/merge-guard             # 合并竞争锁守卫
│   ├── skills/                     # 执行器配套脚本与基线
│   ├── tests/                      # Daemon 单元测试与契约测试
│   └── requirements.txt            # 零构建 Python 依赖
├── src/                            # DSH 主控台插件（TypeScript / React，Cordis）
│   ├── client/                     # 三大看板、Sub-Issues 树、多节点/Repo 配置页、DSH 宿主桥接
│   ├── host/                       # Multi-Node Daemon Proxy / Client 与 DSH Skill 注册
│   └── config/                     # 插件侧节点列表与环境探测
├── skills/                         # clickvibe-grill / clickvibe-pr-analyze 等统一技能规范（双端共享）
├── docs/
│   ├── architecture-fusion-v2.md   # 本文档（架构定稿与 Issues 路线图）
│   └── contracts/
│       └── daemon-api.openapi.yaml # 仓内唯一 HTTP + SSE API 契约真源
└── tests/                          # DSH 插件侧测试与契约测试
```

---

### 3. 关键架构决策（已全部拍板）

| 决策点 | 定稿结论 |
|---|---|
| **单仓收口与语言** | **单仓 `ai-daming/clickvibe`，内部分层不重写**：把 `issue-pipeline`（Python）完整吸收进 `clickvibe/daemon/` 作为常驻自治核心；`clickvibe/src/`（TypeScript / React）卸掉本地 `WishEngine` 与必填问卷卡片，演进为多节点 DSH 主控台插件；两者通过仓内唯一的 `docs/contracts/daemon-api.openapi.yaml` 契约协作。 |
| **零飞书独立运行** | **飞书是可选适配器**。`config.json` 允许 `bots` 为空（无飞书密钥、不启飞书长连接）；`auto_discovery` 支持纯 DSH 路由（新 Issue 进入 Daemon，进度和提问先持久化，再由控制面经 SSE 推到 DSH 全局看板 Attention 栏）。 |
| **多服务器拓扑** | Phase 1 采用 **联邦节点（Federated Daemons）**：每台服务器独立部署运行 `daemon/`（管各自绑定的仓库、本地环境、并发槽位 `workers`）；DSH 插件配置节点列表做跨节点聚合与按仓库路由。 |
| **Sub-Issues vs Wave 粒度** | **两层严格分开**：<br>1. **GitHub 原生 Sub-Issue** = 业务可独立验收/合并的交付单元（1 Sub-Issue ↔ 1 PR，人类和看板可见，支持 `Depends-on: #N` 依赖调度）。<br>2. **Wave 子任务** = 单个 Issue 实施时的内部并行切片（≤ 2 文件 / ≤ 400 行，共享同一 PR 分支，仅 Daemon 与过程看板可见，不建 GitHub Issue）。 |
| **模型与后端路由** | 沿用 `v2` 图形化自选设计，支持 **全局默认 → 节点覆盖 → GitHub Repo 级覆盖** 三层继承，免重启热生效；按 `intake / orchestrator / worker / reviewer` 四个角色独立配置后端（`pi / codex / claude / acp / dsh`）与模型。 |
| **对话驱动方式** | DSH 会话由 **DSH 原生强 Agent + `clickvibe` Skill + Daemon API 工具** 驱动（自由预研、说人话、富交互）；建单、查重、入队、执行、恢复的单一真源收口在 Daemon。飞书保留原 `intake_intent.py` 轻量循环。 |
| **执行中途插话（Steering）** | 区分两类：<br>1. **软约束/偏好（Steering）**（如“长文件顺便重构”）：不打断、不重置，注入下一 Wave 或热修上下文，支持一键沉淀到 `AGENTS.md`。<br>2. **目标/范围变更（Scope Change）**：更新契约、使旧审查失效、与合并串行协调。 |
| **最后一公里合并策略** | 按项目（Repo）分级配置 `merge_policy`：`auto-if-green`（Review 过 + CI 绿 + `merge-guard` 无冲突则自动合并）或 `manual`（停在 `ready_to_merge`，进 DSH 全局看板 **Attention** 栏由人一键合并）。 |

---

### 4. 无人值守执行内核标准 SOP（`daemon/` 执行层）

1. **Wave 1 签名落桩**：`orchestrator` 拆出 Wave 计划后，Wave 1 先落 Schema 变更与跨模块函数签名 stub，消除 Wave 2 并发编译打架。
2. **单任务硬边界**：每个 Wave 子任务严控 **≤ 2 文件、≤ 400 行变更**；任务书统一写文件，用目标 CLI 已验证的文件输入方式传入。
3. **`--thinking` 按难度分级**：机械/Schema/OpenAPI/CRUD 用 `low`，常规逻辑用 `medium`，核心并发/架构用 `high`。
4. **命名 Session + `--resume` 秒级热修**：每个子任务绑定 `--session-id <task-id>-w<wave>-<subtask>`；`reviewer` 门禁打回缺陷时用目标 CLI 的定向恢复接口继续原会话，并使用低思考档。
5. **秒级透明流式进度**：`pi -p --mode json` 实时解析 NDJSON（Turn、读/改文件、bash 命令、耗时、Token），落库 `progress_runs` 并通过 SSE 推送给 DSH 过程看板（飞书侧继续聚合为定时进度更新）。
6. **强模型逐行 Review 门禁 + `AGENTS.md` 硬红线**：每个 Wave 及 PR 结束由 `reviewer` 执行 `skills/clickvibe-pr-analyze` 协议逐行审查 Diff 与 `AGENTS.md` 规范（如单文件 ≤ 600 行、只拆不涨、防静默错误）。

---

### 5. DSH 三大一级看板设计

在 `src/client/` 现有 `OccupiedPanel` 基础上重构为三个一级视图（所有数据来自多节点 Daemon 聚合）：

1. **全局看板（Macro Board）**：
   - 四栏：**需要我（Attention）**（收集中的 Intake、Spec 等待答复、异常待核对 `unknown/reconcile/blocked`、`manual` 策略的 `ready_to_merge`，红点只统计此栏）｜**无人值守中（Running）**｜**排队/等依赖（Queued / Waiting Deps）**｜**近期交付（Merged）**。
   - 支持 **平铺视图 ↔ 父子 Sub-Issues 树视图** 切换，支持一键跳入对应 DSH 会话。
2. **过程看板（Process & Live Execution）**：
   - 完整时间线：Intake 对话 → Spec 契约（含 revision diff）→ 各 Wave 并发子任务实时 NDJSON 活动流 → `reviewer` 逐行审查报告 → 合并记录。
   - 内置 **Steering 软约束输入框** 与 **可视化恢复操作按钮**（替代原 CLI `--resume-spec / --resume-job / --resolve-unmerged / --retry-discovery`，并支持 `approve_merge`）。
3. **统计看板（Analytics）**：
   - 核心指标：**人机时间比**（人花在 Intake/答复的时长 vs 机器无人值守执行时长）。
   - 吞吐与周期（日/周合并数、Lead Time、自动抓单 vs 主动建单占比）。
   - 质量与返工（Review 平均轮次、首轮通过率、热修耗时、阻塞原因分布）。
   - 多节点并发利用率与各阶段/各模型 Token 及花费。

---

### 6. Control API & SSE 契约概要

| 分组 | 端点 | 用途 |
|---|---|---|
| **节点与配置** | `GET /api/v1/node/info` | 节点名、版本、健康状态、并发槽位 `used/capacity`、托管 Repo 列表、可用后端/模型探测 |
| | `GET / PUT /api/v1/repos/{owner}/{repo}/config` | 读写该 Repo 的角色模型路由、`merge_policy`、自动发现与并发配置（热生效） |
| **对话与收集** | `POST /api/v1/intakes` | 创建收集会话（`channel: "dsh"`，绑定 `dsh_session_id`） |
| | `POST /api/v1/intakes/{id}/messages` | 追加讨论内容/附件引用 |
| | `POST /api/v1/intakes/{id}/promote` | 人明确放行后，查重并创建 GitHub Issue（或挂父 Issue 为 Sub-Issue）并入队 |
| **任务与控制** | `GET /api/v1/tasks` · `GET /api/v1/tasks/{id}` | 聚合任务列表与详情（含 Sub-Issue 关系、Wave 进度、审查报告、待核对状态） |
| | `POST /api/v1/tasks/{id}/steer` | 运行中注入软约束（`kind: "steering" \| "scope_change"`） |
| | `POST /api/v1/tasks/{id}/reply` | 提交 Spec 阻塞问题答复 |
| | `POST /api/v1/tasks/{id}/actions/{action}` | `resume` / `resolve_unmerged` / `approve_merge` / `cancel` / `retry_discovery`。#189 提供动作入口，#191 完成审批合并行为 |
| **Sub-Issues** | `GET /api/v1/issues/{owner}/{repo}/{num}/tree` | 读取原生 Sub-Issues 树及各子项流水线状态与依赖 |
| | `POST /api/v1/issues/{owner}/{repo}/{num}/sub-issues/batch` | 批量创建原生 Sub-Issues 并写入 `Depends-on` 依赖 |
| **实时与统计** | `GET /api/v1/events/stream`（SSE） | 推送状态跃迁、Wave 实时 NDJSON 进度（Turn/file/bash/token）、Attention 提醒 |
| | `GET /api/v1/stats?range=7d\|30d` | 人机时间比、吞吐、Review 轮次、节点负载与成本统计 |

---

## 第二部分：可执行 Issues 拆解清单与依赖关系（全部归属 `ai-daming/clickvibe`）

> **使用说明**：以下 **14 个 Issue（[#186](https://github.com/ai-daming/clickvibe/issues/186) (`ISS-00`) ~ [#199](https://github.com/ai-daming/clickvibe/issues/199) (`ISS-13`)）** 全部归属 `ai-daming/clickvibe`，均可作为独立可验收、独立开 PR 合并的交付单元（并可统一挂在一个父 Epic Issue 下作为 GitHub 原生 Sub-Issues）。每个 Issue 实施时，若内部改动涉及多模块，执行 AI 应按 **Wave 并发 SOP（单子任务 ≤ 2 文件 / ≤ 400 行、单文件 ≤ 600 行）** 自行切片。

### 1. 依赖关系图（DAG）

```mermaid
flowchart LR
  subgraph P0["Phase 0 · 收口与契约"]
    I00["#186 ISS-00<br/>吸收 issue-pipeline 至 daemon/"]
    I01["#187 ISS-01<br/>锁定 OpenAPI / SSE 契约"]
  end

  subgraph P1["Phase 1 · Daemon 控制面与解耦 (daemon/)"]
    I02["#188 ISS-02<br/>零飞书运行 & DSH 自动发现路由"]
    I03["#189 ISS-03<br/>Daemon HTTP API + SSE 事件流"]
    I04["#190 ISS-04<br/>channel=dsh 收集 + Steering 软约束"]
    I05["#191 ISS-05<br/>Repo 级 RoleRouter & merge_policy"]
    I06["#192 ISS-06<br/>阶段时间戳 & Token/Cost 统计指标"]
  end

  subgraph P2["Phase 2 · DSH 主控台重构 (src/)"]
    I07["#193 ISS-07<br/>Multi-Node Client & 卸掉本地 WishEngine"]
    I08["#194 ISS-08<br/>全局看板 & 过程看板 + 可视化恢复"]
    I09["#195 ISS-09<br/>DSH 自由对话桥接 & Skill + Steering"]
    I10["#196 ISS-10<br/>Repo 级模型热配置 & 统计看板"]
  end

  subgraph P3["Phase 3 · Wave 并发执行内核 (daemon/)"]
    I11["#197 ISS-11<br/>Wave 并发引擎 + pi-run NDJSON + --resume 热修"]
    I12["#198 ISS-12<br/>强模型逐行 Review 门禁 (pr-analyze)"]
  end

  subgraph P4["Phase 4 · Sub-Issues 树与依赖调度 (daemon/ + src/)"]
    I13["#199 ISS-13<br/>GitHub 原生 Sub-Issues 读写 & 依赖调度 + DSH 树视图"]
  end

  I00 --> I02
  I01 --> I02
  I01 --> I03
  I01 --> I07

  I02 --> I03
  I03 --> I04
  I03 --> I05
  I03 --> I06

  I03 --> I08
  I04 --> I09
  I05 --> I10
  I06 --> I10

  I07 --> I08
  I07 --> I09
  I07 --> I10

  I04 --> I11
  I05 --> I11
  I11 --> I12

  I08 --> I13
  I11 --> I13
```

---

### 2. 推荐并行推进波次表

| 波次 | 可并行执行的 Issues | 说明 |
|---|---|---|
| **Wave 0** | [#186](https://github.com/ai-daming/clickvibe/issues/186) (`ISS-00`) ∥ [#187](https://github.com/ai-daming/clickvibe/issues/187) (`ISS-01`) | 把 `issue-pipeline` 吸收进 `daemon/`，同时落盘唯一 API/SSE 契约 |
| **Wave 1** | [#188](https://github.com/ai-daming/clickvibe/issues/188) (`ISS-02`)（`daemon/`）∥ [#193](https://github.com/ai-daming/clickvibe/issues/193) (`ISS-07`)（`src/`） | Daemon 零飞书解耦与 DSH Multi-Node Client 并行起步 |
| **Wave 2** | [#189](https://github.com/ai-daming/clickvibe/issues/189) (`ISS-03`)（`daemon/`） | 暴露 Daemon HTTP + SSE 底座 |
| **Wave 3** | [#190](https://github.com/ai-daming/clickvibe/issues/190) (`ISS-04`) ∥ [#191](https://github.com/ai-daming/clickvibe/issues/191) (`ISS-05`) ∥ [#192](https://github.com/ai-daming/clickvibe/issues/192) (`ISS-06`)（`daemon/`）∥ [#194](https://github.com/ai-daming/clickvibe/issues/194) (`ISS-08`)（`src/`） | Daemon 三条能力线 + DSH 全局/过程看板 4 路并行 |
| **Wave 4** | [#195](https://github.com/ai-daming/clickvibe/issues/195) (`ISS-09`) ∥ [#196](https://github.com/ai-daming/clickvibe/issues/196) (`ISS-10`)（`src/`）∥ [#197](https://github.com/ai-daming/clickvibe/issues/197) (`ISS-11`)（`daemon/`） | DSH 自由对话/统计/配置与 Daemon Wave 执行内核并行落地 |
| **Wave 5** | [#198](https://github.com/ai-daming/clickvibe/issues/198) (`ISS-12`)（`daemon/`） | 接入强模型逐行 Review 门禁与 `--resume` 自动热修闭环 |
| **Wave 6** | [#199](https://github.com/ai-daming/clickvibe/issues/199) (`ISS-13`)（`daemon/` + `src/`） | 上线 GitHub 原生 Sub-Issues 树、依赖调度与 DSH 拆分界面。前置满足后可与 #198 并行 |


### 3. 跨 Issue 交付与联验

- #190 提供单条 GitHub 父子关联及失败对账，#199 按同一语义扩展批量和依赖调度。
- #189 交付通用动作入口，#191 完成审批挂起、放行及合并，与 #198 联验当前审查证据。
- #194 使用契约样本完成看板基础验收，完整状态与 #190、#191、#197、#198、#199 联验。#195 的过程看板答复入口与 #194 联验。
- #192 的统计口径先用固定样本验证，随后与 #197、#198 联验真实 Wave 用量和审查记录，由 #196 验证最终汇总。
- #198 和 #199 在各自前置完成后可并行。直接实施前置仍以各 Issue 的依赖段为准。

### 4. Epic 端到端验收

- [ ] [外部] 在真实 DSH 宿主、无飞书配置的独立 Linux Daemon 和测试 GitHub 仓库中，讨论并明确放行一个带前置关系的需求。确认只创建预期的 Issue、原生父子关联及目标分支 PR。关闭 DSH 后，Daemon 仍能领单、推进 Spec 并记录进度与待答复事项。
- [ ] [外部] 重新打开 DSH 后，过程看板补齐断开期间的状态和事件。用原会话答复一次 Spec 追问并继续执行 Wave，再提交一条 Steering，确认它进入约定的后续 Wave 或热修。用受控缺陷验证审查打回、原子任务会话热修和复审。
- [ ] [外部] 上游 PR 进入 `ready_to_merge` 后释放槽位，人工批准前保持未合并，下游等待且不占槽位。批准后核对当前 SHA、契约和所需 CI，再合并上游 PR。下游只入队一次，父 Issue 进度与 GitHub 事实一致。
- [ ] [外部] 连接两个真实 Daemon 节点，核对同名本地任务 ID 不串单、离线节点保留可辨识状态、写操作发往 Repo 的执行节点。记录节点版本、GitHub Issue/PR、测试与审批证据以供复核。

---

### 5. Issues 详细清单

#### Phase 0 · 单仓收口与契约先行

##### [#186](https://github.com/ai-daming/clickvibe/issues/186) `ISS-00` 将 `issue-pipeline` 整体吸收迁入 `clickvibe/daemon/`
- **模块范围**：`daemon/`（迁移自 `/Users/yinwm/work/issue-pipeline`）
- **依赖**：无
- **目标**：完成单仓收口，将原 `issue-pipeline` 的 `pipeline/`、`bin/merge-guard`、`skills/`、`tests/`、`requirements.txt`、`config.example.json` 迁入 `clickvibe/daemon/`，统一 Python/TS 仓库的 `.gitignore`、CI/本地测试命令与文档入口。
- **验收标准**：
  - 在 `clickvibe/daemon/` 下直接运行原有全部 pytest/unittest 回归测试全绿；
  - 原 `clickvibe` 的 `pnpm run build`、`pnpm run check`、`pnpm test` 零破坏；
  - 在受支持的 Linux 上，Python 服务可通过 systemd 独立启动，无需 DSH 或 Node.js。
  - 记录迁移前 v2 的检查结果与缺失命令，确认 v2 的 CI 用当前有效命令覆盖 TypeScript 构建和校验，并能单独运行迁入后的 Python 检查。验收记录能区分原有基线失败与迁移回归。
  - 用已有 SQLite、工作树、附件、Agent 会话和凭据路径的样本做接管与回退演练。旧服务停领后再启动新服务，确认无重复领单，既有任务能继续或进入可核对状态，工作现场可恢复。
  - [外部] 在受支持的 Linux 上验证 systemd 启动与重启。Python 服务本身可独立于 DSH 和 Node.js 启动，使用 `pi` 时按目标环境提供其 Node.js 运行时，并跑通一次执行器调用。
  - 为本 Epic 的交付显式设置 PR 目标分支为 `v2`，验收核对工作分支与 PR base，不依赖 `dev` 或默认分支推断。

##### [#187](https://github.com/ai-daming/clickvibe/issues/187) `ISS-01` 定义并锁定 Daemon Control API & SSE 契约（OpenAPI 3.1）
- **模块范围**：`docs/contracts/daemon-api.openapi.yaml`
- **依赖**：无
- **目标**：编写仓内唯一的 HTTP + SSE 契约文件，钉死本文第一部分第 6 节全部端点、请求/响应 Schema、错误码、Bearer Token 鉴权以及 SSE 事件格式（`task.updated` / `wave.progress` / `attention.changed` / `node.heartbeat`）。
- **验收标准**：
  - OpenAPI 3.1 语法校验通过，含完整示例 payload；
  - 覆盖节点信息、Repo 级配置、Intake/Promote、Tasks/Actions、Steering、Sub-Issues 树、SSE 流、Stats 八大模块；
  - 明确区分 `channel: "feishu" | "dsh"` 与 `merge_policy: "auto-if-green" | "manual"` 枚举。
  - 契约定义稳定的节点、任务和 Repo 身份，给出相同本地任务 ID 的跨节点示例，明确状态、可用动作及 409 条件，并定义建单、附加父 Issue 和其他重试写操作的幂等与待核对语义。
  - 明确 SSE 事件 ID、顺序、断线补齐或重新读取快照的行为，给出可断线重放的事件样例。契约同时说明尚未接入的动作如何响应。
  - 提供 Python 服务和 TypeScript 客户端可共用的请求、响应与事件样本。#187 校验契约和样本，#189、#193 各自用样本验证实现。

---

#### Phase 1 · Daemon 控制面、零飞书解耦与基础数据（`daemon/`）

##### [#188](https://github.com/ai-daming/clickvibe/issues/188) `ISS-02` 飞书渠道可选化与 `auto_discovery` 纯 DSH 路由
- **模块范围**：`daemon/pipeline/config.py`, `daemon/pipeline/app.py`, `daemon/pipeline/discovery.py`，以及 Spec 领单、反馈和进度记录入口
- **依赖**：[#186](https://github.com/ai-daming/clickvibe/issues/186) (`ISS-00`), [#187](https://github.com/ai-daming/clickvibe/issues/187) (`ISS-01`)
- **目标**：解除对飞书配置的硬依赖，使 `daemon/` 在零飞书环境下可独立启动并完整运行。
- **范围**：
  - 允许 `bots` 为空对象或省略；无飞书配置时跳过飞书 secret 校验、Client 初始化与长连接监听进程。
  - `auto_discovery` 支持 `channel: "dsh"`（无需 `bot`/`chat`），抓到新 Issue 直接创建任务并入队进入 Spec，跳过飞书群首条消息发送与话题绑定。
  - 保留飞书全部现有行为与回归测试零破坏。
- **验收标准**：
  - 不含 `bots` 和 `feishu-app-secret` 的配置可正常启动服务并跑通 `auto_discovery`；
  - 原有飞书相关全部单测继续全绿。
  - 分别以省略 `bots` 和显式空对象启动。GitHub 新 Issue 经扫描、入库和真实 Spec 领单入口推进，全程无需飞书密钥、客户端、长连接或话题占位。
  - Spec 能完成入队，或者将追问、阻塞和待核对原因持久化供控制面读取。重启后从检查点继续且同一 Issue 不重复入队。与 #189/#190 联验读取、推送和答复，#188 先验证持久化出口。

##### [#189](https://github.com/ai-daming/clickvibe/issues/189) `ISS-03` Daemon Control HTTP API + SSE 事件流服务
- **模块范围**：`daemon/pipeline/api/`
- **依赖**：[#187](https://github.com/ai-daming/clickvibe/issues/187) (`ISS-01`), [#188](https://github.com/ai-daming/clickvibe/issues/188) (`ISS-02`)
- **目标**：按 [#187](https://github.com/ai-daming/clickvibe/issues/187) (`ISS-01`) 契约暴露只读查询、操作指令与实时 SSE 流。
- **范围**：
  - `GET /api/v1/node/info`（节点信息、槽位占用、托管仓库、健康状态）
  - `GET /api/v1/tasks`、`GET /api/v1/tasks/{id}`
  - `POST /api/v1/tasks/{id}/reply`、`POST /api/v1/tasks/{id}/actions/{resume|resolve_unmerged|approve_merge|cancel|retry_discovery}`（复用现有恢复与对账原语，`approve_merge` 在本项交付通用动作入口）
  - `GET /api/v1/events/stream`（SSE 推送状态变更与 `progress_runs` 增量事件）
  - Bearer Token 鉴权中间件（默认仅绑定 `127.0.0.1` 或配置指定地址）。
- **验收标准**：
  - 离线 HTTP + SSE 集成测试覆盖全部端点与 401/404/409 错误码；
  - 与 systemd 常驻运行兼容，不阻塞主调度循环。
  - 验证 HTTP 动作能定位正确的 Spec、Job 或发现记录。运行中的进程重复恢复不会启动第二个进程，远端结果不明时保持可核对，重试及取消覆盖无效状态和在途进程。
  - HTTP 与 SSE 集成测试覆盖非法请求、401/404/409、事件断线补齐或重新取快照、以及多个连接下调度循环仍可推进。
  - `approve_merge` 的路由和能力未就绪时的响应按 #187 验证。真正的人工审批、合并保护及远端结果对账由 #191 验收，与 #198 联验当前审查证据。

##### [#190](https://github.com/ai-daming/clickvibe/issues/190) `ISS-04` 新增 `channel="dsh"` 收集通道与执行中 Steering 软约束
- **模块范围**：`daemon/pipeline/intake*.py`, `daemon/pipeline/core.py`, `daemon/pipeline/api/` 及 GitHub 单条父子关联入口
- **依赖**：[#189](https://github.com/ai-daming/clickvibe/issues/189) (`ISS-03`)
- **目标**：让 DSH 会话和飞书共用同一套 Intake/Task 状态机，并支持执行中顺手插话注入约束。
- **范围**：
  - SQLite 新增 `steering_notes` 表（`task_id, kind, sender, text, applied_wave, created_at`）；`intakes` / `tasks` 支持记录 `dsh_session_id`。
  - 实现 `POST /api/v1/intakes`、`POST /api/v1/intakes/{id}/messages`、`POST /api/v1/intakes/{id}/promote`（复用查重、摘要、建单逻辑，支持指定 `parent_issue`）。
  - 实现 `POST /api/v1/tasks/{id}/steer`：`kind="steering"` 落库待注入不打断当前执行；`kind="scope_change"` 走现有契约更新与旧审查失效逻辑。
- **验收标准**：
  - 单测覆盖“DSH 创建 Intake → 追加消息 → 放行 Promote 建单 → 运行中注入 Steering → 后续阶段读到约束”完整闭环；
  - 飞书渠道不受影响。
  - 同一 DSH 会话中重复 Promote，或任务已被自动发现时，复用同一个 Issue 和任务。指定 `parent_issue` 时，#190 提供单条原生关联及读回/对账，部分成功后的重试不会重复建单或关联，供 #199 批量路径复用。
  - 分别验证软约束进入下一 Wave 或热修且不打断当前执行，以及范围变更在旧审查已通过时提升契约版本、使旧审查失效并与合并串行。重启后两类记录仍可追踪。

##### [#191](https://github.com/ai-daming/clickvibe/issues/191) `ISS-05` Repo 级 RoleRouter 与分级 `merge_policy` 热配置
- **模块范围**：`daemon/pipeline/runner.py`, `daemon/pipeline/config.py`, `daemon/pipeline/api/`
- **依赖**：[#189](https://github.com/ai-daming/clickvibe/issues/189) (`ISS-03`)
- **目标**：把原写死在 `runner.json` 的单一 `agent_cli` + 固定模型，升级为按 **全局 → 节点 → GitHub Repo** 三层继承的多角色后端路由与合并策略。
- **范围**：
  - 定义 `intake / orchestrator / worker / reviewer` 四角色配置模型（支持 `pi / codex / claude / acp` 后端、模型名与默认 thinking 档位）。
  - 实现 `GET / PUT /api/v1/repos/{owner}/{repo}/config`（持久化并免重启热生效）与节点本地可用后端/模型探测。
  - 完善 `merge_policy: "manual"` 状态流转：Review 过 + CI 绿后停在 `ready_to_merge` 并释放并发槽位，收到 `approve_merge` 后再走 `merge-guard` 合并。
- **验收标准**：
  - 两个不同 Repo 可在同一 Daemon 上独立配置不同 `orchestrator`/`reviewer` 模型及不同 `merge_policy`；
  - `manual` 模式下绝不自动合并且释放执行槽位；`approve_merge` 校验状态后再合并。
  - 验收全局、节点与 Repo 的实际生效配置，以及热配置对后续运行的作用时点。明确 `dsh` 后端运行位置、支持条件和宿主离线行为。仅展示节点实际可用的后端和模型。
  - `ready_to_merge` 释放槽位，重复审批仅触发一次合并。外部合并可对账，红灯、检查未完成、head/base 或契约变化时不得使用旧结论合并。通过 `merge-guard` 核验并记录相关结果。
  - 保留旧执行器的审查证据路径用于本项验收。#198 完成后联验新审查证据、当前 SHA、契约、CI 与审批合并的闭环。

##### [#192](https://github.com/ai-daming/clickvibe/issues/192) `ISS-06` 阶段耗时时间戳与 Token / 成本统计聚合
- **模块范围**：`daemon/pipeline/core.py`, `daemon/pipeline/api/`
- **依赖**：[#189](https://github.com/ai-daming/clickvibe/issues/189) (`ISS-03`)
- **目标**：补齐统计看板所需的底层指标数据并暴露 `GET /api/v1/stats`。
- **范围**：
  - 在 SQLite 补录关键阶段时间戳（`intake_started_at`、`promoted_at`、`waiting_human_seconds`、`running_seconds`、`merged_at`）及每次模型调用的 `role / model / input_tokens / output_tokens / cache_tokens / cost_usd`。
  - 实现 `GET /api/v1/stats?range=7d|30d`，返回人机时间比、日/周合并吞吐、Lead Time、Review 平均轮次与首轮通过率、阻塞原因分布、各节点/各阶段 Token 与花费。
- **验收标准**：
  - 老 SQLite 库平滑无损迁移（`ALTER TABLE` 幂等）；
  - 多状态测试样本验证各项统计口径准确无误。
  - 用固定事件与可计算的样本验收等待人、机器运行、并行时段及日/周窗口的口径。区分费用为零与价格未知，历史缺值保持可辨识，重复事件或重启不重复计费。
  - API 提供足够的计数、时长和窗口信息，使 #196 能按分子分母聚合多节点比率。与 #197、#198 联验实际产生的一次 Wave 调用、一次热修及复审记录。

---

#### Phase 2 · DSH 主控台重构（`src/`）

##### [#193](https://github.com/ai-daming/clickvibe/issues/193) `ISS-07` 引入 Multi-Node Daemon Client 并剥离 DSH 进程内 `WishEngine`
- **模块范围**：`src/host/`, `src/client/`, `src/engine/`
- **依赖**：[#187](https://github.com/ai-daming/clickvibe/issues/187) (`ISS-01`)
- **目标**：将 DSH 插件从“本机单进程执行器”转型为“多服务器联邦控台客户端”。
- **范围**：
  - 新增 `src/host/daemon-proxy.ts` 与 `src/client/daemon-client.ts`：管理 N 个节点配置（`id / name / baseUrl / token`）、健康检查、跨节点数据聚合、按 Repo 路由写操作、SSE 断线重连。
  - 移除或归档原进程内 `WishEngine` 执行循环与必填 `DecisionPackage` 阻塞表单；保留 `slots`、`dsh-bridge.ts`、`skills/` 与环境探测能力。
- **验收标准**：
  - 配置 2 个模拟 Daemon 节点（含 1 个离线节点）时，聚合列表正常渲染在线节点并标示离线节点；
  - `pnpm run build`、`pnpm run check`、`pnpm test` 全绿。
  - 以两节点相同本地任务 ID、同 Repo 重复声明和目标节点离线为样本，证明聚合无串单，写操作只能由明确持有该 Repo 的节点处理，自动发现不会在两台节点重复领单，离线也不会默默转发到其他节点。SSE 重连后补齐或重取状态。
  - 用一条历史 Wish 和一条在途 Wish 验证切换。旧记录可查阅，在途任务有可核对的归属，旧本地执行入口与 Daemon 不会同时推进同一 GitHub Issue。

##### [#194](https://github.com/ai-daming/clickvibe/issues/194) `ISS-08` 重构 DSH 面板为「全局看板」与「过程看板」+ 可视化恢复
- **模块范围**：`src/client/views/`, `src/client/panel.tsx`
- **依赖**：[#189](https://github.com/ai-daming/clickvibe/issues/189) (`ISS-03`), [#193](https://github.com/ai-daming/clickvibe/issues/193) (`ISS-07`)
- **目标**：把 `OccupiedPanel` 升级为飞书无法提供的宏观与过程控制面。
- **范围**：
  - **全局看板**：四栏（需要我 Attention / 无人值守中 Running / 排队与等依赖 / 近期交付 Merged）；侧边栏红点计数仅统计 Attention 栏（含 `ready_to_merge`、`unknown`、`awaiting_reply`）。
  - **过程看板**：阶段时间线、消费 SSE 展示实时活动流（Turn / 文件 / 命令 / 耗时 / Token）、渲染 `pr-analyze` 审查报告、提供带风险确认的可视化操作按钮（恢复、标记未合并、一键审批合并、取消）。
  - 卡片一键跳转关联的 DSH 会话或 GitHub Issue/PR。
- **验收标准**：
  - 前端组件测试覆盖四栏分类、SSE 增量更新、Attention 计数与操作按钮调用；
  - 每个视图文件严格控制在 ≤ 600 行。
  - 验证状态映射、计数和可用动作的一致性。对照原 CLI 明确哪些待核对情况可在看板处理，未接入的情况展示具体原因与可用恢复入口。断线后恢复的视图与服务端快照一致。
  - 用契约样本完成基础验收。随后与 #190、#191、#197、#198、#199 联验真实的 Intake/追问、待审批、Wave、审查报告、等依赖状态与过渡。向 #195 提供过程看板的答复入口。

##### [#195](https://github.com/ai-daming/clickvibe/issues/195) `ISS-09` DSH 无仪式感自由对话桥接、`clickvibe` Skill 与运行中 Steering
- **模块范围**：`src/host/skill.ts`, `src/client/dsh-bridge.ts`, `src/client/index.tsx`
- **依赖**：[#190](https://github.com/ai-daming/clickvibe/issues/190) (`ISS-04`), [#193](https://github.com/ai-daming/clickvibe/issues/193) (`ISS-07`)
- **目标**：把“无表单预研 → 极简拍板 → 中途插话”的丝滑体验原生接入 DSH，并与 Daemon 双向打通。
- **范围**：
  - 重写 `src/host/skill.ts` 中的 `clickvibe` skill：指导 DSH 原生强 Agent 先自由跨仓预研、说人话对齐、一次最多提一个关键歧义、绝不弹长问卷；仅在人明确放行时调用 Promote 接口移交 Daemon。
  - 升级输入框快捷按钮（`conversation.input.left`）：支持将当前对话一键沉淀为 Intake / Promote 或对当前绑定任务发送 Steering 软约束。
  - 当 Daemon 在 Spec 阶段有阻塞追问时，过程看板与对应 DSH 会话支持直接答复（可选快捷建议气泡 + 自由输入）并回写 `POST /tasks/{id}/reply`。
- **验收标准**：
  - 端到端 mock 测试跑通“自由对话 → 一键放行建单 → 后台运行 → 中途发送 Steering → Spec 追问回流答复”全流程。
  - [外部] 在真实 DSH 宿主中沿原生对话与输入框入口验收。传递已确认的讨论上下文并验证草稿之外的必要信息已送达，明确放行后只建一单，重复触发回到同一任务。Spec 追问回到原 `dsh_session_id`，答复能继续执行，中途 Steering 发往绑定任务。
  - 过程看板内的答复入口与 #194 联验。#195 的 Skill、会话绑定及答复 API 可先用契约样本验证。

##### [#196](https://github.com/ai-daming/clickvibe/issues/196) `ISS-10` DSH Repo 级模型热配置界面与「统计看板」
- **模块范围**：`src/client/views/settings-view.tsx`, `src/client/views/analytics-view.tsx`
- **依赖**：[#191](https://github.com/ai-daming/clickvibe/issues/191) (`ISS-05`), [#192](https://github.com/ai-daming/clickvibe/issues/192) (`ISS-06`), [#193](https://github.com/ai-daming/clickvibe/issues/193) (`ISS-07`)
- **目标**：让用户在图形界面按节点与 GitHub Repo 自由选配角色模型，并量化人机协作效率。
- **范围**：
  - **Settings 升级**：新增“节点管理（增删改测连）” + “按 Repo 配置 `intake / orchestrator / worker / reviewer` 后端与模型及 `merge_policy`”，拉取对应节点的可用模型列表，保存后热生效。
  - **统计看板**：展示人机时间比、交付吞吐趋势、Review 平均轮次与首轮通过率、阻塞原因分布、各节点槽位利用率与 Token/费用拆解。
- **验收标准**：
  - 切换不同 Repo 时正确显示继承值与覆盖值，保存后通过 API 落盘到对应节点；
  - 统计看板在空数据、单节点、多节点聚合下均正确渲染。
  - 设置写入正确的节点和 Repo。模型目录来自目标节点，清除 Repo 覆盖后显示继承值，模拟快速切换 Repo 时仍不会串写。
  - 用两个样本量不同的节点验证加权汇总，展示离线节点时的统计范围、缺失费用和数据窗口。与 #192 的真实采集联验。

---

#### Phase 3 · 无人值守 Wave 并发执行内核（`daemon/`）

##### [#197](https://github.com/ai-daming/clickvibe/issues/197) `ISS-11` Wave 并发执行引擎、`pi --mode json` 实时流与 `--session-id` 热修
- **模块范围**：`daemon/pipeline/wave*.py`, `daemon/pipeline/runner.py`, `daemon/skills/`
- **依赖**：[#190](https://github.com/ai-daming/clickvibe/issues/190) (`ISS-04`), [#191](https://github.com/ai-daming/clickvibe/issues/191) (`ISS-05`)
- **目标**：将实战复盘验证成熟的 v2.1 SOP 固化为 Daemon 新的默认执行引擎。
- **范围**：
  - `orchestrator` 产出结构化 Wave 计划（Wave 1 签名/Schema 落桩，后续 Wave 按文件边界隔离切片，单任务 ≤ 2 文件 / ≤ 400 行，标注 `thinking: low|medium|high`）。
  - 执行包装器升级：统一通过目标 CLI 已验证的文件输入方式传任务书；自动注入仓库 `AGENTS.md` 与当前任务未应用的 `steering_notes`；使用 `--mode json` 解析 NDJSON 实时吐出 Turn/文件/bash/Token 事件写入 `progress_runs` 并触发 SSE。
  - 为每个子任务持久化 `--session-id`，提供 `resume_subtask(session_id, feedback, thinking="low")` 热修能力；同仓并发采用隔离的工作目录，变更通过 Wave 同步汇入同一 PR 分支。
  - 兼容现有进程 `process_marker` 存活校验与崩溃对账机制。
- **验收标准**：
  - 离线模拟多 Wave 并发任务：验证 Wave 1 完成后才启动 Wave 2、实时 NDJSON 事件完整落库、热修通过目标 CLI 的定向恢复接口复用原 session、Steering 约束成功注入下一 Wave。
  - 使用目标 `pi` 版本实测长任务书的文件输入、NDJSON 和非交互恢复指定的原会话。按该版本支持的接口传文件并选择会话，验证两个子任务不会串用会话。
  - 单 Wave 内两个独立任务确实并发，隔离后的改动按确定顺序汇入同一个 PR，并能验证任务改动边界。发生并发冲突或 worker 崩溃时保留现场，恢复后无重复提交，进度事件无遗漏且可读回。
  - 与 #192 验证运行级用量事件，与 #198 验证从审查发现定位子任务并恢复。

##### [#198](https://github.com/ai-daming/clickvibe/issues/198) `ISS-12` 强模型逐行 Diff Review 门禁（集成 `clickvibe-pr-analyze`）
- **模块范围**：`daemon/pipeline/review*.py`, `skills/clickvibe-pr-analyze/`
- **依赖**：[#197](https://github.com/ai-daming/clickvibe/issues/197) (`ISS-11`)
- **目标**：在每个 Wave 结束与 PR 合并前引入强模型逐行 Diff 审查门禁，拦下静默 Bug 并自动驱动 `--resume` 热修。
- **范围**：
  - `reviewer` 阶段加载 `skills/clickvibe-pr-analyze` 协议，冻结 exact base/head SHA，核验契约验收项、`AGENTS.md` 硬红线（含 ≤ 600 行与防静默错误）及真实测试结果。
  - 产出结构化审查报告（JSON + Markdown）存档并通过 Control API 暴露给 DSH 过程看板。
  - 发现 `CRITICAL / WARNING` 缺陷时，按文件归属自动路由到对应子任务的 `--session-id` 用目标 CLI 的定向恢复接口执行低思考档热修，直至 LGTM 或达到 `max_rounds` 升级为 `blocked` 进 Attention 栏。
- **验收标准**：
  - 模拟 Review 检出缺陷 → 自动恢复原会话热修 → 复审 LGTM 全闭环通过；
  - 达到 `max_rounds` 仍未通过时准确停在 `blocked` 并保留完整审查报告与热修记录。
  - 在每 Wave 和最终 PR 各生成可查询的审查记录，绑定 base/head、契约版本和实际测试证据。审查或审批前后有版本漂移时，旧结论失效并重新核对。
  - 无法将缺陷可靠路由到子任务会话时保持可核对并保存诊断，不任意启动其他会话。与 #191 联验审批只消费当前审查证据，与 #194、#192 联验报告展示和轮次统计。

---

#### Phase 4 · GitHub Sub-Issues 树与依赖调度（`daemon/` + `src/`）

##### [#199](https://github.com/ai-daming/clickvibe/issues/199) `ISS-13` GitHub 原生 Sub-Issues 树、依赖调度与 DSH 拆单视图
- **模块范围**：`daemon/pipeline/sub_issues.py`, `daemon/pipeline/core.py`, `src/client/views/`
- **依赖**：[#194](https://github.com/ai-daming/clickvibe/issues/194) (`ISS-08`), [#197](https://github.com/ai-daming/clickvibe/issues/197) (`ISS-11`)
- **目标**：打通大需求从“父 Issue 讨论 → AI 辅助拆分为原生 Sub-Issues → 按依赖自动排队交付 → 父 Issue 自动聚合进度”的完整链路。
- **范围**：
  - **`daemon/` 侧**：
    - 封装 GitHub 原生 Sub-Issues API 读写（查询树、批量创建子 Issue 并关联父 Issue）；
    - 解析子 Issue 正文中的 `Depends-on: #N` 依赖声明；调度器新增 `waiting_dependency` 状态（前置未 `merged` 前不占并发执行槽，前置 `merged` 后自动唤醒入队）；
    - 实现 `GET /api/v1/issues/{owner}/{repo}/{num}/tree` 与 `POST /api/v1/issues/{owner}/{repo}/{num}/sub-issues/batch`。
  - **`src/` 侧**：
    - 全局看板增加 **父子 Issue 树形视图**（展示父 Issue 聚合进度如 `3/5 merged · 1 running · 1 waiting`）；
    - 父 Issue 详情页提供“AI 建议拆分为 Sub-Issues”交互：人可增删改标题/描述/依赖关系，一键批量创建为 GitHub 原生 Sub-Issues 并入队。
- **验收标准**：
  - 离线契约测试验证：创建 3 个带链式依赖（`#2` 依赖 `#1`，`#3` 依赖 `#2`）的 Sub-Issues，Daemon 严格按 `#1 merged → 唤醒 #2 → #2 merged → 唤醒 #3` 顺序调度且等待态不占槽位；
  - DSH 树视图正确展示层级、依赖与聚合进度。
  - 复用 #190 的单条原生关联及对账。以只含 `Depends-on: #186, #187` 的正文验证多项依赖解析，并覆盖循环、缺失依赖和关闭但无合并证据。确认为外部合并也只唤醒一次。
  - 模拟创建后关联或入队一半失败，以及自动发现早于父子关联完成。重试和重启后读回 GitHub 事实，既不重复建单，也不在依赖未确定时领单。
  - 父树聚合和 #194 的状态映射一致，待依赖不占槽位。与 #198 可并行推进，最终在 #185 贯通验收中验证审查合并后自动唤醒。
