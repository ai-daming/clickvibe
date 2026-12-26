import { useSyncExternalStore } from 'react'
import type { Attachment } from '../../api/types'

// #953: the ticket detail's separately edited note. The Workspace unmounts
// the dialog on close and on switching tickets; keep each ticket's unsent
// text, materials and unknown-outcome request identity in this browser tab,
// keyed by the exact project+issue the note targets, so returning to the
// same ticket (A→B→A) restores the same draft and the same retry identity.
// No server storage: this never leaves the tab — the same pattern as the
// private pending writes in intakeOperation.ts.

// One send = one identity, pinned at send time by TicketNote; persisted so
// the pinned intent survives unmounts until a receipt or the user resolves it.
export interface NoteIntent {
  requestId: string
  text: string
  project: string
  issue: string
  waitId?: string
  files: File[]
  refs: Attachment[]
}

export interface NoteState {
  text: string
  files: { file: File }[]
  refs: Attachment[]
  unknown: boolean
  intent: NoteIntent | null
}

const empty: NoteState = { text: '', files: [], refs: [], unknown: false, intent: null }
const notes = new Map<string, NoteState>()
const listeners = new Set<() => void>()

function noteKey(project: string, issue: string) {
  return `${project}\u0000${issue}`
}

function subscribe(listener: () => void) {
  listeners.add(listener)
  return () => { listeners.delete(listener) }
}

// Stable snapshot: the singleton until a write replaces the entry.
export function readNoteState(project: string, issue: string): NoteState {
  return notes.get(noteKey(project, issue)) ?? empty
}

export function updateNoteState(project: string, issue: string, update: (current: NoteState) => NoteState) {
  const k = noteKey(project, issue)
  notes.set(k, update(notes.get(k) ?? empty))
  for (const listener of listeners) listener()
}

export function useNoteState(project: string, issue: string): NoteState {
  return useSyncExternalStore(subscribe, () => readNoteState(project, issue))
}

// Test hook: drop every kept note draft so a suite run starts from a clean
// browser-tab state.
export function resetNoteStateForTest() {
  notes.clear()
  for (const listener of listeners) listener()
}
