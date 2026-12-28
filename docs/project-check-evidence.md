# 项目检查如何接入测试证据

在现有「项目配置」中可以找到本指南。已有 `projects[].checks` 继续接收命令参数数组，只配置该字段时，ClickVibe 展示命令实际退出结果和日志，并标明用例范围未核实。检查潜在的接入方式时，先阅读项目的选测与测试命令。只有项目正式检查执行时才会调用所配置的脚本。

## 配置

`check_evidence` 按 `checks` 的位置配置，从 `0` 开始。可独立配置 `plan`（测试前执行的命令）或 `results`（检查命令应写入本次结果）。下面的示例用于在 ClickVibe 候选执行仓库自有的 Go 协议分片和 Web 项目规则测试。项目配置其余字段可参考 [`apps/examples/server.json`](../apps/examples/server.json)。

```json
{
  "checks": [["node", "apps/examples/check-test-evidence.mjs", "run"]],
  "check_evidence": {
    "0": {
      "plan": ["node", "apps/examples/check-test-evidence.mjs", "plan"],
      "results": true
    }
  }
}
```

[示例](../apps/examples/check-test-evidence.mjs)只覆盖上述两项定向检查。Go 使用仓库的分片脚本，并核对选中测试实际通过的数量。Web 从 Vitest 的 JSON 报告核对套件中的测试实际通过。其他项目沿用自己的选测规则、启动命令与原始报告格式，并自行选择证据粒度。

## 命令输入和报告

规划命令与检查命令都在同一个隔离的候选检出中运行，共用本次检查的超时预算，并收到以下变量。

| 变量 | 值 |
| --- | --- |
| `CV_CHECK_BASELINE` | Runner 当前核对的目标基线提交。用 `git diff "$CV_CHECK_BASELINE" "$CV_CHECK_CANDIDATE"` 计算本轮变化。 |
| `CV_CHECK_CANDIDATE` | 隔离候选的实际提交。 |
| `CV_CHECK_RUN_ID` | 由 Runner 为这次单条检查生成的标识，两份报告均写入 `run_id`。 |
| `CV_CHECK_PLAN_PATH` | 配置了 `plan` 时提供。规划命令写入，检查命令读取。 |
| `CV_CHECK_RESULTS_PATH` | 配置了 `results` 时仅提供给检查命令。检查完成后写入实际结果。 |
| `CV_CHECK_ARTIFACT_DIR` | 配置了 `results` 时仅提供给检查命令，用于保存本次原始测试报告。 |

计划写为 UTF-8 JSON。`reason` 说明选测范围，逐项 `reason` 说明选择该包、套件、分片或用例的原因。项目决定稳定的 `id`，同一次计划与结果使用完全相同的标识。没有应测项时写空数组并解释原因。待确认的影响范围写入 `unknown`。

```json
{
  "run_id": "本次 CV_CHECK_RUN_ID",
  "reason": "项目规则的证据展示及其协议变化",
  "items": [
    { "id": "go/protocol/0-of-16", "reason": "验证 Runner 和 Console 共用的检查协议" },
    { "id": "web/project-rules", "reason": "验证设置入口和生效规则展示" }
  ],
  "unknown": []
}
```

检查命令从本次框架报告或实际运行记录生成结果 JSON。`status` 支持 `passed`、`failed`、`skipped`。`source` 使用 `stdout`、`stderr` 或 `CV_CHECK_ARTIFACT_DIR` 内的相对文件名。文件须为本次创建的非空 UTF-8 文本。Runner 拒绝越界路径、链接、旧运行标识和保留旧时间戳的报告。各报告上限为 1 MiB，引证文件合计上限为 8 MiB。项目脚本应从原始结果生成结论，并保留可供复核的真实粒度。完整检查的退出码和耗时由 Runner 独立记录。

```json
{
  "run_id": "本次 CV_CHECK_RUN_ID",
  "items": [
    { "id": "go/protocol/0-of-16", "status": "passed", "source": "go-shard.log" },
    { "id": "web/project-rules", "status": "passed", "source": "web-project-rules.json" }
  ]
}
```

检查日志显示证据覆盖到的范围。运行归档的 `bodies/report.json` 保存核对后的计划、结果与缺口。关联的报告与命令输出通过同一检查记录归档，并应用现有脱敏规则。

| 提供的材料 | 界面显示 |
| --- | --- |
| 只有命令 | 实际退出结果及日志，用例范围未核实。 |
| 只有计划 | 应测项和选择依据，本次实际执行范围未核实。 |
| 只有结果 | 实际结果及来源，必测范围未核实。 |
| 两份材料均提供 | 对照每个应测标识。如果无必测项，显示计划原因。额外报告的实际结果仍可查。 |
| 必须的报告无法读取，或者有未知范围、缺失、跳过、失败和冲突 | 显示对应缺口。只要缺口存在，即使项目命令返回零也无法通过检查。 |

项目仍负责选测规则和报告事实。Runner 能核对本次执行、计划与结果的对应关系，核实来源属于本次隔离检查，并记录实际退出情况。项目计划的业务覆盖和报告的用例语义由独立评审结合改动及原始结果判断。
