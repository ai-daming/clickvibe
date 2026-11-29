import type { IncomingMessage, ServerResponse } from 'node:http'
import { type DriverModelCatalog, type DshLlmServiceLike, discoverDriverModels } from '../config/models.ts'
import { type EnvironmentProbe, probeEnvironment } from '../config/probe.ts'
import { type ClickVibeConfig, CONFIG_PRESETS } from '../config/schema.ts'
import type { ConfigStore } from '../config/store.ts'
import type { Wish, WishSource } from '../core/types.ts'
import type { WishEngine } from '../engine/wish-engine.ts'
import {
  buildGitHubIssuePrompt,
  createGitHubIssue,
  formatWishPublishMarkdown,
  type GitHubIssueDetail,
  type GitHubIssueSummary,
  getGitHubIssueDetail,
  inspectWorkspace,
  listGitHubIssues,
  normalizeWorkspacePath,
  postGitHubIssueComment,
  type WorkspaceInfo,
} from './github-carrier.ts'

export const API_PREFIX = '/clickvibe/api'

export interface ApiDeps {
  configStore: ConfigStore
  engine: WishEngine
  hasDshSubagents: () => boolean
  getDshLlm?: () => DshLlmServiceLike | undefined
  discoverModels?: (driverId: string) => Promise<DriverModelCatalog>
  inspectWorkspaceFn?: (wsPath: string) => Promise<WorkspaceInfo>
  listGitHubIssuesFn?: (repoKey: string, refresh?: boolean) => Promise<GitHubIssueSummary[]>
  getGitHubIssueDetailFn?: (repoKey: string, issueNumber: number) => Promise<GitHubIssueDetail>
  createGitHubIssueFn?: (
    repoKey: string,
    input: { title: string; body: string },
  ) => Promise<{ number: number; url: string }>
  postGitHubIssueCommentFn?: (repoKey: string, issueNumber: number, body: string) => Promise<{ url: string }>
}

let cachedProbe: { at: number; hasDsh: boolean; value: EnvironmentProbe } | null = null
const PROBE_TTL_MS = 15_000

const MODEL_CACHE_TTL_MS = 60_000
const modelCache = new Map<string, { at: number; value: DriverModelCatalog }>()
const inflightModelProbes = new Map<string, Promise<DriverModelCatalog>>()

async function getDriverModels(driverId: string, deps: ApiDeps, forceRefresh: boolean): Promise<DriverModelCatalog> {
  if (deps.discoverModels) {
    return deps.discoverModels(driverId)
  }
  const now = Date.now()
  if (!forceRefresh) {
    const cached = modelCache.get(driverId)
    if (cached && now - cached.at < MODEL_CACHE_TTL_MS) {
      return cached.value
    }
    const existing = inflightModelProbes.get(driverId)
    if (existing) return existing
  }
  const task = discoverDriverModels(driverId, { dshLlm: deps.getDshLlm?.() })
    .then((value) => {
      modelCache.set(driverId, { at: Date.now(), value })
      return value
    })
    .finally(() => {
      if (inflightModelProbes.get(driverId) === task) {
        inflightModelProbes.delete(driverId)
      }
    })
  inflightModelProbes.set(driverId, task)
  return task
}

function getEnvironmentProbe(hasDshSubagents: boolean, forceRefresh: boolean): EnvironmentProbe {
  const now = Date.now()
  if (!forceRefresh && cachedProbe && cachedProbe.hasDsh === hasDshSubagents && now - cachedProbe.at < PROBE_TTL_MS) {
    return cachedProbe.value
  }
  const value = probeEnvironment({ hasDshSubagents })
  cachedProbe = { at: now, hasDsh: hasDshSubagents, value }
  return value
}

