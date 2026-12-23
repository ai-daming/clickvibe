// Locator, validation and paginated loading for the Web private conversation
// archive drill-down (issue #646).
//
// Visibility is owned by the Connector's owner-only read-back
// (/api/conversations/{id}/archive): the archived scope binds channel,
// conversation and owner, and binding an Issue never widens it. This module
// only talks to that existing endpoint, keeps its cursor pagination, and
// validates every returned record against the requested Web conversation
// before anything can reach the UI. Feishu private conversations are never
// loaded here: they stay on their original channel.

export interface PrivateArchiveScope {
  channel?: string
  conversation?: string
  user?: string
  project?: string
  chat?: string
  bot?: string
  root?: string
}

export interface PrivateArchiveMessage {
  direction?: string
  sender?: string
  text?: string
  attachments?: string[]
  raw?: string
}

export interface PrivateArchiveDuplicate {
  id?: string
  title?: string
}

export interface PrivateArchiveDraft {
  version?: number
  request_id?: string
  title?: string
  body?: string
  duplicates?: PrivateArchiveDuplicate[]
}

export interface PrivateArchiveToolCall {
  name?: string
  input?: string
  output?: string
}

export interface PrivateArchiveMaterial {
  ref?: string
  version?: number
  digest?: string
}

export interface PrivateArchiveAttachment {
  digest?: string
  name?: string
  content_type?: string
  size?: number
}

export interface PrivateArchiveDecision {
  action?: string
  actor?: string
  draft_version?: number
  issue?: string
  request_id?: string
  outcome?: string
  text?: string
}

export interface PrivateArchiveCost {
  amount?: number | null
  currency?: string
  basis?: string
  pricing_version?: string
  source?: string
}

export interface PrivateArchiveFact {
  cli?: string
  native_session_id?: string
  request_id?: string
  message_id?: string
  index?: number
  origin?: string
  file?: string
  line?: number
  raw_usage?: unknown
  occurred_at?: string
  model?: string
  provider?: string
  api?: string
  stop_reason?: string
  is_error?: boolean
  error_kind?: string
  input_tokens?: number | null
  output_tokens?: number | null
  cache_read_tokens?: number | null
  cache_write_tokens?: number | null
  cost?: PrivateArchiveCost | null
  attempt?: number
  previous_model?: string
  previous_provider?: string
  switch_reason?: string
}

export interface PrivateArchiveUsage {
  requests?: number
  input_tokens?: number
  output_tokens?: number
}

export interface PrivateArchiveJournalEntry {
  rel?: string
  digest?: string
  size?: number
}

export interface PrivateArchiveCall {
  kind?: string
  session?: string
  launch?: number
  attempt?: number
  cli?: string
  model?: string
  native_session?: string
  native?: PrivateArchiveJournalEntry[]
  input?: string
  output?: string
  tools?: PrivateArchiveToolCall[]
  material?: PrivateArchiveMaterial[]
  decision?: string
  outcome?: string
  cause?: string
  usage?: PrivateArchiveUsage
  facts?: PrivateArchiveFact[]
  draft_version?: number
  issue?: string
}

export interface PrivateArchiveRecord {
  scope?: PrivateArchiveScope
  key?: string
  kind?: string
  time?: string
  seq?: number
  missing?: string
  message?: PrivateArchiveMessage | null
  draft?: PrivateArchiveDraft | null
  call?: PrivateArchiveCall | null
  decision?: PrivateArchiveDecision | null
  attachment?: PrivateArchiveAttachment | null
}

export interface ArchiveIndex {
  byKey: Map<string, PrivateArchiveRecord>
  messages: PrivateArchiveRecord[]
  decisions: PrivateArchiveRecord[]
  attachmentRecords: PrivateArchiveRecord[]
  /** Digest -> the archive Attachment record that authorizes its download. */
  authorized: Map<string, PrivateArchiveRecord>
}

export interface ArchiveLoadOptions {
  /** Narrow the archive query to one record kind (message/draft/call/...). */
  kind?: string
  /** Exact record key to locate inside this Web conversation. */
  key?: string
}

export interface ArchiveLoadResult {
  /** For a key lookup, the exact matching record (or none). For a kind
   * scan, every matching record of the complete archive. */
  records: PrivateArchiveRecord[]
  /** True only when every page was read and no cursor remained. */
  complete: boolean
  /** Number of archive rows inspected (progress / not-found evidence). */
  inspected: number
}

export type PrivateArchiveErrorKind =
  | 'cancelled'
  | 'forbidden'
  | 'not-found'
  | 'unavailable'
  | 'network'
  | 'timeout'
  | 'malformed'
  | 'http'

export class PrivateArchiveError extends Error {
  readonly kind: PrivateArchiveErrorKind
  readonly status: number

  constructor(kind: PrivateArchiveErrorKind, message: string, status = 0) {
    super(message)
    this.name = 'PrivateArchiveError'
    this.kind = kind
    this.status = status
  }
}

