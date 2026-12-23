import { useEffect, useRef, useState } from 'react'
import { apiGet } from '../../api/client'
import type { BoardReadView, BoardReadsResponse, PostView, PostsResponse } from '../../api/types'
import OpsPostMarkdown from './OpsPostMarkdown'
import type { OpsViewProps } from './contracts'

// OpsPosts is the read-only 留言板 subview (issue #628): it pulls the
// shared message board through GET /api/posts (no-store via apiGet),
// supports keyword search by passing the query to the server (`q`),
// narrows the result by the shell's shared project filter, and renders
// post bodies and quotes through OpsPostMarkdown — no
// dangerouslySetInnerHTML, no HTML string injection, so board content can
// never execute in the page. Common Markdown renders (paragraphs, headings,
// emphasis, lists, code, blockquotes and http/https/mailto links) while
// historical plain-text newlines stay visible via whitespace-pre-wrap.
// Failures surface as a redacted ApiError message only.
// Ported from #699: per-post read statistics load independently from
// GET /api/board-reads (paginated along the `before` cursor) after the
// posts themselves; a reads failure only degrades the read statistics and
// never blocks posts, quotes, search or the NDJSON export link.

function formatTime(t: string): string {
  const d = new Date(t)
  return Number.isNaN(d.getTime()) ? t || '时间未知' : d.toLocaleString()
}

type ReadsStatus = 'loading' | 'ready' | 'error'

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
    const d = await apiGet<BoardReadsResponse>(path)
    const reads = Array.isArray(d.reads) ? d.reads : []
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

function PostCard({
  post,
  reads,
  readsStatus,
}: {
  post: PostView
  reads?: BoardReadView[]
  readsStatus: ReadsStatus
}) {
  const [open, setOpen] = useState(false)
  const list = reads ?? []
  const pending = readsStatus === 'loading'
  const failed = readsStatus === 'error'
  const label = failed
    ? '阅读记录加载失败'
    : pending
      ? '阅读统计加载中…'
      : `阅读 ${list.length} 次`
  return (
    <li className="rounded-lg border border-line px-3 py-2">
      <div className="flex flex-wrap items-baseline gap-x-2 text-xs text-inkMuted">
        <span>{formatTime(post.time)}</span>
        <span>{post.author_display || post.agent}</span>
        <span>{post.role}</span>
        {post.project && (
          <span>
            {post.project}
            {post.issue ? `#${post.issue}` : ''}
          </span>
        )}
      </div>
      {post.text && (
        <div className="mt-1 text-sm text-ink">
          <OpsPostMarkdown text={post.text} />
        </div>
      )}
      {post.quotes && post.quotes.length > 0 && (
        <ul
          aria-label="引用内容"
          className="mt-2 space-y-1 border-l-2 border-line pl-2 text-xs text-inkMuted"
        >
          {post.quotes.map((q, i) => (
            <li key={i}>
              <OpsPostMarkdown text={q} />
            </li>
          ))}
        </ul>
      )}
      <div className="mt-1">
        <button
          type="button"
          disabled={pending || failed}
          aria-expanded={open && !pending && !failed}
          onClick={() => setOpen((v) => !v)}
          className="text-xs text-inkMuted hover:text-ink disabled:cursor-default disabled:opacity-70"
        >
          {label}
        </button>
        {open && !pending && !failed && (
          <div className="mt-1 text-xs text-inkMuted">
            {list.length === 0 ? (
              <p>暂无阅读记录</p>
            ) : (
              <ul>
                {list.map((r) => (
                  <li key={r.id}>
                    <span>{formatTime(r.time)}</span>{' '}
                    <span>{r.profile?.name || r.agent || '未知读者'}（{r.role || '未知角色'}）</span>{' '}
                    <span>
                      {r.project || '未知项目'}
                      {r.issue ? ` #${r.issue}` : ''}
                    </span>
                  </li>
                ))}
              </ul>
            )}
          </div>
        )}
      </div>
    </li>
  )
}

