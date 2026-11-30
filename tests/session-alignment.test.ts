/**
 * #195 focused mocked tests (part 1): pure helpers, exact-session history,
 * host context validation, and the scoped workspace-repo host route.
 * Daemon write walkthroughs live in session-handoff.test.ts.
 */

import assert from 'node:assert/strict'
import { describe, it } from 'node:test'
import {
  assembleIntakeBody,
  deriveTitle,
  entryKey,
  extractConfirmedEntries,
  handoffKey,
  promoteKey,
  replyKey,
  steerKey,
} from '../src/client/alignment-keys.ts'
import { clearDraftIfUnchanged, resolveSessionRepo, resolveWorkspacePath } from '../src/client/conversation-context.ts'
import { collectConfirmedHistory } from '../src/client/conversation-history.ts'
import { setClientContext } from '../src/client/dsh-bridge.ts'
import { handleWorkspaceRepo } from '../src/host/daemon-http-shared.ts'

const SESSION = 'dsh-2024-001'
const REPO = 'clickvibe/fusion'

// Host fake (real service faces) ---------------------------------------------

function userNode(text: string, seq: number) {
  return { kind: 'user', seq, time: seq, content: [{ type: 'text', text }] }
}
function assistantNode(text: string, seq: number, interrupted = false) {
  return { kind: 'assistant', seq, time: seq, interrupted, blocks: [{ kind: 'text', text }] }
}
interface HostOptions {
  cwd?: string
  workspaces?: Array<{ path: string; sessionIds: string[] }>
  olderNodes?: unknown[]
  draft?: string
  snapshotSessionId?: string
  openState?: string
}

/** Structurally-valid client context fake; returns the draft store + face. */
function installHost(options: HostOptions = {}) {
  let nodes: unknown[] = []
  let hasMore = false
  const draftStore = { draft: options.draft ?? '', draftRev: options.draft ? 1 : 0 }
  const face = {
    getSnapshot: () => ({
      sessionId: options.snapshotSessionId ?? SESSION,
      openState: options.openState ?? 'open',
      chat: { legacy: { nodes } },
      hasMore,
      loadingOlder: false,
    }),
    loadOlder: async () => {
      nodes = [...(options.olderNodes ?? []), ...nodes]
      hasMore = false
    },
  }
  const ctx = {
    get(name: string): unknown {
      if (name === 'sessions') {
        return {
          list: {
            getSnapshot: () => ({ current: SESSION, byId: options.cwd ? { [SESSION]: { cwd: options.cwd } } : {} }),
          },
          scope: (id: string) => (id === SESSION ? { __actx: SESSION } : undefined),
          binding: (id: string) => (id === SESSION ? { sessionId: id, session: face } : undefined),
        }
      }
      if (name === 'workspaces') {
        return {
          list: {
            getSnapshot: () => ({
              items: (options.workspaces ?? []).map((w, i) => ({
                workspaceId: `w${i}`,
                path: w.path,
                sessionIds: w.sessionIds,
              })),
            }),
          },
        }
      }
      if (name !== 'conversation') return undefined
      return {
        input: {
          for: (actx: unknown) => {
            assert.deepEqual(actx, { __actx: SESSION }, 'input must be addressed via the exact session actx')
            return {
              state: { getSnapshot: () => ({ ...draftStore }) },
              setDraft: (text: string) => {
                draftStore.draft = text
                draftStore.draftRev += 1
              },
              notify: () => {},
            }
          },
        },
      }
    },
  }
  setClientContext(ctx as never)
  return {
    face,
    draftStore,
    setNodes: (next: unknown[], more = false) => {
      nodes = next
      hasMore = more
    },
  }
}

// Pure helpers ----------------------------------------------------------------

