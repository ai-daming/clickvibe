import { execFile, spawn } from 'node:child_process'
import { existsSync, readFileSync } from 'node:fs'
import os from 'node:os'
import path from 'node:path'
import { createInterface } from 'node:readline'
import { promisify } from 'node:util'
import { findExecutable } from './probe.ts'
import { ACP_PRESETS } from './schema.ts'

const execFileAsync = promisify(execFile)

export interface DiscoveredModelOption {
  id: string
  label: string
  group?: string
  description?: string
  reasoningLevels?: string[]
}

export interface DriverModelCatalog {
  driverId: string
  source: 'live' | 'cache' | 'config' | 'fallback'
  defaultModel?: string
  models: DiscoveredModelOption[]
  thoughtLevels?: Array<{ value: string; label: string }>
  error?: string
  fetchedAt: string
}

export interface DshLlmServiceLike {
  listProviders(): Array<{ id: string; name?: string }>
  listModels(provider: string): Promise<
    Array<{
      id: string
      name?: string
      description?: string
      reasoning?: { efforts?: string[] }
    }>
  >
}

export interface DiscoverModelsOptions {
  dshLlm?: DshLlmServiceLike
  cwd?: string
  homeDir?: string
}

export async function discoverDriverModels(
  driverId: string,
  options?: DiscoverModelsOptions,
): Promise<DriverModelCatalog> {
  const fetchedAt = new Date().toISOString()
  if (driverId === 'dsh') {
    return discoverDshModels(options?.dshLlm, fetchedAt)
  }
  if (driverId.startsWith('acp:')) {
    return discoverAcpModels(driverId, driverId.slice(4), options?.cwd ?? process.cwd(), fetchedAt)
  }
  if (driverId === 'codex') {
    return discoverCodexModels(options?.homeDir ?? os.homedir(), fetchedAt)
  }
  if (driverId === 'pi') {
    return discoverPiModels(fetchedAt)
  }
  if (driverId === 'claude') {
    return discoverClaudeModels(options?.homeDir ?? os.homedir(), fetchedAt)
  }
  return {
    driverId,
    source: 'fallback',
    models: [],
    error: `Unsupported driver for model discovery: ${driverId}`,
    fetchedAt,
  }
}

async function discoverDshModels(
  dshLlm: DshLlmServiceLike | undefined,
  fetchedAt: string,
): Promise<DriverModelCatalog> {
  if (!dshLlm) {
    return {
      driverId: 'dsh',
      source: 'fallback',
      models: [],
      error: 'DSH LLM 目录服务 (ctx.llm) 当前未挂载',
      fetchedAt,
    }
  }
  try {
    const providers = dshLlm.listProviders()
    const models: DiscoveredModelOption[] = []
    await Promise.all(
      providers.map(async (provider) => {
        try {
          const list = await dshLlm.listModels(provider.id)
          for (const item of list) {
            models.push({
              id: item.id,
              label: item.name && item.name !== item.id ? `${item.name} (${item.id})` : item.id,
              group: provider.name || provider.id,
              description: item.description,
              reasoningLevels: Array.isArray(item.reasoning?.efforts) ? item.reasoning.efforts : undefined,
            })
          }
        } catch {
          // isolate single provider failure
        }
      }),
    )
    return {
      driverId: 'dsh',
      source: 'live',
      models: dedupeModels(models),
      fetchedAt,
    }
  } catch (err) {
    return {
      driverId: 'dsh',
      source: 'fallback',
      models: [],
      error: err instanceof Error ? err.message : String(err),
      fetchedAt,
    }
  }
}

