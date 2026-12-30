import type {
  CLIAuthObservationView,
  CLIModelsView,
  CLIToolObservationView,
  IdentityModelView,
  ModelCapabilityIssueView,
  ModelsConfigResultView,
  ModelsConfigView,
  PathObservationView,
  RunnerPathConfigView,
  RunnerPathInputView,
  RunnerPathKind,
  RunnerPathWriteResultView,
} from '../../api/types'
import {
  CLI_TOOL_NAMES,
  OBSERVATION_REASON_NAMES,
  PATH_KINDS,
  PATH_KIND_LABELS,
  parsePathObservationView,
} from './runnerCapabilities'
import { hasOwn, type RuntimeRunner } from './runtimeModel'

// Issue #1088: pure browser-side model for Runner management. It mirrors the
// #1082 server contract (four-tier model config + custom-path push/retest)
// and the shared capability match rule, without inventing availability:
// missing, malformed or old-Runner facts stay unknown and never count as
// online capability.

export interface Feedback {
  tone: 'ok' | 'off' | 'warn'
  text: string
  issues?: ModelCapabilityIssueView[]
}

export interface RunnerPathUiState {
  config?: RunnerPathConfigView
  loading: boolean
  loaded: boolean
  error: string | null
  stale: boolean
  loadedAt: string | null
  saving: boolean
  writeError: string | null
  feedback: Feedback | null
}

// Paths withheld by the Server's GET redaction arrive with this exact
// placeholder (identical #1082 shape). It must be displayed as-is but never
// sent back: a full-replacement PUT containing it would overwrite the real
// stored value with the placeholder.
export const REDACTED_PATH = '[redacted]'

export function isRedactedPath(path: string | undefined): boolean {
  return (path ?? '').trim() === REDACTED_PATH
}

export function hasRedactedEntry(inputs: RunnerPathInputView[]): boolean {
  return inputs.some((entry) => isRedactedPath(entry.path))
}

export function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}

export function isCount(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value >= 0
}

function nonemptyString(value: unknown): value is string {
  return typeof value === 'string' && value.trim().length > 0
}

function validCLI(value: string): boolean {
  return /^[a-z0-9][a-z0-9._-]{0,63}$/.test(value)
}

function validModel(value: string): boolean {
  if (!value || value.length > 128 || value.startsWith('~') || value.includes('\\')) return false
  for (const part of value.split('/')) {
    if (!part || part === '.' || part === '..') return false
    if (!/^[A-Za-z0-9][A-Za-z0-9._-]*$/.test(part)) return false
  }
  return true
}

function validEffort(value: string): boolean {
  return /^[a-z][a-z0-9_-]{0,63}$/.test(value)
}

function validPathString(value: unknown): value is string {
  if (typeof value !== 'string' || value.length === 0 || value.length > 512) return false
  for (const ch of value) {
    const code = ch.codePointAt(0) ?? 0
    if (ch === '\n' || ch === '\r' || (code < 0x20 && ch !== '\t') || code === 0x7f) return false
  }
  return true
}

export function reasonName(reason: string | undefined): string {
  if (!reason) return '原因未记录'
  // #1132: an untrusted reason value is never echoed back; it degrades to
  // the same fixed Chinese text as an absent reason. Own keys only, so
  // prototype keys like 'toString' or '__proto__' cannot leak inherited
  // values through the allow-list index.
  const map = OBSERVATION_REASON_NAMES as Record<string, string>
  return hasOwn(map, reason) ? map[reason] : '原因未记录'
}

export function observationText(
  observation: { state: 'available' | 'unavailable' | 'unknown'; reason?: string } | undefined,
): string {
  if (!observation) return '未知'
  if (observation.state === 'available') return '可用'
  if (observation.state === 'unavailable') return `不可用（${reasonName(observation.reason)}）`
  return `未知（${reasonName(observation.reason)}）`
}

export function authText(auth: CLIAuthObservationView | undefined): string {
  if (!auth) return '未知（未上报认证子观测）'
  if (auth.state === 'configured') return '已配置'
  if (auth.state === 'missing') return '未配置'
  return `未知（${reasonName(auth.reason)}）`
}

export function sandboxText(
  sandbox: { state: 'available' | 'unavailable' | 'unknown'; reason?: string } | undefined,
): string {
  if (!sandbox) return '未知（未上报沙箱自检）'
  return observationText(sandbox)
}

// #1132: the fixed operation hint for a runtime-missing observation. Shown
// once per CLI (the tool and its sandbox sub-observation share it) and once
// per path row; it never carries a negotiation marker.
export const RUNTIME_MISSING_HINT =
  '检查此 CLI 所需的运行时（例如 Node.js）是否已安装，并将运行时所在目录加入『开发工具 PATH』；『AI CLI 路径』用于配置 CLI 本身'

