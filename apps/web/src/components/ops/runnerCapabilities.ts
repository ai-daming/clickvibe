import type {
  CLIAuthObservationView,
  CLIModelsView,
  CLIToolObservationView,
  CapabilityReason,
  CapabilityState,
  EntryCapabilityView,
  IntakeCapabilityView,
  ModelLoginCapabilityView,
  ObservationReason,
  ObservationState,
  PathObservationView,
  PathToolView,
  RunnerCapabilitiesView,
  RunnerPathKind,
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

// Issue #1079: trusted AI CLI identifiers and custom path classes.
export const CLI_TOOL_NAMES = ['codex', 'claude', 'pi'] as const
export const PATH_KINDS = ['toolchain', 'cli'] as const
export const PATH_KIND_LABELS: Record<RunnerPathKind, string> = {
  toolchain: '开发工具 PATH',
  cli: 'AI CLI 路径',
}
export const OBSERVATION_REASON_NAMES: Record<ObservationReason, string> = {
  'not-found': '未找到可执行文件',
  'sandbox-refused': '沙箱拒绝启动',
  timeout: '探测超时',
  'config-invalid': '配置无效',
  'path-invalid': '路径无效或不存在',
  'runtime-missing': '缺少运行依赖',
  'probe-failed': '探测失败',
  'probe-unsupported': '该 Runner 无法观测',
}
const UNAVAILABLE_REASONS: readonly ObservationReason[] = [
  'not-found',
  'sandbox-refused',
  'timeout',
  'config-invalid',
  'path-invalid',
  'runtime-missing',
]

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

function hasReasonValue(value: unknown): boolean {
  return value !== undefined && value !== null && value !== ''
}

function validObservationReason(value: unknown): value is ObservationReason {
  return (
    UNAVAILABLE_REASONS.includes(value as ObservationReason) ||
    validReason(value)
  )
}

function validCLIName(value: unknown): value is string {
  return typeof value === 'string' && (CLI_TOOL_NAMES as readonly string[]).includes(value)
}

function validLogicalToken(value: unknown, max: number): value is string {
  if (typeof value !== 'string' || value.length === 0 || value.length > max) return false
  if (value.includes('/') || value.includes('\\') || value.startsWith('~')) return false
  for (const ch of value) {
    const code = ch.codePointAt(0) ?? 0
    if (code < 0x20 || code === 0x7f) return false
  }
  return true
}

function validModelName(value: unknown): value is string {
  if (typeof value !== 'string' || value.length === 0 || value.length > 128) return false
  if (value.startsWith('~') || value.includes('\\')) return false
  for (const seg of value.split('/')) {
    if (!seg || seg === '.' || seg === '..') return false
    for (const ch of seg) {
      const code = ch.codePointAt(0) ?? 0
      if (code < 0x20 || code === 0x7f) return false
    }
  }
  return true
}

function parseAdditionalObservation(
  raw: unknown,
): { state: ObservationState; reason?: ObservationReason } | null {
  if (!isRecord(raw)) return null
  const state = raw.state
  if (state !== 'available' && state !== 'unavailable' && state !== 'unknown') return null
  if (state === 'available') {
    if (hasReasonValue(raw.reason)) return null
    return { state }
  }
  if (state === 'unavailable') {
    if (validObservationReason(raw.reason) && UNAVAILABLE_REASONS.includes(raw.reason as ObservationReason)) {
      return { state, reason: raw.reason as ObservationReason }
    }
    // #1132: an `unavailable` observation whose reason is present but
    // outside the allowlist (a newer Runner's reason, or untrusted input)
    // degrades safely: the unavailable state is kept so the probe never
    // reads as available or vanishes, the raw value is dropped (never
    // echoed back), and the display falls back to a fixed Chinese text.
    if (hasReasonValue(raw.reason)) return { state }
    return null
  }
  if (!validReason(raw.reason)) return null
  return { state, reason: raw.reason }
}

function parseAuthObservation(raw: unknown): CLIAuthObservationView | null {
  if (!isRecord(raw)) return null
  if (raw.state === 'configured' || raw.state === 'missing') {
    if (hasReasonValue(raw.reason)) return null
    return { state: raw.state }
  }
  if (raw.state === 'unknown') {
    if (!validReason(raw.reason)) return null
    return { state: 'unknown', reason: raw.reason }
  }
  return null
}

function parseSandboxObservation(
  raw: unknown,
): { state: ObservationState; reason?: ObservationReason } | null {
  return parseAdditionalObservation(raw)
}

function parsePathTool(raw: unknown): PathToolView | null {
  if (!isRecord(raw) || !validLogicalToken(raw.name, 128)) return null
  const tool: PathToolView = { name: raw.name }
  if (raw.version !== undefined && raw.version !== null && raw.version !== '') {
    if (!validLogicalToken(raw.version, 64)) return null
    tool.version = raw.version
  }
  return tool
}

// Parse one PathObservation from either RunnerCapabilities.CustomPaths or a
// pushed-path RemotePathReport result. Invalid shapes return null so callers
// report a local warning instead of presenting a fabricated state.
export function parsePathObservationView(raw: unknown): PathObservationView | null {
  if (!isRecord(raw) || typeof raw.kind !== 'string') return null
  if (!(PATH_KINDS as readonly string[]).includes(raw.kind)) return null
  if (typeof raw.index !== 'number' || !Number.isSafeInteger(raw.index) || raw.index < 0) return null
  const observation = parseAdditionalObservation(raw)
  if (!observation) return null
  const out: PathObservationView = {
    kind: raw.kind as RunnerPathKind,
    index: raw.index,
    ...observation,
  }
  if (raw.tools !== undefined && raw.tools !== null) {
    if (!Array.isArray(raw.tools)) return null
    const seen = new Set<string>()
    const tools: PathToolView[] = []
    for (const item of raw.tools) {
      const tool = parsePathTool(item)
      if (!tool || seen.has(tool.name)) return null
      seen.add(tool.name)
      tools.push(tool)
    }
    out.tools = tools
  }
  return out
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

  if (raw.cli_tools !== undefined && raw.cli_tools !== null) {
    if (!Array.isArray(raw.cli_tools)) {
      invalidFields.push('CLI 探针能力')
    } else {
      const seen = new Set<string>()
      const list: CLIToolObservationView[] = []
      let dropped = false
      for (const item of raw.cli_tools) {
        if (!isRecord(item) || !validCLIName(item.name) || seen.has(item.name)) {
          dropped = true
          continue
        }
        const observation = parseAdditionalObservation(item)
        if (!observation) {
          dropped = true
          continue
        }
        const tool: CLIToolObservationView = { name: item.name, ...observation }
        if (item.version !== undefined && item.version !== null && item.version !== '') {
          if (!validLogicalToken(item.version, 64)) {
            dropped = true
            continue
          }
          tool.version = item.version
        }
        if (item.auth !== undefined && item.auth !== null) {
          const auth = parseAuthObservation(item.auth)
          if (!auth) {
            dropped = true
            continue
          }
          tool.auth = auth
        }
        if (item.sandbox !== undefined && item.sandbox !== null) {
          const sandbox = parseSandboxObservation(item.sandbox)
          if (!sandbox) {
            dropped = true
            continue
          }
          tool.sandbox = sandbox
        }
        seen.add(item.name)
        list.push(tool)
      }
      if (dropped) invalidFields.push('CLI 探针能力')
      if (list.length > 0 || !dropped) capabilities.cli_tools = list
    }
  }

  if (raw.model_catalog !== undefined && raw.model_catalog !== null) {
    if (!Array.isArray(raw.model_catalog)) {
      invalidFields.push('模型清单能力')
    } else {
      const seen = new Set<string>()
      const list: CLIModelsView[] = []
      let dropped = false
      for (const item of raw.model_catalog) {
        if (!isRecord(item) || !validCLIName(item.cli) || seen.has(item.cli)) {
          dropped = true
          continue
        }
        let models: string[] = []
        if (item.models !== undefined && item.models !== null) {
          if (!Array.isArray(item.models)) {
            dropped = true
            continue
          }
          const seenModels = new Set<string>()
          let bad = false
          for (const model of item.models) {
            if (!validModelName(model) || seenModels.has(model)) {
              bad = true
              break
            }
            seenModels.add(model)
            models.push(model)
          }
          if (bad) {
            dropped = true
            continue
          }
        }
        seen.add(item.cli)
        list.push({ cli: item.cli, models })
      }
      if (dropped) invalidFields.push('模型清单能力')
      if (list.length > 0 || !dropped) capabilities.model_catalog = list
    }
  }

  if (raw.custom_paths !== undefined && raw.custom_paths !== null) {
    if (!Array.isArray(raw.custom_paths)) {
      invalidFields.push('自定义路径能力')
    } else {
      const seen = new Set<string>()
      const list: PathObservationView[] = []
      let dropped = false
      for (const item of raw.custom_paths) {
        const parsed = parsePathObservationView(item)
        if (!parsed) {
          dropped = true
          continue
        }
        const key = `${parsed.kind}:${parsed.index}`
        if (seen.has(key)) {
          dropped = true
          continue
        }
        seen.add(key)
        list.push(parsed)
      }
      if (dropped) invalidFields.push('自定义路径能力')
      if (list.length > 0 || !dropped) capabilities.custom_paths = list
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
