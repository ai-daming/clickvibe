import { useQuery, useQueryClient } from '@tanstack/react-query'
import { useState } from 'react'
import { Link } from 'react-router'
import { Button } from '@/components/ui/button'
import { controlFailure, isCurrentSession, useControlMutation } from '@/features/node/control-session'
import { asApiFailure, describeControlFailure } from '@/lib/api-error'
import { getJson, writeJson } from '@/lib/http'
import { useSessionStore } from '@/session/store'

const endpoint = '/api/v1/worker-recommendations'
const labels = { pending: '待审批', approved: '已转正', declined: '未通过' }
type Status = keyof typeof labels
type Decision = { id: number; status: Exclude<Status, 'pending'> }
type Recommendation = {
  id: number
  identity: string
  name?: string
  task_id: string
  repo: string
  issue: number
  title: string
  reason: string
  created_at: string
}
type Assignment = {
  assignment: string
  issue: number
  title: string
  label: string
  started_at: string
  task_state: string
}

function useRecords<Row>(path: string, offset: number) {
  const sessionId = useSessionStore((state) => state.sessionId)
  return useQuery({
    queryKey: ['worker-recommendations', sessionId, path, offset],
    queryFn: async ({ signal }) => {
      try {
        return await getJson<Row[]>({
          path: `${endpoint}${path}${path.includes('?') ? '&' : '?'}offset=${offset}`,
          signal,
        })
      } catch (cause) {
        if (signal.aborted) throw cause
        throw controlFailure(cause, { sessionId })
      }
    },
  })
}

export function RecommendationsLink() {
  const pending = useRecords<Recommendation>('?status=pending', 0)
  const count = pending.data?.length
  return (
    <Link className="ml-auto text-sm font-medium text-primary hover:underline" to="/worker-recommendations">
      Worker 转正推荐{count ? ` · ${count}${count === 20 ? '+' : ''} 条待审` : ''}
    </Link>
  )
}

function Pages({ offset, setOffset, length }: { offset: number; setOffset: (value: number) => void; length: number }) {
  if (!offset && length < 20) return null
  return (
    <div className="flex items-center justify-between gap-2 text-sm">
      <Button variant="outline" disabled={!offset} onClick={() => setOffset(offset - 20)}>
        上一页
      </Button>
      第 {offset / 20 + 1} 页
      <Button variant="outline" disabled={length < 20} onClick={() => setOffset(offset + 20)}>
        下一页
      </Button>
    </div>
  )
}

function History({ id }: { id: number }) {
  const [offset, setOffset] = useState(0)
  const history = useRecords<Assignment>(`/${id}/history`, offset)
  if (history.error) return <p role="alert">{describeControlFailure('Load history', asApiFailure(history.error))}</p>
  if (!history.data) return <p>正在读取履历…</p>
  return (
    <div className="space-y-2 border-t pt-3 text-sm">
      {history.data.length === 0 && <p>本页没有更多记录。</p>}
      {history.data.map((item) => (
        <div key={item.assignment} className="space-y-1">
          <p>
            #{item.issue} {item.title}
          </p>
          <p className="text-xs text-muted-foreground">
            {new Date(item.started_at).toLocaleDateString()} · {item.label} · {item.task_state}
          </p>
        </div>
      ))}
      <Pages offset={offset} setOffset={setOffset} length={history.data.length} />
    </div>
  )
}