export function isRuntimeMissing(reason: string | undefined): boolean {
  return reason === 'runtime-missing'
}

export function pathObservationText(observation: PathObservationView | undefined): {
  tone: 'ok' | 'off' | 'warn' | 'unknown'
  text: string
} {
  if (!observation) return { tone: 'unknown', text: '当前修订尚无重测结果（未知）' }
  if (observation.state === 'available') {
    const tools = (observation.tools ?? []).map((tool) =>
      tool.version ? `${tool.name} ${tool.version}` : tool.name,
    )
    return {
      tone: 'ok',
      text: tools.length ? `可用：${tools.join('、')}` : '可用（未返回解析到的工具）',
    }
  }
  if (observation.state === 'unavailable') {
    return { tone: 'off', text: `不可用：${reasonName(observation.reason)}` }
  }
  return { tone: 'warn', text: `未知：${reasonName(observation.reason)}` }
}

export interface ModelMatchResult {
  state: 'available' | 'unavailable' | 'unknown' | 'offline'
  reason: string
}

// Mirrors #1082 server modelSatisfies: precisely CLI -> model with auth and
// sandbox concluded available. Every missing or unknown fact is diagnosed as
// unknown, never available.
export function matchModelOnRunner(
  runner: Pick<RuntimeRunner, 'online' | 'capabilities'>,
  model: IdentityModelView | null | undefined,
): ModelMatchResult {
  if (!model || !model.cli) return { state: 'available', reason: '' }
  if (runner.online === false) return { state: 'offline', reason: 'Runner 离线' }
  if (runner.online !== true) {
    return { state: 'unknown', reason: '联系状态未上报，无法确认当前能力' }
  }
  const caps = runner.capabilities
  if (!caps) {
    return { state: 'unknown', reason: '未上报 AI CLI 探针（旧版 Runner 或探针未完成）' }
  }
  const tools = caps.cli_tools
  if (tools === undefined) {
    return { state: 'unknown', reason: '未上报 AI CLI 探针（旧版 Runner 或探针未完成）' }
  }
  const tool = tools.find((entry) => entry.name === model.cli)
  if (!tool) {
    return {
      state: 'unknown',
      reason: `未上报 CLI ${model.cli} 的探测结果（旧版 Runner 或探针未完成）`,
    }
  }
  if (tool.state === 'unavailable') {
    return { state: 'unavailable', reason: `CLI ${model.cli} 不可用（${reasonName(tool.reason)}）` }
  }
  if (tool.state === 'unknown') {
    return { state: 'unknown', reason: `CLI ${model.cli} 探测未知（${reasonName(tool.reason)}）` }
  }
  if (!tool.auth) {
    return { state: 'unknown', reason: `CLI ${model.cli} 认证状态未知（未上报 auth 子观测）` }
  }
  if (tool.auth.state !== 'configured') {
    return {
      state: 'unknown',
      reason:
        tool.auth.state === 'missing'
          ? `CLI ${model.cli} 缺少登录/认证配置`
          : `CLI ${model.cli} 认证状态未知（${reasonName(tool.auth.reason)}）`,
    }
  }
  if (!tool.sandbox) {
    return { state: 'unknown', reason: `CLI ${model.cli} 沙箱自检状态未知（未上报 sandbox 子观测）` }
  }
  if (tool.sandbox.state !== 'available') {
    return {
      state: tool.sandbox.state === 'unavailable' ? 'unavailable' : 'unknown',
      reason: `CLI ${model.cli} 沙箱自检${tool.sandbox.state === 'unavailable' ? '未通过' : '未知'}（${reasonName(tool.sandbox.reason)}）`,
    }
  }
  if (model.model) {
    const catalog = caps.model_catalog?.find((entry) => entry.cli === model.cli)
    if (!catalog) {
      return { state: 'unknown', reason: `未上报 CLI ${model.cli} 的可用模型清单` }
    }
    if (!catalog.models.includes(model.model)) {
      return { state: 'unavailable', reason: `缺少模型 ${model.model}` }
    }
  }
  return { state: 'available', reason: '' }
}

export function onlineRunners(runners: RuntimeRunner[]): RuntimeRunner[] {
  return runners.filter((runner) => runner.online === true)
}

export function countOnlineCapable(
  runners: RuntimeRunner[],
  model: IdentityModelView,
): { available: number; online: number } {
  const online = onlineRunners(runners)
  let available = 0
  for (const runner of online) {
    if (matchModelOnRunner(runner, model).state === 'available') available++
  }
  return { available, online: online.length }
}

export function unknownOnlineCapabilityCount(runners: RuntimeRunner[]): number {
  let count = 0
  for (const runner of onlineRunners(runners)) {
    const caps = runner.capabilities
    if (!caps || caps.cli_tools === undefined) count++
  }
  return count
}

