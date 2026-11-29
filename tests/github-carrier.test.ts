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
import {
  buildGitHubIssueSummaries,
  formatWishPublishMarkdown,
  parseGitHubRemote,
  parseIssueDependencyNumbers,
} from '../src/host/github-carrier.ts'
import { type ApiDeps, handleClickVibeHttp } from '../src/host/http.ts'
import { GeneralDagPack } from '../src/packs/general-dag/index.ts'
import { SoftwareDeliveryPack } from '../src/packs/software-delivery/index.ts'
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

describe('Workspace & GitHub Issue Carrier', () => {
  it('parses SSH and HTTPS GitHub remotes accurately', () => {
    assert.deepEqual(parseGitHubRemote('git@github.com:ai-daming/clickvibe.git'), {
      owner: 'ai-daming',
      repo: 'clickvibe',
      repoKey: 'ai-daming/clickvibe',
    })
    assert.deepEqual(parseGitHubRemote('https://github.com/deepseek-ai/dsh.git'), {
      owner: 'deepseek-ai',
      repo: 'dsh',
      repoKey: 'deepseek-ai/dsh',
    })
    assert.equal(parseGitHubRemote('git@gitlab.com:team/proj.git'), undefined)
  })

  it('extracts issue dependencies and builds blockedBy/blocking graphs while filtering PRs', () => {
    const deps = parseIssueDependencyNumbers('## 依赖\n- #12\n- #15\n\n## 背景\nBlocked by #18')
    assert.deepEqual(
      deps.sort((a, b) => a - b),
      [12, 15, 18],
    )

    const summaries = buildGitHubIssueSummaries([
      { number: 10, title: 'Base schema', state: 'closed', body: '' },
      { number: 11, title: 'API route', state: 'open', body: '## 依赖\n- #10' },
      { number: 12, title: 'UI panel', state: 'open', body: 'Depends on #11' },
      { number: 13, title: 'PR item', state: 'open', body: '', pull_request: {} },
    ])
    assert.equal(summaries.length, 2)
    assert.equal(summaries[0].number, 11)
    assert.equal(summaries[0].blockedBy[0].state, 'CLOSED')
    assert.equal(summaries[0].blocking[0].number, 12)
    assert.equal(summaries[1].number, 12)
    assert.equal(summaries[1].blockedBy[0].state, 'OPEN')
  })

  it('serves /workspace, starts a linked GitHub issue run, and publishes summary comment explicitly', async () => {
    const dir = mkdtempSync(path.join(os.tmpdir(), 'clickvibe-ws-'))
    const configStore = new ConfigStore(dir)
    const wishStore = new SqliteWishStore(path.join(dir, 'state.sqlite'))
    const postedComments: Array<{ repoKey: string; issueNumber: number; body: string }> = []

    const stub: AgentDriver = {
      kind: 'acp',
      async run() {
        return {
          driver: 'acp',
          stopReason: 'completed',
          text: JSON.stringify({
            status: 'ready',
            contract: {
              goal: 'Implement issue #42',
              scope: ['src'],
              nonGoals: [],
              constraints: [],
              acceptanceCriteria: ['tests pass'],
              tasks: [{ id: 't1', title: 'Code it', description: 'Do it', dependsOn: [], acceptanceCriteria: ['ok'] }],
            },
          }),
        }
      },
    }
    const router = new RoleRouter(() => configStore.load(), [stub])
    const engine = new WishEngine(wishStore, router, () => configStore.load(), [
      new GeneralDagPack(),
      new SoftwareDeliveryPack(path.join(dir, 'reports')),
    ])

    const deps: ApiDeps = {
      configStore,
      engine,
      hasDshSubagents: () => true,
      inspectWorkspaceFn: async (wsPath) => ({
        path: wsPath,
        canonicalPath: dir,
        name: 'demo-repo',
        isGitRepo: true,
        branch: 'main',
        github: {
          owner: 'acme',
          repo: 'demo',
          repoKey: 'acme/demo',
          remoteUrl: 'git@github.com:acme/demo.git',
          ghAvailable: true,
        },
      }),
      listGitHubIssuesFn: async () => [
        {
          number: 42,
          title: 'Add workspace sync',
          url: 'https://github.com/acme/demo/issues/42',
          state: 'OPEN',
          body: 'Need workspace sync',
          labels: ['enhancement'],
          assignees: [],
          commentsCount: 0,
          createdAt: '2026-11-29T00:00:00Z',
          updatedAt: '2026-11-29T00:00:00Z',
          blockedBy: [],
          blocking: [],
        },
      ],
      getGitHubIssueDetailFn: async () => ({
        number: 42,
        title: 'Add workspace sync',
        url: 'https://github.com/acme/demo/issues/42',
        state: 'OPEN',
        body: 'Need workspace sync',
        labels: ['enhancement'],
        assignees: [],
        commentsCount: 0,
        createdAt: '2026-11-29T00:00:00Z',
        updatedAt: '2026-11-29T00:00:00Z',
        blockedBy: [],
        blocking: [],
        comments: [],
      }),
      postGitHubIssueCommentFn: async (repoKey, issueNumber, body) => {
        postedComments.push({ repoKey, issueNumber, body })
        return { url: `https://github.com/${repoKey}/issues/${issueNumber}#issuecomment-1` }
      },
    }

    try {
      engine.createWish({ title: 'Local scratch task', prompt: 'Draft notes', workspace: dir })

      const started = await invokeApi(deps, 'POST', '/clickvibe/api/github/issue/start', {
        workspace: dir,
        repoKey: 'acme/demo',
        issueNumber: 42,
        autoGrill: false,
      })
      assert.equal(started.status, 201)
      const wishId = (started.json.wish as { id: string }).id

      await engine.grillWish(wishId)
      const updated = engine.getWish(wishId)!
      assert.ok(formatWishPublishMarkdown(updated).includes('锁定契约'))

      const wsRes = await invokeApi(deps, 'GET', `/clickvibe/api/workspace?path=${encodeURIComponent(dir)}`)
      assert.equal(wsRes.status, 200)
      const ghIssues = wsRes.json.githubIssues as Array<{ number: number; linkedWish?: { id: string } }>
      const localItems = wsRes.json.localItems as Array<{ title: string }>
      assert.equal(ghIssues.length, 1)
      assert.equal(ghIssues[0].linkedWish?.id, wishId)
      assert.equal(localItems.length, 1)
      assert.equal(localItems[0].title, 'Local scratch task')

      const pubRes = await invokeApi(deps, 'POST', `/clickvibe/api/wishes/${wishId}/publish-github`, {})
      assert.equal(pubRes.status, 200)
      assert.equal(postedComments.length, 1)
      assert.equal(postedComments[0].issueNumber, 42)
      assert.ok(postedComments[0].body.includes('Implement issue #42'))
    } finally {
      wishStore.close()
      rmSync(dir, { recursive: true, force: true })
    }
  })
})
