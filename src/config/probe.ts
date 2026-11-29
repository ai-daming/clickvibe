import { accessSync, constants } from 'node:fs'
import os from 'node:os'
import path from 'node:path'
import type { DriverKind } from '../core/types.ts'

export interface DriverProbeEntry {
  id: string
  driver: Exclude<DriverKind, 'inherit'>
  preset?: string
  label: string
  available: boolean
  binaryPath?: string
  hint: string
}

export interface EnvironmentProbe {
  probedAt: string
  drivers: DriverProbeEntry[]
}

const EXTRA_BIN_DIRS = [
  path.join(os.homedir(), '.local', 'bin'),
  path.join(os.homedir(), '.npm-global', 'bin'),
  path.join(os.homedir(), '.bun', 'bin'),
  '/opt/homebrew/bin',
  '/usr/local/bin',
]

export function findExecutable(name: string): string | undefined {
  if (path.isAbsolute(name)) {
    return isExecutable(name) ? name : undefined
  }
  const envDirs = (process.env.PATH ?? '').split(path.delimiter).filter(Boolean)
  const searchDirs = [...new Set([...envDirs, ...EXTRA_BIN_DIRS])]
  for (const dir of searchDirs) {
    const candidate = path.join(dir, name)
    if (isExecutable(candidate)) {
      return candidate
    }
  }
  return undefined
}

function isExecutable(filePath: string): boolean {
  try {
    accessSync(filePath, constants.X_OK)
    return true
  } catch {
    return false
  }
}

export function probeEnvironment(options?: { hasDshSubagents?: boolean }): EnvironmentProbe {
  const agyPath = findExecutable('agy')
  const piPath = findExecutable('pi')
  const codexPath = findExecutable('codex')
  const claudePath = findExecutable('claude')

  const drivers: DriverProbeEntry[] = [
    {
      id: 'acp:agy',
      driver: 'acp',
      preset: 'agy',
      label: 'Antigravity CLI (Gemini 4 Neon · ACP)',
      available: agyPath !== undefined,
      binaryPath: agyPath,
      hint: agyPath ? '已检测到 agy CLI，可通过标准 ACP 使用 Gemini 4 Neon' : '未检测到 agy CLI，安装并登录后即可选用',
    },
    {
      id: 'dsh',
      driver: 'dsh',
      label: 'DeepSeek Harness 内置模型 (DSH Subagent)',
      available: options?.hasDshSubagents ?? true,
      hint: '直接复用当前 DSH 已配置的模型与子代理，适合高性价比执行',
    },
    {
      id: 'pi',
      driver: 'pi',
      label: 'Pi Coding Agent (pi CLI)',
      available: piPath !== undefined,
      binaryPath: piPath,
      hint: piPath ? '已检测到 pi CLI，可按模型配置执行编码/通用任务' : '未检测到 pi CLI',
    },
    {
      id: 'codex',
      driver: 'codex',
      label: 'Codex CLI',
      available: codexPath !== undefined,
      binaryPath: codexPath,
      hint: codexPath ? '已检测到 codex CLI' : '未检测到 codex CLI',
    },
    {
      id: 'claude',
      driver: 'claude',
      label: 'Claude Code CLI',
      available: claudePath !== undefined,
      binaryPath: claudePath,
      hint: claudePath ? '已检测到 claude CLI' : '未检测到 claude CLI',
    },
  ]

  return {
    probedAt: new Date().toISOString(),
    drivers,
  }
}
