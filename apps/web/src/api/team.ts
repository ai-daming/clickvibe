// #1087: typed client contracts for the unified team-identity API
// (apps/internal/server/identity_http.go), the global prompt snippet
// library (snippets_http.go), the #1082 model-configuration management API
// (model_config_http.go) and the status/project reads the 「团队与规范」
// console entry needs. Wire shapes mirror apps/internal/protocol/identity.go
// and snippet.go exactly — this module holds contracts and transport only,
// never UI or state.
//
// Endpoints covered (all real, behind the console gate):
//
//	GET/POST /api/identities, GET/PUT/DELETE /api/identities/{id}
//	POST     /api/identities/preview
//	GET/POST /api/projects/{project}/identities,
//	         GET/PUT/DELETE /api/projects/{project}/identities/{id},
//	         PUT/DELETE /api/projects/{project}/identities/{id}/overlay
//	PUT/DELETE /api/models/config/project/{project}
//	GET/POST /api/snippets, GET/PUT/DELETE /api/snippets/{id},
//	         GET /api/snippets/{id}/references
//	GET      /api/status, GET /api/projects (ProjectsResponse)
//
// Every identity mutation (global/project create, update and delete, both
// overlay directions) and the project fallback PUT/DELETE run the Server's
// config-time capability gate before
// persistence and answer 422 with {error, runners} when no online Runner
// satisfies the requirements. The ApiError carries those bounded fields as
// `capability`; the UI displays the missing CLI/model and per-Runner reason.
// There is no separate capability pre-check endpoint: the write itself is
// the only validation authority. Preview is assemble-only (POST), never
// stored or listed.

import { apiDelete, apiGet, apiPost, apiPut } from './client'
import type { ProjectsResponse, StatusResponse } from './types'

// ---- identity wire shapes (protocol/identity.go) ----

export type IdentityRole = 'lead' | 'worker' | 'reviewer'

export const BASE_IDENTITY_IDS = ['lead', 'worker', 'reviewer'] as const

export function isBaseIdentityID(id: string): boolean {
  return (BASE_IDENTITY_IDS as readonly string[]).includes(id)
}

export interface IdentityModel {
  cli?: string
  model?: string
  effort?: string
}

// Tools preserves nil vs explicit empty on the Go side: null/absent keeps
// the role's full tool set, a non-null array — even empty — narrows it to
// exactly those names. Keep `tools: string[] | null` (never coerce).
export interface TeamIdentity {
  id: string
  name: string
  description?: string
  role: IdentityRole
  prompt?: string
  snippet_ids?: string[]
  model?: IdentityModel | null
  tools: string[] | null
  enabled?: boolean | null
}

// One project's local decision about a global identity. mode ''/'append'
// uses prompt_append/snippet_ids_append; 'override' uses prompt/snippet_ids.
export type IdentityOverlayMode = '' | 'append' | 'override'

export interface IdentityOverlay {
  mode?: IdentityOverlayMode
  prompt_append?: string
  snippet_ids_append?: string[]
  prompt?: string
  snippet_ids?: string[]
  model?: IdentityModel | null
  tools: string[] | null
  enabled?: boolean | null
}

// GET /api/projects/{project}/identities (ProjectIdentitiesView).
export interface ProjectIdentitiesView {
  identities: TeamIdentity[]
  local: TeamIdentity[]
  overlays?: Record<string, IdentityOverlay>
  // #1082 project fallback model tier, echoed alongside the identity layers
  // (nil/absent means the project sets no fallback).
  default?: IdentityModel | null
}

// #1082 management responses for model-configuration writes.
export interface ModelsConfigResult {
  ok: boolean
  matched_runners: string[] | null
}

// GET /api/projects/{project}/identities/{id}.
export interface ProjectIdentityDetail {
  identity: TeamIdentity
  overlay: IdentityOverlay | null
  local: boolean
}

// ---- preview shapes (protocol/identity.go) ----

export type PreviewSegmentKind =
  | 'base'
  | 'global'
  | 'project_override'
  | 'project_append'
  | 'snippet'
  | 'notice'

export interface PreviewSegment {
  kind: PreviewSegmentKind
  source?: string
  body: string
}

export interface IdentityPreviewRequest {
  project?: string
  id: string
  preview_role?: IdentityRole
}

export interface IdentityPreviewResponse {
  id: string
  role: IdentityRole
  model?: IdentityModel | null
  tools: string[] | null
  enabled: boolean
  segments: PreviewSegment[]
}

// ---- snippet shapes (protocol/snippet.go) ----

export interface PromptSnippet {
  id: string
  name: string
  description?: string
  tags?: string[]
  body: string
  version: string
  updated_at: string
}

