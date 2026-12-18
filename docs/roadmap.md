# ClickVibe 演进路线图（Roadmap）

> **范围**　本文记录旧版 Daemon 与飞书 Bridge 在 [43432da9](https://github.com/ai-daming/clickvibe/tree/43432da99996a7003c07b5543448330c5936dbc1) 前后的进展。独立版的能力和待办见[统一架构设计](design/standalone.md#当前实现与差距)。
>
> **文档定位**：记录 ClickVibe 在完成「Actor + Mailbox + 全双工调度」底座之后的演进方向，作为后续按需迭代的长期蓝图，不急于一次性做完。  
> **北极星目标**：业务专家在飞书里和「点点」把需求讨论明白就彻底撒手，技术把控前置在讨论期，后台黑盒自治交付，最终把可看、可点的成品交回业务验收。

---

## 一、近期最痛的落地卡点（P1：把闭环跑丝滑）

底座（[Actor + Mailbox 调度设计](./design/actor-orchestration.md)）跑稳后，按以下顺序逐步补齐直接决定“业务人员能不能真正撒手、工程侧能不能一眼掌控全局”的闭环缺口：

### 1. 点点 → `clickvibe` 的需求交接契约（定义“聊明白了”）
- **问题**：如果需求讨论阶段没有把边界、截图上下文和验收标准锁死，后台 Agent 再强也只能猜，最后还是会回头反复打扰业务人员。
- **进展**：
  - [x] **飞书截图上传 GitHub 原生附件**（[PR #230](https://github.com/ai-daming/clickvibe/pull/230)）：建单时将图片自动上传至 GitHub 并嵌入 Issue 正文（不支持的文件类型明确提示人工补传），避免 Lead、Reviewer 与后续 QA Worker 脱离飞书后缺图；
  - [x] **讨论期技术体检与前置预检**（`feishu-bridge` 只读 `PiAgent` + `clickvibe-grill` 已落地）：点点在飞书讨论期暗中只读代码库核查数据结构、影响面与异常分支，用纯业务人话追问补齐缺口；若发现需求已修完或现网已支持，直接给出证据反馈，不建无效单；
  - [ ] **飞书断线/重启后的话题历史补拉**：重启或重连时拉取进行中话题的遗漏消息，避免讨论期丢上下文导致契约残缺；
  - [x] 只有沉淀出包含**业务目标 + 边界不变量 + 可自动验证的验收标准**的结构化 Issue，才算“聊明白”并放行进入后台流水线（`issue-contract.md` + `validDraft` / `buildIssueBody` 已落地）。

### 2. 严格分流「业务问题」与「工程问题」（工程看 GitHub，业务看飞书）
- **问题**：工程异常（如依赖冲突、Worker 超限、构建失败、`reconcile`）直接发到业务群会让业务人员困惑，破坏“后台黑盒”体感；同时当前 GitHub Issue 列表上缺少直观的执行状态与过程留痕。
- **进展**：
  - [ ] **GitHub Issue 生命周期标签同步**：维护互斥状态标签（如 `clickvibe:queued` / `running` / `review` / `blocked` / `merged`），切状态自动摘旧打新（非阻塞旁路，失败不卡死主流程）；
  - [ ] **GitHub 关键节点精简留痕**：在独立 Review 结论、阻塞原因、PR 已合并待验收等关键节点向 Issue 写精简评论（带 `🤖 ClickVibe` 标识），工程追溯留在 GitHub，不刷屏业务群；
  - [ ] **报错路由隔离**：将人工介入拆为两类通道——`business_question` 仅当实现中发现真实业务逻辑矛盾时，由点点翻译成业务人话发到业务群；`ops_alert` / `reconcile` 仅路由给技术管理员，对业务人员完全隐身；
  - [x] **飞书业务群动态表情状态**（[PR #235](https://github.com/ai-daming/clickvibe/pull/235)）：在原消息上随任务状态动态增删表情（进行中 → 完成 / 异常），实现不刷屏的黑盒状态反馈。

### 3. 交付的最后一公里（PR 不是终点，可看可点才是）
- **问题**：对业务人员而言，GitHub PR 和代码 diff 毫无意义。
- **待补齐项**：
  - [ ] 代码合并后自动触发预览环境构建 + 验收截图/录屏，把**可点开的预览链接 + 关键页面截图 + 验收清单**回传到飞书需求话题里，业务人员看一眼确认即可上线。

> **建议推进节奏**：先补 **P1-2 的 GitHub 状态标签 + 留痕** 与 **报错路由隔离**（投入小、体感立竿见影；飞书截图上传与动态表情已落地），再补 **P1-1 断线话题补拉**，最后冲 **P1-3 交付最后一公里**。
>
> **按需/明确不做**：自动合并前核对 Issue 未关闭、单群多仓库路由、需求收集静默提醒视真实痛点按需再加；正文/评论变更监控（`issue_watch`）现阶段不做；旧版 `issue-pipeline` 的「Issue 评论跨机状态快照」与「终端串行答题器」已由常驻 Daemon + 飞书 Intake 替代，不再迁回。

---

## 二、中长期 5 大演进方向（P2：从 Coding Daemon 进化为通用数字团队 OS）

### 1. 接入 `ego`（ego-browser）作为 QA / Ops Worker
- **痛点**：纯编译通过 + 单测绿不等于真能用，前端白屏、样式错位、接口 500、登录态失效是常态；纯无头浏览器遇到复杂登录态和风控又容易卡死。
- **方案**：
  - Lead 合并代码后可 `spawn` 带 `ego` 的 **QA Worker**，启动临时服务并按验收标准真跑一遍核心链路，抓取 console/network 报错与截图回传 Lead Mailbox，发现问题就地修复再交付；
  - 遇到需要人工点一下（如登录、二次确认、复杂后台操作）时，借助 `ego` 无缝人机接管后再交回给 Agent。
- **当前进展**：[PR #256](https://github.com/ai-daming/clickvibe/pull/256) 已在无 GUI Linux 环境落地首版可插拔 **Headless Playwright `browser-qa`** 自验闭环（见 [browser-qa.md](./design/browser-qa.md)）；`ego` 预留为后续接入 Mac 等有 GUI 节点时的第二驱动。

### 2. 异构专家池（`spawn --profile`，破圈出研发）
- **方案**：将 Worker 从单一通用角色扩展为可配置的 Profile 专家池，按任务复杂度动态路由模型与工具权限：
  - 研发侧：`explorer`（只读 + 极速便宜模型，做代码调研不污染 Lead 上下文）、`coder`（便宜管够模型，干批量代码实现）、`debugger`（强推理模型，定点爆破顽固故障）、`qa`（`ego` 浏览器自验）；
  - **非研发破圈**：将 `git worktree` 抽象为可插拔的 **Workspace / Sandbox**（代码任务挂 worktree，非代码任务挂普通目录或浏览器会话），同一套 Actor + Mailbox 控制面直接支持调研员、数据分析师、内容写手、运营（带 `ego`）等通用数字员工。

### 3. 仓库与业务级“肌肉记忆”（自动复盘沉淀 Playbook / SOP）
- **痛点**：同一个仓库的环境依赖坑、构建命令、组件库版本差异、测试写法，每次新任务都要从头踩一遍，白烧大量 token 和时间。
- **方案**：
  - 每个任务完成后，后台异步起一个极轻量的复盘 Actor，自动提炼本次踩过的坑、有效命令、代码约定或业务 SOP，增量更新到仓库/领域 Playbook；
  - 下次新任务启动时自动注入给 Lead 与 Worker，实现“越跑越快、越跑越省”。

### 4. 对接底层弹药库（`SeekWell` Token 池）
- **方案**：将 `clickvibe` 的 Worker 模型池对接至本地 DeepSeek 模型网关 `SeekWell`：
  - 聚合多上游渠道（OpenCode Go、DimAgent、DeepSeek 官方等），自动故障切流，付费渠道默认受控；
  - 利用 `SeekWell` 的会话亲和（`X-DeepSeek-Harness-Session-Id` / `X-SeekWell-Session-Id`），为长会话 Actor 保住上游 Prompt Cache 命中率；
  - 支持按 Repo 或按 Role 分配独立 Access Key，在 `SeekWell` 看板中精准核算每个项目、每个工种的真实 Token 消耗与折算成本。

### 5. 多机异构算力池（基于 `DSH` 基座）
- **方案**：在 Actor 控制面与 `SessionDriver` 彻底解耦的基础上，向分布式执行演进：
  - 1 个控制面统一调度多台不同能力的执行节点（例如 Linux 节点跑后端与容器构建、macOS 节点跑苹果生态编译与桌面端验证、远程沙箱节点做弹性并发）；
  - 结合 `DSH` 基座统一管理节点环境、凭据、工具集与安全边界。

---

## 三、演进节奏原则

- **不追求一次做全**：每一项都以“自己先用爽、真实项目跑出痛点再补齐”为驱动；
- **底座优先、保持正交**：核心控制面始终围绕 `Actor + Mailbox + 可插拔 Workspace + 可插拔 Driver` 保持极简，所有上层“狠能力”都尽量以 Profile、工具或独立服务（`ego` / `SeekWell` / `DSH`）的方式自然挂接，不把 daemon 写成臃肿大泥球。
