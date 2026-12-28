import type { ConvView, Item, Message } from '../api/types'
import { interventionKinds } from './intervention'

// Server tolerance: derived list fields may arrive as null (JSON null for
// what the Go side marshals as a nil slice/map). Normalization happens once,
// at the Workspace boundary, so every consumer sees plain arrays.
export function normalizeConvView(c: ConvView): ConvView {
  return {
    ...c,
    messages: Array.isArray(c.messages) ? c.messages : [],
    drafts: Array.isArray(c.drafts) ? c.drafts : [],
    confirms: c.confirms && typeof c.confirms === 'object' ? c.confirms : {},
    // #952: server-controlled opt-in and verified associations. A null or
    // malformed array is the same as absent (legacy behaviour), and the
    // list itself is display-only.
    continued_discussion: c.continued_discussion === true,
    issues: Array.isArray(c.issues) ? c.issues.filter((i) => i && typeof i.id === 'string') : undefined,
  }
}

// #952/#953: true only for a conversation the server opted into continued
// discussion after create/reuse/close. #953 removed the `kind:
// 'development'` exception: the main input reaches the conversation's
// assistant everywhere (history, association and after close), so a
// ticket-direct entry with the server opt-in talks on its conversation
// too. Absent means legacy routes (no talk after binding).
export function continuedDiscussion(conv: Pick<ConvView, 'continued_discussion' | 'kind'>): boolean {
  return conv.continued_discussion === true
}

// Single authoritative derivations of what the user sees: status wording,
// the "whose turn" badge, readable list entries and top-pinning. The Server
// remains the source of truth; these functions never guess facts the data
// does not carry.

const STATUS_TEXT: Record<string, string> = {
  available: '待领取',
  starting: '启动中',
  running: '进行中',
  blocked: '受阻',
  needs_input: '等待你答复',
  approval: '待批准',
  closed: '已关闭',
  paused: '已暂停',
  cancelled: '已取消',
}

export function statusText(status: string): string {
  return STATUS_TEXT[status] ?? status
}

// The phases the workbench badge distinguishes. Derived from the intake
// conversation plus the desk item of its bound issue.
export type TurnPhase =
  | 'discussing' // 建单前讨论中
  | 'intake_unavailable' // 模型未启用
  | 'developing' // Team 开发中·无需操作
  | 'waiting_you' // 等待你答复
  | 'approving' // 待批准交付
  | 'delivered' // 已交付
  | 'stalled' // 暂停/受阻

export interface TurnState {
  phase: TurnPhase
  label: string
  dot: string // css color class for the list status dot
}

export function turnOf(conv: Pick<ConvView, 'issue_id' | 'archived_at'>, item?: Item, modelEnabled = true): TurnState {
  if (!conv.issue_id) {
    if (!modelEnabled) return { phase: 'intake_unavailable', label: '讨论暂不可用', dot: 'bg-inkMuted' }
    return { phase: 'discussing', label: '讨论中', dot: 'bg-accent' }
  }
  const s = item?.status ?? ''
  // #1006/F1: the shared human-intervention classification decides whether
  // a handback is a failure, a real question or a human decision to confirm.
  const kinds = item ? interventionKinds(item) : []
  switch (s) {
    case 'needs_input':
      if (kinds.includes('failed')) return { phase: 'stalled', label: '执行失败', dot: 'bg-danger' }
      if (kinds.includes('ask')) {
        return { phase: 'waiting_you', label: '等待你答复', dot: 'bg-danger' }
      }
      return { phase: 'stalled', label: '待人工确认', dot: 'bg-danger' }
    case 'approval':
      return { phase: 'approving', label: '待批准交付', dot: 'bg-danger' }
    case 'closed':
      return { phase: 'delivered', label: '已交付', dot: 'bg-ok' }
    case 'paused':
    case 'blocked':
      return { phase: 'stalled', label: statusText(s), dot: 'bg-inkMuted' }
    case 'cancelled':
      return { phase: 'delivered', label: '已取消', dot: 'bg-inkMuted' }
    default:
      // available / starting / running / unknown. A running desk with a real
      //       replyable Lead question (shared #1006 classification) waits on the
      // user; automatic waits and plain running never do.
      if (kinds.includes('ask')) {
        return { phase: 'waiting_you', label: '等待你答复', dot: 'bg-danger' }
      }
      return { phase: 'developing', label: 'Team 开发中 · 无需操作', dot: 'bg-ok' }
  }
}

// True when the desk is asking this user something (a Lead question or a
// delivery approval) — these conversations pin to the top of the list. The
// judgement is the shared #1006 human-intervention classification (a body
// proposal alone keeps its tab but does not pin the conversation, and an
// automatic wait never pins).
export function needsUserTurn(item?: Item): boolean {
  if (!item) return false
  const kinds = interventionKinds(item)
  return kinds.some((kind) => kind !== 'proposal')
}

