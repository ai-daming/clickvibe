import { useEffect, useRef, useState } from 'react'
import AttachmentEditor, { addPastedFiles, type AttachmentSet } from './AttachmentEditor'
import { apiPost, apiPostForm } from '../api/client'
import type { TalkTurn } from '../api/types'
import { newClientRef } from '../lib/attachments'

// StartPage is the centered「新建需求」entry: one big composer, a project
// selector that remembers the last choice, starter examples and the
// attachment dropzone. Cmd/Ctrl+Enter sends.
interface Props {
  projects: string[]
  modelEnabled: boolean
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

export default function StartPage({ projects, modelEnabled, onCreated }: Props) {
  const [text, setText] = useState('')
  const [project, setProject] = useState(() => loadLastProject())
  const [atts, setAtts] = useState<AttachmentSet>({ files: [], refs: [] })
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const textRef = useRef<HTMLTextAreaElement>(null)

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
      let turn: TalkTurn
      if (atts.files.length) {
        const form = new FormData()
        form.append('payload', JSON.stringify(payload))
        for (const f of atts.files) form.append('files', f.file)
        turn = await apiPostForm<TalkTurn>('/api/conversations/talk', form)
      } else {
        turn = await apiPost<TalkTurn>('/api/conversations/talk', payload)
      }
      try {
        localStorage.setItem(lastProjectKey(), project)
      } catch {
        /* storage unavailable: remembering is best-effort */
      }
      onCreated(turn)
    } catch (err) {
      // The typed text and attachments stay untouched on failure.
      setError(err instanceof Error ? err.message : '发送失败，请稍后重试')
    } finally {
      setBusy(false)
    }
  }

  return (
    <div className="mx-auto flex w-full max-w-2xl flex-col items-center gap-4 py-10" aria-label="新建需求">
      <h1 className="text-xl font-semibold">想做什么？</h1>
      <p className="text-sm text-inkMuted">描述你的需求，我会与你确认清楚后创建 Issue 并交给团队开发。</p>
      {!modelEnabled && (
        <div role="alert" className="w-full rounded-lg bg-danger/10 px-3 py-2 text-sm text-danger">
          需求讨论暂时不可用（模型未启用），已建单会话的开发对话与审批不受影响。
        </div>
      )}
      <textarea
        ref={textRef}
        aria-label="需求描述"
        placeholder="用一两句话描述你想完成的事情；可粘贴截图或拖入文件补充上下文"
        value={text}
        onChange={(e) => setText(e.target.value)}
        onPaste={(e) => addPastedFiles(e, atts, setAtts, setError)}
        onKeyDown={(e) => {
          if ((e.metaKey || e.ctrlKey) && e.key === 'Enter') {
            e.preventDefault()
            void submit()
          }
        }}
        rows={6}
        disabled={busy || !modelEnabled}
        className="w-full resize-y rounded-xl border border-line bg-surfaceRaised p-4 text-sm shadow-sm focus:border-accent focus:outline-none"
      />
      <div className="flex w-full flex-wrap items-center gap-3">
        <div className="flex items-center gap-2 text-sm">
          <span className="text-inkMuted">项目</span>
          <select
            aria-label="选择项目"
            value={project}
            disabled={busy || !modelEnabled}
            onChange={(e) => setProject(e.target.value)}
            className="rounded-lg border border-line bg-surfaceRaised px-2 py-1.5 text-sm"
          >
            <option value="">请选择…</option>
            {projects.map((p) => (
              <option key={p} value={p}>
                {p}
              </option>
            ))}
          </select>
        </div>
        <button
          type="button"
          onClick={() => void submit()}
          disabled={busy || !modelEnabled}
          className="ml-auto rounded-lg bg-accent px-4 py-2 text-sm font-medium text-white hover:opacity-90 disabled:opacity-50"
        >
          {busy ? '讨论中…' : '发送（⌘/Ctrl+Enter）'}
        </button>
      </div>
      {error && (
        <div role="alert" className="w-full rounded-lg bg-danger/10 px-3 py-2 text-sm text-danger">
          {error}
        </div>
      )}
      <div className="w-full">
        <AttachmentEditor value={atts} onChange={setAtts} onError={setError} disabled={busy || !modelEnabled} />
      </div>
      <div className="w-full space-y-1 text-sm">
        <p className="text-xs text-inkMuted">可以这样描述：</p>
        {EXAMPLES.map((ex) => (
          <button
            key={ex}
            type="button"
            disabled={busy || !modelEnabled}
            onClick={() => setText((t) => (t ? t + '\n' : '') + ex)}
            className="block w-full rounded-lg bg-surfaceRaised px-3 py-2 text-left text-inkMuted ring-1 ring-line hover:text-ink"
          >
            {ex}
          </button>
        ))}
      </div>
    </div>
  )
}
