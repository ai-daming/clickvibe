import { useCallback, useEffect, useRef, useState } from 'react'
import {
  UsageRequestError,
  downloadOriginal,
  fetchJsonNoStore,
} from './usageApi'
import { usageLocatorRangeText } from './usageModel'

// On-demand original access for one Team usage detail (issue #646).
//
// The Server's usage detail only cites proven anchors: record_event_id is
// the real journal summary event ID and record_digest/record_rel name the
// archived usage record. Nothing is fetched until the user asks. With an
// event ID we expand /api/logs/event and show the journal projection's
// per-file status (online/missing/corrupt) plus the existing authenticated
// download_url; the native file cited by fact.file/line is offered too
// when the journal lists it. Without an event ID but with a recorded
// digest we use the existing /api/logs/artifact?project&issue&digest
// route, whose server performs the full digest verification. With neither
// anchor the panel says the basis is missing — it never builds a URL from
// a guess.

interface JournalFile {
  rel: string
  digest: string
  size?: number
  status: string
  download_url?: string
}

interface JournalDetail {
  files: JournalFile[]
  gaps: string[]
}

interface UsageOriginalProps {
  project?: string
  issue?: string
  recordEventId?: string
  recordDigest?: string
  recordRel?: string
  recordChannel?: string
  recordConversation?: string
  recordKey?: string
  recordKind?: string
  factFile?: string
  factLine?: number
}

function parseJournal(raw: unknown): JournalDetail | null {
  if (typeof raw !== 'object' || raw === null) return null
  const rec = raw as Record<string, unknown>
  const j = rec.journal
  if (j === undefined || j === null) return { files: [], gaps: [] }
  if (typeof j !== 'object' || j === null) return null
  const jr = j as Record<string, unknown>
  const files: JournalFile[] = []
  if (jr.files !== undefined && jr.files !== null) {
    if (!Array.isArray(jr.files)) return null
    for (const item of jr.files) {
      if (typeof item !== 'object' || item === null) return null
      const f = item as Record<string, unknown>
      if (typeof f.rel !== 'string' || typeof f.digest !== 'string') return null
      const status = typeof f.status === 'string' ? f.status : ''
      const url = typeof f.download_url === 'string' ? f.download_url : undefined
      files.push({
        rel: f.rel,
        digest: f.digest,
        size: typeof f.size === 'number' && Number.isFinite(f.size) ? f.size : undefined,
        status,
        download_url: url,
      })
    }
  }
  const gaps = Array.isArray(jr.gaps)
    ? jr.gaps.filter((g): g is string => typeof g === 'string')
    : []
  return { files, gaps }
}

function fileStatusText(status: string): string {
  if (status === 'online') return '在线'
  if (status === 'missing') return '缺失'
  if (status === 'corrupt') return '损坏'
  return status ? status : '状态未确认'
}

function safeName(name: string | undefined, fallback: string): string {
  const base = (name ?? '').split('/').filter(Boolean).pop() ?? ''
  return base.trim() || fallback
}

function matchFile(f: JournalFile, digest?: string, rel?: string): boolean {
  if (!digest && !rel) return false
  if (digest && f.digest !== digest) return false
  if (rel && f.rel !== rel) return false
  return true
}

