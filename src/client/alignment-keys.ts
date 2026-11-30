/**
 * #195 pure helpers for DSH conversation soft alignment.
 * No host/daemon imports: fully unit-testable from the Node test runner.
 *
 * Confirmed-entry rules (actual node shapes):
 * - user / steering nodes: `content` blocks with `block.type === 'text'`
 * - assistant nodes:       `blocks`  blocks with `block.kind === 'text'`
 * Tool/reasoning/interrupted nodes and the unsent draft are omitted — the
 * human explicitly publishes only confirmed visible text of THIS session.
 */

/** FNV-1a (32-bit) rendered as 8 lowercase hex chars. Deterministic everywhere. */
export function fnv1a(input: string): string {
  let hash = 0x811c9dc5
  for (let i = 0; i < input.length; i += 1) {
    hash ^= input.charCodeAt(i)
    hash = Math.imul(hash, 0x01000193)
  }
  return (hash >>> 0).toString(16).padStart(8, '0')
}

/** One confirmed transcript entry with its stable session event identity. */
export interface ConfirmedEntry {
  role: 'user' | 'steering' | 'assistant'
  seq: number
  text: string
}

const ISSUE_BODY_MAX_BYTES = 64 * 1024

/**
 * Pull the confirmed visible entries from a conversation snapshot shape.
 * Unknown shapes yield [] — the caller decides whether that blocks.
 */
export function extractConfirmedEntries(snapshot: unknown): ConfirmedEntry[] {
  const nodes = locateNodes(snapshot)
  const out: ConfirmedEntry[] = []
  for (const node of nodes) {
    if (typeof node !== 'object' || node === null) continue
    const kind = str(node, 'kind')
    if (kind !== 'user' && kind !== 'steering' && kind !== 'assistant') continue
    if (kind === 'assistant' && (node as { interrupted?: unknown }).interrupted === true) continue
    const seq = typeof (node as { seq?: unknown }).seq === 'number' ? (node as { seq: number }).seq : -1
    if (seq < 0) continue
    const raw = kind === 'assistant' ? blocksText(node, 'blocks', 'kind') : blocksText(node, 'content', 'type')
    const text = raw.trim()
    if (!text) continue
    out.push({ role: kind, seq, text })
  }
  return out
}

function locateNodes(snapshot: unknown): unknown[] {
  if (typeof snapshot !== 'object' || snapshot === null) return []
  const chat = (snapshot as { chat?: unknown }).chat
  if (typeof chat === 'object' && chat !== null) {
    const legacy = (chat as { legacy?: unknown }).legacy
    if (typeof legacy === 'object' && legacy !== null && Array.isArray((legacy as { nodes?: unknown }).nodes)) {
      return (legacy as { nodes: unknown[] }).nodes
    }
  }
  const top = (snapshot as { nodes?: unknown }).nodes
  return Array.isArray(top) ? top : []
}

/** Flatten one node's block list; only text blocks of the right field count. */
function blocksText(node: object, field: 'content' | 'blocks', typeField: 'type' | 'kind'): string {
  const blocks = (node as Record<string, unknown>)[field]
  if (!Array.isArray(blocks)) return ''
  const parts: string[] = []
  for (const block of blocks) {
    if (typeof block !== 'object' || block === null) continue
    if ((block as Record<string, unknown>)[typeField] !== 'text') continue
    const text = (block as Record<string, unknown>).text
    if (typeof text === 'string' && text.trim()) parts.push(text.trim())
  }
  return parts.join('\n')
}

function str(value: object, field: string): string {
  const v = (value as Record<string, unknown>)[field]
  return typeof v === 'string' ? v : ''
}

// ---------------------------------------------------------------------------
// Idempotency keys (daemon pattern /^[\w.-]{1,128}$/)
// ---------------------------------------------------------------------------

