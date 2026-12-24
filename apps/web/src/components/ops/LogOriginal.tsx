import { useCallback, useEffect, useRef, useState } from 'react'
import type { LogAttachmentView, LogEventView, LogOriginalView } from '../../api/types'
import OriginalReady from './LogOriginalDetails'
import {
  DOWNLOAD_TIMEOUT_MS,
  HttpFailure,
  REQUEST_TIMEOUT_MS,
  downloadFailureText,
  fetchLogJson,
  loadFailureMessage,
  omitKey,
  originalScopeLabel,
  validateOriginal,
  type ItemState,
} from './logOriginalModel'

// LogOriginal expands ONE scoped log event on demand through
// GET /api/logs/event?project=&issue=&id=. It is mounted by LogList only
// after the user asks to expand a row, so an index list never fetches
// bodies, never decodes an archive segment, and never nests another list.
//
// Isolation rules:
// - the fetch is bound to the exact project+issue+id; a late response
//   from a previous row/scope is aborted and ignored, and a response whose
//   event identity/scope disagrees is rejected instead of displayed;
// - 401/403, 404 (missing and invisible share one wording), 410, 500,
//   malformed data, network loss, timeout and user cancel all become
//   explicit local failures with no server body echoed;
// - one failed download or pin stays on its own item and never hides the
//   expanded body or blocks another attachment;
// - a failed/omitted read never renders stale or fabricated content, and
//   an actually empty body stays distinct from missing text.

export interface LogOriginalProps {
  /** The list row requesting expansion; project+issue+id scope it. */
  event: LogEventView
  /** Position in the owning list, forwarded unchanged to onPin. */
  index: number
  onPin?: (ev: LogEventView, att: LogAttachmentView, index: number) => Promise<void>
}

type LoadState =
  | { status: 'loading' }
  | { status: 'ready'; original: LogOriginalView }
  | { status: 'cancelled' }
  | { status: 'error'; message: string }

