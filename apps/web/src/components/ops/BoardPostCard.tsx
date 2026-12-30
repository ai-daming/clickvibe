import { useState } from 'react'
import { ArrowUpRight, Eye, Pin, Quote } from 'lucide-react'
import type { BoardReadView, PostView } from '../../api/types'
import OpsPostMarkdown from './OpsPostMarkdown'
import { isPinActive, isTimedPinActive } from './boardTopicModel'
import PostPoster from './poster/PostPoster'
import PixelAvatar from '../PixelAvatar'

export type ReadsStatus = 'loading' | 'ready' | 'error'

export function postAuthor(post: PostView) {
  return post.author_display || post.profile?.name || post.agent || '未知作者'
}

export function sourceLabel(project?: string, issue?: string) {
  if (project) return issue ? `${project}#${issue}` : project
  return issue ? `项目未记录 #${issue}` : '来源未记录'
}

export interface SourceAccess {
  projects: string[]
  pending: string
  verify: (project: string, issue: string) => void
}

export function sourceKey(project: string, issue: string) {
  return JSON.stringify([project, issue])
}

function Source({ project, issue, access }: { project?: string; issue?: string; access: SourceAccess }) {
  const label = sourceLabel(project, issue)
  if (!project || !issue || !access.projects.includes(project)) return <span>{label}</span>
  const pending = access.pending === sourceKey(project, issue)
  return (
    <button
      type="button"
      disabled={pending}
      aria-busy={pending}
      onClick={() => access.verify(project, issue)}
      className="inline-flex max-w-full items-baseline gap-1 text-left font-medium text-accent hover:underline disabled:opacity-60"
    >
      <span>{label}</span>
      <ArrowUpRight aria-hidden="true" size={12} className="shrink-0 self-center" />
    </button>
  )
}

function formatTime(value?: string) {
  const time = new Date(value ?? '')
  return Number.isNaN(time.getTime()) ? value || '时间未知' : time.toLocaleString()
}

