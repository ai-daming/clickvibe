import { useRef, useState } from 'react'
import type { ConvView, ConversationIssue, Item } from '../api/types'
import { conversationIssueRecords } from './conversationGroups'
import { convTitle, turnOf } from '../lib/derive'
import { interventionKinds } from '../lib/intervention'
import { safeHttpUrl } from '../lib/url'
import { canResumeItem, chatIssueStatus, currentQuestion, isReviewing, itemWaitId, scopedChatItem } from './chatIssueState'
import TurnIcon, { displayPhase } from './TurnIcon'

interface Props {
  conv: ConvView
  item?: Item
  // #1145: the standalone (project+issue) ticket work page shows the
  // ticket title/status and execution actions; a requirements
  // conversation always keeps the pure 需求讨论 header with read-only
  // records of the tickets it produced.
  standalone?: boolean
  modelEnabled: boolean
  actionBusy: boolean
  onAction: (action: string, text?: string) => Promise<boolean | void>
  // #952: in-app read-only navigation to a verified association. The
  // existing project+issue entry never creates an association and never
  // moves attachments between conversations.
  onOpenIssue?: (project: string, issue: string) => void
}

export default function ChatHeader({ conv, item: candidate, standalone, modelEnabled, actionBusy, onAction, onOpenIssue }: Props) {
  const item = standalone ? scopedChatItem(conv, candidate) : undefined
  // #1145: a requirements conversation has no ticket execution status even
  // when legacy records (issue_id/issues) exist; derive its turn from the
  // conversation itself, never from the first ticket.
  const turn = turnOf(
    standalone ? conv : { issue_id: undefined, archived_at: conv.archived_at },
    item,
    modelEnabled,
  )
  const question = currentQuestion(item)
  const waitingWithoutQuestion = item?.status === 'needs_input' && !question
  const phase = displayPhase(waitingWithoutQuestion ? 'stalled' : turn.phase, item)
  // #1145: only the standalone ticket work page adopts the ticket title
  // and status; a requirements conversation keeps 需求讨论 no matter how
  // many tickets it has produced.
  const title = standalone && conv.issue_id ? convTitle(conv, item) : '需求讨论'
  const status = standalone && conv.issue_id ? chatIssueStatus(item) : turn.label
  const fallbackStage = item?.status === 'running' ? (interventionKinds(item).includes('ask') ? '等待你答复' : '开发中') : ''
  const stage = waitingWithoutQuestion ? '' : isReviewing(item) ? '独立评审中' : item?.progress?.stage || fallbackStage

  return (
    <header className="flex shrink-0 items-start gap-2 border-b border-line px-4 py-2">
      <div className="min-w-0 flex-1">
        <h1 title={title} className="line-clamp-2 break-words text-lg font-semibold max-sm:text-base">{title}</h1>
        <div className="mt-1 flex flex-wrap items-center gap-x-2 gap-y-1 text-xs text-inkMuted">
          {stage && stage !== status && <span>{stage}</span>}
          <span className={`cv-badge tone-${phase}`}>
            <TurnIcon phase={phase} />
            {status}
          </span>
          {conv.archived_at && <span>已归档</span>}
        </div>
        {/* #1145: read-only records of every ticket this conversation
            produced or reused — the legacy issue_id always included,
            deduped against the verified associations. Each record jumps
            to the exact (project, issue) standalone ticket work page. */}
        {headerIssueRecords(conv).length > 0 && (
          <ul
            className="mt-1 flex flex-wrap items-center gap-x-2 gap-y-1 text-xs"
            data-testid="conv-issues"
            aria-label="关联工单"
          >
            {headerIssueRecords(conv).map((linked) => {
              // #1145: only the standalone ticket work page has a "current"
              // ticket; a requirements conversation's records are plain
              // read-only jump entries.
              const current = !!standalone && linked.id === conv.issue_id
              const url = safeHttpUrl(linked.url)
              const label = `#${linked.id}${current ? '（当前）' : ''}`
              const open = !current && onOpenIssue ? () => onOpenIssue(conv.project, linked.id) : null
              return (
                <li key={linked.id} className="flex items-baseline gap-1">
                  {url ? (
                    <a
                      href={url}
                      target="_blank"
                      rel="noopener noreferrer"
                      className="underline hover:text-ink"
                      aria-label={`关联工单 ${label}${current ? '' : '，在新页面查看'}`}
                    >
                      {label}
                    </a>
                  ) : open ? (
                    <button
                      type="button"
                      onClick={open}
                      className="underline hover:text-ink"
                      aria-label={`关联工单 ${label}，查看工单`}
                    >
                      {label}
                    </button>
                  ) : (
                    <span aria-label={`关联工单 ${label}`}>{label}</span>
                  )}
                  {url && open && (
                    <button
                      type="button"
                      onClick={open}
                      className="text-inkMuted underline hover:text-ink"
                      aria-label={`关联工单 ${label}，查看工单`}
                    >
                      在工单中查看
                    </button>
                  )}
                </li>
              )
            })}
          </ul>
        )}
      </div>
      {standalone && conv.issue_id && (
        <IssueActionMenu
          key={JSON.stringify([conv.project, conv.issue_id])}
          item={item}
          issueUrl={safeHttpUrl(item?.issue.url || conv.issue_url)}
          actionBusy={actionBusy}
          onAction={onAction}
        />
      )}
    </header>
  )
}

const menuItem = 'block w-full px-3 py-1.5 text-left text-sm hover:bg-surface disabled:opacity-50'

