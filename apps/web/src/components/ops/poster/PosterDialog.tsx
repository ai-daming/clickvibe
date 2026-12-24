import { useEffect, useMemo, useRef, useState, type ReactNode } from 'react'
import type { PostView } from '../../../api/types'
import { type Passage, posterExcerpt, posterPages } from './poster-text'
import { renderPoster, templates, type Template } from './poster-render'

export interface PosterDialogProps {
  post: PostView
  body: string
  selection?: Passage
  onClose: () => void
}

function supportsFileShare(file: File): boolean {
  if (typeof navigator === 'undefined' || typeof navigator.canShare !== 'function') return false
  try {
    return navigator.canShare({ files: [file] })
  } catch {
    return false
  }
}

function errorText(cause: unknown): string {
  if (cause instanceof Error && cause.message.trim()) return cause.message.trim()
  return '生成失败，请重试。'
}

export default function PosterDialog({ post, body, selection, onClose }: PosterDialogProps) {
  const dialogRef = useRef<HTMLDialogElement>(null)

  useEffect(() => {
    const dialog = dialogRef.current
    if (!dialog) return
    if (typeof dialog.showModal === 'function') {
      if (!dialog.open) {
        try {
          dialog.showModal()
        } catch {
          dialog.setAttribute('open', '')
        }
      }
    } else {
      dialog.setAttribute('open', '')
    }
    window.getSelection?.()?.removeAllRanges?.()
    return () => {
      if (typeof dialog.close === 'function') {
        try {
          dialog.close()
        } catch {
          dialog.removeAttribute('open')
        }
      } else {
        dialog.removeAttribute('open')
      }
    }
  }, [])

  return (
    <dialog
      ref={dialogRef}
      aria-label="留言海报"
      onCancel={(e) => {
        e.preventDefault()
        onClose()
      }}
      data-testid="poster-dialog"
      className="fixed inset-0 m-auto max-h-[95dvh] w-[min(94vw,30rem)] overflow-y-auto rounded-xl border border-line bg-surfaceRaised p-4 text-ink shadow-xl backdrop:bg-black/55"
    >
      <div className="mb-3 flex items-center justify-between">
        <h2 className="font-semibold">{selection ? '选段海报' : '留言海报'}</h2>
        <button
          type="button"
          aria-label="关闭海报"
          onClick={onClose}
          className="rounded-md px-2 py-1 text-inkMuted hover:bg-surface hover:text-ink"
        >
          <span aria-hidden>×</span>
        </button>
      </div>
      <PosterPreview post={post} body={body} selection={selection} />
    </dialog>
  )
}

function PosterPreview({ post, body, selection }: Omit<PosterDialogProps, 'onClose'>) {
  const [template, setTemplate] = useState<Template>(templates[0])
  const [page, setPage] = useState(0)
  const start = selection?.[0]
  const end = selection?.[1]

  useEffect(() => {
    setPage(0)
  }, [body, start, end])

  const excerpt = useMemo(
    () =>
      posterExcerpt(
        body,
        start === undefined || end === undefined ? undefined : ([start, end] as const),
      ),
    [body, start, end],
  )
  const pages = useMemo(() => posterPages(excerpt), [excerpt])
  const pageIndex = pages.length === 0 ? 0 : Math.min(page, pages.length - 1)
  const quote = pages[pageIndex] ?? ''
  const original =
    start === undefined || end === undefined ? body : body.slice(start, end)
  const caption =
    (pages.join('') === body.trim() ? '留言原文' : '留言节选') +
    (pages.length > 1 ? '  ' + (pageIndex + 1) + '/' + pages.length : '')
  const omitted = pages.join('') !== original.trim()

  if (!quote) {
    return <p role="status">省略地址和编号后没有可展示的文字，请重新选段。</p>
  }

  return (
    <PosterImage
      key={`${template}|${pageIndex}|${quote}`}
      post={post}
      quote={quote}
      template={template}
      caption={caption}
      omitted={omitted}
    >
      <div className="grid grid-cols-3 gap-1.5" role="group" aria-label="海报模板">
        {templates.map((t) => (
          <button
            type="button"
            key={t}
            aria-pressed={template === t}
            onClick={() => setTemplate(t)}
            className={
              'rounded-md border px-2 py-1 text-sm ' +
              (template === t
                ? 'border-accent bg-accent text-white'
                : 'border-line text-ink hover:bg-surface')
            }
          >
            {t}
          </button>
        ))}
      </div>
      {pages.length > 1 && (
        <div className="flex items-center justify-center gap-3 text-sm">
          <button
            type="button"
            aria-label="上一张"
            disabled={pageIndex === 0}
            onClick={() => setPage(pageIndex - 1)}
            className="inline-flex size-8 items-center justify-center rounded-md border border-line text-ink disabled:opacity-40"
          >
            <span aria-hidden>‹</span>
          </button>
          <span>
            第 {pageIndex + 1} / {pages.length} 张
          </span>
          <button
            type="button"
            aria-label="下一张"
            disabled={pageIndex === pages.length - 1}
            onClick={() => setPage(pageIndex + 1)}
            className="inline-flex size-8 items-center justify-center rounded-md border border-line text-ink disabled:opacity-40"
          >
            <span aria-hidden>›</span>
          </button>
        </div>
      )}
    </PosterImage>
  )
}

