import type { ConvView, Item } from '../api/types'
import { convTitle, needsUserTurn, sortConversations, turnOf } from '../lib/derive'

// ConversationList renders the readable left rail: a project filter and one
// entry per conversation — first-sentence summary before an issue exists,
// `#id issue title` plus a status dot afterwards. Conversations waiting on
// the user (a Lead question or a pending delivery approval) pin to the top.
interface Props {
  conversations: ConvView[]
  itemOf: (c: ConvView) => Item | undefined
  projects: string[]
  projectFilter: string
  onFilterChange: (v: string) => void
  selectedId: string | null
  onSelect: (id: string) => void
  onNew: () => void
  modelEnabled: boolean
  open: boolean
  onClose: () => void
}

export default function ConversationList({
  conversations,
  itemOf,
  projects,
  projectFilter,
  onFilterChange,
  selectedId,
  onSelect,
  onNew,
  modelEnabled,
  open,
  onClose,
}: Props) {
  const filtered = projectFilter ? conversations.filter((c) => c.project === projectFilter) : conversations
  const sorted = sortConversations(filtered, itemOf)
  return (
    <aside
      aria-label="会话列表"
      className={`flex h-full w-full flex-col bg-surface lg:w-72 ${open ? '' : 'hidden lg:flex'}`}
    >
      <div className="flex items-center gap-2 px-3 py-2">
        <button
          type="button"
          onClick={onNew}
          className="flex-1 rounded-lg bg-accent px-3 py-1.5 text-sm font-medium text-white hover:opacity-90"
        >
          ＋ 新建需求
        </button>
        <button
          type="button"
          aria-label="关闭会话列表"
          onClick={onClose}
          className="rounded-lg px-2 py-1.5 text-sm text-inkMuted lg:hidden"
        >
          ✕
        </button>
      </div>
      <div className="px-3 pb-2">
        <select
          aria-label="项目筛选"
          value={projectFilter}
          onChange={(e) => onFilterChange(e.target.value)}
          className="w-full rounded-lg border border-line bg-surfaceRaised px-2 py-1.5 text-sm"
        >
          <option value="">全部项目</option>
          {projects.map((p) => (
            <option key={p} value={p}>
              {p}
            </option>
          ))}
        </select>
      </div>
      <div className="min-h-0 flex-1 overflow-y-auto px-2 pb-2">
        {sorted.length === 0 ? (
          <p className="px-2 py-4 text-sm text-inkMuted">暂无会话</p>
        ) : (
          <ul className="space-y-1">
            {sorted.map((c) => {
              const item = itemOf(c)
              const turn = turnOf(c, item, modelEnabled)
              const pinned = needsUserTurn(item)
              return (
                <li key={c.id}>
                  <button
                    type="button"
                    onClick={() => onSelect(c.id)}
                    aria-current={selectedId === c.id}
                    className={`w-full rounded-lg px-2 py-2 text-left text-sm ${
                      selectedId === c.id ? 'bg-accentSoft' : 'hover:bg-surfaceRaised'
                    }`}
                  >
                    <span className="flex items-center gap-2">
                      {pinned && (
                        <span className="shrink-0 rounded bg-danger/10 px-1 text-[10px] text-danger">置顶</span>
                      )}
                      <span className="truncate font-medium text-ink">{convTitle(c, item)}</span>
                    </span>
                    <span className="mt-0.5 flex items-center gap-1.5 text-xs text-inkMuted">
                      <span aria-hidden className={`inline-block h-2 w-2 rounded-full ${turn.dot}`} />
                      <span>{turn.label}</span>
                      <span>· {c.project || '未选项目'}</span>
                    </span>
                  </button>
                </li>
              )
            })}
          </ul>
        )}
      </div>
    </aside>
  )
}
