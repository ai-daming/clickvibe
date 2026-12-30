// Unit tests for the #1087 helpers: the shape validators (mirrors of
// protocol.ValidIdentityCLI/Model/Effort) and the #1079 CLI /
// model-catalog observation aggregation across online Runners only.
import { describe, expect, it } from 'vitest'
import {
  validIdentityCLI,
  validIdentityEffort,
  validIdentityModel,
} from './identityModelFields'
import { aggregateCLIObservations, cliKnownUnavailable } from './identityCLIObservation'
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
    expect(byId.get('codex')).toEqual({
      id: 'codex',
      available: 2,
      unavailable: 0,
      unknown: 0,
      notReported: 0,
    })
    expect(byId.get('claude')).toEqual({
      id: 'claude',
      available: 0,
      unavailable: 1,
      unknown: 1,
      notReported: 0,
    })
    // pi only appeared on an offline Runner: reported-list absence on the
    // online ones keeps it unknown, never available.
    expect(byId.get('pi')).toEqual({
      id: 'pi',
      available: 0,
      unavailable: 0,
      unknown: 2,
      notReported: 0,
    })
  })

  it('keeps 缺报 (no cli_tools report) apart from unknown and known unavailable', () => {
    const agg = aggregateCLIObservations([
      runner('r1', true, [{ name: 'claude', state: 'unavailable', reason: 'not-found' }]),
      runner('r2', true, [{ name: 'codex', state: 'available' }]),
      // r3 online but reports nothing: 缺报 for every CLI, never folded
      // into unknown or unavailable.
      runner('r3', true),
    ])
    const byId = new Map(agg.clis.map((c) => [c.id, c]))
    // r2 reports a list without claude: that is unknown (not 缺报);
    // r3 reports no list at all: that is 缺报 (not unknown).
    expect(byId.get('claude')).toEqual({
      id: 'claude',
      available: 0,
      unavailable: 1,
      unknown: 1,
      notReported: 1,
    })
    expect(byId.get('codex')).toEqual({
      id: 'codex',
      available: 1,
      unavailable: 0,
      unknown: 1,
      notReported: 1,
    })
    expect(byId.get('pi')).toEqual({
      id: 'pi',
      available: 0,
      unavailable: 0,
      unknown: 2,
      notReported: 1,
    })
    // One explicit unavailable plus unknown and 缺报 is not known
    // unavailable.
    expect(cliKnownUnavailable(byId.get('claude')!)).toBe(false)
  })

  it('marks a CLI known unavailable only when every online Runner explicitly says so', () => {
    const agg = aggregateCLIObservations([
      runner('r1', true, [{ name: 'claude', state: 'unavailable', reason: 'not-found' }]),
      runner('r2', true, [{ name: 'claude', state: 'unavailable', reason: 'timeout' }]),
    ])
    const claude = agg.clis.find((c) => c.id === 'claude')!
    expect(claude).toEqual({ id: 'claude', available: 0, unavailable: 2, unknown: 0, notReported: 0 })
    expect(cliKnownUnavailable(claude)).toBe(true)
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

  it('counts model options on the same Runner only: no cross-counting between CLI state and catalog', () => {
    // r1: codex available but does NOT list the model.
    // r2: lists the model but reports codex 'unknown' (CLI not confirmed).
    const agg = aggregateCLIObservations([
      runner(
        'r1',
        true,
        [{ name: 'codex', state: 'available' }],
        [{ cli: 'codex', models: ['gpt-5.3'] }],
      ),
      runner(
        'r2',
        true,
        [{ name: 'codex', state: 'unknown', reason: 'probe-failed' }],
        [{ cli: 'codex', models: ['gpt-5.4'] }],
      ),
    ])
    const codex = agg.catalog.find((c) => c.cli === 'codex')!
    const byModel = new Map(codex.entries.map((e) => [e.model, e]))
    // gpt-5.4: listed only by r2 whose codex is not confirmed available —
    // never cross-counted with r1's available CLI.
    expect(byModel.get('gpt-5.4')).toEqual({
      model: 'gpt-5.4',
      cliAvailableListed: 0,
      listedCLINotAvailable: 1,
      cliAvailableNotListed: 1,
    })
    // gpt-5.3: listed by the one Runner that also reports codex available.
    expect(byModel.get('gpt-5.3')).toEqual({
      model: 'gpt-5.3',
      cliAvailableListed: 1,
      listedCLINotAvailable: 0,
      cliAvailableNotListed: 0,
    })
  })

  it('keeps a 缺报 Runner out of the model counts', () => {
    const agg = aggregateCLIObservations([
      runner(
        'r1',
        true,
        [{ name: 'codex', state: 'available' }],
        [{ cli: 'codex', models: ['gpt-5.3'] }],
      ),
      runner('r2', true, [{ name: 'codex', state: 'available' }]),
      runner('r3', true),
    ])
    const codex = agg.catalog.find((c) => c.cli === 'codex')!
    expect(codex.entries).toEqual([
      { model: 'gpt-5.3', cliAvailableListed: 1, listedCLINotAvailable: 0, cliAvailableNotListed: 1 },
    ])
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
    const codex = agg.catalog.find((c) => c.cli === 'codex')!
    expect(codex.models).toEqual(['gpt-5.3', 'gpt-5.4'])
    expect(agg.catalog.find((c) => c.cli === 'pi')!.models).toEqual([])
  })

  it('reports nothing observed for legacy runners or an empty list', () => {
    const legacy = aggregateCLIObservations([runner('legacy', true)])
    expect(legacy.cliObserved).toBe(false)
    expect(legacy.catalogObserved).toBe(false)
    expect(legacy.onlineRunners).toBe(1)
    expect(legacy.clis.map((c) => [c.available, c.unavailable, c.unknown, c.notReported])).toEqual([
      [0, 0, 0, 1],
      [0, 0, 0, 1],
      [0, 0, 0, 1],
    ])
    const empty = aggregateCLIObservations([])
    expect(empty.cliObserved).toBe(false)
    expect(empty.onlineRunners).toBe(0)
  })
})
