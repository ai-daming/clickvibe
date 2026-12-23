import TurnIcon, { displayPhase } from './TurnIcon'
import type { ConvView, Item } from '../api/types'
import { convTitle, needsUserTurn, sortConversations, turnOf } from '../lib/derive'

interface Props {
  conversations: ConvView[]
  itemOf: (c: ConvView) => Item | undefined
  selectedId: string | null
  onSelect: (id: string) => void
  modelEnabled: boolean
}

export default function ConversationList({ conversations, itemOf, selectedId, onSelect, modelEnabled }: Props) {
  const sorted = sortConversations(conversations, itemOf)
  if (!sorted.length) return <p className="px-3 py-2 text-xs text-inkMuted">暂无会话</p>
  return (
    <ul className="cv-recent">
      {sorted.map((c) => {
        const item = itemOf(c)
        const turn = turnOf(c, item, modelEnabled)
        const title = convTitle(c, item)
        return (
          <li key={c.id}>
            <button
              type="button"
              className="cv-link"
              onClick={() => onSelect(c.id)}
              aria-current={selectedId === c.id}
              title={title + ' · ' + turn.label}
            >
              <TurnIcon phase={displayPhase(turn.phase, item)} />
              <span className="truncate">{title}</span>
              <span className="sr-only">
                {needsUserTurn(item) && '置顶 · '}
                {turn.label}
              </span>
            </button>
          </li>
        )
      })}
    </ul>
  )
}
