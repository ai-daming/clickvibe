import { type ApiFailure, networkFailure, parseDaemonError, redactSecrets, toSingleLine } from '@/lib/api-error'
import { daemonAcceptHeaders, getJson, writeJson } from '@/lib/http'

export interface Run {
  phase: string
  status: string
  started_at?: number
  finished_at?: number
  backend?: string
  provider?: string
  model?: string
  actual_model?: string
  tokens_in?: number | null
  tokens_out?: number | null
  cause?: string
}

export interface Session {
  id: string
  repo: string
  revision: number
  status: string
  messages?: SessionMessage[]
  actions?: string[]
  spec_enabled?: boolean
  unanalyzed_inputs?: number
  decisions?: Array<Partial<InputDecision> & { kind: string; basis: string; revoked_by?: string }>
  spec_status?: string
  spec_summary?: string
  spec_question?: string
  issue_key?: string
  issue_url?: string
  error?: string
  runs?: Run[]
}

const TERMINAL = new Set(['completed', 'cancelled'])

// Idle linked discussions use the existing task stream. Re-read the
// session on admission rather than treating an event as the source of truth.
export function isLinkedTaskUpdate(message: { event: string; data: string }, issueKey: string) {
  if (message.event !== 'task.updated') return false
  try {
    const task: unknown = JSON.parse(message.data)
    return (
      typeof task === 'object' &&
      task !== null &&
      'issue_key' in task &&
      typeof task.issue_key === 'string' &&
      task.issue_key.toLowerCase() === issueKey.toLowerCase()
    )
  } catch {
    return false
  }
}

export function intakeRefreshInterval(session?: Session) {
  if (!session) return false
  if (!TERMINAL.has(session.status)) return 2000
  if (!session.spec_enabled && session.spec_status === 'pending') {
    return session.unanalyzed_inputs ? 2000 : false
  }
  return session.spec_status === 'pending' || session.spec_status === 'analyzing' || session.spec_status === 'ready'
    ? 2000
    : false
}

export interface MessageAttachment {
  id?: string
  name: string
  content_type?: string
  delivery_state?: string
  delivered_message_id?: string
}

export interface SessionMessage {
  id: string
  role: 'user' | 'assistant'
  text: string
  version?: number
  sequence?: number
  parent_message_id?: string
  replaces_message_id?: string
  decisions?: InputDecision[]
  attachments?: MessageAttachment[]
}

export interface InputDecision {
  subject: string
  version: number
  source_id: string
}

export interface MaterialSummary {
  name?: string
  content_type?: string | undefined
  id?: string | undefined
  role?: string | undefined
  state?: string | undefined
}

export interface MaterialView {
  id: string
  intake_id?: string
  parent_id?: string
  role?: string
  name: string
  content_type?: string
  size: number
  sha256: string
  state: string
  locator?: string
  created_at: number
}

export interface InputAttachment {
  id?: string | undefined
  name?: string | undefined
  content_type?: string | undefined
  data_base64?: string | undefined
}

export interface Input {
  id: string
  kind: string
  text?: string
  revision?: number
  parent_message_id?: string
  replaces_message_id?: string
  decisions?: InputDecision[]
  publish_material_ids?: string[]
  attachments?: InputAttachment[]
}

export interface Message extends SessionMessage {}

export async function postIntake(repo: string, input: Input, idempotencyKey?: string): Promise<{ data: Session }> {
  return writeJson<Session>({
    path: '/api/v1/intakes',
    method: 'POST',
    body: { repo, input },
    idempotencyKey: idempotencyKey ?? input.id,
  })
}

export async function getIntakes(signal?: AbortSignal) {
  const response = await getJson<{ intakes: Session[] }>({ path: '/api/v1/intakes', signal })
  return response.intakes
}

export async function getIntake(id: string, signal?: AbortSignal) {
  return getJson<Session>({ path: `/api/v1/intakes/${encodeURIComponent(id)}`, signal })
}

export async function postInput(id: string, input: Input): Promise<{ data: Session }> {
  return writeJson<Session>({
    path: `/api/v1/intakes/${encodeURIComponent(id)}/inputs`,
    method: 'POST',
    body: input,
    idempotencyKey: input.id,
  })
}

function encodeQuery(params: Record<string, string>): string {
  const query = new URLSearchParams()
  for (const [key, value] of Object.entries(params)) {
    if (value !== '') query.set(key, value)
  }
  return query.toString()
}

