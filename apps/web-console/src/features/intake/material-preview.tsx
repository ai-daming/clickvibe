'use client'

import { lazy, Suspense, useCallback, useEffect, useState } from 'react'
import { Button } from '@/components/ui/button'
import { asApiFailure, parseDaemonError } from '@/lib/api-error'
import { materialContentUrl } from './intake-api'

export type MaterialKind = 'image' | 'audio' | 'video' | 'markdown' | 'html' | 'file'

export function materialKind(contentType: string | undefined): MaterialKind {
  const base = (contentType ?? '').split(';')[0]?.trim().toLowerCase() ?? ''
  if (base.startsWith('image/')) return 'image'
  if (base.startsWith('audio/')) return 'audio'
  if (base.startsWith('video/')) return 'video'
  if (base === 'text/markdown' || base === 'text/x-markdown' || base === 'markdown') return 'markdown'
  if (base === 'text/html' || base === 'application/xhtml+xml') return 'html'
  return 'file'
}

export function HtmlIsolationFrame({ src, title }: { src: string; title: string }) {
  return (
    <iframe
      src={src}
      title={title}
      sandbox="allow-scripts"
      referrerPolicy="no-referrer"
      className="h-[70vh] w-full rounded border border-border bg-background"
    />
  )
}

const CSP_DIRECTIVES =
  "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline' data:; img-src data: blob:"
const CSP_META = `<meta http-equiv="Content-Security-Policy" content="${CSP_DIRECTIVES}">`

export function isolateHtml(html: string): string {
  if (/<head[^>]*>/i.test(html)) return html.replace(/<head([^>]*)>/i, `<head$1>${CSP_META}`)
  if (/<html[^>]*>/i.test(html)) return html.replace(/<html([^>]*)>/i, `<html$1><head>${CSP_META}</head>`)
  return `${CSP_META}${html}`
}

const LazyStreamdown = lazy(async () => ({ default: (await import('streamdown')).Streamdown }))

export function previewFailureMessage(status: number | null | undefined, mediaLoadError = false): string {
  if (mediaLoadError) return '附件无法访问（可能无权限或浏览器不支持该格式），请下载原文件'
  if (status === 403 || status === 401) return '无权访问该附件，请确认登录身份'
  if (status === 415) return '该附件格式暂不支持预览，请下载原文件'
  return '该附件暂不支持预览，请下载原文件'
}

function MarkdownBody({ text }: { text: string }) {
  return (
    <Suspense fallback={<p className="text-sm text-muted-foreground">渲染中…</p>}>
      <div className="max-h-[70vh] overflow-auto rounded border border-border bg-background p-3 text-sm">
        <LazyStreamdown>{text}</LazyStreamdown>
      </div>
    </Suspense>
  )
}

async function fetchMaterialText(url: string, signal: AbortSignal): Promise<string> {
  const response = await fetch(url, {
    credentials: 'same-origin',
    cache: 'no-store',
    redirect: 'error',
    signal,
  })
  const text = await response.text()
  if (!response.ok) {
    throw parseDaemonError(response.status, text)
  }
  return text
}

export interface MaterialPreviewTarget {
  sessionId: string
  materialId: string
  name: string
  contentType?: string | undefined
}

export function MaterialPreviewModal({ target, onClose }: { target: MaterialPreviewTarget; onClose: () => void }) {
  const [error, setError] = useState<string | null>(null)
  const [text, setText] = useState<string | null>(null)
  const [blobUrl, setBlobUrl] = useState<string | null>(null)
  const url = materialContentUrl(target.sessionId, target.materialId)
  const kind = materialKind(target.contentType)

  useEffect(() => {
    const controller = new AbortController()
    setError(null)
    setText(null)
    setBlobUrl(null)
    if (kind !== 'markdown' && kind !== 'html') return () => controller.abort()
    fetchMaterialText(url, controller.signal)
      .then((content) => {
        if (controller.signal.aborted) return
        if (kind === 'markdown') {
          setText(content)
          return
        }
        setBlobUrl(URL.createObjectURL(new Blob([isolateHtml(content)], { type: 'text/html' })))
      })
      .catch((cause: unknown) => {
        if (controller.signal.aborted) return
        const failure = asApiFailure(cause)
        setError(failure.kind === 'network' ? '预览读取失败，请下载原文件' : previewFailureMessage(failure.status))
      })
    return () => controller.abort()
  }, [kind, url])

  useEffect(() => {
    return () => {
      if (blobUrl) URL.revokeObjectURL(blobUrl)
    }
  }, [blobUrl])

  useEffect(() => {
    const onKey = (event: KeyboardEvent) => {
      if (event.key === 'Escape') onClose()
    }
    window.addEventListener('keydown', onKey)
    return () => window.removeEventListener('keydown', onKey)
  }, [onClose])

  const stop = useCallback((event: React.MouseEvent) => event.stopPropagation(), [])

  return (
    <div
      className="fixed inset-0 z-50 flex items-center justify-center bg-black/70 p-3 sm:p-6"
      role="dialog"
      aria-modal="true"
      aria-label={`预览 ${target.name}`}
      onClick={onClose}
    >
      <div
        className="flex max-h-full w-full max-w-3xl flex-col gap-2 overflow-auto rounded-md border border-border bg-card p-3"
        onClick={stop}
      >
        <div className="flex flex-wrap items-center justify-between gap-2">
          <p className="min-w-0 flex-1 truncate text-sm font-medium text-foreground">{target.name}</p>
          <a
            href={url}
            download={target.name}
            className="rounded-md border border-border px-2 py-1 text-sm text-primary underline-offset-2"
          >
            下载原文件
          </a>
          <Button variant="outline" size="sm" onClick={onClose}>
            关闭
          </Button>
        </div>
        {error ? (
          <p role="alert" className="text-sm text-destructive">
            {error}
          </p>
        ) : null}
        {kind === 'image' ? (
          <img
            src={url}
            alt={target.name}
            onError={() => setError(previewFailureMessage(null, true))}
            className="max-h-[70vh] w-auto object-contain"
          />
        ) : null}
        {kind === 'audio' ? (
          <audio controls src={url} onError={() => setError(previewFailureMessage(null, true))} className="w-full">
            <track kind="captions" />
          </audio>
        ) : null}
        {kind === 'video' ? (
          <video
            controls
            src={url}
            onError={() => setError(previewFailureMessage(null, true))}
            className="max-h-[70vh] w-full"
          >
            <track kind="captions" />
          </video>
        ) : null}
        {kind === 'markdown' && text !== null ? <MarkdownBody text={text} /> : null}
        {kind === 'html' && blobUrl ? <HtmlIsolationFrame src={blobUrl} title={`隔离预览 ${target.name}`} /> : null}
        {kind === 'file' ? <p className="text-sm text-muted-foreground">此类型不支持在线预览，请下载原文件。</p> : null}
        {(kind === 'markdown' || kind === 'html') && !text && !blobUrl && !error ? (
          <p className="text-sm text-muted-foreground">读取中…</p>
        ) : null}
      </div>
    </div>
  )
}
