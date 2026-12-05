import { describe, expect, it } from 'vitest'

import {
  describeLoginFailure,
  describeSessionFailure,
  isRetryable,
  networkFailure,
  parseDaemonError,
  redactSecrets,
  toSingleLine,
} from './api-error'

const TOKEN = 'fixture-secret-token-123456'

describe('toSingleLine', () => {
  it('collapses whitespace and control characters', () => {
    expect(toSingleLine('line1\nline2\r\n\tline3')).toBe('line1 line2 line3')
  })

  it('bounds extremely long diagnostics', () => {
    const bounded = toSingleLine('x'.repeat(10_000))
    expect(bounded.length).toBeLessThanOrEqual(280)
    expect(bounded.endsWith('…')).toBe(true)
  })
})

describe('redactSecrets', () => {
  it('replaces exact token occurrences', () => {
    const out = redactSecrets('probe fixture-secret-token-123456 tail', TOKEN)
    expect(out).toBe('probe *** tail')
    expect(out).not.toContain(TOKEN)
  })

  it('redacts Bearer credentials in echoed headers', () => {
    const out = redactSecrets('authorization: Bearer abcdef1234567890 fed', TOKEN)
    expect(out).toBe('authorization: Bearer *** fed')
  })

  it('redacts credential-shaped key/value diagnostics', () => {
    const out = redactSecrets('failed with token=hunter2 and "api_key":"abcd1234", status ok', TOKEN)
    expect(out).not.toContain('hunter2')
    expect(out).not.toContain('abcd1234')
  })

  it('leaves short normal words alone', () => {
    expect(redactSecrets('internal error while waiting', '')).toBe('internal error while waiting')
  })

  it('redacts token-prefixed bearer credentials the old guard leaked', () => {
    expect(redactSecrets('Authorization: Bearer token-other-secret; denied', TOKEN)).toBe(
      'Authorization: Bearer ***; denied',
    )
    expect(redactSecrets('Bearer token.foo rejected', TOKEN)).toBe('Bearer *** rejected')
    expect(redactSecrets('Bearer token+foo rejected', TOKEN)).toBe('Bearer *** rejected')
    expect(redactSecrets('Bearer token_foo rejected', TOKEN)).toBe('Bearer *** rejected')
    expect(redactSecrets('Bearer token-abc123def456, retry', TOKEN)).toBe('Bearer ***, retry')
  })

  it('preserves the plaintext word token after bearer', () => {
    expect(redactSecrets('missing or invalid bearer token.', TOKEN)).toBe('missing or invalid bearer token.')
    expect(redactSecrets('missing bearer token; header required', TOKEN)).toBe('missing bearer token; header required')
    expect(redactSecrets('send the bearer token) again', TOKEN)).toBe('send the bearer token) again')
    expect(redactSecrets('Bearer token! Retry', TOKEN)).toBe('Bearer token! Retry')
  })

  it('keeps unrelated token prose readable', () => {
    const guidance = 'token-based rotation is on; token expired; send the bearer token'
    expect(redactSecrets(guidance, TOKEN)).toBe(guidance)
  })

  it('redacts common-form and quoted bearer credentials', () => {
    expect(redactSecrets('authorization: Bearer abcdef1234567890 fed', TOKEN)).toBe('authorization: Bearer *** fed')
    expect(redactSecrets('authorization: Bearer "tok-ab12cd34ef56"; done', TOKEN)).toBe(
      'authorization: Bearer ***; done',
    )
  })

  it('keeps credential-shaped timeout guidance bounded, single line and readable', () => {
    const failure = networkFailure(new Error(`deadline hit for Bearer token-abc123def456\n${'x'.repeat(400)}`), TOKEN)
    expect(failure.kind).toBe('network')
    if (failure.kind !== 'network') return expect.fail()
    expect(failure.cause).not.toContain('token-abc123def456')
    expect(failure.cause).toContain('deadline hit')
    expect(failure.cause).not.toContain('\n')
    expect(failure.cause.length).toBeLessThanOrEqual(160)
  })
})

describe('parseDaemonError', () => {
  it('maps 401 onto the unauthorized kind', () => {
    expect(parseDaemonError(401, '{"error":{"code":"unauthorized"}}', TOKEN)).toMatchObject({
      kind: 'unauthorized',
      code: 'unauthorized',
    })
  })

  it('parses the nested daemon error.code/message payload', () => {
    const body = JSON.stringify({ error: { code: 'internal_error', message: 'internal error' } })
    const failure = parseDaemonError(500, body, TOKEN)
    expect(failure).toEqual({ kind: 'server', status: 500, code: 'internal_error', message: 'internal error' })
  })

  it('falls back to a diagnostic for an unexpected error body', () => {
    const body = `gateway explosion\n${TOKEN}\n${'y'.repeat(2000)}`
    const failure = parseDaemonError(502, body, TOKEN)
    expect(failure.kind).toBe('malformed')
    if (failure.kind !== 'malformed') return
    expect(failure.message).not.toContain(TOKEN)
    expect(failure.message).not.toContain('gateway explosion')
    expect(failure.message.length).toBeLessThanOrEqual(280)
  })

  it('flags documented-shape violations as malformed', () => {
    const failure = parseDaemonError(500, '{"unexpected":true}', TOKEN)
    expect(failure.kind).toBe('malformed')
  })
})

describe('networkFailure', () => {
  it('maps fetch TypeErrors onto a bounded actionable cause', () => {
    const failure = networkFailure(new TypeError('Failed to fetch'), TOKEN)
    expect(failure.kind).toBe('network')
    if (failure.kind !== 'network') return
    expect(failure.cause).toBe('Failed to fetch')
  })

  it('keeps foreign error messages single line', () => {
    const failure = networkFailure(new Error('boom\nboom'), TOKEN)
    if (failure.kind !== 'network') return expect.fail()
    expect(failure.cause).toBe('boom boom')
  })
})

describe('isRetryable', () => {
  it('retries 5xx and network failures only', () => {
    expect(isRetryable({ kind: 'server', status: 500, code: 'x', message: 'y' })).toBe(true)
    expect(isRetryable({ kind: 'server', status: 400, code: 'x', message: 'y' })).toBe(false)
    expect(isRetryable({ kind: 'network', cause: 'x' })).toBe(true)
    expect(isRetryable({ kind: 'unauthorized' })).toBe(false)
  })
})

describe('describeLoginFailure', () => {
  it('names the 401 recovery action', () => {
    const message = describeLoginFailure({ kind: 'unauthorized' })
    expect(message).toContain('401')
    expect(message).toContain('token')
    expect(message).toContain('try again')
  })

  it('surfaces the daemon code and message for 5xx without swallowing them', () => {
    const message = describeLoginFailure({
      kind: 'server',
      status: 503,
      code: 'backends_unavailable',
      message: 'runners offline',
    })
    expect(message).toContain('503')
    expect(message).toContain('backends_unavailable')
    expect(message).toContain('runners offline')
  })

  it('guides on network failures', () => {
    const message = describeLoginFailure({ kind: 'network', cause: 'request failed before a response was received' })
    expect(message).toContain('Cannot reach the daemon')
    expect(message).toContain('daemon is running')
  })

  it('explains malformed responses', () => {
    const message = describeLoginFailure({ kind: 'malformed', status: 200, message: 'body was not JSON: <html>' })
    expect(message).toContain('unexpected response')
    expect(message).toContain('<html>')
  })
})

describe('describeSessionFailure', () => {
  it('asks for an explicit sign-in on 401', () => {
    const message = describeSessionFailure({ kind: 'unauthorized' })
    expect(message).toContain('Sign in again')
  })
})
