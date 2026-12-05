import { skipToken, useQuery, useQueryClient } from '@tanstack/react-query'
import { type FormEvent, useEffect, useRef, useState } from 'react'
import { NODE_INFO_KEY, type NodeInfo } from '@/api/node'
import { saveNodeCapacity } from '@/api/node-controls'
import { fetchRepoConfig, saveRepoConfig } from '@/api/repos'
import { useNodeInfo } from '@/api/use-node-info'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import {
  type ControlSession,
  controlFailure,
  isCurrentSession,
  refreshNodeInfo,
  useControlMutation,
} from '@/features/node/control-session'
import { knownCapacityKey } from '@/features/node/known-capacity'
import { asApiFailure, describeControlFailure, isUncertainWrite } from '@/lib/api-error'
import { useSessionStore } from '@/session/store'
import { loadRepoDraft, type RepoDraft, repoSaveFailure, repoSaveRequest } from './repo-draft'

const backends = ['pi', 'codex', 'claude', 'acp']
const panel = 'min-w-0 space-y-3 rounded-lg border bg-card p-4'
const field = 'min-h-10 max-w-full rounded-md border bg-background px-3 text-sm'

export function SettingsPage() {
  const sessionId = useSessionStore((state) => state.sessionId)
  const token = useSessionStore((state) => state.token)
  return <SessionSettings key={sessionId} session={{ sessionId, token }} />
}

function SessionSettings({ session }: { session: ControlSession }) {
  const node = useNodeInfo()
  const [selected, setSelected] = useState('')
  const repos = node.data?.repos ?? []
  const repo = repos.includes(selected) ? selected : repos[0]
  return (
    <div className="mx-auto w-full min-w-0 max-w-4xl space-y-4 p-4 sm:p-6" data-testid="settings-page">
      <h1 className="text-lg font-semibold">Settings</h1>
      <CapacitySettings session={session} node={node.data} />
      <section aria-labelledby="backend-heading" className={panel}>
        <h2 id="backend-heading" className="font-semibold">
          Backend availability
        </h2>
        <dl className="grid grid-cols-2 gap-3 sm:grid-cols-4">
          {backends.map((backend) => (
            <div key={backend}>
              <dt className="font-mono text-sm">{backend}</dt>
              <dd className="text-sm text-muted-foreground" data-testid={`backend-${backend}`}>
                {!node.data ? 'Unknown' : node.data.backends[backend] ? 'Available' : 'Unavailable'}
              </dd>
            </div>
          ))}
        </dl>
      </section>
      <section aria-labelledby="repo-settings-heading" className={panel}>
        <h2 id="repo-settings-heading" className="font-semibold">
          Repository hot overrides
        </h2>
        {repo ? (
          <>
            <label className="block max-w-full space-y-1 text-sm font-medium">
              <span className="block">Repository</span>
              <select
                className={field}
                value={repo}
                onChange={(event) => setSelected(event.target.value)}
                data-testid="settings-repo"
              >
                {repos.map((name) => (
                  <option key={name}>{name}</option>
                ))}
              </select>
            </label>
            <RepoEditor key={repo} repo={repo} session={session} />
          </>
        ) : (
          <p className="text-sm text-muted-foreground">
            {node.data ? 'No managed repositories.' : 'Repository list unavailable.'}
          </p>
        )}
      </section>
    </div>
  )
}

