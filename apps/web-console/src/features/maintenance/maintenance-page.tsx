import { useQuery } from '@tanstack/react-query'
import { type FormEvent, useEffect, useRef, useState } from 'react'
import { Link } from 'react-router'
import { useNodeInfo } from '@/api/use-node-info'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { controlFailure, isCurrentSession } from '@/features/node/control-session'
import { asApiFailure, describeControlFailure, isRetryable } from '@/lib/api-error'
import { useSessionStore } from '@/session/store'
import { clearCreation, retryCreation, startCreation, useCreation } from './creation-state'
import { type Draft, listPlaybooks, previewContract, serializeRequest } from './maintenance-api'

const panel = 'min-w-0 space-y-3 rounded-lg border bg-card p-4'
const field = 'w-full min-w-0 min-h-10 rounded-md border bg-background px-3 text-sm'
const label = 'grid min-w-0 gap-1.5 text-sm font-medium'

function PendingCreationExit({ onExit }: { onExit: () => void }) {
  const [confirmed, setConfirmed] = useState(false)

  return (
    <div className="space-y-2 border-t pt-3 text-sm">
      <p id="maintenance-pending-exit">
        Before starting a new preview, confirm the previous attempt has stopped and check its outcome on GitHub. An
        absent issue does not establish that the attempt has stopped. Starting a new preview clears this tab’s saved
        request.
      </p>
      <label className="flex min-h-10 items-center gap-2">
        <input
          type="checkbox"
          className="size-4 shrink-0"
          aria-describedby="maintenance-pending-exit"
          checked={confirmed}
          onChange={(event) => setConfirmed(event.target.checked)}
        />
        I confirmed the previous attempt stopped and checked its outcome on GitHub.
      </label>
      <Button variant="outline" className="min-h-10" disabled={!confirmed} onClick={onExit}>
        Start a new preview
      </Button>
    </div>
  )
}

export function MaintenancePage() {
  const sessionId = useSessionStore((state) => state.sessionId)
  return <MaintenanceForm key={sessionId} sessionId={sessionId} />
}

