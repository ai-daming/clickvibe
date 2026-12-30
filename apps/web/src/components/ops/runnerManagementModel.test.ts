import { describe, expect, it } from 'vitest'
import { normalizeRunnerCapabilities } from './runnerCapabilities'
import {
  buildPathEntries,
  hasRedactedEntry,
  isRedactedPath,
  countOnlineCapable,
  listCLIChoices,
  listModelChoices,
  matchModelOnRunner,
  normalizeModelsConfig,
  normalizeRunnerPathConfig,
  normalizeRunnerPathWriteResult,
  observationText,
  reasonName,
  unknownOnlineCapabilityCount,
} from './runnerManagementModel'
import type { RuntimeRunner } from './runtimeModel'

// Issue #1088 targeted unit coverage for the pure management model: #1079
// capability parsing, #1082 model/path shaping, and the online-capability
// match counts that drive option labels and mismatch warnings.

function runner(patch: Partial<RuntimeRunner> = {}): RuntimeRunner {
  return {
    id: 'r1',
    name: 'r1',
    online: true,
    capabilities: {
      platform: { goos: 'linux', goarch: 'amd64' },
      cli_tools: [
        {
          name: 'codex',
          state: 'available',
          version: '0.180.0',
          auth: { state: 'configured' },
          sandbox: { state: 'available' },
        },
      ],
      model_catalog: [{ cli: 'codex', models: ['gpt-x'] }],
    },
    ...patch,
  }
}

describe('normalizeRunnerCapabilities #1079 fields', () => {
  it('parses valid CLI probes, model catalog and custom paths while keeping malformed parts unknown', () => {
    const result = normalizeRunnerCapabilities({
      cli_tools: [
        {
          name: 'codex',
          state: 'available',
          version: '0.180.0',
          auth: { state: 'configured' },
          sandbox: { state: 'available' },
        },
        {
          name: 'claude',
          state: 'unavailable',
          reason: 'sandbox-refused',
          auth: { state: 'missing' },
          sandbox: { state: 'unavailable', reason: 'sandbox-refused' },
        },
        { name: 'evil', state: 'available' },
        { name: 'pi', state: 'unknown', reason: 'bogus reason' },
        { name: 'pi', state: 'available', auth: { state: 'unknown' } },
      ],
      model_catalog: [
        { cli: 'codex', models: ['gpt-x', 'anthropic/claude-sonnet-4'] },
        { cli: 'claude' },
        { cli: 'pi', models: ['/abs/path'] },
      ],
      custom_paths: [
        { kind: 'toolchain', index: 0, state: 'available', tools: [{ name: 'go', version: '1.24.2' }] },
        { kind: 'cli', index: 0, state: 'unavailable', reason: 'path-invalid' },
        { kind: 'cli', index: 1, state: 'available', reason: 'probe-failed' },
        { kind: 'cli', index: 2, state: 'unknown', reason: 'probe-failed' },
      ],
    })
    expect(result.capabilities!.cli_tools).toEqual([
      {
        name: 'codex',
        state: 'available',
        version: '0.180.0',
        auth: { state: 'configured' },
        sandbox: { state: 'available' },
      },
      {
        name: 'claude',
        state: 'unavailable',
        reason: 'sandbox-refused',
        auth: { state: 'missing' },
        sandbox: { state: 'unavailable', reason: 'sandbox-refused' },
      },
    ])
    expect(result.capabilities!.model_catalog).toEqual([
      { cli: 'codex', models: ['gpt-x', 'anthropic/claude-sonnet-4'] },
      { cli: 'claude', models: [] },
    ])
    expect(result.capabilities!.custom_paths).toEqual([
      { kind: 'toolchain', index: 0, state: 'available', tools: [{ name: 'go', version: '1.24.2' }] },
      { kind: 'cli', index: 0, state: 'unavailable', reason: 'path-invalid' },
      { kind: 'cli', index: 2, state: 'unknown', reason: 'probe-failed' },
    ])
    expect(result.invalidFields).toEqual(
      expect.arrayContaining(['CLI 探针能力', '模型清单能力', '自定义路径能力']),
    )
  })

  it('keeps a wholly malformed list unknown instead of an observed empty list', () => {
    const result = normalizeRunnerCapabilities({
      cli_tools: [{ name: 'evil', state: 'available' }],
      model_catalog: 'not-an-array',
      custom_paths: [{ kind: 'toolchain', index: -1, state: 'available' }],
    })
    expect(result.capabilities!.cli_tools).toBeUndefined()
    expect(result.capabilities!.model_catalog).toBeUndefined()
    expect(result.capabilities!.custom_paths).toBeUndefined()
  })
})

