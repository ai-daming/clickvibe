import assert from 'node:assert/strict'
import { mkdtempSync, rmSync } from 'node:fs'
import os from 'node:os'
import path from 'node:path'
import { describe, it } from 'node:test'
import { defaultClickVibeConfig } from '../src/config/schema.ts'
import { RoleRouter } from '../src/drivers/router.ts'
import type { AgentDriver } from '../src/drivers/types.ts'
import { WishEngine } from '../src/engine/wish-engine.ts'
import { loadClickVibeSkills } from '../src/host/skill.ts'
import { apply, inject } from '../src/index.ts'
import { SoftwareDeliveryPack } from '../src/packs/software-delivery/index.ts'
import { SqliteWishStore } from '../src/store/sqlite-store.ts'

describe('ClickVibe Grill, PR Analyze, and Cordis host activation', () => {
  it('loads all three bundled ClickVibe skills including grill and pr-analyze', () => {
    const skills = loadClickVibeSkills()
    const names = skills.map((s) => s.name)
    assert.deepEqual(names, ['clickvibe', 'clickvibe-grill', 'clickvibe-pr-analyze'])
    assert.ok(skills[1].content.includes('frontier'))
    assert.ok(skills[2].content.includes('Circuit Breaker'))
  })

  it('enforces strict LGTM gating when CRITICAL finding or circuit breaker is active', async () => {
    const store = new SqliteWishStore(':memory:')
    const cfg = defaultClickVibeConfig()
    cfg.maxReviewRounds = 1

    const plannerAndReviewer: AgentDriver = {
      kind: 'acp',
      async run(req) {
        if (req.role === 'planner') {
          assert.ok(req.prompt.includes('ClickVibe Grill Discipline'))
          return {
            driver: 'acp',
            stopReason: 'completed',
            text: JSON.stringify({
              status: 'ready',
              contract: {
                goal: 'Fix auth bug',
                scope: ['src/auth.ts'],
                nonGoals: [],
                constraints: [],
                acceptanceCriteria: ['tests pass'],
                tasks: [{ id: 't1', title: 'Fix', description: 'Patch', dependsOn: [], acceptanceCriteria: ['ok'] }],
              },
            }),
          }
        }
        assert.ok(req.prompt.includes('ClickVibe PR Analyze Mandatory Workflow'))
        return {
          driver: 'acp',
          stopReason: 'completed',
          text: JSON.stringify({
            reviewMode: 'first-review',
            // Even if model optimistically outputs passed: true, CRITICAL finding MUST override to false
            passed: true,
            breakerState: 'DESIGN_TRIPPED',
            scopeAudit: 'INCOMPLETE',
            baseline: 'abc1234',
            summary: 'Found a blocking bug',
            decisionBrief: '存在阻断性问题，禁止合入',
            structuredFindings: [
              {
                id: 'f1',
                severity: 'CRITICAL',
                confidence: 9,
                location: 'src/auth.ts:12',
                summary: 'Token validation skipped on refresh',
              },
            ],
          }),
        }
      },
    }

    const executor: AgentDriver = {
      kind: 'dsh',
      async run() {
        return {
          driver: 'dsh',
          stopReason: 'completed',
          text: JSON.stringify({ status: 'passed', summary: 'Patched', artifacts: ['src/auth.ts'] }),
        }
      },
    }

    const router = new RoleRouter(() => cfg, [plannerAndReviewer, executor])
    const engine = new WishEngine(store, router, () => cfg, [new SoftwareDeliveryPack('/tmp/cv-reports')])

    const wish = engine.createWish({
      title: 'Auth Fix',
      prompt: 'Fix refresh token validation',
      workspace: '/tmp/repo',
      packId: 'software-delivery',
    })
    await engine.grillWish(wish.id)
    const after = await engine.runAutonomous(wish.id)

    assert.equal(after.status, 'blocked')
    assert.equal(after.reviewVerdicts.length, 1)
    assert.equal(after.reviewVerdicts[0].passed, false)
    assert.equal(after.reviewVerdicts[0].breakerState, 'DESIGN_TRIPPED')
    assert.equal(after.reviewVerdicts[0].baseline, 'abc1234')
    store.close()
  })

  it('activates cleanly in Cordis without accessing un-injected skills/subagents on root ctx', () => {
    assert.deepEqual(inject, ['webServer'])
    const tmpHome = mkdtempSync(path.join(os.tmpdir(), 'clickvibe-cordis-'))
    const prevHome = process.env.CLICKVIBE_HOME
    process.env.CLICKVIBE_HOME = tmpHome

    const registeredRoutes: string[] = []
    const registeredSkills: string[] = []
    const injectedDeps: string[][] = []
    const disposers: Array<() => void> = []

    const fakeCtx = new Proxy(
      {
        webServer: {
          register(route: { path: string }) {
            registeredRoutes.push(route.path)
            return () => {}
          },
        },
        effect(fn: () => (() => void) | undefined) {
          const d = fn()
          if (d) disposers.push(d)
        },
        inject(deps: string[], callback: (subCtx: Record<string, unknown>) => void) {
          injectedDeps.push(deps)
          if (deps.includes('skills')) {
            callback({
              skills: {
                register(skill: { name: string }) {
                  registeredSkills.push(skill.name)
                  return () => {}
                },
              },
              effect(fn: () => (() => void) | undefined) {
                const d = fn()
                if (d) disposers.push(d)
              },
            })
          }
        },
      },
      {
        get(target, prop, receiver) {
          if (prop === 'skills' || prop === 'subagents') {
            throw new Error(`cannot get property "${String(prop)}" without inject`)
          }
          return Reflect.get(target, prop, receiver)
        },
      },
    )

    try {
      apply(fakeCtx as never)
      assert.deepEqual(registeredRoutes, ['/clickvibe/api'])
      assert.deepEqual(registeredSkills, ['clickvibe', 'clickvibe-grill', 'clickvibe-pr-analyze'])
      assert.ok(injectedDeps.some((d) => d.includes('skills')))
      assert.ok(injectedDeps.some((d) => d.includes('subagents')))
    } finally {
      for (const d of disposers) d()
      if (prevHome === undefined) delete process.env.CLICKVIBE_HOME
      else process.env.CLICKVIBE_HOME = prevHome
      rmSync(tmpHome, { recursive: true, force: true })
    }
  })
})
