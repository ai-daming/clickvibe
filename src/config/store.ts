import { existsSync, mkdirSync, readFileSync, renameSync, writeFileSync } from 'node:fs'
import os from 'node:os'
import path from 'node:path'
import YAML from 'yaml'
import { type ClickVibeConfig, defaultClickVibeConfig, type RoleBindingConfig } from './schema.ts'

export function resolveClickVibeHome(override?: string): string {
  return override ?? process.env.CLICKVIBE_HOME ?? path.join(os.homedir(), '.clickvibe')
}

export class ConfigStore {
  readonly homeDir: string
  readonly configPath: string

  constructor(homeDir?: string) {
    this.homeDir = resolveClickVibeHome(homeDir)
    this.configPath = path.join(this.homeDir, 'config.yaml')
  }

  load(): ClickVibeConfig {
    const defaults = defaultClickVibeConfig()
    if (!existsSync(this.configPath)) {
      return defaults
    }
    const rawText = readFileSync(this.configPath, 'utf8')
    const parsed = YAML.parse(rawText) as Partial<ClickVibeConfig> | null
    if (!parsed || typeof parsed !== 'object') {
      return defaults
    }
    return {
      version: 2,
      roles: {
        planner: { ...defaults.roles.planner, ...(parsed.roles?.planner ?? {}) },
        executor: { ...defaults.roles.executor, ...(parsed.roles?.executor ?? {}) },
        reviewer: { ...defaults.roles.reviewer, ...(parsed.roles?.reviewer ?? {}) },
      },
      maxReviewRounds: parsed.maxReviewRounds ?? defaults.maxReviewRounds,
      maxConcurrency: parsed.maxConcurrency ?? defaults.maxConcurrency,
      defaultPack: parsed.defaultPack ?? defaults.defaultPack,
    }
  }

  save(next: ClickVibeConfig): ClickVibeConfig {
    mkdirSync(this.homeDir, { recursive: true })
    const tmpPath = `${this.configPath}.${process.pid}.tmp`
    const content = YAML.stringify(next, { indent: 2 })
    writeFileSync(tmpPath, content, 'utf8')
    renameSync(tmpPath, this.configPath)
    return next
  }

  update(patch: Partial<ClickVibeConfig>): ClickVibeConfig {
    const current = this.load()
    const merged: ClickVibeConfig = {
      ...current,
      ...patch,
      version: 2,
      roles: {
        planner: patch.roles?.planner
          ? mergeRoleBinding(current.roles.planner, patch.roles.planner)
          : current.roles.planner,
        executor: patch.roles?.executor
          ? mergeRoleBinding(current.roles.executor, patch.roles.executor)
          : current.roles.executor,
        reviewer: patch.roles?.reviewer
          ? mergeRoleBinding(current.roles.reviewer, patch.roles.reviewer)
          : current.roles.reviewer,
      },
    }
    return this.save(merged)
  }
}

function mergeRoleBinding(current: RoleBindingConfig, patch: RoleBindingConfig): RoleBindingConfig {
  if (patch.driver === 'inherit') {
    return { driver: 'inherit' }
  }
  const driverChanged = patch.driver !== undefined && patch.driver !== current.driver
  const base: Record<string, unknown> = driverChanged ? { driver: patch.driver } : { ...current }
  for (const [k, v] of Object.entries(patch)) {
    if (v === undefined || v === null || v === '') {
      delete base[k]
    } else {
      base[k] = v
    }
  }
  return base as unknown as RoleBindingConfig
}