export default function LogOriginal({ event, index, onPin }: LogOriginalProps) {
  const project = event.project ?? ''
  const issue = event.issue ?? ''
  const id = event.id ?? ''
  const scopeLabel = originalScopeLabel(project, issue, id)
  const missingScope = [!project && '项目', !issue && '工单号', !id && '事件 ID'].filter(Boolean)
  const [loadKey, setLoadKey] = useState(0)
  const [state, setState] = useState<LoadState>({ status: 'loading' })
  const [pinnedOverrides, setPinnedOverrides] = useState<Record<string, boolean>>({})
  const [pinning, setPinning] = useState<Record<string, boolean>>({})
  const [pinErrors, setPinErrors] = useState<Record<string, string>>({})
  const [downloads, setDownloads] = useState<Record<string, ItemState>>({})

  const mounted = useRef(true)
  const loadCtrl = useRef<AbortController | null>(null)
  const userCancelled = useRef(false)
  const downloadCtrls = useRef<Map<string, AbortController>>(new Map())

  useEffect(() => {
    mounted.current = true
    return () => {
      mounted.current = false
      for (const ctrl of downloadCtrls.current.values()) ctrl.abort()
      downloadCtrls.current.clear()
    }
  }, [])

  useEffect(() => {
    let alive = true
    const ctrl = new AbortController()
    loadCtrl.current = ctrl
    userCancelled.current = false
    let timedOut = false
    const timer = setTimeout(() => {
      timedOut = true
      ctrl.abort()
    }, REQUEST_TIMEOUT_MS)

    for (const d of downloadCtrls.current.values()) d.abort()
    downloadCtrls.current.clear()
    setDownloads({})
    setPinnedOverrides({})
    setPinning({})
    setPinErrors({})
    setState({ status: 'loading' })

    if (!project || !issue || !id) {
      clearTimeout(timer)
      setState({
        status: 'error',
        message: `缺少${missingScope.join('、') || '项目、工单或事件 ID'}，无法展开原文（定位范围：${scopeLabel}）`,
      })
      return () => {
        alive = false
        clearTimeout(timer)
        ctrl.abort()
        if (loadCtrl.current === ctrl) loadCtrl.current = null
      }
    }

    const path = `/api/logs/event?${new URLSearchParams({ project, issue, id }).toString()}`
    fetchLogJson(path, ctrl.signal)
      .then((raw) => {
        if (!alive) return
        if (ctrl.signal.aborted) {
          // A compliant fetch rejects on abort; an implementation that still
          // resolves late must never apply content after cancel/timeout.
          if (!userCancelled.current && timedOut) {
            setState({ status: 'error', message: '请求超时，请检查网络后重试' })
          }
          return
        }
        const original = validateOriginal(raw, project, issue, id)
        if (!original) {
          setState({
            status: 'error',
            message: '读取到的原文响应与当前记录不一致或格式无效，已忽略',
          })
          return
        }
        setState({ status: 'ready', original })
      })
      .catch((err) => {
        if (!alive) return
        if (userCancelled.current) return
        setState({ status: 'error', message: loadFailureMessage(err, timedOut) })
      })
      .finally(() => clearTimeout(timer))

    return () => {
      alive = false
      clearTimeout(timer)
      ctrl.abort()
      if (loadCtrl.current === ctrl) loadCtrl.current = null
    }
  }, [project, issue, id, loadKey, scopeLabel, missingScope.join('、')])

  const cancelLoad = useCallback(() => {
    userCancelled.current = true
    loadCtrl.current?.abort()
    setState({ status: 'cancelled' })
  }, [])

  const reload = useCallback(() => setLoadKey((k) => k + 1), [])

  const pinAttachment = useCallback(
    async (att: LogAttachmentView) => {
      if (!onPin || pinning[att.digest]) return
      setPinning((p) => ({ ...p, [att.digest]: true }))
      setPinErrors((p) => omitKey(p, att.digest))
      try {
        const target = state.status === 'ready' ? state.original.event : event
        await onPin(target, att, index)
        if (!mounted.current) return
        setPinnedOverrides((p) => ({ ...p, [att.digest]: true }))
      } catch (err) {
        if (!mounted.current) return
        setPinErrors((p) => ({
          ...p,
          [att.digest]: err instanceof Error ? err.message : '标记长期保留失败',
        }))
      } finally {
        if (mounted.current) setPinning((p) => omitKey(p, att.digest))
      }
    },
    [onPin, state, event, index, pinning],
  )

  const downloadItem = useCallback(
    async (key: string, url: string, filename: string) => {
      if (!url || downloads[key]?.status === 'loading') return
      const prev = downloadCtrls.current.get(key)
      prev?.abort()
      const ctrl = new AbortController()
      downloadCtrls.current.set(key, ctrl)
      let timedOut = false
      const timer = setTimeout(() => {
        timedOut = true
        ctrl.abort()
      }, DOWNLOAD_TIMEOUT_MS)
      setDownloads((d) => ({ ...d, [key]: { status: 'loading' } }))
      try {
        const res = await fetch(url, {
          cache: 'no-store',
          headers: { Accept: '*/*' },
          signal: ctrl.signal,
        })
        if (!res.ok) {
          void res.body?.cancel().catch(() => {})
          throw new HttpFailure(res.status)
        }
        const blob = await res.blob()
        if (ctrl.signal.aborted || !mounted.current) return
        const objectUrl = URL.createObjectURL(blob)
        const a = document.createElement('a')
        a.href = objectUrl
        a.download = filename
        document.body.appendChild(a)
        a.click()
        a.remove()
        URL.revokeObjectURL(objectUrl)
        if (mounted.current) setDownloads((d) => omitKey(d, key))
      } catch (err) {
        if (!mounted.current) return
        const stillCurrent = downloadCtrls.current.get(key) === ctrl
        // An abort caused by unmount/reload/scope reset cleared the map: the
        // old failure must not overwrite the freshly reset download state.
        if (ctrl.signal.aborted && !stillCurrent) return
        const message = downloadFailureText(err, timedOut, ctrl.signal.aborted && !timedOut)
        setDownloads((d) => ({ ...d, [key]: { status: 'error', message } }))
      } finally {
        clearTimeout(timer)
        if (downloadCtrls.current.get(key) === ctrl) downloadCtrls.current.delete(key)
      }
    },
    [downloads],
  )

  return (
    <div
      data-testid="log-original"
      className="mt-2 min-w-0 space-y-2 rounded-md bg-surface p-2 text-xs ring-1 ring-line"
    >
      <p className="break-words text-inkMuted" data-testid="log-original-scope">
        定位范围：{scopeLabel}
      </p>
      {state.status === 'loading' && (
        <div role="status" className="flex flex-wrap items-center gap-2 text-inkMuted">
          <span>正在读取原文…</span>
          <button
            type="button"
            className="rounded border border-line px-2 py-0.5 hover:text-ink"
            onClick={cancelLoad}
          >
            取消加载
          </button>
        </div>
      )}
      {state.status === 'cancelled' && (
        <div role="status" className="flex flex-wrap items-center gap-2 text-inkMuted">
          <span>已取消加载原文，未显示任何内容。</span>
          <button type="button" className="rounded border border-line px-2 py-0.5 hover:text-ink" onClick={reload}>
            重新加载
          </button>
        </div>
      )}
      {state.status === 'error' && (
        <div role="alert" className="flex flex-wrap items-center gap-2 text-danger">
          <span className="break-words">{state.message}</span>
          <button type="button" className="rounded border border-line px-2 py-0.5 hover:text-ink" onClick={reload}>
            重试
          </button>
        </div>
      )}
      {state.status === 'ready' && (
        <OriginalReady
          original={state.original}
          pinnedOverrides={pinnedOverrides}
          pinning={pinning}
          pinErrors={pinErrors}
          downloads={downloads}
          onPin={onPin ? pinAttachment : undefined}
          onDownload={downloadItem}
        />
      )}
    </div>
  )
}
