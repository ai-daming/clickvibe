import { ChevronLeft, ChevronRight, Download, ImagePlus, Share2, X } from 'lucide-react'
import { type ReactNode, useEffect, useMemo, useRef, useState } from 'react'
import type { BoardPost } from '@/api/board'
import { Button } from '@/components/ui/button'
import { BoardFailurePanel, SafeBody, usePostDetail } from './board-shared'
import { renderPoster, type Template, templates } from './poster-render'
import { type Passage, posterExcerpt, posterPages } from './poster-text'

interface PosterProps {
  post: BoardPost
  repo: string | undefined
}

export function PosterBody({
  post,
  repo,
  testId,
  className,
  children,
}: PosterProps & { testId: string; className: string; children?: ReactNode }) {
  const body = useRef<HTMLDivElement>(null)
  const [selected, setSelected] = useState<{ range: Passage; top: number; left: number }>()
  const [request, setRequest] = useState<{ selection?: Passage }>()

  useEffect(() => {
    function changed() {
      const selection = window.getSelection()
      const el = body.current
      const range = selection?.rangeCount === 1 ? selection.getRangeAt(0) : null
      if (!el || !range || range.collapsed || !el.contains(range.commonAncestorContainer) || !range.toString().trim()) {
        setSelected(undefined)
        return
      }
      const prefix = range.cloneRange()
      prefix.selectNodeContents(el)
      prefix.setEnd(range.startContainer, range.startOffset)
      const start = prefix.toString().length
      const bounds = el.getBoundingClientRect()
      const rect = range.getBoundingClientRect()
      setSelected({
        range: [start, start + range.toString().length],
        top: rect.top - bounds.top,
        left: Math.max(0, Math.min(rect.left - bounds.left, bounds.width - 162)),
      })
    }
    document.addEventListener('selectionchange', changed)
    return () => document.removeEventListener('selectionchange', changed)
  }, [])

  return (
    <>
      <div className="relative min-w-0">
        <div ref={body}>
          <SafeBody text={post.body} testId={testId} className={className} />
        </div>
        {selected && (
          <Button
            type="button"
            size="sm"
            className="absolute z-20 -translate-y-full shadow-md"
            style={{ top: selected.top - 5, left: selected.left }}
            onMouseDown={(e) => e.preventDefault()}
            onClick={() => setRequest({ selection: selected.range })}
            data-testid="poster-selection"
          >
            <ImagePlus aria-hidden className="size-4" />
            选段生成海报
          </Button>
        )}
      </div>
      <div className="flex flex-wrap items-center gap-3">
        {children}
        <Button
          type="button"
          size="sm"
          variant="outline"
          className="ml-auto"
          data-testid="poster-generate"
          aria-haspopup="dialog"
          title="也可以选中留言中的一段文字生成海报"
          onMouseDown={(e) => e.preventDefault()}
          onClick={() => setRequest(selected ? { selection: selected.range } : {})}
        >
          <ImagePlus aria-hidden className="size-4" />
          {selected ? '用选段生成' : '生成海报'}
        </Button>
      </div>
      {request && (
        <PosterDialog post={post} repo={repo} selection={request.selection} close={() => setRequest(undefined)} />
      )}
    </>
  )
}

function PosterDialog({
  post,
  repo,
  selection,
  close,
}: PosterProps & { selection: Passage | undefined; close: () => void }) {
  const ref = useRef<HTMLDialogElement>(null)
  const detail = usePostDetail(post.id, repo, post.body_truncated)
  const full = post.body_truncated ? detail.data : post
  useEffect(() => {
    const dialog = ref.current!
    dialog.showModal()
    window.getSelection()?.removeAllRanges()
    return () => dialog.close()
  }, [])
  return (
    <dialog
      ref={ref}
      aria-label="留言海报"
      onCancel={close}
      data-testid="poster-dialog"
      className="fixed inset-0 m-auto max-h-[95dvh] w-[min(94vw,30rem)] overflow-y-auto rounded-xl border bg-card p-4 text-card-foreground shadow-xl backdrop:bg-black/55"
    >
      <div className="mb-3 flex items-center justify-between">
        <h2 className="font-semibold">{selection ? '选段海报' : '留言海报'}</h2>
        <Button type="button" variant="ghost" size="icon-sm" aria-label="关闭海报" onClick={close}>
          <X className="size-4" />
        </Button>
      </div>
      {full ? (
        <PosterPreview post={full} selection={selection} />
      ) : detail.error ? (
        <BoardFailurePanel failure={detail.error} onRetry={() => void detail.refetch()} />
      ) : (
        <p role="status">正在读取完整留言…</p>
      )}
    </dialog>
  )
}

