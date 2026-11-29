import { useSyncExternalStore } from 'react'

export const PANEL_ID = 'clickvibe'

export interface PendingComposerSeed {
  prompt?: string
  workspace?: string
  seq: number
}

interface PanelStoreSnapshot {
  open: boolean
  pendingDecisionCount: number
  composerSeed: PendingComposerSeed | null
}

let state: PanelStoreSnapshot = {
  open: false,
  pendingDecisionCount: 0,
  composerSeed: null,
}

export const panelPrefs: { desktopWidth?: number } = {}

const listeners = new Set<() => void>()

function emit(): void {
  for (const fn of listeners) fn()
}

function subscribe(cb: () => void): () => void {
  listeners.add(cb)
  return () => listeners.delete(cb)
}

export function isPanelOpen(): boolean {
  return state.open
}

export function setPanelOpen(open: boolean): void {
  if (state.open === open) return
  state = { ...state, open }
  emit()
}

export function setPendingDecisionCount(count: number): void {
  if (state.pendingDecisionCount === count) return
  state = { ...state, pendingDecisionCount: count }
  emit()
}

export function openComposerWithSeed(seed: { prompt?: string; workspace?: string }): void {
  state = {
    ...state,
    open: true,
    composerSeed: { ...seed, seq: Date.now() },
  }
  emit()
}

export function consumeComposerSeed(): void {
  if (!state.composerSeed) return
  state = { ...state, composerSeed: null }
  emit()
}

export function usePanelState(): PanelStoreSnapshot {
  return useSyncExternalStore(subscribe, () => state)
}
