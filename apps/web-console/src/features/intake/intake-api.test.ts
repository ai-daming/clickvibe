import { afterEach, describe, expect, it, vi } from 'vitest'
import {
  getIntake,
  getIntakes,
  type Input,
  intakeRefreshInterval,
  isLinkedTaskUpdate,
  listSessionMaterials,
  lookupMaterialOperation,
  lookupSessionMaterialOperation,
  materialContentUrl,
  postInput,
  postIntake,
  type Session,
  uploadSessionMaterial,
  uploadStandaloneMaterial,
} from './intake-api'

const session: Session = {
  id: 's1',
  repo: 'ai-daming/clickvibe',
  revision: 2,
  status: 'completed',
  issue_url: 'https://github.com/ai-daming/clickvibe/issues/400',
}
const input: Input = { id: 'i1', kind: 'message', text: 'Group tasks' }

const material = {
  id: 'mat_1',
  name: 'a.png',
  content_type: 'image/png',
  size: 4,
  sha256: 'abc',
  state: 'received',
  created_at: 1700000000,
}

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

describe('Intake material API', () => {
  it('uploads a draft material as raw bytes bound to the create key and replays with the same operation key', async () => {
    const fetch = stubFetch(json({ error: { code: 'unavailable', message: 'Try again' } }, 503), json(material))
    const data = new Uint8Array([1, 2, 3, 4])
    await expect(
      uploadStandaloneMaterial({
        repo: 'acme/app',
        createKey: 'k1',
        operationId: 'op1',
        name: 'a.png',
        contentType: 'image/png',
        data,
      }),
    ).rejects.toMatchObject({ status: 503 })
    const view = await uploadStandaloneMaterial({
      repo: 'acme/app',
      createKey: 'k1',
      operationId: 'op1',
      name: 'a.png',
      contentType: 'image/png',
      data,
    })
    expect(view).toEqual(material)
    expect(fetch).toHaveBeenCalledTimes(2)
    for (const [path, init] of fetch.mock.calls) {
      expect(path).toBe('/api/v1/intake-materials?create_key=k1&name=a.png&repo=acme%2Fapp')
      expect(init.method).toBe('POST')
      expect(init.credentials).toBe('same-origin')
      expect(init.cache).toBe('no-store')
      expect(init.redirect).toBe('error')
      const headers = new Headers(init.headers)
      expect(headers.get('authorization')).toBeNull()
      expect(headers.get('idempotency-key')).toBe('op1')
      expect(headers.get('content-type')).toBe('image/png')
      expect(new Uint8Array(init.body as ArrayBuffer)).toEqual(data)
    }
  })

  it('looks up a draft material operation through the scoped query', async () => {
    const fetch = stubFetch(json(material))
    expect(await lookupMaterialOperation({ repo: 'acme/app', createKey: 'k1', operationId: 'op1' })).toEqual(material)
    expect(fetch.mock.calls.map(([path, init]) => [path, init.method])).toEqual([
      ['/api/v1/intake-materials?create_key=k1&operation_id=op1&repo=acme%2Fapp', 'GET'],
    ])
  })

  it('uploads and looks up session-bound materials under the session path', async () => {
    const fetch = stubFetch(json({ ...material, id: 'mat_2', intake_id: 'a/b' }), json({ ...material, id: 'mat_2' }))
    const view = await uploadSessionMaterial({
      sessionId: 'a/b',
      operationId: 'op2',
      name: 'b.txt',
      contentType: 'text/plain',
      data: new Uint8Array([9]),
    })
    expect(view.id).toBe('mat_2')
    expect(await lookupSessionMaterialOperation({ sessionId: 'a/b', operationId: 'op2' })).toEqual({
      ...material,
      id: 'mat_2',
    })
    expect(fetch.mock.calls.map(([path, init]) => [path, init.method])).toEqual([
      ['/api/v1/intakes/a%2Fb/materials?name=b.txt', 'POST'],
      ['/api/v1/intakes/a%2Fb/materials?operation_id=op2', 'GET'],
    ])
    expect(new Headers(fetch.mock.calls[0]?.[1].headers).get('idempotency-key')).toBe('op2')
  })

  it('lists session materials and builds content URLs without leaking tokens', async () => {
    const fetch = stubFetch(json({ materials: [material] }))
    expect(await listSessionMaterials('a/b')).toEqual([material])
    expect(fetch.mock.calls.map(([path, init]) => [path, init.method])).toEqual([
      ['/api/v1/intakes/a%2Fb/materials', 'GET'],
    ])
    expect(materialContentUrl('a/b', 'mat_1')).toBe('/api/v1/intakes/a%2Fb/materials/mat_1/content')
    expect(materialContentUrl('a/b', 'mat_1').match(/\.\./)).toBeNull()
  })

  it('keeps the create idempotency key distinct from the message id and threads confirm extras', async () => {
    const fetch = stubFetch(json({ data: session }), json({ data: session }))
    await postIntake(session.repo, input, 'create-key-1')
    await postInput('a/b', {
      id: 'c2',
      kind: 'confirm',
      revision: session.revision,
      publish_material_ids: ['pic'],
    })
    expect(new Headers(fetch.mock.calls[0]?.[1].headers).get('idempotency-key')).toBe('create-key-1')
    expect(JSON.parse(String(fetch.mock.calls[1]?.[1].body))).toEqual({
      id: 'c2',
      kind: 'confirm',
      revision: session.revision,
      publish_material_ids: ['pic'],
    })
  })
})

it('stops polling linked discussions when Lead is idle and keeps polling for replies or design', () => {
  const idle = { ...session, spec_enabled: false, spec_status: 'pending' }
  expect(intakeRefreshInterval(idle)).toBe(false)
  expect(intakeRefreshInterval({ ...idle, unanalyzed_inputs: 1 })).toBe(2000)
  expect(intakeRefreshInterval({ ...idle, spec_enabled: true })).toBe(2000)
  expect(intakeRefreshInterval({ ...idle, spec_status: 'ready' })).toBe(2000)
})

it('refreshes a linked conversation when its issue enters execution after idle time', () => {
  const key = 'ai-daming/clickvibe#534'
  const updated = { event: 'task.updated', data: JSON.stringify({ issue_key: key, state: 'running' }) }
  expect(isLinkedTaskUpdate(updated, key)).toBe(true)
  expect(isLinkedTaskUpdate(updated, 'ai-daming/clickvibe#535')).toBe(false)
  expect(isLinkedTaskUpdate({ ...updated, event: 'node.heartbeat' }, key)).toBe(false)
  expect(isLinkedTaskUpdate({ ...updated, data: '{' }, key)).toBe(false)
})
