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
  // Strict #1082 shape: a non-empty `error` string plus a `runners` field
  // that is either null (the real Server's zero-issue list marshals as
  // null, not []) or an array. Anything else is not this contract and must
  // fall back to the generic 422 handling instead of being shown as
  // capability diagnostics.
  const error = typeof raw.error === 'string' ? bounded(raw.error, 1000) : ''
  const runnersField = raw.runners
  const hasRunnersField = 'runners' in raw && (runnersField === null || Array.isArray(runnersField))
  if (error === '' || !hasRunnersField) return undefined

  const runners: CapabilityRunnerIssue[] = []
  if (Array.isArray(runnersField)) {
    for (const item of runnersField.slice(0, 64)) {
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
