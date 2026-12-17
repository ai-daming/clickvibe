import { useQuery, useQueryClient } from '@tanstack/react-query'
import { useEffect, useMemo, useState } from 'react'
import { Link } from 'react-router'
import { Button } from '@/components/ui/button'
import { asApiFailure } from '@/lib/api-error'
import { createIdempotencyKey } from '@/lib/http'
import { subscribeToEvents } from '@/stream/use-event-stream'
import {
  getIntake,
  type Input,
  type InputDecision,
  intakeRefreshInterval,
  isLinkedTaskUpdate,
  listSessionMaterials,
  type MaterialSummary,
  type Session,
} from './intake-api'
import type { ComposerSendOptions } from './intake-composer'
import { IntakeComposer } from './intake-composer'
import { IntakeConversation } from './intake-conversation'
import { actionsBlocked, buildActionInput, buildMessageInput, composerBlocked, type MessageRef } from './intake-inputs'
import { useIntakeSubmission } from './use-intake-submission'

export function IntakeDetail({ id }: { id: string }) {
  const queryClient = useQueryClient()
  const [composerKey, setComposerKey] = useState(0)
  const [quote, setQuote] = useState<MessageRef | null>(null)
  const [correction, setCorrection] = useState<MessageRef | null>(null)
  const [decisions, setDecisions] = useState<InputDecision[]>([])

  const detail = useQuery({
    queryKey: ['intake', id],
    queryFn: ({ signal }) => getIntake(id, signal),
    refetchInterval: (query) => intakeRefreshInterval(query.state.data),
  })

  const session = detail.data
  const waitingIssue = session?.spec_status === 'pending' && !session.spec_enabled ? session.issue_key : undefined
  const messages = Array.isArray(session?.messages) ? session.messages : []

  useEffect(
    () =>
      subscribeToEvents(
        (message) => {
          if (waitingIssue && isLinkedTaskUpdate(message, waitingIssue)) {
            void queryClient.invalidateQueries({ queryKey: ['intake', id] })
          }
        },
        () => {
          queryClient.invalidateQueries({ queryKey: ['intake', id] })
          queryClient.invalidateQueries({ queryKey: ['intake-materials', id] })
        },
      ),
    [id, queryClient, waitingIssue],
  )

  const materialsQuery = useQuery({
    queryKey: ['intake-materials', id, session?.messages?.length, session?.spec_status],
    queryFn: ({ signal }) => listSessionMaterials(id, signal),
    enabled: Boolean(session),
    refetchInterval: intakeRefreshInterval(session),
  })

  const materials = useMemo(() => {
    const map: Record<string, MaterialSummary> = {}
    for (const material of materialsQuery.data ?? []) {
      map[material.id] = material
    }
    return map
  }, [materialsQuery.data])

  const refFor = (messageId: string): MessageRef | null => {
    const index = messages.findIndex((m) => m.id === messageId)
    if (index < 0) return null
    const message = messages[index]
    return { messageId, version: message?.version ?? message?.sequence ?? index + 1 }
  }

  const onSaved = (saved: Session, input: Input) => {
    queryClient.setQueryData<Session>(['intake', id], (prev) => (prev && prev.revision > saved.revision ? prev : saved))
    if (input?.kind === 'message') {
      setQuote(null)
      setCorrection(null)
      setDecisions([])
      setComposerKey((k) => k + 1)
    }
  }

  const onConflict = () => {
    queryClient.invalidateQueries({ queryKey: ['intake', id] })
    queryClient.invalidateQueries({ queryKey: ['intake-materials', id] })
  }

  const { send, retry, pending, busy, error } = useIntakeSubmission(onSaved, onConflict)

  const unresolved = pending || busy

  const onQuote = (messageId: string) => {
    const ref = refFor(messageId)
    if (ref) setQuote(ref)
  }

  const onCorrect = (messageId: string) => {
    const ref = refFor(messageId)
    if (ref) setCorrection(ref)
  }

  const onSelect = (messageId: string) => {
    const ref = refFor(messageId)
    if (!ref) return
    const decision: InputDecision = { subject: '', version: ref.version, source_id: messageId }
    setDecisions((prev) => [...prev.filter((d) => d.source_id !== messageId), decision])
  }

  const onDecisionSubject = (messageId: string, subject: string) => {
    setDecisions((prev) => prev.map((d) => (d.source_id === messageId ? { ...d, subject } : d)))
  }

  const onSend = async (
    text: string,
    attachments: NonNullable<Input['attachments']>,
    options: ComposerSendOptions,
  ): Promise<boolean> => {
    const activeQuote = (options.parentMessageId ? refFor(options.parentMessageId) : quote) ?? undefined
    return send({
      sessionId: id,
      input: buildMessageInput({
        id: options.inputId ?? createIdempotencyKey(),
        text,
        attachments,
        quote: activeQuote,
        correction: correction ?? undefined,
        decisions: decisions.length > 0 ? decisions : undefined,
      }),
    })
  }

  const actionGuard = (kind: string) => {
    if (detail.isFetching || unresolved) return true
    if (kind === 'approve_issue_edit') return false
    return actionsBlocked(session?.status, unresolved)
  }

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
            disabled={detail.isFetching || unresolved}
            materials={materials}
            onAction={(kind, options) => {
              if (actionGuard(kind)) return
              void send({
                sessionId: id,
                input: buildActionInput(session, kind, createIdempotencyKey(), options),
              }).catch(() => {})
            }}
            onQuote={onQuote}
            onCorrect={onCorrect}
            onSelect={onSelect}
          />

          {(correction || decisions.length > 0) && (
            <div className="flex flex-wrap items-center gap-2 rounded border border-border bg-muted px-2 py-1.5 text-xs">
              {correction ? (
                <span className="inline-flex items-center gap-1 rounded bg-background px-1.5 py-0.5">
                  {`更正第${correction.version}版`}
                  <button
                    type="button"
                    aria-label="移除更正"
                    onClick={() => setCorrection(null)}
                    className="rounded border border-border px-1"
                  >
                    移除
                  </button>
                </span>
              ) : null}
              {decisions.map((d) => (
                <span
                  key={d.source_id}
                  className="inline-flex flex-wrap items-center gap-1 rounded bg-background px-1.5 py-0.5"
                >
                  {`选择第${d.version}版`}
                  <input
                    aria-label={`选择主题第${d.version}版`}
                    value={d.subject}
                    placeholder="请输入选择主题"
                    onChange={(event) => onDecisionSubject(d.source_id, event.target.value)}
                    className="w-36 rounded border border-border bg-background px-1 py-0.5"
                  />
                  <button
                    type="button"
                    aria-label={`移除选择第${d.version}版`}
                    onClick={() => setDecisions((prev) => prev.filter((c) => c.source_id !== d.source_id))}
                    className="rounded border border-border px-1"
                  >
                    移除
                  </button>
                </span>
              ))}
            </div>
          )}

          <IntakeComposer
            key={composerKey}
            sessionId={id}
            disabled={
              composerBlocked(session.status, unresolved) || (session.status === 'completed' && !session.spec_status)
            }
            quote={quote}
            onClearQuote={() => setQuote(null)}
            onSend={onSend}
          />

          {detail.isError ? <p className="text-sm text-destructive">{getDiagnostic(detail.error)}</p> : null}

          {materialsQuery.isError ? (
            <div className="flex items-center gap-2">
              <p role="alert" className="text-sm text-destructive">
                材料列表加载失败
              </p>
              <Button variant="outline" onClick={() => materialsQuery.refetch()}>
                重取
              </Button>
            </div>
          ) : null}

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
