import { type ChildProcessWithoutNullStreams, spawn } from 'node:child_process'
import { createInterface } from 'node:readline'
import { findExecutable } from '../config/probe.ts'
import type { AgentDriver, DriverRunRequest, DriverRunResult } from './types.ts'

interface JsonRpcRequest {
  jsonrpc: '2.0'
  id: number
  method: string
  params?: Record<string, unknown>
}

interface JsonRpcResponse {
  jsonrpc: '2.0'
  id?: number
  method?: string
  params?: Record<string, unknown>
  result?: Record<string, unknown>
  error?: { code: number; message: string; data?: unknown }
}

interface AcpConfigOption {
  id: string
  currentValue?: string
  options?: Array<{ value: string; name?: string }>
}

export class AcpDriver implements AgentDriver {
  readonly kind = 'acp' as const

  async run(request: DriverRunRequest): Promise<DriverRunResult> {
    const rawCommand = request.binding.command ?? 'agy'
    const command = findExecutable(rawCommand) ?? rawCommand
    const args = request.binding.args ?? ['acp']
    const permission = request.binding.permission ?? 'allow'

    const child = spawn(command, args, {
      cwd: request.cwd,
      env: { ...process.env, ...(request.binding.env ?? {}) },
      stdio: ['pipe', 'pipe', 'pipe'],
    })

    const rpc = new AcpRpcSession(child, permission, request.onEvent)
    let stderrTail = ''
    child.stderr.on('data', (chunk: Buffer) => {
      stderrTail = `${stderrTail}${chunk.toString('utf8')}`.slice(-4000)
    })

    let remoteSessionId: string | undefined
    const onAbort = (): void => {
      if (remoteSessionId) {
        rpc.notify('session/cancel', { sessionId: remoteSessionId })
      }
      child.kill('SIGTERM')
    }
    request.signal?.addEventListener('abort', onAbort, { once: true })

    try {
      request.onEvent?.({ type: 'status', message: `Connecting ACP server (${rawCommand})...` })
      const initResult = await rpc.request('initialize', {
        protocolVersion: 1,
        clientCapabilities: {},
      })

      const capabilities = (initResult.agentCapabilities ?? {}) as Record<string, unknown>
      const sessionCaps = (capabilities.sessionCapabilities ?? {}) as Record<string, unknown>

      let sessionResult: Record<string, unknown> | undefined
      if (request.resumeSessionId && (sessionCaps.resume || capabilities.loadSession)) {
        try {
          const method = sessionCaps.resume ? 'session/resume' : 'session/load'
          sessionResult = await rpc.request(method, {
            sessionId: request.resumeSessionId,
            cwd: request.cwd,
            mcpServers: [],
          })
          remoteSessionId = request.resumeSessionId
        } catch {
          sessionResult = undefined
        }
      }

      if (!sessionResult) {
        sessionResult = await rpc.request('session/new', {
          cwd: request.cwd,
          mcpServers: [],
        })
        remoteSessionId = typeof sessionResult.sessionId === 'string' ? sessionResult.sessionId : undefined
      }

      if (!remoteSessionId) {
        throw new Error('ACP server did not return a sessionId')
      }

      const configOptions = Array.isArray(sessionResult.configOptions)
        ? (sessionResult.configOptions as AcpConfigOption[])
        : []
      await applyConfigOption(rpc, remoteSessionId, configOptions, 'model', request.binding.model)
      await applyConfigOption(rpc, remoteSessionId, configOptions, 'thought_level', request.binding.thoughtLevel)
      await applyConfigOption(rpc, remoteSessionId, configOptions, 'mode', request.binding.mode)

      const models = (sessionResult.models ?? {}) as { currentModelId?: string }
      const modelUsed = request.binding.model ?? models.currentModelId

      request.onEvent?.({
        type: 'status',
        message: `Running ${request.role} via ACP (${modelUsed ?? 'default'})`,
      })

      const promptResult = await rpc.request('session/prompt', {
        sessionId: remoteSessionId,
        prompt: [{ type: 'text', text: request.prompt }],
      })

      const stopReason = String(promptResult.stopReason ?? 'end_turn')
      const text = rpc.collectedText()
      if (stopReason === 'end_turn') {
        return { driver: 'acp', text, stopReason: 'completed', remoteSessionId, modelUsed }
      }
      if (stopReason === 'cancelled') {
        return { driver: 'acp', text, stopReason: 'cancelled', remoteSessionId, modelUsed }
      }
      return {
        driver: 'acp',
        text,
        stopReason: 'error',
        remoteSessionId,
        modelUsed,
        error: `ACP stopped with reason: ${stopReason}`,
      }
    } catch (error) {
      const detail = error instanceof Error ? error.message : String(error)
      return {
        driver: 'acp',
        text: rpc.collectedText(),
        stopReason: request.signal?.aborted ? 'cancelled' : 'error',
        remoteSessionId,
        error: stderrTail ? `${detail} (stderr: ${stderrTail.trim().slice(-300)})` : detail,
      }
    } finally {
      request.signal?.removeEventListener('abort', onAbort)
      await disposeChild(child)
    }
  }
}

async function applyConfigOption(
  rpc: AcpRpcSession,
  sessionId: string,
  options: AcpConfigOption[],
  configId: string,
  desired: string | undefined,
): Promise<void> {
  if (!desired) return
  const entry = options.find((opt) => opt.id === configId)
  if (!entry || entry.currentValue === desired) return
  if (entry.options && !entry.options.some((choice) => choice.value === desired)) return
  try {
    await rpc.request('session/set_config_option', { sessionId, configId, value: desired })
  } catch {
    // Some ACP servers advertise configOptions read-only; keep session running with server default.
  }
}

