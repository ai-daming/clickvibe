import assert from 'node:assert/strict'
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from 'node:fs'
import os from 'node:os'
import path from 'node:path'
import { describe, it } from 'node:test'
import {
  discoverDriverModels,
  parseAcpSessionModels,
  parseClaudeSettingsModels,
  parseCodexConfigDefaultModel,
  parseCodexModelsCache,
  parsePiListModelsOutput,
} from '../src/config/models.ts'
import { ConfigStore } from '../src/config/store.ts'

describe('Model catalog discovery and config clearing', () => {
  it('parses Codex models_cache.json and config.toml accurately', async () => {
    const dir = mkdtempSync(path.join(os.tmpdir(), 'clickvibe-codex-models-'))
    const codexDir = path.join(dir, '.codex')
    mkdirSync(codexDir, { recursive: true })
    writeFileSync(path.join(codexDir, 'config.toml'), 'model = "gpt-6.2-sol"\n', 'utf8')
    writeFileSync(
      path.join(codexDir, 'models_cache.json'),
      JSON.stringify({
        models: [
          {
            slug: 'gpt-6.2-sol',
            display_name: 'GPT-6.2-Sol',
            visibility: 'list',
            supported_reasoning_levels: [{ effort: 'low' }, { effort: 'high' }],
          },
          {
            slug: 'hidden-model',
            display_name: 'Hidden',
            visibility: 'hide',
          },
        ],
      }),
      'utf8',
    )

    try {
      assert.equal(parseCodexConfigDefaultModel('model = "gpt-6.2-sol"'), 'gpt-6.2-sol')
      const parsed = parseCodexModelsCache(
        JSON.stringify({ models: [{ slug: 'gpt-6.2-sol', display_name: 'GPT-6.2-Sol', visibility: 'list' }] }),
      )
      assert.equal(parsed.length, 1)
      assert.equal(parsed[0].id, 'gpt-6.2-sol')

      const catalog = await discoverDriverModels('codex', { homeDir: dir })
      assert.equal(catalog.source, 'cache')
      assert.equal(catalog.defaultModel, 'gpt-6.2-sol')
      assert.equal(catalog.models.length, 1)
      assert.deepEqual(catalog.models[0].reasoningLevels, ['low', 'high'])
    } finally {
      rmSync(dir, { recursive: true, force: true })
    }
  })

  it('parses Pi --list-models table output into provider-grouped options', () => {
    const sample = [
      'provider        model                                  context  max-out  thinking  images',
      'aicodewith      GLM-5.3-Flash-EXL3                     200K     65.5K    yes       no',
      'huggingface     deepseek-ai/DeepSeek-V4-Pro            1.0M     393.2K   yes       no',
    ].join('\n')
    const models = parsePiListModelsOutput(sample)
    assert.equal(models.length, 2)
    assert.equal(models[0].id, 'aicodewith/GLM-5.3-Flash-EXL3')
    assert.equal(models[0].group, 'aicodewith')
    assert.equal(models[1].id, 'huggingface/deepseek-ai/DeepSeek-V4-Pro')
  })

  it('parses ACP session configOptions for models and thought levels', () => {
    const catalog = parseAcpSessionModels('acp:agy', {
      configOptions: [
        {
          id: 'model',
          currentValue: 'gemini-4-neon',
          options: [
            { value: 'gemini-4-neon', name: 'Gemini 4 Neon' },
            { value: 'claude-opus-5-5', name: 'Claude Opus 5.5' },
          ],
        },
        {
          id: 'thought_level',
          currentValue: 'high',
          options: [
            { value: 'low', name: 'Low' },
            { value: 'high', name: 'High' },
          ],
        },
      ],
    })
    assert.equal(catalog.source, 'live')
    assert.equal(catalog.defaultModel, 'gemini-4-neon')
    assert.equal(catalog.models.length, 2)
    assert.equal(catalog.thoughtLevels?.length, 2)
  })

  it('parses Claude settings and DSH ctx.llm providers', async () => {
    const claude = parseClaudeSettingsModels(JSON.stringify({ model: 'opus[1m]' }))
    assert.equal(claude.defaultModel, 'opus[1m]')
    assert.ok(claude.models.some((m) => m.id === 'opus[1m]'))
    assert.ok(claude.models.some((m) => m.id === 'sonnet'))

    const dsh = await discoverDriverModels('dsh', {
      dshLlm: {
        listProviders: () => [{ id: 'deepseek', name: 'DeepSeek' }],
        listModels: async () => [
          { id: 'deepseek-reasoner', name: 'DeepSeek R1', reasoning: { efforts: ['low', 'high'] } },
        ],
      },
    })
    assert.equal(dsh.source, 'live')
    assert.equal(dsh.models.length, 1)
    assert.equal(dsh.models[0].group, 'DeepSeek')
    assert.deepEqual(dsh.models[0].reasoningLevels, ['low', 'high'])
  })

  it('clears stale preset/model when switching role driver or resetting model to default', () => {
    const dir = mkdtempSync(path.join(os.tmpdir(), 'clickvibe-cfg-clear-'))
    const store = new ConfigStore(dir)
    try {
      const switched = store.update({
        roles: { planner: { driver: 'codex', mode: 'plan' } },
      })
      assert.equal(switched.roles.planner.driver, 'codex')
      assert.equal(switched.roles.planner.preset, undefined)
      assert.equal(switched.roles.planner.model, undefined)

      store.update({ roles: { planner: { driver: 'codex', model: 'gpt-6.2-sol' } } })
      const cleared = store.update({ roles: { planner: { driver: 'codex', model: '' } } })
      assert.equal(cleared.roles.planner.model, undefined)
    } finally {
      rmSync(dir, { recursive: true, force: true })
    }
  })
})