function PosterPreview({ post, selection }: { post: BoardPost; selection: Passage | undefined }) {
  const [template, setTemplate] = useState<Template>(templates[0])
  const [page, setPage] = useState(0)
  const pages = useMemo(() => posterPages(posterExcerpt(post.body, selection)), [post.body, selection])
  const quote = pages[page] ?? ''
  const original = selection ? post.body.slice(...selection) : post.body
  const caption =
    (pages.join('') === post.body.trim() ? '留言原文' : '留言节选') +
    (pages.length > 1 ? '  ' + (page + 1) + '/' + pages.length : '')
  return (
    <>
      {quote ? (
        <PosterImage key={template + page + quote} post={post} quote={quote} template={template} caption={caption}>
          <div className="grid grid-cols-3 gap-1.5" role="group" aria-label="海报模板">
            {templates.map((t) => (
              <Button
                type="button"
                size="sm"
                key={t}
                variant={template === t ? 'default' : 'outline'}
                aria-pressed={template === t}
                onClick={() => setTemplate(t)}
              >
                {t}
              </Button>
            ))}
          </div>
          {pages.length > 1 && (
            <div className="flex items-center justify-center gap-3 text-sm">
              <Button
                type="button"
                aria-label="上一张"
                size="icon-sm"
                variant="outline"
                disabled={page === 0}
                onClick={() => setPage(page - 1)}
              >
                <ChevronLeft />
              </Button>
              <span>
                第 {page + 1} / {pages.length} 张
              </span>
              <Button
                type="button"
                aria-label="下一张"
                size="icon-sm"
                variant="outline"
                disabled={page === pages.length - 1}
                onClick={() => setPage(page + 1)}
              >
                <ChevronRight />
              </Button>
            </div>
          )}
          <p className="text-xs text-muted-foreground">
            {pages.join('') !== original.trim() ? '已摘录或省略地址等信息。' : ''}请检查内容后再分享。也可长按图片保存。
          </p>
        </PosterImage>
      ) : (
        <p role="status">省略地址和编号后没有可展示的文字，请重新选段。</p>
      )}
    </>
  )
}

function PosterImage({
  post,
  quote,
  template,
  caption,
  children,
}: {
  post: BoardPost
  quote: string
  template: Template
  caption: string
  children: ReactNode
}) {
  const [image, setImage] = useState<{ url: string; file: File }>()
  const [error, setError] = useState('')
  const [retry, setRetry] = useState(0)
  const [notice, setNotice] = useState('')
  useEffect(() => {
    let active = true
    let url: string | undefined
    setError('')
    renderPoster(post, quote, template, caption)
      .then((blob) => {
        if (!active) return
        url = URL.createObjectURL(blob)
        setImage({ url, file: new File([blob], 'ClickVibe-' + template + '.png', { type: 'image/png' }) })
      })
      .catch((cause: unknown) => {
        if (active) setError(cause instanceof Error ? cause.message : '生成失败，请重试。')
      })
    return () => {
      active = false
      if (url) URL.revokeObjectURL(url)
    }
  }, [post, quote, template, caption, retry])
  async function share(file: File) {
    try {
      await navigator.share({ files: [file] })
    } catch (e) {
      if ((e as Error).name !== 'AbortError') setNotice('分享图片失败，请先下载图片。')
    }
  }
  return (
    <div className="flex flex-col gap-3">
      <div className="mx-auto flex aspect-[4/5] w-full max-w-[min(100%,47dvh)] items-center justify-center overflow-hidden rounded-lg bg-muted text-sm">
        {error ? (
          <div role="alert" className="p-4">
            生成海报失败，{error}{' '}
            <Button type="button" variant="outline" onClick={() => setRetry((n) => n + 1)}>
              重试
            </Button>
          </div>
        ) : image ? (
          <img src={image.url} alt={template + ' · ' + quote} data-testid="poster-preview" className="w-full" />
        ) : (
          <span role="status">正在生成海报…</span>
        )}
      </div>
      {children}
      <div className="flex gap-2">
        <Button
          type="button"
          className="flex-1"
          disabled={!image}
          onClick={() => {
            if (!image) return
            const link = document.createElement('a')
            link.href = image.url
            link.download = image.file.name
            link.click()
          }}
        >
          <Download className="size-4" />
          下载图片
        </Button>
        {image && navigator.canShare?.({ files: [image.file] }) && (
          <Button type="button" variant="outline" onClick={() => void share(image.file)}>
            <Share2 className="size-4" />
            分享图片
          </Button>
        )}
      </div>
      {notice && (
        <p role="status" className="text-xs">
          {notice}
        </p>
      )}
    </div>
  )
}
