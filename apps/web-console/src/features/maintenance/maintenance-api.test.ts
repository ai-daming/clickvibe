import { afterEach, expect, it, vi } from 'vitest'
import { describeControlFailure } from '@/lib/api-error'
import { previewContract, serializeRequest } from './maintenance-api'

const repo = 'owner/project'
const preset = 'prune-code'
const body = JSON.stringify({
  repo,
  playbook_id: preset,
  target_scope: 'src/private',
  non_goals: ['Keep API'],
  extra_constraints: ['Keep tests', 'Keep docs'],
})

afterEach(() => vi.unstubAllGlobals())

it.each([
  ['', preset, 'src'],
  [repo, '', 'src'],
  [repo, preset, ''],
  [repo, preset, '  \t '],
])('requires a repository, preset and nonblank scope before serialization', (repo, preset, scope) => {
  expect(serializeRequest(repo, preset, scope, '', '')).toBeUndefined()
})

it('serializes optional multiline fields as trimmed string arrays', () => {
  expect(serializeRequest(repo, preset, ' src/private ', 'Keep API\n  ', 'Keep tests\r\n\n Keep docs ')).toBe(body)
})

it('returns the full server-rendered contract and sends the exact relative JSON request', async () => {
  const draft = { title: 'Prune redundant code: src/private', body: '## Goal\n\n- Test\n\n## Dependencies\n- None\n' }
  const fetch = vi.fn<typeof globalThis.fetch>().mockResolvedValueOnce(Response.json(draft))
  vi.stubGlobal('fetch', fetch)
  await expect(previewContract(body, new AbortController().signal)).resolves.toEqual(draft)
  expect(fetch).toHaveBeenCalledExactlyOnceWith(
    '/api/v1/maintenance/playbooks/preview',
    expect.objectContaining({
      method: 'POST',
      credentials: 'same-origin',
      body,
    }),
  )
  const headers = new Headers(fetch.mock.calls[0]?.[1]?.headers)
  expect(headers.get('Content-Type')).toBe('application/json')
  expect(headers.has('Authorization')).toBe(false)
})

it('redacts and bounds the preview phase diagnostic without retrying the POST', async () => {
  const fetch = vi.fn<typeof globalThis.fetch>().mockResolvedValueOnce(
    Response.json(
      {
        error: {
          code: 'internal',
          message: `Renderer unavailable\nBearer preview-token token=other-secret src/private ${'z'.repeat(300)}`,
        },
      },
      { status: 500 },
    ),
  )
  vi.stubGlobal('fetch', fetch)
  const failure = await previewContract(body, new AbortController().signal).then(
    () => {
      throw new Error('Expected preview to fail')
    },
    (cause) => cause,
  )
  const notice = describeControlFailure('Preview Contract', failure)
  expect(notice).toMatch(/^Preview Contract failed \(HTTP 500\)\. Renderer unavailable/)
  expect(notice).not.toMatch(/[\r\n]|preview-token|other-secret|src\/private/)
  expect(notice.length).toBeLessThanOrEqual(280)
  expect(fetch).toHaveBeenCalledTimes(1)
})

it('discards a preview response when the caller invalidates the request', async () => {
  const fetch = vi.fn<typeof globalThis.fetch>().mockResolvedValueOnce(Response.json({ title: 'Stale', body: 'Stale' }))
  vi.stubGlobal('fetch', fetch)
  const controller = new AbortController()
  const result = previewContract(body, controller.signal)
  controller.abort()
  await expect(result).rejects.toMatchObject({ name: 'AbortError' })
  expect(fetch).toHaveBeenCalledTimes(1)
})