describe('#195 confirmed entries, bodies, keys, titles', () => {
  it('extracts user/steering via content(type=text) and assistant via blocks(kind=text); omits tool/reasoning/interrupted and the unsent draft', () => {
    const snapshot = {
      chat: {
        legacy: {
          nodes: [
            userNode('目标：OAuth 登录改造', 1),
            { kind: 'tool-result', seq: 2, blocks: [{ kind: 'text', text: 'tool noise' }] },
            { kind: 'assistant', seq: 3, content: [{ type: 'reasoning', text: 'private reasoning' }] },
            assistantNode('方案已对齐：GitHub App token', 4),
            { kind: 'steering', seq: 5, content: [{ type: 'text', text: '本期不做移动端' }] },
            assistantNode('半截话', 6, true),
          ],
        },
      },
    }
    const entries = extractConfirmedEntries(snapshot)
    assert.deepEqual(
      entries.map((e) => [e.role, e.seq, e.text]),
      [
        ['user', 1, '目标：OAuth 登录改造'],
        ['assistant', 4, '方案已对齐：GitHub App token'],
        ['steering', 5, '本期不做移动端'],
      ],
    )
  })

  it('keeps long confirmed text verbatim (no invented clipping) and joins plain entries', () => {
    const long = 'x'.repeat(5_000)
    const entries = [
      { role: 'user' as const, seq: 1, text: long },
      { role: 'assistant' as const, seq: 2, text: '答复' },
    ]
    const result = assembleIntakeBody(entries)
    assert.ok(result.ok)
    if (result.ok) assert.equal(result.body, `${long}\n\n答复`)
  })

  it('blocks bodies over the actual 64 KiB serialized cap instead of clipping', () => {
    const result = assembleIntakeBody([{ role: 'user', seq: 1, text: 'x'.repeat(70_000) }])
    assert.ok(!result.ok && /64 KiB/.test(result.ok ? '' : result.reason))
  })

  it('builds stable per-concern keys that satisfy the daemon key pattern', () => {
    assert.equal(handoffKey(REPO, SESSION), handoffKey(REPO, SESSION))
    assert.notEqual(handoffKey(REPO, SESSION), handoffKey('o/r', SESSION))
    const e1 = { role: 'user' as const, seq: 1, text: 'a' }
    assert.notEqual(entryKey(REPO, SESSION, e1), entryKey(REPO, SESSION, { ...e1, seq: 2 }))
    const keys = [
      handoffKey(REPO, SESSION),
      entryKey(REPO, SESSION, e1),
      promoteKey(REPO, SESSION, 'i', 't'),
      steerKey(SESSION, 'n1:t-1', 'x'),
      replyKey(SESSION, 'q', 'a', 1),
    ]
    for (const key of keys) assert.match(key, /^[\w.-]{1,128}$/)
  })

  it('derives the title from confirmed user text, skipping bare issue-reference lines', () => {
    const entries = [{ role: 'user' as const, seq: 1, text: '#123\n## OAuth 登录改造方案\n细节' }]
    assert.equal(deriveTitle(entries), 'OAuth 登录改造方案')
    assert.equal(deriveTitle([]), 'ClickVibe 对话建单')
  })
})

// Exact-session history -------------------------------------------------------

describe('#195 exact-session history', () => {
  it('pages hasMore via loadOlder and never includes the unsent draft', async () => {
    const host = installHost({
      draft: '未发送草稿不应出现',
      olderNodes: [userNode('早期确认', 1), assistantNode('早期答复', 2)],
    })
    host.setNodes([userNode('新的讨论', 3)], true)
    const result = await collectConfirmedHistory(host.face, SESSION)
    assert.ok(result.ok, 'history should load completely')
    if (result.ok) {
      const texts = result.entries.map((e) => e.text).join('|')
      assert.match(texts, /早期确认/)
      assert.match(texts, /新的讨论/)
      assert.ok(!texts.includes('未发送草稿不应出现'))
    }
  })

  it('validates the snapshot sessionId against the slot-owned session', async () => {
    const host = installHost({ snapshotSessionId: 'another-session' })
    const result = await collectConfirmedHistory(host.face, SESSION)
    assert.ok(!result.ok && /不匹配/.test(result.ok ? '' : result.reason))
  })

  it('respects ConversationSnapshot.openState: non-open windows are blocked', async () => {
    const host = installHost({ openState: 'loading' })
    const result = await collectConfirmedHistory(host.face, SESSION)
    assert.ok(!result.ok && /尚未打开/.test(result.ok ? '' : result.reason))
  })

  it('blocks visibly when paging fails instead of clipping', async () => {
    const result = await collectConfirmedHistory(
      {
        getSnapshot: () => ({
          sessionId: SESSION,
          openState: 'open',
          chat: { legacy: { nodes: [userNode('x', 1)] } },
          hasMore: true,
          loadingOlder: false,
        }),
        loadOlder: async () => {
          throw new Error('history rpc failed')
        },
      },
      SESSION,
    )
    assert.ok(!result.ok && /历史加载失败/.test(result.ok ? '' : result.reason))
  })
})

