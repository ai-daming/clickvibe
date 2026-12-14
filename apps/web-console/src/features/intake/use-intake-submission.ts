import { useEffect, useRef, useState } from 'react'
import { asApiFailure, redactSecrets, toSingleLine } from '@/lib/api-error'
import { useSessionStore } from '@/session/store'
import { getIntake, getIntakes, type Input, postInput, postIntake, type Session } from './intake-api'
import { clearDraft, defaultDraftStorage, draftStorageKey, loadDraft } from './intake-draft-store'
import { composerBlocked } from './intake-inputs'

export type IntakeSend = { input: Input; repo: string; idempotencyKey?: string } | { input: Input; sessionId: string }

export type PendingCheck =
  | { kind: 'ok' }
  | { kind: 'accepted'; session: Session }
  | { kind: 'blocked'; reason: string }
  | { kind: 'unreadable'; reason: string }

const UNREADABLE_REASON = '核对发送结果失败，暂不能重发；请稍后再次核对，不要重复提交'

function acceptedById(session: Session, input: Input): boolean {
  return (session.messages ?? []).some((message) => message.id === input.id)
}

export async function verifyPending(send: IntakeSend): Promise<PendingCheck> {
  if ('sessionId' in send) {
    let server: Session
    try {
      server = await getIntake(send.sessionId)
    } catch {
      return { kind: 'unreadable', reason: UNREADABLE_REASON }
    }
    if (acceptedById(server, send.input)) return { kind: 'accepted', session: server }
    if (composerBlocked(server.status, false)) {
      return { kind: 'blocked', reason: '会话已结束或状态待核对，该提交不再适用，请按最新状态操作' }
    }
    if (typeof send.input.revision === 'number' && server.revision !== send.input.revision) {
      return { kind: 'blocked', reason: '会话已被其他操作更新，请基于最新状态重试' }
    }
    if (send.input.kind !== 'message' && !(server.actions ?? []).includes(send.input.kind)) {
      return { kind: 'blocked', reason: '该操作已不在当前会话中可用，请刷新页面后按最新状态操作' }
    }
    return { kind: 'ok' }
  }
  let sessions: Session[]
  try {
    sessions = await getIntakes()
  } catch {
    return { kind: 'unreadable', reason: UNREADABLE_REASON }
  }
  const existing = sessions.find((session) => session.repo === send.repo && acceptedById(session, send.input))
  if (existing) return { kind: 'accepted', session: existing }
  return { kind: 'ok' }
}

export interface IntakeSubmissionHooks {
  onSaved: (session: Session, input: Input) => void
  onConflict: () => void
  clearSentDraft: (send: IntakeSend) => void
  setBusy: (busy: boolean) => void
  setPending: (pending: boolean) => void
  setError: (error: string | null) => void
  isActive?: () => boolean
}

export function createIntakeSubmission(hooks: IntakeSubmissionHooks) {
  let busy = false
  let pendingSend: IntakeSend | null = null

  const clearPending = () => {
    pendingSend = null
    hooks.setPending(false)
  }

  const failMessage = (stage: string, detail: string): string =>
    `intake ${stage} failed: ${toSingleLine(redactSecrets(detail))}`.slice(0, 300)

  const run = async (send: IntakeSend, replay: boolean): Promise<boolean> => {
    if (busy) return false
    if (!replay && pendingSend) {
      hooks.setError('An intake submission is already pending. Retry or resolve it first.')
      return false
    }
    busy = true
    hooks.setBusy(true)
    hooks.setError(null)
    if (!replay) {
      pendingSend = send
      hooks.setPending(true)
    }
    try {
      const target = replay ? pendingSend : send
      if (replay && target) {
        const check = await verifyPending(target)
        if (hooks.isActive && !hooks.isActive()) return false
        if (check.kind === 'unreadable') {
          hooks.setError(check.reason)
          return false
        }
        if (check.kind === 'blocked') {
          clearPending()
          hooks.setError(check.reason)
          hooks.onConflict()
          return false
        }
        if (check.kind === 'accepted') {
          clearPending()
          hooks.onSaved(check.session, target.input)
          if (target.input.kind === 'message') hooks.clearSentDraft(target)
          return true
        }
      }
      if (!target) return false
      const wrapper =
        'repo' in target
          ? await postIntake(target.repo, target.input, target.idempotencyKey)
          : await postInput(target.sessionId, target.input)
      const session = wrapper.data
      if (!session || typeof session.id !== 'string') {
        hooks.setError(failMessage(replay ? 'retry' : 'send', 'malformed success payload'))
        return false
      }
      clearPending()
      hooks.onSaved(session, target.input)
      if (target.input.kind === 'message') hooks.clearSentDraft(target)
      return true
    } catch (err) {
      const failure = asApiFailure(err)
      const isRetriable =
        failure.kind === 'network' ||
        (failure.kind === 'server' && (failure.status >= 500 || failure.code === 'idempotency_pending')) ||
        (failure.kind === 'malformed' && failure.status >= 200 && failure.status < 600)
      const isConflict =
        failure.kind === 'server' && (failure.status === 409 || failure.code === 'conflict' || failure.code === 'stale')
      if (!isRetriable) {
        clearPending()
        if (isConflict) hooks.onConflict()
      }
      const detail = toSingleLine(
        redactSecrets(failure.kind === 'network' ? failure.cause : failure.message || `HTTP ${failure.status ?? 401}`),
      )
      if (isConflict) {
        hooks.setError(`会话已被其他操作更新，请刷新页面后按最新状态重试：${detail}`.slice(0, 300))
      } else {
        hooks.setError(failMessage(replay ? 'retry' : 'send', detail))
      }
      return false
    } finally {
      busy = false
      hooks.setBusy(false)
    }
  }

  return {
    send: (payload: IntakeSend) => run(payload, false),
    retry: () => {
      if (!pendingSend) {
        hooks.setError('Nothing to retry.')
        return Promise.resolve(false)
      }
      return run(pendingSend, true)
    },
    get busy() {
      return busy
    },
    get pending() {
      return pendingSend !== null
    },
  }
}

