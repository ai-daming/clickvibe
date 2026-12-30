import type {
  CapabilityReason,
  CapabilityState,
  EntryCapabilityView,
  IntakeCapabilityView,
  ModelLoginCapabilityView,
  RunnerCapabilitiesView,
} from '../../api/types'

// Issue #1064: browser-side validation and display wording for the
// non-sensitive capability block a Runner reports with its heartbeat.
// Absent fields stay unknown; the wire shape is fixed and carries no free
// text, credentials, account identifiers or host paths. Malformed entries
// degrade locally to unknown and are reported, never rendered as facts.

export const MODEL_LOGIN_IDS = ['zhipu', 'openai', 'anthropic'] as const
export const INTAKE_ENTRY_ID = 'intake' as const
// Trusted additional entry ids (mirrors the Runner wire contract). The
// dedicated Intake field is the only carrier of the "intake" id.
export const ENTRY_IDS = ['platform-verify'] as const

export const ENTRY_LABELS: Record<(typeof ENTRY_IDS)[number], string> = {
  'platform-verify': '平台核验命令启动',
}

export type CapabilityObservation =
  | { state: 'ready' | 'unavailable' }
  | { state: 'unknown'; reason: CapabilityReason }

export const CAPABILITY_REASON_NAMES: Record<CapabilityReason, string> = {
  'probe-failed': '探测失败',
  'probe-unsupported': '该 Runner 无法观测',
}

export interface NormalizedRunnerCapabilities {
  capabilities?: RunnerCapabilitiesView
  // Bounded local field labels for the existing malformed-data banner.
  invalidFields: string[]
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}

// Mirrors protocol.validPlatformVerifyToken: lowercase alnum, 1–16 chars.
function validPlatformToken(value: unknown): value is string {
  return typeof value === 'string' && /^[a-z0-9]{1,16}$/.test(value)
}

function validReason(value: unknown): value is CapabilityReason {
  return value === 'probe-failed' || value === 'probe-unsupported'
}

function parseObservation(raw: unknown): CapabilityObservation | null {
  if (!isRecord(raw)) return null
  const state = raw.state
  if (state !== 'ready' && state !== 'unavailable' && state !== 'unknown') return null
  const hasReason = raw.reason !== undefined && raw.reason !== null && raw.reason !== ''
  if (state === 'unknown') {
    if (!validReason(raw.reason)) return null
    return { state, reason: raw.reason }
  }
  // Confirmed ready/unavailable observations never carry a reason.
  if (hasReason) return null
  return { state }
}

export function normalizeRunnerCapabilities(raw: unknown): NormalizedRunnerCapabilities {
  if (!isRecord(raw)) return { capabilities: {}, invalidFields: ['能力状态'] }
  const invalidFields: string[] = []
  const capabilities: RunnerCapabilitiesView = {}

  if (raw.platform !== undefined && raw.platform !== null) {
    const platform = raw.platform
    if (
      isRecord(platform) &&
      validPlatformToken(platform.goos) &&
      validPlatformToken(platform.goarch)
    ) {
      capabilities.platform = { goos: platform.goos, goarch: platform.goarch }
    } else {
      invalidFields.push('平台能力')
    }
  }

  if (raw.model_logins !== undefined && raw.model_logins !== null) {
    if (!Array.isArray(raw.model_logins)) {
      invalidFields.push('模型登录能力')
    } else {
      const seen = new Set<string>()
      const list: ModelLoginCapabilityView[] = []
      let dropped = false
      for (const item of raw.model_logins) {
        if (!isRecord(item) || typeof item.id !== 'string') {
          dropped = true
          continue
        }
        const id = item.id
        if (
          !(MODEL_LOGIN_IDS as readonly string[]).includes(id) ||
          seen.has(id)
        ) {
          dropped = true
          continue
        }
        const observation = parseObservation(item)
        if (!observation) {
          dropped = true
          continue
        }
        seen.add(id)
        list.push({ id, ...observation })
      }
      if (dropped) invalidFields.push('模型登录能力')
      // Keep validated entries; a wholly malformed list stays unknown
      // instead of masquerading as an observed empty list.
      if (list.length > 0 || !dropped) capabilities.model_logins = list
    }
  }

  if (raw.intake !== undefined && raw.intake !== null) {
    const observation = parseObservation(raw.intake)
    if (!observation) invalidFields.push('Intake 能力')
    else capabilities.intake = observation
  }

  if (raw.entries !== undefined && raw.entries !== null) {
    if (!Array.isArray(raw.entries)) {
      invalidFields.push('入口能力')
    } else {
      const seen = new Set<string>()
      const list: EntryCapabilityView[] = []
      let dropped = false
      for (const item of raw.entries) {
        if (!isRecord(item) || typeof item.id !== 'string') {
          dropped = true
          continue
        }
        const id = item.id
        if (
          !(ENTRY_IDS as readonly string[]).includes(id) ||
          id === INTAKE_ENTRY_ID ||
          seen.has(id)
        ) {
          dropped = true
          continue
        }
        const observation = parseObservation(item)
        if (!observation) {
          dropped = true
          continue
        }
        seen.add(id)
        list.push({ id, ...observation })
      }
      if (dropped) invalidFields.push('入口能力')
      if (list.length > 0 || !dropped) capabilities.entries = list
    }
  }

  return { capabilities, invalidFields }
}

