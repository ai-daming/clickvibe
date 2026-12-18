# ClickVibe Agent 运行与扩展架构设计

> **历史归档**　旧版 Daemon 的模型接入提案，保留当时的配置取舍。独立版的角色与模型配置见[运行手册](../../apps/standalone/README.md)。

状态为设计提案。相关代码以 `dev` 的 `a096c4f3` 为基线。

## 1. 目标与设计决策

**A Intake、B Lead、C Worker、D Reviewer 都从配置文件独立选择 Agent 工具、服务商连接和模型。** 首批补齐 Codex、Pi、Claude Code，同一 Daemon 可以同时运行多个服务商和模型。工具接入集中在 Daemon 的驱动选择处，角色流程依赖已有的运行接口。未来工具对接方式见第 4 节。

| 决策 | 原因与代价 |
| --- | --- |
| 角色选择驱动、连接和模型 | 同一个工具可以服务多个角色，各自选择连接和模型。每次启动只解析这一次选中的组合。 |
| 复用两条业务入口和现有日志 | Intake 保留只读单轮流程，执行侧沿用 `SessionDriver`。两边共用配置解析和事件字段，现有业务流程分别处理各自的结果。 |
| 把工具差异留在驱动层 | 未来适配优先复用已有协议。工具的特殊能力由相应驱动处理，首批范围以三种现有工具和真实角色场景为准。 |