export interface IntakeSubmissionBridgeOptions {
  setBusy: (busy: boolean) => void
  setPending: (pending: boolean) => void
  setError: (error: string | null) => void
  clearSentDraft: (send: IntakeSend) => void
  currentUserId: () => string | null
  isMounted: () => boolean
}

export interface IntakeSubmissionBridge {
  controller: ReturnType<typeof createIntakeSubmission>
  sync: (onSaved: (session: Session, input: Input) => void, onConflict: () => void) => void
}

export function createIntakeSubmissionBridge(options: IntakeSubmissionBridgeOptions): IntakeSubmissionBridge {
  const mountUserId = options.currentUserId()
  const callbacks: {
    onSaved: (session: Session, input: Input) => void
    onConflict: () => void
  } = {
    onSaved: () => {},
    onConflict: () => {},
  }
  const controller = createIntakeSubmission({
    onSaved: (session, input) => {
      if (options.isMounted()) callbacks.onSaved(session, input)
    },
    onConflict: () => {
      if (options.isMounted()) callbacks.onConflict()
    },
    clearSentDraft: options.clearSentDraft,
    isActive: () => options.isMounted() && options.currentUserId() === mountUserId,
    setBusy: options.setBusy,
    setPending: options.setPending,
    setError: options.setError,
  })
  return {
    controller,
    sync: (onSaved, onConflict) => {
      callbacks.onSaved = onSaved
      callbacks.onConflict = onConflict
    },
  }
}

export function useIntakeSubmission(
  onSaved: (session: Session, input: Input) => void,
  onConflict: () => void,
): {
  send: (payload: IntakeSend) => Promise<boolean>
  retry: () => Promise<boolean>
  busy: boolean
  pending: boolean
  error: string | null
} {
  const [busy, setBusy] = useState(false)
  const [pending, setPending] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const mountedRef = useRef(true)
  const user = useSessionStore((state) => state.user)
  const storage = defaultDraftStorage()
  const userRef = useRef(user)

  const [bridge] = useState(() =>
    createIntakeSubmissionBridge({
      setBusy: (value) => {
        if (mountedRef.current) setBusy(value)
      },
      setPending: (value) => {
        if (mountedRef.current) setPending(value)
      },
      setError: (value) => {
        if (mountedRef.current) setError(value)
      },
      clearSentDraft: (send: IntakeSend) => {
        const scope = 'repo' in send ? (`repo:${send.repo}` as const) : (`session:${send.sessionId}` as const)
        const current = userRef.current
        const key = current ? draftStorageKey(String(current.id), scope) : ''
        if (key === '') return
        const draft = loadDraft(storage, key)
        if (draft && draft.createKey === send.input.id) clearDraft(storage, key)
      },
      currentUserId: () => (userRef.current ? String(userRef.current.id) : null),
      isMounted: () => mountedRef.current,
    }),
  )

  useEffect(() => {
    mountedRef.current = true
    userRef.current = user
    bridge.sync(onSaved, onConflict)
    return () => {
      mountedRef.current = false
    }
  })

  return { send: bridge.controller.send, retry: bridge.controller.retry, busy, pending, error }
}
