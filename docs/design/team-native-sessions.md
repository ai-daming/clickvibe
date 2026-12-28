# Team 成员原生 CLI Session 复用与指针轮转设计

2026-12-28 · 独立版 Team 执行层设计。沿用 [独立版架构](standalone.md)、[Team 职责与工具](standalone-team.md) 及 [Intake 原生 Session 生命周期（#998）](../../apps/internal/intake/native_session.go) 的显式恢复契约。

---

## 一、问题与实证基础

当前 `internal/team` 中，每次 `toolSession.run` 都会通过 `privateCLI` 创建一次性临时状态目录，单轮进程退出并在 `harvestLaunch` 留证后即 `os.RemoveAll(state)` 删除（见 `apps/internal/team/session.go`、`clistate.go`）。这带来两类直接损耗：

1. **Worker 返工重复探索**：同一 Worker ID 经 `cv_assign` follow-up 或 `cv_talk` 续作时，新进程失去上一轮的代码探索路径、踩坑记录和 Prompt Cache（`cv_assign` 还会清空 `prior.hist`）。
2. **Lead 高频冷启动**：在多轮协作任务（如 `mamamate #778` 实测 Lead 达到 `launch: 94`）中，Lead 每次唤醒都必须重新吞入完整上下文并反复核对已看过的 artifact。

本机三家真实 CLI（Claude Code、Codex、Pi）小规模对照实验已验证：
- **显式原生复用显著降本提速**：返工轮中 Claude Code 耗时 -63.5%、未缓存输入 -95.0%、单轮增量成本 -66%；Pi 耗时 -37.0%、工具调用减半、未缓存输入 -97.5%。
- **无上限复用会导致上下文滚雪球**：Codex 仅 3 轮总输入即从 83k 滚至 240k；通过写入 ~1KB 的指针式交接笔记并主动轮转到干净新 session 后，总输入降至 49k（-79%），且仅用 2 次工具调用完成任务。
- **权威事实高于指针笔记可有效防过期**：当外部提交改写代码导致交接笔记中的旧值过期时，三家 CLI 在新 session 中均核对了真实文件，3/3 准确识别最新值而未盲信旧笔记。

---

## 二、角色范围与边界

| 角色 / 场景 | 是否复用原生 Session | 强制新建 / 隔离边界 |
|---|---|---|
| **Worker**（同一 Worker ID 的 `cv_assign` follow-up / `cv_talk` 续作） | **复用**（默认开启） | 新 Worker ID；CLI/模型 failover；原生状态缺失或损坏；`cv_reset`；`cv_stop` 后复活；达到主动轮转阈值 |
| **Lead**（同一交付轮内的多次调度唤醒） | **复用**（默认开启） | CLI/模型 failover；原生状态缺失或损坏；`cv_reset`；新一轮 Delivery Round 退回/重启；达到主动轮转阈值 |
| **Reviewer**（正式 `cv_review`） | **不复用** | 每次正式 `cv_review` 始终使用一次性临时目录和全新 session，守住独立评审视角；跨轮跟踪依赖系统结构化注入的 `Previous review` 与 tracked findings |
| **`idleBoard`（闲逛留言板）** | **不复用** | `s.idleBoard == true` 永远使用独立一次性临时状态目录，绝不写入成员的工作 session |

---

## 三、成员级原生 Session 生命周期

### 1. 存储布局与隔离
- 每个参与复用的成员在当前 claim 目录 `t.dir` 下拥有持久化状态根：
  `t.dir/sessions/<member>/g<generation>/`（目录隔离遵循 `privateCLI` 的现有跨平台 config/auth 装配逻辑及权限约束）。
- `g<generation>` 单调递增：每次重建/轮转/failover 分配新代次目录，旧代次文件保持原样供留证读取，整张 claim 结束时随 `t.dir` 统一回收。
- 现有 `harvestLaunch` 与 `syncBackCodexOAuth` 保持不变；唯一变化是持久化状态目录在单轮结束后**不**执行 `os.RemoveAll(state)`。

### 2. 三家 CLI 显式恢复契约（严禁 `--continue` / `--last` 猜测）

| CLI | 首轮（新代次） | 续接轮（已建立） | 备注 |
|---|---|---|---|
| **Claude Code** | `--session-id <uuid>` | `--resume <uuid>` | 兼容现有 `claudeDuplex`（stream-json）与 one-shot 路径；固定稳定 `cwd`（成员 worktree） |
| **Codex** | App Server：`thread/start`；exec 回退：`exec ... -` | App Server：`thread/resume`（显式 `threadId`）；exec 回退：`exec <opts> resume <id> -` | 全局参数位于 `resume` 之前；首次仅在收到 `threadId` 且状态文件可验证后标记已建立 |
| **Pi** | `--session-dir <stateDir> --session-id <id>` | `--session-dir <stateDir> --session-id <id>` | 与现有 `modeltools` steering 正交 |

未知/自定义 wrapper CLI 不做显式 resume 猜测，自动保持单轮一次性 `privateCLI` + 全量 prompt 行为。

### 3. 失败与重建契约（Fail-closed，不盲目重跑）
- **切 CLI / 切模型 failover**：Team 多候选 failover 切到另一 CLI 或模型时，不跨 CLI 硬 resume，直接在该新候选上以全量 prompt bootstrap 新代次。
- **状态缺失或损坏**：启动前校验已记录的原生状态文件；缺失或 CLI 报告状态损坏时，记录可观测诊断事件，切到新代次 `g<N+1>` 并用系统持久化事实全量 bootstrap。
- **非状态类失败（网络/超时/429/看门狗）**：保留当前代次与未确认 inbox（现有 `finishInput` 语义不变），按既有退避/failover 机制处理。

---

## 四、两态 Prompt 传输

- **首轮 / 重建轮（Full Bootstrap）**：发送完整 `# Role`、`# Project`、`# Issue`、`# Shared context`、系统持久化事实（已集成账本、未关闭 findings、CI 诊断等）；若由主动轮转而来，额外附带上一代的指针交接笔记。
- **续接轮（Incremental Delta）**：不再重复发送静态角色说明与全量历史，仅发送：
  1. **当前权威事实头**（当前 `base` / checkout HEAD、是否发生 baseline 推进、最新用户评论、最新 Review findings / CI 诊断、Lead 侧最新集成账本摘要）；
  2. **本轮增量输入**（新 `cv_assign` 任务、`cv_talk` 新消息、系统通知）。
- 明确约束：原生 session 记忆仅为**工作记忆**，权威状态永远以系统注入的客观事实为准。

---

## 五、60% 软阈值与“现场指针”主动轮转

为避免长任务上下文滚雪球及 CLI 在 ~80% 触发不可控黑盒压缩，引入 Runner 侧驱动的主动指针轮转：

1. **观测与触发（Runner 侧控制）**：
   - 每轮结束后，Runner 从 `usage_facts` 读取该轮实际上下文占用（`input_tokens + cache_read_input_tokens` 相对该模型已知上下文窗口的比例）；当模型窗口未知时，回退至既有 `rotateBytes` / 轮次上限作为软阈值。
   - 当占用达到软阈值（默认 **60%**）时，标记该成员进入 `pendingRotate`。
2. **指针笔记生成与存放**：
   - 指针笔记存放在 **claim 私有目录**（如 `t.dir/handoff/<member>.md`），**不落入 Git worktree**，零误提交风险。
   - 触发 `pendingRotate` 后，Runner 在下一次自然唤醒时要求成员在交接前输出一份精简指针笔记（通过受管工具或受控输出写入），内容仅包含：
     - 事实锚点（当时的 `base` / candidate / checkout HEAD SHA、Issue digest）；
     - 现场指针（`文件路径:行号`、关键 artifact 路径、单行已验证结论、未完成项与已知坑），禁止复制大段源码或日志。
   - 笔记体积有硬上限（如 4 KiB，超限截断/拒绝）。
3. **干净轮转与防过期注入**：
   - 笔记落盘后，Runner 自动切到新一代干净原生 session `g<N+1>`。
   - 新代次首轮采用 **Full Bootstrap**：将系统最新权威事实置于顶部，再附带该指针笔记并显式声明“此笔记绑定旧锚点，仅作导航；凡与当前 HEAD/文件/权威事实冲突，必须核对真实文件并以最新事实为准”。
   - 若生成指针笔记失败或超时，不阻塞任务：直接以系统持久化事实全量 bootstrap 新代次（优雅降级，并记录诊断 note）。

---

## 六、分阶段交付路线（无额外功能开关）

遵循 Expand-Contract 与最小可独立合并原则，拆为 3 个带真实前置依赖的 Issue，默认配置下直接生效（不引入任何未请求的 feature flag 或默认关闭配置）：

1. **Stage 1（基础设施 + Worker 复用）**：在 `internal/team` 实现成员级持久化原生 session 生命周期（Claude / Codex App Server & exec / Pi）、两态 Prompt 传输与全部隔离/重建护栏，先对 **Worker** 启用。
2. **Stage 2（60% 软阈值 + 现场指针主动轮转）**：依赖 Stage 1；实现 Runner 侧基于真实 token 用量（及窗口未知时的回退阈值）的 60% 主动指针轮转、claim 私有目录指针笔记管理与新代次权威事实覆盖注入。
3. **Stage 3（推广到 Lead）**：依赖 Stage 2；为 **Lead** 启用同一套成员级原生 session 与 60% 主动指针轮转，补齐 Lead 专属权威状态头与大阶段（`cv_reset` / Delivery Round 退回）强制轮转护栏。