// #1145: every ticket the conversation produced or reused — the verified
// associations (conv.issues) plus the legacy issue_id, deduped by id, the
// legacy entry first. Read-only facts only; navigation never creates an
// association. A duplicate keeps the richest metadata (url/at) across the
// legacy and verified entries for the same id.
export function headerIssueRecords(conv: ConvView): ConversationIssue[] {
  return conversationIssueRecords(conv)
}

function IssueActionMenu({ item, issueUrl, actionBusy, onAction }: Pick<Props, 'item' | 'actionBusy' | 'onAction'> & { issueUrl: string | null }) {
  const [menuScope, setMenuScope] = useState<string | null>(null)
  const [partialScope, setPartialScope] = useState<string | null>(null)
  const [remaining, setRemaining] = useState('')
  const trigger = useRef<HTMLButtonElement>(null)
  const status = item?.status ?? ''
  // #843: an evidence-backed terminal outcome (delivered/closed/cancelled,
  // from history or a merged 全部 entry) forbids every execution action in
  // the detail header, regardless of the legacy status field.
  const canChange = !!item && !item.issue.closed && !['closed', 'cancelled'].includes(status) && !item.outcome
  const canPause = canChange && ['available', 'starting', 'running', 'blocked', 'approval', 'queue'].includes(status)
  const canResume = canResumeItem(item)
  const currentScope = JSON.stringify([status, item?.pr?.head, itemWaitId(item)])
  const menuOpen = menuScope !== null
  const menuChanged = menuOpen && menuScope !== currentScope
  const editingPartial = partialScope !== null
  const partialChanged = partialScope !== currentScope

  const close = () => {
    setMenuScope(null)
    setPartialScope(null)
    trigger.current?.focus()
  }
  const act = (action: string) => {
    if (menuChanged) return
    close()
    void onAction(action)
  }
  const submitPartial = async () => {
    const text = remaining.trim()
    if (!canChange || actionBusy || partialChanged || !text) return
    if (await onAction('partial', text) === true) {
      setRemaining('')
      close()
    }
  }

  return (
    <div className="relative shrink-0" onKeyDown={(event) => {
      if (event.key === 'Escape' && (menuOpen || editingPartial)) {
        event.stopPropagation()
        close()
      }
    }}>
      <button
        ref={trigger}
        type="button"
        aria-label="更多操作"
        aria-expanded={menuOpen || editingPartial}
        onClick={() => {
          if (menuOpen || editingPartial) close()
          else setMenuScope(currentScope)
        }}
        className="rounded-md border border-line px-2 py-1 text-sm text-inkMuted hover:bg-surfaceRaised"
      >
        工单操作
      </button>
      {menuOpen && (
        <div role="menu" className="absolute right-0 z-20 mt-1 w-48 rounded-lg bg-surfaceRaised py-1 shadow-lg ring-1 ring-line">
          {issueUrl && <a role="menuitem" href={issueUrl} target="_blank" rel="noopener noreferrer" className={menuItem}>查看 GitHub Issue</a>}
          {canPause && <button role="menuitem" type="button" disabled={actionBusy || menuChanged} onClick={() => act('pause')} className={menuItem}>暂停</button>}
          {canResume && <button role="menuitem" type="button" disabled={actionBusy || menuChanged} onClick={() => act('resume')} className={menuItem}>恢复</button>}
          {canChange && (
            <>
              <button role="menuitem" type="button" disabled={actionBusy || menuChanged} onClick={() => {
                setMenuScope(null)
                setPartialScope(currentScope)
              }} className={menuItem}>记录部分交付</button>
              <button role="menuitem" type="button" disabled={actionBusy || menuChanged} onClick={() => {
                if (window.confirm('确认取消该工单？')) act('cancel')
              }} className={`${menuItem} text-danger`}>取消工单</button>
            </>
          )}
          {menuChanged && <p className="px-3 py-1 text-xs text-danger">工单已变化，请重新打开操作核对。</p>}
          {!canChange && !issueUrl && <span className="block px-3 py-1.5 text-xs text-inkMuted">当前无可用工单操作</span>}
        </div>
      )}
      {editingPartial && (
        <form
          aria-label="记录部分交付"
          className="absolute right-0 z-20 mt-1 max-h-[min(24rem,65dvh)] w-[min(19rem,calc(100vw-2rem))] space-y-2 overflow-y-auto rounded-lg bg-surfaceRaised p-3 text-sm shadow-lg ring-1 ring-line"
          onSubmit={(event) => {
            event.preventDefault()
            void submitPartial()
          }}
        >
          <p className="text-xs text-inkMuted">提交后，工单等待团队重新领取。{item?.pr?.head && !item.pr.merged && '当前候选将退回重新处理。'}部分改动合入后，工单保留并暂停，等待确认下一步。</p>
          <label className="block">
            剩余事项
            <textarea
              autoFocus
              rows={3}
              value={remaining}
              disabled={actionBusy}
              onChange={(event) => setRemaining(event.target.value)}
              className="mt-1 block w-full rounded border border-line bg-surface p-2"
            />
          </label>
          {partialChanged && <p className="text-xs text-danger">工单状态、候选或等待事项已变化，请重新打开操作核对。</p>}
          <div className="flex flex-wrap justify-end gap-2">
            <button type="button" onClick={close} className="rounded border border-line px-2 py-1">返回</button>
            <button type="submit" disabled={!canChange || partialChanged || actionBusy || !remaining.trim()} className="rounded bg-accent px-2 py-1 text-white disabled:opacity-50">
              确认记录部分交付
            </button>
          </div>
        </form>
      )}
    </div>
  )
}
