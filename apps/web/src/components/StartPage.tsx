import { useEffect, useRef, useState } from 'react'
import { ArrowUp, Layers } from 'lucide-react'
import AttachmentEditor, { addDroppedFiles, addPastedFiles, type AttachmentSet } from './AttachmentEditor'
import { ApiError, apiGet, apiTalk } from '../api/client'
import type { ConvView, ProjectStatusView, TalkTurn } from '../api/types'
import { newClientRef } from '../lib/attachments'
import { quoteLabel, type TicketQuote } from './TicketDetail'
import {
  ProjectIdentity,
  projectName,
  projectReadNotices,
  type ProjectReadState,
} from './projectIdentity'

// StartPage is the centered「新建需求」entry: one big composer, a project
// provided by the shared project selector, starter examples and the
// attachment dropzone. Cmd/Ctrl+Enter sends.
interface Props {
  project: string
  info?: ProjectStatusView
  read?: ProjectReadState
  modelEnabled: boolean
  roundTimeoutMs?: number
  onCreated: (turn: TalkTurn) => void
  firstSends?: FirstSends
  /** #953: one removable ticket-record quote riding into the new
   *  conversation's first message (payload `record`). */
  quote?: TicketQuote | null
  onQuoteRemove?: () => void
}

const EXAMPLES = [
  '给登录页加一个「记住我」选项，勾选后 30 天内免登录。',
  '导出报表时支持选择 Excel 或 CSV 格式，并保留当前筛选条件。',
  '移动端首页首屏加载超过 3 秒，请排查并优化到 1.5 秒以内。',
]

export function lastProjectKey(): string {
  return 'cv-workbench-project'
}

export function loadLastProject(): string {
  try {
    return localStorage.getItem(lastProjectKey()) ?? ''
  } catch {
    return ''
  }
}

interface FirstSend {
  // The server echoes this lookup token in the recorded round.
  ref: string
  sending: boolean
  receipt?: TalkTurn
}

export type FirstSends = Map<string, FirstSend>

type Readback =
  | { state: 'unchecked' | 'checking' | 'missing' | 'waiting' }
  | { state: 'error'; message: string }
  | { state: 'found'; turn: TalkTurn; failed?: boolean }

function rejectedWrite(err: unknown): boolean {
  // These statuses reject the request before the first message is recorded.
  // A conflict, timeout or server error may come after it was recorded.
  return err instanceof ApiError && [400, 401, 403, 404, 405, 413, 415].includes(err.status)
}

export default function StartPage(props: Props) {
  const [firstSends] = useState<FirstSends>(() => props.firstSends ?? new Map())
  return <StartComposer key={props.project} {...props} firstSends={firstSends} />
}

