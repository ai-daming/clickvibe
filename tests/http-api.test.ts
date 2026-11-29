import assert from 'node:assert/strict'
import { mkdtempSync, rmSync } from 'node:fs'
import type { IncomingMessage, ServerResponse } from 'node:http'
import os from 'node:os'
import path from 'node:path'
import { Readable } from 'node:stream'
import { describe, it } from 'node:test'
import { ConfigStore } from '../src/config/store.ts'
import { RoleRouter } from '../src/drivers/router.ts'
import type { AgentDriver } from '../src/drivers/types.ts'
import { WishEngine } from '../src/engine/wish-engine.ts'
import { type ApiDeps, handleClickVibeHttp } from '../src/host/http.ts'
import { GeneralDagPack } from '../src/packs/general-dag/index.ts'
import { SqliteWishStore } from '../src/store/sqlite-store.ts'

async function invokeApi(
  deps: ApiDeps,
  method: string,
  url: string,
  body?: unknown,
): Promise<{ status: number; json: Record<string, unknown> }> {
  const payload = body === undefined ? '' : JSON.stringify(body)
  const req = Readable.from(payload ? [Buffer.from(payload)] : []) as unknown as IncomingMessage
  req.method = method
  req.url = url

  let status = 200
  let rawBody = ''
  const res = {
    writeHead(code: number) {
      status = code
      return this
    },
    end(chunk?: string | Buffer) {
      if (chunk) rawBody += chunk.toString()
      return this
    },
  } as unknown as ServerResponse

  await handleClickVibeHttp(req, res, deps)
  return { status, json: JSON.parse(rawBody) as Record<string, unknown> }
}

