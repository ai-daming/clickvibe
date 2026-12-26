import { useEffect, useRef, useState, useSyncExternalStore } from 'react'
import { ApiError, apiGet, apiPost, discussionTimeout } from '../api/client'
import type { Attachment, ConfirmResult, ConvView, DraftView, TalkTurn, TicketRecordRef } from '../api/types'
import { continuedDiscussion } from '../lib/derive'
import { outcomeUnknown } from '../lib/writeintent'

type Decision =
  | { kind: 'confirm'; version: number; ack: string[]; reuse?: string; draftKey: string }
  | { kind: 'start'; round: string }
type Talk = {
  kind: 'talk'
  text: string
  files: File[]
  refs: Attachment[]
  // #953: removable quote carried with the send; re-offered by pendingTalk
  // so the quote survives navigation alongside the draft.
  record?: TicketRecordRef
  quoteLabel?: string
}
type Operation = Decision | Talk
type Pending = {
  operation: Operation
  state: 'writing' | 'unknown' | 'checking' | 'retry' | 'review' | 'received' | 'settled'
  conflict?: boolean
  message?: string
  checked?: { view: ConvView; original: Pending }
  reviewed?: ConvView
}

// Workspace unmounts the pane on navigation. Keep unresolved writes in this
// browser tab, keyed by the original project and private conversation.
const pendingWrites = new Map<string, Pending>()
const listeners = new Set<() => void>()
const recheckNotice = '原会话视图已切换或更新，请重新核对原操作。'
function subscribe(listener: () => void) {
  listeners.add(listener)
  return () => { listeners.delete(listener) }
}

function save(key: string, pending?: Pending) {
  if (pending) pendingWrites.set(key, pending)
  else pendingWrites.delete(key)
  for (const listener of listeners) listener()
}

function conversationKey(conv: ConvView) {
  return JSON.stringify([conv.project, conv.id])
}

// Test hook: drop every unsent private write so a suite run starts from a
// clean browser-tab state.
export function resetPendingWritesForTest() {
  pendingWrites.clear()
  for (const listener of listeners) listener()
}

// #953: a refreshed snapshot can never prove that THIS send was journaled.
// The same text and attachment names also match the user's previous message
// or an identical message sent from another entry point between the stale
// frontend snapshot and the check, so text guessing would clear a draft that
// was never delivered. Only the matching POST receipt settles a talk; an
// uncertain outcome (including the connector's bare 499 cancellation, whose
// status alone cannot be attributed to the connector rather than a proxy)
// keeps the draft for the user's explicit check and decision.

export function pendingTalk(conv: ConvView) {
  // #952: under the server's continued-discussion opt-in the private
  // thread keeps its conversation-addressed talk route after a binding,
  // so unsent private input stays recoverable. Without the flag a bound
  // conversation has no private route (legacy behaviour).
  if (conv.issue_id && !continuedDiscussion(conv)) return
  const pending = pendingWrites.get(conversationKey(conv))
  return pending?.operation.kind === 'talk' && pending.state !== 'received' ? pending.operation : undefined
}

export function pendingDraft(conv: ConvView) {
  if (conv.issue_id && !continuedDiscussion(conv)) return null
  // The connector only exposes the active draft and drafts with receipts.
  // Start and duplicate rechecks can update it without a new message marker.
  const last = conv.messages?.[conv.messages.length - 1]
  const available = (conv.drafts ?? []).filter((draft) => !conv.confirms?.[draft.version]?.issue_id)
  const view = available.length === 1 ? available[0] : available.find((draft) => draft.version === last?.draft_version)
  if (!view) return null
  return { view, isLast: last?.role === 'assistant' && last.draft_version === view.version }
}

export function draftKey(draft: DraftView) {
  return JSON.stringify([draft.version, draft.title, draft.body, draft.duplicates ?? []])
}

function stillCurrent(operation: Decision, conv: ConvView) {
  if (operation.kind === 'start') return operation.round === conv.dev_round
  const current = pendingDraft(conv)
  return !!current && operation.draftKey === draftKey(current.view)
}

function operationLabel(operation: Operation) {
  if (operation.kind === 'start') return '开始开发'
  if (operation.kind === 'confirm') {
    return operation.reuse ? `草稿 v${operation.version} 沿用 #${operation.reuse}` : `草稿 v${operation.version} 确认建单`
  }
  const names = [...operation.files, ...operation.refs].map((a) => a.name).join('、')
  return names ? `发送讨论材料（${names}）` : '发送讨论消息'
}

