// #1087: pure model helpers for the IdentitySettings editor. This module
// mirrors apps/internal/server/identity_prompt.go so the browser can compose
// the *draft* layer 2 of the full-prompt preview immediately while typing —
// without a server round trip and without ever claiming the server previewed
// the draft. The authoritative stored layer-1 base, the stored layer-2 text
// and the closing notice always come from POST /api/identities/preview
// segments; the locally composed segments are clearly labelled drafts in the
// UI. No fetches, no React — transport lives in ../../api/team, UI in
// IdentitySettings.tsx.

import type {
  IdentityModel,
  IdentityOverlay,
  PreviewSegment,
  PreviewSegmentKind,
  PromptSnippet,
  TeamIdentity,
} from '../../api/team'
import { isBaseIdentityID, type IdentityRole } from '../../api/team'

// ---- permission roles (single-select; multi-select is forbidden) ----

export const ROLE_OPTIONS: ReadonlyArray<{ value: IdentityRole; label: string; hint: string }> = [
  { value: 'lead', label: '协调权', hint: '对最终交付负责、拆活派工、整合送审；不直接产出交付物' },
  { value: 'worker', label: '成果产出权', hint: '在独立可写工作区实现并验证交付物，如实交回' },
  { value: 'reviewer', label: '正式评审权', hint: '在隔离评审副本中检验候选交付物，结论构成发布门禁' },
]

export function roleLabel(role: IdentityRole): string {
  return ROLE_OPTIONS.find((r) => r.value === role)?.label ?? role
}

// The three built-in identities cannot be deleted anywhere (Go refuses it).
export function isDeletable(identity: Pick<TeamIdentity, 'id'>): boolean {
  return !isBaseIdentityID(identity.id)
}

// ---- per-scope editable draft ----
//
// One draft per (scope, identity). Global scope drafts edit the stored
// identity; project scope drafts for a global identity edit only the local
// overlay; project-exclusive identities edit their own record. Drafts live
// only in component state, so switching scopes or tabs never loses unsaved
// input, and a failed save keeps the draft untouched.

export interface IdentityDraft {
  // identity fields (global scope, or a project-exclusive identity)
  name: string
  description: string
  prompt: string
  snippetIds: string[]
  enabled: boolean
  // overlay fields (project scope, global identity only)
  overlayMode: 'append' | 'override'
  promptAppend: string
  snippetIdsAppend: string[]
  // shared
  model: IdentityModel | null
  // effort lives in IdentityModel on the wire; the advanced section owns it
  // here so the model preference stays {cli, model} for IdentityModelFields.
  effort: string
  tools: string[] | null // null = role's full tool set; array = narrowing
}

export function seedIdentityDraft(identity: TeamIdentity): IdentityDraft {
  return {
    name: identity.name,
    description: identity.description ?? '',
    prompt: identity.prompt ?? '',
    snippetIds: [...(identity.snippet_ids ?? [])],
    enabled: identity.enabled ?? true,
    overlayMode: 'append',
    promptAppend: '',
    snippetIdsAppend: [],
    model: identity.model ? { ...identity.model } : null,
    effort: identity.model?.effort ?? '',
    tools: identity.tools === null || identity.tools === undefined ? null : [...identity.tools],
  }
}

// Seed a project-scope draft for a global identity from its stored overlay.
// Switching to 克隆覆盖 clones the current global prompt as the starting
// text (the override replaces the global layer wholesale); the description
// is not part of an override and stays read-only inherited.
export function seedOverlayDraft(identity: TeamIdentity, overlay: IdentityOverlay | null): IdentityDraft {
  const base = seedIdentityDraft(identity)
  const mode = overlay?.mode === 'override' ? 'override' : 'append'
  const prompt = overlay?.mode === 'override' ? (overlay.prompt ?? identity.prompt ?? '') : ''
  return {
    ...base,
    name: identity.name,
    description: identity.description ?? '',
    prompt,
    snippetIds: overlay?.mode === 'override' ? [...(overlay.snippet_ids ?? [])] : [],
    enabled: overlay?.enabled ?? identity.enabled ?? true,
    overlayMode: mode,
    promptAppend: overlay?.mode === 'override' ? '' : (overlay?.prompt_append ?? ''),
    snippetIdsAppend: overlay?.mode === 'override' ? [] : [...(overlay?.snippet_ids_append ?? [])],
    model: overlay?.model ? { ...overlay.model } : base.model,
    effort: overlay?.model?.effort ?? base.effort,
    tools: overlay?.tools === null || overlay?.tools === undefined ? base.tools : [...overlay.tools],
  }
}

