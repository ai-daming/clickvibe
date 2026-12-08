import { describe, expect, it, vi } from 'vitest'
import { fetchRepoConfig, saveRepoConfig } from './repos'

const SECRET = 'private-session-value'
const repo = 'test owner/project#name'
const path = '/api/v1/repos/test%20owner/project%23name/config'
const config = { enabled: true, required_label: 'ready' }
const malformed = {
  kind: 'malformed',
  status: 200,
  message: 'Expected a repository configuration and a strong ETag from the daemon.',
}

function etagResponse(body: Record<string, unknown>, header?: string): Response {
  return Response.json(body, header === undefined ? {} : { headers: { ETag: header } })
}

describe('repository hot overrides', () => {
  it('retains usable config and ETags with old or malformed branch metadata', async () => {
    const fetchImpl = vi
      .fn<typeof fetch>()
      .mockResolvedValueOnce(etagResponse({ config, etag: '"old"' }))
      .mockResolvedValueOnce(
        etagResponse({
          config: { ...config, base_branch: 'bad..name', protected_branches: ['release/**', null, '', 7, 'main'] },
          etag: '"mixed"',
        }),
      )
      .mockResolvedValueOnce(
        etagResponse({
          config: { ...config, base_branch: 'integration', protected_branches: { main: true } },
          etag: '"saved"',
        }),
      )
    const options = { repo, fetchImpl }
    const old = await fetchRepoConfig(options)
    const mixed = await fetchRepoConfig(options)
    const saved = await saveRepoConfig(options, { enabled: false }, mixed.etag)

    expect(old).toEqual({ config, etag: '"old"' })
    expect(mixed).toEqual({ config: { ...config, protected_branches: ['release/**', 'main'] }, etag: '"mixed"' })
    expect(saved).toEqual({ config: { ...config, base_branch: 'integration' }, etag: '"saved"' })
    expect(fetchImpl.mock.calls.map(([, init]) => [init?.method, init?.body])).toEqual([
      ['GET', undefined],
      ['GET', undefined],
      ['PUT', '{"enabled":false}'],
    ])
  })

  it('prefers the strong ETag header over a mismatching body tag and feeds each result to the next write', async () => {
    const fetchImpl = vi
      .fn<typeof fetch>()
      .mockResolvedValueOnce(etagResponse({ config, etag: '"body-get"' }, '"header-get"'))
      .mockResolvedValueOnce(etagResponse({ config, etag: '"body-put"' }, '"header-put"'))
      .mockResolvedValueOnce(etagResponse({ config, etag: '"last"' }))
    const options = { repo, fetchImpl }
    const loaded = await fetchRepoConfig(options)
    const saved = await saveRepoConfig(options, { enabled: false }, loaded.etag)
    await saveRepoConfig(options, { required_label: '' }, saved.etag)

    expect([loaded.etag, saved.etag]).toEqual(['"header-get"', '"header-put"'])
    expect(fetchImpl.mock.calls.map(([url, init]) => [url, init?.method, init?.body])).toEqual([
      [path, 'GET', undefined],
      [path, 'PUT', '{"enabled":false}'],
      [path, 'PUT', '{"required_label":""}'],
    ])
    const headers = fetchImpl.mock.calls.map(([, init]) => new Headers(init?.headers))
    expect(headers.map((header) => header.get('If-Match'))).toEqual([null, '"header-get"', '"header-put"'])
    // Cookie transport: same-origin credentials, never a Bearer header.
    expect(headers.map((header) => header.get('Authorization'))).toEqual([null, null, null])
    for (const init of fetchImpl.mock.calls.map(([, init]) => init)) {
      expect(init?.credentials).toBe('same-origin')
    }
    expect(headers[0]?.has('Idempotency-Key')).toBe(false)
    expect(headers[1]?.get('Idempotency-Key')).toMatch(/^[\da-f-]{32,36}$/)
    expect(headers[1]?.get('Idempotency-Key')).not.toBe(headers[2]?.get('Idempotency-Key'))
  })

  it.each([
    ['weak', 'W/"abc"'],
    ['invalid (a list)', '"a", "b"'],
    ['invalid (a bare token)', 'abc'],
    ['missing', undefined],
  ])('falls back to the strong body tag when the %s ETag header arrives on GET and PUT', async (_kind, header) => {
    const fetchImpl = vi
      .fn<typeof fetch>()
      .mockResolvedValueOnce(etagResponse({ config, etag: '"body-get"' }, header))
      .mockResolvedValueOnce(etagResponse({ config, etag: '"body-put"' }, header))
      .mockResolvedValueOnce(etagResponse({ config, etag: '"body-follow-up"' }, header))
    const options = { repo, fetchImpl }
    const loaded = await fetchRepoConfig(options)
    const saved = await saveRepoConfig(options, { enabled: false }, loaded.etag)
    await saveRepoConfig(options, { required_label: '' }, saved.etag)

    expect([loaded.etag, saved.etag]).toEqual(['"body-get"', '"body-put"'])
    expect(fetchImpl.mock.calls.map(([, init]) => new Headers(init?.headers).get('If-Match'))).toEqual([
      null,
      '"body-get"',
      '"body-put"',
    ])
  })

  it.each([
    { name: 'a missing header and a missing body tag', body: { config } },
    { name: 'a missing header and a trailing-newline body tag', body: { config, etag: '"body"\n' } },
    { name: 'a missing header and an internal-newline body tag', body: { config, etag: '"bo\ndy"' } },
    { name: 'a missing header and a control-character body tag', body: { config, etag: '"bo\u0000dy"' } },
    { name: 'a missing header and a weak body tag', body: { config, etag: 'W/"body"' } },
    { name: 'a missing header and a wildcard body tag', body: { config, etag: '*' } },
    { name: 'a missing header and a list body tag', body: { config, etag: '"a", "b"' } },
    { name: 'a missing header and an empty body tag', body: { config, etag: '' } },
    { name: 'a missing header and a non-string body tag', body: { config, etag: 42 } },
    { name: 'a list header and a missing body tag', body: { config }, header: '"a", "b"' },
    { name: 'a weak header and a weak body tag', body: { config, etag: 'W/"body"' }, header: 'W/"header"' },
    { name: 'a strong header but no config object', body: { etag: '"body"' }, header: '"header"' },
    { name: 'a strong header but a null config', body: { config: null, etag: '"body"' }, header: '"header"' },
    { name: 'a strong header but an array config', body: { config: [], etag: '"body"' }, header: '"header"' },
    {
      name: 'a strong header but a primitive config',
      body: { config: `token=${SECRET}`, etag: '"body"' },
      header: '"header"',
    },
  ])('rejects $name on GET and PUT with the exact sanitized failure and no PUT replay', async ({ body, header }) => {
    const fetchImpl = vi.fn<typeof fetch>(() => Promise.resolve(etagResponse(body, header)))
    const options = { repo, fetchImpl }
    await expect(fetchRepoConfig(options)).rejects.toEqual(malformed)
    await expect(saveRepoConfig(options, config, '"base"')).rejects.toEqual(malformed)
    expect(fetchImpl.mock.calls.map(([url, init]) => [url, init?.method])).toEqual([
      [path, 'GET'],
      [path, 'PUT'],
    ])
  })

  it.each([
    ['a trailing newline', '"body"\n'],
    ['a control character', '"bo\u0000dy"'],
    ['DEL', '"bo\u007Fdy"'],
    ['a header list', '"a", "b"'],
    ['a weak validator', 'W/"body"'],
    ['the wildcard', '*'],
    ['an empty string', ''],
    ['surrounding whitespace', ' "body"'],
    ['a space inside the tag', '"bo dy"'],
    ['an out-of-range code point', '"snowman\u2603"'],
  ])('rejects an outgoing If-Match with %s before any fetch', async (_kind, etag) => {
    const fetchImpl = vi.fn<typeof fetch>(() => Promise.resolve(etagResponse({ config, etag: '"next"' })))
    await expect(saveRepoConfig({ repo, fetchImpl }, config, etag)).rejects.toThrow(
      'Load the repository configuration before saving.',
    )
    expect(fetchImpl).not.toHaveBeenCalled()
  })

  it.each([
    ['a quoted empty opaque tag', '""'],
    ['a comma inside a quoted tag', '"/a,b"'],
    ['obs-text inside a quoted tag', '"caf\xE9"'],
  ])('accepts %s as an outgoing If-Match and sends it verbatim', async (_kind, etag) => {
    const fetchImpl = vi.fn<typeof fetch>(() => Promise.resolve(etagResponse({ config, etag: '"next"' })))
    const saved = await saveRepoConfig({ repo, fetchImpl }, config, etag)
    expect(saved.etag).toBe('"next"')
    expect(fetchImpl).toHaveBeenCalledTimes(1)
    const [url, init] = fetchImpl.mock.calls[0] ?? []
    expect([url, init?.method, new Headers(init?.headers).get('If-Match')]).toEqual([path, 'PUT', etag])
  })

  it.each([400, 409, 500])('preserves HTTP %s and its bounded, redacted cause without a replay', async (status) => {
    const fetchImpl = vi.fn<typeof fetch>(async () =>
      Response.json(
        { error: { code: 'save_error', message: `configuration changed\n token=${SECRET} ${'z'.repeat(300)}` } },
        { status },
      ),
    )
    const outcome = await saveRepoConfig({ repo, fetchImpl }, config, '"base"').catch((cause) => cause)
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
