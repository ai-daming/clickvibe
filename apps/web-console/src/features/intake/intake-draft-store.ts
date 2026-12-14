import { createIdempotencyKey } from '@/lib/http'

export const INTAKE_DRAFT_STORAGE_KEY = 'clickvibe-intake-draft'

export type DraftScope = `repo:${string}` | `session:${string}`

export function draftStorageKey(userId: string, scope: DraftScope): string {
  return `${INTAKE_DRAFT_STORAGE_KEY}:${userId}:${scope}`
}

export interface MaterialDraftFile {
  fileId: string
  name: string
  size: number
  contentType: string
  operationId: string
  lastModified?: number | undefined
  inline?: boolean | undefined
  material?: { id: string; state: string } | undefined
  error?: string | undefined
}

export interface MaterialDraft {
  createKey: string
  files: MaterialDraftFile[]
}

export interface DraftStorage {
  getItem(key: string): string | null
  setItem(key: string, value: string): void
  removeItem(key: string): void
}

export function memoryDraftStorage(): DraftStorage {
  const values = new Map<string, string>()
  return {
    getItem: (key) => values.get(key) ?? null,
    setItem: (key, value) => {
      values.set(key, value)
    },
    removeItem: (key) => {
      values.delete(key)
    },
  }
}

export function defaultDraftStorage(): DraftStorage {
  if (typeof window !== 'undefined' && window.sessionStorage) return window.sessionStorage
  return memoryDraftStorage()
}

export function loadDraft(storage: DraftStorage, key: string): MaterialDraft | null {
  const raw = storage.getItem(key)
  if (!raw) return null
  try {
    const parsed = JSON.parse(raw) as { createKey?: unknown; files?: unknown }
    if (typeof parsed.createKey !== 'string' || parsed.createKey === '') return null
    if (!Array.isArray(parsed.files)) return null
    return { createKey: parsed.createKey, files: parsed.files as MaterialDraftFile[] }
  } catch {
    return null
  }
}

export function saveDraft(storage: DraftStorage, key: string, draft: MaterialDraft): void {
  storage.setItem(key, JSON.stringify(draft))
}

export function createDraft(storage: DraftStorage, key: string, seedCreateKey?: string): MaterialDraft {
  const existing = loadDraft(storage, key)
  if (existing) return existing
  const draft: MaterialDraft = { createKey: seedCreateKey ?? createIdempotencyKey(), files: [] }
  saveDraft(storage, key, draft)
  return draft
}

export function clearDraft(storage: DraftStorage, key: string): void {
  storage.removeItem(key)
}

export function withDraftFile(draft: MaterialDraft, file: MaterialDraftFile): MaterialDraft {
  return { ...draft, files: [...draft.files, file] }
}

export function withDraftMaterial(
  draft: MaterialDraft,
  fileId: string,
  material: { id: string; state: string },
): MaterialDraft {
  return {
    ...draft,
    files: draft.files.map((entry) => {
      if (entry.fileId !== fileId) return entry
      const next: MaterialDraftFile = { ...entry, material }
      delete next.error
      return next
    }),
  }
}

export function withDraftError(draft: MaterialDraft, fileId: string, error: string): MaterialDraft {
  return {
    ...draft,
    files: draft.files.map((entry) => (entry.fileId === fileId ? { ...entry, error } : entry)),
  }
}

export function withoutDraftFile(draft: MaterialDraft, fileId: string): MaterialDraft {
  return { ...draft, files: draft.files.filter((entry) => entry.fileId !== fileId) }
}