const PAGE_LIMIT = 200
const MAX_PAGES = 1000
const REQUEST_TIMEOUT_MS = 30_000

function cancelled(): PrivateArchiveError {
  return new PrivateArchiveError('cancelled', '归档加载已取消，结果不完整。')
}

function malformed(): PrivateArchiveError {
  return new PrivateArchiveError('malformed', '归档响应异常，已停止加载；结果不完整，未显示任何归档内容。')
}

function httpError(status: number): PrivateArchiveError {
  switch (status) {
    case 401:
      return new PrivateArchiveError('http', '登录状态已失效，请重新认证后再试。', status)
    case 403:
      return new PrivateArchiveError('forbidden', '当前用户无权查看该会话的私有归档，结果不完整且未显示任何内容。', status)
    case 404:
      return new PrivateArchiveError('not-found', '私有归档不存在或已缺失，未能读取原文。', status)
    case 503:
      return new PrivateArchiveError('unavailable', '私有归档服务暂不可用，未能读取原文，结果不完整。', status)
    default:
      return new PrivateArchiveError('http', `读取私有归档失败（${status}），结果不完整且未显示任何内容。`, status)
  }
}

function timeoutError(): PrivateArchiveError {
  return new PrivateArchiveError('timeout', '读取私有归档超时，结果不完整且未显示任何内容。')
}

function networkError(): PrivateArchiveError {
  return new PrivateArchiveError('network', '网络异常，无法读取私有归档；结果不完整且未显示任何内容。')
}

function isObject(v: unknown): v is Record<string, unknown> {
  return typeof v === 'object' && v !== null && !Array.isArray(v)
}

interface AttemptSignal {
  signal: AbortSignal
  timedOut: () => boolean
  cleanup: () => void
}

function linkedTimeout(parent: AbortSignal): AttemptSignal {
  const ctrl = new AbortController()
  let timedOut = false
  const timer = setTimeout(() => {
    timedOut = true
    ctrl.abort()
  }, REQUEST_TIMEOUT_MS)
  const onAbort = () => ctrl.abort()
  if (parent.aborted) ctrl.abort()
  else parent.addEventListener('abort', onAbort, { once: true })
  return {
    signal: ctrl.signal,
    timedOut: () => timedOut,
    cleanup: () => {
      clearTimeout(timer)
      parent.removeEventListener('abort', onAbort)
    },
  }
}

function isTimeoutLike(err: unknown): boolean {
  return err instanceof DOMException && (err.name === 'TimeoutError' || err.name === 'AbortError')
}

async function fetchArchivePage(path: string, parent: AbortSignal): Promise<unknown> {
  if (parent.aborted) throw cancelled()
  const attempt = linkedTimeout(parent)
  try {
    let res: Response
    try {
      res = await fetch(path, {
        cache: 'no-store',
        headers: { Accept: 'application/json' },
        signal: attempt.signal,
      })
    } catch (err) {
      if (parent.aborted) throw cancelled()
      if (attempt.timedOut() || isTimeoutLike(err)) throw timeoutError()
      throw networkError()
    }
    if (parent.aborted) {
      void res.body?.cancel().catch(() => {})
      throw cancelled()
    }
    if (!res.ok) {
      // The error body is never read or shown: only the local redacted
      // wording reaches the UI, so server internals or private bodies in a
      // non-contractual error response cannot leak.
      void res.body?.cancel().catch(() => {})
      throw httpError(res.status)
    }
    const ct = (res.headers.get('Content-Type') ?? '').toLowerCase()
    if (!ct.includes('json')) {
      void res.body?.cancel().catch(() => {})
      throw malformed()
    }
    try {
      return (await res.json()) as unknown
    } catch (err) {
      if (parent.aborted) throw cancelled()
      if (attempt.timedOut() || isTimeoutLike(err)) throw timeoutError()
      throw malformed()
    }
  } finally {
    attempt.cleanup()
  }
}

interface ParsedPage {
  records: PrivateArchiveRecord[]
  next: string
}

function parseArchivePage(data: unknown, conversation: string): ParsedPage {
  if (!isObject(data) || !Array.isArray(data.records)) throw malformed()
  const records: PrivateArchiveRecord[] = []
  for (const raw of data.records) {
    if (!isObject(raw)) throw malformed()
    const scope = raw.scope
    // Defence in depth: the owner endpoint already scopes the read, and the
    // UI still refuses any record that is not in the exact requested Web
    // conversation. Nothing from a Feishu or foreign scope can render here.
    if (
      !isObject(scope) ||
      scope.channel !== 'web' ||
      scope.conversation !== conversation
    ) {
      throw malformed()
    }
    if (typeof raw.key !== 'string' || raw.key === '' || typeof raw.kind !== 'string' || raw.kind === '') {
      throw malformed()
    }
    records.push(raw as unknown as PrivateArchiveRecord)
  }
  let next = ''
  if ('next' in data && data.next !== undefined && data.next !== null) {
    if (typeof data.next !== 'string') throw malformed()
    next = data.next
  }
  return { records, next }
}

