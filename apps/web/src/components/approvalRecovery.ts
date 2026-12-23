import { useMemo, useRef, useState } from 'react'
import type { ApprovalHost, ApprovalLock } from './ApproveButton'

interface CandidateApproval {
  intent: { current: string | null }
  lock: ApprovalLock | null
  error: string | null
  notice: string | null
  owner: symbol | null
  op: symbol | null
}

// Workspace-level approval recovery state. It lives above ProjectDesk so
// switching projects cannot drop a read-only lock, an unconfirmed request
// identity or an in-flight approval. Every candidate is isolated by
// project+issue+head+base. An active operation may still record its
// conservative lock/error/notice for its own candidate after its page
// unmounted, but only the currently mounted owner can clear a real lock:
// a stale page's successful readback must never unlock a page that has not
// been verified.
export function useApprovalHost(): ApprovalHost {
  const store = useRef(new Map<string, CandidateApproval>())
  const [, setVersion] = useState(0)
  return useMemo<ApprovalHost>(() => {
    const bump = () => setVersion((version) => version + 1)
    const stateFor = (key: string): CandidateApproval => {
      let state = store.current.get(key)
      if (!state) {
        state = { intent: { current: null }, lock: null, error: null, notice: null, owner: null, op: null }
        store.current.set(key, state)
      }
      return state
    }
    return {
      intent: (key) => stateFor(key).intent,
      busy: (key) => !!stateFor(key).op,
      lock: (key) => stateFor(key).lock,
      error: (key) => stateFor(key).error,
      notice: (key) => stateFor(key).notice,
      claim: (key, owner) => {
        const state = stateFor(key)
        state.owner = owner
        return () => {
          if (state.owner === owner) state.owner = null
        }
      },
      begin: (key, owner) => {
        const state = stateFor(key)
        if (state.op || state.owner !== owner) return null
        const op = Symbol('approval-operation')
        state.op = op
        bump()
        return op
      },
      end: (key, op) => {
        const state = stateFor(key)
        if (state.op !== op) return
        state.op = null
        bump()
      },
      setLock: (key, lock, owner, op) => {
        const state = stateFor(key)
        if (lock) {
          if (op && state.op !== op) return false
          if (state.lock === lock) return true
          state.lock = lock
          bump()
          return true
        }
        // Nothing to unlock when the candidate is not locked (for example
        // a successful approval refresh that moved the ticket out of the
        // approval phase and unmounted the entry).
        if (state.lock === null) return true
        // Clearing an actual lock requires the currently mounted owner, so
        // a stale page's late readback cannot unlock a still-unverified one.
        if (state.owner !== owner) return false
        if (op && state.op !== op) return false
        state.lock = null
        bump()
        return true
      },
      setError: (key, message, owner, op) => {
        const state = stateFor(key)
        const owned = state.owner === owner || (!!op && state.op === op)
        if (!owned || state.error === message) return
        state.error = message
        bump()
      },
      setNotice: (key, message, owner, op) => {
        const state = stateFor(key)
        const owned = state.owner === owner || (!!op && state.op === op)
        if (!owned || state.notice === message) return
        state.notice = message
        bump()
      },
      clearNotices: () => {
        let changed = false
        for (const state of store.current.values()) {
          if (state.notice !== null) {
            state.notice = null
            changed = true
          }
        }
        if (changed) bump()
      },
    }
  }, [])
}