export function useIntakeOperation(
  conv: ConvView,
  roundTimeoutMs: number | undefined,
  onRefresh: () => void,
  readSnapshot: (id: string) => Promise<ConvView | undefined>,
  onTalkReceipt: () => void,
) {
  const key = conversationKey(conv)
  const pending = useSyncExternalStore(subscribe, () => pendingWrites.get(key))
  const [notice, setNotice] = useState('')
  const [live, setLive] = useState<{ view: ConvView; round: ConvView['round'] }>()
  const activeCheck = useRef<{ checking: Pending; original: Pending }>()
  // #952: a conversation opted into continued discussion keeps its private
  // talk and start routes after an issue binding, so "bound" no longer
  // means "private writes impossible".
  const continued = continuedDiscussion(conv)
  const privateBlocked = !!conv.issue_id && !continued
  const running = (!conv.issue_id || continued) && conv.round?.state === 'running'
  const writing = pending?.state === 'writing' && !(pending.operation.kind === 'confirm' && pending.operation.reuse)
  const path = `/api/conversations/${encodeURIComponent(conv.id)}`
  useEffect(() => () => {
    const active = activeCheck.current
    if (active && pendingWrites.get(key) === active.checking) {
      // Leaving the pane abandons the read, while the original write
      // remains unresolved and can be checked again on return.
      save(key, active.original)
    }
  }, [key])

  useEffect(() => {
    if (!pending || pendingWrites.get(key) !== pending) return
    const operation = pending.operation
    if (pending.state === 'received') {
      // Only the matching POST receipt settles a talk. A binding found by GET
      // can stop private writes but says nothing about this message and files.
      if (!conv.issue_id || continued) onTalkReceipt()
      save(key)
    } else if (privateBlocked) {
      if (operation.kind !== 'talk') save(key)
      else if (pending.checked) save(key, pending.checked.original)
    } else if (pending.checked?.view === conv) {
      // The recovery controls follow the snapshot actually rendered by the
      // desk. A successful request alone cannot unlock the composer.
      const { original } = pending.checked
      const receipt = operation.kind === 'confirm' && conv.confirms[operation.version]?.issue_id
      if (receipt) {
        save(key, { operation, state: 'settled', message: `已核实原会话绑定 Issue #${receipt}。` })
      } else if (original.state === 'settled') {
        save(key, original)
      } else if (running) {
        save(key, { ...original, state: 'unknown', reviewed: undefined, message: '原会话仍在处理，请稍后核对原操作。' })
      } else if (operation.kind === 'talk') {
        save(key, { operation, state: 'review', reviewed: conv, message: '无法确认本次消息和材料是否送达。请查看原会话记录，再决定是否继续编辑或发送。' })
      } else if (!stillCurrent(operation, conv)) {
        save(key)
        setNotice('原会话的草稿或开工授权已更新，请重新核对。')
      } else if (original.conflict && operation.kind === 'confirm' && operation.reuse) {
        save(key)
        setNotice(`沿用 #${operation.reuse} 未完成。可继续讨论，或重新核对相似工单后确认新建。`)
      } else {
        save(key, { operation, state: 'retry', reviewed: conv, message: '已核对原会话，暂无确认回执。可重试原操作。' })
      }
    } else if (operation.kind !== 'talk' && !stillCurrent(operation, conv) &&
      (pending.state === 'retry' || pending.state === 'settled' && operation.kind === 'start')) {
      save(key)
      setNotice('原会话的草稿或开工授权已更新，请重新核对。')
    }
  }, [conv, key, onTalkReceipt, pending, running])

  const checking = pending?.state === 'checking' && !pending.checked
  useEffect(() => {
    if (privateBlocked || checking || (!running && !writing)) return
    let stopped = false
    let reading = false
    const timer = window.setInterval(async () => {
      if (stopped || reading || document.hidden) return
      reading = true
      try {
        const view = await apiGet<ConvView>(path)
        if (stopped || view?.id !== conv.id || view.project !== conv.project) return
        setLive({ view: conv, round: view.round })
        if (running && !writing && view.round?.state !== 'running') {
          stopped = true
          window.clearInterval(timer)
          onRefresh()
        }
      } catch {
        // Progress is optional. The write and its receipt determine the outcome.
      } finally {
        reading = false
      }
    }, 1500)
    return () => { stopped = true; window.clearInterval(timer) }
  }, [checking, conv, onRefresh, path, running, writing])

  async function write(operation: Operation, post: () => Promise<string | void>) {
    const existing = pendingWrites.get(key)
    if (existing && (existing.state !== 'retry' || existing.operation !== operation || existing.reviewed !== conv)) return false
    const writing: Pending = { operation, state: 'writing', message: `正在${operationLabel(operation)}…` }
    save(key, writing)
    setNotice('')
    try {
      const receipt = await post()
      if (pendingWrites.get(key) !== writing) return false
      if (operation.kind === 'talk') save(key, { operation, state: 'received' })
      else save(key, { operation, state: 'settled', message: receipt
        ? `已收到 Issue #${receipt} 的回执，正在更新原会话。`
        : '操作已受理，正在更新原会话。' })
      onRefresh()
      return true
    } catch (err) {
      if (pendingWrites.get(key) !== writing) return false
      // An unknown outcome keeps the draft: no snapshot comparison can prove
      // this send was journaled (#953), so only the user's explicit check and
      // decision may clear or resend it. A bare 499 cancellation also stays
      // unconfirmed: its status alone cannot be attributed to the connector.
      const unknown = outcomeUnknown(err) ||
        operation.kind === 'talk' && err instanceof ApiError && err.status === 499
      const conflict = err instanceof ApiError && err.status === 409
      const message = `${operationLabel(operation)}${unknown ? '结果未确认' : '失败'}。${conflict ? '请核对原会话的消息、草稿或相似工单。' : err instanceof Error ? err.message : ''}`
      if (unknown || conflict) save(key, { operation, state: 'unknown', conflict, message })
      else {
        save(key)
        setNotice(message)
      }
      return false
    }
  }

  const decide = async (operation: Decision) => {
    if (!stillCurrent(operation, conv)) return false
    return write(operation, async () => {
      if (operation.kind === 'start') {
        const turn = await apiPost<TalkTurn>('/api/conversations/start', {
          conversation_id: conv.id,
          round: operation.round,
        }, { timeoutMs: discussionTimeout(roundTimeoutMs) })
        // A 2xx without the expected receipt is not a definite failure: the
        // write may already be journaled, so it follows the unknown-outcome
        // path (#953) instead of unlocking a resend.
        if (turn?.conversation_id !== conv.id) throw new ApiError(200, '未收到原会话回执')
        return turn.item?.issue.id
      }
      const reply = await apiPost<ConfirmResult>('/api/conversations/confirm', {
        conversation_id: conv.id,
        version: operation.version,
        ack: operation.ack,
        ...(operation.reuse ? { reuse: operation.reuse } : {}),
      }, { timeoutMs: operation.reuse ? undefined : discussionTimeout(roundTimeoutMs) })
      if (!reply?.issue?.id) throw new ApiError(200, '未收到工单回执')
      return reply.issue.id
    })
  }

  const send = (text: string, files: File[], refs: Attachment[], record: TicketRecordRef | undefined, quoteLabel: string | undefined, post: () => Promise<void>) =>
    write({
      kind: 'talk',
      text,
      files,
      refs,
      ...(record ? { record, quoteLabel } : {}),
    }, post)

  const check = async () => {
    const previous = pendingWrites.get(key)
    const original = previous?.checked?.original ?? previous
    if (!original || original.state === 'checking' || original.state === 'writing' || original.state === 'received') return
    const { operation } = original
    const checking: Pending = { operation, state: 'checking' }
    activeCheck.current = { checking, original }
    save(key, checking)
    try {
      const view = await readSnapshot(conv.id)
      if (pendingWrites.get(key) !== checking) return
      if (!view) {
        save(key, { ...original, state: original.state === 'settled' ? 'settled' : 'unknown', reviewed: undefined,
          message: recheckNotice })
        return
      }
      // No snapshot-based claim: text and attachment names also match older
      // or foreign messages (#953). The refreshed view is only shown to the
      // user, who decides whether to keep editing or resend.
      save(key, { ...checking, checked: { view, original } })
    } catch (err) {
      if (pendingWrites.get(key) === checking) {
        save(key, { ...original, state: original.state === 'settled' ? 'settled' : 'unknown', reviewed: undefined,
          message: `暂时无法核对原会话的${operationLabel(operation)}。${err instanceof Error ? err.message : ''}` })
      }
    } finally {
      if (activeCheck.current?.checking === checking) activeCheck.current = undefined
    }
  }

  const needsCheck = pending && (pending.checked || pending.reviewed && pending.reviewed !== conv)
  return {
    pending: privateBlocked ? undefined : needsCheck
      ? { ...pending, state: 'unknown' as const, message: recheckNotice }
      : pending,
    notice: privateBlocked ? '' : notice,
    liveRound: live?.view === conv ? live.round : undefined,
    running,
    send,
    decide,
    check,
    continueEditing: () => {
      const current = pendingWrites.get(key)
      if (!running && current?.state === 'review' && current.reviewed === conv) save(key)
    },
  }
}