/**
 * Read one Web private conversation through the existing owner-authorized
 * archive endpoint, keeping its cursor pagination.
 *
 * - With `options.key`, scan the (optionally kind-narrowed) pages until the
 *   exact record key is found or the archive ends. Other records returned
 *   by an older server that ignores `key` are skipped, never adopted.
 * - Without `key`, read every page of the requested kind and return only a
 *   complete result; a failed or aborted page rejects instead of handing
 *   back partial data.
 *
 * Every record is validated against the exact requested Web conversation
 * scope before it can be returned.
 */
export async function loadArchiveRecords(
  conversation: string,
  options: ArchiveLoadOptions,
  signal: AbortSignal,
  onProgress?: (count: number) => void,
): Promise<ArchiveLoadResult> {
  const wantedKind = options.kind?.trim() ?? ''
  const wantedKey = options.key ?? ''
  const all: PrivateArchiveRecord[] = []
  const seen = new Map<string, PrivateArchiveRecord>()
  const cursors = new Set<string>([''])
  let after = ''
  let inspected = 0
  for (let pageNo = 0; pageNo < MAX_PAGES; pageNo++) {
    if (signal.aborted) throw cancelled()
    const q = new URLSearchParams()
    q.set('limit', String(PAGE_LIMIT))
    if (wantedKind) q.set('kind', wantedKind)
    if (wantedKey) q.set('key', wantedKey)
    if (after) q.set('after', after)
    const path = `/api/conversations/${encodeURIComponent(conversation)}/archive?${q.toString()}`
    const raw = await fetchArchivePage(path, signal)
    const page = parseArchivePage(raw, conversation)
    inspected += page.records.length
    for (const rec of page.records) {
      const key = rec.key as string
      if (seen.has(key)) throw malformed()
      seen.set(key, rec)
      if (wantedKey) {
        if (key !== wantedKey) continue
        // Exact match: the endpoint already enforces ownership, and the
        // parse above proved this record belongs to the requested Web
        // conversation scope. Nothing else is adopted.
        return { records: [rec], complete: !page.next, inspected }
      }
      if (!wantedKind || rec.kind === wantedKind) all.push(rec)
    }
    onProgress?.(wantedKey ? inspected : all.length)
    if (!page.next) {
      return { records: wantedKey ? [] : all, complete: true, inspected }
    }
    if (page.records.length === 0 || cursors.has(page.next)) throw malformed()
    cursors.add(page.next)
    after = page.next
  }
  throw malformed()
}

/** Bytes for an archived attachment are downloadable only when this
 * conversation's archive holds the matching Attachment record; a digest
 * mentioned elsewhere (for example a call's native file entry) is not a
 * grant by itself, mirroring server/intakearchive.go. */
export function archiveAttachmentHref(conversation: string, digest: string): string {
  return `/api/conversations/${encodeURIComponent(conversation)}/archive/attachments/${encodeURIComponent(digest)}?download=1`
}

export function looksLikeDigest(s: unknown): s is string {
  return typeof s === 'string' && /^[0-9a-f]{64}$/.test(s)
}

export function recordOrder(a: PrivateArchiveRecord, b: PrivateArchiveRecord): number {
  const as = typeof a.seq === 'number' ? a.seq : 0
  const bs = typeof b.seq === 'number' ? b.seq : 0
  if (as !== bs) return as - bs
  return String(a.key ?? '').localeCompare(String(b.key ?? ''))
}

export function indexArchive(records: PrivateArchiveRecord[]): ArchiveIndex {
  const byKey = new Map<string, PrivateArchiveRecord>()
  const messages: PrivateArchiveRecord[] = []
  const decisions: PrivateArchiveRecord[] = []
  const attachmentRecords: PrivateArchiveRecord[] = []
  const authorized = new Map<string, PrivateArchiveRecord>()
  for (const rec of records) {
    if (rec.key) byKey.set(rec.key, rec)
    if (rec.kind === 'message') messages.push(rec)
    else if (rec.kind === 'decision') decisions.push(rec)
    else if (rec.kind === 'attachment') {
      attachmentRecords.push(rec)
      const digest = rec.attachment?.digest
      if (looksLikeDigest(digest) && !authorized.has(digest)) {
        authorized.set(digest, rec)
      }
    }
  }
  messages.sort(recordOrder)
  decisions.sort(recordOrder)
  attachmentRecords.sort(recordOrder)
  return { byKey, messages, decisions, attachmentRecords, authorized }
}

export type FactEvidence = 'reported' | 'true-zero' | 'missing'

/** Mirror usage.Fact.State(): explicit zeros are a real zero, absent token
 * fields are a missing report, never folded into zero. */
export function factEvidence(f: PrivateArchiveFact): FactEvidence {
  let knownZero = false
  for (const v of [f.input_tokens, f.output_tokens, f.cache_read_tokens, f.cache_write_tokens]) {
    if (typeof v !== 'number') continue
    if (v !== 0) return 'reported'
    knownZero = true
  }
  return knownZero ? 'true-zero' : 'missing'
}
