import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { apiGet } from '../../api/client'
import type { ConvView, Item, ItemsResponse } from '../../api/types'
import { normalizeConvView } from '../../lib/derive'
import { normalizeStatus, type RuntimeStatus } from '../ops/runtimeModel'

// Issue #1084: the workbench home's own data. Every fetch family carries a
// generation ticket, and a failed refresh keeps the family's last valid
// snapshot behind a bounded error with retry — the failure contract the
// workbench shares with the rest of the console: a poll failure never
// flashes the view back to zero and never wipes user-visible state.
// Items are read per project (the list endpoint is project-scoped), so the
// last-good projection is kept per project and a failed project keeps its
// previous rows while the error names exactly which reads failed.

const POLL_MS = 30_000

export interface WorkbenchData {
  items: Item[]
  /** A previous successful read exists for the failed scope's projects. */
  itemsStale: boolean
  itemsError: string | null
  itemsLoading: boolean
  refreshItems: () => void
  convs: ConvView[]
  convsStale: boolean
  convsError: string | null
  /** A conversations read completed successfully at least once. */
  convsLoaded: boolean
  refreshConvs: () => void
  status: RuntimeStatus | null
  statusStale: boolean
  statusError: string | null
  refreshStatus: () => void
}

export function useWorkbenchData(args: { projects: string[]; scope: string; active: boolean }): WorkbenchData {
  const { scope, active } = args
  const projectsKey = args.projects.join('\u0000')
  // The fetch targets follow the scope: '' aggregates every project, a
  // named scope reads exactly that project. The key (not the array
  // identity) decides refetches, so an unrelated rerender never restarts
  // the polling chain.
  const targets = useMemo(
    () => (scope ? [scope] : projectsKey ? projectsKey.split('\u0000') : []),
    [scope, projectsKey],
  )
  const targetsRef = useRef(targets)
  targetsRef.current = targets

  const [itemsByProject, setItemsByProject] = useState<Record<string, Item[]>>({})
  const itemsByProjectRef = useRef(itemsByProject)
  itemsByProjectRef.current = itemsByProject
  const [itemsError, setItemsError] = useState<string | null>(null)
  const [itemsHadResult, setItemsHadResult] = useState(false)
  const [itemsLoading, setItemsLoading] = useState(true)
  const itemsGen = useRef(0)

  const refreshItems = useCallback(async () => {
    const mine = ++itemsGen.current
    setItemsLoading(true)
    const results = await Promise.allSettled(
      targetsRef.current.map((p) => apiGet<ItemsResponse>(`/api/items?project=${encodeURIComponent(p)}&runtime=omit`)),
    )
    if (mine !== itemsGen.current) return
    const next = { ...itemsByProjectRef.current }
    const failed: string[] = []
    let firstError = '响应缺少有效的 items 数组'
    targetsRef.current.forEach((p, i) => {
      const r = results[i]
      if (r.status === 'fulfilled' && Array.isArray(r.value.items)) {
        next[p] = r.value.items.filter((it) => it && it.project === p)
      } else {
        failed.push(p)
        if (r.status === 'rejected' && r.reason instanceof Error && r.reason.message) firstError = r.reason.message
      }
    })
    const hadPrevious = failed.some((p) => (itemsByProjectRef.current[p] ?? []).length > 0)
    setItemsByProject(next)
    setItemsError(failed.length ? `读取工单失败（${failed.join('、')}）：${firstError}` : null)
    setItemsHadResult((had) => had || failed.length === 0 || hadPrevious)
    setItemsLoading(false)
  }, [])

  const [convs, setConvs] = useState<ConvView[]>([])
  const [convsError, setConvsError] = useState<string | null>(null)
  const [convsHadResult, setConvsHadResult] = useState(false)
  const convsGen = useRef(0)

  const refreshConvs = useCallback(async () => {
    const mine = ++convsGen.current
    try {
      const d = await apiGet<{ conversations?: ConvView[] }>('/api/conversations')
      if (mine !== convsGen.current) return
      if (!Array.isArray(d.conversations)) {
        setConvsError('会话列表响应缺少有效的 conversations 数组')
        return
      }
      setConvs(d.conversations.map(normalizeConvView))
      setConvsError(null)
      setConvsHadResult(true)
    } catch (err) {
      if (mine !== convsGen.current) return
      setConvsError(err instanceof Error ? err.message : '读取会话列表失败')
    }
  }, [])

  const [status, setStatus] = useState<RuntimeStatus | null>(null)
  const [statusError, setStatusError] = useState<string | null>(null)
  const statusGen = useRef(0)

  const refreshStatus = useCallback(async () => {
    const mine = ++statusGen.current
    try {
      const raw = await apiGet<unknown>('/api/status?project_tasks=1')
      if (mine !== statusGen.current) return
      const next = normalizeStatus(raw)
      // An invalid payload proves nothing about the live state: the last
      // valid snapshot stays on screen behind the error, like a failed read.
      if (!next) {
        setStatusError('运行态数据格式异常，保留上次快照')
        return
      }
      setStatus(next)
      setStatusError(null)
    } catch (err) {
      if (mine !== statusGen.current) return
      setStatusError(err instanceof Error ? `读取运行态失败：${err.message}` : '读取运行态失败')
    }
  }, [])

  const targetsKey = targets.join('\u0000')
  useEffect(() => {
    if (!active) return
    const refresh = () => {
      void refreshItems()
      void refreshConvs()
      void refreshStatus()
    }
    refresh()
    const timer = setInterval(() => {
      if (!document.hidden) refresh()
    }, POLL_MS)
    return () => clearInterval(timer)
  }, [active, targetsKey, refreshItems, refreshConvs, refreshStatus])

  const items = useMemo(
    () => targets.flatMap((p) => itemsByProject[p] ?? []),
    [targets, itemsByProject],
  )

  return {
    items,
    itemsStale: itemsHadResult && !!itemsError,
    itemsError,
    itemsLoading,
    refreshItems: () => void refreshItems(),
    convs,
    convsStale: convsHadResult && !!convsError,
    convsError,
    convsLoaded: convsHadResult,
    refreshConvs: () => void refreshConvs(),
    status,
    statusStale: status !== null && !!statusError,
    statusError,
    refreshStatus: () => void refreshStatus(),
  }
}
