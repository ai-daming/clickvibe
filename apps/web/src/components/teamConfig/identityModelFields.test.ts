import { describe, expect, it } from 'vitest'
import {
  aggregateProviderLogins,
  validIdentityCLI,
  validIdentityEffort,
  validIdentityModel,
} from './identityModelFields'
import type { RunnerStatusView } from '../../api/types'

// Browser-side mirrors of apps/internal/protocol/identity.go token checks:
// each accepted/rejected class below matches the Go acceptance exactly
// (verified against ValidIdentityCLI / ValidIdentityModel /
// ValidIdentityEffort and their Go unit tests).

describe('validIdentityCLI', () => {
  it('accepts canonical and free-form lowercase tokens', () => {
    expect(validIdentityCLI('codex')).toBe(true)
    expect(validIdentityCLI('claude')).toBe(true)
    expect(validIdentityCLI('pi')).toBe(true)
    expect(validIdentityCLI('my-cli_2.0')).toBe(true)
    expect(validIdentityCLI('9lives')).toBe(true)
  })

  it('rejects malformed tokens', () => {
    expect(validIdentityCLI('')).toBe(false)
    expect(validIdentityCLI('Codex')).toBe(false)
    expect(validIdentityCLI('-cli')).toBe(false)
    expect(validIdentityCLI('.cli')).toBe(false)
    expect(validIdentityCLI('has space')).toBe(false)
    expect(validIdentityCLI('a'.repeat(65))).toBe(false)
  })
})

describe('validIdentityModel', () => {
  it('accepts bare names and provider/model pairs', () => {
    expect(validIdentityModel('sonnet')).toBe(true)
    expect(validIdentityModel('glm-5.3')).toBe(true)
    expect(validIdentityModel('claude-sonnet-4-5-20250929')).toBe(true)
    expect(validIdentityModel('zai-coding-cn/glm-5.3')).toBe(true)
  })

  it('rejects malformed identifiers', () => {
    expect(validIdentityModel('')).toBe(false)
    expect(validIdentityModel('a/b/c')).toBe(false)
    expect(validIdentityModel('/lead')).toBe(false)
    expect(validIdentityModel('glm ')).toBe(false)
    expect(validIdentityModel('a'.repeat(129))).toBe(false)
  })
})

describe('validIdentityEffort', () => {
  it('accepts named lowercase levels without fixing a vocabulary', () => {
    expect(validIdentityEffort('high')).toBe(true)
    expect(validIdentityEffort('xhigh')).toBe(true)
    expect(validIdentityEffort('minimal')).toBe(true)
    expect(validIdentityEffort('mid_2')).toBe(true)
  })

  it('rejects malformed tokens', () => {
    expect(validIdentityEffort('')).toBe(false)
    expect(validIdentityEffort('High')).toBe(false)
    expect(validIdentityEffort('1high')).toBe(false)
    expect(validIdentityEffort('a b')).toBe(false)
    expect(validIdentityEffort('a'.repeat(65))).toBe(false)
  })
})

function runner(
  id: string,
  online: boolean,
  modelLogins?: Array<{ id: string; state: string }>,
): RunnerStatusView {
  return {
    id,
    capacity: 1,
    active: 0,
    version: 'dev',
    started_at: '2026-01-01T00:00:00Z',
    last_seen: '2026-01-01T00:05:00Z',
    online,
    capabilities: modelLogins === undefined ? undefined : { model_logins: modelLogins as never },
  }
}

describe('aggregateProviderLogins', () => {
  it('counts ready/unavailable/unknown per fixed provider across online runners only', () => {
    const agg = aggregateProviderLogins([
      runner('r1', true, [{ id: 'openai', state: 'ready' }, { id: 'zhipu', state: 'ready' }]),
      runner('r2', true, [{ id: 'openai', state: 'unavailable' }]),
      runner('r3', true, [{ id: 'openai', state: 'ready' }]),
      runner('offline', false, [{ id: 'openai', state: 'ready' }]),
    ])
    expect(agg.observed).toBe(true)
    const openai = agg.providers.find((p) => p.id === 'openai')!
    expect(openai.ready).toBe(2)
    expect(openai.unavailable).toBe(1)
    expect(openai.unknown).toBe(0)
    const zhipu = agg.providers.find((p) => p.id === 'zhipu')!
    // r2/r3 reported no zhipu state: unknown, never inferred.
    expect(zhipu.ready).toBe(1)
    expect(zhipu.unknown).toBe(2)
    expect(agg.providers.find((p) => p.id === 'anthropic')!.unknown).toBe(3)
  })

  it('never presents zeros when no online runner reported any login observation', () => {
    const agg = aggregateProviderLogins([
      runner('legacy', true),
      runner('offline', false, [{ id: 'openai', state: 'ready' }]),
    ])
    expect(agg.observed).toBe(false)
    expect(agg.providers.every((p) => p.ready === 0)).toBe(true)
  })

  it('stays observed:false for an empty runner list', () => {
    expect(aggregateProviderLogins([]).observed).toBe(false)
  })
})