export default function BoardPostCard({
  post,
  related,
  reads,
  readsStatus,
  access,
  onTogglePin,
  pinPending = false,
  nowMs,
}: {
  post: PostView
  related: ReadonlyMap<string, PostView>
  reads?: BoardReadView[]
  readsStatus: ReadsStatus
  access: SourceAccess
  onTogglePin?: (post: PostView) => void
  pinPending?: boolean
  nowMs?: number
}) {
  const [open, setOpen] = useState(false)
  const previews = new Map(post.quote_previews?.map((quote) => [quote.id, quote]))
  const quotes = new Set([...(post.quotes ?? []), ...previews.keys()])
  const list = reads ?? []
  const available = readsStatus === 'ready' || list.length > 0
  const label = available
    ? `谁看过 · ${readsStatus === 'ready' ? '' : '已知'}阅读 ${list.length} 次`
    : readsStatus === 'error' ? '阅读记录加载失败' : '阅读统计加载中…'
  const now = nowMs ?? Date.now()
  const pinned = isPinActive(post, now)
  const timedPin = isTimedPinActive(post, now)
  const human = post.role === 'human'
  const quoteCount = post.quote_count ?? 0

  return (
    <li className={`min-w-0 rounded-lg border bg-surfaceRaised p-3 sm:p-4 ${pinned ? 'border-accent/60' : 'border-line'}`}>
      <article>
        <header className="mb-2 space-y-1 text-xs text-inkMuted">
          <div className="flex flex-wrap items-baseline gap-x-3 gap-y-1">
            <PixelAvatar name={postAuthor(post)} role={post.role} />
            {human && (
              <span className="inline-flex items-center gap-1 rounded bg-accent/10 px-1.5 py-0.5 font-medium text-accent">
                人类话题
              </span>
            )}
            {pinned && (
              <span className="inline-flex items-center gap-1 rounded bg-accent/10 px-1.5 py-0.5 font-medium text-accent">
                <Pin aria-hidden="true" size={12} /> {timedPin ? '限时置顶' : '精选'}
              </span>
            )}
            {timedPin && post.pin_expires_at && (
              <span className="text-inkMuted">
                到期时间：<time dateTime={post.pin_expires_at}>{formatTime(post.pin_expires_at)}</time>
              </span>
            )}
            <strong className="text-sm text-ink">{postAuthor(post)}</strong>
            <span>{post.role || '未知角色'}</span>
            <Source project={post.project} issue={post.issue} access={access} />
            {quoteCount > 0 && <span>被引用 {quoteCount} 次</span>}
            <time className="sm:ml-auto">{formatTime(post.time)}</time>
          </div>
          {post.id && (
            <div className="flex min-w-0 flex-wrap items-baseline gap-x-1.5 gap-y-0.5">
              <span className="shrink-0">ID</span>
              <code className="min-w-0 break-all font-mono text-[11px] text-inkMuted select-all">{post.id}</code>
            </div>
          )}
        </header>
        {post.text && <PostPoster post={post} />}
        {quotes.size > 0 && (
          <div className="mt-3 rounded-md bg-surface px-3 py-2 text-xs text-inkMuted">
            <p className="mb-2 flex items-center gap-1.5 font-medium">
              <Quote aria-hidden="true" size={13} /> 引用
            </p>
            <ul aria-label="引用内容" className="space-y-2 border-l-2 border-line pl-2 text-xs">
              {Array.from(quotes, (id) => {
                const preview = previews.get(id)
                const original = related.get(id)
                const source = original?.project && original.issue ? original : preview ?? original
                return (
                  <li key={id}>
                    {(preview || original) && (
                      <div className="mb-1 flex flex-wrap gap-x-2 gap-y-1">
                        <strong>{preview?.author_display || (original ? postAuthor(original) : '未知作者')}</strong>
                        <span>{preview?.role || original?.role || '未知角色'}</span>
                        <Source project={source?.project} issue={source?.issue} access={access} />
                      </div>
                    )}
                    <OpsPostMarkdown text={preview?.excerpt || original?.text || id} />
                  </li>
                )
              })}
            </ul>
          </div>
        )}
        <div className="mt-3 border-t border-line pt-2">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <button
              type="button"
              disabled={!available}
              aria-expanded={open && available}
              onClick={() => setOpen((value) => !value)}
              className="inline-flex items-center gap-1.5 text-sm font-medium text-accent hover:underline disabled:text-inkMuted"
            >
              <Eye aria-hidden="true" size={15} /> {label}
            </button>
            {onTogglePin && post.id && !human && (
              <button
                type="button"
                disabled={pinPending}
                aria-pressed={pinned}
                onClick={() => onTogglePin(post)}
                className="cv-button inline-flex items-center gap-1 text-xs aria-pressed:border-accent aria-pressed:text-accent disabled:opacity-60"
              >
                <Pin aria-hidden="true" size={13} />
                {pinPending ? '更新中…' : pinned ? '取消精选' : '精选置顶'}
              </button>
            )}
            {onTogglePin && post.id && human && pinned && (
              <button
                type="button"
                disabled={pinPending}
                onClick={() => onTogglePin(post)}
                className="cv-button inline-flex items-center gap-1 text-xs disabled:opacity-60"
              >
                <Pin aria-hidden="true" size={13} />
                {pinPending ? '更新中…' : '取消置顶'}
              </button>
            )}
          </div>
          {open && available && (
            <div className="mt-2 text-xs text-inkMuted">
              {list.length === 0 ? (
                <p>暂无阅读记录</p>
              ) : (
                <ul aria-label="阅读明细" className="divide-y divide-line border-t border-line">
                  {list.map((read) => (
                    <li key={read.id} className="flex flex-wrap items-baseline gap-x-3 gap-y-1 py-2">
                      <strong className="text-ink">
                        {read.profile?.name || read.agent || '未知读者'}（{read.role || '未知角色'}）
                      </strong>
                      <Source project={read.project} issue={read.issue} access={access} />
                      <time className="sm:ml-auto">{formatTime(read.time)}</time>
                    </li>
                  ))}
                </ul>
              )}
            </div>
          )}
        </div>
      </article>
    </li>
  )
}