function PosterImage({
  post,
  quote,
  template,
  caption,
  omitted,
  children,
}: {
  post: PostView
  quote: string
  template: Template
  caption: string
  omitted: boolean
  children: ReactNode
}) {
  const [image, setImage] = useState<{ url: string; file: File }>()
  const [error, setError] = useState('')
  const [retry, setRetry] = useState(0)
  const [notice, setNotice] = useState('')
  const alive = useRef(true)

  useEffect(() => {
    alive.current = true
    return () => {
      alive.current = false
    }
  }, [])

  useEffect(() => {
    let active = true
    let url: string | undefined
    setImage(undefined)
    setError('')
    setNotice('')
    renderPoster(post, quote, template, caption)
      .then((blob) => {
        if (!active) return
        const nextUrl = URL.createObjectURL(blob)
        url = nextUrl
        const file = new File([blob], 'ClickVibe-' + template + '.png', { type: 'image/png' })
        setImage({ url: nextUrl, file })
      })
      .catch((cause: unknown) => {
        if (!active) return
        setError(errorText(cause))
      })
    return () => {
      active = false
      if (url) URL.revokeObjectURL(url)
    }
  }, [post, quote, template, caption, retry])

  const shareable = useMemo(
    () => (image ? supportsFileShare(image.file) : false),
    [image],
  )

  async function share(file: File) {
    setNotice('')
    try {
      if (typeof navigator.share !== 'function') throw new Error('share unavailable')
      await navigator.share({ files: [file] })
    } catch (cause: unknown) {
      if ((cause as { name?: string } | null)?.name === 'AbortError') return
      if (alive.current) setNotice('分享图片失败，请先下载图片。')
    }
  }

  return (
    <div className="flex flex-col gap-3">
      <div className="mx-auto flex aspect-[4/5] w-full max-w-[min(100%,47dvh)] items-center justify-center overflow-hidden rounded-lg bg-surface text-sm">
        {error ? (
          <div role="alert" className="p-4 text-center text-danger">
            生成海报失败，{error}{' '}
            <button
              type="button"
              onClick={() => setRetry((n) => n + 1)}
              className="ml-1 rounded-md border border-line px-2 py-1 text-xs text-ink"
            >
              重试
            </button>
          </div>
        ) : image ? (
          <img
            src={image.url}
            alt={template + ' · ' + quote}
            data-testid="poster-preview"
            className="w-full"
          />
        ) : (
          <span role="status">正在生成海报…</span>
        )}
      </div>
      {children}
      <p className="text-xs text-inkMuted">
        {omitted ? '已摘录或省略地址等信息。' : ''}
        请检查内容后再分享。也可长按图片保存。
      </p>
      <div className="flex gap-2">
        <button
          type="button"
          disabled={!image}
          onClick={() => {
            if (!image) return
            const link = document.createElement('a')
            link.href = image.url
            link.download = image.file.name
            link.click()
          }}
          className="flex-1 rounded-md bg-accent px-3 py-2 text-sm text-white disabled:opacity-50"
        >
          下载图片
        </button>
        {shareable && (
          <button
            type="button"
            onClick={() => {
              if (image) void share(image.file)
            }}
            className="rounded-md border border-line px-3 py-2 text-sm text-ink"
          >
            分享图片
          </button>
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