export function WorkerRecommendations() {
  const sessionId = useSessionStore((state) => state.sessionId)
  const cache = useQueryClient()
  const [status, setStatus] = useState<Status>('pending')
  const [offset, setOffset] = useState(0)
  const [expanded, setExpanded] = useState<number | null>(null)
  const [feedback, setFeedback] = useState('')
  const list = useRecords<Recommendation>(`?status=${status}`, offset)
  const decision = useControlMutation({ sessionId }, ['worker-decision'], async (input: Decision) => {
    return writeJson({ method: 'POST', path: `${endpoint}/${input.id}/${input.status}` })
  })
  async function decide(item: Recommendation, action: Decision['status']) {
    const pending = decision.start({ id: item.id, status: action })
    if (!pending) return
    setFeedback('')
    try {
      await pending
      if (!isCurrentSession({ sessionId })) return
      setFeedback(`${item.identity} · ${labels[action]}`)
      setOffset(0)
    } catch (cause) {
      if (!isCurrentSession({ sessionId })) return
      setFeedback(describeControlFailure('Save decision', asApiFailure(cause), '请刷新并核对审批记录。'))
    }
    await cache.invalidateQueries({ queryKey: ['worker-recommendations', sessionId] })
  }
  return (
    <main className="mx-auto w-full max-w-3xl space-y-5 p-4 sm:p-6">
      <Link to="/attention" className="text-sm text-muted-foreground hover:underline">
        ← Attention
      </Link>
      <div className="space-y-1">
        <h1 className="text-xl font-semibold">Worker 转正推荐</h1>
        <p className="text-sm text-muted-foreground">转正后，Worker 下次工作时可以自己取名。不通过不影响后续合作。</p>
      </div>
      <div className="flex flex-wrap items-center gap-2">
        {(Object.keys(labels) as Status[]).map((key) => (
          <Button
            key={key}
            variant={key === status ? 'default' : 'outline'}
            aria-pressed={status === key}
            onClick={() => {
              setOffset(0)
              setStatus(key)
              setFeedback('')
            }}
          >
            {labels[key]}
          </Button>
        ))}
        <Button className="ml-auto" variant="ghost" disabled={list.isFetching} onClick={() => void list.refetch()}>
          刷新
        </Button>
      </div>
      {feedback && (
        <p role="status" className="text-sm">
          {feedback}
        </p>
      )}
      {list.error ? (
        <p role="alert">{describeControlFailure('Load recommendations', asApiFailure(list.error))}</p>
      ) : list.isPending ? (
        <p>正在读取推荐…</p>
      ) : (
        <>
          {list.data.length === 0 && (
            <p className="rounded-lg border border-dashed p-6 text-center text-sm text-muted-foreground">
              本页没有推荐记录。
            </p>
          )}
          {list.data.map((item) => (
            <article key={item.id} className="space-y-3 rounded-lg border bg-card p-4 [overflow-wrap:anywhere]">
              <div className="flex flex-wrap items-baseline justify-between gap-2">
                <h2 className="font-semibold">
                  {item.name ? `${item.name} · ` : ''}
                  {item.identity}
                </h2>
                <time className="text-xs text-muted-foreground" dateTime={item.created_at}>
                  {new Date(item.created_at).toLocaleString()}
                </time>
              </div>
              <Link to={`/tasks/${encodeURIComponent(item.task_id)}`} className="text-sm text-primary hover:underline">
                {item.repo} #{item.issue} · {item.title}
              </Link>
              <p className="whitespace-pre-wrap text-sm leading-6">{item.reason}</p>
              <div className="flex flex-wrap items-center gap-2">
                <Button
                  aria-expanded={expanded === item.id}
                  variant="ghost"
                  className="mr-auto"
                  onClick={() => setExpanded(expanded === item.id ? null : item.id)}
                >
                  {expanded === item.id ? '收起履历' : '查看履历'}
                </Button>
                {status === 'pending' && (
                  <>
                    <Button disabled={decision.busy} variant="outline" onClick={() => void decide(item, 'declined')}>
                      不通过
                    </Button>
                    <Button disabled={decision.busy} onClick={() => void decide(item, 'approved')}>
                      同意转正
                    </Button>
                  </>
                )}
              </div>
              {expanded === item.id && <History id={item.id} />}
            </article>
          ))}
          <Pages offset={offset} setOffset={setOffset} length={list.data.length} />
        </>
      )}
    </main>
  )
}