export default function UsageOriginal({
  project,
  issue,
  recordEventId,
  recordDigest,
  recordRel,
  recordChannel,
  recordConversation,
  recordKey,
  recordKind,
  factFile,
  factLine,
}: UsageOriginalProps) {
  const [detail, setDetail] = useState<JournalDetail | null>(null)
  const [loading, setLoading] = useState(false)
  const [downloading, setDownloading] = useState<string | null>(null)
  const [error, setError] = useState<string | null>(null)
  const [status, setStatus] = useState<string | null>(null)
  const ctrl = useRef<AbortController | null>(null)
  const downloadCtrl = useRef<AbortController | null>(null)
  const mounted = useRef(true)

  useEffect(() => {
    mounted.current = true
    return () => {
      mounted.current = false
      ctrl.current?.abort()
      downloadCtrl.current?.abort()
    }
  }, [])

  const locatorIdentity = [
    project ?? '',
    issue ?? '',
    recordEventId ?? '',
    recordDigest ?? '',
    recordRel ?? '',
    recordChannel ?? '',
    recordConversation ?? '',
    recordKey ?? '',
    recordKind ?? '',
    factFile ?? '',
    typeof factLine === 'number' ? String(factLine) : '',
  ].join('\u001f')

  // A different locator (another project/issue/record) must not inherit the
  // previous record's loaded journal, download state, error or in-flight
  // response. Reset synchronously on the identity change and drop late
  // responses from the old scope.
  useEffect(() => {
    ctrl.current?.abort()
    ctrl.current = null
    downloadCtrl.current?.abort()
    downloadCtrl.current = null
    setDetail(null)
    setLoading(false)
    setDownloading(null)
    setError(null)
    setStatus(null)
  }, [locatorIdentity])

  const cancelAll = useCallback(() => {
    ctrl.current?.abort()
    downloadCtrl.current?.abort()
  }, [])

  const scopeReady = Boolean(project && issue)
  const hasEventAnchor = Boolean(recordEventId && scopeReady)
  const hasDigestAnchor = Boolean(recordDigest && scopeReady)
  const hasBasis = hasEventAnchor || hasDigestAnchor

  const loadJournal = useCallback(async () => {
    if (!project || !issue || !recordEventId) return
    ctrl.current?.abort()
    const c = new AbortController()
    ctrl.current = c
    setLoading(true)
    setError(null)
    setStatus(null)
    const q = new URLSearchParams({ project, issue, id: recordEventId })
    try {
      const raw = await fetchJsonNoStore(`/api/logs/event?${q.toString()}`, c.signal, 'original')
      if (c.signal.aborted || !mounted.current || ctrl.current !== c) return
      const parsed = parseJournal(raw)
      if (!parsed) {
        setError('原件清单响应格式异常，未显示原件状态')
        return
      }
      setDetail(parsed)
    } catch (err) {
      if (!mounted.current || ctrl.current !== c) return
      if (err instanceof UsageRequestError && err.canceled) {
        setStatus('已取消读取原件信息')
        return
      }
      if (c.signal.aborted) return
      setError(err instanceof Error ? err.message : '读取原件信息失败')
    } finally {
      if (mounted.current && ctrl.current === c) setLoading(false)
    }
  }, [project, issue, recordEventId])

  const saveBlob = useCallback((blob: Blob, filename: string) => {
    const url = URL.createObjectURL(blob)
    const a = document.createElement('a')
    a.href = url
    a.download = filename
    document.body.appendChild(a)
    a.click()
    a.remove()
    URL.revokeObjectURL(url)
  }, [])

  const fetchAndSave = useCallback(
    async (url: string, filename: string) => {
      downloadCtrl.current?.abort()
      const c = new AbortController()
      downloadCtrl.current = c
      setDownloading(filename)
      setError(null)
      setStatus('正在读取原件…')
      try {
        const blob = await downloadOriginal(url, c.signal)
        if (c.signal.aborted || !mounted.current || downloadCtrl.current !== c) return
        saveBlob(blob, filename)
        setStatus(`已下载原件 ${filename}`)
      } catch (err) {
        if (!mounted.current || downloadCtrl.current !== c) return
        if (err instanceof UsageRequestError && err.canceled) {
          setStatus('已取消原件下载')
          return
        }
        if (c.signal.aborted) return
        setError(err instanceof Error ? err.message : '读取原件失败')
      } finally {
        if (mounted.current && downloadCtrl.current === c) setDownloading(null)
      }
    },
    [saveBlob],
  )

  const rangeText = usageLocatorRangeText({
    project,
    issue,
    recordEventId,
    recordDigest,
    recordRel,
    recordChannel,
    recordConversation,
    recordKey,
    recordKind,
    factFile,
    factLine,
  })

  if (!hasBasis) {
    const hasAnchor = Boolean(recordEventId || recordDigest)
    return (
      <p className="text-xs text-inkMuted" data-testid="usage-original-missing-basis">
        {hasAnchor
          ? '原件定位依据缺失：缺少项目或工单范围，无法核对原件。'
          : '原件定位依据缺失：未记录事件 ID 或原件摘要。'}
        可定位范围：{rangeText}。
      </p>
    )
  }

  const files: { entry: JournalFile; label: string }[] = []
  if (detail) {
    const seen = new Set<string>()
    const push = (entry: JournalFile, label: string) => {
      const key = `${entry.rel}\u001f${entry.digest}`
      if (seen.has(key)) return
      seen.add(key)
      files.push({ entry, label })
    }
    for (const f of detail.files) {
      if (matchFile(f, recordDigest, recordRel)) {
        push(f, recordRel ? `用量归档原件 ${recordRel}` : '用量归档原件')
      }
    }
    if (factFile) {
      const nativeRel = factFile.startsWith('native/') ? factFile : `native/${factFile}`
      for (const f of detail.files) {
        if (f.rel === nativeRel || f.rel === factFile) {
          push(f, `事实引用的原生文件 ${factFile}${factLine ? `:${factLine}` : ''}`)
        }
      }
    }
  }
  const digestMatched = Boolean(
    detail && recordDigest && detail.files.some((f) => matchFile(f, recordDigest, recordRel)),
  )

  return (
    <div className="mt-2 space-y-2 rounded-md bg-surface p-2 text-xs" data-testid="usage-original">
      <div className="flex flex-wrap items-center gap-2">
        {recordDigest && (
          <span className="font-mono" title={recordDigest}>
            原件摘要 {recordDigest.slice(0, 12)}
          </span>
        )}
        {recordRel && <span>{recordRel}</span>}
        {hasEventAnchor && !detail && (
          <button
            type="button"
            className="rounded border border-line px-2 py-0.5 hover:text-ink disabled:opacity-50"
            disabled={loading}
            onClick={() => void loadJournal()}
          >
            {loading ? '加载原件信息…' : '按需加载原件信息'}
          </button>
        )}
        {hasEventAnchor && detail && (
          <button
            type="button"
            className="rounded border border-line px-2 py-0.5 hover:text-ink disabled:opacity-50"
            disabled={loading}
            onClick={() => void loadJournal()}
          >
            刷新原件状态
          </button>
        )}
        {(loading || downloading) && (
          <button
            type="button"
            className="rounded border border-line px-2 py-0.5 hover:text-ink"
            onClick={cancelAll}
          >
            取消
          </button>
        )}
        {(!hasEventAnchor || (detail && !digestMatched)) && hasDigestAnchor && (
          <button
            type="button"
            className="rounded border border-line px-2 py-0.5 hover:text-ink disabled:opacity-50"
            disabled={downloading !== null}
            onClick={() =>
              void fetchAndSave(
                `/api/logs/artifact?${new URLSearchParams({
                  project: project as string,
                  issue: issue as string,
                  digest: recordDigest as string,
                }).toString()}`,
                safeName(recordRel, `original-${(recordDigest as string).slice(0, 12)}`),
              )
            }
          >
            按记录摘要核对并下载原件
          </button>
        )}
      </div>

      {detail && detail.gaps.length > 0 && (
        <p className="text-inkMuted">日志摘要记录的缺口：{detail.gaps.join('；')}</p>
      )}
      {detail && files.length === 0 && (
        <p className="text-inkMuted" data-testid="usage-original-no-match">
          原件定位依据缺失：日志摘要未列出匹配的原件。可定位范围：{rangeText}。
        </p>
      )}
      {detail && files.length > 0 && (
        <ul className="space-y-1">
          {files.map(({ entry, label }) => (
            <li
              key={`${entry.rel}-${entry.digest}`}
              className="flex flex-wrap items-center gap-2"
              data-testid="usage-original-file"
            >
              <span>{label}</span>
              <span className="font-mono" title={entry.digest}>
                {entry.digest.slice(0, 12)}
              </span>
              <span
                className={
                  entry.status === 'online'
                    ? 'text-ok'
                    : entry.status === 'missing' || entry.status === 'corrupt'
                      ? 'text-danger'
                      : 'text-inkMuted'
                }
              >
                {fileStatusText(entry.status)}
              </span>
              {entry.status === 'online' && entry.download_url && (
                <button
                  type="button"
                  className="rounded border border-line px-2 py-0.5 hover:text-ink disabled:opacity-50"
                  disabled={downloading !== null}
                  onClick={() =>
                    void fetchAndSave(
                      entry.download_url as string,
                      safeName(entry.rel, `original-${entry.digest.slice(0, 12)}`),
                    )
                  }
                >
                  {downloading === safeName(entry.rel, `original-${entry.digest.slice(0, 12)}`)
                    ? '下载中…'
                    : '下载原件'}
                </button>
              )}
            </li>
          ))}
        </ul>
      )}
      {error && (
        <p role="alert" className="text-danger">
          {error}
        </p>
      )}
      {status && <p className="text-inkMuted">{status}</p>}
    </div>
  )
}