describe('ClickVibe HTTP API', () => {
  it('supports hot-switching planner role via /config and running wish lifecycle', async () => {
    const dir = mkdtempSync(path.join(os.tmpdir(), 'clickvibe-http-'))
    const configStore = new ConfigStore(dir)
    const wishStore = new SqliteWishStore(path.join(dir, 'state.sqlite'))
    const usedDrivers: string[] = []

    const makeStub = (kind: 'acp' | 'codex' | 'dsh'): AgentDriver => ({
      kind,
      async run(req) {
        usedDrivers.push(`${req.role}:${kind}`)
        if (req.role === 'planner') {
          return {
            driver: kind,
            stopReason: 'completed',
            text: JSON.stringify({
              status: 'ready',
              contract: {
                goal: 'Create summary',
                scope: ['summary'],
                nonGoals: [],
                constraints: [],
                acceptanceCriteria: ['summary done'],
                tasks: [{ id: 't1', title: 'Do it', description: 'Run', dependsOn: [], acceptanceCriteria: ['ok'] }],
              },
            }),
          }
        }
        if (req.role === 'reviewer') {
          return {
            driver: kind,
            stopReason: 'completed',
            text: JSON.stringify({ passed: true, summary: 'ok', findings: [] }),
          }
        }
        return {
          driver: kind,
          stopReason: 'completed',
          text: JSON.stringify({ status: 'passed', summary: 'done', artifacts: [] }),
        }
      },
    })

    const router = new RoleRouter(() => configStore.load(), [makeStub('acp'), makeStub('codex'), makeStub('dsh')])
    const engine = new WishEngine(wishStore, router, () => configStore.load(), [new GeneralDagPack()])
    const deps: ApiDeps = { configStore, engine, hasDshSubagents: () => true }

    try {
      const cfg1 = await invokeApi(deps, 'GET', '/clickvibe/api/config')
      assert.equal(cfg1.status, 200)
      assert.equal((cfg1.json.config as { roles: { planner: { driver: string } } }).roles.planner.driver, 'acp')

      const cfg2 = await invokeApi(deps, 'POST', '/clickvibe/api/config', {
        roles: { planner: { driver: 'codex', mode: 'plan' } },
      })
      assert.equal(cfg2.status, 200)
      assert.equal((cfg2.json.config as { roles: { planner: { driver: string } } }).roles.planner.driver, 'codex')

      const created = await invokeApi(deps, 'POST', '/clickvibe/api/wishes', {
        title: 'Demo',
        prompt: 'Do demo',
        workspace: dir,
      })
      assert.equal(created.status, 201)
      const wishId = (created.json.wish as { id: string }).id

      const grilled = await invokeApi(deps, 'POST', `/clickvibe/api/wishes/${wishId}/grill?sync=1`)
      assert.equal((grilled.json.wish as { status: string }).status, 'contract_locked')

      const executed = await invokeApi(deps, 'POST', `/clickvibe/api/wishes/${wishId}/execute?sync=1`)
      assert.equal((executed.json.wish as { status: string }).status, 'delivered')
      assert.deepEqual(usedDrivers, ['planner:codex', 'executor:dsh', 'reviewer:codex'])
    } finally {
      wishStore.close()
      rmSync(dir, { recursive: true, force: true })
    }
  })

  it('supports presets, derived wish title, cancel, retry, and delete endpoints', async () => {
    const dir = mkdtempSync(path.join(os.tmpdir(), 'clickvibe-http-ctrl-'))
    const configStore = new ConfigStore(dir)
    const wishStore = new SqliteWishStore(path.join(dir, 'state.sqlite'))
    const stubDsh: AgentDriver = {
      kind: 'dsh',
      async run(req) {
        if (req.role === 'planner') {
          return {
            driver: 'dsh',
            stopReason: 'completed',
            text: JSON.stringify({
              status: 'ready',
              contract: {
                goal: 'Test retry',
                scope: ['retry'],
                nonGoals: [],
                constraints: [],
                acceptanceCriteria: ['done'],
                tasks: [{ id: 't1', title: 'Task 1', description: 'Run', dependsOn: [], acceptanceCriteria: ['ok'] }],
              },
            }),
          }
        }
        return {
          driver: 'dsh',
          stopReason: 'completed',
          text: JSON.stringify({ status: 'passed', passed: true, summary: 'ok', findings: [] }),
        }
      },
    }
    const router = new RoleRouter(() => configStore.load(), [stubDsh])
    const engine = new WishEngine(wishStore, router, () => configStore.load(), [new GeneralDagPack()])
    const deps: ApiDeps = { configStore, engine, hasDshSubagents: () => true }

    try {
      const presetRes = await invokeApi(deps, 'POST', '/clickvibe/api/config', { presetId: 'pure-dsh' })
      assert.equal(presetRes.status, 200)
      assert.equal((presetRes.json.config as { roles: { planner: { driver: string } } }).roles.planner.driver, 'dsh')

      const created = await invokeApi(deps, 'POST', '/clickvibe/api/wishes', {
        prompt: '帮我梳理接口并补全单测\n额外补充细节',
        workspace: dir,
      })
      assert.equal(created.status, 201)
      const wish = created.json.wish as { id: string; title: string }
      assert.equal(wish.title, '帮我梳理接口并补全单测')

      const cancelled = await invokeApi(deps, 'POST', `/clickvibe/api/wishes/${wish.id}/cancel`)
      assert.equal(cancelled.status, 200)
      assert.equal((cancelled.json.wish as { status: string }).status, 'cancelled')

      const retried = await invokeApi(deps, 'POST', `/clickvibe/api/wishes/${wish.id}/retry?sync=1`)
      assert.equal(retried.status, 200)
      assert.equal((retried.json.wish as { status: string }).status, 'contract_locked')

      const deleted = await invokeApi(deps, 'DELETE', `/clickvibe/api/wishes/${wish.id}`)
      assert.equal(deleted.status, 200)
      assert.equal(deleted.json.deleted, true)

      const missing = await invokeApi(deps, 'GET', `/clickvibe/api/wishes/${wish.id}`)
      assert.equal(missing.status, 404)

      const badModels = await invokeApi(deps, 'GET', '/clickvibe/api/models')
      assert.equal(badModels.status, 400)

      const modelsRes = await invokeApi(
        {
          ...deps,
          discoverModels: async (driverId) => ({
            driverId,
            source: 'live',
            defaultModel: 'gpt-6.2-sol',
            models: [{ id: 'gpt-6.2-sol', label: 'GPT-6.2-Sol (gpt-6.2-sol)' }],
            fetchedAt: new Date().toISOString(),
          }),
        },
        'GET',
        '/clickvibe/api/models?driver=codex',
      )
      assert.equal(modelsRes.status, 200)
      assert.equal((modelsRes.json.catalog as { defaultModel: string }).defaultModel, 'gpt-6.2-sol')
    } finally {
      wishStore.close()
      rmSync(dir, { recursive: true, force: true })
    }
  })
})