function StartComposer({ project, info, read, modelEnabled, roundTimeoutMs, onCreated, firstSends, quote, onQuoteRemove }: Props & { firstSends: FirstSends }) {
  const [text, setText] = useState('')
  const [atts, setAtts] = useState<AttachmentSet>({ files: [], refs: [] })
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const [readback, setReadback] = useState<Readback | null>(() =>
    firstSends.has(project) ? { state: 'unchecked' } : null,
  )
  const mounted = useRef(false)
  const textRef = useRef<HTMLTextAreaElement>(null)
  const name = projectName(project, info)
  const notices = projectReadNotices(project, info, read, 'identity')
  const disabled = busy || !!readback || !modelEnabled

  useEffect(() => {
    mounted.current = true
    textRef.current?.focus({ preventScroll: true })
    return () => { mounted.current = false }
  }, [])

  const checkOriginal = async (send: FirstSend) => {
    setReadback({ state: 'checking' })
    try {
      const result = send.receipt ? null : await apiGet<{ conversations: ConvView[] | null }>('/api/conversations')
      if (!mounted.current) return
      if (send.receipt) {
        setReadback({ state: 'found', turn: send.receipt })
        return
      }
      const match = (result?.conversations ?? []).find(
        (conversation) => conversation.id && conversation.project === project && conversation.round?.ref === send.ref,
      )
      if (match) {
        setReadback({ state: 'found', turn: { conversation_id: match.id, reply: '' }, failed: match.round?.state === 'failed' })
      } else {
        setReadback({ state: send.sending ? 'waiting' : 'missing' })
      }
    } catch (err) {
      if (!mounted.current) return
      setReadback({ state: 'error', message: err instanceof Error ? err.message : '请稍后再核对' })
    }
  }

  const clearOriginal = () => {
    firstSends.delete(project)
    setReadback(null)
    setError(null)
  }

  const submit = async () => {
    if (disabled || firstSends.has(project)) return
    setError(null)
    if (!project) {
      setError('请选择项目')
      return
    }
    const trimmed = text.trim()
    if (!trimmed && !atts.files.length) {
      setError('请输入需求描述或添加附件')
      return
    }
    const send: FirstSend = { ref: newClientRef(), sending: true }
    firstSends.set(project, send)
    setBusy(true)
    let turn: TalkTurn
    try {
      turn = await apiTalk<TalkTurn>(
        {
          conversation_id: '',
          project,
          text: trimmed,
          attachments: [],
          client_ref: send.ref,
          // The quoted record rides only when still present; removing the
          // chip drops the field entirely.
          ...(quote ? { record: quote.ref } : {}),
        },
        atts.files.map((f) => f.file),
        roundTimeoutMs,
      )
      if (!turn?.conversation_id) throw new Error('服务未返回原会话标识')
    } catch (err) {
      send.sending = false
      const rejected = rejectedWrite(err)
      if (!mounted.current) return
      const cause = err instanceof Error ? err.message : '服务未返回发送结果'
      const stage = atts.files.length ? '发送首条消息和附件' : '发送首条消息'
      setBusy(false)
      if (rejected) {
        clearOriginal()
        const hint = err instanceof ApiError && err.status === 413 ? '附件超过服务端接收上限，请调整后再发送。' : cause
        setError(`项目 ${name} 的${stage}失败。${hint}`)
      } else {
        setError(`项目 ${name} 的${stage}结果未确认。${cause}`)
        await checkOriginal(send)
      }
      return
    }
    send.receipt = turn
    send.sending = false
    if (!mounted.current) return
    clearOriginal()
    setBusy(false)
    onCreated(turn)
  }

  return (
    <div className="cv-intro" aria-label="新建需求">
      <div className="cv-mark">
        <Layers />
      </div>
      <h1>在 {name} 新建需求</h1>
      <div className="mb-4">
        <ProjectIdentity project={project} info={info} read={read} variant="start" testId="start-project-identity" />
      </div>
      {read?.loading && !info && (
        <p role="status" className="mb-3 text-xs text-inkMuted">
          正在读取项目资料（/api/status）…
        </p>
      )}
      {notices.length > 0 && (
        <div role="status" className="mb-3 space-y-1 text-xs text-inkMuted">
          {notices.map((notice) => (
            <p key={notice}>{notice}</p>
          ))}
        </div>
      )}
      {!modelEnabled && (
        <div role="alert" className="cv-error">
          需求讨论暂时不可用（模型未启用），已建单会话的开发对话与审批不受影响。
        </div>
      )}
      {quote && (
        <div className="mb-3 flex flex-wrap items-center gap-2 rounded-xl bg-accentSoft px-3 py-2 text-sm ring-1 ring-line" data-testid="start-quote">
          <span>将引用：{quoteLabel(project, quote.ref.issue_id, quote)}</span>
          <button type="button" className="cv-button" data-testid="start-quote-remove" onClick={() => onQuoteRemove?.()}>
            移除引用
          </button>
        </div>
      )}
      <div
        className="cv-composer"
        onDragOver={(e) => e.preventDefault()}
        onDrop={(e) => {
          e.preventDefault()
          if (!disabled) addDroppedFiles(e.dataTransfer.files, atts, setAtts, setError)
        }}
      >
        <textarea
          ref={textRef}
          aria-label="需求描述"
          placeholder="描述需求，可粘贴截图或拖入文件…"
          value={text}
          onChange={(e) => setText(e.target.value)}
          onPaste={(e) => {
            if (!disabled) addPastedFiles(e, atts, setAtts, setError)
          }}
          onKeyDown={(e) => {
            if ((e.metaKey || e.ctrlKey) && e.key === 'Enter') {
              e.preventDefault()
              void submit()
            }
          }}
          rows={5}
          disabled={disabled}
        />
        <div className="cv-toolbar">
          <AttachmentEditor
            compact
            value={atts}
            onChange={setAtts}
            onError={setError}
            disabled={disabled}
          />
          <span className="cv-private">需求讨论 · 私有</span>
          <button
            type="button"
            className="cv-primary"
            aria-label="发送需求，开始讨论"
            onClick={() => void submit()}
            disabled={disabled}
          >
            {busy ? '讨论中…' : '开始讨论'} <ArrowUp size={16} />
          </button>
        </div>
      </div>
      {(error || readback) && (
        <div role="alert" className="cv-error space-y-2 [overflow-wrap:anywhere]">
          {error && <p>{error}</p>}
          {readback?.state === 'unchecked' && <p>项目 {name} 有一条首发消息待核对。</p>}
          {readback?.state === 'checking' && <p>正在核对原会话…</p>}
          {readback?.state === 'waiting' && <p>原请求仍在发送，请稍后再核对。</p>}
          {readback?.state === 'missing' && (
            <p>未找到匹配的原会话，发送结果仍未知。请检查项目 {name} 的会话记录。</p>
          )}
          {readback?.state === 'error' && <p>读取原会话失败。{readback.message}</p>}
          {readback?.state === 'found' && (
            <p>已找到原会话。{readback.failed ? '首轮讨论失败，可在原会话核对已记录的消息和附件。' : '可在原会话查看讨论进度和附件。'}</p>
          )}
          {readback && readback.state !== 'checking' && (
            <div className="flex flex-wrap gap-2">
              {readback.state === 'found' ? (
                <button type="button" className="cv-button" onClick={() => {
                  clearOriginal()
                  onCreated(readback.turn)
                }}>打开原会话</button>
              ) : (
                <button type="button" className="cv-button" onClick={() => {
                  const send = firstSends.get(project)
                  if (send) void checkOriginal(send)
                }}>核对原会话</button>
              )}
              {readback.state === 'missing' && (
                <button type="button" className="cv-button" onClick={clearOriginal}>已核对，允许重新发起</button>
              )}
            </div>
          )}
        </div>
      )}
      <p className="mt-4 text-[13px] text-inkMuted">确认需求后再建单。团队接手后，Lead 会在这里回复你。</p>
      <h2 className="mb-3 mt-8 text-sm font-semibold">试试这些需求</h2>
      <div className="flex flex-wrap gap-2">
        {EXAMPLES.map((ex, i) => (
          <button
            key={ex}
            type="button"
            className="cv-button"
            disabled={disabled}
            title={ex}
            onClick={() => {
              setText((t) => (t ? t + '\n' + ex : ex))
              textRef.current?.focus()
            }}
          >
            {['登录页记住我', '导出报表格式', '优化移动端首屏'][i]}
          </button>
        ))}
      </div>
    </div>
  )
}