所选连接须支持工具使用的接口。Codex 的自定义连接使用 Responses API，Claude Code 使用 Anthropic Messages 兼容端点，Pi 可使用其支持的多个协议。模型还须满足实际任务需求，例如带截图的 Intake 需要图像输入。在配置读取时校验引用和已知的协议组合，启动和运行中的错误由驱动按阶段报告。 [Codex 配置](https://learn.chatgpt.com/docs/config-file/config-reference) · [Pi 模型配置](https://github.com/earendil-works/pi/blob/main/packages/coding-agent/docs/models-configuration.md) · [智谱 Claude Code](https://docs.bigmodel.cn/cn/coding-plan/tool/claude)

## 2. 配置文件

保留现有 `intake_agent`、`defaults.roles` 和 `repos[].roles` 入口。Intake 沿用 Daemon 级设置，Lead、Worker、Reviewer 沿用默认值和仓库级覆盖。四个角色使用同样的选择字段。

| 配置 | 含义 |
| --- | --- |
| `backend` | 驱动 ID。首批全角色支持 `codex`、`pi`、`claude`。已有 `acp` 使用入口按现状兼容。 |
| `provider` | 对 `model_connections` 条目的引用。连接由名称、协议、地址和凭据环境变量构成。同一个服务商的不同端点或账号可以各自定义连接。 |
| `model` | 工具实际接受的模型 ID 或别名。省略 `provider` 时沿用对应工具的现有默认连接。旧配置的模型默认值按原规则解析。 |

下面是拟议配置。同一个 `claude` 驱动为 Worker 和 Reviewer 启动不同连接。

```json
{
  "model_connections": {
    "zhipu-coding": {
      "protocol": "anthropic-messages",
      "base_url": "https://open.bigmodel.cn/api/anthropic",
      "credential_env": "ZHIPU_CODING_API_KEY"
    },
    "deepseek-review": {
      "protocol": "anthropic-messages",
      "base_url": "https://api.deepseek.com/anthropic",
      "credential_env": "DEEPSEEK_API_KEY"
    }
  },
  "intake_agent": {
    "backend": "pi",
    "model": "zai/glm-5.3-flash"
  },
  "defaults": {
    "roles": {
      "lead": { "backend": "codex", "model": "default" },
      "worker": { "backend": "claude", "provider": "zhipu-coding", "model": "glm-5.3-flash" },
      "reviewer": { "backend": "claude", "provider": "deepseek-review", "model": "deepseek-v4-pro" }
    }
  }
}
```

覆盖某个角色时，工具变更就重新选择连接和模型，只更换连接就重新选择模型。显式选用自定义连接时给出模型 ID，避免把旧端点的模型带到新端点。选中的连接凭据按进程传入，日志记录连接名。 [智谱连接示例](https://docs.bigmodel.cn/cn/coding-plan/tool/claude) · [DeepSeek 连接示例](https://api-docs.deepseek.com/zh-cn/quick_start/agent_integrations/claude_code/)

## 3. Daemon 的运行边界

```mermaid
flowchart LR
    A["A Intake 单轮入口"] --> R["解析工具、连接和模型"]
    B["B Lead / C Worker / D Reviewer 会话入口"] --> R
    R --> I["Codex / Pi / Claude Code 驱动"]
    I --> M["模型服务"]
    I --> L["现有运行日志和进度事件"]
    L --> W["Web Console"]
    L --> F["飞书进度"]
```

沿用现有 `SessionDriver`、进程管理和 Intake 单轮入口。需要新增的是供两边使用的工具和连接解析、Claude Code Intake 的只读调用、Pi Reviewer 的会话目录，以及 Intake 运行事件。Intake 的授权、查重决策和建单写入继续由 Daemon 处理。 [SessionDriver](https://github.com/ai-daming/clickvibe/blob/a096c4f3/apps/daemon/internal/runner/driver.go#L49-L93) · [现有 Intake 调用](https://github.com/ai-daming/clickvibe/blob/a096c4f3/apps/daemon/internal/intake/execute.go#L148-L203)

| 角色 | 要满足的能力 |
| --- | --- |
| A Intake | 支持单轮任务、角色结果解析和受限材料读取。澄清或摘要包含截图时需要支持图像输入。仓库和附件读取由宿主收敛到明确范围，或由已经验证具备等价边界的驱动执行。查重用提供的候选材料。 |
| B Lead | 支持多轮上下文和现有 Worker 调度入口。后端支持主动插入当前回合时可以即时投递，否则走已有的排队或轮次结束后投递语义。 |
| C Worker | 支持工作树内的编辑和验证，以及后续派单。能力不足时由 Daemon 明确报告受影响的操作。 |
| D Reviewer | 支持给定候选工作树内的审查和验证，能返回现有审查契约要求的结果。Pi 驱动需由 Daemon 提供 Reviewer 自己的会话目录。 |

## 4. 未来工具怎么接入

**扩展点放在现有驱动选择处。** 角色提交材料、工作环境和自己的结果要求，驱动处理具体工具的输入输出。共同能力以现有进程和会话接口为起点，有实际功能缺口时再扩展相应接口。

- **新工具兼容 ACP。** 优先验证现有 `acp` 驱动和 `CLICKVIBE_ACP_BRIDGE` 能否接入。现有驱动已经有初始化、会话、进度和取消入口。当前提示入口传文本，接入带截图的 Intake 时还需验证图像输入和实际只读约束。确有多个 ACP 工具需要同机并用时，再给各连接配置独立的可执行文件。 [ACP 驱动](https://github.com/ai-daming/clickvibe/blob/a096c4f3/apps/daemon/internal/runner/driver_acp.go#L14-L56) · [ACP 进程入口](https://github.com/ai-daming/clickvibe/blob/a096c4f3/apps/daemon/internal/runner/adapters.go#L18-L25)
- **新工具使用其他协议。** 根据第一个实际接入对象增加适配器，复用已有角色和日志入口。若出现需要独立发布、仅通过配置加载且 ACP 无法满足的工具，再用具体交互需求决定外部进程契约。

因此，首批扩展性验收看新工具能否通过同一个驱动边界接入，以及角色代码是否能保持与工具无关。独立插件装载及自定义协议等待实际需求。

## 5. 过程观测与恢复

复用现有运行日志、状态和进度事件。A 的澄清、起草、查重按 Intake 会话记录，使用已有会话权限。B/C/D 沿用任务与运行记录。建单后通过 Issue 号码关联需求和执行。 [运行日志入口](https://github.com/ai-daming/clickvibe/blob/a096c4f3/apps/daemon/internal/api/logs.go) · [飞书执行用量](https://github.com/ai-daming/clickvibe/blob/a096c4f3/apps/feishu-bridge/internal/bridge/execution_usage.go#L32-L70)

| 记录项 | 显示与归属 |
| --- | --- |
| 运行身份 | 角色及实例、业务步骤、工具、连接和配置模型。 |
| 过程 | 启动、工具动作或阶段进度、结果、耗时和失败阶段。Web Console 查看现有日志，飞书沿用进度摘要。 |
| 模型与用量 | 配置值和后端回报值分别记录。输入、输出用量缺失时显示「未报告」。回放沿用已有的事件和用量去重语义。 |

正在运行的进程沿用启动时的模型连接，重启时优先使用现有 shim 接管。对于需要重启工具进程的恢复路径，记录并检查原工具、模型与连接标识。原连接已变更时，使用已有的新会话恢复入口，避免用旧会话标识连接另一家服务。状态不明的写入继续按原业务规则核对。

## 6. 交付顺序与验收

| 检查 | 验收条件 |
| --- | --- |
| 配置与兼容 | 用参数化用例验证四个角色均可解析三个内置驱动，旧文件走已有默认值。通过角色正常入口抽查仓库级工具切换、错误引用和连接隔离。 |
| 现有两处缺口 | Claude Code Intake 通过真实入口读取提交的文字、截图和范围内的只读仓库材料，并在建单授权后生成可校验草稿。Pi Reviewer 在指定候选上完成独立审查并留下用量或明确的缺失状态。 |
| 混合服务商真实链路 | 用飞书提需求、建 Issue、执行和独立审查。C 使用 Claude Code 连接 GLM，D 使用 Claude Code 连接 DeepSeek，核对两进程各用各的连接和凭据。Web Console 可回看两边的动作、模型和结果，飞书可查看进度与用量摘要。 |
| 扩展点 | 复用现有 ACP 测试或夹具，验证执行角色经同一个驱动入口完成一次运行并产生进度和终态。 |
| 恢复与失败 | 验证修改连接后新运行使用新配置，已有会话不会误连。覆盖模型调用失败和用量缺失，核对现有重放不会把用量算两次。 |

先打通连接配置和两个缺口，再补 Intake 过程记录，用试点仓库验收一条真实混合服务商链路。其他组合用确定性配置和驱动用例覆盖。
