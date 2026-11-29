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
    'Turn user wishes into clarified contracts and hands-off multi-agent execution via ClickVibe 2.0 (role-routed Planner, Executor, Reviewer).',
  source: 'clickvibe:embedded',
  content: `# ClickVibe 2.0 Skill (Wish-to-Delivery)

When the user discusses a complex goal or "wish" they want accomplished autonomously:
1. Discuss briefly in the main chat to understand their high-level intent, workspace path, and whether to use \`general-dag\` or \`software-delivery\` pack.
2. Create a Wish via \`POST /clickvibe/api/wishes\` with \`{ title, prompt, workspace, packId }\`.
3. Trigger the configured \`planner\` role via \`POST /clickvibe/api/wishes/<id>/grill\` (runs ClickVibe Grill protocol to investigate first and surface only unsettled user-owned frontier decisions).
4. If status is \`awaiting_decision\`, present the Decision Package clearly to the user. Once answered, submit via \`POST /clickvibe/api/wishes/<id>/decide\` to lock the zero-ambiguity Contract.
5. Launch hands-off autonomous execution via \`POST /clickvibe/api/wishes/<id>/execute\`. The configured \`executor\` runs the DAG and \`reviewer\` verifies outputs (with ClickVibe PR Analyze on \`software-delivery\`). Escalate only if status becomes \`blocked\`.

Role backends (\`planner\` / \`executor\` / \`reviewer\`) are user-configurable anytime in ClickVibe Settings (\`GET/POST /clickvibe/api/config\`) with zero restart.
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