export function parseAcpSessionModels(
  driverId: string,
  session: Record<string, unknown>,
  fetchedAt: string = new Date().toISOString(),
): DriverModelCatalog {
  const configOptions = Array.isArray(session.configOptions)
    ? (session.configOptions as Array<{
        id?: string
        currentValue?: string
        options?: Array<{ value?: string; name?: string }>
      }>)
    : []

  const modelOpt = configOptions.find((opt) => opt.id === 'model')
  const thoughtOpt = configOptions.find((opt) => opt.id === 'thought_level')

  const thoughtLevels =
    thoughtOpt?.options
      ?.filter((o): o is { value: string; name?: string } => typeof o.value === 'string' && o.value.length > 0)
      .map((o) => ({ value: o.value, label: o.name || o.value })) ?? undefined

  if (modelOpt?.options && modelOpt.options.length > 0) {
    const models: DiscoveredModelOption[] = modelOpt.options
      .filter((o): o is { value: string; name?: string } => typeof o.value === 'string' && o.value.length > 0)
      .map((o) => ({
        id: o.value,
        label: o.name && o.name !== o.value ? `${o.name} (${o.value})` : o.value,
        reasoningLevels: thoughtLevels?.map((t) => t.value),
      }))
    return {
      driverId,
      source: 'live',
      defaultModel: typeof modelOpt.currentValue === 'string' ? modelOpt.currentValue : undefined,
      models: dedupeModels(models),
      thoughtLevels,
      fetchedAt,
    }
  }

  const rawModels = (session.models ?? {}) as {
    currentModelId?: string
    availableModels?: Array<{ modelId?: string; name?: string }>
  }
  const available = Array.isArray(rawModels.availableModels) ? rawModels.availableModels : []
  const models: DiscoveredModelOption[] = available
    .filter((m): m is { modelId: string; name?: string } => typeof m.modelId === 'string' && m.modelId.length > 0)
    .map((m) => ({
      id: m.modelId,
      label: m.name && m.name !== m.modelId ? `${m.name} (${m.modelId})` : m.modelId,
    }))

  return {
    driverId,
    source: 'live',
    defaultModel: typeof rawModels.currentModelId === 'string' ? rawModels.currentModelId : undefined,
    models: dedupeModels(models),
    thoughtLevels,
    fetchedAt,
  }
}

async function discoverAcpModels(
  driverId: string,
  presetId: string,
  cwd: string,
  fetchedAt: string,
): Promise<DriverModelCatalog> {
  const preset = ACP_PRESETS[presetId]
  if (!preset) {
    return { driverId, source: 'fallback', models: [], error: `未知 ACP 预设: ${presetId}`, fetchedAt }
  }
  const bin = findExecutable(preset.command)
  if (!bin) {
    return { driverId, source: 'fallback', models: [], error: `未检测到 ${preset.command} CLI`, fetchedAt }
  }

  const child = spawn(bin, preset.args, { cwd, env: process.env, stdio: ['pipe', 'pipe', 'pipe'] })
  const rl = createInterface({ input: child.stdout })
  const pending = new Map<number, { resolve: (v: Record<string, unknown>) => void; reject: (e: Error) => void }>()
  let nextId = 1

  rl.on('line', (line) => {
    const trimmed = line.trim()
    if (!trimmed) return
    try {
      const msg = JSON.parse(trimmed) as {
        id?: number
        result?: Record<string, unknown>
        error?: { message?: string }
      }
      if (msg.id !== undefined && pending.has(msg.id)) {
        const entry = pending.get(msg.id)!
        pending.delete(msg.id)
        if (msg.error) entry.reject(new Error(msg.error.message || 'ACP error'))
        else entry.resolve(msg.result ?? {})
      }
    } catch {
      // ignore non-json lines
    }
  })

  const rpcRequest = (method: string, params: Record<string, unknown>, timeoutMs = 8000) =>
    new Promise<Record<string, unknown>>((resolve, reject) => {
      const id = nextId++
      const timer = setTimeout(() => {
        pending.delete(id)
        reject(new Error(`ACP ${method} 超时`))
      }, timeoutMs)
      pending.set(id, {
        resolve: (val) => {
          clearTimeout(timer)
          resolve(val)
        },
        reject: (err) => {
          clearTimeout(timer)
          reject(err)
        },
      })
      child.stdin.write(`${JSON.stringify({ jsonrpc: '2.0', id, method, params })}\n`)
    })

  child.once('error', (err) => {
    for (const p of pending.values()) p.reject(err)
    pending.clear()
  })

  try {
    await rpcRequest('initialize', { protocolVersion: 1, clientCapabilities: {} })
    const session = await rpcRequest('session/new', { cwd, mcpServers: [] })
    return parseAcpSessionModels(driverId, session, fetchedAt)
  } catch (err) {
    return {
      driverId,
      source: 'fallback',
      defaultModel: preset.defaultModel,
      models: preset.defaultModel ? [{ id: preset.defaultModel, label: preset.defaultModel }] : [],
      error: err instanceof Error ? err.message : String(err),
      fetchedAt,
    }
  } finally {
    try {
      child.stdin.end()
    } catch {
      // ignore
    }
    try {
      child.kill('SIGTERM')
    } catch {
      // ignore
    }
  }
}

