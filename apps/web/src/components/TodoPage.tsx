import { useState } from 'react'
import { ChevronRight } from 'lucide-react'
import type { Item } from '../api/types'
import {
  todoActionLabel,
  todoEntries,
  todoSummary,
  todoTabLabel,
  type TodoKind,
} from './todoModel'

// Issue #839 · V4 场景 01「待我处理」: the current project's questions,
// delivery approvals and body proposals in one place. Rows come straight
// from the open /api/items read of this project (external tickets without a
// conversation included); clicking a row follows the existing openIssue
// contract. A failed read that still has a previous result for this project
// keeps that result visible and marks it; empty and failure stay distinct.

type Tab = 'all' | TodoKind

const tabs: { id: Tab; label: string }[] = [
  { id: 'all', label: '全部' },
  { id: 'failed', label: todoTabLabel.failed },
  { id: 'ask', label: todoTabLabel.ask },
  { id: 'approval', label: todoTabLabel.approval },
  { id: 'proposal', label: todoTabLabel.proposal },
  { id: 'confirm', label: todoTabLabel.confirm },
]

interface Props {
  items: Item[]
  error: string | null
  /** A previous successful read of this project exists; `error` keeps its result on screen. */
  stale: boolean
  loading: boolean
  openIssue: (project: string, id: string, tab?: 'body') => void
}

export default function TodoPage({ items, error, stale, loading, openIssue }: Props) {
  const [tab, setTab] = useState<Tab>('all')
  const entries = todoEntries(items)
  const counts: Record<Tab, number> = {
    all: entries.length,
    failed: entries.filter((entry) => entry.kinds.includes('failed')).length,
    ask: entries.filter((entry) => entry.kinds.includes('ask')).length,
    approval: entries.filter((entry) => entry.kinds.includes('approval')).length,
    proposal: entries.filter((entry) => entry.kinds.includes('proposal')).length,
    confirm: entries.filter((entry) => entry.kinds.includes('confirm')).length,
  }
  const rows = tab === 'all' ? entries : entries.filter((entry) => entry.kinds.includes(tab))
  // Before the first successful read the count is unknown, not zero; a
  // failed first read must not look like an empty project.
  const countsKnown = stale || (!loading && !error)
  return (
    <div className="min-w-0">
      <div role="tablist" aria-label="待处理分类" className="mb-4 flex flex-wrap gap-2">
        {tabs.map(({ id, label }) => (
          <button
            key={id}
            type="button"
            role="tab"
            id={`todo-tab-${id}`}
            aria-selected={tab === id}
            data-testid={`todo-tab-${id}`}
            className={`rounded-full px-3 py-1 text-sm ring-1 ${
              tab === id ? 'bg-accentSoft font-medium text-accent ring-accent' : 'text-inkMuted ring-line hover:text-ink'
            }`}
            onClick={() => setTab(id)}
          >
            {label}
            {countsKnown && (
              <>
                {' '}
                <span className="tabular-nums" data-testid={`todo-count-${id}`}>
                  {counts[id]}
                </span>
              </>
            )}
          </button>
        ))}
      </div>
      {error &&
        (stale ? (
          <p role="alert" data-testid="todo-stale" className="cv-error">
            刷新失败，显示的是上次结果：{error}
          </p>
        ) : (
          <p role="alert" data-testid="todo-error" className="cv-error">
            {error}
          </p>
        ))}
      {rows.length === 0 && !error && (
        <p role="status" className="text-sm text-inkMuted">
          {loading ? '正在加载工单…' : tab === 'all' ? '暂无待处理工单' : `暂无${todoTabLabel[tab]}`}
        </p>
      )}
      <ul className="space-y-2" aria-label="待处理工单">
        {rows.map(({ item, kinds }) => {
          // On a category tab the row shows that category's summary and
          // action; 全部 shows the first matching category's.
          const focus = tab !== 'all' && kinds.includes(tab) ? tab : kinds[0]
          return (
            <li key={`${item.project}#${item.issue.id}`}>
              <button
                type="button"
                data-testid={`todo-row-${item.project}-${item.issue.id}`}
                onClick={() => openIssue(item.project, item.issue.id, focus === 'proposal' ? 'body' : undefined)}
                className="w-full rounded-xl bg-surfaceRaised px-3 py-2 text-left text-sm ring-1 ring-line hover:ring-accent"
              >
                <span className="flex flex-wrap items-center gap-2 text-xs text-inkMuted">
                  <span className="font-medium text-ink" data-testid="todo-issue-id">
                    #{item.issue.id}
                  </span>
                  {kinds.map((kind) => (
                    <span
                      key={kind}
                      data-testid={`todo-kind-${kind}`}
                      className="rounded bg-surface px-1.5 py-0.5 ring-1 ring-line"
                    >
                      {todoTabLabel[kind]}
                    </span>
                  ))}
                  <span className="ml-auto shrink-0" data-testid="todo-action">
                    {todoActionLabel[focus]}
                    <ChevronRight size={14} className="ml-0.5 inline align-[-2px]" aria-hidden="true" />
                  </span>
                </span>
                <span className="mt-1 block break-words font-medium text-ink">{item.issue.title}</span>
                <span className="mt-1 block break-words text-xs text-inkMuted" data-testid="todo-summary">
                  {todoSummary(item, focus)}
                </span>
              </button>
            </li>
          )
        })}
      </ul>
    </div>
  )
}
