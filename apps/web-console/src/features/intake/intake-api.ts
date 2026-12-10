import { getJson, writeJson } from '@/lib/http'

export interface Run {
  phase: string
  status: string
  started_at?: number
  finished_at?: number
  backend?: string
  provider?: string
  model?: string
  actual_model?: string
  tokens_in?: number | null
  tokens_out?: number | null
  cause?: string
}

export interface Session {
  id: string
  repo: string
  revision: number
  status: string
  messages?: {
    id: string
    role: 'user' | 'assistant'
    text: string
    attachments?: { name: string }[]
  }[]
  actions?: string[]
  issue_key?: string
  issue_url?: string
  error?: string
  runs?: Run[]
}

export interface Input {
  id: string
  kind: string
  text?: string
  revision?: number
  attachments?: { name: string; content_type: string; data_base64: string }[]
}

export async function postIntake(repo: string, input: Input): Promise<{ data: Session }> {
  return writeJson<Session>({
    path: '/api/v1/intakes',
    method: 'POST',
    body: { repo, input },
    idempotencyKey: input.id,
  })
}

export async function getIntakes(signal?: AbortSignal) {
  const response = await getJson<{ intakes: Session[] }>({ path: '/api/v1/intakes', signal })
  return response.intakes
}

export async function getIntake(id: string, signal?: AbortSignal) {
  return getJson<Session>({ path: `/api/v1/intakes/${encodeURIComponent(id)}`, signal })
}

export async function postInput(id: string, input: Input): Promise<{ data: Session }> {
  return writeJson<Session>({
    path: `/api/v1/intakes/${encodeURIComponent(id)}/inputs`,
    method: 'POST',
    body: input,
    idempotencyKey: input.id,
  })
}
