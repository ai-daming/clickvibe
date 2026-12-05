import { describe, expect, it, vi } from 'vitest'
import { fetchRepoConfig, saveRepoConfig } from './repos'

const token = 'private-session-value'
const repo = 'test owner/project#name'
const path = '/api/v1/repos/test%20owner/project%23name/config'
const config = { enabled: true, required_label: 'ready' }

describe('repository hot overrides', () => {
  it('uses the GET ETag header and the PUT response ETag for the next write', async () => {
    const fetchImpl = vi
      .fn<typeof fetch>()
      .mockResolvedValueOnce(Response.json({ config, etag: '"old"' }, { headers: { ETag: '"header"' } }))
      .mockResolvedValueOnce(Response.json({ config, etag: '"saved"' }))
      .mockResolvedValueOnce(Response.json({ config, etag: '"last"' }))
    const options = { token, repo, fetchImpl }
    const loaded = await fetchRepoConfig(options)
    const saved = await saveRepoConfig(options, { enabled: false }, loaded.etag)
    await saveRepoConfig(options, { required_label: '' }, saved.etag)

    expect(fetchImpl.mock.calls.map(([url, init]) => [url, init?.method, init?.body])).toEqual([
      [path, 'GET', undefined],
      [path, 'PUT', '{"enabled":false}'],
      [path, 'PUT', '{"required_label":""}'],
    ])
    const headers = fetchImpl.mock.calls.map(([, init]) => new Headers(init?.headers))
    expect(headers.map((header) => header.get('If-Match'))).toEqual([null, '"header"', '"saved"'])
    expect(headers.map((header) => header.get('Authorization'))).toEqual(Array(3).fill(`Bearer ${token}`))
    expect(headers[0]?.has('Idempotency-Key')).toBe(false)
    expect(headers[1]?.get('Idempotency-Key')).toMatch(/^[\da-f-]{32,36}$/)
    expect(headers[1]?.get('Idempotency-Key')).not.toBe(headers[2]?.get('Idempotency-Key'))
  })

  it('rejects missing or wildcard ETags before writes', async () => {
    const fetchImpl = vi.fn<typeof fetch>(async () => Response.json({ config }))
    const options = { token, repo, fetchImpl }
    await expect(fetchRepoConfig(options)).rejects.toMatchObject({ kind: 'malformed', status: 200 })
    await expect(saveRepoConfig(options, config, '*')).rejects.toThrow('Load the repository configuration')
    expect(fetchImpl).toHaveBeenCalledTimes(1)
  })

  it.each([400, 409, 500])('preserves HTTP %s and its bounded, redacted cause without a replay', async (status) => {
    const fetchImpl = vi.fn<typeof fetch>(async () =>
      Response.json(
        { error: { code: 'save_error', message: `configuration changed\n token=${token} ${'z'.repeat(300)}` } },
        { status },
      ),
    )
    const outcome = await saveRepoConfig({ token, repo, fetchImpl }, config, '"base"').catch((cause) => cause)
    expect(outcome).toMatchObject({
      kind: 'server',
      status,
      code: 'save_error',
      message: expect.stringMatching(/^configuration changed token=\*\*\* z+…$/),
    })
    expect(outcome.message).toHaveLength(192)
    expect(fetchImpl).toHaveBeenCalledTimes(1)
  })
})