class AcpRpcSession {
  private nextId = 1
  private readonly pending = new Map<
    number,
    { resolve: (value: Record<string, unknown>) => void; reject: (error: Error) => void }
  >()
  private readonly chunks: string[] = []
  private readonly child: ChildProcessWithoutNullStreams
  private readonly permission: 'allow' | 'reject'
  private readonly onEvent?: DriverRunRequest['onEvent']

  constructor(
    child: ChildProcessWithoutNullStreams,
    permission: 'allow' | 'reject',
    onEvent?: DriverRunRequest['onEvent'],
  ) {
    this.child = child
    this.permission = permission
    this.onEvent = onEvent
    const rl = createInterface({ input: child.stdout })
    rl.on('line', (line) => this.handleLine(line))
    child.once('error', (err) => this.rejectAll(err))
    child.once('exit', (code, signal) => {
      if (this.pending.size > 0) {
        this.rejectAll(new Error(`ACP process exited prematurely (code=${code}, signal=${signal})`))
      }
    })
  }

  collectedText(): string {
    return this.chunks.join('')
  }

  request(method: string, params: Record<string, unknown>): Promise<Record<string, unknown>> {
    const id = this.nextId++
    const payload: JsonRpcRequest = { jsonrpc: '2.0', id, method, params }
    return new Promise((resolve, reject) => {
      this.pending.set(id, { resolve, reject })
      this.child.stdin.write(`${JSON.stringify(payload)}\n`)
    })
  }

  notify(method: string, params: Record<string, unknown>): void {
    if (!this.child.stdin.writableEnded) {
      this.child.stdin.write(`${JSON.stringify({ jsonrpc: '2.0', method, params })}\n`)
    }
  }

  private respond(id: number, result: Record<string, unknown>): void {
    if (!this.child.stdin.writableEnded) {
      this.child.stdin.write(`${JSON.stringify({ jsonrpc: '2.0', id, result })}\n`)
    }
  }

  private handleLine(line: string): void {
    const trimmed = line.trim()
    if (!trimmed) return
    let msg: JsonRpcResponse
    try {
      msg = JSON.parse(trimmed) as JsonRpcResponse
    } catch {
      return
    }
    if (msg.id !== undefined && msg.method === undefined) {
      const waiter = this.pending.get(msg.id)
      if (!waiter) return
      this.pending.delete(msg.id)
      if (msg.error) {
        waiter.reject(new Error(`ACP ${msg.error.message} (code ${msg.error.code})`))
      } else {
        waiter.resolve(msg.result ?? {})
      }
      return
    }
    if (msg.method === 'session/update' && msg.params) {
      this.handleUpdate(msg.params)
      return
    }
    if (msg.method === 'session/request_permission' && msg.id !== undefined && msg.params) {
      this.handlePermission(msg.id, msg.params)
    }
  }

  private handleUpdate(params: Record<string, unknown>): void {
    const update = (params.update ?? {}) as Record<string, unknown>
    const kind = update.sessionUpdate
    if (kind === 'agent_message_chunk') {
      const content = update.content as { type?: string; text?: string } | undefined
      if (content?.type === 'text' && typeof content.text === 'string') {
        this.chunks.push(content.text)
        this.onEvent?.({ type: 'text_delta', text: content.text })
      }
    } else if (kind === 'agent_thought_chunk') {
      const content = update.content as { type?: string; text?: string } | undefined
      if (content?.type === 'text' && typeof content.text === 'string') {
        this.onEvent?.({ type: 'thought_delta', text: content.text })
      }
    } else if (kind === 'tool_call' || kind === 'tool_call_update') {
      const title = typeof update.title === 'string' ? update.title : String(update.toolCallId ?? 'tool')
      const status = typeof update.status === 'string' ? update.status : undefined
      this.onEvent?.({ type: 'tool_call', name: title, status })
    } else if (kind === 'usage_update') {
      this.onEvent?.({ type: 'usage', raw: update })
    }
  }

  private handlePermission(id: number, params: Record<string, unknown>): void {
    const options = Array.isArray(params.options) ? (params.options as Array<{ optionId: string; kind?: string }>) : []
    if (this.permission === 'allow') {
      const allow = options.find((opt) => opt.kind === 'allow_once' || opt.kind === 'allow_always')
      if (allow) {
        this.respond(id, { outcome: { outcome: 'selected', optionId: allow.optionId } })
        return
      }
    }
    this.respond(id, { outcome: { outcome: 'cancelled' } })
  }

  private rejectAll(error: Error): void {
    for (const waiter of this.pending.values()) {
      waiter.reject(error)
    }
    this.pending.clear()
  }
}

async function disposeChild(child: ChildProcessWithoutNullStreams): Promise<void> {
  if (child.exitCode !== null || child.signalCode !== null) return
  try {
    child.stdin.end()
  } catch {
    // ignore
  }
  const exited = await waitExit(child, 2500)
  if (exited) return
  try {
    child.kill('SIGTERM')
  } catch {
    return
  }
  const killed = await waitExit(child, 1500)
  if (!killed) {
    try {
      child.kill('SIGKILL')
    } catch {
      // ignore
    }
  }
}

function waitExit(child: ChildProcessWithoutNullStreams, ms: number): Promise<boolean> {
  if (child.exitCode !== null || child.signalCode !== null) return Promise.resolve(true)
  return new Promise((resolve) => {
    const timer = setTimeout(() => resolve(false), ms)
    child.once('exit', () => {
      clearTimeout(timer)
      resolve(true)
    })
  })
}