export interface ChoiceOption {
  value: string
  label: string
}

// Unified CLI-first choices: fixed known CLIs, observed ones, and a saved
// value that may not appear in any live catalog. Each label states the
// online-capable count.
export function listCLIChoices(runners: RuntimeRunner[], selected?: string): ChoiceOption[] {
  const names: string[] = [...CLI_TOOL_NAMES]
  const add = (name: string | undefined) => {
    if (!name || names.includes(name)) return
    names.push(name)
  }
  for (const runner of runners) {
    for (const tool of runner.capabilities?.cli_tools ?? []) add(tool.name)
    for (const catalog of runner.capabilities?.model_catalog ?? []) add(catalog.cli)
  }
  add(selected)
  return names.map((cli) => {
    const { available, online } = countOnlineCapable(runners, { cli })
    return {
      value: cli,
      label: `${cli}（${available}/${online} 台在线 Runner 可用）`,
    }
  })
}

export function listModelChoices(
  runners: RuntimeRunner[],
  cli: string,
  selected?: string,
): ChoiceOption[] {
  if (!cli) return []
  const models: string[] = []
  const add = (model: string | undefined) => {
    if (!model || models.includes(model)) return
    models.push(model)
  }
  for (const runner of runners) {
    for (const catalog of runner.capabilities?.model_catalog ?? []) {
      if (catalog.cli !== cli) continue
      for (const model of catalog.models) add(model)
    }
  }
  add(selected)
  return models.map((model) => {
    const { available, online } = countOnlineCapable(runners, { cli, model })
    return {
      value: model,
      label: `${model}（${available}/${online} 台在线 Runner 可用）`,
    }
  })
}

function parseIdentityModel(raw: unknown): IdentityModelView | null {
  if (!isRecord(raw)) return null
  if (raw.cli !== undefined && typeof raw.cli !== 'string') return null
  if (raw.model !== undefined && typeof raw.model !== 'string') return null
  if (raw.effort !== undefined && typeof raw.effort !== 'string') return null
  const cli = (raw.cli ?? '').trim()
  const model = (raw.model ?? '').trim()
  const effort = (raw.effort ?? '').trim()
  if (cli && !validCLI(cli)) return null
  if (model && !validModel(model)) return null
  if (effort && !validEffort(effort)) return null
  const out: IdentityModelView = { cli }
  if (model) out.model = model
  if (effort) out.effort = effort
  return out
}

export interface NormalizedModelsConfig {
  config: ModelsConfigView
  invalidFields: string[]
  globalInvalid: boolean
}

export function normalizeModelsConfig(raw: unknown): NormalizedModelsConfig | null {
  if (!isRecord(raw)) return null
  const invalidFields: string[] = []
  let global: IdentityModelView | null = null
  let globalInvalid = false
  if (raw.global !== undefined && raw.global !== null) {
    const parsed = parseIdentityModel(raw.global)
    if (!parsed) {
      globalInvalid = true
      invalidFields.push('全局兜底模型')
    } else {
      global = parsed
    }
  }
  const readMap = (value: unknown, label: string): Record<string, IdentityModelView> => {
    const out: Record<string, IdentityModelView> = {}
    if (value === undefined || value === null) return out
    if (!isRecord(value)) {
      invalidFields.push(label)
      return out
    }
    for (const [key, entry] of Object.entries(value)) {
      if (entry === null || entry === undefined) continue
      const parsed = parseIdentityModel(entry)
      if (!parsed) {
        invalidFields.push(`${label}（${key}）`)
        continue
      }
      out[key] = parsed
    }
    return out
  }
  return {
    config: {
      global,
      projects: readMap(raw.projects, '项目兜底模型'),
      runners: readMap(raw.runners, 'Runner 默认模型'),
    },
    invalidFields,
    globalInvalid,
  }
}

export function normalizeModelsConfigResult(raw: unknown): ModelsConfigResultView | null {
  if (!isRecord(raw) || typeof raw.ok !== 'boolean' || !Array.isArray(raw.matched_runners)) return null
  if (!raw.matched_runners.every((id) => typeof id === 'string')) return null
  return { ok: raw.ok, matched_runners: raw.matched_runners as string[] }
}

function parsePathResults(raw: unknown): PathObservationView[] | null {
  if (!Array.isArray(raw)) return null
  const seen = new Set<string>()
  const results: PathObservationView[] = []
  for (const item of raw) {
    const parsed = parsePathObservationView(item)
    if (!parsed) return null
    const key = `${parsed.kind}:${parsed.index}`
    if (seen.has(key)) return null
    seen.add(key)
    results.push(parsed)
  }
  return results
}

