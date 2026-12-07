import { createStore, useStore } from 'zustand'
import { type ApiFailure, asApiFailure, describeControlFailure } from '@/lib/api-error'
import { createIdempotencyKey } from '@/lib/http'
import { createIssue, type Issue, parseRequest } from './maintenance-api'

const storageKey = 'clickvibe.maintenance.creation.v1'

interface Intent {
  body: string
  key: string
  repo: string
  scope: string
}

interface Problem {
  kind: 'failure'
  diagnostic: string
  guidance: string
  retry: boolean
  reset: 'edit' | 'checked' | null
  uncertain: boolean
}

type Creation = Intent & ({ kind: 'sending' } | { kind: 'success'; issue: Issue; unconfirmed: boolean } | Problem)

type StorageAccess = Pick<Storage, 'getItem' | 'setItem' | 'removeItem'>

function browserStorage() {
  try {
    return globalThis.sessionStorage
  } catch {
    return undefined
  }
}

function recover(storage?: StorageAccess): Creation | null {
  try {
    const saved = JSON.parse(storage?.getItem(storageKey) ?? 'null') as Creation | null
    if (!saved || typeof saved.body !== 'string' || !/^[A-Za-z0-9._:-]{1,128}$/.test(saved.key)) return null
    const request = parseRequest(saved.body)
    if (!request) return null
    const intent = { body: saved.body, key: saved.key, repo: request.repo, scope: request.target_scope }
    if (saved.kind === 'sending') {
      return {
        ...intent,
        kind: 'failure',
        diagnostic: 'Create Maintenance Issue outcome is unconfirmed. The page closed before it received a result.',
        guidance: recoveryGuidance,
        retry: true,
        reset: null,
        uncertain: true,
      }
    }
    if (saved.kind === 'failure' && typeof saved.diagnostic === 'string' && typeof saved.guidance === 'string') {
      // Older tabs recorded this response using only its recovery guidance.
      if (saved.reset === null && saved.retry && saved.uncertain && saved.guidance === legacyPendingGuidance) {
        return { ...saved, ...intent, ...pendingRecovery }
      }
      return { ...saved, ...intent }
    }
    if (
      saved.kind === 'success' &&
      /^https:\/\/github\.com\/[A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+\/issues\/\d+$/i.test(saved.issue?.issue_url)
    ) {
      return { ...saved, ...intent }
    }
  } catch {
    // Storage access can be disabled or the record can be unreadable.
  }
  return null
}

const recoveryGuidance =
  'Retry this same creation to consult the daemon journal. Check GitHub before attempting any new creation.'
const legacyPendingGuidance =
  'Check GitHub for the issue. If the daemon is still processing the request, wait before retrying this same creation to consult the journal.'
const pendingRecovery = {
  guidance:
    'The daemon reports a pending reservation. The previous attempt may still be running or may have stopped before recording its result. Wait if it is still running. Retry this same creation to consult the journal.',
  retry: true,
  reset: 'checked',
  uncertain: true,
} as const

function recoveryFor(failure: ApiFailure, previouslyUncertain: boolean): Omit<Problem, 'kind' | 'diagnostic'> {
  const code = 'code' in failure ? failure.code : undefined
  const status = 'status' in failure ? failure.status : undefined
  const retry = (guidance: string, uncertain = previouslyUncertain) => ({
    guidance,
    retry: true,
    reset: uncertain ? null : ('edit' as const),
    uncertain,
  })
  const terminal = (guidance: string) => ({ guidance, retry: false, reset: 'checked' as const, uncertain: true })

  if (status === 502 && code === 'github_create_failed') {
    if ('journalUnconfirmed' in failure && failure.journalUnconfirmed === true) {
      return terminal(
        'The daemon could not confirm that it saved this GitHub failure. Verify the issue outcome on GitHub before starting a new creation.',
      )
    }
    return terminal(
      'The journal recorded this GitHub failure. Verify the issue outcome on GitHub before starting a new creation.',
    )
  }
  if (status === 409 && code === 'idempotency_key_conflict') {
    return terminal(
      'This key belongs to a different request. Verify the issue outcome on GitHub before starting a new creation.',
    )
  }
  if (status === 409 && code === 'idempotency_key_pending') {
    return pendingRecovery
  }
  if (status === 409 && code === 'discovery_repo_disabled') {
    return retry(
      'Enable discovery for this repository in Settings, request a Scan, and retry this same creation after discovery initializes.',
    )
  }
  if (status === 409 && code === 'discovery_not_initialized') {
    return retry('Request a Scan. Retry this same creation after discovery initializes.')
  }
  if (status === 409 && code === 'discovery_start_floor_not_reached') {
    return retry(
      'Wait until the UTC second containing the discovery start floor has elapsed, then retry this same creation.',
    )
  }
  if (status === 500 && code === 'discovery_cursor_unavailable') {
    return retry('Check the daemon logs and restore local storage, then retry this same creation.')
  }
  if (status === 503 && code === 'issue_creation_unavailable') {
    return retry('Restore GitHub issue creation on the daemon, then retry this same creation.')
  }
  if (failure.kind === 'unauthorized') return { ...retry('Sign in again, then retry this same creation.'), reset: null }
  if (status === 403 && code === 'csrf_rejected') {
    return { ...retry('Open the console at the daemon’s same-origin URL, then retry this same creation.'), reset: null }
  }
  if (
    failure.kind === 'server' &&
    ((status === 400 && ['invalid_json', 'invalid_request', 'invalid_idempotency_key'].includes(failure.code)) ||
      (status === 404 && code === 'repo_not_found') ||
      (status === 413 && code === 'body_too_large'))
  ) {
    if (previouslyUncertain)
      return terminal(
        'This request was rejected during recovery. Verify the earlier issue outcome on GitHub before starting a new creation.',
      )
    return {
      guidance: 'Correct the request and preview the contract again.',
      retry: false,
      reset: 'edit',
      uncertain: false,
    }
  }
  return retry(recoveryGuidance, true)
}

export function makeCreationStore(storage: StorageAccess | undefined = browserStorage()) {
  const store = createStore<{ creation: Creation | null }>()(() => ({ creation: recover(storage) }))

  function update(creation: Creation | null) {
    try {
      if (creation) storage?.setItem(storageKey, JSON.stringify(creation))
      else storage?.removeItem(storageKey)
    } catch {
      // In-memory state still protects navigation in this document.
    }
    store.setState({ creation })
  }

  async function send(intent: Intent, previouslyUncertain: boolean) {
    // Persist before fetch. No route lifecycle can cancel or unlock this write.
    update({ ...intent, kind: 'sending' })
    try {
      const result = await createIssue(intent.body, intent.key)
      update({ ...intent, kind: 'success', ...result })
    } catch (cause) {
      const failure = asApiFailure(cause)
      update({
        ...intent,
        kind: 'failure',
        diagnostic: describeControlFailure('Create Maintenance Issue', failure),
        ...recoveryFor(failure, previouslyUncertain),
      })
      return failure
    }
  }

  return {
    store,
    start(body: string) {
      const request = parseRequest(body)
      if (store.getState().creation || !request) return
      return send({ body, key: createIdempotencyKey(), repo: request.repo, scope: request.target_scope }, false)
    },
    retry() {
      const creation = store.getState().creation
      if (creation?.kind !== 'failure' || !creation.retry) return
      const { body, key, repo, scope } = creation
      return send({ body, key, repo, scope }, creation.uncertain)
    },
    clear(checked = false) {
      const creation = store.getState().creation
      if (
        creation?.kind === 'success' ||
        (creation?.kind === 'failure' && (creation.reset === 'edit' || (creation.reset === 'checked' && checked)))
      ) {
        update(null)
      }
    },
  }
}

const creation = makeCreationStore()
export const startCreation = creation.start
export const retryCreation = creation.retry
export const clearCreation = creation.clear
export const useCreation = () => useStore(creation.store, (state) => state.creation)
