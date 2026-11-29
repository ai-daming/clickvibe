import { type ClickVibeConfig, resolveRoleBinding } from '../config/schema.ts'
import type { DriverKind, RoleName } from '../core/types.ts'
import type { AgentDriver, DriverRunResult, DriverStreamEvent } from './types.ts'

export interface RoleDispatchRequest {
  role: RoleName
  prompt: string
  cwd: string
  resumeSessionId?: string
  signal?: AbortSignal
  onEvent?: (event: DriverStreamEvent) => void
}

export class RoleRouter {
  private readonly drivers = new Map<Exclude<DriverKind, 'inherit'>, AgentDriver>()
  private readonly getConfig: () => ClickVibeConfig

  constructor(getConfig: () => ClickVibeConfig, drivers: AgentDriver[]) {
    this.getConfig = getConfig
    for (const driver of drivers) {
      this.drivers.set(driver.kind, driver)
    }
  }

  register(driver: AgentDriver): void {
    this.drivers.set(driver.kind, driver)
  }

  async dispatch(request: RoleDispatchRequest): Promise<DriverRunResult> {
    const config = this.getConfig()
    const binding = resolveRoleBinding(config, request.role)
    const driver = this.drivers.get(binding.driver)
    if (!driver) {
      return {
        driver: binding.driver,
        text: '',
        stopReason: 'error',
        error: `No registered driver for "${binding.driver}" (role=${request.role})`,
      }
    }
    return driver.run({
      role: request.role,
      binding,
      prompt: request.prompt,
      cwd: request.cwd,
      resumeSessionId: request.resumeSessionId,
      signal: request.signal,
      onEvent: request.onEvent,
    })
  }
}
