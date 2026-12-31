import { useCallback, useEffect, useRef, useState } from 'react'
import { apiGet } from '../../api/client'
import type { ConvView, Item, ItemsResponse } from '../../api/types'
import { normalizeConvView } from '../../lib/derive'
import { normalizeStatus, type RuntimeStatus } from '../ops/runtimeModel'

// Issue #1084 / #1136: the workbench home's own data, scoped to the
// sidebar's currently selected project. Every fetch family carries a
// generation ticket, and a failed refresh keeps the family's last valid
// snapshot behind a bounded error with retry — the failure contract the
// workbench shares with the rest of the console: a poll failure never
// flashes the view back to zero and never wipes user-visible state.
// Items are read from the project-scoped list endpoint for the selected
// project only; switching projects resets the families so no previous
// project's rows, success state or error state can leak into the new one.

const POLL_MS = 30_000

export interface WorkbenchData {
  items: Item[]
  /** A previous successful read exists for the current project. */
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

export function useWorkbenchData(args: { project: string; active: boolean }): WorkbenchData {
  const { project, active } = args

  const [items, setItems] = useState<Item[]>([])
  const [itemsError, setItemsError] = useState<string | null>(null)
  const [itemsHadResult, setItemsHadResult] = useState(false)
  const [itemsLoading, setItemsLoading] = useState(true)
  const itemsGen = useRef(0)

  const refreshItems = useCallback(async () => {
    const mine = ++itemsGen.current
    setItemsLoading(true)
    try {
      const d = await apiGet<ItemsResponse>(`/api/items?project=${encodeURIComponent(project)}&runtime=omit`)
      if (mine !== itemsGen.current) return
      if (!Array.isArray(d.items)) {
        setItemsError('响应缺少有效的 items 数组')
        return
      }
      setItems(d.items.filter((it) => it && it.project === project))
      setItemsError(null)
      setItemsHadResult(true)
    } catch (err) {
      if (mine !== itemsGen.current) return
      setItemsError(err instanceof Error ? `读取工单失败：${err.message}` : '读取工单失败')
    } finally {
      if (mine === itemsGen.current) setItemsLoading(false)
    }
  }, [project])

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

  // A project switch must not carry the previous project's rows, success
  // state or error state into the new project: reset the items family and
  // let the fresh reads repopulate everything for the new scope.
  useEffect(() => {
    setItems([])
    setItemsError(null)
    setItemsHadResult(false)
    setItemsLoading(true)
  }, [project])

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
  }, [active, project, refreshItems, refreshConvs, refreshStatus])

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
