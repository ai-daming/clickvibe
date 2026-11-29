import type { DriverKind, RoleName } from '../core/types.ts'

export type AgentMode = 'default' | 'plan' | 'accept-edits' | 'auto'

export interface RoleBindingConfig {
  driver: DriverKind
  preset?: string
  command?: string
  args?: string[]
  model?: string
  thoughtLevel?: string
  mode?: AgentMode
  permission?: 'allow' | 'reject'
  env?: Record<string, string>
}

export interface ClickVibeConfig {
  version: 2
  roles: Record<RoleName, RoleBindingConfig>
  maxReviewRounds: number
  maxConcurrency: number
  defaultPack: string
}

export interface ResolvedRoleBinding extends Omit<RoleBindingConfig, 'driver'> {
  driver: Exclude<DriverKind, 'inherit'>
  inheritedFrom?: RoleName
}

export interface AcpPresetDefinition {
  id: string
  label: string
  command: string
  args: string[]
  defaultModel?: string
  defaultThoughtLevel?: string
}

export const ACP_PRESETS: Record<string, AcpPresetDefinition> = {
  agy: {
    id: 'agy',
    label: 'Antigravity CLI (agy acp · Gemini 4 Neon)',
    command: 'agy',
    args: ['acp'],
    defaultModel: 'gemini-4-neon',
    defaultThoughtLevel: 'high',
  },
}

export interface ConfigPresetDefinition {
  id: string
  label: string
  description: string
  roles: Record<RoleName, RoleBindingConfig>
}

export const CONFIG_PRESETS: ConfigPresetDefinition[] = [
  {
    id: 'agy-deepseek',
    label: 'Antigravity + DeepSeek',
    description: 'Planner/Reviewer 用 Gemini 4 Neon (ACP)，Executor 用 DSH 内置模型',
    roles: {
      planner: {
        driver: 'acp',
        preset: 'agy',
        model: 'gemini-4-neon',
        thoughtLevel: 'high',
        mode: 'plan',
        permission: 'allow',
      },
      executor: { driver: 'dsh', mode: 'auto', permission: 'allow' },
      reviewer: { driver: 'inherit' },
    },
  },
  {
    id: 'pure-dsh',
    label: '纯 DSH 内置模型',
    description: '全部角色复用当前 DSH 已配置模型与子代理，零外部依赖',
    roles: {
      planner: { driver: 'dsh', mode: 'plan', permission: 'allow' },
      executor: { driver: 'dsh', mode: 'auto', permission: 'allow' },
      reviewer: { driver: 'inherit' },
    },
  },
  {
    id: 'codex-pi',
    label: 'Codex + Pi',
    description: 'Planner/Reviewer 用 Codex CLI，Executor 用 Pi CLI',
    roles: {
      planner: { driver: 'codex', mode: 'plan', permission: 'allow' },
      executor: { driver: 'pi', mode: 'auto', permission: 'allow' },
      reviewer: { driver: 'inherit' },
    },
  },
]

export function defaultClickVibeConfig(): ClickVibeConfig {
  return {
    version: 2,
    roles: {
      planner: {
        driver: 'acp',
        preset: 'agy',
        model: 'gemini-4-neon',
        thoughtLevel: 'high',
        mode: 'plan',
        permission: 'allow',
      },
      executor: {
        driver: 'dsh',
        mode: 'auto',
        permission: 'allow',
      },
      reviewer: {
        driver: 'inherit',
      },
    },
    maxReviewRounds: 3,
    maxConcurrency: 2,
    defaultPack: 'general-dag',
  }
}

export function resolveRoleBinding(config: ClickVibeConfig, role: RoleName): ResolvedRoleBinding {
  const raw = config.roles[role]
  if (raw.driver === 'inherit') {
    if (role === 'planner') {
      throw new Error('planner role cannot use driver: inherit')
    }
    const base = resolveRoleBinding(config, 'planner')
    return {
      ...base,
      ...stripUndefined({
        model: raw.model,
        thoughtLevel: raw.thoughtLevel,
        mode: raw.mode,
        permission: raw.permission,
      }),
      inheritedFrom: 'planner',
    }
  }

  let command = raw.command
  let args = raw.args
  let model = raw.model
  let thoughtLevel = raw.thoughtLevel

  if (raw.driver === 'acp' && raw.preset) {
    const preset = ACP_PRESETS[raw.preset]
    if (preset) {
      command ??= preset.command
      args ??= [...preset.args]
      model ??= preset.defaultModel
      thoughtLevel ??= preset.defaultThoughtLevel
    }
  }

  return {
    driver: raw.driver,
    preset: raw.preset,
    command,
    args,
    model,
    thoughtLevel,
    mode: raw.mode ?? (role === 'planner' || role === 'reviewer' ? 'plan' : 'auto'),
    permission: raw.permission ?? 'allow',
    env: raw.env,
  }
}

function stripUndefined<T extends Record<string, unknown>>(obj: T): Partial<T> {
  const out: Partial<T> = {}
  for (const [k, v] of Object.entries(obj)) {
    if (v !== undefined) {
      ;(out as Record<string, unknown>)[k] = v
    }
  }
  return out
}
