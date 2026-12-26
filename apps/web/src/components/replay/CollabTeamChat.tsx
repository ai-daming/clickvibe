import { useState } from 'react'
import type { ReplayReport, ReplayTeamChatMessage } from './contracts'
import { roleName } from './format'
import { Badge, Note } from './ui'

// Read-only team chat projection (issue #948). Group messages (to "all") and
// A → B private messages share one chronological list; "all" is never shown
// as a member instance. Filters: 全部 / 群聊 / 私聊. Malformed messages are
// already withheld by the parser, so this component only renders clean data.

type ChatFilter = 'all' | 'group' | 'direct'

const FILTERS: { key: ChatFilter; label: string }[] = [
  { key: 'all', label: '全部' },
  { key: 'group', label: '群聊' },
  { key: 'direct', label: '私聊' },
]

/**
 * Render mentions from the structured `mentions` field: inline @tokens that
 * match the list are highlighted, and members mentioned only structurally
 * (the body itself contains no @ text) still get a visible @member marker.
 */
function MentionText({ msg }: { msg: ReplayTeamChatMessage }) {
  const mentions = msg.mentions ?? []
  const parts = msg.text.split(/(@[^\s@，。；、！？,;:!?]+)/g)
  const inline = new Set(
    parts.filter((p) => p.startsWith('@')).map((p) => p.slice(1)),
  )
  const extra = mentions.filter((m) => !inline.has(m))
  return (
    <>
      {parts.map((part, i) => {
        if (part.startsWith('@') && inline.has(part.slice(1)) && mentions.includes(part.slice(1))) {
          return (
            <span key={i} className="font-medium text-accent" data-testid="team-chat-mention">
              {part}
            </span>
          )
        }
        return <span key={i}>{part}</span>
      })}
      {extra.map((name) => (
        <span
          key={`mention-${name}`}
          className="ml-1 font-medium text-accent"
          data-testid="team-chat-mention"
        >
          @{name}
        </span>
      ))}
    </>
  )
}

function ChatLine({ msg }: { msg: ReplayTeamChatMessage }) {
  const group = msg.to === 'all'
  return (
    <li
      className="flex flex-col gap-0.5 rounded-lg bg-surfaceRaised px-3 py-2 ring-1 ring-line"
      data-testid="team-chat-message"
    >
      <div className="flex flex-wrap items-center gap-2 text-xs text-inkMuted">
        {group ? (
          <Badge tone="info">群发言</Badge>
        ) : (
          <span data-testid="team-chat-direct">
            {msg.from} → {msg.to}
          </span>
        )}
        <span>{roleName(msg.role)}</span>
        <span>
          {msg.session ? `认领轮次 ${msg.session}` : '认领轮次未记录'}
        </span>
        {msg.time && <span>{msg.time}</span>}
        {msg.mentions && msg.mentions.length > 0 && (
          <span>提及 {msg.mentions.length} 人</span>
        )}
      </div>
      <div className="break-words text-sm">
        <span className="mr-1 font-medium">{msg.from}:</span>
        <MentionText msg={msg} />
      </div>
    </li>
  )
}

export default function CollabTeamChat({ report }: { report: ReplayReport }) {
  const [filter, setFilter] = useState<ChatFilter>('all')
  const chat = report.team_chat
  if (!chat) return null
  const shown =
    filter === 'all'
      ? chat.messages
      : chat.messages.filter((m) => (filter === 'group' ? m.to === 'all' : m.to !== 'all'))
  return (
    <section className="space-y-2" data-testid="team-chat-section">
      <div className="flex flex-wrap items-center gap-2">
        <h3 className="text-sm font-semibold">队内消息</h3>
        {FILTERS.map((f) => (
          <button
            key={f.key}
            type="button"
            onClick={() => setFilter(f.key)}
            className={`rounded border px-2 py-0.5 text-xs ${
              filter === f.key ? 'border-ink bg-ink text-surface' : 'border-line text-inkMuted'
            }`}
            data-testid={`team-chat-filter-${f.key}`}
          >
            {f.label}
          </button>
        ))}
        <span className="text-xs text-inkMuted">
          显示 {shown.length} 条{filter === 'all' ? ` / 共 ${chat.total} 条` : ''}
        </span>
      </div>
      {chat.truncated && (
        <Note tone="warn" testId="team-chat-truncated">
          消息较多已截断：仅保留最近 {chat.messages.length} 条，全工单共 {chat.total} 条团队消息。
        </Note>
      )}
      {shown.length === 0 ? (
        <div className="rounded-lg bg-surfaceRaised px-3 py-2 text-xs text-inkMuted ring-1 ring-line">
          暂无对应类型的队内消息
        </div>
      ) : (
        <ul className="space-y-1.5" data-testid="team-chat-list">
          {shown.map((m, i) => (
            <ChatLine key={m.id ?? `${m.from}-${m.time ?? ''}-${i}`} msg={m} />
          ))}
        </ul>
      )}
    </section>
  )
}
