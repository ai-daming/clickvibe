import { useEffect, useMemo, useSyncExternalStore } from 'react'
import { type ApiFailure, asApiFailure, describeSessionFailure, isRetryable } from '@/lib/api-error'
import type { SSEMessage } from '@/lib/sse'
import { useSessionStore } from '@/session/store'
import { subscribeToEvents } from '@/stream/use-event-stream'
import { fetchRunLogPage, fetchRunPrompt } from './run-log-api'
import {
  appendRunLogWindow,
  emptyRunLogWindow,
  RUN_LOG_PAGE_SIZE,
  type RunLogWindow,
  windowEnd,
} from './run-log-window'

type LoadState<T> = { value?: T; loading: boolean; error?: string }
type Mode = 'opening' | 'history' | 'live'
type Operation = 'initial' | 'older' | 'newer' | 'live' | 'follow'

interface RunLogSnapshot {
  window: RunLogWindow
  mode: Mode
  hasMore: boolean
  behind: boolean
  scanOffset?: number | undefined
  navigation: number
  log: LoadState<never>
  prompt: LoadState<string>
}

const emptySnapshot: RunLogSnapshot = {
  window: emptyRunLogWindow,
  mode: 'opening',
  hasMore: false,
  behind: false,
  navigation: 0,
  log: { loading: false },
  prompt: { loading: false },
}

const getEmptySnapshot = () => emptySnapshot
const subscribeEmpty = () => () => {}

export function matchesRunLogEvent(message: SSEMessage, taskId: string, runId: number): boolean {
  if (message.event !== 'run.progress' && message.event !== 'run.finished') return false
  try {
    const payload: { task_id?: unknown; run_id?: unknown } | null = JSON.parse(message.data)
    return payload?.task_id === taskId && payload.run_id === runId
  } catch {
    return false
  }
}

interface RunLogIdentity {
  sessionId: number
  token: string
  taskId: string
  runId: number
  /** Seed: runs with starting/running status publish their first page live. */
  active: boolean
}

function canRefetch(failure: ApiFailure) {
  return (
    isRetryable(failure) || (failure.kind === 'server' && failure.status === 404 && failure.code === 'log_not_found')
  )
}

