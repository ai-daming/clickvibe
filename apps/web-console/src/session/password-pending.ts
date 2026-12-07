import { isSessionRef } from '@/lib/http'

// A marker contains only the public session reference. Its presence records
// that a password POST has an unconfirmed outcome.
export const PASSWORD_PENDING_STORAGE_KEY = 'clickvibe:web:password-change-pending'

export function readPasswordPendingRef(): string | null {
  try {
    const ref = globalThis.sessionStorage?.getItem(PASSWORD_PENDING_STORAGE_KEY)
    return typeof ref === 'string' && isSessionRef(ref) ? ref : null
  } catch {
    return null
  }
}

export function writePasswordPendingRef(ref: string): void {
  try {
    globalThis.sessionStorage?.setItem(PASSWORD_PENDING_STORAGE_KEY, ref)
  } catch {
    // The in-memory guard still applies.
  }
}

export function removePasswordPendingRef(): void {
  try {
    globalThis.sessionStorage?.removeItem(PASSWORD_PENDING_STORAGE_KEY)
  } catch {
    // Storage may be unavailable.
  }
}