// Create/update body. Create reads id from the body; an update must leave
// it empty or matching the URL target (the Server refuses a mismatch).
export interface SnippetWriteBody {
  id?: string
  name: string
  description?: string
  tags?: string[]
  body: string
}

export interface SnippetReferences {
  snippet_id: string
  version?: string
  refs: string[]
}

// ---- delete/ok envelope ----

export interface OkResult {
  ok: true
  id: string
}

// ---- list envelopes ----

export interface GlobalIdentitiesResponse {
  identities: TeamIdentity[]
}

export interface SnippetsResponse {
  snippets: PromptSnippet[]
}

const enc = encodeURIComponent

// ---- global identities ----

export const listGlobalIdentities = () =>
  apiGet<GlobalIdentitiesResponse>('/api/identities')

export const getGlobalIdentity = (id: string) =>
  apiGet<TeamIdentity>(`/api/identities/${enc(id)}`)

export const createGlobalIdentity = (identity: TeamIdentity) =>
  apiPost<TeamIdentity>('/api/identities', identity, { capability422: true })

export const updateGlobalIdentity = (id: string, identity: TeamIdentity) =>
  apiPut<TeamIdentity>(`/api/identities/${enc(id)}`, identity, true)

export const deleteGlobalIdentity = (id: string) =>
  apiDelete<OkResult>(`/api/identities/${enc(id)}`, true)

// POST /api/identities/preview — assemble the segmented full prompt.
export const previewIdentity = (req: IdentityPreviewRequest) =>
  apiPost<IdentityPreviewResponse>('/api/identities/preview', req)

// ---- project-scoped identities ----

export const listProjectIdentities = (project: string) =>
  apiGet<ProjectIdentitiesView>(
    `/api/projects/${enc(project)}/identities`,
  )

export const getProjectIdentity = (project: string, id: string) =>
  apiGet<ProjectIdentityDetail>(
    `/api/projects/${enc(project)}/identities/${enc(id)}`,
  )

export const createProjectIdentity = (project: string, identity: TeamIdentity) =>
  apiPost<TeamIdentity>(`/api/projects/${enc(project)}/identities`, identity, { capability422: true })

export const updateProjectIdentity = (
  project: string,
  id: string,
  identity: TeamIdentity,
) => apiPut<TeamIdentity>(`/api/projects/${enc(project)}/identities/${enc(id)}`, identity, true)

export const deleteProjectIdentity = (project: string, id: string) =>
  apiDelete<OkResult>(`/api/projects/${enc(project)}/identities/${enc(id)}`, true)

export const setProjectOverlay = (
  project: string,
  id: string,
  overlay: IdentityOverlay,
) => apiPut<TeamIdentity>(`/api/projects/${enc(project)}/identities/${enc(id)}/overlay`, overlay, true)

export const deleteProjectOverlay = (project: string, id: string) =>
  apiDelete<OkResult>(`/api/projects/${enc(project)}/identities/${enc(id)}/overlay`, true)

// ---- #1082 model configuration (project fallback tier) ----

// PUT /api/models/config/project/{project} — body {"model": {...}}. A clear
// must use the DELETE route; the Server refuses a null/absent model PUT.
export const setProjectDefaultModel = (project: string, model: IdentityModel) =>
  apiPut<ModelsConfigResult>(`/api/models/config/project/${enc(project)}`, { model }, true)

// DELETE /api/models/config/project/{project} — explicit clear of the tier.
export const clearProjectDefaultModel = (project: string) =>
  apiDelete<ModelsConfigResult>(`/api/models/config/project/${enc(project)}`, true)

// ---- global snippet library ----

export const listSnippets = () => apiGet<SnippetsResponse>('/api/snippets')

export const getSnippet = (id: string) =>
  apiGet<PromptSnippet>(`/api/snippets/${enc(id)}`)

export const createSnippet = (body: SnippetWriteBody) =>
  apiPost<PromptSnippet>('/api/snippets', body)

export const updateSnippet = (id: string, body: SnippetWriteBody) =>
  apiPut<PromptSnippet>(`/api/snippets/${enc(id)}`, body)

export const deleteSnippet = (id: string) =>
  apiDelete<OkResult>(`/api/snippets/${enc(id)}`)

// Which identities currently mount the snippet (引用范围).
export const getSnippetReferences = (id: string) =>
  apiGet<SnippetReferences>(`/api/snippets/${enc(id)}/references`)

// ---- status & project reads ----

export const getStatus = () => apiGet<StatusResponse>('/api/status')

export const getProjects = () => apiGet<ProjectsResponse>('/api/projects')
