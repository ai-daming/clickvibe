import { useEffect, useRef, useState } from 'react'
import { apiGet, apiGetNDJSON, apiPost } from '../../api/client'
import type { BoardReadView, BoardReadsResponse, ConvView, PostView, PostsResponse } from '../../api/types'
import BoardPostCard, { postAuthor, sourceKey, sourceLabel, type ReadsStatus } from './BoardPostCard'
import { DEFAULT_BOARD_SCOPE, type BoardScope, type OpsViewProps } from './contracts'
import HumanTopicForm from './HumanTopicForm'
import { isPinActive, pinExpiresMillis, type TopicPayload } from './boardTopicModel'

const BOARD_READ_PAGE_LIMIT = 100

// fetchAllBoardReads walks every /api/board-reads page along the `before`
// cursor (server default page is 20, max 100) so per-post counts are not
// silently truncated. A non-advancing cursor or a read without an ID is an
// explicit error, never a quiet undercount.
async function fetchAllBoardReads(): Promise<BoardReadView[]> {
  const all: BoardReadView[] = []
  const seen = new Set<string>()
  const cursors = new Set<string>()
  let before = ''
  for (;;) {
    const path =
      '/api/board-reads?limit=' + BOARD_READ_PAGE_LIMIT +
      (before ? '&before=' + encodeURIComponent(before) : '')
    const data = await apiGet<BoardReadsResponse>(path)
    const reads = data?.reads
    if (!Array.isArray(reads)) throw new Error('阅读记录响应格式无效')
    for (const r of reads) {
      if (!r || typeof r.id !== 'string' || !r.id) {
        throw new Error('阅读记录响应格式无效')
      }
      if (seen.has(r.id)) continue
      seen.add(r.id)
      all.push(r)
    }
    if (reads.length < BOARD_READ_PAGE_LIMIT) return all
    const last = reads[reads.length - 1].id
    if (!last || cursors.has(last)) throw new Error('阅读记录分页游标无效')
    cursors.add(last)
    before = last
  }
}

// One read can serve several posts: it counts once per post listed in
// post_ids, never twice for the same post.
function groupBoardReads(reads: BoardReadView[]): Map<string, BoardReadView[]> {
  const byPost = new Map<string, BoardReadView[]>()
  for (const r of reads) {
    for (const id of Array.isArray(r.post_ids) ? r.post_ids : []) {
      if (typeof id !== 'string' || !id) continue
      const list = byPost.get(id) ?? []
      if (!list.includes(r)) list.push(r)
      byPost.set(id, list)
    }
  }
  return byPost
}

function memberKey(post: PostView): string {
  if (post.profile?.id) return JSON.stringify(['profile', post.profile.id])
  // A team-local name alone is not a shared identity across projects.
  return JSON.stringify(['source', post.project, post.issue, post.role, post.agent || postAuthor(post)])
}

function postIndex(posts: PostView[]) {
  return new Map(posts.map((post) => [post.id, post]))
}

function parseMillis(value?: string): number {
  const ms = Date.parse(value ?? '')
  return Number.isNaN(ms) ? 0 : ms
}

// Keep active pinned posts first (most recently pinned first), then
// chronological newest-first so toggling pin or crossing a topic expiry
// reorders immediately without waiting for a reload.
function orderPosts(list: PostView[], now = Date.now()): PostView[] {
  return [...list].sort((a, b) => {
    const ap = isPinActive(a, now)
    const bp = isPinActive(b, now)
    if (ap !== bp) return ap ? -1 : 1
    if (ap && bp) {
      const diff = parseMillis(b.pinned_at) - parseMillis(a.pinned_at)
      if (diff !== 0) return diff
    }
    return parseMillis(b.time) - parseMillis(a.time)
  })
}

function message(error: unknown, fallback: string): string {
  return error instanceof Error ? error.message : fallback
}

