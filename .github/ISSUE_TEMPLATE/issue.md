---
name: 标准 Issue(可自动开发)
about: 按契约填写正文，正文是验收依据；完整契约见 docs/issue-contract.md
title: ''
labels: ''
assignees: ''
---

<!--
ClickVibe Issue 契约(docs/issue-contract.md)。正文是验收依据:只写已确认的需求、约束与验收，具体实施与验证方法由承担任务的成员自主选择。
建单意愿由原提出人明确表达:经需求讨论建单时，由 Intake 按确认的范围起草正文并做语义查重，Server 核对发送者与授权后写入;手写单由创建者直接按本模板填写。
各区块提示写在正文对应位置，按分级必填填写:纯文案或单文件小修复写 Architecture impact: none。
-->

## Problem & Evidence
- <背景与需要解决的问题；附可核对的事实锚点（代码路径、日志、设计文档或关联 Issue）>
<!-- 区分已确认事实与待验证推测，缺失的事实标记 unknown -->

## Goal
- <本次要达成的清晰交付目标>

## Non-goals
- <明确排除的事项；未确认是否排除的标 unknown>

## Architecture & Technical Constraints
<!-- 若不涉及跨模块/Schema/协议/状态机/外部调用/核心不变量，直接写：Architecture impact: none -->
- **Architecture impact**: <影响及其约束锚点 | none | unknown>
- **Design / Module Anchors**: <关联设计文档章节、涉及包路径、必须复用的既有字段/组件>
- **Invariants**: <项目自身不可违背的工程约束与状态机不变量；无则写 None>
- **External I/O & Failure Contract**: <项目自身外部调用的边界与必要约束、失败时的可诊断性与提示要求；不涉及外部调用则写 None>
- **Contract & Compatibility**: <Schema / API / CLI / 配置变更及迁移兼容要求；无则写 None>

## Acceptance Criteria
- [ ] <在已确认的场景下，应能观察到提出人确认的结果，并附可观察证据>
<!-- 结果沿用提出人已确认的说法，补全必要的场景与可观察证据即可，结果本身不补写；一个符合原意的方案不因其他可选行为不同而被拒收。涉及外部调用或人工介入流程时至少一条 Failure Path：失败时错误可诊断、提示明确 -->

## Verification
- <写给独立 Reviewer 的验证指引：需覆盖的验收场景、预期结果与判断依据（含失败路径）；用户指定了验证方法或命令时如实保留，未指定时不代为指定>

## Dependencies
None
<!-- 有前置依赖时删除 None，单独一行填写 `Depends-on: #123`，跨仓写 `owner/repo#123`；也可使用平台原生阻塞关系 -->