export async function handleClickVibeHttp(req: IncomingMessage, res: ServerResponse, deps: ApiDeps): Promise<void> {
  const method = req.method ?? 'GET'
  const url = new URL(req.url ?? '/', 'http://127.0.0.1')
  const pathname = url.pathname
  const subPath = pathname.startsWith(API_PREFIX) ? pathname.slice(API_PREFIX.length) : pathname

  try {
    if (method === 'GET' && subPath === '/workspace') {
      const wsPath = url.searchParams.get('path')?.trim() ?? ''
      if (!wsPath) return sendJson(res, 400, { ok: false, error: 'path query parameter is required' })
      const refresh = url.searchParams.get('refresh') === '1'
      const info = await (deps.inspectWorkspaceFn ?? inspectWorkspace)(wsPath)
      const targetPath = normalizeWorkspacePath(info.canonicalPath || wsPath)
      const allWishes = deps.engine.listWishes()
      const wsWishes = allWishes.filter((w) => normalizeWorkspacePath(w.workspace) === targetPath)

      const linkedByRef = new Map<string, (typeof wsWishes)[number]>()
      for (const w of wsWishes) {
        if (w.source.channel === 'github' && w.source.ref && !linkedByRef.has(w.source.ref)) {
          linkedByRef.set(w.source.ref, w)
        }
      }
      const localItems = wsWishes.filter((w) => w.source.channel !== 'github')

      let githubIssues: Array<GitHubIssueSummary & { linkedWish?: (typeof wsWishes)[number] }> = []
      let githubError: string | undefined
      if (info.github) {
        if (!info.github.ghAvailable && !deps.listGitHubIssuesFn) {
          githubError = '未检测到 gh CLI，安装并执行 gh auth login 后即可加载 GitHub Issues'
        } else {
          try {
            const rawIssues = await (deps.listGitHubIssuesFn ?? listGitHubIssues)(info.github.repoKey, refresh)
            githubIssues = rawIssues.map((issue) => ({
              ...issue,
              linkedWish: linkedByRef.get(`${info.github!.repoKey}#${issue.number}`),
            }))
          } catch (err) {
            githubError = err instanceof Error ? err.message : String(err)
          }
        }
      }

      return sendJson(res, 200, {
        ok: true,
        workspace: info,
        githubIssues,
        githubError,
        localItems,
      })
    }

    if (method === 'GET' && subPath === '/github/issue') {
      const repoKey = url.searchParams.get('repo')?.trim() ?? ''
      const num = Number(url.searchParams.get('number'))
      if (!repoKey || !Number.isInteger(num) || num <= 0) {
        return sendJson(res, 400, { ok: false, error: 'repo and positive integer number are required' })
      }
      const issue = await (deps.getGitHubIssueDetailFn ?? getGitHubIssueDetail)(repoKey, num)
      const ref = `${repoKey}#${num}`
      const linkedWish = deps.engine.listWishes().find((w) => w.source.channel === 'github' && w.source.ref === ref)
      return sendJson(res, 200, {
        ok: true,
        issue,
        linkedWish,
        events: linkedWish ? deps.engine.listEvents(linkedWish.id) : [],
        runs: linkedWish ? deps.engine.listRuns(linkedWish.id) : [],
      })
    }

    if (method === 'POST' && subPath === '/github/issues') {
      const body = (await readJson(req)) as {
        workspace?: string
        title?: string
        body?: string
        autoGrill?: boolean
      }
      if (!body.workspace?.trim() || !body.title?.trim()) {
        return sendJson(res, 400, { ok: false, error: 'workspace and title are required' })
      }
      const info = await (deps.inspectWorkspaceFn ?? inspectWorkspace)(body.workspace.trim())
      if (!info.github) {
        return sendJson(res, 400, { ok: false, error: '当前工作区未配置 GitHub origin remote' })
      }
      const created = await (deps.createGitHubIssueFn ?? createGitHubIssue)(info.github.repoKey, {
        title: body.title.trim(),
        body: (body.body ?? '').trim(),
      })
      let wish: Wish | undefined
      if (body.autoGrill) {
        wish = deps.engine.createWish({
          title: `#${created.number} ${body.title.trim()}`,
          prompt: `GitHub Issue: ${info.github.repoKey}#${created.number}\nURL: ${created.url}\nTitle: ${body.title.trim()}\n\nIssue Description:\n${(body.body ?? '').trim()}`,
          workspace: info.canonicalPath,
          packId: 'software-delivery',
          source: { channel: 'github', ref: `${info.github.repoKey}#${created.number}` },
        })
        void deps.engine.grillWish(wish.id).catch(() => {})
      }
      return sendJson(res, 201, { ok: true, issue: created, repoKey: info.github.repoKey, wish })
    }

    if (method === 'POST' && subPath === '/github/issue/start') {
      const body = (await readJson(req)) as {
        workspace?: string
        repoKey?: string
        issueNumber?: number
        autoGrill?: boolean
      }
      const num = Number(body.issueNumber)
      if (!body.workspace?.trim() || !body.repoKey?.trim() || !Number.isInteger(num) || num <= 0) {
        return sendJson(res, 400, { ok: false, error: 'workspace, repoKey, and issueNumber are required' })
      }
      const repoKey = body.repoKey.trim()
      const ref = `${repoKey}#${num}`
      const existing = deps.engine
        .listWishes()
        .find((w) => w.source.channel === 'github' && w.source.ref === ref && w.status !== 'cancelled')
      if (existing) {
        return sendJson(res, 200, { ok: true, wish: existing, reused: true })
      }
      const detail = await (deps.getGitHubIssueDetailFn ?? getGitHubIssueDetail)(repoKey, num)
      const wish = deps.engine.createWish({
        title: `#${detail.number} ${detail.title}`,
        prompt: buildGitHubIssuePrompt(detail, repoKey),
        workspace: normalizeWorkspacePath(body.workspace),
        packId: 'software-delivery',
        source: { channel: 'github', ref },
      })
      if (body.autoGrill !== false) {
        void deps.engine.grillWish(wish.id).catch(() => {})
      }
      return sendJson(res, 201, { ok: true, wish })
    }

    if (method === 'GET' && subPath === '/models') {
      const driverId = url.searchParams.get('driver')?.trim()
      if (!driverId) {
        return sendJson(res, 400, { ok: false, error: 'driver query parameter is required' })
      }
      const refresh = url.searchParams.get('refresh') === '1'
      const catalog = await getDriverModels(driverId, deps, refresh)
      return sendJson(res, 200, { ok: true, catalog })
    }

    if (method === 'GET' && subPath === '/config') {
      const refresh = url.searchParams.get('refresh') === '1'
      return sendJson(res, 200, {
        ok: true,
        configPath: deps.configStore.configPath,
        config: deps.configStore.load(),
        probe: getEnvironmentProbe(deps.hasDshSubagents(), refresh),
        packs: deps.engine.listPacks(),
        presets: CONFIG_PRESETS,
      })
    }

    if (method === 'POST' && subPath === '/config') {
      const body = (await readJson(req)) as Partial<ClickVibeConfig> & { presetId?: string }
      if (body.presetId) {
        const preset = CONFIG_PRESETS.find((p) => p.id === body.presetId)
        if (!preset) {
          return sendJson(res, 404, { ok: false, error: `Unknown preset: ${body.presetId}` })
        }
        const updated = deps.configStore.update({ roles: preset.roles })
        return sendJson(res, 200, { ok: true, config: updated })
      }
      const updated = deps.configStore.update(body)
      return sendJson(res, 200, { ok: true, config: updated })
    }

    if (method === 'GET' && subPath === '/wishes') {
      const wishes = deps.engine.listWishes().map((wish) => ({
        ...wish,
        nextAction: deps.engine.nextAction(wish.id),
      }))
      return sendJson(res, 200, { ok: true, wishes })
    }

    if (method === 'POST' && subPath === '/wishes') {
      const body = (await readJson(req)) as {
        title?: string
        prompt?: string
        workspace?: string
        packId?: string
        autoGrill?: boolean
        source?: WishSource
      }
      if (!body.prompt?.trim() || !body.workspace?.trim()) {
        return sendJson(res, 400, { ok: false, error: 'prompt and workspace are required' })
      }
      const wish = deps.engine.createWish({
        title: body.title ?? '',
        prompt: body.prompt,
        workspace: body.workspace.trim(),
        packId: body.packId,
        source: body.source ?? { channel: 'panel' },
      })
      if (body.autoGrill) {
        void deps.engine.grillWish(wish.id).catch(() => {})
      }
      return sendJson(res, 201, { ok: true, wish })
    }

    if (method === 'GET' && subPath === '/stream') {
      return handleSse(req, res, deps)
    }

    const wishMatch = subPath.match(/^\/wishes\/([^/]+)(?:\/(grill|decide|execute|cancel|retry|publish-github))?$/)
    if (wishMatch) {
      const wishId = decodeURIComponent(wishMatch[1])
      const action = wishMatch[2]

      if (method === 'GET' && !action) {
        const wish = deps.engine.getWish(wishId)
        if (!wish) return sendJson(res, 404, { ok: false, error: 'Wish not found' })
        return sendJson(res, 200, {
          ok: true,
          wish,
          nextAction: deps.engine.nextAction(wishId),
          events: deps.engine.listEvents(wishId),
          runs: deps.engine.listRuns(wishId),
        })
      }

      if (method === 'DELETE' && !action) {
        const deleted = deps.engine.deleteWish(wishId)
        if (!deleted) return sendJson(res, 404, { ok: false, error: 'Wish not found' })
        return sendJson(res, 200, { ok: true, deleted: true, wishId })
      }

      if (method === 'POST' && action === 'grill') {
        const sync = url.searchParams.get('sync') === '1'
        if (sync) {
          const wish = await deps.engine.grillWish(wishId)
          return sendJson(res, 200, { ok: true, wish })
        }
        void deps.engine.grillWish(wishId).catch(() => {})
        return sendJson(res, 202, { ok: true, accepted: true, wishId })
      }

      if (method === 'POST' && action === 'decide') {
        const body = (await readJson(req)) as { answers?: Record<string, string> }
        const answers = body.answers ?? {}
        const sync = url.searchParams.get('sync') === '1'
        if (sync) {
          const wish = await deps.engine.answerDecisions(wishId, answers)
          return sendJson(res, 200, { ok: true, wish })
        }
        void deps.engine.answerDecisions(wishId, answers).catch(() => {})
        return sendJson(res, 202, { ok: true, accepted: true, wishId })
      }

      if (method === 'POST' && action === 'execute') {
        const sync = url.searchParams.get('sync') === '1'
        if (sync) {
          const wish = await deps.engine.runAutonomous(wishId)
          return sendJson(res, 200, { ok: true, wish })
        }
        void deps.engine.runAutonomous(wishId).catch(() => {})
        return sendJson(res, 202, { ok: true, accepted: true, wishId })
      }

      if (method === 'POST' && action === 'cancel') {
        const wish = deps.engine.cancelWish(wishId)
        return sendJson(res, 200, { ok: true, wish })
      }

      if (method === 'POST' && action === 'retry') {
        const sync = url.searchParams.get('sync') === '1'
        if (sync) {
          const wish = await deps.engine.retryWish(wishId)
          return sendJson(res, 200, { ok: true, wish })
        }
        void deps.engine.retryWish(wishId).catch(() => {})
        return sendJson(res, 202, { ok: true, accepted: true, wishId })
      }

      if (method === 'POST' && action === 'publish-github') {
        const wish = deps.engine.getWish(wishId)
        if (!wish) return sendJson(res, 404, { ok: false, error: 'Wish not found' })
        const refMatch = wish.source.channel === 'github' ? wish.source.ref?.match(/^([^#]+)#(\d+)$/) : null
        if (!refMatch) {
          return sendJson(res, 400, { ok: false, error: '该事项未关联 GitHub Issue，无法同步评论' })
        }
        const body = (await readJson(req)) as { comment?: string }
        const comment = body.comment?.trim() || formatWishPublishMarkdown(wish)
        const published = await (deps.postGitHubIssueCommentFn ?? postGitHubIssueComment)(
          refMatch[1],
          Number(refMatch[2]),
          comment,
        )
        return sendJson(res, 200, { ok: true, url: published.url })
      }
    }

    return sendJson(res, 404, { ok: false, error: `Unknown endpoint: ${method} ${subPath}` })
  } catch (error) {
    return sendJson(res, 500, { ok: false, error: error instanceof Error ? error.message : String(error) })
  }
}

function handleSse(req: IncomingMessage, res: ServerResponse, deps: ApiDeps): void {
  res.writeHead(200, {
    'content-type': 'text/event-stream; charset=utf-8',
    'cache-control': 'no-cache',
    connection: 'keep-alive',
  })
  res.write(`event: ready\ndata: ${JSON.stringify({ ok: true })}\n\n`)
  const unsubscribe = deps.engine.subscribe((notice) => {
    res.write(`event: notice\ndata: ${JSON.stringify(notice)}\n\n`)
  })
  const heartbeat = setInterval(() => {
    res.write(': ping\n\n')
  }, 15_000)
  req.once('close', () => {
    clearInterval(heartbeat)
    unsubscribe()
  })
}

async function readJson(req: IncomingMessage): Promise<unknown> {
  const chunks: Buffer[] = []
  for await (const chunk of req) {
    chunks.push(Buffer.isBuffer(chunk) ? chunk : Buffer.from(chunk))
  }
  const raw = Buffer.concat(chunks).toString('utf8').trim()
  return raw ? JSON.parse(raw) : {}
}

function sendJson(res: ServerResponse, status: number, payload: unknown): void {
  const body = JSON.stringify(payload)
  res.writeHead(status, {
    'content-type': 'application/json; charset=utf-8',
    'content-length': Buffer.byteLength(body),
  })
  res.end(body)
}
