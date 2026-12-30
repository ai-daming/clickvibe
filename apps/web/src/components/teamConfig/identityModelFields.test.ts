// Unit tests for the #1087 helpers: the shape validators (mirrors of
// protocol.ValidIdentityCLI/Model/Effort) and the #1079 CLI /
// model-catalog observation aggregation across online Runners only.
import { describe, expect, it } from 'vitest'
import {
  validIdentityCLI,
  validIdentityEffort,
  validIdentityModel,
} from './identityModelFields'
import { aggregateCLIObservations } from './identityCLIObservation'
import type { RunnerStatusView } from '../../api/types'

describe('shape validators', () => {
  it('accepts well-formed identity tokens', () => {
    expect(validIdentityCLI('codex')).toBe(true)
    expect(validIdentityCLI('claude-code')).toBe(true)
    expect(validIdentityCLI('Codex')).toBe(false)
    expect(validIdentityCLI('cod ex')).toBe(false)
    expect(validIdentityCLI('')).toBe(false)
  })

  it('accepts at most one slash in model names', () => {
    expect(validIdentityModel('glm-5.3')).toBe(true)
    expect(validIdentityModel('zai-coding-cn/glm-5.3')).toBe(true)
    expect(validIdentityModel('a/b/c')).toBe(false)
    expect(validIdentityModel('/leading')).toBe(false)
    expect(validIdentityModel('')).toBe(false)
    expect(validIdentityModel('x'.repeat(129))).toBe(false)
  })

  it('accepts effort words starting with a lowercase letter', () => {
    expect(validIdentityEffort('high')).toBe(true)
    expect(validIdentityEffort('minimal')).toBe(true)
    expect(validIdentityEffort('High')).toBe(false)
    expect(validIdentityEffort('')).toBe(false)
  })
})

function runner(
  id: string,
  online: boolean,
  cliTools?: NonNullable<RunnerStatusView['capabilities']>['cli_tools'],
  catalog?: NonNullable<RunnerStatusView['capabilities']>['model_catalog'],
): RunnerStatusView {
  return {
    id,
    capacity: 1,
    active: 0,
    version: 'test',
    started_at: '2026-01-01T00:00:00Z',
    last_seen: '2026-01-01T00:00:00Z',
    online,
    ...(cliTools === undefined && catalog === undefined
      ? {}
      : {
          capabilities: {
            ...(cliTools !== undefined ? { cli_tools: cliTools } : {}),
            ...(catalog !== undefined ? { model_catalog: catalog } : {}),
          },
        }),
  } as RunnerStatusView
}

describe('aggregateCLIObservations', () => {
  it('counts available/unavailable/unknown per CLI across online runners only', () => {
    const agg = aggregateCLIObservations([
      runner('r1', true, [
        { name: 'codex', state: 'available' },
        { name: 'claude', state: 'unavailable', reason: 'not-found' },
      ]),
      runner('r2', true, [{ name: 'codex', state: 'available' }]),
      // Offline: never counted as a current fact.
      runner('r3', false, [{ name: 'pi', state: 'available' }]),
    ])
    expect(agg.cliObserved).toBe(true)
    expect(agg.onlineRunners).toBe(2)
    const byId = new Map(agg.clis.map((c) => [c.id, c]))
    expect(byId.get('codex')).toEqual({ id: 'codex', available: 2, unavailable: 0, unknown: 0 })
    expect(byId.get('claude')).toEqual({ id: 'claude', available: 0, unavailable: 1, unknown: 1 })
    // pi only appeared on an offline Runner: reported-list absence on the
    // online ones keeps it unknown, never available.
    expect(byId.get('pi')).toEqual({ id: 'pi', available: 0, unavailable: 0, unknown: 2 })
  })

  it('keeps unknown observations and absent trusted CLIs as unknown', () => {
    const agg = aggregateCLIObservations([
      runner('r1', true, [{ name: 'codex', state: 'unknown', reason: 'probe-failed' }]),
    ])
    const byId = new Map(agg.clis.map((c) => [c.id, c]))
    expect(byId.get('codex')!.unknown).toBe(1)
    expect(byId.get('claude')!.unknown).toBe(1)
    expect(byId.get('pi')!.unknown).toBe(1)
  })

  it('unions the model catalog per CLI and treats an empty entry as no models', () => {
    const agg = aggregateCLIObservations([
      runner(
        'r1',
        true,
        [{ name: 'codex', state: 'available' }],
        [{ cli: 'codex', models: ['gpt-5.4', 'gpt-5.3'] }],
      ),
      runner('r2', true, undefined, [{ cli: 'codex', models: ['gpt-5.4'] }, { cli: 'pi', models: [] }]),
    ])
    expect(agg.catalogObserved).toBe(true)
    expect(agg.catalog).toEqual([
      { cli: 'codex', models: ['gpt-5.3', 'gpt-5.4'] },
      { cli: 'pi', models: [] },
    ])
  })

  it('reports nothing observed for legacy runners or an empty list', () => {
    const legacy = aggregateCLIObservations([runner('legacy', true)])
    expect(legacy.cliObserved).toBe(false)
    expect(legacy.catalogObserved).toBe(false)
    expect(legacy.onlineRunners).toBe(1)
    expect(legacy.clis.map((c) => [c.available, c.unavailable, c.unknown])).toEqual([
      [0, 0, 0],
      [0, 0, 0],
      [0, 0, 0],
    ])
    const empty = aggregateCLIObservations([])
    expect(empty.cliObserved).toBe(false)
    expect(empty.onlineRunners).toBe(0)
  })
})
