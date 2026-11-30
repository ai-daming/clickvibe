/**
 * #195 exact-session confirmed history reader.
 *
 * `sessions.binding(id)?.session` is the SessionFace (getSnapshot/loadOlder)
 * reader. The snapshot window is paged: when `hasMore` is set we page with
 * `loadOlder()` until complete, under a bounded page/time budget (a stalled
 * loadOlder promise is bounded by the same deadline). Every read validates
 * the runtime snapshot shape — sessionId, openState, boolean hasMore/
 * loadingOlder — against the slot-owned session; on failure we return a
 * visible blocked reason instead of silently publishing an arbitrary clip.
 */

import { extractConfirmedEntries, type ConfirmedEntry } from './alignment-keys.ts'

export interface HistoryFace {
  getSnapshot(): unknown
  loadOlder(): Promise<void>
}

export type HistoryResult = { ok: true; entries: ConfirmedEntry[] } | { ok: false; reason: string }

/** Runtime-validated subset of ConversationSnapshot used here. */
interface SnapShape {
  sessionId: string
  openState?: string
  hasMore: boolean
  loadingOlder: boolean
}

const MAX_PAGES = 50
const MAX_WAIT_MS = 10_000

/** Runtime inspection of the raw snapshot; typed only after validation. */
function validate(raw: unknown): SnapShape | { error: string } {
  if (typeof raw !== 'object' || raw === null) return { error: '当前会话快照不可读，无法确认讨论记录' }
  const snap = raw as Record<string, unknown>
  if (typeof snap.sessionId !== 'string' || !snap.sessionId) {
    return { error: '会话快照缺少 sessionId，无法确认记录归属' }
  }
  if (typeof snap.hasMore !== 'boolean' || typeof snap.loadingOlder !== 'boolean') {
    return { error: '会话快照缺少分页状态，无法确认历史是否完整' }
  }
  if (snap.openState !== undefined && typeof snap.openState !== 'string') {
    return { error: '会话快照 openState 形状异常，无法确认历史是否完整' }
  }
  return {
    sessionId: snap.sessionId,
    openState: snap.openState as string | undefined,
    hasMore: snap.hasMore,
    loadingOlder: snap.loadingOlder,
  }
}

function guard(snap: SnapShape, expectedSessionId: string | undefined): string | null {
  if (expectedSessionId !== undefined && snap.sessionId !== expectedSessionId) {
    return `会话快照归属不匹配（${snap.sessionId} ≠ ${expectedSessionId}），已拒绝读取`
  }
  if (snap.openState !== undefined && snap.openState !== 'open') {
    return `会话历史尚未打开（${snap.openState}），请等待加载完成或重试`
  }
  return null
}

export async function collectConfirmedHistory(face: HistoryFace, expectedSessionId?: string): Promise<HistoryResult> {
  const startedAt = Date.now()
  let raw = face.getSnapshot()
  let snap = validate(raw)
  if ('error' in snap) return { ok: false, reason: snap.error }
  let pages = 0
  while (snap.hasMore) {
    const blocked = guard(snap, expectedSessionId)
    if (blocked) return { ok: false, reason: blocked }
    if (Date.now() - startedAt > MAX_WAIT_MS) {
      return { ok: false, reason: '会话历史加载超时，未能确认完整记录；请稍后重试（未做截断）' }
    }
    if (pages >= MAX_PAGES) {
      return {
        ok: false,
        reason: '会话历史过长，未能完整确认（避免任意截断）；请减少讨论范围后重试',
      }
    }
    if (!snap.loadingOlder) {
      pages += 1
      // loadOlder is async: bound a stalled promise on the same deadline;
      // rejections become a useful HistoryResult, never a rejected Promise.
      const remaining = MAX_WAIT_MS - (Date.now() - startedAt)
      const timer = sleep(Math.max(remaining, 0))
      const outcome = await Promise.race([
        face.loadOlder().then(
          () => 'done' as const,
          (err: unknown) => `error:${err instanceof Error ? err.message : String(err)}`,
        ),
        timer.promise.then(() => 'timeout' as const),
      ]).finally(() => timer.cancel())
      if (outcome === 'timeout') {
        return { ok: false, reason: '会话历史加载停滞，未能确认完整记录；请稍后重试（未做截断）' }
      }
      if (outcome.startsWith('error:')) {
        return { ok: false, reason: `会话历史加载失败，无法确认完整记录：${outcome.slice('error:'.length)}` }
      }
    } else {
      const timer = sleep(20)
      await timer.promise.finally(() => timer.cancel())
    }
    raw = face.getSnapshot()
    const next = validate(raw)
    if ('error' in next) return { ok: false, reason: next.error }
    if (next.sessionId !== snap.sessionId) {
      return { ok: false, reason: `会话快照在分页过程中切换（${snap.sessionId} → ${next.sessionId}），已拒绝读取` }
    }
    snap = next
  }
  const blocked = guard(snap, expectedSessionId)
  if (blocked) return { ok: false, reason: blocked }
  return { ok: true, entries: extractConfirmedEntries(raw) }
}

function sleep(ms: number): { promise: Promise<void>; cancel: () => void } {
  let timer: ReturnType<typeof setTimeout> | undefined
  const promise = new Promise<void>((resolve) => {
    timer = setTimeout(resolve, ms)
  })
  return {
    promise,
    cancel: () => {
      if (timer !== undefined) clearTimeout(timer)
    },
  }
}