export function createRunLogResource({ sessionId, token, taskId, runId, active }: RunLogIdentity) {
  const listeners = new Set<() => void>()
  let snapshot = emptySnapshot
  let logRequest: { operation: Operation; controller: AbortController } | undefined
  let promptRequest: AbortController | undefined
  let logFailure: { operation: Operation; failure: ApiFailure } | undefined
  let highWater = 0
  let queued = false
  let disconnect: (() => void) | undefined

  const isCurrent = () => {
    const session = useSessionStore.getState()
    return session.sessionId === sessionId && session.token === token
  }

  function update(patch: Partial<RunLogSnapshot>) {
    snapshot = { ...snapshot, ...patch }
    for (const listener of listeners) listener()
  }

  function failure(cause: unknown): ApiFailure {
    const diagnostic = asApiFailure(cause, token)
    if (diagnostic.kind === 'unauthorized') useSessionStore.getState().expire(describeSessionFailure(diagnostic))
    return diagnostic
  }

  function cancelLog() {
    const request = logRequest
    logRequest = undefined
    queued = false
    request?.controller.abort()
  }

  function stop() {
    cancelLog()
    promptRequest?.abort()
    promptRequest = undefined
    logFailure = undefined
    highWater = 0
    snapshot = emptySnapshot
    for (const listener of listeners) listener()
  }

  async function load(operation: Operation) {
    if (!isCurrent() || !listeners.size || logRequest) return
    const controller = new AbortController()
    const { signal } = controller
    logRequest = { operation, controller }
    const current = () => !signal.aborted && isCurrent() && logRequest?.controller === controller
    const request = { taskId, runId, token, signal }
    const visible = snapshot.window
    const end = windowEnd(visible)
    const olderEnd = operation === 'older' ? visible.start : undefined
    const scanning = operation === 'live' || operation === 'follow'
    // Default-follow seeds once per identity at open: the bounded initial
    // read still fetches exactly one page, but publishes it as live even with
    // more pages left, so scroll parking works from the first page onward.
    // A matching event that races it schedules the separate follow below
    // instead of upgrading this read into the long scan.
    const followByDefault = operation === 'initial' && active
    let offset = end
    if (operation === 'initial') offset = 0
    if (olderEnd !== undefined) offset = Math.max(0, olderEnd - RUN_LOG_PAGE_SIZE)
    if (operation === 'live') offset = Math.max(end, highWater - RUN_LOG_PAGE_SIZE)
    // Keep the published window fixed while the request builds one bounded
    // replacement. The API owns the separate transient stream/page budget.
    let window = scanning && offset === end ? visible : { ...emptyRunLogWindow, start: offset }
    logFailure = undefined
    update({
      mode: operation === 'older' || operation === 'newer' ? 'history' : snapshot.mode,
      log: { loading: true },
      scanOffset: operation === 'live' ? offset : undefined,
    })
    let succeeded = false
    try {
      let hasMore = false
      do {
        queued = false
        do {
          const limit = olderEnd === undefined ? RUN_LOG_PAGE_SIZE : olderEnd - offset
          const page = await fetchRunLogPage(request, offset, limit)
          if (!current()) return
          if (page.lines.length > 0) window = appendRunLogWindow(window, offset, page.lines)
          offset = page.nextOffset
          highWater = Math.max(highWater, offset)
          hasMore = page.hasMore
          if (operation === 'live') update({ scanOffset: offset })
          if (olderEnd !== undefined && !hasMore && offset < olderEnd) {
            throw { kind: 'malformed', status: 200, message: 'The run log ended before the requested history window.' }
          }
        } while ((scanning && hasMore) || (olderEnd !== undefined && offset < olderEnd))
      } while (!followByDefault && (scanning || (operation === 'initial' && !hasMore)) && queued)
      const mode = scanning || followByDefault || (operation === 'initial' && !hasMore) ? 'live' : 'history'
      update({
        // A read at a history window's end can return no new entries.
        window: window.lines.length > 0 || operation === 'initial' ? window : visible,
        mode,
        hasMore,
        behind: mode === 'history' && (snapshot.behind || queued),
        navigation: snapshot.navigation + (operation === 'follow' ? 0 : 1),
        log: { loading: false },
        scanOffset: undefined,
      })
      succeeded = true
    } catch (cause) {
      if (!current()) return
      const diagnostic = failure(cause)
      if (current()) {
        logFailure = { operation, failure: diagnostic }
        update({ log: { loading: false, error: describeSessionFailure(diagnostic) }, scanOffset: undefined })
      }
    } finally {
      if (logRequest?.controller === controller) {
        logRequest = undefined
        // A matching event raced the bounded initial read: schedule the
        // existing follow from the published window end and fresh queued
        // state, now that the request slot is free. Events arriving after the
        // publish trigger their own follow directly.
        const scheduleFollow = succeeded && followByDefault && queued
        queued = false
        if (scheduleFollow) void load('follow')
      }
    }
  }

  function onStream() {
    if (!isCurrent()) return
    if (logRequest?.operation === 'live' || snapshot.mode !== 'history') {
      if (logRequest) queued = true
      else if (!logFailure || canRefetch(logFailure.failure)) {
        void load(snapshot.mode === 'opening' ? 'initial' : 'follow')
      }
    } else if (!snapshot.behind) {
      update({ behind: true })
    }
  }

  async function loadPrompt(manual = false) {
    if (
      !isCurrent() ||
      !listeners.size ||
      promptRequest ||
      snapshot.prompt.value !== undefined ||
      (snapshot.prompt.error && !manual)
    )
      return
    const controller = new AbortController()
    const { signal } = controller
    promptRequest = controller
    update({ prompt: { loading: true } })
    try {
      const value = await fetchRunPrompt({ token, taskId, runId, signal })
      if (!signal.aborted && isCurrent()) update({ prompt: { value, loading: false } })
    } catch (cause) {
      if (signal.aborted || !isCurrent()) return
      const diagnostic = failure(cause)
      if (isCurrent()) update({ prompt: { loading: false, error: describeSessionFailure(diagnostic) } })
    } finally {
      if (promptRequest === controller) promptRequest = undefined
    }
  }

  return {
    getSnapshot: () => snapshot,
    subscribe(listener: () => void) {
      listeners.add(listener)
      if (!disconnect) {
        const unsubscribeEvents = subscribeToEvents((message) => {
          if (matchesRunLogEvent(message, taskId, runId)) onStream()
        }, onStream)
        const unsubscribeSession = useSessionStore.subscribe(() => {
          if (!isCurrent()) stop()
        })
        disconnect = () => {
          unsubscribeEvents()
          unsubscribeSession()
        }
        void load('initial')
      }
      return () => {
        listeners.delete(listener)
        if (listeners.size === 0) {
          disconnect?.()
          disconnect = undefined
          stop()
        }
      }
    },
    older() {
      if (snapshot.window.start > 0) return load('older')
    },
    newer() {
      if (snapshot.hasMore) return load('newer')
    },
    live() {
      return load('live')
    },
    park() {
      if (snapshot.mode !== 'live' || logRequest?.operation === 'live') return
      if (logRequest?.operation === 'follow') {
        cancelLog()
        update({ mode: 'history', behind: true, log: { loading: false } })
      } else {
        update({ mode: 'history' })
      }
    },
    cancel() {
      if (logRequest?.operation !== 'live') return
      cancelLog()
      update({ log: { loading: false }, scanOffset: undefined })
    },
    retry() {
      if (!logFailure) return
      // A parked reader retrying a failed follow replays the same cursor as a
      // history page instead of returning to live.
      if (snapshot.mode === 'history' && logFailure.operation === 'follow') return load('newer')
      return load(logFailure.operation)
    },
    loadPrompt,
  }
}

export function useRunLog(taskId: string, runId: number, showPrompt: boolean, active: boolean) {
  const sessionId = useSessionStore((state) => state.sessionId)
  const token = useSessionStore((state) => state.token)
  const resource = useMemo(
    () =>
      token && Number.isSafeInteger(runId) && runId > 0
        ? createRunLogResource({ sessionId, token, runId, taskId, active })
        : undefined,
    // Default-follow is seeded once per identity (session/task/run): a
    // status-only prop change must retain the resource, window and intent.
    [sessionId, token, runId, taskId],
  )
  const snapshot = useSyncExternalStore(
    resource?.subscribe ?? subscribeEmpty,
    resource?.getSnapshot ?? getEmptySnapshot,
    getEmptySnapshot,
  )
  useEffect(() => {
    if (showPrompt) void resource?.loadPrompt()
  }, [resource, showPrompt])
  return { ...snapshot, resource }
}