/** Whole-handoff guard + intake creation: stable per (repo, session). */
export function handoffKey(repo: string, sessionId: string): string {
  return `cv195-h-${fnv1a(`${repo}\u0000${sessionId}`)}-${fnv1a(`${sessionId}\u0000${repo}`)}`
}

/** One append entry: stable per (repo, session, seq, role, content). */
export function entryKey(repo: string, sessionId: string, entry: ConfirmedEntry): string {
  return `cv195-e-${fnv1a(`${repo}\u0000${sessionId}\u0000${entry.seq}\u0000${entry.role}\u0000${entry.text}`)}`
}

/** Promote: stable per (repo, session, intake, frozen title). */
export function promoteKey(repo: string, sessionId: string, intakeId: string, title: string): string {
  return `cv195-p-${fnv1a(`${repo}\u0000${sessionId}\u0000${intakeId}\u0000${title}`)}`
}

export function steerKey(
  sessionId: string,
  globalTaskId: string,
  text: string,
  operationIdentity?: string | number,
): string {
  return `cv195-s-${fnv1a(`${sessionId}\u0000${globalTaskId}\u0000${text}\u0000${operationIdentity ?? ''}`)}`
}

export function replyKey(sessionId: string, questionId: string, answer: string, revision: number): string {
  return `cv195-r-${fnv1a(`${sessionId}\u0000${questionId}\u0000${answer}\u0000${revision}`)}`
}

// ---------------------------------------------------------------------------
// Intake body + title
// ---------------------------------------------------------------------------

export type BodyResult = { ok: true; body: string } | { ok: false; reason: string }

/**
 * Assemble the intake body from confirmed entries: plain confirmed text in
 * order, no invented transport markers inside the human text. The 64 KiB
 * cap is per JSON IntakeMessage request — each entry's serialized
 * `{author, text}` body is checked BEFORE any write; there is no invented
 * aggregate budget and no clipping.
 */
export function assembleIntakeBody(entries: ConfirmedEntry[]): BodyResult {
  if (entries.length === 0) return { ok: false, reason: '当前会话没有可发布的已确认内容' }
  const encoder = new TextEncoder()
  for (const entry of entries) {
    const bytes = encoder.encode(JSON.stringify({ author: entry.role, text: entry.text })).length
    if (bytes > ISSUE_BODY_MAX_BYTES) {
      return {
        ok: false,
        reason: `第 ${entry.seq} 条记录序列化后 ${bytes} 字节，超过单条 Intake 消息上限 64 KiB；请精简该条讨论后重试（未做静默截断）`,
      }
    }
  }
  return { ok: true, body: entries.map((e) => e.text).join('\n\n') }
}

/**
 * Title from confirmed text only: first user entry, markdown decorations
 * stripped, cut at 60 chars. A bare issue-reference line ("#123", "GH #9")
 * is NOT promoted to a title — take the next usable line instead, else the
 * neutral fallback. Avoids inferring an issue reference from arbitrary
 * markdown first lines.
 */
export function deriveTitle(entries: ConfirmedEntry[]): string {
  const refPattern = /^(?:#\d+|gh\s*#?\d+|issue\s*#?\d+)$/i
  const candidates = entries.filter((e) => e.role === 'user').map((e) => e.text)
  if (candidates.length === 0) candidates.push(...entries.map((e) => e.text))
  for (const candidate of candidates) {
    for (const line of candidate.split(/\r?\n/)) {
      const raw = line.trim()
      if (!raw) continue
      // Bare issue references are skipped BEFORE decoration stripping so
      // '#123' is never mangled into a meaningless '123' title.
      if (refPattern.test(raw)) continue
      const cleaned = raw
        .replace(/^#+\s*/, '')
        .replace(/^[-*+]\s*/, '')
        .replace(/^>\s*/, '')
        .trim()
      if (!cleaned || refPattern.test(cleaned)) continue
      return cleaned.slice(0, 60)
    }
  }
  return 'ClickVibe 对话建单'
}
