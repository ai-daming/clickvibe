import { useState } from 'react'
import type { ConvView, Item } from '../api/types'
import { turnOf } from '../lib/derive'
import TurnIcon, { displayPhase } from './TurnIcon'

interface Props {
  conv: ConvView
  item?: Item
  modelEnabled: boolean
  actionBusy: boolean
  onAction: (action: string) => Promise<void>
}

export default function ChatHeader({ conv, item, modelEnabled, actionBusy, onAction }: Props) {
  const turn = turnOf(conv, item, modelEnabled)
  const phase = displayPhase(turn.phase, item)
  const title = conv.issue_id && (item?.issue.title || conv.drafts[conv.drafts.length - 1]?.title)
  const [menuOpen, setMenuOpen] = useState(false)

  return (
    <header className="flex items-center gap-2 border-b border-line px-4 py-2">
      {title && (
        <h1 title={title} className="min-w-0 truncate text-lg font-semibold max-sm:text-base">
          {title}
        </h1>
      )}
      <span className={`cv-badge shrink-0 tone-${phase}`}>
        <TurnIcon phase={phase} />
        {turn.label}
      </span>
      {conv.archived_at && <span className="text-xs text-inkMuted">已归档</span>}
      <div className="relative ml-auto shrink-0">
        <button
          type="button"
          aria-label="更多操作"
          aria-expanded={menuOpen}
          onClick={() => setMenuOpen((v) => !v)}
          className="rounded-md px-2 py-1 text-sm text-inkMuted hover:bg-surfaceRaised"
        >
          更多
        </button>
        {menuOpen && (
          <div
            role="menu"
            className="absolute right-0 z-20 mt-1 w-48 rounded-lg bg-surfaceRaised py-1 shadow-lg ring-1 ring-line"
          >
            {item?.issue.url && (
              <a
                role="menuitem"
                href={item.issue.url}
                target="_blank"
                rel="noopener noreferrer"
                className="block px-3 py-1.5 text-sm hover:bg-surface"
              >
                查看 GitHub Issue
              </a>
            )}
            {item && ['available', 'starting', 'running', 'blocked', 'approval'].includes(item.status) && (
              <button role="menuitem" type="button" disabled={actionBusy} onClick={() => void onAction('pause')} className="block w-full px-3 py-1.5 text-left text-sm hover:bg-surface">
                暂停
              </button>
            )}
            {item && ['paused', 'needs_input'].includes(item.status) && (
              <button role="menuitem" type="button" disabled={actionBusy} onClick={() => void onAction('resume')} className="block w-full px-3 py-1.5 text-left text-sm hover:bg-surface">
                恢复
              </button>
            )}
            {item && !['closed', 'cancelled'].includes(item.status) && (
              <button
                role="menuitem"
                type="button"
                disabled={actionBusy}
                onClick={() => {
                  if (window.confirm('确认取消该工单？')) void onAction('cancel')
                }}
                className="block w-full px-3 py-1.5 text-left text-sm text-danger hover:bg-surface"
              >
                取消工单
              </button>
            )}
            {!item && <span className="block px-3 py-1.5 text-xs text-inkMuted">建单后可用工单操作</span>}
          </div>
        )}
      </div>
    </header>
  )
}