export function parseCodexModelsCache(rawJson: string): DiscoveredModelOption[] {
  const parsed = JSON.parse(rawJson) as {
    models?: Array<{
      slug?: string
      id?: string
      display_name?: string
      description?: string
      visibility?: string
      supported_reasoning_levels?: Array<string | { effort?: string }>
    }>
  }
  const items = Array.isArray(parsed.models) ? parsed.models : []
  const visible = items.filter((m) => m.visibility !== 'hide')
  const sourceList = visible.length > 0 ? visible : items

  return dedupeModels(
    sourceList
      .map((m): DiscoveredModelOption | null => {
        const id = (m.slug || m.id || '').trim()
        if (!id) return null
        const levels = Array.isArray(m.supported_reasoning_levels)
          ? m.supported_reasoning_levels
              .map((lvl) => (typeof lvl === 'string' ? lvl : lvl?.effort || ''))
              .filter(Boolean)
          : undefined
        return {
          id,
          label: m.display_name && m.display_name !== id ? `${m.display_name} (${id})` : id,
          description: m.description,
          reasoningLevels: levels && levels.length > 0 ? levels : undefined,
        }
      })
      .filter((x): x is DiscoveredModelOption => x !== null),
  )
}

export function parseCodexConfigDefaultModel(rawToml: string): string | undefined {
  const match = rawToml.match(/^\s*model\s*=\s*["']([^"']+)["']/m)
  return match?.[1]?.trim() || undefined
}

function discoverCodexModels(homeDir: string, fetchedAt: string): DriverModelCatalog {
  const codexDir = path.join(homeDir, '.codex')
  const cachePath = path.join(codexDir, 'models_cache.json')
  const configPath = path.join(codexDir, 'config.toml')

  let defaultModel: string | undefined
  if (existsSync(configPath)) {
    try {
      defaultModel = parseCodexConfigDefaultModel(readFileSync(configPath, 'utf8'))
    } catch {
      // ignore config parse error
    }
  }

  if (existsSync(cachePath)) {
    try {
      const models = parseCodexModelsCache(readFileSync(cachePath, 'utf8'))
      if (defaultModel && !models.some((m) => m.id === defaultModel)) {
        models.unshift({ id: defaultModel, label: `${defaultModel} (本机默认)` })
      }
      return {
        driverId: 'codex',
        source: 'cache',
        defaultModel,
        models,
        fetchedAt,
      }
    } catch (err) {
      return {
        driverId: 'codex',
        source: 'fallback',
        defaultModel,
        models: defaultModel ? [{ id: defaultModel, label: defaultModel }] : [],
        error: `解析 ~/.codex/models_cache.json 失败: ${err instanceof Error ? err.message : String(err)}`,
        fetchedAt,
      }
    }
  }

  return {
    driverId: 'codex',
    source: defaultModel ? 'config' : 'fallback',
    defaultModel,
    models: defaultModel ? [{ id: defaultModel, label: `${defaultModel} (本机默认)` }] : [],
    error: '未找到 ~/.codex/models_cache.json（运行一次 codex CLI 后会自动缓存）',
    fetchedAt,
  }
}

