/**
 * #195 exact-session host context: workspace path → repo resolution, and
 * revision-safe draft clearing. Resolves ONLY the given session id — never
 * the globally selected session, never a recent/first workspace fallback.
 */

import { getClientContext } from './dsh-bridge.ts'

interface SessionListSnap {
  current?: string
  byId?: Record<string, { cwd?: string }>
}

interface WorkspaceListSnap {
  items?: ReadonlyArray<{ workspaceId: string; path: string; sessionIds?: readonly string[] }>
}

interface AgentContextLike {
  /** opaque; only ever handed back to conversation.input.for() */
  __brand?: never
}

interface InputStateLike {
  draft: string
  draftRev: number
}

interface SessionInputLike {
  state: { getSnapshot(): InputStateLike }
  setDraft(text: string): void
}

interface ConversationServiceLike {
  input: { for(actx: unknown): SessionInputLike }
}

function sessionsService():
  | { list?: { getSnapshot?(): SessionListSnap }; scope?(id: string): unknown; binding?(id: string): unknown }
  | undefined {
  return getClientContext()?.get('sessions') as
    | { list?: { getSnapshot?(): SessionListSnap }; scope?(id: string): unknown; binding?(id: string): unknown }
    | undefined
}

/**
 * Exact workspace path for one session id: the session's own cwd, else the
 * unique workspace listing the session. Two or zero candidates = blocked.
 */
export function resolveWorkspacePath(sessionId: string): { ok: true; path: string } | { ok: false; reason: string } {
  const sessions = sessionsService()
  const cwd = sessions?.list?.getSnapshot?.()?.byId?.[sessionId]?.cwd
  if (typeof cwd === 'string' && cwd.trim()) return { ok: true, path: cwd }

  const workspaces = getClientContext()?.get('workspaces') as
    | { list?: { getSnapshot?(): WorkspaceListSnap } }
    | undefined
  const items = workspaces?.list?.getSnapshot?.()?.items ?? []
  const matches = items.filter((item) => item.sessionIds?.includes(sessionId) && item.path)
  if (matches.length === 1) return { ok: true, path: matches[0].path }
  if (matches.length === 0) {
    return { ok: false, reason: `无法确定会话 ${sessionId} 所属工作区（cwd 缺失且无唯一匹配工作区）` }
  }
  return { ok: false, reason: `会话 ${sessionId} 匹配到 ${matches.length} 个工作区，无法唯一确定目标仓库` }
}

export type RepoResult = { ok: true; repo: string } | { ok: false; reason: string }

/** Resolve the exact GitHub repo for one session via the scoped host route. */
export async function resolveSessionRepo(sessionId: string): Promise<RepoResult> {
  const path = resolveWorkspacePath(sessionId)
  if (!path.ok) return path
  try {
    const res = await fetch(`/clickvibe/api/daemon/workspace-repo?path=${encodeURIComponent(path.path)}`)
    const data = (await res.json().catch(() => null)) as { repo?: unknown; error?: { message?: string } } | null
    if (res.ok && typeof data?.repo === 'string' && data.repo.includes('/')) return { ok: true, repo: data.repo }
    return {
      ok: false,
      reason: data?.error?.message ?? `无法解析工作区仓库（${res.status}）；已拒绝降级猜测`,
    }
  } catch (err) {
    return { ok: false, reason: `仓库解析请求失败：${err instanceof Error ? err.message : String(err)}` }
  }
}

/** SessionFace for one exact session id (getSnapshot/loadOlder reader). */
export function resolveSessionFace(
  sessionId: string,
): { ok: true; face: { getSnapshot(): unknown; loadOlder(): Promise<void> } } | { ok: false; reason: string } {
  const sessions = sessionsService()
  if (typeof sessions?.binding !== 'function') {
    return { ok: false, reason: '当前 DSH 宿主未提供 sessions.binding 服务，无法读取会话记录' }
  }
  const binding = sessions.binding(sessionId) as { session?: unknown } | undefined
  const face = binding?.session as { getSnapshot?: unknown; loadOlder?: unknown } | undefined
  if (
    typeof face !== 'object' ||
    face === null ||
    typeof face.getSnapshot !== 'function' ||
    typeof face.loadOlder !== 'function'
  ) {
    return { ok: false, reason: `当前宿主无法读取会话 ${sessionId} 的快照记录（binding/session 缺失）` }
  }
  return { ok: true, face: face as { getSnapshot(): unknown; loadOlder(): Promise<void> } }
}

/** AgentContext for one exact session id (conversation.input.for target). */
export function resolveSessionActx(
  sessionId: string,
): { ok: true; actx: AgentContextLike } | { ok: false; reason: string } {
  const sessions = sessionsService()
  if (typeof sessions?.scope !== 'function') {
    return { ok: false, reason: '当前 DSH 宿主未提供 sessions.scope 服务，无法定位会话输入' }
  }
  const actx = sessions.scope(sessionId)
  if (actx === undefined || actx === null) {
    return { ok: false, reason: `会话 ${sessionId} 不在当前作用域内，无法定位其输入框` }
  }
  return { ok: true, actx: actx as AgentContextLike }
}

export interface DraftCapture {
  draft: string
  draftRev: number
}

/**
 * Clear the draft only if NOTHING changed since the click: same session in
 * scope AND (draft, draftRev) both still equal what was captured. A newer
 * draft or a switched session is never overwritten. Callers capture the
 * click-time draft+draftRev from the slot owner share themselves.
 */
export function clearDraftIfUnchanged(sessionId: string, capture: DraftCapture | null): void {
  if (!capture) return
  const actx = resolveSessionActx(sessionId)
  if (!actx.ok) return
  const conversation = getClientContext()?.get('conversation') as ConversationServiceLike | undefined
  if (typeof conversation?.input?.for !== 'function') return
  try {
    const input = conversation.input.for(actx.actx)
    const state = input.state.getSnapshot()
    if (state.draft !== capture.draft || state.draftRev !== capture.draftRev) return
    input.setDraft('')
  } catch {
    // best effort: an unchanged draft left in place is safe
  }
}