function MaintenanceForm({ sessionId }: { sessionId: number }) {
  const node = useNodeInfo()
  const repos = node.data?.repos ?? []
  const catalog = useQuery({
    queryKey: ['maintenance-playbooks', sessionId],
    queryFn: async ({ signal }) => {
      try {
        return await listPlaybooks(signal)
      } catch (cause) {
        if (signal.aborted) throw cause
        throw controlFailure(cause, { sessionId })
      }
    },
    retry: false,
    refetchOnWindowFocus: false,
    refetchOnReconnect: false,
  })
  const playbooks = catalog.data ?? []
  const creation = useCreation()
  const [repo, setRepo] = useState('')
  const [preset, setPreset] = useState('')
  const [scope, setScope] = useState('')
  const [nonGoals, setNonGoals] = useState('')
  const [constraints, setConstraints] = useState('')
  const [preview, setPreview] = useState<{ draft: Draft; body: string }>()
  const [previewFailure, setPreviewFailure] = useState('')
  const [previewing, setPreviewing] = useState(false)
  const pendingPreview = useRef<AbortController | null>(null)
  useEffect(() => () => pendingPreview.current?.abort(), [])

  const managedRepo = repos.includes(repo) ? repo : ''
  const selectedPreset = playbooks.some(({ id }) => preset === id) ? preset : ''
  const request = serializeRequest(managedRepo, selectedPreset, scope, nonGoals, constraints)
  const currentPreview = preview && request === preview.body ? preview : undefined

  function edit(setValue: (value: string) => void, value: string) {
    pendingPreview.current?.abort()
    pendingPreview.current = null
    setPreviewing(false)
    setPreview(undefined)
    setPreviewFailure('')
    setValue(value)
  }

  async function previewIssue(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (!request || creation || pendingPreview.current) return
    const controller = new AbortController()
    pendingPreview.current = controller
    setPreviewing(true)
    setPreview(undefined)
    setPreviewFailure('')
    try {
      const draft = await previewContract(request, controller.signal)
      if (!controller.signal.aborted) setPreview({ draft, body: request })
    } catch (cause) {
      if (!controller.signal.aborted) {
        const failure = controlFailure(cause, { sessionId })
        const status = 'status' in failure ? failure.status : undefined
        const guidance =
          status === 403
            ? 'Open the console at the daemon’s same-origin URL.'
            : status === 400 || status === 413
              ? 'Correct the form and preview again.'
              : status === 404
                ? 'Select a managed repository and preview again.'
                : ''
        setPreviewFailure(describeControlFailure('Preview Contract', failure, guidance))
      }
    } finally {
      if (pendingPreview.current === controller) {
        pendingPreview.current = null
        setPreviewing(false)
      }
    }
  }

  async function submitCreation(start: () => ReturnType<typeof retryCreation>) {
    if (!isCurrentSession({ sessionId })) return
    const failure = await start()
    if (failure?.kind === 'unauthorized') controlFailure(failure, { sessionId })
  }

  function newPreview(checked = false) {
    setPreview(undefined)
    clearCreation(checked)
  }

  return (
    <div className="mx-auto w-full min-w-0 max-w-4xl space-y-4 p-4 sm:p-6">
      <h1 className="text-lg font-semibold">Maintenance Playbooks</h1>
      <section aria-labelledby="maintenance-catalog" className={panel}>
        <h2 id="maintenance-catalog" className="font-semibold">
          Playbook catalog
        </h2>
        {catalog.isPending && <p role="status">Loading playbooks…</p>}
        {catalog.error && (
          <>
            <p role="alert" className="wrap-anywhere text-sm">
              {describeControlFailure('Load playbook catalog', asApiFailure(catalog.error))}
            </p>
            {isRetryable(asApiFailure(catalog.error)) && (
              <Button variant="outline" disabled={catalog.isFetching} onClick={() => void catalog.refetch()}>
                Reload catalog
              </Button>
            )}
          </>
        )}
        <ul className="grid gap-3 sm:grid-cols-2">
          {playbooks.map(({ id, title, description }) => (
            <li key={id} className="min-w-0 rounded-md border p-3">
              <h3 className="text-sm font-medium">{title}</h3>
              <p className="text-xs text-muted-foreground">{id}</p>
              <p className="mt-1 text-sm text-muted-foreground">{description}</p>
            </li>
          ))}
        </ul>
      </section>
      {creation ? (
        <section aria-labelledby="maintenance-result" className={panel}>
          <h2 id="maintenance-result" className="font-semibold">
            Create Maintenance Issue
          </h2>
          <p className="wrap-anywhere text-sm">
            {creation.repo} · {creation.scope}
          </p>
          {creation.kind === 'sending' ? (
            <p role="status">Creating maintenance issue…</p>
          ) : creation.kind === 'success' ? (
            <>
              <p role="status" className="wrap-anywhere">
                Created{' '}
                <a className="text-primary underline" href={creation.issue.issue_url}>
                  #{creation.issue.issue_number}
                </a>{' '}
                {creation.issue.title}
              </p>
              {creation.issue.scan_warning && (
                <p role="alert" className="wrap-anywhere text-sm">
                  {creation.issue.scan_warning}
                </p>
              )}
              {creation.unconfirmed && (
                <p role="alert">
                  GitHub confirmed creation. The daemon could not confirm that the result was saved to its journal.
                </p>
              )}
              <div className="flex flex-wrap items-center gap-3">
                <Link className="text-primary underline" to="/tasks">
                  Tasks
                </Link>
                <Button variant="outline" onClick={() => newPreview()}>
                  Start a new preview
                </Button>
              </div>
            </>
          ) : (
            <>
              <p role="alert" className="wrap-anywhere text-sm">
                {creation.diagnostic}
              </p>
              <p className="text-sm">{creation.guidance}</p>
              <div className="flex flex-wrap gap-3">
                {creation.retry && (
                  <Button onClick={() => void submitCreation(retryCreation)}>Retry same creation</Button>
                )}
                {creation.uncertain && (
                  <>
                    <a
                      className="text-primary underline"
                      href={`https://github.com/${creation.repo}/issues`}
                      target="_blank"
                      rel="noreferrer"
                    >
                      Check GitHub issues
                    </a>
                    {creation.reset === 'checked' && !creation.retry && (
                      <Button variant="outline" onClick={() => newPreview(true)}>
                        I checked GitHub. Start a new preview
                      </Button>
                    )}
                  </>
                )}
                {creation.reset === 'edit' && (
                  <Button variant="outline" onClick={() => newPreview()}>
                    Edit and preview again
                  </Button>
                )}
              </div>
              {creation.reset === 'checked' && creation.retry && (
                <PendingCreationExit onExit={() => newPreview(true)} />
              )}
            </>
          )}
        </section>
      ) : (
        <form className={panel} onSubmit={(event) => void previewIssue(event)}>
          <div className="grid gap-3 sm:grid-cols-2">
            <label className={label}>
              Managed repository
              <select
                required
                className={field}
                value={managedRepo}
                onChange={(event) => edit(setRepo, event.target.value)}
              >
                <option value="">Select a repository</option>
                {repos.map((name) => (
                  <option key={name} value={name}>
                    {name}
                  </option>
                ))}
              </select>
            </label>
            <label className={label}>
              Playbook preset
              <select
                required
                className={field}
                value={selectedPreset}
                onChange={(event) => edit(setPreset, event.target.value)}
              >
                <option value="">Select a playbook</option>
                {playbooks.map(({ id, title }) => (
                  <option key={id} value={id}>
                    {title}
                  </option>
                ))}
              </select>
            </label>
          </div>
          {node.error && (
            <p role="alert" className="wrap-anywhere text-sm">
              {describeControlFailure('Load managed repositories', asApiFailure(node.error))}
            </p>
          )}
          {node.data && !repos.length && <p className="text-sm text-muted-foreground">No managed repositories.</p>}
          <label className={label} htmlFor="maintenance-target-scope">
            Target scope
            <Input
              id="maintenance-target-scope"
              required
              className="min-h-10"
              value={scope}
              onChange={(event) => edit(setScope, event.target.value)}
            />
          </label>
          <div className="grid gap-3 sm:grid-cols-2">
            <label className={label}>
              Non-goals (optional, one per line)
              <textarea
                rows={3}
                className={`${field} py-2`}
                value={nonGoals}
                onChange={(event) => edit(setNonGoals, event.target.value)}
              />
            </label>
            <label className={label}>
              Extra constraints (optional, one per line)
              <textarea
                rows={3}
                className={`${field} py-2`}
                value={constraints}
                onChange={(event) => edit(setConstraints, event.target.value)}
              />
            </label>
          </div>
          <Button type="submit" disabled={previewing || !request}>
            {previewing ? 'Previewing…' : 'Preview Contract'}
          </Button>
          {previewFailure && (
            <p role="alert" className="wrap-anywhere text-sm">
              {previewFailure}
            </p>
          )}
        </form>
      )}
      {currentPreview && (!creation || creation.kind !== 'success') && (
        <section aria-labelledby="maintenance-preview" className={panel}>
          <h2 id="maintenance-preview" className="font-semibold">
            Contract preview
          </h2>
          <h3 className="wrap-anywhere text-sm font-medium">{currentPreview.draft.title}</h3>
          <pre className="wrap-anywhere whitespace-pre-wrap rounded-md bg-muted p-3 text-sm">
            {currentPreview.draft.body}
          </pre>
          {!creation && (
            <Button onClick={() => void submitCreation(() => startCreation(currentPreview.body))}>
              Create Maintenance Issue
            </Button>
          )}
        </section>
      )}
    </div>
  )
}
