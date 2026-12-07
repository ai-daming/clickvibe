import { QueryObserver } from '@tanstack/react-query'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { queryClient } from '@/api/query-client'
import { saveRepoConfig } from '@/api/repos'
import { useSessionStore } from '@/session/store'
import { type RepoEditorState, readRepoEditor, repoEditorOptions, saveRepoEditor } from './repo-editor-state'

const repo = 'owner/project'
const other = 'owner/other'
const token = 'private-console-token'
const draft = '{"required_label":"requested"}'
const original = { required_label: 'original' }
let session = { sessionId: 1, token }

function getState(name = repo, sessionId = session.sessionId) {
  return queryClient.getQueryData<RepoEditorState>(repoEditorOptions(sessionId, name).queryKey)
}

function read(name = repo, refresh = false) {
  return readRepoEditor(queryClient, session, name, new AbortController().signal, refresh)
}

function edit(name = repo) {
  queryClient.setQueryData<RepoEditorState>(
    repoEditorOptions(session.sessionId, name).queryKey,
    (state) => state?.draft && { ...state, draft: { ...state.draft, text: draft } },
  )
}

function save(name = repo) {
  return saveRepoEditor(queryClient, session, name, ({ override, etag }) =>
    saveRepoConfig({ repo: name, token }, override, etag),
  )
}

function observe(name = repo) {
  return new QueryObserver<RepoEditorState>(queryClient, repoEditorOptions(session.sessionId, name))
}

function configResponse(config = original, etag = '"base"') {
  return Response.json({ config, etag }, { headers: { ETag: etag } })
}

function errorResponse(status: number, text: string) {
  return Response.json({ error: { code: 'fixture', message: `${text}\n token=${token}` } }, { status })
}

function promiseResponse() {
  let release!: (response: Response) => void
  const pending = new Promise<Response>((resolve) => {
    release = resolve
  })
  return { pending, release }
}

beforeEach(() => {
  session = { sessionId: 1, token }
  useSessionStore.setState({ phase: 'ready', ...session })
})

afterEach(() => {
  useSessionStore.getState().logout()
  queryClient.clear()
  vi.unstubAllGlobals()
  vi.useRealTimers()
})

