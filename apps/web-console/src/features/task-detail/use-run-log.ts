import { useEffect, useState } from 'react'
import { type ApiFailure, asApiFailure, describeSessionFailure } from '@/lib/api-error'
import type { SSEMessage } from '@/lib/sse'
import { useSessionStore } from '@/session/store'
import { subscribeToEvents } from '@/stream/use-event-stream'
import { fetchRunLogPage, fetchRunPrompt } from './run-log-api'

interface LogPage {
  offset: number
  lines: string[]
}

type LoadState<T> = { value?: T; loading: boolean; error?: string }

interface RunLogSnapshot {
  pages: readonly LogPage[]
  count: number
  log: LoadState<never>
  prompt: LoadState<string>
}

const emptySnapshot: RunLogSnapshot = {
  pages: [],
  count: 0,
  log: { loading: false },
  prompt: { loading: false },
}

export function rawRunLogLine(pages: readonly LogPage[], index: number): string {
  let low = 0
  let high = pages.length
  while (low < high) {
    const middle = Math.floor((low + high) / 2)
    const page = pages[middle]!
    if (index < page.offset) high = middle
    else if (index >= page.offset + page.lines.length) low = middle + 1
    else return page.lines[index - page.offset]!
  }
  return ''
}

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
}

type Listener = (snapshot: RunLogSnapshot) => void
type Load = 'log' | 'prompt'

export function createRunLogResource({ sessionId, token, taskId, runId }: RunLogIdentity) {
  const listeners = new Set<Listener>()
  let snapshot = emptySnapshot
  let logRequest: AbortController | undefined
  let promptRequest: AbortController | undefined
  let catchUp = false

  const isCurrent = () => {
    const session = useSessionStore.getState()
    return session.sessionId === sessionId && session.token === token
  }

  function update(patch: Partial<RunLogSnapshot>) {
    snapshot = { ...snapshot, ...patch }
    for (const listener of listeners) listener(snapshot)
  }

  function failure(cause: unknown): ApiFailure {
    const diagnostic = asApiFailure(cause, token)
    if (diagnostic.kind === 'unauthorized') useSessionStore.getState().expire(describeSessionFailure(diagnostic))
    return diagnostic
  }

  function stop() {
    logRequest?.abort()
    promptRequest?.abort()
    logRequest = undefined
    promptRequest = undefined
    catchUp = false
    update({
      log: { ...snapshot.log, loading: false },
      prompt: { ...snapshot.prompt, loading: false },
    })
  }

  async function refresh(manual = false) {
    if (!isCurrent() || listeners.size === 0 || (snapshot.log.error && !manual)) return
    if (logRequest) {
      catchUp = true
      return
    }
    const controller = new AbortController()
    const { signal } = controller
    logRequest = controller
    update({ log: { loading: true } })
    try {
      do {
        catchUp = false
        let hasMore: boolean
        do {
          const offset = snapshot.count
          const page = await fetchRunLogPage({ token, taskId, runId, signal }, offset)
          if (signal.aborted || !isCurrent()) return
          if (page.lines.length) {
            update({
              pages: [...snapshot.pages, { offset, lines: page.lines }],
              count: page.nextOffset,
            })
          }
          hasMore = page.hasMore
        } while (hasMore)
      } while (catchUp)
      update({ log: { loading: false } })
    } catch (cause) {
      if (signal.aborted || !isCurrent()) return
      const diagnostic = failure(cause)
      if (isCurrent()) update({ log: { loading: false, error: describeSessionFailure(diagnostic) } })
    } finally {
      if (logRequest === controller) {
        logRequest = undefined
        catchUp = false
      }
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

  let disconnect: (() => void) | undefined
  return {
    get active() {
      return listeners.size > 0
    },
    subscribe(listener: Listener) {
      listeners.add(listener)
      listener(snapshot)
      if (!disconnect) {
        const unsubscribeEvents = subscribeToEvents(
          (message) => {
            if (matchesRunLogEvent(message, taskId, runId)) void refresh()
          },
          () => void refresh(),
        )
        const unsubscribeSession = useSessionStore.subscribe(() => {
          if (!isCurrent()) stop()
        })
        disconnect = () => {
          unsubscribeEvents()
          unsubscribeSession()
        }
        void refresh()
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
    refresh,
    loadPrompt,
  }
}

type RunLogResource = ReturnType<typeof createRunLogResource>

const cache = new Map<string, RunLogResource>()
const MAX_INACTIVE_RUNS = 4

useSessionStore.subscribe((current, previous) => {
  if (current.sessionId !== previous.sessionId || current.token !== previous.token) cache.clear()
})

function trimCache() {
  const inactive = [...cache].filter(([, resource]) => !resource.active)
  for (const [key] of inactive.slice(0, Math.max(0, inactive.length - MAX_INACTIVE_RUNS))) cache.delete(key)
}

export function useRunLog(taskId: string, runId: number, showPrompt: boolean) {
  const sessionId = useSessionStore((state) => state.sessionId)
  const token = useSessionStore((state) => state.token)
  const key = JSON.stringify([sessionId, taskId, runId])
  const [current, setCurrent] = useState<{ key: string; resource: RunLogResource; snapshot: RunLogSnapshot }>()

  useEffect(() => {
    if (token === null || !Number.isSafeInteger(runId) || runId <= 0) return
    const resource = cache.get(key) ?? createRunLogResource({ sessionId, token, taskId, runId })
    cache.delete(key)
    cache.set(key, resource)
    const unsubscribe = resource.subscribe((snapshot) => setCurrent({ key, resource, snapshot }))
    return () => {
      unsubscribe()
      trimCache()
    }
  }, [key, runId, sessionId, taskId, token])

  const active = token !== null && current?.key === key ? current : undefined
  const resource = active?.resource
  useEffect(() => {
    if (showPrompt) void resource?.loadPrompt()
  }, [resource, showPrompt])

  return {
    ...(active?.snapshot ?? emptySnapshot),
    retry(mode: Load) {
      if (mode === 'log') void resource?.refresh(true)
      else void resource?.loadPrompt(true)
    },
  }
}
