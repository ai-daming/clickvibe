import type { IncomingMessage, ServerResponse } from 'node:http'
import path from 'node:path'
import type { Context } from '@deepseek-ai/cordis'
import type { DshLlmServiceLike } from './config/models.ts'
import { ConfigStore } from './config/store.ts'
import { AcpDriver } from './drivers/acp-driver.ts'
import { CliAgentDriver } from './drivers/cli-driver.ts'
import { DshSubagentDriver, type DshSubagentServiceLike } from './drivers/dsh-driver.ts'
import { RoleRouter } from './drivers/router.ts'
import { WishEngine } from './engine/wish-engine.ts'
import { API_PREFIX, handleClickVibeHttp } from './host/http.ts'
import { loadClickVibeSkills } from './host/skill.ts'
import { GeneralDagPack } from './packs/general-dag/index.ts'
import { SoftwareDeliveryPack } from './packs/software-delivery/index.ts'
import { SqliteWishStore } from './store/sqlite-store.ts'

declare module '@deepseek-ai/cordis' {
  interface Context {
    webServer: {
      register(route: {
        kind: 'exact' | 'prefix'
        path: string
        handler: (req: IncomingMessage, res: ServerResponse) => void | Promise<void>
      }): () => void
    }
    skills: {
      register(skill: { name: string; description: string; source: string; content: string }): () => void
    }
    subagents: DshSubagentServiceLike
    llm: DshLlmServiceLike
  }
}

export const name = 'clickvibe'
export const inject = ['webServer']

export function apply(ctx: Context): void {
  const configStore = new ConfigStore()
  const dbPath = path.join(configStore.homeDir, 'state.sqlite')
  const wishStore = new SqliteWishStore(dbPath)
  wishStore.reconcileInterruptedRuns()

  let activeSubagents: DshSubagentServiceLike | undefined
  let activeLlm: DshLlmServiceLike | undefined
  if (typeof ctx.inject === 'function') {
    ctx.inject(['subagents'], (subCtx) => {
      activeSubagents = subCtx.subagents
      subCtx.effect(() => () => {
        activeSubagents = undefined
      })
    })
    ctx.inject(['llm'], (llmCtx) => {
      activeLlm = llmCtx.llm
      llmCtx.effect(() => () => {
        activeLlm = undefined
      })
    })
  }

  const router = new RoleRouter(
    () => configStore.load(),
    [
      new AcpDriver(),
      new DshSubagentDriver(() => activeSubagents),
      new CliAgentDriver('pi'),
      new CliAgentDriver('codex'),
      new CliAgentDriver('claude'),
    ],
  )

  const engine = new WishEngine(wishStore, router, () => configStore.load(), [
    new GeneralDagPack(),
    new SoftwareDeliveryPack(path.join(configStore.homeDir, 'pr-reports')),
  ])

  if (typeof ctx.inject === 'function') {
    ctx.inject(['skills'], (skillsCtx) => {
      const skills = loadClickVibeSkills()
      skillsCtx.effect(() => {
        const disposers = skills.map((skill) => skillsCtx.skills.register(skill))
        return () => {
          for (const dispose of disposers) dispose()
        }
      })
    })
  }

  ctx.effect(() => {
    const disposeRoute = ctx.webServer.register({
      kind: 'prefix',
      path: API_PREFIX,
      handler: (req, res) =>
        handleClickVibeHttp(req, res, {
          configStore,
          engine,
          hasDshSubagents: () => activeSubagents !== undefined,
          getDshLlm: () => activeLlm,
        }),
    })
    return () => {
      disposeRoute()
      wishStore.close()
    }
  })
}

export { probeEnvironment } from './config/probe.ts'
export { defaultClickVibeConfig, resolveRoleBinding } from './config/schema.ts'
export { ConfigStore } from './config/store.ts'
export { AcpDriver } from './drivers/acp-driver.ts'
export { CliAgentDriver } from './drivers/cli-driver.ts'
export { DshSubagentDriver } from './drivers/dsh-driver.ts'
export { RoleRouter } from './drivers/router.ts'
export { WishEngine } from './engine/wish-engine.ts'
export { loadClickVibeSkills } from './host/skill.ts'
export { GeneralDagPack } from './packs/general-dag/index.ts'
export { SoftwareDeliveryPack } from './packs/software-delivery/index.ts'
export { SqliteWishStore } from './store/sqlite-store.ts'