export function formatPlatform(platform?: RunnerCapabilitiesView['platform']): string {
  return platform ? `${platform.goos}/${platform.goarch}` : '未知'
}

// Issue #1084 follow-up: compact per-probe health chips on the Runner
// cards. Pure projection of the already-validated #1064 observations; no
// new facts and no mutation.
export interface ProbeHealthChip {
  label: string
  state: CapabilityState
  reason?: CapabilityReason
}

export function listProbeHealth(
  capabilities: RunnerCapabilitiesView | undefined,
): ProbeHealthChip[] {
  if (!capabilities) return []
  const chips: ProbeHealthChip[] = []
  for (const login of capabilities.model_logins ?? []) {
    chips.push({ label: login.id, state: login.state, reason: login.reason })
  }
  const intake = capabilities.intake
  if (intake) chips.push({ label: 'Intake', state: intake.state, reason: intake.reason })
  for (const entry of capabilities.entries ?? []) {
    chips.push({
      label: ENTRY_LABELS[entry.id as (typeof ENTRY_IDS)[number]] ?? entry.id,
      state: entry.state,
      reason: entry.reason,
    })
  }
  return chips
}

export function capabilityObservationText(
  observation: { state: CapabilityState; reason?: CapabilityReason } | undefined,
  historical = false,
): string {
  if (!observation) return '未知'
  const prefix = historical ? '最近上报' : ''
  if (observation.state === 'ready') return `${prefix}可用`
  if (observation.state === 'unavailable') return `${prefix}不可用`
  const reason = observation.reason ? CAPABILITY_REASON_NAMES[observation.reason] : '原因未记录'
  return `${prefix}未知（${reason}）`
}

export function formatModelLogins(
  logins: ModelLoginCapabilityView[] | undefined,
  historical = false,
): string {
  if (logins === undefined) return '未知'
  if (logins.length === 0) {
    return historical ? '最近上报未观测到模型登录' : '无（已观测）'
  }
  return logins.map(login => `${login.id}：${capabilityObservationText(login, historical)}`).join(' · ')
}

export function formatIntake(
  intake: IntakeCapabilityView | undefined,
  historical = false,
): string {
  return capabilityObservationText(intake, historical)
}

export function formatEntries(
  entries: EntryCapabilityView[] | undefined,
  historical = false,
): string {
  if (entries === undefined) return '未知'
  if (entries.length === 0) {
    return historical ? '最近上报未观测到附加入口' : '无（已观测）'
  }
  return entries
    .map(entry => {
      const label =
        ENTRY_LABELS[entry.id as (typeof ENTRY_IDS)[number]] ?? entry.id
      return `${label}：${capabilityObservationText(entry, historical)}`
    })
    .join(' · ')
}
