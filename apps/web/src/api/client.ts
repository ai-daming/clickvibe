// apiClient is the single wrapped entry for /api/* requests. Every request
// is issued with cache: 'no-store' (the console hot-upgrades with the
// server) and failures surface as a redacted, readable ApiError instead of
// an uncaught exception: no stack traces, no tokens, no server internals.

export class ApiError extends Error {
  readonly status: number
  constructor(status: number, message: string) {
    super(message)
    this.name = 'ApiError'
    this.status = status
  }
}

const TIMEOUT_MS = 30_000

const FRIENDLY: Record<number, string> = {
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

function friendly(status: number, serverMessage?: string): string {
  // The server's {error} message is already bounded and redacted; use it
  // when present, otherwise fall back to a generic per-status wording.
  if (serverMessage) return serverMessage
  return FRIENDLY[status] ?? `请求失败（${status}）`
}

interface ApiErrorBody {
  error?: unknown
}

async function parseErrorBody(res: Response): Promise<string | undefined> {
  try {
    const body = (await res.json()) as ApiErrorBody
    if (body && typeof body.error === 'string' && body.error.trim() !== '') {
      return body.error.trim()
    }
  } catch {
    // Non-JSON or empty error body: fall through to the generic wording.
  }
  return undefined
}

function timeoutError(): ApiError {
  return new ApiError(0, '请求超时，请检查网络后重试')
}

function networkError(): ApiError {
  return new ApiError(0, '网络异常，请检查网络连接后重试')
}

export async function apiGet<T>(path: string, init?: RequestInit): Promise<T> {
  return apiFetch<T>(path, init)
}

export async function apiPost<T>(
  path: string,
  body?: unknown,
  init?: RequestInit,
): Promise<T> {
  return apiFetch<T>(path, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body ?? {}),
    ...init,
  })
}

async function apiFetch<T>(path: string, init?: RequestInit): Promise<T> {
  let res: Response
  try {
    res = await fetch(path, {
      ...init,
      cache: 'no-store',
      headers: { Accept: 'application/json', ...init?.headers },
      signal: AbortSignal.timeout(TIMEOUT_MS),
    })
  } catch (err) {
    if (err instanceof DOMException && err.name === 'TimeoutError') {
      throw timeoutError()
    }
    throw networkError()
  }
  if (!res.ok) {
    throw new ApiError(res.status, friendly(res.status, await parseErrorBody(res)))
  }
  const ct = res.headers.get('Content-Type') ?? ''
  if (!ct.includes('json')) {
    throw new ApiError(res.status, '服务返回了无法解析的数据格式')
  }
  try {
    return (await res.json()) as T
  } catch {
    throw new ApiError(res.status, '服务返回了无法解析的数据内容')
  }
}
