import type { ApiFailure } from '@/lib/api-error'
import { type JsonGetOptions, writeJson } from '@/lib/http'

export type DrainMode = 'stage' | 'task'
type RequestOptions = Omit<JsonGetOptions, 'path'>

interface DrainState {
  draining: boolean
  drain_mode: DrainMode | ''
}

interface Capacity {
  max_concurrent_tasks: number
  etag: string
}

export async function drainNode(options: RequestOptions, mode: DrainMode): Promise<DrainState> {
  return (await writeJson<DrainState>({ ...options, method: 'POST', path: '/api/v1/node/drain', body: { mode } })).data
}

export async function undrainNode(options: RequestOptions): Promise<DrainState> {
  return (await writeJson<DrainState>({ ...options, method: 'POST', path: '/api/v1/node/undrain' })).data
}

export async function scanNode(options: RequestOptions): Promise<{ status: 'queued' }> {
  return (await writeJson<{ status: 'queued' }>({ ...options, method: 'POST', path: '/api/v1/discovery/scan' })).data
}

export async function hardStopNode(options: RequestOptions): Promise<{ shutting_down: true }> {
  return (
    await writeJson<{ shutting_down: true }>({
      ...options,
      method: 'POST',
      path: '/api/v1/node/shutdown?kill_runners=true',
    })
  ).data
}

export async function saveNodeCapacity(options: RequestOptions, capacity: number): Promise<Capacity> {
  const { data, status } = await writeJson<Capacity>({
    ...options,
    method: 'PUT',
    path: '/api/v1/node/config',
    body: { max_concurrent_tasks: capacity },
  })
  if (!Number.isSafeInteger(data?.max_concurrent_tasks) || data.max_concurrent_tasks <= 0) {
    throw {
      kind: 'malformed',
      status,
      message: 'The daemon did not return a valid configured capacity.',
    } satisfies ApiFailure
  }
  return data
}