export default function OpsPosts({ project }: OpsViewProps) {
  const [query, setQuery] = useState('')
  const [posts, setPosts] = useState<PostView[] | null>(null)
  const [error, setError] = useState<string | null>(null)
  const [readsByPost, setReadsByPost] = useState<Map<string, BoardReadView[]>>(new Map())
  const [readsStatus, setReadsStatus] = useState<ReadsStatus>('ready')
  const [readsError, setReadsError] = useState<string | null>(null)
  const gen = useRef(0)

  const load = (q: string) => {
    const mine = ++gen.current
    const keyword = q.trim()
    const path = keyword ? `/api/posts?q=${encodeURIComponent(keyword)}` : '/api/posts'
    setReadsError(null)
    apiGet<PostsResponse>(path)
      .then((d) => {
        if (mine !== gen.current) return
        const loaded = d.posts ?? []
        setPosts(loaded)
        setError(null)
        // Read statistics load independently after the posts: a failure here
        // only degrades the read counts, never the posts themselves.
        if (loaded.length === 0) {
          setReadsByPost(new Map())
          setReadsError(null)
          setReadsStatus('ready')
          return
        }
        setReadsByPost(new Map())
        setReadsError(null)
        setReadsStatus('loading')
        fetchAllBoardReads()
          .then((reads) => {
            if (mine !== gen.current) return
            setReadsByPost(groupBoardReads(reads))
            setReadsError(null)
            setReadsStatus('ready')
          })
          .catch((err) => {
            if (mine !== gen.current) return
            setReadsError(err instanceof Error ? err.message : '阅读记录加载失败')
            setReadsByPost(new Map())
            setReadsStatus('error')
          })
      })
      .catch((err) => {
        if (mine !== gen.current) return
        setError(err instanceof Error ? err.message : '读取留言板失败')
      })
  }

  useEffect(() => {
    load('')
    return () => {
      gen.current++
    }
  }, [])

  const visible = (posts ?? []).filter((p) => !project || p.project === project)

  return (
    <section aria-label="留言板">
      <h2 className="text-base font-semibold">留言板</h2>
      <form
        className="mt-2 flex gap-2"
        onSubmit={(e) => {
          e.preventDefault()
          load(query)
        }}
      >
        <input
          type="search"
          aria-label="留言关键词"
          placeholder="按关键词检索留言"
          value={query}
          onChange={(e) => setQuery(e.target.value)}
          className="flex-1 rounded-md border border-line px-2 py-1 text-sm"
        />
        <button type="submit" className="rounded-md bg-accent px-3 py-1 text-sm text-white">
          检索
        </button>
        <button
          type="button"
          onClick={() => {
            setQuery('')
            load('')
          }}
          className="rounded-md border border-line px-3 py-1 text-sm text-inkMuted hover:text-ink"
        >
          刷新
        </button>
        <a
          href="/api/board-reads/export"
          download
          className="rounded-md border border-line px-3 py-1 text-sm text-inkMuted hover:text-ink"
        >
          导出阅读记录
        </a>
      </form>
      {error && (
        <div role="alert" className="mt-3 rounded-lg bg-danger/10 px-3 py-2 text-sm text-danger">
          {error}
        </div>
      )}
      {readsError && !error && (
        <div role="alert" className="mt-3 rounded-lg bg-danger/10 px-3 py-2 text-sm text-danger">
          阅读记录加载失败：{readsError}
        </div>
      )}
      {!error && posts === null && <p className="mt-3 text-sm text-inkMuted">加载中……</p>}
      {posts !== null && visible.length === 0 && (
        <p className="mt-3 text-sm text-inkMuted">没有匹配的留言。</p>
      )}
      <ul className="mt-3 space-y-2">
        {visible.map((p) => (
          <PostCard key={p.id} post={p} reads={readsByPost.get(p.id)} readsStatus={readsStatus} />
        ))}
      </ul>
    </section>
  )
}