describe('normalizeRunnerCapabilities #1132 runtime-missing', () => {
  it('accepts runtime-missing on CLI tools, sandbox sub-observations and custom paths', () => {
    const result = normalizeRunnerCapabilities({
      cli_tools: [
        {
          name: 'codex',
          state: 'unavailable',
          reason: 'runtime-missing',
          auth: { state: 'configured' },
          sandbox: { state: 'unavailable', reason: 'runtime-missing' },
        },
      ],
      custom_paths: [{ kind: 'toolchain', index: 0, state: 'unavailable', reason: 'runtime-missing' }],
    })
    expect(result.capabilities!.cli_tools).toEqual([
      {
        name: 'codex',
        state: 'unavailable',
        reason: 'runtime-missing',
        auth: { state: 'configured' },
        sandbox: { state: 'unavailable', reason: 'runtime-missing' },
      },
    ])
    expect(result.capabilities!.custom_paths).toEqual([
      { kind: 'toolchain', index: 0, state: 'unavailable', reason: 'runtime-missing' },
    ])
    expect(result.invalidFields).toEqual([])
  })

  it('keeps an untrusted unavailable reason degraded to unavailable without echoing it, and keeps valid siblings', () => {
    const result = normalizeRunnerCapabilities({
      cli_tools: [
        { name: 'codex', state: 'unavailable', reason: 'future-reason', sandbox: { state: 'unavailable', reason: 'future-reason' } },
        { name: 'claude', state: 'available', version: '1.0', auth: { state: 'configured' }, sandbox: { state: 'available' } },
      ],
      custom_paths: [
        { kind: 'cli', index: 0, state: 'unavailable', reason: 'future-reason' },
        { kind: 'toolchain', index: 0, state: 'available', tools: [{ name: 'go' }] },
      ],
    })
    expect(result.capabilities!.cli_tools).toEqual([
      { name: 'codex', state: 'unavailable', sandbox: { state: 'unavailable' } },
      { name: 'claude', state: 'available', version: '1.0', auth: { state: 'configured' }, sandbox: { state: 'available' } },
    ])
    expect(result.capabilities!.custom_paths).toEqual([
      { kind: 'cli', index: 0, state: 'unavailable' },
      { kind: 'toolchain', index: 0, state: 'available', tools: [{ name: 'go' }] },
    ])
  })

  it('diagnoses a runtime-missing CLI as unavailable with the fixed Chinese reason name', () => {
    const rt = runner({
      id: 'rt',
      capabilities: {
        cli_tools: [
          { name: 'codex', state: 'unavailable', reason: 'runtime-missing', auth: { state: 'configured' }, sandbox: { state: 'available' } },
        ],
        model_catalog: [{ cli: 'codex', models: ['gpt-x'] }],
      },
    })
    expect(matchModelOnRunner(rt, { cli: 'codex', model: 'gpt-x' })).toEqual({
      state: 'unavailable',
      reason: 'CLI codex 不可用（缺少运行依赖）',
    })
  })
})

describe('reasonName #1132 prototype-key guard', () => {
  it('degrades non-own keys (prototype members) to the fixed fallback text', () => {
    for (const reason of ['toString', 'constructor', '__proto__', 'hasOwnProperty']) {
      expect(reasonName(reason)).toBe('原因未记录')
      expect(observationText({ state: 'unavailable', reason })).toBe(
        `不可用（原因未记录）`,
      )
    }
  })

  it('still maps every own allow-list key', () => {
    expect(reasonName('runtime-missing')).toBe('缺少运行依赖')
    expect(reasonName('not-found')).toBe('未找到可执行文件')
    expect(reasonName(undefined)).toBe('原因未记录')
    expect(reasonName('')).toBe('原因未记录')
  })
})

describe('model matching and online-capability counts #1082', () => {
  const oldRunner = runner({ id: 'old', capabilities: {} })
  const offline = runner({ id: 'off', online: false })
  const sandboxRefused = runner({
    id: 'sandbox',
    capabilities: {
      cli_tools: [
        {
          name: 'codex',
          state: 'available',
          auth: { state: 'configured' },
          sandbox: { state: 'unavailable', reason: 'sandbox-refused' },
        },
      ],
      model_catalog: [{ cli: 'codex', models: ['gpt-x'] }],
    },
  })
  const noModel = runner({
    id: 'nomodel',
    capabilities: {
      cli_tools: [
        {
          name: 'codex',
          state: 'available',
          auth: { state: 'configured' },
          sandbox: { state: 'available' },
        },
      ],
    },
  })

  it('counts only online Runners with CLI, auth, sandbox and model concluded available', () => {
    const all = [runner({ id: 'ok' }), oldRunner, offline, sandboxRefused, noModel]
    expect(countOnlineCapable(all, { cli: 'codex', model: 'gpt-x' })).toEqual({
      available: 1,
      online: 4,
    })
    expect(countOnlineCapable(all, { cli: 'codex' })).toEqual({ available: 2, online: 4 })
    expect(matchModelOnRunner(oldRunner, { cli: 'codex', model: 'gpt-x' }).state).toBe('unknown')
    expect(matchModelOnRunner(offline, { cli: 'codex', model: 'gpt-x' }).state).toBe('offline')
    expect(matchModelOnRunner(sandboxRefused, { cli: 'codex', model: 'gpt-x' }).reason).toContain(
      '沙箱自检未通过',
    )
    expect(matchModelOnRunner(runner(), { cli: 'codex', model: 'missing' })).toEqual({
      state: 'unavailable',
      reason: '缺少模型 missing',
    })
    expect(unknownOnlineCapabilityCount(all)).toBe(1)
  })

  it('builds CLI-first option labels with accurate online counts and keeps saved absent values', () => {
    const all = [runner({ id: 'ok' }), oldRunner, sandboxRefused]
    const cli = listCLIChoices(all, 'custom-cli')
    expect(cli.find((o) => o.value === 'codex')?.label).toBe('codex（1/3 台在线 Runner 可用）')
    expect(cli.find((o) => o.value === 'custom-cli')?.label).toBe(
      'custom-cli（0/3 台在线 Runner 可用）',
    )
    const models = listModelChoices(all, 'codex', 'saved-model')
    expect(models.map((o) => o.label)).toEqual([
      'gpt-x（1/3 台在线 Runner 可用）',
      'saved-model（0/3 台在线 Runner 可用）',
    ])
  })
})