async function readMaterialResponse(response: Response, secrets: string[]): Promise<MaterialView> {
  const text = await response.text()
  if (!response.ok) throw parseDaemonError(response.status, text, secrets)
  try {
    const view = JSON.parse(text) as MaterialView
    if (typeof view.id !== 'string' || view.id === '') throw new Error('missing material id')
    return view
  } catch {
    throw {
      kind: 'malformed',
      status: response.status,
      message: toSingleLine(redactSecrets('Expected a material view from the daemon.', secrets.join(' '))),
    } satisfies ApiFailure
  }
}

async function postMaterial(
  path: string,
  contentType: string,
  data: Uint8Array,
  operationId: string,
  signal?: AbortSignal,
): Promise<MaterialView> {
  const deadline = signal ?? AbortSignal.timeout(MATERIAL_UPLOAD_TIMEOUT_MS)
  let response: Response
  try {
    response = await fetch(path, {
      method: 'POST',
      headers: { ...daemonAcceptHeaders(), 'Content-Type': contentType, 'Idempotency-Key': operationId },
      body: data as BodyInit,
      credentials: 'same-origin',
      cache: 'no-store',
      redirect: 'error',
      signal: deadline,
    })
  } catch (cause: unknown) {
    if (signal?.aborted) throw cause
    throw networkFailure(cause)
  }
  return readMaterialResponse(response, [operationId])
}

export const MATERIAL_UPLOAD_TIMEOUT_MS = 60_000

export async function uploadStandaloneMaterial(parameters: {
  repo: string
  createKey: string
  operationId: string
  name: string
  contentType: string
  data: Uint8Array
  parentId?: string
  signal?: AbortSignal
}): Promise<MaterialView> {
  const query = encodeQuery({
    create_key: parameters.createKey,
    name: parameters.name,
    parent_id: parameters.parentId ?? '',
    repo: parameters.repo,
  })
  return postMaterial(
    `/api/v1/intake-materials?${query}`,
    parameters.contentType,
    parameters.data,
    parameters.operationId,
    parameters.signal,
  )
}

export async function uploadSessionMaterial(parameters: {
  sessionId: string
  operationId: string
  name: string
  contentType: string
  data: Uint8Array
  parentId?: string
  signal?: AbortSignal
}): Promise<MaterialView> {
  const query = encodeQuery({ name: parameters.name, parent_id: parameters.parentId ?? '' })
  return postMaterial(
    `/api/v1/intakes/${encodeURIComponent(parameters.sessionId)}/materials?${query}`,
    parameters.contentType,
    parameters.data,
    parameters.operationId,
    parameters.signal,
  )
}

export async function lookupMaterialOperation(parameters: {
  repo: string
  createKey: string
  operationId: string
  signal?: AbortSignal
}): Promise<MaterialView | null> {
  const query = encodeQuery({
    create_key: parameters.createKey,
    operation_id: parameters.operationId,
    repo: parameters.repo,
  })
  try {
    return await getJson<MaterialView>({ path: `/api/v1/intake-materials?${query}`, signal: parameters.signal })
  } catch (failure) {
    if (isNotFound(failure)) return null
    throw failure
  }
}

export async function lookupSessionMaterialOperation(parameters: {
  sessionId: string
  operationId: string
  signal?: AbortSignal
}): Promise<MaterialView | null> {
  const query = encodeQuery({ operation_id: parameters.operationId })
  try {
    return await getJson<MaterialView>({
      path: `/api/v1/intakes/${encodeURIComponent(parameters.sessionId)}/materials?${query}`,
      signal: parameters.signal,
    })
  } catch (failure) {
    if (isNotFound(failure)) return null
    throw failure
  }
}

function isNotFound(failure: unknown): boolean {
  return (
    typeof failure === 'object' &&
    failure !== null &&
    'kind' in failure &&
    (failure as { kind?: unknown }).kind === 'server' &&
    (failure as { status?: unknown }).status === 404
  )
}

export async function listSessionMaterials(sessionId: string, signal?: AbortSignal): Promise<MaterialView[]> {
  const response = await getJson<{ materials: MaterialView[] }>({
    path: `/api/v1/intakes/${encodeURIComponent(sessionId)}/materials`,
    signal,
  })
  return Array.isArray(response.materials) ? response.materials : []
}

export function materialContentUrl(sessionId: string, materialId: string): string {
  return `/api/v1/intakes/${encodeURIComponent(sessionId)}/materials/${encodeURIComponent(materialId)}/content`
}
