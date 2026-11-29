import { useCallback, useEffect, useRef, useState } from 'react'
import { setPendingDecisionCount } from './panel-state.ts'
import type {
  ConfigPayload,
  DriverModelCatalog,
  GitHubIssueDetailPayload,
  LiveLogEntry,
  RoleBinding,
  RoleName,
  WishDetailData,
  WishItem,
  WorkspacePayload,
} from './types.ts'

const API = '/clickvibe/api'

interface SseNotice {
  wishId: string
  runId?: string
  event?: {
    seq?: number
    type?: string
    text?: string
    name?: string
    status?: string
    message?: string
  }
}

async function requestJson<T>(path: string, init?: RequestInit): Promise<T> {
  const res = await fetch(`${API}${path}`, init)
  const data = (await res.json().catch(() => ({}))) as T & { ok?: boolean; error?: string }
  if (!res.ok || data.ok === false) {
    throw new Error(data.error || `请求失败 (${res.status})`)
  }
  return data
}

export async function apiListWishes(): Promise<WishItem[]> {
  const data = await requestJson<{ wishes: WishItem[] }>('/wishes')
  return data.wishes ?? []
}

export async function apiGetWishDetail(wishId: string): Promise<WishDetailData> {
  const data = await requestJson<WishDetailData>(`/wishes/${encodeURIComponent(wishId)}`)
  return { wish: data.wish, events: data.events ?? [], runs: data.runs ?? [] }
}

export async function apiGetConfig(refresh = false): Promise<ConfigPayload> {
  return requestJson<ConfigPayload>(refresh ? '/config?refresh=1' : '/config')
}

export async function apiGetDriverModels(driverId: string, refresh = false): Promise<DriverModelCatalog> {
  const qs = `driver=${encodeURIComponent(driverId)}${refresh ? '&refresh=1' : ''}`
  const data = await requestJson<{ catalog: DriverModelCatalog }>(`/models?${qs}`)
  return data.catalog
}

export async function apiGetWorkspace(workspacePath: string, refresh = false): Promise<WorkspacePayload> {
  const qs = `path=${encodeURIComponent(workspacePath)}${refresh ? '&refresh=1' : ''}`
  return requestJson<WorkspacePayload>(`/workspace?${qs}`)
}

export async function apiGetGitHubIssue(repoKey: string, issueNumber: number): Promise<GitHubIssueDetailPayload> {
  const qs = `repo=${encodeURIComponent(repoKey)}&number=${issueNumber}`
  return requestJson<GitHubIssueDetailPayload>(`/github/issue?${qs}`)
}

export async function apiStartGitHubIssue(input: {
  workspace: string
  repoKey: string
  issueNumber: number
  autoGrill?: boolean
}): Promise<WishItem> {
  const data = await requestJson<{ wish: WishItem }>('/github/issue/start', {
    method: 'POST',
    headers: { 'content-type': 'application/json' },
    body: JSON.stringify(input),
  })
  return data.wish
}

export async function apiCreateGitHubIssue(input: {
  workspace: string
  title: string
  body: string
  autoGrill?: boolean
}): Promise<{ issue: { number: number; url: string }; repoKey: string; wish?: WishItem }> {
  return requestJson('/github/issues', {
    method: 'POST',
    headers: { 'content-type': 'application/json' },
    body: JSON.stringify(input),
  })
}

export async function apiPublishToGitHub(wishId: string, comment?: string): Promise<{ url: string }> {
  return requestJson<{ url: string }>(`/wishes/${encodeURIComponent(wishId)}/publish-github`, {
    method: 'POST',
    headers: { 'content-type': 'application/json' },
    body: JSON.stringify({ comment }),
  })
}

export async function apiCreateWish(input: {
  title?: string
  prompt: string
  workspace: string
  packId: string
  autoGrill: boolean
}): Promise<WishItem> {
  const data = await requestJson<{ wish: WishItem }>('/wishes', {
    method: 'POST',
    headers: { 'content-type': 'application/json' },
    body: JSON.stringify(input),
  })
  return data.wish
}

export async function apiSubmitDecisions(wishId: string, answers: Record<string, string>): Promise<void> {
  await requestJson(`/wishes/${encodeURIComponent(wishId)}/decide`, {
    method: 'POST',
    headers: { 'content-type': 'application/json' },
    body: JSON.stringify({ answers }),
  })
}

export async function apiStartExecute(wishId: string): Promise<void> {
  await requestJson(`/wishes/${encodeURIComponent(wishId)}/execute`, { method: 'POST' })
}

export async function apiTriggerGrill(wishId: string): Promise<void> {
  await requestJson(`/wishes/${encodeURIComponent(wishId)}/grill`, { method: 'POST' })
}

export async function apiCancelWish(wishId: string): Promise<void> {
  await requestJson(`/wishes/${encodeURIComponent(wishId)}/cancel`, { method: 'POST' })
}

export async function apiRetryWish(wishId: string): Promise<void> {
  await requestJson(`/wishes/${encodeURIComponent(wishId)}/retry`, { method: 'POST' })
}

