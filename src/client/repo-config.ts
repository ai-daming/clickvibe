/**
 * #196 per-Repo model config: pure edit/merge semantics over the RAW repo-tier
 * `overrides` document (parse_upsert semantics) — never over effective values.
 *
 * - Raw role entries are any nonempty subset of {backend, model, thinking};
 *   explicit `model: ""` means "backend default" and must be preserved (not
 *   trimmed away, not confused with an inherited/absent field).
 * - Edits are (set | field-inherit | role-inherit | policy-inherit)
 *   differences applied on top of the LATEST raw document fetched at save
 *   time, so unrelated discovery/concurrency fields and untouched role fields
 *   survive concurrent changes.
 * - Effective values (source global/node/repo) are displayed for provenance
 *   but never sent as overrides.
 */

export const REPO_ROLES = ['intake', 'orchestrator', 'worker', 'reviewer'] as const
export type RepoRole = (typeof REPO_ROLES)[number]
export type MergePolicy = 'auto-if-green' | 'manual'

export interface RawRoleOverride {
  backend?: string
  model?: string
  thinking?: string
}

export interface RawOverrides {
  role_models?: Record<string, RawRoleOverride | null>
  merge_policy?: string
  auto_discovery?: { enabled?: boolean; poll_seconds?: number }
  concurrency?: { slots?: number }
}

export interface RepoRoleEffective {
  backend?: string
  model?: string
  thinking?: string
  source?: string
}

export interface RepoConfigGet {
  role_models?: Record<string, RepoRoleEffective | null>
  merge_policy?: string | null
  auto_discovery?: { enabled?: boolean; poll_seconds?: number }
  concurrency?: { slots?: number }
  overrides?: RawOverrides
}

/** Per-field edit: explicit value or inherit (remove from the raw document). */
export interface FieldEdit {
  mode: 'set' | 'inherit'
  /** Only for mode 'set'; may be '' (e.g. explicit backend-default model). */
  value: string
}

export interface RoleEdit {
  /** Role-level inherit removes the whole raw role entry. */
  inherit: boolean
  backend: FieldEdit
  model: FieldEdit
  thinking: FieldEdit
}

export interface ConfigEdits {
  roles: Record<RepoRole, RoleEdit>
  mergePolicy: { mode: 'inherit' | 'set'; value: string }
}

export function isRawRoleEntry(value: unknown): value is RawRoleOverride {
  return value !== null && typeof value === 'object' && !Array.isArray(value)
}

/** True when this role currently carries a repo-level override (per GET provenance). */
export function hasRepoOverride(get: RepoConfigGet, role: RepoRole): boolean {
  const entry = get.role_models?.[role]
  return Boolean(entry && typeof entry === 'object' && entry.source === 'repo')
}

const FIELDS = ['backend', 'model', 'thinking'] as const
type OverrideField = (typeof FIELDS)[number]

/** Initial edits derived from the CURRENT raw overrides (not effective values). */
export function editsFromRaw(latest: RawOverrides): ConfigEdits {
  const roles = {} as Record<RepoRole, RoleEdit>
  for (const role of REPO_ROLES) {
    const raw = latest.role_models?.[role]
    const entry = isRawRoleEntry(raw) ? raw : undefined
    const fields = {} as Record<OverrideField, FieldEdit>
    for (const field of FIELDS) {
      const value = entry?.[field]
      fields[field] = typeof value === 'string' ? { mode: 'set', value } : { mode: 'inherit', value: '' }
    }
    roles[role] = { inherit: false, backend: fields.backend, model: fields.model, thinking: fields.thinking }
  }
  const policy = latest.merge_policy
  return {
    roles,
    mergePolicy: policy !== undefined ? { mode: 'set', value: policy } : { mode: 'inherit', value: '' },
  }
}

/**
 * Applies only the fields the user actually CHANGED (relative to the initial
 * draft `initial`) onto the LATEST raw document fetched at save time — so
 * untouched roles/fields keep their latest raw state, including explicit
 * null role markers (valid parse_upsert) and unrelated discovery/concurrency
 * fields, even when the latest document differs from the initial one.
 */
export function applyEditsToRaw(latest: RawOverrides, edits: ConfigEdits, initial: ConfigEdits): RawOverrides {
  const result: RawOverrides = {}
  if (latest.role_models !== undefined) result.role_models = { ...latest.role_models }
  if (latest.auto_discovery !== undefined) result.auto_discovery = latest.auto_discovery
  if (latest.concurrency !== undefined) result.concurrency = latest.concurrency

  const roleModels: Record<string, RawRoleOverride | null> = {}
  // Untouched entries round-trip exactly, preserving explicit null markers.
  for (const [role, entry] of Object.entries(latest.role_models ?? {})) {
    roleModels[role] = isRawRoleEntry(entry) ? { ...entry } : entry
  }

  for (const role of REPO_ROLES) {
    const edit = edits.roles[role]
    const base = initial.roles[role]
    const roleUntouched =
      edit.inherit === base.inherit &&
      FIELDS.every((f) => edit[f].mode === base[f].mode && edit[f].value === base[f].value)
    if (roleUntouched) continue // latest raw state stays as-is
    if (edit.inherit) {
      delete roleModels[role]
      continue
    }
    const entry: RawRoleOverride = { ...(isRawRoleEntry(roleModels[role]) ? roleModels[role] : {}) }
    for (const field of FIELDS) {
      const fieldEdit = edit[field]
      if (fieldEdit.mode === base[field].mode && fieldEdit.value === base[field].value) continue // untouched field
      if (fieldEdit.mode === 'inherit') delete entry[field]
      else entry[field] = fieldEdit.value
    }
    if (Object.keys(entry).length === 0) delete roleModels[role]
    else roleModels[role] = entry
  }
  if (Object.keys(roleModels).length > 0 || latest.role_models !== undefined) result.role_models = roleModels

  if (edits.mergePolicy.mode !== initial.mergePolicy.mode || edits.mergePolicy.value !== initial.mergePolicy.value) {
    if (edits.mergePolicy.mode === 'inherit') delete result.merge_policy
    else result.merge_policy = edits.mergePolicy.value
  }
  return result
}

/** Effective display text for a role row, e.g. "codex · gpt-5.1-codex · think:high". */
export function describeRole(entry: RepoRoleEffective | null | undefined): string {
  if (!entry) return '继承默认'
  const parts = [entry.backend, entry.model, entry.thinking ? `think:${entry.thinking}` : undefined]
  return parts.filter(Boolean).join(' · ') || '继承默认'
}