// Readable list entry: before an issue exists, the first sentence of the
// user's opening message; afterwards the issue title with its #id.
export function convTitle(conv: ConvView, item?: Item): string {
  if (conv.issue_id) {
    const id = conv.issue_id
    const title = item?.issue.title ?? conv.drafts[conv.drafts.length - 1]?.title
    return title ? `#${id} ${title}` : `#${id}`
  }
  const firstUser = conv.messages.find((m) => m.role === 'user' && m.text.trim())
  if (!firstUser) return '（未输入内容）'
  return firstSentence(firstUser)
}

function firstSentence(m: Message): string {
  const t = m.text.replace(/\s+/g, ' ').trim()
  // Avoid lookbehind when rendering the first unbound conversation.
  const end = t.search(/[。！？!?]/)
  const line = end === -1 ? t : t.slice(0, end + 1)
  return line.length > 42 ? line.slice(0, 42) + '…' : line
}

// Sort for the list: conversations waiting on the user first, then newest.
// The server already returns newest first; we keep that order inside groups.
export function sortConversations(convs: ConvView[], itemOf: (c: ConvView) => Item | undefined): ConvView[] {
  const top: ConvView[] = []
  const rest: ConvView[] = []
  for (const c of convs) (needsUserTurn(itemOf(c)) ? top : rest).push(c)
  return [...top, ...rest]
}

export function previewMaterialPath(convID: string, a: { id?: string; ref: string }): string | null {
  if (!a.id) return null
  const expected = `/api/conversations/${encodeURIComponent(convID)}/materials/${encodeURIComponent(a.id)}`
  // The server-created id is the only thing that resolves to bytes; a ref
  // that does not point at the conversation's own material path is never
  // rendered or downloaded.
  return a.ref === expected ? expected : null
}

function attachmentKey(a: NonNullable<Message['attachments']>[number]): string {
  if (a.id) return `id:${a.id}`
  if (a.ref) return `ref:${a.ref}`
  return `name:${a.name ?? ''}`
}

// Merge the conversation snapshot's own history (pre-binding requirement
// chat plus local server notices) with the issue-side discussion
// (GET /api/issues/discussion = issue comments + the bound conversation's
// local server notices, see engine.go commentMessages). The discussion view
// deliberately carries only comments and announcements, so replacing the
// snapshot wholesale would drop the pre-issue history.
//
// The snapshot and the discussion overlap in two real contract shapes:
//   - local server notices are copied verbatim into the discussion view
//     (same role, text and timestamp; the discussion copy drops request_id);
//   - a bound upload is stored locally as a role=user, text='' carrier with
//     request_id + attachments, while the discussion view merges those
//     attachment bytes onto the comment itself.
// Drop only those mirrored local copies and keep everything else; identical
// text at a different time is a distinct message and must survive.
export function mergeTimeline(local: Message[], discussion: Message[] | null | undefined): Message[] {
  if (!discussion || !discussion.length) return local
  const mirrored = new Set(discussion.map((m) => `${m.role}\u0000${m.text.trim()}\u0000${m.at}`))
  const discussionAtts = new Set<string>()
  for (const m of discussion) {
    for (const a of m.attachments ?? []) discussionAtts.add(attachmentKey(a))
  }
  const keptLocal = local.filter((m) => {
    if (mirrored.has(`${m.role}\u0000${m.text.trim()}\u0000${m.at}`)) return false
    const atts = m.attachments ?? []
    if (m.role === 'user' && !m.text.trim() && atts.length > 0 && atts.every((a) => discussionAtts.has(attachmentKey(a)))) {
      return false
    }
    return true
  })
  const merged = [...keptLocal, ...discussion]
  return merged.sort((a, b) => {
    const ta = new Date(a.at).getTime() || 0
    const tb = new Date(b.at).getTime() || 0
    return ta - tb
  })
}

const IMAGE_TYPES = ['image/png', 'image/jpeg', 'image/gif', 'image/webp']

export function isImageType(ct?: string): boolean {
  const kind = (ct ?? '').split(';')[0].trim().toLowerCase()
  return IMAGE_TYPES.includes(kind)
}

const ROLE_NAMES: Record<string, string> = {
  user: '我',
  assistant: '助手',
  server: 'Server',
  lead: 'Lead',
  private: 'Server',
}

export function roleName(role: string): string {
  return ROLE_NAMES[role] ?? role
}

export function formatBytes(size: number): string {
  if (size < 1024) return `${size} 字节`
  if (size < 1048576) return `${(size / 1024).toFixed(1)} KiB`
  return `${(size / 1048576).toFixed(1)} MiB`
}

export function formatTime(at: string): string {
  const d = new Date(at)
  return Number.isNaN(d.getTime()) ? '' : d.toLocaleString()
}
