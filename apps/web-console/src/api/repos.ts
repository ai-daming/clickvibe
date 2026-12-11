import type { ApiFailure } from '@/lib/api-error'
import { getJsonResponse, type JsonGetOptions, writeJson } from '@/lib/http'
import { readBranchName } from '@/lib/wire-fields'

type RepoRequest = Omit<JsonGetOptions, 'path'> & { repo: string }

export interface RepoConfig {
  config: Record<string, unknown> & {
    base_branch?: string | undefined
    protected_branches?: string[] | undefined
  }
  etag: string
}

function configPath(repo: string): string {
  const [owner, name, ...extra] = repo.split('/')
  if (!owner || !name || extra.length || [owner, name].some((part) => part === '.' || part === '..')) {
    throw new Error('Repository must have an owner and name.')
  }
  return `/api/v1/repos/${encodeURIComponent(owner)}/${encodeURIComponent(name)}/config`
}

function isStrongEtag(value: unknown): value is string {
  // RFC 9110 opaque-tag syntax, including the quoted empty tag.
  return typeof value === 'string' && /^"[!#-~\x80-\xFF]*"$/.test(value)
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
    // A proxy can weaken the response header while the JSON ETag stays strong.
    const bodyEtag = 'etag' in data ? data.etag : undefined
    const etag = isStrongEtag(header) ? header : isStrongEtag(bodyEtag) ? bodyEtag : undefined
    if (etag !== undefined) {
      const config = data.config as Record<string, unknown>
      return {
        config: {
          ...config,
          base_branch: readBranchName(config.base_branch),
          protected_branches: Array.isArray(config.protected_branches)
            ? config.protected_branches.filter((rule): rule is string => typeof rule === 'string' && rule.trim() !== '')
            : undefined,
        },
        etag,
      }
    }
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
  if (!isStrongEtag(etag)) throw new Error('Load the repository configuration before saving.')
  const result = await writeJson<unknown>({
    ...options,
    path: configPath(repo),
    method: 'PUT',
    body: override,
    ifMatch: etag,
  })
  return configResult(result.data, result.etag, result.status)
}
