import type { ApiFailure } from '@/lib/api-error'
import { getJsonResponse, type JsonGetOptions, writeJson } from '@/lib/http'

type RepoRequest = Omit<JsonGetOptions, 'path'> & { repo: string }

interface RepoConfig {
  config: Record<string, unknown>
  etag: string
}

function configPath(repo: string): string {
  const [owner, name, ...extra] = repo.split('/')
  if (!owner || !name || extra.length || [owner, name].some((part) => part === '.' || part === '..')) {
    throw new Error('Repository must have an owner and name.')
  }
  return `/api/v1/repos/${encodeURIComponent(owner)}/${encodeURIComponent(name)}/config`
}

function configResult(data: unknown, header: string | null, status: number): RepoConfig {
  if (
    data &&
    typeof data === 'object' &&
    'config' in data &&
    data.config &&
    typeof data.config === 'object' &&
    !Array.isArray(data.config)
  ) {
    const etag = header || ('etag' in data && typeof data.etag === 'string' ? data.etag : '')
    // Require a specific strong ETag. A wildcard would not protect the draft.
    if (/^"[^"\r\n]*"$/.test(etag)) return { config: data.config as Record<string, unknown>, etag }
  }
  throw {
    kind: 'malformed',
    status,
    message: 'Expected a repository configuration and a strong ETag from the daemon.',
  } satisfies ApiFailure
}

export async function fetchRepoConfig({ repo, ...options }: RepoRequest): Promise<RepoConfig> {
  const result = await getJsonResponse<unknown>({ ...options, path: configPath(repo) })
  return configResult(result.data, result.etag, result.status)
}

export async function saveRepoConfig(
  { repo, ...options }: RepoRequest,
  override: Record<string, unknown>,
  etag: string,
): Promise<RepoConfig> {
  if (!/^"[^"\r\n]*"$/.test(etag)) throw new Error('Load the repository configuration before saving.')
  const result = await writeJson<unknown>({
    ...options,
    path: configPath(repo),
    method: 'PUT',
    body: override,
    ifMatch: etag,
  })
  return configResult(result.data, result.etag, result.status)
}
