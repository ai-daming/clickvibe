import type { AgentDriver, DriverRunRequest, DriverRunResult } from './types.ts'

export interface DshSubagentServiceLike {
  start(request: {
    provider: string
    prompt: Array<{ type: 'text'; text: string }>
    signal: AbortSignal
    parent?: { cwd?: string }
    agentOptions?: { model?: string }
  }): Promise<{
    id: string
    result: Promise<{
      output: Array<{ type: string; text?: string }>
      stopReason: string
      diagnostic?: string
    }>
    dispose(): Promise<void>
  }>
}

export class DshSubagentDriver implements AgentDriver {
  readonly kind = 'dsh' as const
  private readonly getService: () => DshSubagentServiceLike | undefined
  private readonly providerName: string

  constructor(getService: () => DshSubagentServiceLike | undefined, providerName = 'spawn') {
    this.getService = getService
    this.providerName = providerName
  }

  async run(request: DriverRunRequest): Promise<DriverRunResult> {
    const service = this.getService()
    if (!service) {
      return {
        driver: 'dsh',
        text: '',
        stopReason: 'error',
        error: 'DSH subagents service (ctx.subagents) is not available in this runtime',
      }
    }
    const controller = new AbortController()
    const onAbort = (): void => controller.abort()
    request.signal?.addEventListener('abort', onAbort, { once: true })
    request.onEvent?.({ type: 'status', message: `Running ${request.role} via DSH (${this.providerName})` })

    try {
      const run = await service.start({
        provider: this.providerName,
        prompt: [{ type: 'text', text: request.prompt }],
        signal: controller.signal,
        parent: { cwd: request.cwd },
        ...(request.binding.model ? { agentOptions: { model: request.binding.model } } : {}),
      })
      try {
        const res = await run.result
        const text = res.output
          .filter((block) => block.type === 'text' && typeof block.text === 'string')
          .map((block) => block.text ?? '')
          .join('')
        if (text) request.onEvent?.({ type: 'text_delta', text })
        if (res.stopReason === 'completed') {
          return {
            driver: 'dsh',
            text,
            stopReason: 'completed',
            remoteSessionId: run.id,
            modelUsed: request.binding.model,
          }
        }
        return {
          driver: 'dsh',
          text,
          stopReason: res.stopReason === 'aborted' ? 'cancelled' : 'error',
          remoteSessionId: run.id,
          modelUsed: request.binding.model,
          error: res.diagnostic ?? `DSH subagent ended with ${res.stopReason}`,
        }
      } finally {
        await run.dispose()
      }
    } catch (error) {
      return {
        driver: 'dsh',
        text: '',
        stopReason: request.signal?.aborted ? 'cancelled' : 'error',
        error: error instanceof Error ? error.message : String(error),
      }
    } finally {
      request.signal?.removeEventListener('abort', onAbort)
    }
  }
}
