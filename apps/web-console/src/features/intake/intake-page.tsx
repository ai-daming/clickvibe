import { useQuery, useQueryClient } from '@tanstack/react-query'
import { useEffect, useState } from 'react'
import { Link, useNavigate, useParams } from 'react-router'
import { useNodeInfo } from '@/api/use-node-info'
import { createIdempotencyKey } from '@/lib/http'
import { subscribeToEvents } from '@/stream/use-event-stream'
import type { Input } from './intake-api'
import { getIntakes } from './intake-api'
import type { ComposerSendOptions } from './intake-composer'
import { IntakeComposer } from './intake-composer'
import { IntakeDetail } from './intake-detail'
import { useIntakeSubmission } from './use-intake-submission'

type Attachment = NonNullable<Input['attachments']>

export function IntakePage() {
  const { id } = useParams()
  if (id) return <IntakeDetail key={id} id={id} />
  return <IntakeStart />
}

function IntakeStart() {
  const navigate = useNavigate()
  const queryClient = useQueryClient()
  const { data: node, error: nodeError } = useNodeInfo()
  const repos = node?.repos ?? []
  const [selectedRepo, setRepo] = useState('')
  const repo = repos.includes(selectedRepo) ? selectedRepo : (repos[0] ?? '')

  const intakes = useQuery({
    queryKey: ['intakes'],
    queryFn: ({ signal }) => getIntakes(signal),
  })

  useEffect(
    () =>
      subscribeToEvents(
        () => {},
        () => {
          void queryClient.invalidateQueries({ queryKey: ['intakes'] })
        },
      ),
    [queryClient],
  )

  const { send, retry, pending, busy, error } = useIntakeSubmission(
    (session) => navigate('/intakes/' + encodeURIComponent(session.id)),
    () => {
      void intakes.refetch()
    },
  )

  const onSend = async (text: string, attachments: Attachment, options: ComposerSendOptions): Promise<boolean> => {
    if (!repo) return false
    return send({ repo, input: { id: options.inputId ?? createIdempotencyKey(), kind: 'message', text, attachments } })
  }

  return (
    <div className="mx-auto flex w-full max-w-4xl flex-col gap-4 p-4 sm:p-6">
      <h1 className="text-lg font-semibold text-foreground">提需求</h1>

      <section className="flex flex-col gap-4">
        <label htmlFor="intake-repo" className="text-sm text-muted-foreground">
          仓库
        </label>
        <select
          id="intake-repo"
          value={repo ?? ''}
          disabled={pending || repos.length === 0}
          onChange={(e) => setRepo(e.target.value)}
          className="w-full rounded-md border border-border bg-background px-2 py-1.5 text-sm text-foreground disabled:opacity-50"
        >
          {repos.map((r) => (
            <option key={r} value={r}>
              {r}
            </option>
          ))}
        </select>
        {nodeError && (
          <p role="alert" className="text-sm text-destructive">
            无法加载仓库列表
          </p>
        )}
      </section>

      {error && (
        <div className="flex items-center gap-4" role="alert">
          <p className="text-sm text-destructive">{error}</p>
          {pending && (
            <button
              type="button"
              onClick={retry}
              disabled={busy}
              className="rounded-md border border-border px-2 py-1 text-sm text-primary disabled:opacity-50"
            >
              重试
            </button>
          )}
        </div>
      )}

      <IntakeComposer key={repo} disabled={pending || busy || !repo} repo={repo} onSend={onSend} />

      <section className="flex flex-col gap-4">
        <h2 className="text-lg font-medium text-foreground">历史需求</h2>
        {intakes.isPending && <p className="text-sm text-muted-foreground">加载中…</p>}
        {intakes.isError && (
          <div className="flex items-center gap-2">
            <p role="alert" className="text-sm text-destructive">
              无法加载历史需求
            </p>
            <button
              type="button"
              onClick={() => intakes.refetch()}
              className="rounded-md border border-border px-2 py-1 text-sm text-primary"
            >
              重取
            </button>
          </div>
        )}
        {intakes.data && intakes.data.length === 0 && <p className="text-sm text-muted-foreground">暂无历史需求</p>}
        {intakes.data && intakes.data.length > 0 && (
          <ul className="flex flex-col divide-y divide-border">
            {intakes.data.map((s) => (
              <li key={s.id} className="py-2">
                <Link
                  to={`/intakes/${encodeURIComponent(s.id)}`}
                  className="block truncate text-sm text-primary underline-offset-2 hover:underline"
                >
                  {s.messages?.find((msg) => msg.role === 'user')?.text || s.issue_key || s.repo}
                </Link>
              </li>
            ))}
          </ul>
        )}
      </section>
    </div>
  )
}
