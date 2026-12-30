// #1082/#1087 structured server capability-gate refusal.
//
// PUT /api/models/config/... and every model-bearing identity write answer
// 422 with the bounded, documented shape
//
//   { "error": string, "runners": [{ "runner": string, "state": string,
//                                    "reason": string }] }
//
// (writeModelConfigFailure / writeIdentityFailure in
// apps/internal/server/model_config_http.go and identity_http.go). This
// module parses only those contract fields and bounds every string: an
// unexpected field or an oversized/unstructured error body never reaches the
// UI. Other status codes keep the local-only ApiError wording.

export interface CapabilityRunnerIssue {
  runner: string
  state: string
  reason: string
}

export interface CapabilityFailure {
  error: string
  runners: CapabilityRunnerIssue[]
}

function bounded(value: unknown, max: number): string {
  if (typeof value !== 'string') return ''
  return value.replace(/\s+/g, ' ').trim().slice(0, max)
}

export function parseCapabilityFailure(payload: unknown): CapabilityFailure | undefined {
  if (typeof payload !== 'object' || payload === null || Array.isArray(payload)) return undefined
  const raw = payload as Record<string, unknown>
  const error = bounded(raw.error, 1000)
  const rawRunners = raw.runners
  if (error === '' && !Array.isArray(rawRunners)) return undefined

  const runners: CapabilityRunnerIssue[] = []
  if (Array.isArray(rawRunners)) {
    for (const item of rawRunners.slice(0, 64)) {
      if (typeof item !== 'object' || item === null || Array.isArray(item)) continue
      const r = item as Record<string, unknown>
      const runner = bounded(r.runner, 128)
      const reason = bounded(r.reason, 400)
      if (runner === '' && reason === '') continue
      runners.push({ runner, state: bounded(r.state, 40), reason })
    }
  }
  if (error === '' && runners.length === 0) return undefined
  return {
    error: error || 'Server 拒绝了该模型配置：没有在线 Runner 满足能力要求。',
    runners,
  }
}
