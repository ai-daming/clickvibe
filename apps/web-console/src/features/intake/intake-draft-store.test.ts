import { describe, expect, it } from 'vitest'
import {
  clearDraft,
  createDraft,
  draftStorageKey,
  loadDraft,
  type MaterialDraft,
  type MaterialDraftFile,
  saveDraft,
  withDraftError,
  withDraftFile,
  withDraftMaterial,
  withoutDraftFile,
} from './intake-draft-store'

class MemoryStorage {
  private values = new Map<string, string>()
  getItem(key: string): string | null {
    return this.values.get(key) ?? null
  }
  setItem(key: string, value: string): void {
    this.values.set(key, value)
  }
  removeItem(key: string): void {
    this.values.delete(key)
  }
  keys(): string[] {
    return [...this.values.keys()]
  }
}

function draftFile(): MaterialDraftFile {
  return {
    fileId: 'f1',
    name: 'a.png',
    size: 4,
    contentType: 'image/png',
    operationId: 'op1',
    lastModified: 1700000000,
  }
}

function draftWithFile(storage: MemoryStorage, key: string): MaterialDraft {
  const draft = withDraftFile(createDraft(storage, key), draftFile())
  saveDraft(storage, key, draft)
  return draft
}

describe('material draft store', () => {
  it('scopes drafts per web user and per repo or session', () => {
    expect(draftStorageKey('42', 'repo:acme/app')).toBe('clickvibe-intake-draft:42:repo:acme/app')
    expect(draftStorageKey('42', 'session:a/b')).toBe('clickvibe-intake-draft:42:session:a/b')
    expect(draftStorageKey('7', 'repo:acme/app')).not.toBe(draftStorageKey('42', 'repo:acme/app'))
    const storage = new MemoryStorage()
    const mine = draftStorageKey('42', 'repo:acme/app')
    createDraft(storage, mine)
    expect(loadDraft(storage, draftStorageKey('7', 'repo:acme/app'))).toBeNull()
    expect(loadDraft(storage, draftStorageKey('42', 'session:acme/app'))).toBeNull()
    expect(loadDraft(storage, mine)).not.toBeNull()
  })

  it('keeps one stable create key per owner and scope across saves and restores', () => {
    const storage = new MemoryStorage()
    const key = draftStorageKey('42', 'repo:acme/app')
    const first = createDraft(storage, key)
    expect(first.createKey).not.toBe('')
    expect(loadDraft(storage, key)).toEqual(first)
    expect(createDraft(storage, key).createKey).toBe(first.createKey)
    expect(loadDraft(storage, key)?.createKey).toBe(first.createKey)
  })

  it('round-trips files with their upload operation id and mtime so refresh never re-uploads blindly', () => {
    const storage = new MemoryStorage()
    const key = draftStorageKey('42', 'repo:acme/app')
    draftWithFile(storage, key)
    const restored = loadDraft(storage, key)
    expect(restored?.files).toEqual<MaterialDraftFile[]>([draftFile()])
    expect(restored?.files[0]?.operationId).toBe('op1')
    expect(restored?.files[0]?.lastModified).toBe(1700000000)
  })

  it('persists received material bindings and drops the per-file error without keeping an undefined field', () => {
    const storage = new MemoryStorage()
    const key = draftStorageKey('42', 'repo:acme/app')
    let draft = withDraftError(draftWithFile(storage, key), 'f1', '网络中断')
    saveDraft(storage, key, draft)
    expect(loadDraft(storage, key)?.files[0]?.error).toBe('网络中断')
    draft = withDraftMaterial(draft, 'f1', { id: 'mat_1', state: 'received' })
    saveDraft(storage, key, draft)
    const restored = loadDraft(storage, key)?.files[0]
    expect(restored?.material).toMatchObject({ id: 'mat_1', state: 'received' })
    expect(restored && 'error' in restored).toBe(false)
  })

  it('removes single files and clears only the scope that was consumed', () => {
    const storage = new MemoryStorage()
    const key = draftStorageKey('42', 'repo:acme/app')
    const other = draftStorageKey('42', 'repo:other/app')
    const draft = draftWithFile(storage, key)
    createDraft(storage, other)
    saveDraft(storage, key, withoutDraftFile(draft, 'f1'))
    expect(loadDraft(storage, key)?.files).toEqual([])
    clearDraft(storage, key)
    expect(loadDraft(storage, key)).toBeNull()
    expect(storage.keys()).toEqual([other])
  })

  it('starts fresh when stored draft data is unreadable', () => {
    const storage = new MemoryStorage()
    const key = draftStorageKey('42', 'repo:acme/app')
    storage.setItem(key, '{broken')
    expect(loadDraft(storage, key)).toBeNull()
    expect(createDraft(storage, key).files).toEqual([])
  })
})