export function normalizeRunnerPathConfig(raw: unknown): RunnerPathConfigView | null {
  if (!isRecord(raw)) return null
  if (!nonemptyString(raw.runner_id) || typeof raw.online !== 'boolean') return null
  if (typeof raw.paths_support !== 'boolean') return null
  if (typeof raw.revision !== 'number' || !Number.isSafeInteger(raw.revision) || raw.revision < 0) return null
  if (!Array.isArray(raw.paths)) return null
  const seenPath = new Set<string>()
  const paths: RunnerPathConfigView['paths'] = []
  for (const item of raw.paths) {
    if (!isRecord(item)) return null
    if (typeof item.kind !== 'string' || !(PATH_KINDS as readonly string[]).includes(item.kind)) return null
    if (typeof item.index !== 'number' || !Number.isSafeInteger(item.index) || item.index < 0) return null
    if (!validPathString(item.path)) return null
    const key = `${item.kind}:${item.index}`
    if (seenPath.has(key)) return null
    seenPath.add(key)
    paths.push({ kind: item.kind as RunnerPathKind, index: item.index, path: item.path })
  }
  const out: RunnerPathConfigView = {
    runner_id: raw.runner_id,
    online: raw.online,
    paths_support: raw.paths_support,
    revision: raw.revision,
    paths,
  }
  if (raw.last_report !== undefined && raw.last_report !== null) {
    if (!isRecord(raw.last_report)) return null
    if (typeof raw.last_report.revision !== 'number' || !Number.isSafeInteger(raw.last_report.revision) || raw.last_report.revision < 0) return null
    if (typeof raw.last_report.current !== 'boolean') return null
    const results = parsePathResults(raw.last_report.results)
    if (!results) return null
    if (raw.last_report.at !== undefined && raw.last_report.at !== null && typeof raw.last_report.at !== 'string') return null
    out.last_report = {
      revision: raw.last_report.revision,
      results,
      ...(typeof raw.last_report.at === 'string' && raw.last_report.at ? { at: raw.last_report.at } : {}),
      current: raw.last_report.current,
    }
  }
  return out
}

export function normalizeRunnerPathWriteResult(raw: unknown): RunnerPathWriteResultView | null {
  if (!isRecord(raw)) return null
  if (!nonemptyString(raw.runner_id)) return null
  if (typeof raw.revision !== 'number' || !Number.isSafeInteger(raw.revision) || raw.revision < 1) return null
  if (
    raw.status !== 'probed' &&
    raw.status !== 'offline' &&
    raw.status !== 'timeout' &&
    raw.status !== 'cancelled'
  ) {
    return null
  }
  const out: RunnerPathWriteResultView = {
    runner_id: raw.runner_id,
    revision: raw.revision,
    status: raw.status,
  }
  if (raw.results !== undefined && raw.results !== null) {
    const results = parsePathResults(raw.results)
    if (!results) return null
    out.results = results
  }
  if (raw.diagnostic !== undefined && raw.diagnostic !== null) {
    if (typeof raw.diagnostic !== 'string') return null
    if (raw.diagnostic) out.diagnostic = raw.diagnostic
  }
  return out
}

export function buildPathEntries(inputs: RunnerPathInputView[]): RunnerPathConfigView['paths'] {
  const counts: Record<RunnerPathKind, number> = { toolchain: 0, cli: 0 }
  return inputs.map((entry) => {
    const kind = entry.kind
    const index = counts[kind]
    counts[kind]++
    return { kind, index, path: entry.path.trim() }
  })
}

export function pathKindLabel(kind: RunnerPathKind): string {
  return PATH_KIND_LABELS[kind] ?? kind
}

export function effectiveRunnerModel(
  globalModel: IdentityModelView | null,
  runnerModel: IdentityModelView | null | undefined,
): { source: 'runner' | 'global' | 'none'; model: IdentityModelView | null } {
  if (runnerModel) return { source: 'runner', model: runnerModel }
  if (globalModel) return { source: 'global', model: globalModel }
  return { source: 'none', model: null }
}

export function formatModelSpec(model: IdentityModelView | null | undefined): string {
  if (!model || !model.cli) return '未设置'
  return model.model ? `${model.cli} → ${model.model}` : `${model.cli} → （未指定模型）`
}

export function cliModelFromCatalog(
  runners: RuntimeRunner[],
  cli: string,
): CLIModelsView | undefined {
  for (const runner of runners) {
    const found = runner.capabilities?.model_catalog?.find((entry) => entry.cli === cli)
    if (found) return found
  }
  return undefined
}

export function cliToolFor(
  tools: CLIToolObservationView[] | undefined,
  name: string,
): CLIToolObservationView | undefined {
  return tools?.find((tool) => tool.name === name)
}

export function modelPayload(
  cli: string,
  model: string,
  existing?: IdentityModelView | null,
): IdentityModelView {
  const out: IdentityModelView = { cli, model }
  if (existing?.cli === cli && existing.effort) out.effort = existing.effort
  return out
}