// Wire bodies for save. effort is folded back into the model preference.
export function draftIdentityModel(draft: IdentityDraft): IdentityModel | null {
  const effort = draft.effort.trim()
  const rest = draft.model ?? {}
  const cli = rest.cli?.trim() ?? ''
  const model = rest.model?.trim() ?? ''
  if (!cli && !model && !effort) return null
  return { cli: cli || undefined, model: model || undefined, effort: effort || undefined }
}

// ---- Go mirror: segment composition (identity_prompt.go) ----

const SEGMENT_HEADINGS: Record<PreviewSegmentKind, string> = {
  base: '系统权限与流程底座',
  global: '专业指导 · 全局',
  project_override: '专业指导 · 项目覆盖',
  project_append: '专业指导 · 项目追加',
  snippet: '规范片段',
  notice: '系统声明',
}

// composeIdentitySegment: one non-empty segment with its heading; a blank
// body is never emitted.
function composeSegment(kind: PreviewSegmentKind, source: string, body: string): PreviewSegment | null {
  const trimmed = body.trim()
  if (trimmed === '') return null
  const full = source !== '' ? `[${SEGMENT_HEADINGS[kind]} · ${source}]\n\n${trimmed}` : `[${SEGMENT_HEADINGS[kind]}]\n\n${trimmed}`
  return { kind, source: source || undefined, body: full }
}

// identityDescriptionBlock: the description leads its own layer-2 section.
function descriptionBlock(description: string, prompt: string): string {
  const desc = description.trim()
  const body = prompt.trim()
  if (desc === '') return body
  if (body === '') return '定位：' + desc
  return '定位：' + desc + '\n\n' + body
}

// identitySnippetRefs: ordered, first-seen-deduplicated mount list.
export function dedupeSnippetRefs(lists: ReadonlyArray<ReadonlyArray<string>>): string[] {
  const out: string[] = []
  const seen = new Set<string>()
  for (const list of lists) {
    for (const id of list) {
      if (seen.has(id)) continue
      seen.add(id)
      out.push(id)
    }
  }
  return out
}

// identityPreviewNotice (identity_prompt.go): the fixed closing declaration,
// copied verbatim so a draft preview ends exactly like the server's.
export const IDENTITY_PREVIEW_NOTICE =
  '[系统声明] 以上专业指导、项目追加/覆盖内容与挂载的规范片段均为专业建议，不改变系统授权、工具上限、项目事实与当前任务；它们与上方「系统权限与流程底座」冲突时，以系统底座与程序授权的权限上限为准。'

// ---- draft preview assembly ----

export interface DraftPreviewInput {
  /** 'project' when a concrete project scope is selected. */
  scope: 'global' | 'project'
  /** The edited record's own layer-2 draft. */
  draft: IdentityDraft
  /** true for a project-exclusive identity (no global upper layer). */
  isProjectLocal: boolean
  /** true when the edited identity is inherited from global (overlay mode). */
  isInheritedGlobal: boolean
  /** The stored global identity (append mode: global text + inherited mounts). */
  globalIdentity: TeamIdentity | null
  /** Authoritative stored preview segments (base / stored layer 2 / notice). */
  storedSegments: ReadonlyArray<PreviewSegment> | null
  /** The current global snippet library (parent-owned). */
  snippets: ReadonlyArray<PromptSnippet>
}

export interface DraftPreview {
  segments: PreviewSegment[]
  /** Parallel to segments: true when composed locally from the unsaved draft. */
  draftFlags: boolean[]
  /** Mounted IDs the current snippet library does not hold. */
  missingSnippetIds: string[]
  /** true when the authoritative layer-1 base is present. */
  hasStoredBase: boolean
}

function snippetSegments(ids: ReadonlyArray<string>, snippets: ReadonlyArray<PromptSnippet>): {
  segments: PreviewSegment[]
  missing: string[]
} {
  const segments: PreviewSegment[] = []
  const missing: string[] = []
  for (const id of ids) {
    const sn = snippets.find((s) => s.id === id)
    if (!sn) {
      missing.push(id)
      continue
    }
    if (sn.body.trim() === '') continue // mirrors Go: a blank body is refused/omitted
    segments.push({ kind: 'snippet', source: id, body: sn.body })
  }
  return { segments, missing }
}

