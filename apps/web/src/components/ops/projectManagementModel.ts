import type { Item } from '../../api/types'

// Issue #1088: pure parsing/selection helpers for the 项目管理与规则 tab.
// The tab reads only existing facts: GET /api/status (project identity and
// effective delivery rules), GET /api/models/config (the stored fallback
// tiers of #1082) and GET /api/items (candidate for the existing delivery
// preview). No helper invents a missing fact or a write capability.

export interface ModelPreference {
  cli?: string
  model?: string
  effort?: string
}

export interface ModelsConfigSummary {
  global?: ModelPreference
  projects: Record<string, ModelPreference>
  /** Field labels whose values were malformed and therefore not displayed. */
  malformed: string[]
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}

// undefined = absent/null (inherits), null = malformed value. A preference
// may set only one field: partial tiers inherit the unset fields from the
// next lower tier (protocol.ResolveModelOver), so a CLI-only value is valid
// and must not be misreported as malformed.
function readModel(raw: unknown): ModelPreference | null | undefined {
  if (raw === undefined || raw === null) return undefined
  if (!isRecord(raw)) return null
  const field = (key: 'cli' | 'model' | 'effort'): string | null | undefined => {
    const value = raw[key]
    if (value === undefined || value === null) return undefined
    if (typeof value !== 'string') return null
    const trimmed = value.trim()
    return trimmed === '' ? undefined : trimmed
  }
  const cli = field('cli')
  const model = field('model')
  const effort = field('effort')
  if (cli === null || model === null || effort === null) return null
  if (cli === undefined && model === undefined && effort === undefined) return undefined
  return {
    ...(cli ? { cli } : {}),
    ...(model ? { model } : {}),
    ...(effort ? { effort } : {}),
  }
}

export function parseModelsConfig(raw: unknown): ModelsConfigSummary | null {
  if (!isRecord(raw)) return null
  const malformed: string[] = []
  let global: ModelPreference | undefined
  const globalRaw = readModel(raw.global)
  if (globalRaw === null) malformed.push('全局兜底')
  else if (globalRaw) global = globalRaw

  const projects: Record<string, ModelPreference> = {}
  if (raw.projects !== undefined && raw.projects !== null) {
    if (!isRecord(raw.projects)) return null
    for (const [name, value] of Object.entries(raw.projects)) {
      const parsed = readModel(value)
      if (parsed === null) malformed.push(`项目 ${name}`)
      else if (parsed) projects[name] = parsed
    }
  }
  return { ...(global ? { global } : {}), projects, malformed }
}

export function formatModelPreference(model?: ModelPreference): string {
  if (!model) return ''
  const cli = model.cli || '（继承 CLI）'
  const modelName = model.model || '（继承模型）'
  const effort = model.effort ? ` · effort ${model.effort}` : ''
  return `${cli} → ${modelName}${effort}`
}

/**
 * Select the delivery-preview candidate the same way the workbench project
 * config does: an open candidate with a verifiable head, preferring a
 * pending approval. Pre-enrollment rows stay excluded exactly as the
 * project issue list excludes them (#974); an outcome row is historical,
 * never a live candidate.
 */
export function selectDeliveryCandidate(items: Item[]): Item | undefined {
  const candidates = items.filter(
    (it) =>
      it &&
      typeof it === 'object' &&
      !it.outcome &&
      !it.pre_enrollment &&
      typeof it.pr?.head === 'string' &&
      it.pr.head !== '',
  )
  return candidates.find((it) => it.status === 'approval') ?? candidates[0]
}
