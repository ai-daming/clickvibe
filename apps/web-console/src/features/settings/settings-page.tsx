import { skipToken, useQuery, useQueryClient } from '@tanstack/react-query'
import { type FormEvent, useEffect, useRef, useState } from 'react'
import { type NodeInfo } from '@/api/node'
import { saveNodeCapacity } from '@/api/node-controls'
import { saveRepoConfig } from '@/api/repos'
import { useNodeInfo } from '@/api/use-node-info'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { type ControlSession, isCurrentSession, useControlMutation } from '@/features/node/control-session'
import { knownCapacityKey } from '@/features/node/known-capacity'
import { useSessionStore } from '@/session/store'
import { type CapacityState, capacityEditorOptions, reconcileCapacityState, saveCapacityState } from './capacity-state'
import { type RepoEditorState, readRepoEditor, repoEditorOptions, saveRepoEditor } from './repo-editor-state'

const backends = ['pi', 'codex', 'claude', 'acp']
const panel = 'min-w-0 space-y-3 rounded-lg border bg-card p-4'
const field = 'min-h-10 max-w-full rounded-md border bg-background px-3 text-sm'

export function SettingsPage() {
  const sessionId = useSessionStore((state) => state.sessionId)
  return <SessionSettings key={sessionId} session={{ sessionId }} />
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
  const cache = useQueryClient()
  const { data: state } = useQuery<CapacityState>(capacityEditorOptions(session.sessionId))
  const { data: knownCapacity } = useQuery<number>({
    queryKey: knownCapacityKey(session.sessionId),
    queryFn: skipToken,
    gcTime: Infinity,
    staleTime: Infinity,
  })
  const capacity = node?.draining ? knownCapacity : node?.slots.capacity
  const value = state?.draft ?? String(capacity || '')
  const { busy, start } = useControlMutation(session, ['node-controls'], (capacity: number) =>
    saveNodeCapacity({}, capacity),
  )
  // Locked while the PUT is in flight, a check runs, or an unresolved write
  // outcome awaits readback; a resolved mismatch releases the deliberate save.
  const read = useRef<AbortController | null>(null)
  const [checking, setChecking] = useState(false)
  const locked = Boolean(busy || state?.saving || checking || state?.needsCheck)

  useEffect(
    () => () => {
      read.current?.abort()
      read.current = null
    },
    [],
  )

  function edit(text: string) {
    if (locked || !isCurrentSession(session)) return
    cache.setQueryData<CapacityState>(capacityEditorOptions(session.sessionId).queryKey, (current) => ({
      ...(current ?? {}),
      draft: text,
    }))
  }

  async function save(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    await saveCapacityState(cache, session, value, start)
  }

  async function check() {
    if (busy || state?.saving || checking || read.current || !isCurrentSession(session)) return
    const controller = new AbortController()
    read.current = controller
    setChecking(true)
    try {
      await reconcileCapacityState(cache, session, controller.signal)
    } finally {
      if (read.current === controller) {
        read.current = null
        setChecking(false)
      }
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
            disabled={locked}
            onChange={(event) => edit(event.target.value)}
            aria-describedby={node?.draining ? 'capacity-drain' : undefined}
            data-testid="node-capacity-input"
          />
        </label>
        <div className="flex flex-wrap gap-2">
          <Button type="submit" disabled={locked || !node || !value} data-testid="node-capacity-save">
            {state?.saving ? 'Saving capacity…' : 'Save capacity'}
          </Button>
          {state?.needsCheck && (
            <Button
              type="button"
              variant="outline"
              disabled={busy || state.saving || checking}
              onClick={() => void check()}
              data-testid="node-capacity-check"
            >
              {checking ? 'Checking…' : 'Check effective capacity'}
            </Button>
          )}
        </div>
        {state?.notice && (
          <p
            role={state.notice.error ? 'alert' : 'status'}
            className="wrap-anywhere text-sm"
            data-testid="node-capacity-result"
          >
            {state.notice.text}
          </p>
        )}
        {state?.readback && (
          <p
            role={state.readback.error ? 'alert' : 'status'}
            className="wrap-anywhere text-sm"
            data-testid="node-capacity-readback"
          >
            {state.readback.text}
          </p>
        )}
      </form>
    </section>
  )
}

function RepoEditor({ repo, session }: { repo: string; session: ControlSession }) {
  const { sessionId } = session
  const cache = useQueryClient()
  const options = repoEditorOptions(sessionId, repo)
  const { data: state } = useQuery<RepoEditorState>(options)
  const { draft, notice, refreshError } = state ?? {}
  const result = notice ?? refreshError
  const read = useRef<AbortController | null>(null)
  const [refreshing, setRefreshing] = useState(false)
  const loading = !state || refreshing
  const { busy, start } = useControlMutation(
    session,
    ['repo-config', repo],
    (input: { override: Record<string, unknown>; etag: string }) =>
      saveRepoConfig({ repo }, input.override, input.etag),
  )
  const saving = busy || state?.saving

  useEffect(() => {
    const initial = new AbortController()
    void readRepoEditor(cache, { sessionId }, repo, initial.signal)
    return () => {
      initial.abort()
      read.current?.abort()
      read.current = null
    }
  }, [cache, repo, sessionId])

  async function refresh() {
    if (loading || saving || read.current || !isCurrentSession(session)) return
    const controller = new AbortController()
    read.current = controller
    setRefreshing(true)
    try {
      await readRepoEditor(cache, session, repo, controller.signal, true)
    } finally {
      if (read.current === controller) {
        read.current = null
        setRefreshing(false)
      }
    }
  }

  function edit(text: string) {
    if (read.current || !isCurrentSession(session)) return
    cache.setQueryData<RepoEditorState>(options.queryKey, (current) =>
      current?.draft && !current.saving && !current.draft.conflict
        ? { ...current, draft: { ...current.draft, text } }
        : current,
    )
  }

  async function save(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (!loading && !read.current) await saveRepoEditor(cache, session, repo, start)
  }

  return (
    <form onSubmit={(event) => void save(event)} className="min-w-0 space-y-2">
      {loading && (
        <p role="status" className="text-sm">
          Loading repository configuration…
        </p>
      )}
      {draft && (
        <dl className="grid gap-2 text-sm sm:grid-cols-2" aria-label="Effective branch configuration">
          <div className="min-w-0">
            <dt className="font-medium">Default branch</dt>
            <dd className="wrap-anywhere font-mono text-muted-foreground">{draft.defaultBranch ?? 'Unavailable'}</dd>
          </div>
          <div className="min-w-0">
            <dt className="font-medium">Protected branch rules</dt>
            <dd className="mt-1 text-muted-foreground">
              {draft.protectedBranches?.length ? (
                <ul className="space-y-1">
                  {draft.protectedBranches.map((rule, index) => (
                    <li key={`${index}:${rule}`} className="wrap-anywhere whitespace-pre-wrap font-mono">
                      {rule}
                    </li>
                  ))}
                </ul>
              ) : (
                'No rules reported'
              )}
            </dd>
          </div>
        </dl>
      )}
      {draft && (
        <label className="block space-y-1 text-sm font-medium">
          <span className="block">Hot overrides (JSON)</span>
          <span id="repo-config-help" className="block text-muted-foreground font-normal">
            Omitted fields keep their current values. Set required_label to an empty string to clear it.
          </span>
          <textarea
            value={draft.text}
            onChange={(event) => edit(event.target.value)}
            spellCheck={false}
            aria-describedby="repo-config-help"
            rows={12}
            readOnly={saving || loading || Boolean(draft.conflict)}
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
          disabled={
            saving || loading || !draft || state?.needsRefresh || Boolean(draft.conflict) || draft.text === draft.latest
          }
          data-testid="repo-config-save"
        >
          Save repository configuration
        </Button>
        <Button
          type="button"
          variant="outline"
          disabled={loading || saving}
          onClick={() => void refresh()}
          data-testid="repo-config-refresh"
        >
          Refresh latest configuration
        </Button>
      </div>
      {result && (
        <p role={result.error ? 'alert' : 'status'} className="wrap-anywhere text-sm" data-testid="repo-config-result">
          {result.text}
        </p>
      )}
      {notice && refreshError && (
        <p role="alert" className="wrap-anywhere text-sm" data-testid="repo-config-refresh-error">
          {refreshError.text}
        </p>
      )}
    </form>
  )
}
