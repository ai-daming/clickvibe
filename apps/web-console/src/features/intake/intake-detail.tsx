import { useQuery, useQueryClient } from '@tanstack/react-query'
import { useState } from 'react'
import { Link } from 'react-router'
import { Button } from '@/components/ui/button'
import { asApiFailure } from '@/lib/api-error'
import { createIdempotencyKey } from '@/lib/http'
import { getIntake, type Input, type Session } from './intake-api'
import { IntakeComposer } from './intake-composer'
import { IntakeConversation } from './intake-conversation'
import { useIntakeSubmission } from './use-intake-submission'

const TERMINAL = new Set(['completed', 'cancelled'])

export function IntakeDetail({ id }: { id: string }) {
  const queryClient = useQueryClient()
  const [composerKey, setComposerKey] = useState(0)

  const detail = useQuery({
    queryKey: ['intake', id],
    queryFn: ({ signal }) => getIntake(id, signal),
    refetchInterval: (query) => {
      const status = query.state.data?.status
      return status && !TERMINAL.has(status) ? 2000 : false
    },
  })

  const session = detail.data

  const onSaved = (saved: Session, input: Input) => {
    queryClient.setQueryData<Session>(['intake', id], (prev) => (prev && prev.revision > saved.revision ? prev : saved))
    if (input?.kind === 'message') {
      setComposerKey((k) => k + 1)
    }
  }

  const onConflict = () => {
    queryClient.invalidateQueries({ queryKey: ['intake', id] })
  }

  const { send, retry, pending, busy, error } = useIntakeSubmission(onSaved, onConflict)

  const onSend = async (text: string, attachments: NonNullable<Input['attachments']>) => {
    await send({
      sessionId: id,
      input: { kind: 'message', text, attachments, id: createIdempotencyKey() },
    })
  }

  const terminal = session ? TERMINAL.has(session.status) : false
  const unresolved = pending || busy
  const actionsDisabled = detail.isFetching || unresolved || terminal

  const getDiagnostic = (e: unknown) => {
    const failure = asApiFailure(e)
    return (failure.kind === 'network' ? failure.cause : failure.message || 'Request failed').slice(0, 300)
  }

  return (
    <div className="mx-auto w-full max-w-4xl p-4 flex flex-col gap-4 sm:p-6">
      <div className="flex items-center justify-between">
        <h1 className="text-lg font-semibold">需求会话</h1>
        <Link
          to="/intakes"
          className="inline-flex h-9 items-center rounded-md px-3 text-sm font-medium text-muted-foreground hover:bg-accent hover:text-accent-foreground"
        >
          返回需求列表
        </Link>
      </div>

      {session ? (
        <>
          <IntakeConversation
            session={session}
            disabled={actionsDisabled}
            onAction={(kind) => {
              if (actionsDisabled) return
              void send({
                sessionId: id,
                input: { kind, revision: session.revision, id: createIdempotencyKey() },
              }).catch(() => {})
            }}
          />

          <IntakeComposer
            key={composerKey}
            disabled={terminal || unresolved || session.status === 'write_unknown'}
            onSend={onSend}
          />

          {detail.isError ? <p className="text-sm text-destructive">{getDiagnostic(detail.error)}</p> : null}

          {error ? (
            <div className="flex items-center gap-3">
              <p role="alert" className="text-sm text-destructive">
                {error}
              </p>
              {pending ? (
                <Button variant="outline" onClick={() => retry()} disabled={busy}>
                  Retry
                </Button>
              ) : null}
            </div>
          ) : null}
        </>
      ) : detail.isLoading ? (
        <p className="text-sm text-muted-foreground">Loading…</p>
      ) : detail.isError ? (
        <div className="flex flex-col gap-2">
          <p className="text-sm text-destructive">{getDiagnostic(detail.error)}</p>
          <Button variant="outline" onClick={() => detail.refetch()}>
            Retry
          </Button>
        </div>
      ) : null}
    </div>
  )
}

export default IntakeDetail
