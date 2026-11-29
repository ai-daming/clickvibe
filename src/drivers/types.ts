import type { ResolvedRoleBinding } from '../config/schema.ts'
import type { DriverKind, RoleName } from '../core/types.ts'

export type DriverStreamEvent =
  | { type: 'status'; message: string }
  | { type: 'text_delta'; text: string }
  | { type: 'thought_delta'; text: string }
  | { type: 'tool_call'; name: string; status?: string }
  | { type: 'usage'; raw: Record<string, unknown> }

export interface DriverRunRequest {
  role: RoleName
  binding: ResolvedRoleBinding
  prompt: string
  cwd: string
  resumeSessionId?: string
  signal?: AbortSignal
  onEvent?: (event: DriverStreamEvent) => void
}

export interface DriverRunResult {
  driver: Exclude<DriverKind, 'inherit'>
  text: string
  stopReason: 'completed' | 'cancelled' | 'error'
  remoteSessionId?: string
  modelUsed?: string
  error?: string
}

export interface AgentDriver {
  readonly kind: Exclude<DriverKind, 'inherit'>
  run(request: DriverRunRequest): Promise<DriverRunResult>
}
