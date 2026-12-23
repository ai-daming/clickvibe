import { useEffect, useRef, useState } from 'react'
import { ArrowUp, Layers } from 'lucide-react'
import AttachmentEditor, { addDroppedFiles, addPastedFiles, type AttachmentSet } from './AttachmentEditor'
import { apiTalk } from '../api/client'
import type { ProjectStatusView, TalkTurn } from '../api/types'
import { newClientRef } from '../lib/attachments'
import {
  ProjectIdentity,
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

export default function StartPage({ project, info, read, modelEnabled, roundTimeoutMs, onCreated }: Props) {
  const [text, setText] = useState('')
  const [atts, setAtts] = useState<AttachmentSet>({ files: [], refs: [] })
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const textRef = useRef<HTMLTextAreaElement>(null)
  const notices = projectReadNotices(project, info, read, 'identity')

  useEffect(() => {
    textRef.current?.focus()
  }, [])

  const submit = async () => {
    if (busy) return
    setError(null)
    if (!project) {
      setError('请选择项目')
      return
    }
    const trimmed = text.trim()
    if (!trimmed && !atts.files.length && !atts.refs.length) {
      setError('请输入需求描述或添加附件')
      return
    }
    for (let i = 0; i < atts.refs.length; i++) {
      const r = atts.refs[i]
      if (!!r.name !== !!r.ref) {
        setError(`第 ${i + 1} 条引用的名称与地址必须同时填写`)
        return
      }
    }
    setBusy(true)
    try {
      const payload = {
        conversation_id: '',
        project,
        text: trimmed,
        attachments: atts.refs.filter((r) => r.name && r.ref),
        client_ref: newClientRef(),
      }
      const turn = await apiTalk<TalkTurn>(
        payload,
        atts.files.map((f) => f.file),
        roundTimeoutMs,
      )
      onCreated(turn)
    } catch (err) {
      // The typed text and attachments stay untouched on failure.
      setError(err instanceof Error ? err.message : '发送失败，请稍后重试')
    } finally {
      setBusy(false)
    }
  }

  return (
    <div className="cv-intro" aria-label="新建需求">
      <div className="cv-mark">
        <Layers />
      </div>
      <h1>在 {project} 新建需求</h1>
      <div
        data-testid="start-project-identity"
        className="mb-4 rounded-lg border border-line bg-surfaceRaised px-3 py-2"
      >
        <ProjectIdentity project={project} info={info} read={read} variant="inline" />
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
      <div
        className="cv-composer"
        onDragOver={(e) => e.preventDefault()}
        onDrop={(e) => {
          e.preventDefault()
          if (!busy && modelEnabled) addDroppedFiles(e.dataTransfer.files, atts, setAtts, setError)
        }}
      >
        <textarea
          ref={textRef}
          aria-label="需求描述"
          placeholder="描述需求，可粘贴截图或拖入文件…"
          value={text}
          onChange={(e) => setText(e.target.value)}
          onPaste={(e) => addPastedFiles(e, atts, setAtts, setError)}
          onKeyDown={(e) => {
            if ((e.metaKey || e.ctrlKey) && e.key === 'Enter') {
              e.preventDefault()
              void submit()
            }
          }}
          rows={5}
          disabled={busy || !modelEnabled}
        />
        <div className="cv-toolbar">
          <AttachmentEditor
            compact
            value={atts}
            onChange={setAtts}
            onError={setError}
            disabled={busy || !modelEnabled}
          />
          <span className="cv-private">
            需求讨论 <small>私有</small>
          </span>
          <button
            type="button"
            className="cv-primary"
            aria-label="发送需求，开始讨论"
            onClick={() => void submit()}
            disabled={busy || !modelEnabled}
          >
            {busy ? '讨论中…' : '开始讨论'} <ArrowUp size={16} />
          </button>
        </div>
      </div>
      {error && (
        <div role="alert" className="cv-error">
          {error}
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
            disabled={busy || !modelEnabled}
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