export function parsePiListModelsOutput(stdout: string): DiscoveredModelOption[] {
  const lines = stdout.split(/\r?\n/)
  const models: DiscoveredModelOption[] = []
  for (const rawLine of lines) {
    const line = rawLine.trim()
    if (!line || line.startsWith('provider ') || /^[-=]+$/.test(line)) continue
    const cols = line.split(/\s+/)
    if (cols.length < 2) continue
    const [provider, model, context, , thinking] = cols
    if (!provider || !model || provider.toLowerCase() === 'provider') continue
    const id = `${provider}/${model}`
    const meta = [context, thinking === 'yes' ? 'thinking' : undefined].filter(Boolean).join(' · ')
    models.push({
      id,
      label: meta ? `${model} (${meta})` : model,
      group: provider,
    })
  }
  return dedupeModels(models)
}

async function discoverPiModels(fetchedAt: string): Promise<DriverModelCatalog> {
  const bin = findExecutable('pi')
  if (!bin) {
    return { driverId: 'pi', source: 'fallback', models: [], error: '未检测到 pi CLI', fetchedAt }
  }
  try {
    const { stdout } = await execFileAsync(bin, ['--list-models'], { timeout: 8000, maxBuffer: 2 * 1024 * 1024 })
    return {
      driverId: 'pi',
      source: 'live',
      models: parsePiListModelsOutput(stdout),
      fetchedAt,
    }
  } catch (err) {
    return {
      driverId: 'pi',
      source: 'fallback',
      models: [],
      error: err instanceof Error ? err.message : String(err),
      fetchedAt,
    }
  }
}

const CLAUDE_STANDARD_MODELS: DiscoveredModelOption[] = [
  { id: 'opus', label: 'Claude Opus (别名 · opus)', group: '标准别名' },
  { id: 'sonnet', label: 'Claude Sonnet (别名 · sonnet)', group: '标准别名' },
  { id: 'haiku', label: 'Claude Haiku (别名 · haiku)', group: '标准别名' },
  { id: 'opus[1m]', label: 'Claude Opus 1M (opus[1m])', group: '标准别名' },
  { id: 'sonnet[1m]', label: 'Claude Sonnet 1M (sonnet[1m])', group: '标准别名' },
]

export function parseClaudeSettingsModels(rawJson: string): {
  defaultModel?: string
  models: DiscoveredModelOption[]
} {
  const data = JSON.parse(rawJson) as {
    model?: string
    availableModels?: string[]
    env?: Record<string, string>
  }
  const models: DiscoveredModelOption[] = []
  const defaultModel =
    (typeof data.model === 'string' && data.model.trim()) ||
    (typeof data.env?.ANTHROPIC_MODEL === 'string' && data.env.ANTHROPIC_MODEL.trim()) ||
    undefined

  if (defaultModel) {
    models.push({ id: defaultModel, label: `${defaultModel} (本机默认)`, group: '本机配置' })
  }
  if (Array.isArray(data.availableModels)) {
    for (const id of data.availableModels) {
      if (typeof id === 'string' && id.trim()) {
        models.push({ id: id.trim(), label: id.trim(), group: '本机配置' })
      }
    }
  }
  return { defaultModel, models: dedupeModels([...models, ...CLAUDE_STANDARD_MODELS]) }
}

function discoverClaudeModels(homeDir: string, fetchedAt: string): DriverModelCatalog {
  const settingsPath = path.join(homeDir, '.claude', 'settings.json')
  if (existsSync(settingsPath)) {
    try {
      const parsed = parseClaudeSettingsModels(readFileSync(settingsPath, 'utf8'))
      return {
        driverId: 'claude',
        source: 'config',
        defaultModel: parsed.defaultModel,
        models: parsed.models,
        fetchedAt,
      }
    } catch {
      // fall through to standard aliases
    }
  }
  return {
    driverId: 'claude',
    source: 'fallback',
    models: CLAUDE_STANDARD_MODELS,
    fetchedAt,
  }
}

function dedupeModels(models: DiscoveredModelOption[]): DiscoveredModelOption[] {
  const seen = new Set<string>()
  const out: DiscoveredModelOption[] = []
  for (const item of models) {
    if (seen.has(item.id)) continue
    seen.add(item.id)
    out.push(item)
  }
  return out
}
