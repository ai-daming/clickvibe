import { useState } from 'react'
import { Archive, ChevronDown, ChevronRight, Search, Ticket } from 'lucide-react'
import TurnIcon, { displayPhase } from './TurnIcon'
import type { ConvView, Item } from '../api/types'
import { convTitle, needsUserTurn, sortConversations, turnOf } from '../lib/derive'
import { conversationIssueRecords, workGroups } from './conversationGroups'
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
  // #953: per-issue fact lookup for work-start groups (desk items plus the
  // displayed ticket's authoritative detail). Absent keeps the flat rows.
  itemFor?: (project: string, issue: string) => Item | undefined
  // #953: open one work-start group's ticket (its conversation, or the
  // development dialog when no related session exists).
  onOpenGroup?: (conv: ConvView, issue: string) => void
}

export default function ConversationList({
  conversations, itemOf, selectedId, onSelect, modelEnabled, recentIds, query, itemFor, onOpenGroup,
}: Props) {
  const [expanded, setExpanded] = useState<Set<string>>(() => new Set())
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
    // Archived rows keep the title they had before archiving via the
    // server's bounded archive_title (same first-user-sentence rule); the
    // cleared body is never rendered or searched. Old archives without
    // the metadata fall back to「已归档会话」.
    const readable = c.messages.some((m) => m.role === 'user' && m.text?.trim())
    const sealed = archived && !c.issue_id && !readable
    const untitledArchive = sealed && !c.archive_title
    const title = sealed ? (c.archive_title || '已归档会话') : convTitle(c, item)
    const turn = turnOf(c, item, modelEnabled)
    const label = untitledArchive ? '' : archived ? '已归档' : c.issue_id && !item ? '已绑定工单' : turn.label
    const updated = c.updated_at?.slice(0, 10)
    // Work-start groups exist only with a fact lookup; a single group adds
    // nothing a flat row does not already show.
    const groups = itemFor ? workGroups(c, itemFor) : []
    const issues = conversationIssueRecords(c)
    return { c, item, title, turn, label, archived, updated, groups, issues }
  }).filter(({ c, title, label, updated, groups }) => !needle || [
    title, label, c.id, updated, c.archived_at?.slice(0, 10),
    ...groups.map((g) => [g.title, g.statusLabel, ...g.todos]),
    ...c.messages.map((message) => message.text),
  ].some((value) => (Array.isArray(value) ? value.join(' ') : value)?.toLowerCase().includes(needle)))
  if (!visible.length) {
    return (
      <p role={all ? 'status' : undefined} className={all ? 'text-sm text-inkMuted' : 'px-3 py-2 text-xs text-inkMuted'}>
        {needle ? '没有匹配的会话' : '暂无会话'}
      </p>
    )
  }
  return (
    <ul className={all ? 'cv-conversation-results' : 'cv-recent'}>
      {visible.map(({ c, item, title, turn, label, archived, updated, groups, issues }) => (
        <li key={c.id} className={groups.length > 1 ? 'cv-conv-grouped' : undefined}>
          <div className="cv-conv-row">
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
                    {groups.length > 1 && <span className="cv-conversation-groups-count">{groups.length} 次开工</span>}
                  </span>
                </span>
              ) : (
                <>
                  <span className="truncate">{title}</span>
                  {label && <span className="sr-only">{needsUserTurn(item) && '置顶 · '}{label}</span>}
                  {groups.length > 1 && <span className="cv-group-count">{groups.length} 次开工</span>}
                </>
              )}
              {all && <ChevronRight aria-hidden="true" />}
            </button>
            {groups.length > 1 && (
              <button
                type="button"
                className="cv-icon cv-group-toggle"
                aria-label={`${expanded.has(c.id) ? '收起' : '展开'} ${title} 的开工分组`}
                aria-expanded={expanded.has(c.id)}
                aria-controls={`cv-groups-${c.id}`}
                onClick={() =>
                  setExpanded((previous) => {
                    const next = new Set(previous)
                    if (next.has(c.id)) next.delete(c.id)
                    else next.add(c.id)
                    return next
                  })}
              >
                {expanded.has(c.id) ? <ChevronDown aria-hidden="true" /> : <ChevronRight aria-hidden="true" />}
              </button>
            )}
          </div>
          {issues.length > 0 && (
            <div className="cv-conv-issues" role="group" aria-label={`${title} 的关联工单`} data-testid="conv-list-issues">
              {issues.map((linked) => {
                const group = groups.find((g) => g.issue === linked.id)
                const recordTitle = group?.title
                return (
                  <button
                    key={linked.id}
                    type="button"
                    className="cv-conv-issue"
                    aria-label={`在独立工单页打开 ${linked.id}`}
                    title={recordTitle ? `工单 ${linked.id} ${recordTitle} · 在独立工单页打开` : `工单 ${linked.id} · 在独立工单页打开`}
                    onClick={() => onOpenGroup?.(c, linked.id)}
                  >
                    #{linked.id}
                  </button>
                )
              })}
            </div>
          )}
          {groups.length > 1 && expanded.has(c.id) && (
            <ul id={`cv-groups-${c.id}`} className="cv-work-groups" aria-label={`${title} 的开工分组`}>
              {groups.map((group) => (
                <li key={group.issue}>
                  <button
                    type="button"
                    className="cv-work-group"
                    onClick={() => onOpenGroup?.(c, group.issue)}
                    title={group.title ? `#${group.issue} ${group.title} · ${group.statusLabel}` : `#${group.issue} · ${group.statusLabel}`}
                  >
                    <span className="cv-work-group-title">
                      #{group.issue}
                      {group.title && <span className="truncate"> {group.title}</span>}
                    </span>
                    <span className="cv-conversation-meta">
                      <span>{group.statusLabel}</span>
                      {group.todos.length > 0 && <span className="cv-work-group-todos">待办：{group.todos.join('、')}</span>}
                    </span>
                  </button>
                </li>
              ))}
            </ul>
          )}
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
