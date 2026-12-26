import { ApiError } from '../api/client'

// Never surface a non-contractual server response in the workbench.
export function conflictMessage(err: unknown): string | null {
  return err instanceof ApiError && err.status === 409 ? '状态冲突，请核对最新工单' : null
}

export function outcomeUnknown(err: unknown): boolean {
  // Even a 2xx may have arrived without a usable receipt.
  return !(err instanceof ApiError) || err.status === 0 || err.status >= 500 ||
    (err.status >= 200 && err.status < 300)
}

// A poll may change the current status before a retry. Preserve the
// original request route and payload identity until the user changes it.
export type PendingIntent =
  | { kind: 'reply'; requestId: string; waitId: string; text: string; label: string; status: string }
  | { kind: 'talk'; requestId: string; waitId: string; text: string; scope: string; refsJson: string; files: File[]; leadReceipt: string | null }

export function sameFiles(a: File[], b: File[]): boolean {
  return a.length === b.length && a.every((f, i) => f === b[i])
}
