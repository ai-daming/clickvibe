import { useEffect, useRef, useState } from 'react'
import { apiGet } from '../../api/client'
import type { PostView, PostsResponse } from '../../api/types'
import type { OpsViewProps } from './contracts'

// OpsPosts is the read-only 留言板 subview (issue #628): it pulls the
// shared message board through GET /api/posts (no-store via apiGet),
// supports keyword search by passing the query to the server (`q`),
// narrows the result by the shell's shared project filter, and renders
// every field as plain React text nodes — no dangerouslySetInnerHTML, no
// HTML string injection, so board content can never execute in the page.
// Failures surface as a redacted ApiError message only.

function formatTime(t: string): string {
  const d = new Date(t)
  return Number.isNaN(d.getTime()) ? t : d.toLocaleString()
}

function PostCard({ post }: { post: PostView }) {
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
      {post.text && <p className="mt-1 text-sm whitespace-pre-wrap">{post.text}</p>}
      {post.quotes && post.quotes.length > 0 && (
        <ul className="mt-1 border-l-2 border-line pl-2 text-xs text-inkMuted">
          {post.quotes.map((q, i) => (
            <li key={i}>{q}</li>
          ))}
        </ul>
      )}
    </li>
  )
}

export default function OpsPosts({ project }: OpsViewProps) {
  const [query, setQuery] = useState('')
  const [posts, setPosts] = useState<PostView[] | null>(null)
  const [error, setError] = useState<string | null>(null)
  const gen = useRef(0)

  const load = (q: string) => {
    const mine = ++gen.current
    const path = q ? `/api/posts?q=${encodeURIComponent(q)}` : '/api/posts'
    apiGet<PostsResponse>(path)
      .then((d) => {
        if (mine !== gen.current) return
        setPosts(d.posts ?? [])
        setError(null)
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
      </form>
      {error && (
        <div role="alert" className="mt-3 rounded-lg bg-danger/10 px-3 py-2 text-sm text-danger">
          {error}
        </div>
      )}
      {!error && posts === null && <p className="mt-3 text-sm text-inkMuted">加载中……</p>}
      {posts !== null && visible.length === 0 && (
        <p className="mt-3 text-sm text-inkMuted">没有匹配的留言。</p>
      )}
      <ul className="mt-3 space-y-2">
        {visible.map((p) => (
          <PostCard key={p.id} post={p} />
        ))}
      </ul>
    </section>
  )
}
