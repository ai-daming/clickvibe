import type { Item } from '../../api/types'
import { statusText } from '../../lib/derive'

// Pure derivations for the 工单总览 view (issue #628). The Server owns the
// redacted, length-bounded `detail`; the console only collapses whitespace,
// caps one card line, and adds the structured next retry/check time when
// an automatic wait carries one. Placeholders cover older responses that
// omit a derived detail without guessing any cause locally.

const STALLED = new Set(['blocked', 'paused', 'approval', 'needs_input', 'waiting'])

const STALL_PLACEHOLDER: Record<string, string> = {
  blocked: '等待依赖或项目条件满足，暂不领取',
  paused: '已暂停，等待人工恢复',
  approval: '等待批准合并 PR',
  needs_input: '等待你答复，请点开工单处理',
  waiting: 'Lead 正在等待你的答复，请点开工单处理',
}

const STALL_MAX = 160

/** Automatic backoff waits (status blocked + structured wait_kind) are not a
 *  manual blocker, matching the Server's autoWait distinction. */
export function isAutoWait(it: Item): boolean {
  return it.status === 'blocked' && typeof it.wait_kind === 'string' && it.wait_kind !== ''
}

/** The next retry/check moment in the browser's local zone, or '' when the
 *  record has no parseable structured wait_next (legacy rows stay fallback). */
export function waitNextText(it: Item): string {
  if (!isAutoWait(it) || typeof it.wait_next !== 'string' || it.wait_next === '') return ''
  const t = new Date(it.wait_next)
  if (Number.isNaN(t.getTime())) return ''
  return t.toLocaleString('zh-CN', { hour12: false })
}

export function waitNextLabel(it: Item): string {
  return it.wait_kind === 'checks' ? '下次复检' : '下次重试'
}

/** One-line stall summary shown on a card; empty for non-stalled items. */
export function stallLine(it: Item): string {
  const s = it.question_id ? 'waiting' : it.status
  if (!STALLED.has(s)) return ''
  let d = String(it.detail ?? '').replace(/\s+/g, ' ').trim()
  const t = waitNextText(it)
  if (t) {
    const suffix = (d ? '；' : '') + waitNextLabel(it) + '：' + t
    if (d.length + suffix.length > STALL_MAX) {
      d = d.slice(0, STALL_MAX - suffix.length - 1) + '…'
    }
    return d + suffix
  }
  if (d) return d.length > STALL_MAX ? d.slice(0, STALL_MAX) + '…' : d
  return STALL_PLACEHOLDER[s] ?? ''
}

/** Badge wording for one card: automatic retry, waiting-on-user, or status. */
export function itemStatusLabel(it: Item): string {
  if (isAutoWait(it)) return '自动重试中'
  if (it.question_id) return '等待你答复'
  return statusText(it.status)
}