// Host context ----------------------------------------------------------------

describe('#195 exact-session host context', () => {
  it('resolves the workspace path exactly; ambiguous or missing is blocked, never recent/first', () => {
    installHost({ cwd: '/repo/a' })
    assert.deepEqual(resolveWorkspacePath(SESSION), { ok: true, path: '/repo/a' })
    installHost({ workspaces: [{ path: '/repo/a', sessionIds: [SESSION] }] })
    assert.deepEqual(resolveWorkspacePath(SESSION), { ok: true, path: '/repo/a' })
    installHost({
      workspaces: [
        { path: '/repo/a', sessionIds: [SESSION] },
        { path: '/repo/b', sessionIds: [SESSION] },
      ],
    })
    const ambiguous = resolveWorkspacePath(SESSION)
    assert.ok(!ambiguous.ok && /唯一/.test(ambiguous.ok ? '' : ambiguous.reason))
    installHost({})
    assert.ok(!resolveWorkspacePath(SESSION).ok)
    setClientContext(null)
    assert.ok(!resolveWorkspacePath(SESSION).ok)
  })

  it('resolves the repo via the scoped route; failures surface, no fallback', async () => {
    installHost({ cwd: '/repo/a' })
    const originalFetch = globalThis.fetch
    const respond = (payload: unknown, status: number) =>
      (globalThis.fetch = (async () => new Response(JSON.stringify(payload), { status })) as typeof fetch)
    respond({ repo: REPO }, 200)
    try {
      assert.deepEqual(await resolveSessionRepo(SESSION), { ok: true, repo: REPO })
      respond({ error: { code: 'no_github_repo', message: '该工作区不是 git 仓库' } }, 404)
      const blocked = await resolveSessionRepo(SESSION)
      assert.ok(!blocked.ok && /git 仓库/.test(blocked.ok ? '' : blocked.reason))
    } finally {
      globalThis.fetch = originalFetch
    }
  })

  it('clears the draft only when draft+draftRev still match the click capture; a newer draft is never overwritten', () => {
    const host = installHost({ draft: 'steering 文字' })
    // Click-time capture is supplied directly (the slot owner share provides it).
    const capture = { draft: 'steering 文字', draftRev: 1 }
    clearDraftIfUnchanged(SESSION, capture)
    assert.equal(host.draftStore.draft, '', 'unchanged draft is cleared')
    host.draftStore.draft = '更新的草稿'
    host.draftStore.draftRev += 1
    clearDraftIfUnchanged(SESSION, capture)
    assert.equal(host.draftStore.draft, '更新的草稿', 'newer draft must not be overwritten')
  })
})

// Host route: GET /daemon/workspace-repo --------------------------------------

describe('#195 workspace-repo route', () => {
  function fakeResponse() {
    const headers: Record<string, unknown> = {}
    let status = 0
    let body = ''
    return {
      headers,
      get status() {
        return status
      },
      get body() {
        return body
      },
      writeHead(code: number, h: Record<string, unknown>) {
        status = code
        Object.assign(headers, h)
      },
      end(payload: string) {
        body = payload
      },
    }
  }

  it('rejects non-absolute paths (400), 404s without a GitHub remote, and returns only { repo } on success', async () => {
    const bad = fakeResponse()
    await handleWorkspaceRepo(bad as never, new URL('http://x/daemon/workspace-repo?path=relative/path'), {})
    assert.equal(bad.status, 400)
    assert.match(bad.body, /absolute/)

    const noRepo = fakeResponse()
    await handleWorkspaceRepo(noRepo as never, new URL('http://x/daemon/workspace-repo?path=%2Frepo%2Fa'), {
      inspectWorkspaceFn: async () => ({ isGitRepo: true, github: null }),
    })
    assert.equal(noRepo.status, 404)
    assert.match(noRepo.body, /no_github_repo/)

    const ok = fakeResponse()
    await handleWorkspaceRepo(ok as never, new URL('http://x/daemon/workspace-repo?path=%2Frepo%2Fa'), {
      inspectWorkspaceFn: async () => ({ isGitRepo: true, github: { repoKey: REPO } }),
    })
    assert.equal(ok.status, 200)
    assert.deepEqual(JSON.parse(ok.body), { repo: REPO })
  })
})
