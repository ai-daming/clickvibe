import { afterEach, describe, expect, it, vi } from 'vitest'
import { readPasswordPendingRef, removePasswordPendingRef, writePasswordPendingRef } from './password-pending'

const REF = 'a3F9x7Tk2pQ8zRvB1mWc0e'

afterEach(() => {
  vi.unstubAllGlobals()
})

describe('pending password storage', () => {
  it('handles a throwing sessionStorage getter', () => {
    const descriptor = Object.getOwnPropertyDescriptor(globalThis, 'sessionStorage')
    Object.defineProperty(globalThis, 'sessionStorage', {
      configurable: true,
      get() {
        throw new DOMException('storage denied', 'SecurityError')
      },
    })
    try {
      expect(readPasswordPendingRef()).toBeNull()
      expect(() => writePasswordPendingRef(REF)).not.toThrow()
      expect(() => removePasswordPendingRef()).not.toThrow()
    } finally {
      if (descriptor) Object.defineProperty(globalThis, 'sessionStorage', descriptor)
      else Reflect.deleteProperty(globalThis, 'sessionStorage')
    }
  })

  it('handles throwing storage methods', () => {
    const fail = () => {
      throw new DOMException('storage denied', 'SecurityError')
    }
    vi.stubGlobal('sessionStorage', { getItem: fail, setItem: fail, removeItem: fail })
    expect(readPasswordPendingRef()).toBeNull()
    expect(() => writePasswordPendingRef(REF)).not.toThrow()
    expect(() => removePasswordPendingRef()).not.toThrow()
  })
})