describe('session repository editor state', () => {
  it('settles a single PUT after leaving, then reads back the committed config only on Refresh', async () => {
    const { pending, release } = promiseResponse()
    const fetch = vi
      .fn<typeof globalThis.fetch>()
      .mockResolvedValueOnce(configResponse())
      .mockReturnValueOnce(pending)
      .mockResolvedValueOnce(errorResponse(500, 'Read back unavailable'))
      .mockResolvedValueOnce(configResponse({ required_label: 'requested' }, '"committed"'))
    vi.stubGlobal('fetch', fetch)
    const leave = observe().subscribe(() => {})
    await read()
    edit()

    const saving = save()
    leave()
    await save()
    expect(getState()?.saving).toBe(true)
    release(errorResponse(500, 'Reply failed'))
    await saving

    const returning = observe()
    const leaveAgain = returning.subscribe(() => {})
    await read()
    await queryClient.invalidateQueries({ queryKey: repoEditorOptions(session.sessionId, repo).queryKey })
    const state = returning.getCurrentResult().data
    expect(state?.draft).toMatchObject({ text: draft, etag: '"base"' })
    expect(state?.notice?.text).toContain('HTTP 500')
    expect(state?.notice?.text).toContain('Reply failed token=***')
    expect(state?.notice?.text).not.toContain(token)
    expect(state?.notice?.text).toContain('Refresh latest configuration to check the saved state.')
    await save()
    expect(fetch.mock.calls.map(([, init]) => init?.method)).toEqual(['GET', 'PUT'])
    expect(new Headers(fetch.mock.calls[1]?.[1]?.headers).get('If-Match')).toBe('"base"')

    await read(repo, true)
    expect(getState()).toMatchObject({
      draft: { text: draft, etag: '"base"' },
      needsRefresh: true,
      notice: state?.notice,
      refreshError: { text: expect.stringContaining('Read back unavailable') },
    })
    await save()
    await read(repo, true)
    expect(getState()).toMatchObject({
      draft: { etag: '"committed"', text: '{\n  "required_label": "requested"\n}', previous: draft },
      notice: { text: 'Latest configuration loaded.' },
    })
    await save()
    expect(fetch.mock.calls.map(([, init]) => init?.method)).toEqual(['GET', 'PUT', 'GET', 'GET'])
    leaveAgain()
  })

  it.each([200, 409])('settles HTTP %s in the originating repo while another repo is selected', async (status) => {
    const { pending, release } = promiseResponse()
    const fetch = vi
      .fn<typeof globalThis.fetch>()
      .mockResolvedValueOnce(configResponse())
      .mockReturnValueOnce(pending)
      .mockResolvedValueOnce(configResponse({ required_label: 'other' }, '"other"'))
      .mockResolvedValueOnce(configResponse({ required_label: 'external' }, '"fresh"'))
    vi.stubGlobal('fetch', fetch)
    const leave = observe().subscribe(() => {})
    await read()
    edit()
    const saving = save()
    leave()
    const leaveOther = observe(other).subscribe(() => {})
    await read(other)
    edit(other)
    release(status === 200 ? configResponse({ required_label: 'requested' }, '"saved"') : errorResponse(409, 'Changed'))
    await saving
    expect(getState(other)?.draft).toMatchObject({ text: draft, etag: '"other"' })
    expect(getState(other)?.notice).toBeUndefined()
    leaveOther()
    const returning = observe()
    const leaveAgain = returning.subscribe(() => {})
    await read()
    await save()
    expect(fetch.mock.calls.map(([, init]) => init?.method)).toEqual(['GET', 'PUT', 'GET'])
    if (status === 200) {
      expect(returning.getCurrentResult().data).toMatchObject({
        draft: { etag: '"saved"', text: '{\n  "required_label": "requested"\n}' },
        notice: { text: 'Repository configuration saved.' },
      })
    } else {
      expect(returning.getCurrentResult().data?.draft).toMatchObject({
        text: draft,
        etag: '"base"',
        conflict: expect.stringContaining('Changed token=***'),
      })
      await read(repo, true)
      expect(getState()?.draft).toMatchObject({ etag: '"fresh"', previous: draft, conflict: undefined })
    }
    leaveAgain()
  })

  it('does not restore a pending draft or settle it into a new login using the same token', async () => {
    const { pending, release } = promiseResponse()
    const fetch = vi
      .fn<typeof globalThis.fetch>()
      .mockResolvedValueOnce(configResponse())
      .mockReturnValueOnce(pending)
      .mockResolvedValueOnce(
        Response.json({
          node_id: 'fixture',
          version: '1',
          healthy: true,
          slots: { used: 0, capacity: 1 },
          draining: false,
          active_runners: 0,
          unattached_runners: 0,
          repos: [repo],
          backends: {},
        }),
      )
      .mockResolvedValueOnce(configResponse({ required_label: 'new session' }, '"new-session"'))
    vi.stubGlobal('fetch', fetch)
    await read()
    edit()
    const saving = save()
    const oldId = session.sessionId
    useSessionStore.getState().logout()
    expect(getState()).toBeUndefined()
    expect(await useSessionStore.getState().login(token)).toBe(true)
    session = { sessionId: useSessionStore.getState().sessionId, token }
    expect(session.sessionId).not.toBe(oldId)
    await read()
    release(errorResponse(500, 'Late failure'))
    await saving
    expect(getState(repo, oldId)).toBeUndefined()
    expect(getState()).toMatchObject({ draft: { etag: '"new-session"' } })
    expect(getState()?.notice).toBeUndefined()
    expect(fetch.mock.calls.map(([, init]) => init?.method)).toEqual(['GET', 'PUT', 'GET', 'GET'])
  })

  it('retains a definite HTTP 400 diagnostic and draft without requiring Refresh', async () => {
    const fetch = vi
      .fn<typeof globalThis.fetch>()
      .mockResolvedValueOnce(configResponse())
      .mockResolvedValueOnce(errorResponse(400, 'Rejected field'))
    vi.stubGlobal('fetch', fetch)
    await read()
    edit()
    await save()
    await read()
    expect(getState()).toMatchObject({
      draft: { text: draft, etag: '"base"' },
      needsRefresh: false,
      notice: { text: expect.stringContaining('HTTP 400') },
    })
    expect(getState()?.notice?.text).toContain('Rejected field token=***')
    expect(getState()?.notice?.text).not.toContain(token)
    expect(fetch.mock.calls.map(([, init]) => init?.method)).toEqual(['GET', 'PUT'])
  })

  it('requires read-back after a deadline expires with the PUT outcome unknown', async () => {
    vi.useFakeTimers()
    const fetch = vi
      .fn<typeof globalThis.fetch>()
      .mockResolvedValueOnce(configResponse())
      .mockReturnValueOnce(new Promise<Response>(() => {}))
    vi.stubGlobal('fetch', fetch)
    await read()
    edit()
    const saving = save()
    await vi.advanceTimersByTimeAsync(10_000)
    await saving
    await read()
    await save()
    expect(getState()).toMatchObject({ draft: { text: draft, etag: '"base"' }, needsRefresh: true })
    expect(getState()?.notice?.text).toContain('timed out after 10s')
    expect(getState()?.notice?.text).toContain('Refresh latest configuration')
    expect(fetch.mock.calls.map(([, init]) => init?.method)).toEqual(['GET', 'PUT'])
  })

  it.each([
    ['missing config', () => Response.json({ etag: '"base"', probe: `leaked ${token}` })],
    [
      'weak-only ETags',
      () =>
        Response.json(
          { config: original, etag: 'W/"weak"', probe: `leaked ${token}` },
          { headers: { ETag: 'W/"weak"' } },
        ),
    ],
  ])('locks saving after a 2xx refresh with %s', async (_case, malformed) => {
    const fetch = vi
      .fn<typeof globalThis.fetch>()
      .mockResolvedValueOnce(configResponse())
      .mockResolvedValueOnce(malformed())
      .mockResolvedValueOnce(configResponse({ required_label: 'external' }, '"fresh"'))
      .mockResolvedValueOnce(configResponse({ required_label: 'requested' }, '"saved"'))
    vi.stubGlobal('fetch', fetch)
    await read()
    edit()
    const edited = getState()?.draft
    await read(repo, true)

    expect(getState()?.draft).toEqual(edited)
    expect(getState()?.needsRefresh).toBe(true)
    expect(getState()?.refreshError).toEqual({
      error: true,
      text: 'Load repository configuration failed (HTTP 200). Expected a repository configuration and a strong ETag from the daemon. Refresh latest configuration.',
    })

    await save()
    expect(fetch.mock.calls.map(([, init]) => init?.method)).toEqual(['GET', 'GET'])

    await read(repo, true)
    expect(getState()?.needsRefresh).toBeUndefined()
    expect(getState()?.refreshError).toBeUndefined()
    expect(getState()).toMatchObject({
      draft: {
        etag: '"fresh"',
        text: '{\n  "required_label": "external"\n}',
        previous: draft,
        conflict: undefined,
      },
      notice: { text: 'Latest configuration loaded.' },
    })

    edit()
    await save()
    expect(fetch.mock.calls.map(([, init]) => init?.method)).toEqual(['GET', 'GET', 'GET', 'PUT'])
    expect(new Headers(fetch.mock.calls[3]?.[1]?.headers).get('If-Match')).toBe('"fresh"')
    expect(getState()).toMatchObject({
      draft: { etag: '"saved"', text: '{\n  "required_label": "requested"\n}', previous: draft },
      notice: { text: 'Repository configuration saved.' },
    })
  })

  it('keeps saving available after a malformed non-2xx refresh response', async () => {
    const fetch = vi
      .fn<typeof globalThis.fetch>()
      .mockResolvedValueOnce(configResponse())
      .mockResolvedValueOnce(new Response('<html>Unavailable</html>', { status: 502 }))
      .mockResolvedValueOnce(configResponse({ required_label: 'requested' }, '"saved"'))
    vi.stubGlobal('fetch', fetch)
    await read()
    edit()

    await read(repo, true)
    expect(getState()?.draft).toMatchObject({ text: draft, etag: '"base"' })
    expect(getState()?.needsRefresh).toBeUndefined()
    expect(getState()?.refreshError?.text).toContain('Load repository configuration failed (HTTP 502).')
    await save()

    expect(fetch.mock.calls.map(([, init]) => init?.method)).toEqual(['GET', 'GET', 'PUT'])
    expect(new Headers(fetch.mock.calls[2]?.[1]?.headers).get('If-Match')).toBe('"base"')
  })

  it('does not start a PUT after a malformed initial GET', async () => {
    const fetch = vi.fn<typeof globalThis.fetch>().mockResolvedValueOnce(Response.json({ config: original }))
    vi.stubGlobal('fetch', fetch)
    await read()
    await save()

    expect(getState()?.draft).toBeUndefined()
    expect(getState()?.notice?.text).toContain('Load repository configuration failed (HTTP 200).')
    expect(fetch.mock.calls.map(([, init]) => init?.method)).toEqual(['GET'])
  })

  it('requires refresh after a malformed 2xx PUT response without replaying the write', async () => {
    const fetch = vi
      .fn<typeof globalThis.fetch>()
      .mockResolvedValueOnce(configResponse())
      .mockResolvedValueOnce(Response.json({ config: { required_label: 'requested' } }))
    vi.stubGlobal('fetch', fetch)
    await read()
    edit()
    await save()
    await save()

    expect(getState()).toMatchObject({ draft: { text: draft, etag: '"base"' }, needsRefresh: true })
    expect(getState()?.notice?.text).toContain('Save repository configuration failed (HTTP 200).')
    expect(getState()?.notice?.text).toContain('Refresh latest configuration to check the saved state.')
    expect(fetch.mock.calls.map(([, init]) => init?.method)).toEqual(['GET', 'PUT'])
  })
})