function CapacitySettings({ session, node }: { session: ControlSession; node: NodeInfo | undefined }) {
  const [draft, setDraft] = useState<string | undefined>()
  const [notice, setNotice] = useState<{ error: boolean; text: string } | undefined>()
  const cache = useQueryClient()
  const key = knownCapacityKey(session.sessionId)
  const { data: knownCapacity } = useQuery<number>({
    queryKey: key,
    queryFn: skipToken,
    gcTime: Infinity,
    staleTime: Infinity,
  })
  const capacity = node?.draining ? knownCapacity : node?.slots.capacity
  const value = draft ?? String(capacity || '')
  const { busy, start } = useControlMutation(session, ['node-controls'], (token, capacity: number) =>
    saveNodeCapacity({ token }, capacity),
  )

  async function save(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    const proposed = Number(value)
    if (!Number.isSafeInteger(proposed) || proposed <= 0) {
      setNotice({ error: true, text: 'Enter a positive whole number for maximum concurrent tasks.' })
      return
    }
    const pending = start(proposed)
    if (!pending) return
    setNotice(undefined)
    try {
      const result = await pending
      if (!isCurrentSession(session)) return
      cache.setQueryData(key, result.max_concurrent_tasks)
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
      setDraft(undefined)
      setNotice({ error: false, text: 'Node capacity saved.' })
      void refreshNodeInfo(cache, session)
    } catch (cause) {
      if (!isCurrentSession(session)) return
      const failure = asApiFailure(cause, session.token ?? '')
      const uncertain = isUncertainWrite(failure)
      if (uncertain) void refreshNodeInfo(cache, session)
      setNotice({
        error: true,
        text: describeControlFailure(
          'Save node capacity',
          failure,
          uncertain ? 'Check node capacity before trying again.' : '',
        ),
      })
    }
  }

  return (
    <section aria-labelledby="capacity-heading" className={panel}>
      <h2 id="capacity-heading" className="font-semibold">
        Node capacity
      </h2>
      {node?.draining && (
        <p id="capacity-drain" className="text-sm text-muted-foreground" data-testid="capacity-drain-hint">
          Effective capacity is 0 while draining.{' '}
          {knownCapacity === undefined
            ? 'The configured limit is unavailable. Enter a positive limit to use after undraining.'
            : `Last known configured limit: ${knownCapacity}. A new limit takes effect after undraining.`}
        </p>
      )}
      <form onSubmit={(event) => void save(event)} className="space-y-2">
        <label htmlFor="node-capacity" className="block max-w-60 space-y-1 text-sm font-medium">
          <span className="block">Maximum concurrent tasks</span>
          <Input
            id="node-capacity"
            type="number"
            min={1}
            step={1}
            required
            value={value}
            disabled={busy}
            onChange={(event) => setDraft(event.target.value)}
            aria-describedby={node?.draining ? 'capacity-drain' : undefined}
            data-testid="node-capacity-input"
          />
        </label>
        <Button type="submit" disabled={busy || !node || !value} data-testid="node-capacity-save">
          Save capacity
        </Button>
        {notice && (
          <p
            role={notice.error ? 'alert' : 'status'}
            className="wrap-anywhere text-sm"
            data-testid="node-capacity-result"
          >
            {notice.text}
          </p>
        )}
      </form>
    </section>
  )
}