export async function apiDeleteWish(wishId: string): Promise<void> {
  await requestJson(`/wishes/${encodeURIComponent(wishId)}`, { method: 'DELETE' })
}

export async function apiUpdateConfig(
  patch: Partial<{
    presetId: string
    roles: Partial<Record<RoleName, RoleBinding>>
    maxReviewRounds: number
    defaultPack: string
  }>,
): Promise<void> {
  await requestJson('/config', {
    method: 'POST',
    headers: { 'content-type': 'application/json' },
    body: JSON.stringify(patch),
  })
}

const MAX_LOG_ENTRIES = 120

export function useClickVibeData(selectedWishId: string | null) {
  const [wishes, setWishes] = useState<WishItem[]>([])
  const [detail, setDetail] = useState<WishDetailData | null>(null)
  const [config, setConfig] = useState<ConfigPayload | null>(null)
  const [loading, setLoading] = useState(true)
  const [liveLogs, setLiveLogs] = useState<Record<string, LiveLogEntry[]>>({})
  const selectedIdRef = useRef<string | null>(selectedWishId)
  const refreshTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null)
  const logSeqRef = useRef(1)

  selectedIdRef.current = selectedWishId

  const refreshWishes = useCallback(async () => {
    const list = await apiListWishes()
    setWishes(list)
    setPendingDecisionCount(list.filter((w) => w.status === 'awaiting_decision').length)
    const activeId = selectedIdRef.current
    if (activeId) {
      try {
        const nextDetail = await apiGetWishDetail(activeId)
        setDetail(nextDetail)
      } catch {
        setDetail(null)
      }
    }
  }, [])

  const refreshConfig = useCallback(async (forceProbe = false) => {
    const nextCfg = await apiGetConfig(forceProbe)
    setConfig(nextCfg)
  }, [])

  const scheduleWishRefresh = useCallback(() => {
    if (refreshTimerRef.current !== null) return
    refreshTimerRef.current = setTimeout(() => {
      refreshTimerRef.current = null
      void refreshWishes().catch(() => {})
    }, 180)
  }, [refreshWishes])

  useEffect(() => {
    let active = true
    void Promise.all([refreshWishes(), refreshConfig()])
      .catch(() => {})
      .finally(() => {
        if (active) setLoading(false)
      })
    return () => {
      active = false
    }
  }, [refreshWishes, refreshConfig])

  useEffect(() => {
    if (!selectedWishId) {
      setDetail(null)
      return
    }
    let cancelled = false
    void apiGetWishDetail(selectedWishId)
      .then((next) => {
        if (!cancelled) setDetail(next)
      })
      .catch(() => {
        if (!cancelled) setDetail(null)
      })
    return () => {
      cancelled = true
    }
  }, [selectedWishId])

  useEffect(() => {
    const es = new EventSource(`${API}/stream`)
    const onNotice = (ev: MessageEvent) => {
      let notice: SseNotice
      try {
        notice = JSON.parse(String(ev.data)) as SseNotice
      } catch {
        return
      }
      const event = notice.event
      if (!event?.type) return

      // Domain events carry numeric `seq` from WishStore (or wish.deleted).
      if (typeof event.seq === 'number') {
        if (event.type === 'run.started') {
          setLiveLogs((prev) => ({ ...prev, [notice.wishId]: [] }))
        }
        scheduleWishRefresh()
        return
      }

      // Streaming driver events update in-memory live log buffer with zero HTTP overhead.
      const appendStream = (kind: LiveLogEntry['kind'], text: string, coalesce: boolean) => {
        if (!text) return
        setLiveLogs((prev) => {
          const existing = prev[notice.wishId] ?? []
          const last = existing[existing.length - 1]
          if (coalesce && last && last.kind === kind) {
            const next = [...existing]
            next[next.length - 1] = { ...last, text: `${last.text}${text}`.slice(-4000), ts: Date.now() }
            return { ...prev, [notice.wishId]: next }
          }
          const entry: LiveLogEntry = { id: logSeqRef.current++, kind, text, ts: Date.now() }
          const next = [...existing, entry].slice(-MAX_LOG_ENTRIES)
          return { ...prev, [notice.wishId]: next }
        })
      }

      if (event.type === 'status' && event.message) {
        appendStream('status', event.message, false)
      } else if (event.type === 'tool_call' && event.name) {
        appendStream('tool', `${event.name}${event.status ? ` (${event.status})` : ''}`, false)
      } else if (event.type === 'thought_delta' && event.text) {
        appendStream('thought', event.text, true)
      } else if (event.type === 'text_delta' && event.text) {
        appendStream('text', event.text, true)
      }
    }

    es.addEventListener('notice', onNotice)
    return () => {
      es.removeEventListener('notice', onNotice)
      es.close()
      if (refreshTimerRef.current !== null) {
        clearTimeout(refreshTimerRef.current)
        refreshTimerRef.current = null
      }
    }
  }, [scheduleWishRefresh])

  return {
    wishes,
    detail,
    config,
    loading,
    liveLogs,
    refreshWishes,
    refreshConfig,
  }
}
