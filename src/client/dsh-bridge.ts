import type { ClientContext } from '@deepseek-ai/dsh-client-runtime/client'
import { useEffect, useState } from 'react'
import type { DshWorkspaceOption } from './types.ts'

interface ObservableLike<T> {
  getSnapshot(): T
  subscribe?(listener: () => void): () => void
}

interface WorkspaceViewLike {
  workspaceId: string
  path: string
  title: string
  sessionIds?: readonly string[]
}

interface WorkspacesServiceLike {
  list?: ObservableLike<{ items: readonly WorkspaceViewLike[]; recentWorkspaceId?: string }>
  create?: (input: { path: string }) => Promise<{ workspaceId: string }>
  pickDirectory?: () => Promise<string | null>
}

interface UiWorkspaceServiceLike {
  connectWorkspace(workspaceId: string): Promise<string>
  openSession(sessionId: string): void
}

interface SessionsServiceLike {
  list?: ObservableLike<{
    current?: string
    byId?: Record<string, { cwd?: string }>
  }>
  scope(id: string): unknown | undefined
}

interface ConversationServiceLike {
  input: { for(actx: unknown): { setDraft(text: string): void } }
}

interface UiSessionServiceLike {
  adapter?: { current?: ObservableLike<{ key: string | undefined }> }
}

let clientCtx: ClientContext | null = null

interface OpenSessionOutcome {
  ok: boolean
  error?: string
}

/**
 * Opens an already-existing DSH session (e.g. a task's dsh_session_id) without
 * creating a new workspace/session — unlike openWishInDshConversation. Usable
 * only when the host exposes uiWorkspace.openSession; callers must treat the
 * result as "maybe unsupported" and show the reason.
 */
export async function openExistingDshSession(sessionId: string): Promise<OpenSessionOutcome> {
  if (!clientCtx) return { ok: false, error: '当前未连接到 DSH 客户端上下文' }
  const uiWorkspace = clientCtx.get('uiWorkspace') as UiWorkspaceServiceLike | undefined
  if (typeof uiWorkspace?.openSession !== 'function') {
    return { ok: false, error: '当前 DSH 宿主未提供 openSession 服务，无法直接打开已有会话' }
  }
  try {
    uiWorkspace.openSession(sessionId)
    return { ok: true }
  } catch (err) {
    return { ok: false, error: `打开会话失败：${err instanceof Error ? err.message : String(err)}` }
  }
}
const ctxListeners = new Set<() => void>()

export function setClientContext(value: ClientContext | null): void {
  clientCtx = value
  for (const fn of ctxListeners) fn()
}

export function getClientContext(): ClientContext | null {
  return clientCtx
}

export function readDshWorkspaces(): {
  workspaces: DshWorkspaceOption[]
  activeWorkspace?: DshWorkspaceOption
} {
  if (!clientCtx) return { workspaces: [] }
  const wsService = clientCtx.get('workspaces') as WorkspacesServiceLike | undefined
  const sessionsService = clientCtx.get('sessions') as SessionsServiceLike | undefined
  const uiSession = clientCtx.get('uiSession') as UiSessionServiceLike | undefined

  const sessionsSnap = sessionsService?.list?.getSnapshot?.()
  const currentSessionId = sessionsSnap?.current ?? uiSession?.adapter?.current?.getSnapshot?.().key
  const currentCwd = currentSessionId ? sessionsSnap?.byId?.[currentSessionId]?.cwd : undefined

  const snap = wsService?.list?.getSnapshot?.()
  const items = snap?.items ?? []

  let currentId: string | undefined
  if (currentSessionId) {
    currentId = items.find((item) => item.sessionIds?.includes(currentSessionId))?.workspaceId
  }
  if (!currentId && currentCwd) {
    currentId = items.find((item) => item.path === currentCwd)?.workspaceId
  }
  if (!currentId) {
    currentId = snap?.recentWorkspaceId ?? items[0]?.workspaceId
  }

  const workspaces: DshWorkspaceOption[] = items.map((item) => ({
    workspaceId: item.workspaceId,
    title: item.title || item.path,
    path: item.path,
    isCurrent: item.workspaceId === currentId,
  }))
  const activeWorkspace = workspaces.find((ws) => ws.isCurrent) ?? workspaces[0]
  return { workspaces, activeWorkspace }
}

