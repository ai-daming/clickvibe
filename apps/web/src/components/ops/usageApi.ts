// No-store JSON transport for the 模型用量 view (issue #646).
//
// The shared apiGet helper does not take an external AbortSignal, while
// usage queries can scan cold archives and must be cancellable without
// leaving a stale response behind. This module keeps that single read path
// for /api/usage and the on-demand original lookups of the usage detail:
// every request is no-store, bounded by a 30s timeout, cancellable, and
// any failure is mapped to local redacted wording — the server body is
// never read or shown.

export class UsageRequestError extends Error {
  readonly status: number
  readonly canceled: boolean
  constructor(message: string, status = 0, canceled = false) {
    super(message)
    this.name = 'UsageRequestError'
    this.status = status
    this.canceled = canceled
  }
}

const TIMEOUT_MS = 30_000

const FRIENDLY: Record<number, string> = {
  400: '用量查询参数无效，请检查日期、时区与条数',
  401: '登录状态已失效，请重新认证后再试',
  403: '没有执行此操作的权限',
  404: '请求的资源不存在',
  405: '请求方式不被允许',
  410: '资源已过期',
  500: '服务出现内部错误，请稍后重试',
  502: '服务暂时不可用，请稍后重试',
  503: '服务暂时不可用，请稍后重试',
  504: '服务响应超时，请稍后重试',
}

function friendlyStatus(status: number, family: 'usage' | 'original'): string {
  if (status === 400 && family === 'usage') {
    return FRIENDLY[400]
  }
  if (status === 400) return '请求参数无效'
  return FRIENDLY[status] ?? `请求失败（${status}）`
}

function classify(
  external: AbortSignal,
  timedOut: () => boolean,
): UsageRequestError {
  if (external.aborted) return new UsageRequestError('已取消本次查询', 0, true)
  if (timedOut()) return new UsageRequestError('请求超时，请检查网络后重试')
  return new UsageRequestError('网络异常，请检查网络连接后重试')
}

/**
 * Fetch one no-store JSON endpoint with combined caller cancellation and a
 * bounded timeout. `family` chooses the redacted 400 wording.
 */
export async function fetchJsonNoStore(
  path: string,
  signal: AbortSignal,
  family: 'usage' | 'original' = 'usage',
): Promise<unknown> {
  const ctrl = new AbortController()
  let didTimeout = false
  const timer = setTimeout(() => {
    didTimeout = true
    ctrl.abort()
  }, TIMEOUT_MS)
  const onAbort = () => ctrl.abort()
  if (signal.aborted) ctrl.abort()
  else signal.addEventListener('abort', onAbort, { once: true })
  try {
    let res: Response
    try {
      res = await fetch(path, {
        cache: 'no-store',
        headers: { Accept: 'application/json' },
        signal: ctrl.signal,
      })
    } catch {
      throw classify(signal, () => didTimeout)
    }
    if (!res.ok) {
      void res.body?.cancel().catch(() => {})
      throw new UsageRequestError(friendlyStatus(res.status, family), res.status)
    }
    const ct = res.headers.get('Content-Type') ?? ''
    if (!ct.includes('json')) {
      void res.body?.cancel().catch(() => {})
      throw new UsageRequestError('服务返回了无法解析的数据格式', res.status)
    }
    try {
      return await res.json()
    } catch {
      if (signal.aborted || didTimeout) throw classify(signal, () => didTimeout)
      throw new UsageRequestError('服务返回了无法解析的数据内容', res.status)
    }
  } finally {
    clearTimeout(timer)
    signal.removeEventListener('abort', onAbort)
  }
}

export async function fetchUsageReport(
  query: string,
  signal: AbortSignal,
): Promise<unknown> {
  return fetchJsonNoStore(`/api/usage?${query}`, signal, 'usage')
}

/**
 * Download verified bytes on demand (original artifact). The response is
 * fully buffered only after a successful 2xx; error bodies are discarded
 * unread so no server detail can reach the UI.
 */
export async function downloadOriginal(
  url: string,
  signal: AbortSignal,
): Promise<Blob> {
  const ctrl = new AbortController()
  let didTimeout = false
  const timer = setTimeout(() => {
    didTimeout = true
    ctrl.abort()
  }, TIMEOUT_MS)
  const onAbort = () => ctrl.abort()
  if (signal.aborted) ctrl.abort()
  else signal.addEventListener('abort', onAbort, { once: true })
  try {
    let res: Response
    try {
      res = await fetch(url, {
        cache: 'no-store',
        headers: { Accept: 'application/octet-stream' },
        signal: ctrl.signal,
      })
    } catch {
      throw classify(signal, () => didTimeout)
    }
    if (!res.ok) {
      void res.body?.cancel().catch(() => {})
      const status = res.status
      let msg: string
      if (status === 404) msg = '原件缺失：归档中不存在该内容'
      else if (status === 410) msg = '原件已过期，无法取回'
      else if (status === 403) msg = '没有取回该原件的权限'
      else msg = friendlyStatus(status, 'original')
      throw new UsageRequestError(msg, status)
    }
    try {
      return await res.blob()
    } catch {
      if (signal.aborted || didTimeout) throw classify(signal, () => didTimeout)
      throw new UsageRequestError('读取原件内容失败，请稍后重试', res.status)
    }
  } finally {
    clearTimeout(timer)
    signal.removeEventListener('abort', onAbort)
  }
}
