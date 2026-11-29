import assert from 'node:assert/strict'
import { mkdtempSync, rmSync } from 'node:fs'
import os from 'node:os'
import path from 'node:path'
import { describe, it } from 'node:test'
import { defaultClickVibeConfig, resolveRoleBinding } from '../src/config/schema.ts'
import { ConfigStore } from '../src/config/store.ts'
import { computeContractFingerprint, deriveNextAction } from '../src/core/contract.ts'
import { RoleRouter } from '../src/drivers/router.ts'
import type { AgentDriver, DriverRunRequest, DriverRunResult } from '../src/drivers/types.ts'
import { WishEngine } from '../src/engine/wish-engine.ts'
import { GeneralDagPack } from '../src/packs/general-dag/index.ts'
import { SqliteWishStore } from '../src/store/sqlite-store.ts'

describe('ClickVibe 2.0 core, config, store, and WishEngine', () => {
  it('resolves role inheritance and ACP presets cleanly', () => {
    const cfg = defaultClickVibeConfig()
    const planner = resolveRoleBinding(cfg, 'planner')
    assert.equal(planner.driver, 'acp')
    assert.equal(planner.command, 'agy')
    assert.deepEqual(planner.args, ['acp'])
    assert.equal(planner.model, 'gemini-4-neon')

    const reviewer = resolveRoleBinding(cfg, 'reviewer')
    assert.equal(reviewer.driver, 'acp')
    assert.equal(reviewer.inheritedFrom, 'planner')
    assert.equal(reviewer.command, 'agy')
  })

  it('persists and hot-updates ~/.clickvibe/config.yaml', () => {
    const dir = mkdtempSync(path.join(os.tmpdir(), 'clickvibe-cfg-'))
    try {
      const store = new ConfigStore(dir)
      const initial = store.load()
      assert.equal(initial.roles.planner.driver, 'acp')

      store.update({
        roles: {
          planner: { driver: 'codex', model: 'o3' },
          executor: initial.roles.executor,
          reviewer: initial.roles.reviewer,
        },
      })
      const reloaded = store.load()
      assert.equal(reloaded.roles.planner.driver, 'codex')
      assert.equal(reloaded.roles.planner.model, 'o3')
    } finally {
      rmSync(dir, { recursive: true, force: true })
    }
  })

  it('runs complete Wish -> Grill -> Decision -> Contract -> Execute -> Review -> Rework -> Deliver loop', async () => {
    const store = new SqliteWishStore(':memory:')
    const calls: Array<{ role: string; driver: string; resumeSessionId?: string }> = []
    let reviewCount = 0

    const fakePlannerDriver: AgentDriver = {
      kind: 'acp',
      async run(req: DriverRunRequest): Promise<DriverRunResult> {
        calls.push({ role: req.role, driver: 'acp', resumeSessionId: req.resumeSessionId })
        if (req.role === 'planner' && !req.resumeSessionId) {
          return {
            driver: 'acp',
            stopReason: 'completed',
            remoteSessionId: 'acp-sess-1',
            modelUsed: 'gemini-4-neon',
            text: JSON.stringify({
              status: 'questions',
              summary: 'Need confirmation on output format',
              investigationNotes: 'Checked workspace files',
              questions: [
                {
                  id: 'q1',
                  title: 'Output Format',
                  question: 'Should the report be Markdown or JSON?',
                  options: ['Markdown', 'JSON'],
                  recommended: 'Markdown',
                },
              ],
            }),
          }
        }
        if (req.role === 'planner') {
          return {
            driver: 'acp',
            stopReason: 'completed',
            remoteSessionId: 'acp-sess-1',
            modelUsed: 'gemini-4-neon',
            text: JSON.stringify({
              goal: 'Produce a clean Markdown research report',
              scope: ['Collect findings', 'Write summary'],
              nonGoals: ['No external publishing'],
              constraints: ['Cite local files'],
              acceptanceCriteria: ['Markdown file created'],
              tasks: [
                {
                  id: 't1',
                  title: 'Gather facts',
                  description: 'Inspect local notes',
                  dependsOn: [],
                  acceptanceCriteria: ['Facts collected'],
                },
                {
                  id: 't2',
                  title: 'Draft report',
                  description: 'Write Markdown summary',
                  dependsOn: ['t1'],
                  acceptanceCriteria: ['Report written'],
                },
              ],
            }),
          }
        }
        reviewCount += 1
        if (reviewCount === 1) {
          return {
            driver: 'acp',
            stopReason: 'completed',
            text: JSON.stringify({
              passed: false,
              summary: 'Missing conclusion section',
              findings: ['Add a clear conclusion section'],
            }),
          }
        }
        return {
          driver: 'acp',
          stopReason: 'completed',
          text: JSON.stringify({
            passed: true,
            summary: 'All acceptance criteria verified',
            findings: [],
          }),
        }
      },
    }

    const fakeExecutorDriver: AgentDriver = {
      kind: 'dsh',
      async run(req: DriverRunRequest): Promise<DriverRunResult> {
        calls.push({ role: req.role, driver: 'dsh' })
        return {
          driver: 'dsh',
          stopReason: 'completed',
          modelUsed: 'deepseek-chat',
          text: JSON.stringify({
            status: 'passed',
            summary: `Completed ${req.role} step`,
            artifacts: ['report.md'],
          }),
        }
      },
    }

    const cfg = defaultClickVibeConfig()
    const router = new RoleRouter(() => cfg, [fakePlannerDriver, fakeExecutorDriver])
    const engine = new WishEngine(store, router, () => cfg, [new GeneralDagPack()])

    const wish = engine.createWish({
      title: 'Research Report',
      prompt: 'Analyze notes and generate a report',
      workspace: '/tmp/workspace',
    })
    assert.equal(deriveNextAction(wish).kind, 'grill')

    const afterGrill = await engine.grillWish(wish.id)
    assert.equal(afterGrill.status, 'awaiting_decision')
    assert.equal(afterGrill.plannerSessionId, 'acp-sess-1')
    assert.equal(deriveNextAction(afterGrill).kind, 'wait_human_decision')

    const afterDecide = await engine.answerDecisions(wish.id, { q1: 'Markdown' })
    assert.equal(afterDecide.status, 'contract_locked')
    assert.ok(afterDecide.contract)
    assert.equal(
      afterDecide.contract.fingerprint,
      computeContractFingerprint({
        revision: afterDecide.contract.revision,
        goal: afterDecide.contract.goal,
        scope: afterDecide.contract.scope,
        nonGoals: afterDecide.contract.nonGoals,
        constraints: afterDecide.contract.constraints,
        acceptanceCriteria: afterDecide.contract.acceptanceCriteria,
        tasks: afterDecide.contract.tasks,
      }),
    )

    const delivered = await engine.runAutonomous(wish.id)
    assert.equal(delivered.status, 'delivered')
    assert.equal(delivered.reviewVerdicts.length, 2)
    assert.equal(delivered.reviewVerdicts[0].passed, false)
    assert.equal(delivered.reviewVerdicts[1].passed, true)

    // Verify planner session was resumed on second planner turn
    assert.equal(calls[0].role, 'planner')
    assert.equal(calls[1].role, 'planner')
    assert.equal(calls[1].resumeSessionId, 'acp-sess-1')
    // Verify executor ran t1, t2, and rework via dsh driver
    assert.equal(calls.filter((c) => c.driver === 'dsh').length, 3)

    const events = store.listEvents(wish.id)
    assert.ok(events.some((e) => e.type === 'contract.locked'))
    assert.ok(events.some((e) => e.type === 'wish.delivered'))
    store.close()
  })

  it('reconciles interrupted runs cleanly after restart', () => {
    const store = new SqliteWishStore(':memory:')
    const now = new Date().toISOString()
    store.createWish({
      id: 'wish-crash',
      title: 'Crash Test',
      prompt: 'Test recovery',
      workspace: '/tmp',
      packId: 'general-dag',
      source: { channel: 'api' },
      status: 'executing',
      activeRunId: 'run-1',
      reviewVerdicts: [],
      createdAt: now,
      updatedAt: now,
    })
    store.saveRun({
      id: 'run-1',
      wishId: 'wish-crash',
      stage: 'execute',
      role: 'executor',
      driver: 'dsh',
      status: 'running',
      startedAt: now,
    })
    const reconciled = store.reconcileInterruptedRuns()
    assert.equal(reconciled, 1)
    const wish = store.getWish('wish-crash')
    assert.equal(wish?.status, 'blocked')
    assert.equal(wish?.activeRunId, undefined)
    assert.equal(store.getRun('run-1')?.status, 'failed')
    store.close()
  })
})