/**
 * Reactively follows the active DSH Workspace when the user switches projects
 * or sessions in the left sidebar.
 */
export function useDshWorkspaceContext(): {
  workspaces: DshWorkspaceOption[]
  activeWorkspace?: DshWorkspaceOption
} {
  const [snapshot, setSnapshot] = useState(() => readDshWorkspaces())

  useEffect(() => {
    const disposers: Array<() => void> = []

    const sync = () => {
      const next = readDshWorkspaces()
      setSnapshot((prev) => {
        if (
          prev.activeWorkspace?.path === next.activeWorkspace?.path &&
          prev.workspaces.length === next.workspaces.length &&
          prev.workspaces.every(
            (w, i) => w.path === next.workspaces[i]?.path && w.isCurrent === next.workspaces[i]?.isCurrent,
          )
        ) {
          return prev
        }
        return next
      })
    }

    const bind = () => {
      while (disposers.length > 0) disposers.pop()?.()
      sync()
      if (!clientCtx) return
      const wsService = clientCtx.get('workspaces') as WorkspacesServiceLike | undefined
      const sessionsService = clientCtx.get('sessions') as SessionsServiceLike | undefined
      const uiSession = clientCtx.get('uiSession') as UiSessionServiceLike | undefined
      if (wsService?.list?.subscribe) disposers.push(wsService.list.subscribe(sync))
      if (sessionsService?.list?.subscribe) disposers.push(sessionsService.list.subscribe(sync))
      if (uiSession?.adapter?.current?.subscribe) disposers.push(uiSession.adapter.current.subscribe(sync))
    }

    bind()
    ctxListeners.add(bind)
    return () => {
      ctxListeners.delete(bind)
      while (disposers.length > 0) disposers.pop()?.()
    }
  }, [])

  return snapshot
}

export function canPickDshDirectory(): boolean {
  const wsService = clientCtx?.get('workspaces') as WorkspacesServiceLike | undefined
  return typeof wsService?.pickDirectory === 'function'
}

export async function pickDshDirectory(): Promise<string | null> {
  const wsService = clientCtx?.get('workspaces') as WorkspacesServiceLike | undefined
  if (typeof wsService?.pickDirectory !== 'function') return null
  return wsService.pickDirectory()
}

export async function openWishInDshConversation(
  workspacePath: string,
  draftText: string,
): Promise<{ ok: true; warning?: string } | { ok: false; error: string }> {
  if (!clientCtx) return { ok: false, error: '当前未连接到 DSH 客户端上下文' }
  const workspaces = clientCtx.get('workspaces') as WorkspacesServiceLike | undefined
  const uiWorkspace = clientCtx.get('uiWorkspace') as UiWorkspaceServiceLike | undefined
  const sessions = clientCtx.get('sessions') as SessionsServiceLike | undefined
  const conversation = clientCtx.get('conversation') as ConversationServiceLike | undefined

  if (!workspaces?.create || !uiWorkspace?.connectWorkspace || !uiWorkspace?.openSession || !sessions?.scope) {
    return { ok: false, error: '当前 DSH 宿主缺少会话桥接服务' }
  }

  let workspaceId: string
  try {
    workspaceId = (await workspaces.create({ path: workspacePath })).workspaceId
  } catch (err) {
    return { ok: false, error: `注册 workspace 失败：${err instanceof Error ? err.message : String(err)}` }
  }

  let sessionId: string
  try {
    sessionId = await uiWorkspace.connectWorkspace(workspaceId)
  } catch (err) {
    return { ok: false, error: `创建对话会话失败：${err instanceof Error ? err.message : String(err)}` }
  }

  try {
    uiWorkspace.openSession(sessionId)
  } catch (err) {
    return { ok: false, error: `切换会话失败：${err instanceof Error ? err.message : String(err)}` }
  }

  try {
    if (!conversation) return { ok: true, warning: '对话已打开，但草稿输入服务未注入' }
    const actx = sessions.scope(sessionId)
    if (!actx) return { ok: true, warning: '对话已打开，但无法预填草稿' }
    conversation.input.for(actx).setDraft(draftText)
    return { ok: true }
  } catch (err) {
    return {
      ok: true,
      warning: `对话已打开，但预填草稿失败：${err instanceof Error ? err.message : String(err)}`,
    }
  }
}
