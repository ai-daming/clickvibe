import { spawn } from 'node:child_process'
import { createInterface } from 'node:readline'
import { findExecutable } from '../config/probe.ts'
import type { AgentDriver, DriverRunRequest, DriverRunResult } from './types.ts'

export type CliDriverKind = 'pi' | 'codex' | 'claude'

export class CliAgentDriver implements AgentDriver {
  readonly kind: CliDriverKind

  constructor(kind: CliDriverKind) {
    this.kind = kind
  }

  async run(request: DriverRunRequest): Promise<DriverRunResult> {
    const rawCommand = request.binding.command ?? this.kind
    const command = findExecutable(rawCommand) ?? rawCommand
    const args = buildCliArgs(this.kind, request)

    const child = spawn(command, args, {
      cwd: request.cwd,
      env: { ...process.env, ...(request.binding.env ?? {}) },
      stdio: ['ignore', 'pipe', 'pipe'],
    })

    const onAbort = (): void => {
      child.kill('SIGTERM')
    }
    request.signal?.addEventListener('abort', onAbort, { once: true })

    const textParts: string[] = []
    let stderr = ''
    child.stderr.on('data', (chunk: Buffer) => {
      stderr = `${stderr}${chunk.toString('utf8')}`.slice(-4000)
    })

    request.onEvent?.({ type: 'status', message: `Running ${request.role} via ${this.kind} CLI` })

    const rl = createInterface({ input: child.stdout })
    rl.on('line', (line) => {
      const parsed = extractCliLine(this.kind, line)
      if (parsed.text) {
        textParts.push(parsed.text)
        request.onEvent?.({ type: 'text_delta', text: parsed.text })
      }
      if (parsed.toolName) {
        request.onEvent?.({ type: 'tool_call', name: parsed.toolName })
      }
    })

    const exitCode = await new Promise<number | null>((resolve, reject) => {
      child.once('error', reject)
      child.once('exit', (code) => resolve(code))
    }).catch((err: unknown) => {
      stderr = err instanceof Error ? err.message : String(err)
      return -1
    })

    request.signal?.removeEventListener('abort', onAbort)
    const text = textParts.join('').trim()
    if (request.signal?.aborted) {
      return { driver: this.kind, text, stopReason: 'cancelled', modelUsed: request.binding.model }
    }
    if (exitCode === 0) {
      return { driver: this.kind, text, stopReason: 'completed', modelUsed: request.binding.model }
    }
    return {
      driver: this.kind,
      text,
      stopReason: 'error',
      modelUsed: request.binding.model,
      error: `${this.kind} exited with code ${exitCode}${stderr ? `: ${stderr.trim().slice(-300)}` : ''}`,
    }
  }
}

function buildCliArgs(kind: CliDriverKind, request: DriverRunRequest): string[] {
  if (request.binding.args && request.binding.args.length > 0) {
    return [...request.binding.args, request.prompt]
  }
  if (kind === 'pi') {
    const args = ['-p', '--mode', 'json']
    if (request.binding.model) args.push('--model', request.binding.model)
    if (request.resumeSessionId) args.push('--session-id', request.resumeSessionId)
    args.push(request.prompt)
    return args
  }
  if (kind === 'codex') {
    const args = ['exec', '--json']
    if (request.binding.model) args.push('--model', request.binding.model)
    args.push(request.prompt)
    return args
  }
  const args = ['-p', '--output-format', 'stream-json']
  if (request.binding.model) args.push('--model', request.binding.model)
  args.push(request.prompt)
  return args
}

function extractCliLine(kind: CliDriverKind, line: string): { text?: string; toolName?: string } {
  const trimmed = line.trim()
  if (!trimmed) return {}
  try {
    const ev = JSON.parse(trimmed) as Record<string, unknown>
    if (kind === 'pi') {
      if (ev.type === 'tool_execution_start') {
        return { toolName: String(ev.toolName ?? 'tool') }
      }
      if (ev.type === 'message_update') {
        const inner = ev.assistantMessageEvent as { type?: string; delta?: string } | undefined
        if (inner?.type === 'text_delta' && inner.delta) return { text: inner.delta }
      }
      return {}
    }
    if (typeof ev.text === 'string') return { text: ev.text }
    if (typeof ev.result === 'string') return { text: ev.result }
    return {}
  } catch {
    return { text: `${trimmed}\n` }
  }
}
