import { afterEach, describe, expect, it, vi } from 'vitest'
import { makeCreationStore } from './creation-state'
import { serializeRequest } from './maintenance-api'

const body = serializeRequest('owner/project', 'rules-audit', 'module/private', 'Keep API', 'Keep tests') as string

function fixture() {
  const entries = new Map<string, string>()
  const storage = {
    getItem: (key: string) => entries.get(key) ?? null,
    setItem: (key: string, value: string) => entries.set(key, value),
    removeItem: (key: string) => entries.delete(key),
  }
  const fetch = vi.fn<typeof globalThis.fetch>()
  vi.stubGlobal('fetch', fetch)
  return { storage, fetch, ...makeCreationStore(storage) }
}

function error(status: number, code: string, message: string = code, headers?: HeadersInit) {
  return Response.json({ error: { code, message } }, { status, ...(headers && { headers }) })
}

function created(headers?: HeadersInit) {
  return Response.json(
    {
      issue_number: 23,
      issue_url: 'https://github.com/owner/project/issues/23',
      title: 'Audit engineering rules: module/private',
      scan_warning: 'Scan trigger unavailable.',
    },
    { status: 201, ...(headers && { headers }) },
  )
}

function deferredResponse() {
  let resolve!: (response: Response) => void
  const promise = new Promise<Response>((settle) => {
    resolve = settle
  })
  return { promise, resolve }
}

function wire(call: Parameters<typeof fetch>) {
  const [path, init] = call
  return { path, method: init?.method, body: init?.body, key: new Headers(init?.headers).get('Idempotency-Key') }
}

afterEach(() => vi.unstubAllGlobals())

