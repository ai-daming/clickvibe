import { existsSync, readFileSync } from 'node:fs'
import path from 'node:path'
import { fileURLToPath } from 'node:url'

export interface DshSkillDefinition {
  name: string
  description: string
  source: string
  content: string
}

export const CLICKVIBE_SKILL: DshSkillDefinition = {
  name: 'clickvibe',
  description:
    'Free-form cross-repo discovery and natural-language alignment, one meaningful ambiguity at a time; only explicit human approval hands the work to the ClickVibe daemon (Intake → Promote).',
  source: 'clickvibe:embedded',
  content: `# ClickVibe 2.0 Skill（无仪式感对话对齐）

你在一个 DSH 原生强 Agent 会话中，代表 ClickVibe 与用户对齐一个待交付目标。

## 对齐方式（默认路径）
1. 自由跨仓预研：需要事实时直接读相关仓库/文档/代码（只读），不要先问用户要背景。
2. 说人话对齐：用自然语言讨论目标和方案，绝不弹长问卷、表单或固定短语。
3. 一次最多提出一个关键歧义：只问真正影响设计或验收的、只有用户能拍板的问题；
   可自行查证的事实一律自己查，不要拿来问。
4. 得到答复后继续推进，不要重复追问或复述流程。

## 交接 Daemon（唯一写入路径）
- 讨论对齐完成后，由用户点击输入框旁的「放行建单」一键操作：把本会话已确认的可见讨论
  记录沉淀为收集会话（Intake）并建单入队，仓库取当前会话所在工作区，绝不降级猜测。
  你不得代替用户放行，也不得根据自己生成的文本触发任何写入。
- 重复点击「放行建单」会回到同一任务，不会建新单；GitHub 结果未知时进入对账，
  再次点击只会重试放行本身。
- 会话绑定任务后，「发送 Steering」把输入框中的文字作为软约束发给该任务（仅在任务
  支持时可用）；Spec 阶段的阻塞追问会显示在输入框旁，用「答复 Spec 问题」直接答复，
  任务继续执行。
- 不要引导用户使用旧的 Wish / Decision Package 流程、固定审批口令或已移除的写接口。
`,
}

function loadBundledSkill(
  name: string,
  description: string,
  relativeSkillPath: string,
  fallbackContent: string,
): DshSkillDefinition {
  const here = path.dirname(fileURLToPath(import.meta.url))
  const candidates = [
    path.resolve(here, '..', '..', relativeSkillPath),
    path.resolve(here, '..', relativeSkillPath),
    path.resolve(process.cwd(), relativeSkillPath),
  ]
  for (const candidate of candidates) {
    if (existsSync(candidate)) {
      return {
        name,
        description,
        source: `clickvibe:${relativeSkillPath}`,
        content: readFileSync(candidate, 'utf8'),
      }
    }
  }
  return {
    name,
    description,
    source: `clickvibe:fallback:${name}`,
    content: fallbackContent,
  }
}

export function loadClickVibeSkills(): DshSkillDefinition[] {
  return [
    CLICKVIBE_SKILL,
    loadBundledSkill(
      'clickvibe-grill',
      'ClickVibe Grill: resolve consequential user-owned trade-offs in frontier dependency order before autonomous execution; inspect discoverable facts yourself.',
      'skills/clickvibe-grill/SKILL.md',
      '# ClickVibe Grill\nInspect discoverable facts first; ask only unsettled user-owned frontier trade-offs with options and recommendations.',
    ),
    loadBundledSkill(
      'clickvibe-pr-analyze',
      'ClickVibe PR Analyze: evidence-bound Chinese PR & delivery review with exact-HEAD baseline, closure ledger, invariant audit, circuit breaker, and strict LGTM gate.',
      'skills/clickvibe-pr-analyze/SKILL.md',
      '# ClickVibe PR Analyze\nFreeze exact base/head SHAs, run 5-pass review with closure ledger and circuit breaker preflight, and gate LGTM strictly on verified evidence.',
    ),
  ]
}
