import { useEffect, useState } from 'react'
import { Search } from 'lucide-react'
import type { Item } from '../api/types'
import type { OpsLocateTarget } from './ops/contracts'
import type { LogLocate, UsageLocate } from './ops/locate'
import OpsLogs from './ops/OpsLogs'
import OpsUsage from './ops/OpsUsage'
import OpsItemCard from './ops/OpsItemCard'
import OpsRuntime from './ops/OpsRuntime'
import OpsStorage from './ops/OpsStorage'
import { downstreamCounts, itemKey } from './ops/overviewModel'
import { pages, pending, type ProjectPage as Page, type ProjectScope } from './ProjectNav'

interface Props {
  page: Exclude<Page, 'desk'>
  scope: ProjectScope
  items: Item[]
  error: string | null
  loading: boolean
  refresh: () => void
  openIssue: (project: string, id: string) => void
  onLocate?: (target: OpsLocateTarget) => void
  initialLocate?: LogLocate | UsageLocate | null
}

export default function ProjectPage({
  page,
  scope,
  items,
  error,
  loading,
  refresh,
  openIssue,
  onLocate,
  initialLocate,
}: Props) {
  const [query, setQuery] = useState('')
  const [now, setNow] = useState(Date.now)
  const { project } = scope
  useEffect(() => {
    if (page !== 'list' && page !== 'todo') return
    const timer = setInterval(() => setNow(Date.now()), 1000)
    return () => clearInterval(timer)
  }, [page])
  if (page === 'logs' || page === 'usage' || page === 'queue' || page === 'storage') {
    const View = page === 'logs' ? OpsLogs : page === 'queue' ? OpsRuntime : page === 'storage' ? OpsStorage : OpsUsage
    return (
      <View
        projects={[project]}
        project={project}
        onProjectChange={scope.select}
        lockedProject
        onOpenIssue={openIssue}
        onLocate={onLocate}
        initialLocate={initialLocate ?? null}
      />
    )
  }
  const needle = query.trim().replace(/^#/, '').toLowerCase()
  const results = items.filter(
    (item) =>
      (page !== 'todo' || pending(item)) &&
      (!needle || item.issue.id.includes(needle) || item.issue.title.toLowerCase().includes(needle)),
  )
  const downstream = downstreamCounts(items)
  return (
    <>
      <div className="mb-5 flex flex-wrap items-center gap-3">
        <h1 className="text-2xl font-semibold">{pages[page]}</h1>
        <button className="cv-button ml-auto" disabled={loading} onClick={refresh}>
          刷新
        </button>
      </div>
      <label className="cv-search">
        <Search size={17} />
        <input
          type="search"
          aria-label="搜索当前项目工单"
          placeholder="按工单号或标题搜索"
          value={query}
          onChange={(e) => setQuery(e.target.value)}
        />
      </label>
      {error && (
        <p role="alert" className="cv-error">
          {error}
        </p>
      )}
      {results.length === 0 && !error && (
        <p role="status" className="text-sm text-inkMuted">
          {loading
            ? '正在加载工单…'
            : needle
              ? '没有匹配的工单'
              : page === 'todo'
                ? '暂无待处理工单'
                : '暂无开放工单'}
        </p>
      )}
      <ul className="space-y-2">
        {results.map((it) => (
          <li key={itemKey(it)}>
            <OpsItemCard item={it} now={now} downstream={downstream.get(itemKey(it)) ?? 0} onOpen={openIssue} />
          </li>
        ))}
      </ul>
    </>
  )
}