describe('model and path contract normalization #1082', () => {
  it('normalizes model config and flags a malformed global tier instead of treating it as unset', () => {
    const badGlobal = normalizeModelsConfig({
      global: { cli: 'bad cli', model: 'gpt-x' },
      projects: { demo: { cli: 'codex', model: 'gpt-x' } },
      runners: { r1: null, r2: { cli: 'claude', model: 'claude-x', effort: 'high' } },
    })
    expect(badGlobal?.globalInvalid).toBe(true)
    expect(badGlobal?.config.global).toBeNull()
    expect(badGlobal?.config.projects).toEqual({ demo: { cli: 'codex', model: 'gpt-x' } })
    expect(badGlobal?.config.runners).toEqual({ r2: { cli: 'claude', model: 'claude-x', effort: 'high' } })
    expect(normalizeModelsConfig(null)).toBeNull()
  })

  it('normalizes pushed path configs and rejects malformed/mismatched result shapes', () => {
    const ok = normalizeRunnerPathConfig({
      runner_id: 'r1',
      online: true,
      paths_support: true,
      revision: 4,
      paths: [{ kind: 'cli', index: 0, path: '~/.local/bin/pi' }],
      last_report: {
        revision: 4,
        current: true,
        at: '2026-12-20T00:00:00Z',
        results: [{ kind: 'cli', index: 0, state: 'available', tools: [{ name: 'pi', version: '0.9.1' }] }],
      },
    })
    expect(ok?.paths[0]).toEqual({ kind: 'cli', index: 0, path: '~/.local/bin/pi' })
    expect(ok?.last_report?.current).toBe(true)
    expect(normalizeRunnerPathConfig({ ...ok, paths: [{ kind: 'bad', index: 0, path: '/x' }] })).toBeNull()
    expect(
      normalizeRunnerPathConfig({
        ...ok,
        last_report: {
          revision: 4,
          current: true,
          results: [{ kind: 'cli', index: 0, state: 'unavailable' }],
        },
      }),
    ).toBeNull()
    expect(normalizeRunnerPathWriteResult({ runner_id: 'r1', revision: 2, status: 'unknown' })).toBeNull()
    expect(
      normalizeRunnerPathWriteResult({ runner_id: 'r1', revision: 2, status: 'offline', diagnostic: 'x' }),
    ).toEqual({ runner_id: 'r1', revision: 2, status: 'offline', diagnostic: 'x' })
  })

  it('assigns contiguous per-kind path indexes matching the Server downlink contract', () => {
    expect(
      buildPathEntries([
        { kind: 'toolchain', path: ' /a ' },
        { kind: 'cli', path: '/b' },
        { kind: 'toolchain', path: '/c' },
      ]),
    ).toEqual([
      { kind: 'toolchain', index: 0, path: '/a' },
      { kind: 'cli', index: 0, path: '/b' },
      { kind: 'toolchain', index: 1, path: '/c' },
    ])
  })

  it('detects [redacted] placeholder paths so full-replacement saves can refuse them', () => {
    expect(isRedactedPath('[redacted]')).toBe(true)
    expect(isRedactedPath(' [redacted] ')).toBe(true)
    expect(isRedactedPath('/opt/tools/bin')).toBe(false)
    expect(isRedactedPath(undefined)).toBe(false)
    expect(hasRedactedEntry([{ kind: 'toolchain', path: '/a' }])).toBe(false)
    expect(hasRedactedEntry([{ kind: 'toolchain', path: '/a' }, { kind: 'cli', path: '[redacted]' }])).toBe(true)
  })
})