describe('maintenance issue creation', () => {
  it.each(['transport', 'proxy', 'malformed success'])(
    'reconciles %s only on explicit exact replay after reload',
    async (mode) => {
      const { fetch, storage, start, store, clear } = fixture()
      const detail = `Service interrupted\nBearer forged-private-token token=other-secret module/private ${'x'.repeat(300)}`
      if (mode === 'transport') fetch.mockRejectedValueOnce(new Error(detail))
      if (mode === 'proxy') fetch.mockResolvedValueOnce(error(502, 'proxy_error', detail))
      if (mode === 'malformed success') fetch.mockResolvedValueOnce(new Response('unavailable', { status: 201 }))
      fetch.mockResolvedValueOnce(created({ 'Idempotent-Replay': 'true' }))

      await start(body)
      const failure = store.getState().creation
      expect(failure).toMatchObject({ kind: 'failure', retry: true, reset: null, uncertain: true })
      if (failure?.kind !== 'failure') throw new Error('Expected unsettled write')
      expect(failure.diagnostic).toMatch(/^Create Maintenance Issue failed/)
      expect(failure.diagnostic.length).toBeLessThanOrEqual(280)
      expect(failure.diagnostic).not.toMatch(/[\r\n]|forged-private-token|other-secret|module\/private/)
      if (mode !== 'malformed success') expect(failure.diagnostic).toContain('Service interrupted')
      expect(fetch).toHaveBeenCalledTimes(1)
      clear()
      expect(start(body)).toBeUndefined()
      expect(fetch).toHaveBeenCalledTimes(1)

      const reopened = makeCreationStore(storage)
      expect(reopened.store.getState().creation).toEqual(failure)
      await reopened.retry()
      expect(fetch).toHaveBeenCalledTimes(2)
      const calls = fetch.mock.calls.map(wire)
      expect(calls[0]).toEqual({
        path: '/api/v1/maintenance/issues',
        method: 'POST',
        body,
        key: expect.stringMatching(/^[A-Za-z0-9._:-]+$/),
      })
      expect(calls[1]).toEqual(calls[0])
      expect(fetch.mock.calls[1]?.[1]?.credentials).toBe('same-origin')
      expect(reopened.store.getState().creation).toMatchObject({
        kind: 'success',
        issue: {
          issue_number: 23,
          issue_url: 'https://github.com/owner/project/issues/23',
          scan_warning: 'Scan trigger unavailable.',
        },
      })
      expect(reopened.retry()).toBeUndefined()
      expect(fetch).toHaveBeenCalledTimes(2)
    },
  )

  it('blocks double submit and replacement while a POST is pending, including during replay', async () => {
    const { fetch, start, retry, clear, storage, store } = fixture()
    const initial = deferredResponse()
    const replay = deferredResponse()
    fetch.mockReturnValueOnce(initial.promise).mockReturnValueOnce(replay.promise)
    const first = start(body)
    expect(store.getState().creation?.kind).toBe('sending')
    expect(makeCreationStore(storage).store.getState().creation).toMatchObject({ kind: 'failure', uncertain: true })
    expect(start(body)).toBeUndefined()
    expect(retry()).toBeUndefined()
    clear(true)
    expect(store.getState().creation?.kind).toBe('sending')
    expect(fetch).toHaveBeenCalledTimes(1)

    initial.resolve(error(409, 'idempotency_key_pending'))
    await first
    expect(store.getState().creation).toMatchObject({
      kind: 'failure',
      retry: true,
      reset: 'checked',
    })
    const next = retry()
    clear(true)
    expect(store.getState().creation?.kind).toBe('sending')
    expect(retry()).toBeUndefined()
    expect(start(body)).toBeUndefined()
    expect(fetch).toHaveBeenCalledTimes(2)
    expect(fetch.mock.calls.map(wire)[1]).toEqual(fetch.mock.calls.map(wire)[0])
    replay.resolve(created())
    await next
    expect(store.getState().creation?.kind).toBe('success')
  })

  it('keeps repeated pending responses locked across reload until a confirmed local exit', async () => {
    const { fetch, storage, start } = fixture()
    const replacement = serializeRequest('owner/project', 'rules-audit', 'another/module', '', '') as string
    fetch
      .mockRejectedValueOnce(new TypeError('Connection lost'))
      .mockImplementation(async () =>
        error(409, 'idempotency_key_pending', `GitHub creation is pending\n token=fixture-secret ${'x'.repeat(300)}`),
      )
    await start(body)
    await makeCreationStore(storage).retry()

    const reopened = makeCreationStore(storage)
    expect(reopened.store.getState().creation).toMatchObject({
      kind: 'failure',
      reset: 'checked',
      retry: true,
      uncertain: true,
    })
    expect(fetch).toHaveBeenCalledTimes(2)
    await reopened.retry()
    const calls = fetch.mock.calls.map(wire)
    expect(calls[0]).toEqual({
      path: '/api/v1/maintenance/issues',
      method: 'POST',
      body,
      key: expect.stringMatching(/^[A-Za-z0-9._:-]+$/),
    })
    expect(calls).toEqual([calls[0], calls[0], calls[0]])

    const failure = reopened.store.getState().creation
    if (failure?.kind !== 'failure') throw new Error('Expected pending failure')
    expect(failure.diagnostic).toMatch(/^Create Maintenance Issue failed \(HTTP 409\)\. GitHub creation is pending/)
    expect(failure.diagnostic.length).toBeLessThanOrEqual(280)
    expect(failure.diagnostic).not.toMatch(/[\r\n]|fixture-secret/)
    reopened.clear()
    expect(reopened.store.getState().creation).toEqual(failure)
    expect(reopened.start(replacement)).toBeUndefined()
    expect(makeCreationStore(storage).store.getState().creation).toEqual(failure)

    reopened.clear(true)
    expect(reopened.store.getState().creation).toBeNull()
    expect(makeCreationStore(storage).store.getState().creation).toBeNull()
    expect(fetch).toHaveBeenCalledTimes(3)
  })

  it('offers a checked local exit for a pending record saved by an older console', () => {
    const { fetch, storage } = fixture()
    storage.setItem(
      'clickvibe.maintenance.creation.v1',
      JSON.stringify({
        kind: 'failure',
        body,
        key: 'previous-creation',
        diagnostic: 'Create Maintenance Issue failed (HTTP 409).',
        guidance:
          'Check GitHub for the issue. If the daemon is still processing the request, wait before retrying this same creation to consult the journal.',
        retry: true,
        reset: null,
        uncertain: true,
      }),
    )
    const reopened = makeCreationStore(storage)
    expect(reopened.store.getState().creation).toMatchObject({ body, key: 'previous-creation', reset: 'checked' })
    reopened.clear(true)
    expect(makeCreationStore(storage).store.getState().creation).toBeNull()
    expect(fetch).not.toHaveBeenCalled()
  })

  it.each([
    [409, 'discovery_repo_disabled', 'Enable discovery'],
    [409, 'discovery_not_initialized', 'Request a Scan'],
    [409, 'discovery_start_floor_not_reached', 'Wait until the UTC second'],
    [500, 'discovery_cursor_unavailable', 'restore local storage'],
    [503, 'issue_creation_unavailable', 'Restore GitHub issue creation'],
  ])('offers same-key recovery for HTTP %s %s', async (status, code, advice) => {
    const { fetch, store, start, retry } = fixture()
    fetch.mockResolvedValueOnce(error(status, code)).mockResolvedValueOnce(created())
    await start(body)
    expect(store.getState().creation).toMatchObject({
      kind: 'failure',
      retry: true,
      uncertain: false,
      guidance: expect.stringContaining(advice),
    })
    expect(fetch).toHaveBeenCalledTimes(1)
    await retry()
    expect(fetch).toHaveBeenCalledTimes(2)
    expect(fetch.mock.calls.map(wire)[1]).toEqual(fetch.mock.calls.map(wire)[0])
  })

  it.each([
    [502, 'github_create_failed', 'Idempotent-Replay', 'true', 'journal recorded'],
    [502, 'github_create_failed', 'Idempotency-Status', 'unconfirmed', 'could not confirm'],
    [409, 'idempotency_key_conflict', 'X-Fixture', 'true', 'different request'],
  ])(
    'requires GitHub reconciliation and withholds repeat POST for %s %s',
    async (status, code, header, value, advice) => {
      const { fetch, start, retry, clear, store, storage } = fixture()
      fetch.mockResolvedValueOnce(error(status, code, 'Remote response lost\npassword=secret', { [header]: value }))
      await start(body)
      expect(store.getState().creation).toMatchObject({
        kind: 'failure',
        retry: false,
        reset: 'checked',
        guidance: expect.stringContaining(advice),
        diagnostic: expect.stringContaining('Remote response lost password=***'),
      })
      expect(makeCreationStore(storage).retry()).toBeUndefined()
      expect(retry()).toBeUndefined()
      clear()
      expect(start(body)).toBeUndefined()
      expect(fetch).toHaveBeenCalledTimes(1)
      clear(true)
      expect(store.getState().creation).toBeNull()
    },
  )

  it('preserves existing ambiguity after a rejected retry', async () => {
    const { fetch, start, retry, clear, store } = fixture()
    fetch.mockRejectedValueOnce(new Error('connection lost')).mockResolvedValueOnce(error(401, 'unauthorized'))
    await start(body)
    await retry()
    expect(store.getState().creation).toMatchObject({
      kind: 'failure',
      retry: true,
      reset: null,
      uncertain: true,
      guidance: expect.stringContaining('Sign in again'),
    })
    clear(true)
    expect(start(body)).toBeUndefined()
    expect(fetch).toHaveBeenCalledTimes(2)
  })

  it('keeps confirmed issue identity when the journal result is unconfirmed', async () => {
    const { fetch, start, store, retry } = fixture()
    fetch.mockResolvedValueOnce(created({ 'Idempotency-Status': 'unconfirmed' }))
    await start(body)
    expect(store.getState().creation).toMatchObject({ kind: 'success', unconfirmed: true, issue: { issue_number: 23 } })
    expect(retry()).toBeUndefined()
    expect(fetch).toHaveBeenCalledTimes(1)
  })
})
