import { redactSecrets, toSingleLine } from '@/lib/api-error'
import { getJson, writeJson } from '@/lib/http'

const playbooksPath = '/api/v1/maintenance/playbooks'
const issuesPath = '/api/v1/maintenance/issues'
const creationCodes = [
  'github_create_failed',
  'idempotency_key_conflict',
  'idempotency_key_pending',
  'discovery_repo_disabled',
  'discovery_not_initialized',
  'discovery_start_floor_not_reached',
  'discovery_cursor_unavailable',
  'issue_creation_unavailable',
  'csrf_rejected',
  'invalid_json',
  'invalid_request',
  'invalid_idempotency_key',
  'repo_not_found',
  'body_too_large',
]

interface Playbook {
  id: string
  title: string
  description: string
}

export interface Draft {
  title: string
  body: string
}

export interface Issue {
  issue_number: number
  issue_url: string
  title: string
  scan_warning?: string
}

interface MaintenanceRequest {
  repo: string
  playbook_id: string
  target_scope: string
  non_goals: string[]
  extra_constraints: string[]
}

function lines(text: string): string[] {
  return text
    .split(/\r?\n/)
    .map((line) => line.trim())
    .filter(Boolean)
}

export function serializeRequest(repo: string, preset: string, scope: string, nonGoals: string, constraints: string) {
  if (!repo || !preset || !scope.trim()) return undefined
  return JSON.stringify({
    repo,
    playbook_id: preset,
    target_scope: scope.trim(),
    non_goals: lines(nonGoals),
    extra_constraints: lines(constraints),
  } satisfies MaintenanceRequest)
}

export function parseRequest(body: string): MaintenanceRequest | undefined {
  try {
    const value = JSON.parse(body) as Partial<MaintenanceRequest> | null
    if (
      value &&
      typeof value.repo === 'string' &&
      /^[A-Za-z0-9-]+\/[A-Za-z0-9_.-]+$/.test(value.repo) &&
      typeof value.playbook_id === 'string' &&
      typeof value.target_scope === 'string' &&
      Array.isArray(value.non_goals) &&
      value.non_goals.every((item) => typeof item === 'string') &&
      Array.isArray(value.extra_constraints) &&
      value.extra_constraints.every((item) => typeof item === 'string')
    )
      return value as MaintenanceRequest
  } catch {
    // A damaged tab record cannot be used to send a request.
  }
  return undefined
}

function requestSecrets(body: string): string[] {
  const request = parseRequest(body)
  if (!request) return [body]
  return [body, request.target_scope, ...request.non_goals, ...request.extra_constraints].filter(
    (value) => value.length >= 4,
  )
}

export async function listPlaybooks(signal: AbortSignal) {
  const data = await getJson<{ playbooks: Playbook[] }>({ path: playbooksPath, signal })
  if (
    !Array.isArray(data?.playbooks) ||
    !data.playbooks.every(
      (item) => typeof item?.id === 'string' && typeof item.title === 'string' && typeof item.description === 'string',
    )
  )
    throw { kind: 'malformed', status: 200, message: 'Expected a playbook catalog from the daemon.' }
  return data.playbooks
}

export async function previewContract(serializedBody: string, signal: AbortSignal) {
  const { data, status } = await writeJson<Draft>({
    path: `${playbooksPath}/preview`,
    method: 'POST',
    serializedBody,
    signal,
    secrets: requestSecrets(serializedBody),
  })
  if (typeof data?.title !== 'string' || typeof data.body !== 'string') {
    throw { kind: 'malformed', status, message: 'Expected a contract preview from the daemon.' }
  }
  return data
}

export async function createIssue(serializedBody: string, idempotencyKey: string) {
  const secrets = [...requestSecrets(serializedBody), idempotencyKey]
  const { data, status, journalUnconfirmed } = await writeJson<Issue>({
    path: issuesPath,
    method: 'POST',
    serializedBody,
    idempotencyKey,
    readJournalStatus: true,
    exactErrorCodes: creationCodes,
    secrets,
  })
  if (
    status !== 201 ||
    !Number.isSafeInteger(data?.issue_number) ||
    data.issue_number < 1 ||
    typeof data.title !== 'string' ||
    typeof data.issue_url !== 'string' ||
    !/^https:\/\/github\.com\/[A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+\/issues\/\d+$/i.test(data.issue_url) ||
    !data.issue_url.endsWith(`/issues/${data.issue_number}`)
  )
    throw { kind: 'malformed', status, message: 'Expected a confirmed GitHub issue from the daemon.' }
  return {
    issue: {
      ...data,
      ...(typeof data.scan_warning === 'string'
        ? { scan_warning: toSingleLine(redactSecrets(data.scan_warning, secrets)) }
        : {}),
    },
    unconfirmed: journalUnconfirmed === true,
  }
}