function RepoEditor({ repo, session }: { repo: string; session: ControlSession }) {
  const { sessionId, token } = session
  const [draft, setDraft] = useState<RepoDraft>()
  const [loading, setLoading] = useState(true)
  const [notice, setNotice] = useState<{ error: boolean; text: string }>()
  const [readAttempt, setReadAttempt] = useState(0)
  const editor = useRef<AbortSignal | null>(null)
  const { busy, start } = useControlMutation(
    session,
    ['repo-config', repo],
    (token, input: { override: Record<string, unknown>; etag: string }) =>
      saveRepoConfig({ repo, token }, input.override, input.etag),
  )

  useEffect(() => {
    if (token === null) return
    const controller = new AbortController()
    const { signal } = controller
    editor.current = signal
    const session = { sessionId, token }
    void fetchRepoConfig({ repo, token, signal }).then(
      (result) => {
        if (signal.aborted || !isCurrentSession(session)) return
        setDraft((previous) => loadRepoDraft(result, previous))
        setNotice(readAttempt === 0 ? undefined : { error: false, text: 'Latest configuration loaded.' })
        setLoading(false)
      },
      (cause: unknown) => {
        if (signal.aborted || !isCurrentSession(session)) return
        const failure = controlFailure(cause, session)
        if (!isCurrentSession(session)) return
        setNotice({ error: true, text: describeControlFailure('Load repository configuration', failure) })
        setLoading(false)
      },
    )
    return () => controller.abort()
  }, [readAttempt, repo, sessionId, token])

  function refresh() {
    if (loading || busy || !isCurrentSession(session)) return
    setLoading(true)
    setNotice(undefined)
    setReadAttempt((attempt) => attempt + 1)
  }

  async function save(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (!draft || loading) return
    const active = editor.current
    let request: ReturnType<typeof repoSaveRequest>
    try {
      request = repoSaveRequest(draft)
    } catch (cause) {
      setNotice({ error: true, text: cause instanceof Error ? cause.message : 'The repository override is invalid.' })
      return
    }
    if (!request) return
    const pending = start(request)
    if (!pending) return
    setNotice(undefined)
    try {
      const result = await pending
      if (!isCurrentSession(session) || active?.aborted) return
      setDraft({ ...loadRepoDraft(result), previous: draft.previous })
      setNotice({ error: false, text: 'Repository configuration saved.' })
    } catch (cause) {
      if (!isCurrentSession(session) || active?.aborted) return
      const failure = asApiFailure(cause, token ?? '')
      const detail = describeControlFailure(
        'Save repository configuration',
        failure,
        isUncertainWrite(failure) ? 'Refresh latest configuration to check the saved state.' : '',
      )
      const status = 'status' in failure ? failure.status : undefined
      const next = repoSaveFailure(draft, status, detail)
      setDraft(next)
      if (!next.conflict) setNotice({ error: true, text: detail })
    }
  }

  return (
    <form onSubmit={(event) => void save(event)} className="min-w-0 space-y-2">
      {loading && (
        <p role="status" className="text-sm">
          Loading repository configuration…
        </p>
      )}
      {draft && (
        <label className="block space-y-1 text-sm font-medium">
          <span className="block">Hot overrides (JSON)</span>
          <span id="repo-config-help" className="block text-muted-foreground font-normal">
            Omitted fields keep their current values. Set required_label to an empty string to clear it.
          </span>
          <textarea
            value={draft.text}
            onChange={(event) => setDraft({ ...draft, text: event.target.value })}
            spellCheck={false}
            aria-describedby="repo-config-help"
            rows={12}
            readOnly={busy || loading || Boolean(draft.conflict)}
            className="block w-full min-w-0 resize-y rounded-md border bg-background p-3 font-mono text-sm"
            data-testid="repo-config-editor"
          />
        </label>
      )}
      {draft?.conflict && (
        <p
          role="alert"
          className="wrap-anywhere text-sm font-medium text-red-700 dark:text-red-400"
          data-testid="repo-config-conflict"
        >
          Configuration was updated externally. {draft.conflict} Refresh latest configuration to compare it with your
          draft.
        </p>
      )}
      {draft?.previous !== undefined && (
        <details className="rounded-md border p-2" data-testid="repo-config-previous-draft">
          <summary className="min-h-10 cursor-pointer py-2 text-sm font-medium">Previous draft</summary>
          <p className="mb-2 text-sm text-muted-foreground">
            Copy only the intended changes into the latest configuration before saving.
          </p>
          <pre className="whitespace-pre-wrap wrap-anywhere text-xs">{draft.previous}</pre>
        </details>
      )}
      <div className="flex flex-wrap gap-2">
        <Button
          type="submit"
          disabled={busy || loading || !draft || Boolean(draft.conflict) || draft.text === draft.latest}
          data-testid="repo-config-save"
        >
          Save repository configuration
        </Button>
        <Button
          type="button"
          variant="outline"
          disabled={loading || busy}
          onClick={refresh}
          data-testid="repo-config-refresh"
        >
          Refresh latest configuration
        </Button>
      </div>
      {notice && (
        <p role={notice.error ? 'alert' : 'status'} className="wrap-anywhere text-sm" data-testid="repo-config-result">
          {notice.text}
        </p>
      )}
    </form>
  )
}
