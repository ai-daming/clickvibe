import { useCallback, useEffect, useRef, useState } from 'react'
import { apiGet } from '../../api/client'
import type { Item, ItemsResponse } from '../../api/types'
import type { OpsViewProps } from './contracts'
import { isAutoWait, itemStatusLabel, stallLine } from './overviewModel'

// 工单总览 (issue #628): reads GET /api/items behind the shared project
// filter, shows each item's status badge and authoritative redacted stall
// summary, and routes a click through the shared workspace jump contract
// (onOpenIssue) rather than owning conversation navigation itself.

function badgeClass(it: Item): string {
  if (isAutoWait(it)) return 'bg-accentSoft text-accent'
  if (it.question_id || it.status === 'needs_input' || it.status === 'approval') {
    return 'bg-danger/10 text-danger'
  }
  if (it.status === 'closed') return 'bg-ok/10 text-ok'
  if (it.status === 'blocked' || it.status === 'paused' || it.status === 'cancelled') {
    return 'bg-inkMuted/10 text-inkMuted'
  }
  return 'bg-accentSoft text-accent'
}

export default function OpsOverview({ projects, project, onProjectChange, onOpenIssue }: OpsViewProps) {
  const [items, setItems] = useState<Item[]>([])
  const [loading, setLoading] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const gen = useRef(0)

  const path = project ? `/api/items?project=${encodeURIComponent(project)}` : '/api/items'

  const load = useCallback(
    async (clear: boolean) => {
      const mine = ++gen.current
      if (clear) setItems([])
      setLoading(true)
      try {
        const d = await apiGet<ItemsResponse>(path)
        if (mine !== gen.current) return
        setItems(Array.isArray(d.items) ? d.items : [])
        setError(null)
      } catch (err) {
        if (mine !== gen.current) return
        // ApiError messages are local, redacted wording: never render a
        // response body or diagnostic from the server here.
        setError(err instanceof Error ? err.message : '读取工单失败')
      } finally {
        if (mine === gen.current) setLoading(false)
      }
    },
    [path],
  )

  useEffect(() => {
    void load(true)
    return () => {
      gen.current++
    }
  }, [load])

  // Defensive client-side guard: the Server already filters by project, and
  // keeping the filter here preserves the selected scope for any response.
  const visible = project ? items.filter((it) => it.project === project) : items

  return (
    <section aria-label="工单总览" className="space-y-4">
      <div className="flex flex-wrap items-center gap-2">
        <h2 className="text-base font-semibold">工单总览</h2>
        <span className="text-xs text-inkMuted">按项目查看开放工单、状态与停滞原因</span>
        <label className="ml-auto flex items-center gap-1 text-xs text-inkMuted">
          项目
          <select
            aria-label="项目筛选"
            value={project}
            onChange={(e) => onProjectChange(e.target.value)}
            className="rounded-lg border border-line bg-surfaceRaised px-2 py-1 text-sm text-ink"
          >
            <option value="">全部项目</option>
            {projects.map((p) => (
              <option key={p} value={p}>
                {p}
              </option>
            ))}
          </select>
        </label>
        <button
          type="button"
          disabled={loading}
          onClick={() => void load(false)}
          className="rounded-lg border border-line bg-surfaceRaised px-3 py-1 text-sm hover:bg-accentSoft disabled:opacity-60"
        >
          {loading ? '刷新中…' : '刷新'}
        </button>
      </div>

      {error && (
        <div role="alert" className="rounded-lg bg-danger/10 px-3 py-2 text-sm text-danger">
          {error}
        </div>
      )}

      {loading && visible.length === 0 && !error && (
        <p role="status" className="text-sm text-inkMuted">
          正在加载工单…
        </p>
      )}

      {!loading && !error && visible.length === 0 && (
        <p className="text-sm text-inkMuted">暂无开放工单</p>
      )}

      {visible.length > 0 && (
        <ul className="space-y-2">
          {visible.map((it) => {
            const reason = stallLine(it)
            const key = `${it.project}#${it.issue.id}`
            return (
              <li key={key}>
                <button
                  type="button"
                  data-testid={`ops-item-${it.project}-${it.issue.id}`}
                  onClick={() => onOpenIssue(it.project, it.issue.id)}
                  className="w-full rounded-xl bg-surfaceRaised px-3 py-2 text-left text-sm ring-1 ring-line hover:ring-accent"
                >
                  <span className="flex flex-wrap items-center gap-2">
                    <span className={`rounded px-1.5 py-0.5 text-xs ${badgeClass(it)}`}>
                      {itemStatusLabel(it)}
                    </span>
                    <span className="text-xs text-inkMuted">{it.project}</span>
                    <span className="text-xs text-inkMuted">
                      #{it.issue.id}
                      {it.pr && it.pr.branch ? ` · ${it.pr.branch}` : ''}
                    </span>
                  </span>
                  <span className="mt-1 block font-medium text-ink">{it.issue.title}</span>
                  {reason && <span className="mt-1 block text-xs text-inkMuted">{reason}</span>}
                </button>
              </li>
            )
          })}
        </ul>
      )}
    </section>
  )
}
