import type { IncomingMessage, ServerResponse } from 'node:http'
import type { Context } from '@deepseek-ai/cordis'
import type { DshLlmServiceLike } from './config/models.ts'
import type { DshSubagentServiceLike } from './drivers/dsh-driver.ts'
import { DaemonProxy } from './host/daemon-proxy.ts'
import { handleDaemonHttp } from './host/daemon-http.ts'
import { loadClickVibeSkills } from './host/skill.ts'
import { API_PREFIX } from './host/http.ts'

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

/**
 * Fusion v2 composition root (#193).
 *
 * The host no longer instantiates WishEngine, RoleRouter or a writable SQLite
 * store: task execution lives in external daemon nodes. This process is a
 * multi-node control console client: it aggregates node snapshots, proxies
 * per-node SSE streams, exposes read-only legacy history, and routes repo
 * writes to the single owning node. Legacy code and exports remain available
 * for direct tests/consumers but nothing in this root drives them.
 */
export function apply(ctx: Context): void {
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
    const proxy = new DaemonProxy()
    const disposeRoute = ctx.webServer.register({
      kind: 'prefix',
      path: API_PREFIX,
      handler: (req, res) =>
        handleDaemonHttp(req, res, proxy, {
          getDshLlm: () => activeLlm,
          hasDshSubagents: () => activeSubagents !== undefined,
        }),
    })
    return () => {
      disposeRoute()
    }
  })
}

export { probeEnvironment } from './config/probe.ts'
export { defaultClickVibeConfig, resolveRoleBinding } from './config/schema.ts'
export { ConfigStore } from './config/store.ts'
export { loadDaemonNodes } from './config/daemon-nodes.ts'
export type { DaemonNodeConfig, DaemonNodesConfig } from './config/daemon-nodes.ts'
export { AcpDriver } from './drivers/acp-driver.ts'
export { CliAgentDriver } from './drivers/cli-driver.ts'
export { DshSubagentDriver } from './drivers/dsh-driver.ts'
export { RoleRouter } from './drivers/router.ts'
export { WishEngine } from './engine/wish-engine.ts'
export { DaemonProxy, DaemonNodeClient } from './host/daemon-proxy.ts'
export { handleDaemonHttp } from './host/daemon-http.ts'
export { handleNodesHttp } from './host/daemon-nodes-http.ts'
export type { DaemonHttpDeps } from './host/daemon-http-shared.ts'
export { readLegacyHistory, readLegacyWishDetail } from './host/legacy-wishes.ts'
export { handleClickVibeHttp } from './host/http.ts'
export { loadClickVibeSkills } from './host/skill.ts'
export { GeneralDagPack } from './packs/general-dag/index.ts'
export { SoftwareDeliveryPack } from './packs/software-delivery/index.ts'
export { SqliteWishStore } from './store/sqlite-store.ts'
