export class WishRunGuard {
  private readonly controllers = new Map<string, AbortController>()

  isActive(wishId: string): boolean {
    return this.controllers.has(wishId)
  }

  abort(wishId: string): boolean {
    const controller = this.controllers.get(wishId)
    if (!controller) return false
    this.controllers.delete(wishId)
    controller.abort()
    return true
  }

  async run<T>(
    wishId: string,
    externalSignal: AbortSignal | undefined,
    fn: (signal: AbortSignal) => Promise<T>,
  ): Promise<T> {
    if (this.controllers.has(wishId)) {
      throw new Error(`Wish ${wishId} already has an active run`)
    }
    const controller = new AbortController()
    const onExternalAbort = (): void => controller.abort()
    if (externalSignal) {
      if (externalSignal.aborted) {
        controller.abort()
      } else {
        externalSignal.addEventListener('abort', onExternalAbort, { once: true })
      }
    }
    this.controllers.set(wishId, controller)
    try {
      return await fn(controller.signal)
    } finally {
      externalSignal?.removeEventListener('abort', onExternalAbort)
      if (this.controllers.get(wishId) === controller) {
        this.controllers.delete(wishId)
      }
    }
  }
}