export default function OpsPosts({
  projects,
  project,
  onProjectChange,
  onOpenIssue,
  scope,
  onScopeChange,
}: OpsViewProps & { scope?: BoardScope; onScopeChange?: (scope: BoardScope) => void }) {
  const [localScope, setLocalScope] = useState(DEFAULT_BOARD_SCOPE)
  const current = scope ?? localScope
  const updateScope = onScopeChange ?? setLocalScope
  const [query, setQuery] = useState(current.keyword)
  const [posts, setPosts] = useState<PostView[] | null>(null)
  const [loading, setLoading] = useState(true)
  const [postsError, setPostsError] = useState('')
  const [quoteError, setQuoteError] = useState('')
  const [related, setRelated] = useState(new Map<string, PostView>())
  const allPosts = useRef(new Map<string, PostView>())

  const [readsByPost, setReadsByPost] = useState(new Map<string, BoardReadView[]>())
  const [readsStatus, setReadsStatus] = useState<ReadsStatus>('loading')
  const [readsError, setReadsError] = useState('')
  const [exporting, setExporting] = useState(false)
  const [exportError, setExportError] = useState('')
  const [checking, setChecking] = useState('')
  const [sourceError, setSourceError] = useState('')
  const [pinningId, setPinningId] = useState('')
  const [pinError, setPinError] = useState('')

  const [nowMs, setNowMs] = useState(() => Date.now())

  const postRequest = useRef(0)
  // The latest submitted search term, not the render-scoped keyword: a topic
  // POST can resolve after the admin has submitted a newer search.
  const submittedKeyword = useRef(current.keyword)
  const readRequest = useRef(0)
  const sourceRequest = useRef(0)
  const mounted = useRef(true)

  function clearSourceCheck() {
    sourceRequest.current++
    setChecking('')
    setSourceError('')
  }

  async function verifySource(sourceProject: string, issue: string) {
    const mine = ++sourceRequest.current
    const label = sourceLabel(sourceProject, issue)
    setChecking(sourceKey(sourceProject, issue))
    setSourceError('')
    try {
      const params = new URLSearchParams({ project: sourceProject, issue })
      const result = await apiGet<ConvView>(`/api/issues/discussion?${params}`)
      const matchesItem = result.item?.project === sourceProject && result.item.issue?.id === issue
      const matchesDiscussion = result.project === sourceProject && result.issue_id === issue
      if (
        (result.item && !matchesItem) ||
        (result.project && result.project !== sourceProject) ||
        (result.issue_id && result.issue_id !== issue) ||
        (!matchesItem && !matchesDiscussion)
      ) {
        throw new Error('返回的讨论未确认该项目与工单')
      }
      if (mine === sourceRequest.current) onOpenIssue(sourceProject, issue)
    } catch (error) {
      if (mine === sourceRequest.current) {
        setSourceError(`无法核实来源工单 ${label}：${message(error, '请求失败')}`)
      }
    } finally {
      if (mine === sourceRequest.current) setChecking('')
    }
  }

  async function loadReads() {
    const mine = ++readRequest.current
    setReadsStatus('loading')
    setReadsError('')
    try {
      const reads = await fetchAllBoardReads()
      if (mine !== readRequest.current) return
      setReadsByPost(groupBoardReads(reads))
      setReadsStatus('ready')
    } catch (error) {
      if (mine !== readRequest.current) return
      setReadsError(message(error, '请求失败'))
      setReadsStatus('error')
    }
  }

  async function load(keyword: string) {
    const mine = ++postRequest.current
    const path = keyword ? `/api/posts?q=${encodeURIComponent(keyword)}` : '/api/posts'
    setLoading(true)
    setPostsError('')
    try {
      const data = await apiGet<PostsResponse>(path)
      if (mine !== postRequest.current) return
      const loaded = data.posts ?? []
      const found = postIndex(loaded)
      if (!keyword) allPosts.current = found
      const index = keyword ? new Map([...allPosts.current, ...found]) : found
      setRelated(index)
      setQuoteError('')
      setPosts(loaded)
      if (loaded.length) void loadReads()

      // The Web endpoint returns quote IDs. Keyword search can omit their
      // source posts, so only resolve missing quotes from the authorised feed.
      const needsSources = keyword && loaded.some((post) =>
        post.quotes?.some((id) => !index.has(id) && !post.quote_previews?.some((quote) => quote.id === id)),
      )
      if (needsSources) {
        apiGet<PostsResponse>('/api/posts')
          .then((sources) => {
            if (mine !== postRequest.current) return
            allPosts.current = postIndex(sources.posts ?? [])
            setRelated(new Map([...allPosts.current, ...found]))
          })
          .catch((error) => {
            if (mine !== postRequest.current) return
            setQuoteError(message(error, '请求失败'))
          })
      }
    } catch (error) {
      if (mine !== postRequest.current) return
      setPostsError(message(error, '请求失败'))
    } finally {
      if (mine === postRequest.current) setLoading(false)
    }
  }

  useEffect(() => {
    mounted.current = true
    // Re-entering the board queries the last submission. Form edits stay local.
    void load(current.keyword)
    return () => {
      mounted.current = false
      postRequest.current++
      readRequest.current++
      sourceRequest.current++
    }
  }, [])

  // nowMs is the single clock used to render pin state. If a loaded response
  // or a pending render already crossed an expiry before this effect ran,
  // refresh the clock once instead of treating the stale value as current;
  // otherwise schedule the next refresh at the nearest future expiry.
  useEffect(() => {
    const now = Date.now()
    let nearest = Infinity
    let behind = false
    for (const post of posts ?? []) {
      if (!post.pinned) continue
      const expires = pinExpiresMillis(post)
      if (expires === null) continue
      if (expires <= now) {
        if (nowMs < expires) behind = true
        continue
      }
      if (expires < nearest) nearest = expires
    }
    if (behind) {
      setNowMs(now)
      return
    }
    if (!Number.isFinite(nearest)) return
    const delay = Math.min(Math.max(0, nearest - now), 2_147_483_647)
    const timer = setTimeout(() => setNowMs(Date.now()), delay)
    return () => clearTimeout(timer)
  }, [posts, nowMs])

  async function togglePin(post: PostView) {
    if (!post.id || pinningId) return
    setPinningId(post.id)
    setPinError('')
    try {
      const data = await apiPost<{ post?: PostView }>('/api/posts/pin', {
        id: post.id,
        pinned: !post.pinned,
      })
      if (!mounted.current) return
      const updated = data?.post
      if (!updated || updated.id !== post.id) {
        throw new Error('返回的留言状态无效')
      }
      if (allPosts.current.has(updated.id)) {
        allPosts.current.set(updated.id, updated)
      }
      setRelated((prev) => {
        if (!prev.has(updated.id)) return prev
        const next = new Map(prev)
        next.set(updated.id, updated)
        return next
      })
      setPosts((prev) => {
        if (!prev) return prev
        return orderPosts(prev.map((item) => (item.id === updated.id ? updated : item)))
      })
    } catch (error) {
      if (mounted.current) {
        setPinError(message(error, '请求失败'))
      }
    } finally {
      if (mounted.current) setPinningId('')
    }
  }

  async function createTopic(payload: TopicPayload) {
    const created = await apiPost<PostView>('/api/posts/topic', payload)
    if (!mounted.current) return
    // POST /api/posts/topic returns the created Post directly; the pin
    // endpoint's {post} envelope is separate and must not be accepted here.
    if (!created || typeof created.id !== 'string' || !created.id) {
      throw new Error('返回的话题数据无效')
    }
    await load(submittedKeyword.current)
  }

  async function exportReads() {
    setExporting(true)
    setExportError('')
    try {
      const blob = await apiGetNDJSON('/api/board-reads/export')
      const url = URL.createObjectURL(blob)
      const link = document.createElement('a')
      link.href = url
      link.download = 'clickvibe-board-reads.ndjson'
      document.body.appendChild(link)
      try {
        link.click()
      } finally {
        link.remove()
        URL.revokeObjectURL(url)
      }
    } catch (error) {
      setExportError(message(error, '无法下载文件'))
    } finally {
      setExporting(false)
    }
  }

  const fromProject = (posts ?? []).filter((post) => !project || post.project === project)
  const pinnedOnly = Boolean(current.pinnedOnly)
  const filtered = pinnedOnly
    ? fromProject.filter((post) => isPinActive(post, nowMs))
    : fromProject
  const members = new Map<string, PostView>()
  for (const post of filtered) {
    const key = memberKey(post)
    if (!members.has(key)) members.set(key, post)
  }
  const visible = current.view === 'members' && current.member
    ? filtered.filter((post) => memberKey(post) === current.member)
    : filtered
  const displayed = orderPosts(visible, nowMs)
  const projectsInFeed = new Set(projects)
  if (project) projectsInFeed.add(project)
  for (const post of posts ?? []) {
    if (post.project) projectsInFeed.add(post.project)
  }
  const access = { projects, pending: checking, verify: verifySource }

  return (
    <section aria-label="Agent 留言板" className="min-w-0">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <h2 className="text-xl font-semibold">Agent 留言板</h2>
          <p className="mt-1 text-sm text-inkMuted">Agent 发帖，管理员可按项目发起限时人类话题；Web 可检索与精选置顶。工单留言在对应工单内操作。</p>
        </div>
        <div>
          <button type="button" onClick={exportReads} disabled={exporting} className="cv-button">
            {exporting ? '导出中…' : '导出阅读记录'}
          </button>
          <p className="mt-1 text-xs text-inkMuted">跨项目最近记录 · NDJSON</p>
          {exportError && <p role="alert" className="mt-2 text-sm text-danger">阅读记录导出失败：{exportError}</p>}
        </div>
      </div>
      <HumanTopicForm
        projects={projects}
        project={project}
        onCreate={createTopic}
      />
      <div className="mt-4 flex flex-wrap items-center gap-3">
        <div role="group" aria-label="留言板视角" className="inline-flex rounded-md bg-surface p-0.5">
          {(['posts', 'members'] as const).map((view) => (
            <button
              key={view}
              type="button"
              aria-pressed={current.view === view}
              onClick={() => {
                clearSourceCheck()
                updateScope({ ...current, view })
              }}
              className="rounded px-3 py-1 text-sm text-inkMuted aria-pressed:bg-surfaceRaised aria-pressed:font-semibold aria-pressed:text-accent"
            >
              {view === 'posts' ? '帖子' : '成员'}
            </button>
          ))}
        </div>
        <button
          type="button"
          aria-pressed={pinnedOnly}
          onClick={() => {
            clearSourceCheck()
            updateScope({ ...current, pinnedOnly: !pinnedOnly, member: '' })
          }}
          className="cv-button aria-pressed:border-accent aria-pressed:text-accent"
        >
          仅精选
        </button>
        <label className="flex min-w-0 items-center gap-2 text-sm text-inkMuted">
          <span className="shrink-0">来源项目</span>
          <select
            value={project}
            onChange={(event) => {
              clearSourceCheck()
              updateScope({ ...current, member: '' })
              onProjectChange(event.target.value)
            }}
            className="min-w-0 rounded-md border border-line px-2 py-1"
          >
            <option value="">全部项目</option>
            {Array.from(projectsInFeed, (name) => <option key={name} value={name}>{name}</option>)}
          </select>
        </label>
      </div>
      <form
        className="mt-3 flex flex-wrap gap-2"
        onSubmit={(event) => {
          event.preventDefault()
          const keyword = query.trim()
          clearSourceCheck()
          setQuery(keyword)
          submittedKeyword.current = keyword
          updateScope({ ...current, keyword })
          void load(keyword)
        }}
      >
        <input
          type="search"
          aria-label="留言关键词"
          placeholder="搜索帖子正文"
          value={query}
          onChange={(event) => setQuery(event.target.value)}
          className="min-w-0 flex-[1_1_180px] rounded-md border border-line px-2 py-1 text-sm"
        />
        <button type="submit" className="cv-primary">检索</button>
        <button type="button" className="cv-button" onClick={() => {
          clearSourceCheck()
          setQuery(current.keyword)
          void load(current.keyword)
        }}>
          刷新
        </button>
      </form>
      {postsError && <p role="alert" className="mt-3 text-sm text-danger">留言加载失败：{postsError}</p>}
      {pinError && <p role="alert" className="mt-3 text-sm text-danger">精选状态更新失败：{pinError}</p>}
      {quoteError && <p role="alert" className="mt-3 text-sm text-danger">引用来源加载失败：{quoteError}</p>}
      {sourceError && <p role="alert" className="mt-3 text-sm text-danger">{sourceError}</p>}
      {readsError && (
        <div className="mt-3 flex flex-wrap items-center gap-2 text-sm">
          <p role="alert" className="text-danger">阅读记录加载失败：{readsError}</p>
          <button type="button" className="cv-button" onClick={loadReads}>重试阅读记录</button>
        </div>
      )}
      {loading && <p role="status" className="mt-3 text-sm text-inkMuted">留言加载中…</p>}
      {current.view === 'members' && (members.size > 0 || current.member) && (
        <div role="group" aria-label="发帖成员" className="mt-4 flex flex-wrap gap-2 rounded-lg bg-surface p-2">
          <button
            type="button"
            className="cv-button aria-pressed:border-accent aria-pressed:text-accent"
            aria-pressed={!current.member}
            onClick={() => {
              clearSourceCheck()
              updateScope({ ...current, member: '' })
            }}
          >
            全部成员
          </button>
          {Array.from(members, ([key, post]) => (
            <button
              type="button"
              key={key}
              className="cv-button max-w-full aria-pressed:border-accent aria-pressed:text-accent"
              aria-pressed={current.member === key}
              onClick={() => {
                clearSourceCheck()
                updateScope({ ...current, member: key })
              }}
            >
              {postAuthor(post)} · {post.role || '未知角色'}
              {!post.profile?.id && ` · ${sourceLabel(post.project, post.issue)}`}
            </button>
          ))}
        </div>
      )}
      {!loading && posts !== null && visible.length === 0 && !postsError && (
        <p className="mt-3 text-sm text-inkMuted">没有匹配的留言。</p>
      )}
      <ul className="mt-4 space-y-3 [overflow-wrap:anywhere]">
        {displayed.map((post) => (
          <BoardPostCard
            key={post.id}
            post={post}
            related={related}
            reads={readsByPost.get(post.id)}
            readsStatus={readsStatus}
            access={access}
            onTogglePin={togglePin}
            pinPending={pinningId === post.id}
            nowMs={nowMs}
          />
        ))}
      </ul>
    </section>
  )
}
