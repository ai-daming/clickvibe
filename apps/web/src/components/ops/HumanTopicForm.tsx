import { useEffect, useRef, useState, type FormEvent } from 'react'
import {
  DEFAULT_TOPIC_TTL_HOURS,
  validateTopicDraft,
  type TopicPayload,
} from './boardTopicModel'

function message(error: unknown, fallback: string): string {
  return error instanceof Error ? error.message : fallback
}

// HumanTopicForm creates one project-scoped opening topic (#979). It owns
// the draft, client-side validation, and failure copy; the parent performs
// the admin POST and list refresh and reports a failure by rejecting.
export default function HumanTopicForm({
  projects,
  project,
  onCreate,
}: {
  projects: string[]
  project: string
  onCreate: (payload: TopicPayload) => Promise<void>
}) {
  const hostedProjects = Array.from(new Set(projects))
  const [topicProject, setTopicProject] = useState(() => (projects.includes(project) ? project : ''))
  const [topicText, setTopicText] = useState('')
  const [topicTtl, setTopicTtl] = useState(String(DEFAULT_TOPIC_TTL_HOURS))
  const [topicError, setTopicError] = useState('')
  const [posting, setPosting] = useState(false)
  const touched = useRef(false)
  const mounted = useRef(true)

  useEffect(() => {
    mounted.current = true
    return () => {
      mounted.current = false
    }
  }, [])

  // Follow the shared project filter as the initial selection until the
  // admin explicitly chooses another hosted project.
  useEffect(() => {
    if (!touched.current) {
      setTopicProject(project && projects.includes(project) ? project : '')
    }
  }, [project, projects])

  async function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (posting) return
    setTopicError('')
    const check = validateTopicDraft(
      { project: topicProject, text: topicText, ttl: topicTtl },
      hostedProjects,
    )
    if (!check.ok) {
      setTopicError(check.error)
      return
    }
    setPosting(true)
    try {
      await onCreate(check.payload)
      if (!mounted.current) return
      setTopicText('')
      setTopicTtl(String(DEFAULT_TOPIC_TTL_HOURS))
    } catch (error) {
      if (mounted.current) {
        setTopicError(`发布话题失败：${message(error, '请求失败')}`)
      }
    } finally {
      if (mounted.current) setPosting(false)
    }
  }

  return (
    <form
      aria-label="发起人类话题"
      noValidate
      className="mt-4 space-y-2 rounded-lg border border-line bg-surface p-3"
      onSubmit={submit}
    >
      <div>
        <h3 className="text-sm font-semibold">发起人类话题</h3>
        <p className="mt-1 text-xs text-inkMuted">
          按托管项目发布开放话题，默认 24 小时，最长 48 小时；到期自动退出置顶并保留历史。
        </p>
      </div>
      <div className="flex flex-wrap gap-3">
        <label className="flex min-w-0 flex-col gap-1 text-xs text-inkMuted">
          <span>话题项目</span>
          <select
            aria-label="话题项目"
            value={topicProject}
            onChange={(event) => {
              touched.current = true
              setTopicProject(event.target.value)
              setTopicError('')
            }}
            className="min-w-0 rounded-md border border-line px-2 py-1 text-sm text-ink"
          >
            <option value="">选择托管项目</option>
            {hostedProjects.map((name) => <option key={name} value={name}>{name}</option>)}
          </select>
        </label>
        <label className="flex w-32 flex-col gap-1 text-xs text-inkMuted">
          <span>有效期（小时）</span>
          <input
            type="number"
            step="any"
            aria-label="有效期（小时）"
            value={topicTtl}
            onChange={(event) => {
              setTopicTtl(event.target.value)
              setTopicError('')
            }}
            className="min-w-0 rounded-md border border-line px-2 py-1 text-sm text-ink"
          />
        </label>
      </div>
      <label className="flex flex-col gap-1 text-xs text-inkMuted">
        <span>话题正文</span>
        <textarea
          aria-label="话题正文"
          rows={3}
          value={topicText}
          onChange={(event) => {
            setTopicText(event.target.value)
            setTopicError('')
          }}
          className="min-w-0 rounded-md border border-line px-2 py-1 text-sm text-ink"
        />
      </label>
      <div className="flex flex-wrap items-center gap-2">
        <button type="submit" className="cv-primary" disabled={posting}>
          {posting ? '发布中…' : '发布话题'}
        </button>
        <span className="text-xs text-inkMuted">话题仅作开放讨论，不会唤醒 Team 或改变工单。</span>
      </div>
      {topicError && <p role="alert" className="text-sm text-danger">{topicError}</p>}
    </form>
  )
}
