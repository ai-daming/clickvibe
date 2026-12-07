import { type QueryClient, skipToken } from '@tanstack/react-query'
import { fetchRepoConfig, type saveRepoConfig } from '@/api/repos'
import { type ControlSession, controlFailure, isCurrentSession } from '@/features/node/control-session'
import { describeControlFailure, isUncertainWrite } from '@/lib/api-error'
import { loadRepoDraft, type RepoDraft, repoSaveFailure, repoSaveRequest } from './repo-draft'

type Notice = { error: boolean; text: string }

export interface RepoEditorState {
  draft?: RepoDraft
  saving?: boolean
  needsRefresh?: boolean
  notice?: Notice
  refreshError?: Notice
}

type StartSave = (
  input: NonNullable<ReturnType<typeof repoSaveRequest>>,
) => ReturnType<typeof saveRepoConfig> | undefined

export function repoEditorOptions(sessionId: number, repo: string) {
  return {
    queryKey: ['repo-editor', sessionId, repo],
    // This entry is session state. Only the explicit editor actions can replace it.
    queryFn: skipToken,
    gcTime: Infinity,
    staleTime: Infinity,
  } as const
}

export async function readRepoEditor(
  cache: QueryClient,
  session: ControlSession,
  repo: string,
  signal: AbortSignal,
  refresh = false,
) {
  if (!isCurrentSession(session) || session.token === null || signal.aborted) return
  const { queryKey } = repoEditorOptions(session.sessionId, repo)
  const previous = cache.getQueryData<RepoEditorState>(queryKey)
  if (previous?.saving || (!refresh && previous)) return
  const canApply = () =>
    !signal.aborted && isCurrentSession(session) && cache.getQueryData<RepoEditorState>(queryKey) === previous

  try {
    const result = await fetchRepoConfig({ repo, token: session.token, signal })
    if (!canApply()) return
    cache.setQueryData<RepoEditorState>(queryKey, {
      draft: loadRepoDraft(result, previous?.draft),
      ...(refresh && { notice: { error: false, text: 'Latest configuration loaded.' } }),
    })
  } catch (cause) {
    if (!canApply()) return
    const failure = controlFailure(cause, session)
    if (!isCurrentSession(session)) return
    const malformed2xx =
      refresh && previous?.draft && failure.kind === 'malformed' && failure.status >= 200 && failure.status < 300
    const error = {
      error: true,
      text: describeControlFailure(
        'Load repository configuration',
        failure,
        malformed2xx ? 'Refresh latest configuration.' : '',
      ),
    }
    cache.setQueryData<RepoEditorState>(
      queryKey,
      previous ? { ...previous, ...(malformed2xx && { needsRefresh: true }), refreshError: error } : { notice: error },
    )
  }
}

export async function saveRepoEditor(cache: QueryClient, session: ControlSession, repo: string, start: StartSave) {
  if (!isCurrentSession(session)) return
  const { queryKey } = repoEditorOptions(session.sessionId, repo)
  const state = cache.getQueryData<RepoEditorState>(queryKey)
  const draft = state?.draft
  if (!draft || state.saving || state.needsRefresh) return

  let request: ReturnType<typeof repoSaveRequest>
  try {
    request = repoSaveRequest(draft)
  } catch (cause) {
    const text = cause instanceof Error ? cause.message : 'The repository override is invalid.'
    cache.setQueryData<RepoEditorState>(queryKey, { draft, notice: { error: true, text } })
    return
  }
  if (!request) return

  // Own the lock through settlement, even if the editor unmounts or the mutation cache becomes idle first.
  cache.setQueryData<RepoEditorState>(queryKey, { draft, saving: true })
  try {
    const pending = start(request)
    if (!pending) {
      if (isCurrentSession(session)) cache.setQueryData(queryKey, state)
      return
    }
    const result = await pending
    if (!isCurrentSession(session)) return
    cache.setQueryData<RepoEditorState>(queryKey, {
      draft: { ...loadRepoDraft(result), previous: draft.previous },
      notice: { error: false, text: 'Repository configuration saved.' },
    })
  } catch (cause) {
    if (!isCurrentSession(session)) return
    const failure = controlFailure(cause, session)
    if (!isCurrentSession(session)) return
    const uncertain = isUncertainWrite(failure)
    const detail = describeControlFailure(
      'Save repository configuration',
      failure,
      uncertain ? 'Refresh latest configuration to check the saved state.' : '',
    )
    const next = repoSaveFailure(draft, 'status' in failure ? failure.status : undefined, detail)
    cache.setQueryData<RepoEditorState>(queryKey, {
      draft: next,
      needsRefresh: uncertain,
      ...(!next.conflict && { notice: { error: true, text: detail } }),
    })
  }
}