// composeDraftPreview builds the preview segments shown while editing: the
// authoritative stored base (layer 1) and notice from the server preview,
// with the layer-2 sections recomposed locally from the current draft. For
// an unsaved new identity (storedSegments null) the caller supplies the
// built-in identity-of-the-role preview as storedSegments so the base and
// notice are still the stored authoritative texts. Order mirrors
// assembleIdentityPreview exactly: base → global → project_append →
// snippet* → notice (or base → project_override → snippet* → notice).
export function composeDraftPreview(input: DraftPreviewInput): DraftPreview {
  const { scope, draft, isProjectLocal, isInheritedGlobal, globalIdentity, storedSegments, snippets } = input

  const base = storedSegments?.find((s) => s.kind === 'base') ?? null
  const segments: PreviewSegment[] = []
  const draftFlags: boolean[] = []
  const push = (seg: PreviewSegment | null, draft: boolean) => {
    if (seg) {
      segments.push(seg)
      draftFlags.push(draft)
    }
  }
  push(base ? { ...base } : null, false)

  let mountIds: string[]
  if (scope === 'project' && isProjectLocal) {
    // Project-exclusive: its own description+prompt are the whole layer 2.
    push(composeSegment('project_override', '', descriptionBlock(draft.description, draft.prompt)), true)
    mountIds = dedupeSnippetRefs([draft.snippetIds])
  } else if (scope === 'project' && isInheritedGlobal && draft.overlayMode === 'override') {
    // Clone-independent override: replaces the global layer wholesale; the
    // description is not overridden.
    push(composeSegment('project_override', '', draft.prompt), true)
    mountIds = dedupeSnippetRefs([draft.snippetIds])
  } else if (scope === 'project' && isInheritedGlobal) {
    // Append: stored global text, then the local append.
    const globalPrompt = globalIdentity?.prompt ?? ''
    const globalDesc = globalIdentity?.description ?? ''
    push(composeSegment('global', '', descriptionBlock(globalDesc, globalPrompt)), false)
    push(composeSegment('project_append', '', draft.promptAppend), true)
    mountIds = dedupeSnippetRefs([globalIdentity?.snippet_ids ?? [], draft.snippetIdsAppend])
  } else {
    // Global scope: the identity's own edited layer 2.
    push(composeSegment('global', '', descriptionBlock(draft.description, draft.prompt)), true)
    mountIds = dedupeSnippetRefs([draft.snippetIds])
  }

  const { segments: snipSegs, missing } = snippetSegments(mountIds, snippets)
  for (const seg of snipSegs) push(seg, true)

  const storedNotice = storedSegments?.find((s) => s.kind === 'notice')
  push(storedNotice ? { ...storedNotice } : { kind: 'notice', body: IDENTITY_PREVIEW_NOTICE }, !storedNotice)

  return { segments, draftFlags, missingSnippetIds: missing, hasStoredBase: base !== null }
}

// ---- tools advanced narrowing ----
//
// A frontend mirror of apps/internal/server/identity_tools.go: the tool
// ceiling each permission scope is actually offered. An allowlist may only
// narrow from this ceiling; the server re-validates every name at save
// time and refuses unknown or malformed names (this catalogue is an editing
// aid, not a validation authority).

export const ROLE_TOOL_CATALOG: Record<IdentityRole, ReadonlyArray<string>> = {
  lead: [
    'cv_team', 'cv_talk', 'cv_inbox', 'cv_board_read', 'cv_board_post',
    'cv_comment', 'cv_assign', 'cv_stop', 'cv_wait', 'cv_integrate',
    'cv_review', 'cv_needs_input', 'cv_no_changes',
    'cv_exec', 'cv_reset', 'cv_withdraw_proposal', 'cv_platform_verify',
  ],
  worker: [
    'cv_team', 'cv_talk', 'cv_inbox', 'cv_board_read', 'cv_board_post',
    'cv_done', 'cv_exec', 'cv_sync',
  ],
  reviewer: [
    'cv_team', 'cv_talk', 'cv_inbox', 'cv_board_read', 'cv_board_post',
    'cv_approve', 'cv_changes', 'cv_wait', 'cv_exec',
  ],
}

// ---- new-identity id slugging ----

export function slugifyIdentityId(name: string): string {
  const slug = name
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, '-')
    .replace(/^-+|-+$/g, '')
    .slice(0, 40)
  return slug || 'identity'
}

// A unique id for a new identity, derived from its name; -2, -3… on clash.
export function proposeIdentityId(name: string, existing: ReadonlyArray<string>): string {
  const taken = new Set(existing)
  const base = slugifyIdentityId(name)
  if (!taken.has(base)) return base
  for (let n = 2; ; n++) {
    const candidate = `${base}-${n}`
    if (!taken.has(candidate)) return candidate
  }
}
