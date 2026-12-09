import { afterEach, describe, expect, it, vi } from 'vitest'
import { getIntake, getIntakes, type Input, postInput, postIntake, type Session } from './intake-api'

const session: Session = {
  id: 's1',
  repo: 'ai-daming/clickvibe',
  revision: 2,
  status: 'completed',
  issue_url: 'https://github.com/ai-daming/clickvibe/issues/400',
}
const input: Input = { id: 'i1', kind: 'message', text: 'Group tasks' }

function json(body: unknown, status = 200) {
  return new Response(JSON.stringify(body), { status, headers: { 'content-type': 'application/json' } })
}

function stubFetch(...responses: Response[]) {
  const fetch = vi.fn<(path: string, init: RequestInit) => Promise<Response>>()
  for (const response of responses) fetch.mockResolvedValueOnce(response)
  vi.stubGlobal('fetch', fetch)
  return fetch
}

afterEach(() => vi.unstubAllGlobals())

describe('Intake API', () => {
  it('replays a creation only when called again and preserves its key and payload', async () => {
    const fetch = stubFetch(json({ error: { code: 'unavailable', message: 'Try again' } }, 503), json(session, 201))
    await expect(postIntake(session.repo, input)).rejects.toMatchObject({ status: 503 })
    expect(fetch).toHaveBeenCalledTimes(1)
    expect((await postIntake(session.repo, input)).data).toEqual(session)
    expect(fetch).toHaveBeenCalledTimes(2)
    for (const [path, init] of fetch.mock.calls) {
      expect(path).toBe('/api/v1/intakes')
      expect(init.method).toBe('POST')
      expect(init.credentials).toBe('same-origin')
      const headers = new Headers(init.headers)
      expect(headers.get('authorization')).toBeNull()
      expect(headers.get('idempotency-key')).toBe(input.id)
      expect(JSON.parse(String(init.body))).toEqual({ repo: session.repo, input })
    }
  })

  it('posts the current-revision action as a direct input body', async () => {
    const fetch = stubFetch(json(session))
    const confirm: Input = { id: 'confirmation-1', kind: 'confirm', revision: session.revision }
    expect((await postInput('a/b', confirm)).data).toEqual(session)
    expect(fetch).toHaveBeenCalledWith(
      '/api/v1/intakes/a%2Fb/inputs',
      expect.objectContaining({
        method: 'POST',
        body: JSON.stringify(confirm),
      }),
    )
  })

  it('reads the saved Issue through both detail and list endpoints', async () => {
    const fetch = stubFetch(json(session), json({ intakes: [session] }))
    expect(await getIntake('a/b')).toEqual(session)
    expect(await getIntakes()).toEqual([session])
    expect(fetch.mock.calls.map(([path, init]) => [path, init.method])).toEqual([
      ['/api/v1/intakes/a%2Fb', 'GET'],
      ['/api/v1/intakes', 'GET'],
    ])
  })
})
