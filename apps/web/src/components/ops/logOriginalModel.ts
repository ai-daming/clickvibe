import type { LogOriginalView } from '../../api/types'

// Pure model helpers for the on-demand log original panel: scoped response
// validation, redacted failure wording, label formatting and safe download
// names. No React or fetch-state lives here, so the loader and the details
// view stay focused on their own responsibilities.

export const REQUEST_TIMEOUT_MS = 30_000
export const DOWNLOAD_TIMEOUT_MS = 60_000

/** Human-readable scope of one original request, for diagnostics. */
export function originalScopeLabel(project: string, issue: string, id: string): string {
  return [
    project ? `项目 ${project}` : '项目未记录',
    issue ? `工单 #${issue}` : '工单未记录',
    id ? `事件 ${id}` : '事件 ID 未记录',
  ].join(' · ')
}

export interface ItemState {
  status: 'loading' | 'error'
  message?: string
}

export class HttpFailure extends Error {
  readonly status: number
  constructor(status: number) {
    super(String(status))
    this.status = status
  }
}

export class PayloadFailure extends Error {}

function isRecord(v: unknown): v is Record<string, unknown> {
  return typeof v === 'object' && v !== null
}

/**
 * A /api/logs/event response is usable only when it names the exact event
 * and scope that were requested. Anything else is rejected instead of
 * pairing a late/foreign body with the current row.
 */
export function validateOriginal(
  raw: unknown,
  project: string,
  issue: string,
  id: string,
): LogOriginalView | null {
  if (!isRecord(raw) || !isRecord(raw.event)) return null
  const event = raw.event
  if (typeof event.id !== 'string' || event.id !== id) return null
  if (typeof event.text !== 'string') return null
  if (typeof event.project === 'string' && event.project !== '' && event.project !== project) return null
  if (typeof event.issue === 'string' && event.issue !== '' && event.issue !== issue) return null
  if (!isRecord(raw.origin)) return null
  if (raw.attachments !== undefined && raw.attachments !== null && !Array.isArray(raw.attachments)) return null
  if (raw.journal !== undefined && raw.journal !== null) {
    if (!isRecord(raw.journal)) return null
    if (
      raw.journal.files !== undefined &&
      raw.journal.files !== null &&
      !Array.isArray(raw.journal.files)
    ) {
      return null
    }
    if (
      raw.journal.gaps !== undefined &&
      raw.journal.gaps !== null &&
      !Array.isArray(raw.journal.gaps)
    ) {
      return null
    }
  }
  return raw as unknown as LogOriginalView
}

/**
 * Fetch one JSON response with the console's no-store contract. Error bodies
 * are never read: the local wording below is the only failure text and can
 * never echo server paths, credentials or private records.
 */
export async function fetchLogJson(path: string, signal: AbortSignal): Promise<unknown> {
  const res = await fetch(path, {
    cache: 'no-store',
    headers: { Accept: 'application/json' },
    signal,
  })
  if (!res.ok) {
    void res.body?.cancel().catch(() => {})
    throw new HttpFailure(res.status)
  }
  const contentType = res.headers.get('Content-Type') ?? ''
  if (!contentType.includes('json')) {
    void res.body?.cancel().catch(() => {})
    throw new PayloadFailure('服务返回了无法解析的数据格式')
  }
  try {
    return await res.json()
  } catch {
    throw new PayloadFailure('服务返回了无法解析的数据内容')
  }
}

export function loadFailureMessage(err: unknown, timedOut: boolean): string {
  if (timedOut) return '请求超时，请检查网络后重试'
  if (err instanceof PayloadFailure) return err.message
  if (err instanceof HttpFailure) return statusFailureMessage(err.status)
  if (err instanceof DOMException && (err.name === 'TimeoutError' || err.name === 'AbortError')) {
    return '加载已中断，请重试'
  }
  return '网络异常，请检查网络连接后重试'
}

export function statusFailureMessage(status: number): string {
  switch (status) {
    case 400:
      return '事件定位参数无效，请重新定位'
    case 401:
      return '登录状态已失效，请重新认证后再试'
    case 403:
      return '没有查看此记录的权限'
    case 404:
      // Missing, foreign and legacy-unavailable records share one wording
      // so the UI never reveals whether a private record exists.
      return '未找到该记录（可能已缺失或当前不可见）'
    case 410:
      return '该记录的原件已过期'
    case 500:
      return '读取原文失败，原件可能损坏或暂时不可读'
    case 502:
    case 503:
      return '服务暂时不可用，请稍后重试'
    case 504:
      return '服务响应超时，请稍后重试'
    default:
      return `读取原文失败（${status}）`
  }
}

