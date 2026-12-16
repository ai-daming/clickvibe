import type { RepoConfig } from '@/api/repos'

interface Shape {
  [field: string]: true | Shape
}

const roleFields = { backend: true, model: true, sandbox: true } satisfies Shape

const hotFields = {
  enabled: true,
  merge_policy: true,
  max_workers_per_task: true,
  worker_turn_timeout_minutes: true,
  max_consecutive_design_trips: true,
  required_label: true,
  github_comment_feedback: true,
  roles: {
    lead: { ...roleFields, timeout_seconds: true, fetch_min_interval_seconds: true },
    worker: roleFields,
    reviewer: roleFields,
  },
} satisfies Shape

function isObject(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === 'object' && !Array.isArray(value)
}

function project(input: Record<string, unknown>, shape: Shape): Record<string, unknown> {
  return Object.fromEntries(
    Object.entries(shape).flatMap<[string, unknown]>(([key, nested]) => {
      const value = input[key]
      if (nested === true) {
        return typeof value === 'string' ||
          (typeof value === 'number' && Number.isFinite(value)) ||
          typeof value === 'boolean'
          ? [[key, value]]
          : []
      }
      return isObject(value) ? [[key, project(value, nested)]] : []
    }),
  )
}

export function formatRepoDraft(config: Record<string, unknown>): string {
  return JSON.stringify(project(config, hotFields), null, 2)
}

function validate(input: unknown, shape: Shape): input is Record<string, unknown> {
  return (
    isObject(input) &&
    Object.entries(input).every(([key, value]) => {
      if (!Object.hasOwn(shape, key)) return false
      const nested = shape[key]
      if (nested === true)
        return (
          typeof value === 'string' ||
          (typeof value === 'number' && Number.isFinite(value)) ||
          typeof value === 'boolean'
        )
      return nested !== undefined && validate(value, nested)
    })
  )
}

export function parseRepoDraft(draft: string): Record<string, unknown> {
  let parsed: unknown
  try {
    parsed = JSON.parse(draft)
  } catch {
    throw new Error('Enter valid JSON for the repository override.')
  }
  if (!validate(parsed, hotFields)) {
    throw new Error('Use only supported hot override fields with JSON strings, numbers, booleans, or role objects.')
  }
  return parsed
}

export interface RepoDraft {
  etag: string
  defaultBranch?: string | undefined
  protectedBranches?: string[] | undefined
  latest: string
  text: string
  previous: string | undefined
  conflict: string | undefined
}

export function loadRepoDraft(result: RepoConfig, previous?: RepoDraft): RepoDraft {
  const latest = formatRepoDraft(result.config)
  return {
    etag: result.etag,
    defaultBranch: result.config.base_branch,
    protectedBranches: result.config.protected_branches,
    latest,
    text: latest,
    previous: previous && previous.text !== previous.latest ? previous.text : previous?.previous,
    conflict: undefined,
  }
}

export function repoSaveRequest(draft: RepoDraft | undefined) {
  if (!draft || draft.conflict || draft.text === draft.latest) return undefined
  return { override: parseRepoDraft(draft.text), etag: draft.etag }
}

export function repoSaveFailure(draft: RepoDraft, status: number | undefined, message: string): RepoDraft {
  return status === 409 ? { ...draft, conflict: message } : draft
}
