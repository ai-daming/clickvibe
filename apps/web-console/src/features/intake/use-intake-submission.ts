import { useCallback, useEffect, useRef, useState } from 'react'
import { asApiFailure, redactSecrets, toSingleLine } from '@/lib/api-error'
import { type Input, postInput, postIntake, type Session } from './intake-api'

export type IntakeSend = { input: Input; repo: string } | { input: Input; sessionId: string }

export function useIntakeSubmission(onSaved: (session: Session, input: Input) => void, onConflict: () => void) {
  const [busy, setBusy] = useState(false)
  const [pending, setPending] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const busyRef = useRef(false)
  const pendingRef = useRef<IntakeSend | null>(null)
  const mountedRef = useRef(true)

  useEffect(() => {
    mountedRef.current = true
    return () => {
      mountedRef.current = false
    }
  }, [])

  const run = useCallback(
    async (send: IntakeSend, replay: boolean) => {
      if (busyRef.current) return
      if (!replay && pendingRef.current) {
        setError('An intake submission is already pending. Retry or resolve it first.')
        return
      }
      busyRef.current = true
      setBusy(true)
      setError(null)
      pendingRef.current = send
      setPending(true)
      try {
        const wrapper =
          'repo' in send ? await postIntake(send.repo, send.input) : await postInput(send.sessionId, send.input)
        const session = wrapper.data
        if (!session || typeof session.id !== 'string') {
          // A 2xx whose payload is missing or malformed is ambiguous: the write
          // may have succeeded, so keep pending for explicit retry replay.
          const stage = replay ? 'retry' : 'send'
          const detail = toSingleLine(redactSecrets('malformed success payload'))
          if (mountedRef.current) setError(`intake ${stage} failed: ${detail}`.slice(0, 300))
          return
        }
        pendingRef.current = null
        setPending(false)
        if (mountedRef.current) onSaved(session, send.input)
      } catch (err) {
        const failure = asApiFailure(err)
        // Check retryable-pending before generic conflict: an ambiguous
        // failure (network, 5xx, malformed 5xx) may have actually landed.
        const isRetriable =
          failure.kind === 'network' ||
          (failure.kind === 'server' && (failure.status >= 500 || failure.code === 'idempotency_pending')) ||
          (failure.kind === 'malformed' && failure.status >= 200 && failure.status < 600)
        const isConflict =
          failure.kind === 'server' &&
          (failure.status === 409 || failure.code === 'conflict' || failure.code === 'stale')
        if (isRetriable) {
          // keep pendingRef immutable for explicit retry replay
        } else if (isConflict) {
          pendingRef.current = null
          setPending(false)
          if (mountedRef.current) onConflict()
        } else {
          pendingRef.current = null
          setPending(false)
        }
        const detail = toSingleLine(
          redactSecrets(
            failure.kind === 'network' ? failure.cause : failure.message || `HTTP ${failure.status ?? 401}`,
          ),
        )
        const stage = replay ? 'retry' : 'send'
        if (mountedRef.current) setError(`intake ${stage} failed: ${detail}`.slice(0, 300))
      } finally {
        busyRef.current = false
        if (mountedRef.current) setBusy(false)
      }
    },
    [onSaved, onConflict],
  )

  const send = useCallback((payload: IntakeSend) => run(payload, false), [run])
  const retry = useCallback(() => {
    const last = pendingRef.current
    if (!last) {
      setError('Nothing to retry.')
      return
    }
    return run(last, true)
  }, [run])

  return { send, retry, busy, pending, error }
}