export function downloadFailureMessage(status: number): string {
  switch (status) {
    case 400:
      return '下载参数无效，无法下载'
    case 401:
      return '登录状态已失效，请重新认证后再试'
    case 403:
      return '没有下载此原件的权限'
    case 404:
      return '未找到该原件（可能已缺失或当前不可见）'
    case 410:
      return '原件已过期，无法下载'
    case 500:
      return '原件校验失败或已损坏，无法下载'
    case 502:
    case 503:
      return '服务暂时不可用，请稍后重试下载'
    case 504:
      return '下载超时，请检查网络后重试'
    default:
      return `下载失败（${status}）`
  }
}

export function downloadFailureText(err: unknown, timedOut: boolean, aborted: boolean): string {
  if (timedOut) return '下载超时，请检查网络后重试'
  if (aborted) return '下载已取消'
  if (err instanceof HttpFailure) return downloadFailureMessage(err.status)
  return '网络异常，请检查网络连接后重试'
}

export function safeDownloadName(path: string | undefined, fallback: string): string {
  const leaf = (path ?? '').split(/[\\/]/).filter(Boolean).pop() ?? ''
  const cleaned = leaf.replace(/[^\w.\-]+/g, '_').slice(0, 120)
  if (!cleaned || /^[0-9a-f]{64}$/i.test(cleaned)) return fallback
  return cleaned
}

export function shortDigest(digest: string): string {
  return digest.length > 12 ? digest.slice(0, 12) : digest
}

export function formatBytes(size: number | undefined): string | null {
  if (typeof size !== 'number' || !Number.isFinite(size) || size < 0) return null
  if (size < 1024) return `${size} B`
  if (size < 1024 * 1024) return `${(size / 1024).toFixed(1)} KiB`
  return `${(size / (1024 * 1024)).toFixed(1)} MiB`
}

export function storageLabel(storage: string): string {
  return (
    {
      online: '在线记录',
      archive: '工单归档',
      segment: '工单归档分段',
      artifact: '成果原件库',
      original: '流式原件库',
      missing: '缺失',
    }[storage] ?? (storage || '未知')
  )
}

export function phaseLabel(phase: string | undefined): string {
  return (
    {
      online: '在线',
      compressed: '已归档压缩',
      compacted: '旧版精简',
    }[phase ?? ''] ?? (phase || '未知')
  )
}

export function outcomeLabel(outcome: string | undefined): string {
  if (!outcome) return ''
  const label =
    {
      ok: '成功',
      failover: '失败切换',
      timeout: '超时',
      watchdog: '看门狗中断',
      error: '错误',
      cancelled: '已取消',
      interrupted: '已中断',
      delivered: '已送达',
      failed: '失败',
      evidence_failed: '测试证据有缺口',
    }[outcome] ?? outcome
  return label === outcome ? outcome : `${label}（${outcome}）`
}

export function journalKindLabel(kind: string | undefined): string {
  if (!kind) return 'CLI 启动'
  const label =
    {
      lifecycle: '生命周期证据',
      message: '成员消息证据',
      tool: '工具调用证据',
      check: '检查输出证据',
      scene: '场景快照证据',
    }[kind]
  return label ? `${label}（${kind}）` : kind
}

export function journalFileLabel(rel: string): string | null {
  const leaf = rel.split('/').pop() ?? rel
  return (
    {
      'args.json': '工具参数',
      'arguments.json': '工具参数',
      'result.json': '工具结果',
      'result.txt': '工具结果',
      'full-output.txt': '完整输出',
      'stdout.raw': '标准输出',
      'stderr.raw': '标准错误',
      'report.json': '执行报告',
      'message.json': '消息内容',
      'message.txt': '消息内容',
      'handoff.json': '交接记录',
      'activity.txt': '活动记录',
      'diff.patch': '差异补丁',
      'sessions.txt': '会话清单',
      'cwd.txt': '工作目录',
      'head.txt': '提交基线',
      'dirty.txt': '工作区状态',
      'gaps.txt': '记录缺口',
    }[leaf] ??
    (leaf === 'files.json' ||
    leaf === 'checkout-start.json' ||
    leaf === 'checkout-end.json' ||
    leaf === 'correlation.json'
      ? '工具现场'
      : null)
  )
}

export function attachmentStatusLabel(status: string | undefined): string {
  if (!status) return '状态未记录'
  return (
    {
      online: '在线',
      archived: '已归档（可下载）',
      keep: '在线',
      compressed: '已归档（可下载）',
      expired: '已过期',
      corrupt: '已损坏',
      missing: '缺失',
    }[status] ?? status
  )
}

export function attachmentBlocked(status: string | undefined): boolean {
  return status === 'missing' || status === 'corrupt' || status === 'expired'
}

export function journalFileStatusLabel(status: string | undefined): string {
  if (!status) return '状态未知'
  return (
    {
      online: '在线（可下载）',
      missing: '缺失',
      corrupt: '损坏',
    }[status] ?? status
  )
}

export function omitKey<T>(map: Record<string, T>, key: string): Record<string, T> {
  const next = { ...map }
  delete next[key]
  return next
}
