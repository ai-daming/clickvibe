import { useEffect, useState, useSyncExternalStore } from 'react'
import { ApiError, apiGet, apiPost, discussionTimeout } from '../api/client'
import type { Attachment, ConfirmResult, ConvView, DraftView, TalkTurn } from '../api/types'
import { normalizeConvView } from '../lib/derive'
import { outcomeUnknown } from '../lib/writeintent'

type Decision =
  | { kind: 'confirm'; version: number; ack: string[]; reuse?: string; draftKey: string }
  | { kind: 'start'; round: string }
type Talk = { kind: 'talk'; text: string; files: File[]; refs: Attachment[] }
type Operation = Decision | Talk
type Pending = {
  operation: Operation
  state: 'writing' | 'unknown' | 'checking' | 'retry' | 'review' | 'received' | 'settled' | 'updated'
  conflict?: boolean
  message?: string
}

// Workspace unmounts the pane on navigation. Keep unresolved writes in this
// browser tab, keyed by the original project and private conversation.
const pendingWrites = new Map<string, Pending>()
const listeners = new Set<() => void>()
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

export function pendingTalk(conv: ConvView) {
  const pending = pendingWrites.get(conversationKey(conv))
  return pending?.operation.kind === 'talk' && pending.state !== 'received' ? pending.operation : undefined
}

export function pendingDraft(conv: ConvView) {
  if (conv.issue_id) return null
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

export function useIntakeOperation(conv: ConvView, roundTimeoutMs: number | undefined, onRefresh: () => void, onTalkReceipt: () => void) {
  const key = conversationKey(conv)
  const pending = useSyncExternalStore(subscribe, () => pendingWrites.get(key))
  const [notice, setNotice] = useState('')
  const [liveRound, setLiveRound] = useState<ConvView['round']>()
  const running = !conv.issue_id && conv.round?.state === 'running'
  const writing = pending?.state === 'writing' && !(pending.operation.kind === 'confirm' && pending.operation.reuse)
  const path = `/api/conversations/${encodeURIComponent(conv.id)}`
  const read = async () => {
    const view = await apiGet<ConvView>(path)
    if (view?.id !== conv.id || view.project !== conv.project) throw new Error('原会话与当前项目不匹配')
    return normalizeConvView(view)
  }

  useEffect(() => {
    if (!pending) return
    const operation = pending.operation
    if (pending.state === 'received') {
      // Only the matching POST receipt settles a talk. A binding found by GET
      // can stop private writes but says nothing about this message and files.
      onTalkReceipt()
      save(key)
    } else if (conv.issue_id) {
      save(key)
    } else if (operation.kind !== 'talk' && !stillCurrent(operation, conv) &&
      (pending.state === 'updated' || pending.state === 'retry' || pending.state === 'settled' && operation.kind === 'start')) {
      save(key)
      setNotice('原会话的草稿或开工授权已更新，请重新核对。')
    }
  }, [conv, key, onTalkReceipt, pending])

  useEffect(() => {
    setLiveRound(undefined)
    if (conv.issue_id || (!running && !writing)) return
    let stopped = false
    let reading = false
    const timer = window.setInterval(async () => {
      if (stopped || reading || document.hidden) return
      reading = true
      try {
        const view = await apiGet<ConvView>(path)
        if (stopped || view?.id !== conv.id || view.project !== conv.project) return
        setLiveRound(view.round)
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
  }, [conv.id, conv.issue_id, conv.project, onRefresh, path, running, writing])

  async function write(operation: Operation, post: () => Promise<string | void>) {
    const existing = pendingWrites.get(key)
    if (existing && (existing.state !== 'retry' || existing.operation !== operation)) return false
    save(key, { operation, state: 'writing', message: `正在${operationLabel(operation)}…` })
    setNotice('')
    try {
      const receipt = await post()
      if (operation.kind === 'talk') save(key, { operation, state: 'received' })
      else save(key, { operation, state: 'settled', message: receipt
        ? `已收到 Issue #${receipt} 的回执，正在更新原会话。`
        : '操作已受理，正在更新原会话。' })
      onRefresh()
      return true
    } catch (err) {
      // The connector can cancel its wait after it has persisted a queued talk.
      const unknown = outcomeUnknown(err) || operation.kind === 'talk' && err instanceof ApiError && err.status === 499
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
        if (turn?.conversation_id !== conv.id) throw new Error('未收到原会话回执')
        return turn.item?.issue.id
      }
      const reply = await apiPost<ConfirmResult>('/api/conversations/confirm', {
        conversation_id: conv.id,
        version: operation.version,
        ack: operation.ack,
        ...(operation.reuse ? { reuse: operation.reuse } : {}),
      }, { timeoutMs: operation.reuse ? undefined : discussionTimeout(roundTimeoutMs) })
      if (!reply?.issue?.id) throw new Error('未收到工单回执')
      return reply.issue.id
    })
  }

  const send = (text: string, files: File[], refs: Attachment[], post: () => Promise<void>) =>
    write({ kind: 'talk', text, files, refs }, post)

  const check = async () => {
    const original = pendingWrites.get(key)
    if (!original || original.state === 'checking' || original.state === 'writing' || original.state === 'received') return
    const { operation } = original
    const checking: Pending = { operation, state: 'checking' }
    save(key, checking)
    try {
      const view = await read()
      if (pendingWrites.get(key) !== checking) return
      const receipt = view.issue_id || (operation.kind === 'confirm' && view.confirms[operation.version]?.issue_id)
      if (receipt) {
        save(key, { operation, state: 'settled', message: `已核实原会话绑定 Issue #${receipt}，正在更新原会话。` })
      } else if (original.state === 'settled') {
        save(key, original)
      } else if (view.round?.state === 'running') {
        save(key, { ...original, state: 'unknown', message: '原会话仍在处理，请稍后核对原操作。' })
      } else if (operation.kind === 'talk') {
        save(key, { operation, state: 'review', message: '无法确认本次消息和材料是否送达。请查看原会话记录，再决定是否继续编辑或发送。' })
      } else if (!stillCurrent(operation, view)) {
        save(key, { operation, state: 'updated', message: '原会话的草稿或开工授权已更新，正在更新会话。' })
      } else if (original.conflict && operation.kind === 'confirm' && operation.reuse) {
        save(key)
        setNotice(`沿用 #${operation.reuse} 未完成。可继续讨论，或重新核对相似工单后确认新建。`)
      } else {
        save(key, { operation, state: 'retry', message: '已核对原会话，暂无确认回执。可重试原操作。' })
      }
      onRefresh()
    } catch (err) {
      if (pendingWrites.get(key) === checking) {
        save(key, { ...original, state: original.state === 'settled' ? 'settled' : 'unknown',
          message: `暂时无法核对原会话的${operationLabel(operation)}。${err instanceof Error ? err.message : ''}` })
      }
    }
  }

  return {
    pending: conv.issue_id ? undefined : pending,
    notice,
    liveRound,
    running,
    send,
    decide,
    check,
    continueEditing: () => {
      if (!running && pendingWrites.get(key)?.state === 'review') save(key)
    },
  }
}
