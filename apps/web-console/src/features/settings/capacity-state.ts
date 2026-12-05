import { type QueryClient, skipToken } from '@tanstack/react-query'
import { fetchNodeInfo, NODE_INFO_KEY, type NodeInfo } from '@/api/node'
import { saveNodeCapacity } from '@/api/node-controls'
import { type ControlSession, controlFailure, isCurrentSession, refreshNodeInfo } from '@/features/node/control-session'
import { knownCapacityKey } from '@/features/node/known-capacity'
import { describeControlFailure, isUncertainWrite } from '@/lib/api-error'
import { useSessionStore } from '@/session/store'

type Notice = { error: boolean; text: string }

export interface CapacityState {
  /** Raw input text; preserved across navigation and every failure until a save succeeds. */
  draft?: string
  /** True while the single capacity PUT is in flight; the cache entry owns the lock through settlement. */
  saving?: boolean
  /** Write outcome record: an acknowledged success or the bounded, redacted save diagnostic. */
  notice?: Notice
  /** The PUT outcome was ambiguous (5xx/timeout/lost reply): readback gates any further save. */
  needsCheck?: boolean
  /** The value whose commit could not be confirmed; the reconciliation comparison target. */
  requested?: number
  /** Separate feedback from the latest explicit readback, independent of the write outcome. */
  readback?: Notice
}

type StartSave = (capacity: number) => ReturnType<typeof saveNodeCapacity> | undefined

export function capacityEditorOptions(sessionId: number) {
  return {
    queryKey: ['capacity-editor', sessionId],
    // This entry is session state. Only the explicit editor actions can replace it.
    queryFn: skipToken,
    gcTime: Infinity,
    staleTime: Infinity,
  } as const
}

export async function saveCapacityState(cache: QueryClient, session: ControlSession, value: string, start: StartSave) {
  if (!isCurrentSession(session)) return
  const { queryKey } = capacityEditorOptions(session.sessionId)
  const state = cache.getQueryData<CapacityState>(queryKey)
  // One PUT at a time, and none at all while an ambiguous outcome awaits readback:
  // the review must resolve (matching, or a released mismatch) before a new write.
  if (state?.saving || state?.needsCheck) return
  // The cached draft is the source of truth: a fill that landed in the cache
  // before the observer re-rendered must win over the stale rendered value.
  // The parameter is only the fallback when the cache holds no draft.
  const draft = state?.draft !== undefined ? state.draft : value
  const proposed = Number(draft)
  if (!Number.isSafeInteger(proposed) || proposed <= 0) {
    cache.setQueryData<CapacityState>(queryKey, {
      ...(state ?? {}),
      notice: { error: true, text: 'Enter a positive whole number for maximum concurrent tasks.' },
    })
    return
  }

  // Own the lock through settlement, even if the page unmounts or the mutation
  // cache becomes idle first: the PUT keeps exactly one Idempotency-Key and its
  // result is published on the owning session's cache entry.
  cache.setQueryData<CapacityState>(queryKey, { draft, saving: true })
  try {
    const pending = start(proposed)
    if (!pending) {
      if (!isCurrentSession(session)) return
      if (state === undefined) cache.removeQueries({ queryKey })
      else cache.setQueryData<CapacityState>(queryKey, state)
      return
    }
    const result = await pending
    if (!isCurrentSession(session)) return
    cache.setQueryData(knownCapacityKey(session.sessionId), result.max_concurrent_tasks)
    if (useSessionStore.getState().resync === null) {
      cache.setQueryData<NodeInfo>(NODE_INFO_KEY, (current) =>
        current && !current.draining
          ? {
              ...current,
              slots: { ...current.slots, capacity: result.max_concurrent_tasks },
            }
          : current,
      )
    }
    cache.setQueryData<CapacityState>(queryKey, { notice: { error: false, text: 'Node capacity saved.' } })
    void refreshNodeInfo(cache, session)
  } catch (cause) {
    if (!isCurrentSession(session)) return
    const failure = controlFailure(cause, session)
    if (!isCurrentSession(session)) return
    const uncertain = isUncertainWrite(failure)
    if (uncertain) void refreshNodeInfo(cache, session)
    cache.setQueryData<CapacityState>(queryKey, {
      draft,
      notice: {
        error: true,
        text: describeControlFailure('Save node capacity', failure, uncertain ? 'The save outcome is uncertain.' : ''),
      },
      ...(uncertain && { needsCheck: true, requested: proposed }),
    })
  }
}

/**
 * Explicit reconciliation for an ambiguous capacity PUT: `GET /api/v1/node/info`
 * is the only read the daemon exposes (there is no GET node/config). The
 * submitted value is compared only to a fresh, non-draining effective limit —
 * draining masks capacity as zero and hides the configured limit, so it can
 * neither confirm nor refute anything. The write outcome diagnostic is kept
 * independently of the readback feedback.
 */
export async function reconcileCapacityState(cache: QueryClient, session: ControlSession, signal: AbortSignal) {
  if (!isCurrentSession(session) || session.token === null || signal.aborted) return
  const { queryKey } = capacityEditorOptions(session.sessionId)
  const previous = cache.getQueryData<CapacityState>(queryKey)
  const requested = previous?.requested
  if (!previous?.needsCheck || previous.saving || requested === undefined) return
  const canApply = () =>
    !signal.aborted && isCurrentSession(session) && cache.getQueryData<CapacityState>(queryKey) === previous

  try {
    const info = await fetchNodeInfo(session.token, undefined, signal)
    if (!canApply()) return
    if (info.draining) {
      // Keep the block: the observation resolved nothing about the submitted value.
      cache.setQueryData<CapacityState>(queryKey, {
        ...previous,
        readback: {
          error: true,
          text: 'The node is draining, so the effective capacity is 0 and the configured limit is hidden. Check again after undraining.',
        },
      })
      return
    }
    if (info.slots.capacity === requested) {
      // The fresh non-draining snapshot shows the submitted value as the
      // effective capacity: the review resolves without issuing another PUT.
      // This observes the current state; it does not attest that this
      // particular PUT committed.
      cache.setQueryData(knownCapacityKey(session.sessionId), info.slots.capacity)
      if (useSessionStore.getState().resync === null) {
        cache.setQueryData<NodeInfo>(NODE_INFO_KEY, (current) =>
          current && !current.draining
            ? { ...current, slots: { ...current.slots, capacity: info.slots.capacity } }
            : current,
        )
      }
      cache.setQueryData<CapacityState>(queryKey, {
        ...(previous.notice && { notice: previous.notice }),
        readback: {
          error: false,
          text: `The observed effective capacity of ${info.slots.capacity} matches the submitted value.`,
        },
      })
      return
    }
    // Fresh active mismatch: release the save block for a deliberate retry, but
    // keep the draft and the original write diagnostic, and report only what
    // was observed — never a claim about the configured limit or the PUT.
    cache.setQueryData<CapacityState>(queryKey, {
      ...(previous.draft !== undefined && { draft: previous.draft }),
      ...(previous.notice && { notice: previous.notice }),
      readback: {
        error: true,
        text: `The observed effective capacity is ${info.slots.capacity}. You submitted ${requested}. Review the draft before saving again.`,
      },
    })
  } catch (cause) {
    if (!canApply()) return
    const failure = controlFailure(cause, session)
    if (!isCurrentSession(session)) return
    cache.setQueryData<CapacityState>(queryKey, {
      ...previous,
      readback: {
        error: true,
        text: describeControlFailure(
          'Check effective capacity',
          failure,
          'Check again to review the observed effective capacity.',
        ),
      },
    })
  }
}
