import { skipToken, useQuery } from '@tanstack/react-query'
import { fetchTasks, TASKS_KEY, type TasksCacheData } from '@/api/tasks'
import { beginTasksRead, mergeTasksData } from '@/features/cockpit/event-cache'
import { type ApiFailure, asApiFailure, describeSessionFailure } from '@/lib/api-error'
import { useSessionStore } from '@/session/store'

/** A task read shares the session's cancellation and authentication rules. */
export function createTasksQueryFn(sessionId: number, fetchImpl?: typeof fetch | undefined) {
  return async ({ signal }: { signal: AbortSignal }): Promise<TasksCacheData> => {
    const ticket = beginTasksRead()
    try {
      const snapshot = await fetchTasks(fetchImpl, signal)
      signal.throwIfAborted()
      if (useSessionStore.getState().sessionId !== sessionId) {
        throw new DOMException('The task session changed.', 'AbortError')
      }
      // Marked as a snapshot: the query's structuralSharing (mergeTasksData)
      // folds it with the live cache content at the authoritative commit, so
      // a racing GET cannot regress the cache.
      return {
        tasks: snapshot.tasks,
        cursor: snapshot.streamCursor,
        epoch: ticket.epoch,
        snapshot: true,
        attentions: {},
      }
    } catch (cause: unknown) {
      const session = useSessionStore.getState()
      const failure = asApiFailure(cause)
      if (
        !signal.aborted &&
        failure.kind === 'unauthorized' &&
        session.phase === 'ready' &&
        session.sessionId === sessionId
      ) {
        session.expire(describeSessionFailure(failure))
      }
      throw cause
    }
  }
}

/** Single shared query behind both the Tasks and Attention pages. */
export function useTasks() {
  const ready = useSessionStore((state) => state.phase === 'ready')
  const sessionId = useSessionStore((state) => state.sessionId)
  return useQuery<TasksCacheData, ApiFailure>({
    queryKey: TASKS_KEY,
    queryFn: ready ? createTasksQueryFn(sessionId) : skipToken,
    structuralSharing: (oldData: unknown, newData: unknown): TasksCacheData =>
      mergeTasksData(oldData as TasksCacheData | undefined, newData as TasksCacheData),
  })
}
