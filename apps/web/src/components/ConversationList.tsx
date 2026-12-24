import { useState } from 'react'
import { Archive, ChevronRight, Search, Ticket } from 'lucide-react'
import TurnIcon, { displayPhase } from './TurnIcon'
import type { ConvView, Item } from '../api/types'
import { convTitle, needsUserTurn, sortConversations, turnOf } from '../lib/derive'
import './conversation-list.css'

export const recentConversationLimit = 5

interface Props {
  conversations: ConvView[]
  itemOf: (c: ConvView) => Item | undefined
  selectedId: string | null
  onSelect: (id: string) => void
  modelEnabled: boolean
  recentIds?: string[]
  query?: string
}

export default function ConversationList({
  conversations, itemOf, selectedId, onSelect, modelEnabled, recentIds, query,
}: Props) {
  const all = query !== undefined
  const needle = query?.trim().toLowerCase()
  const sorted = sortConversations(conversations, itemOf)
  const order = new Map(recentIds?.map((id, index) => [id, index]))
  const ordered = recentIds
    ? sorted.sort((a, b) => (order.get(a.id) ?? order.size) - (order.get(b.id) ?? order.size)).slice(0, recentConversationLimit)
    : sorted
  const visible = ordered.map((c) => {
    const item = itemOf(c)
    const archived = Boolean(c.archived_at)
    const untitledArchive = archived && !c.issue_id && !c.messages.some((m) => m.role === 'user' && m.text?.trim())
    const title = untitledArchive ? '已归档会话' : convTitle(c, item)
    const turn = turnOf(c, item, modelEnabled)
    const label = untitledArchive ? '' : archived ? '已归档' : c.issue_id && !item ? '已绑定工单' : turn.label
    const updated = c.updated_at?.slice(0, 10)
    return { c, item, title, turn, label, archived, updated }
  }).filter(({ c, title, label, updated }) => !needle || [
    title, label, c.id, updated, c.archived_at?.slice(0, 10),
    ...c.messages.map((message) => message.text),
  ].some((value) => value?.toLowerCase().includes(needle)))
  if (!visible.length) {
    return (
      <p role={all ? 'status' : undefined} className={all ? 'text-sm text-inkMuted' : 'px-3 py-2 text-xs text-inkMuted'}>
        {needle ? '没有匹配的会话' : '暂无会话'}
      </p>
    )
  }
  return (
    <ul className={all ? 'cv-conversation-results' : 'cv-recent'}>
      {visible.map(({ c, item, title, turn, label, archived, updated }) => (
        <li key={c.id}>
          <button
            type="button"
            className="cv-link"
            onClick={() => onSelect(c.id)}
            aria-current={selectedId === c.id}
            title={label ? `${title} · ${label}` : title}
          >
            {archived ? <Archive aria-hidden="true" /> : c.issue_id && !item ? <Ticket aria-hidden="true" /> : (
              <TurnIcon phase={displayPhase(turn.phase, item)} />
            )}
            {all ? (
              <span className="cv-conversation-result">
                <strong>{title}</strong>
                <span className="cv-conversation-meta">
                  {label && <span>{label}</span>}
                  {updated && <time dateTime={updated}>{updated}</time>}
                  {archived && !c.issue_id && <span className="cv-conversation-id">{c.id}</span>}
                </span>
              </span>
            ) : (
              <>
                <span className="truncate">{title}</span>
                {label && <span className="sr-only">{needsUserTurn(item) && '置顶 · '}{label}</span>}
              </>
            )}
            {all && <ChevronRight aria-hidden="true" />}
          </button>
        </li>
      ))}
    </ul>
  )
}

export function ConversationHistory({
  loaded, error, refresh, ...list
}: Omit<Props, 'recentIds' | 'query'> & { loaded: boolean; error: string | null; refresh: () => void }) {
  const [query, setQuery] = useState('')
  return (
    <section>
      <div className="mb-5 flex flex-wrap items-center gap-3">
        <h1 className="text-2xl font-semibold">全部会话</h1>
        <button type="button" className="cv-button ml-auto" onClick={refresh}>刷新</button>
      </div>
      <label className="cv-search">
        <Search size={17} aria-hidden="true" />
        <input
          type="search"
          aria-label="搜索会话"
          placeholder="按标题、消息或工单号搜索"
          value={query}
          onChange={(event) => setQuery(event.target.value)}
        />
      </label>
      {error && <p role="alert" className="cv-error">{error}</p>}
      {loaded && <ConversationList {...list} query={query} />}
      {!loaded && !error && <p role="status" className="text-sm text-inkMuted">正在读取会话…</p>}
    </section>
  )
}
