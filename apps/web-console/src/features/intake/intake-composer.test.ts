import { describe, expect, it } from 'vitest'
import {
  type ComposerAttachmentEntry,
  canSendComposerDraft,
  composerAttachments,
  composerInlineAttachments,
  INLINE_ATTACHMENT_MAX_BYTES,
  INLINE_TOTAL_MAX_BYTES,
  inlineOverflowEntries,
  inlineTotalBytes,
  matchRestoredFile,
  sendBlockedHint,
} from './intake-composer'

function entry(overrides: Partial<ComposerAttachmentEntry>): ComposerAttachmentEntry {
  return {
    fileId: 'f1',
    name: 'a.png',
    size: 4,
    contentType: 'image/png',
    operationId: 'op1',
    phase: 'received',
    materialId: 'mat_1',
    ...overrides,
  }
}

describe('composer draft helpers', () => {
  it('sends received attachments as material references and skips unfinished or failed ones', () => {
    const entries = [
      entry({}),
      entry({ fileId: 'f2', name: 'b.txt', contentType: 'text/plain', phase: 'uploading', materialId: undefined }),
      entry({ fileId: 'f3', name: 'c.bin', contentType: '', phase: 'error', materialId: undefined }),
    ]
    expect(composerAttachments(entries)).toEqual([{ id: 'mat_1', name: 'a.png', content_type: 'image/png' }])
  })

  it('allows pure-attachment sends and blocks while an upload is running', () => {
    expect(canSendComposerDraft('请看截图', [entry({})])).toBe(true)
    expect(canSendComposerDraft('', [entry({})])).toBe(true)
    expect(canSendComposerDraft('', [entry({ phase: 'uploading', materialId: undefined })])).toBe(false)
    expect(canSendComposerDraft('', [entry({ phase: 'error', materialId: undefined })])).toBe(false)
    expect(canSendComposerDraft('  ', [])).toBe(false)
  })

  it('reuses the stored operation id when a refreshed draft file is re-picked with the same name and size', () => {
    const restored = [
      entry({ fileId: 'f1', name: 'a.png', size: 4, phase: 'error', materialId: undefined }),
      entry({ fileId: 'f2', name: 'done.png', size: 9, materialId: 'mat_done' }),
    ]
    expect(matchRestoredFile(restored, { name: 'a.png', size: 4 })).toEqual(restored[0])
    expect(matchRestoredFile(restored, { name: 'done.png', size: 9 })).toBeUndefined()
    expect(matchRestoredFile(restored, { name: 'other.png', size: 4 })).toBeUndefined()
  })

  it('blocks sending while a recording is still running', () => {
    expect(canSendComposerDraft('说明', [], true)).toBe(false)
    expect(canSendComposerDraft('说明', [], false)).toBe(true)
    expect(canSendComposerDraft('', [entry({})], true)).toBe(false)
  })

  it('blocks sending when any entry failed, even alongside text or received files', () => {
    const failed = entry({ phase: 'error', materialId: undefined })
    expect(canSendComposerDraft('有说明文字', [failed])).toBe(false)
    expect(canSendComposerDraft('有说明文字', [entry({}), failed])).toBe(false)
    expect(sendBlockedHint([failed], false)).toContain('移除')
    expect(sendBlockedHint([entry({})], false)).toBeNull()
  })

  it('reports an inline total cap and enforces it across entries', () => {
    expect(INLINE_TOTAL_MAX_BYTES).toBe(INLINE_ATTACHMENT_MAX_BYTES)
    const big = Math.floor(INLINE_TOTAL_MAX_BYTES / 2) + 1024
    const first = entry({ fileId: 'f1', inline: true, size: big })
    const second = entry({ fileId: 'f2', name: 'b.bin', inline: true, size: big })
    expect(inlineTotalBytes([first, second])).toBeGreaterThan(INLINE_TOTAL_MAX_BYTES)
    const bytes = new Uint8Array([104])
    const included = composerInlineAttachments([first, second], () => bytes)
    expect(included.map((attachment) => attachment.name)).toEqual(['a.png'])
  })

  it('never reuses an operation id across files that only share name and size but differ in mtime', () => {
    const restored = [
      entry({ fileId: 'f1', name: 'a.png', size: 4, phase: 'error', materialId: undefined, lastModified: 1000 }),
    ]
    expect(matchRestoredFile(restored, { name: 'a.png', size: 4, lastModified: 2000 })).toBeUndefined()
    expect(matchRestoredFile(restored, { name: 'a.png', size: 4, lastModified: 1000 })).toEqual(restored[0])
    expect(matchRestoredFile(restored, { name: 'a.png', size: 4 })).toEqual(restored[0])
  })

  it('carries the file mtime through attachment entries for later disambiguation', () => {
    expect(entry({ lastModified: 1234 }).lastModified).toBe(1234)
  })

  it('builds explicit legacy inline attachments only for small received entries that still hold bytes', () => {
    const entries = [
      entry({ fileId: 'f1', inline: true }),
      entry({
        fileId: 'f2',
        name: 'big.bin',
        contentType: 'application/octet-stream',
        size: INLINE_ATTACHMENT_MAX_BYTES + 1,
        inline: true,
      }),
      entry({ fileId: 'f3', name: 'c.txt', contentType: 'text/plain' }),
    ]
    const bytes = new Uint8Array([104, 105])
    expect(composerInlineAttachments(entries, (fileId) => (fileId === 'f1' ? bytes : undefined))).toEqual([
      { name: 'a.png', content_type: 'image/png', data_base64: 'aGk=' },
    ])
    expect(composerInlineAttachments(entries, () => bytes).some((attachment) => attachment.name === 'big.bin')).toBe(
      false,
    )
  })

  it('reports inline entries dropped by the batch total so the send can be intercepted', () => {
    const big = Math.floor(INLINE_TOTAL_MAX_BYTES / 2) + 1024
    const first = entry({ fileId: 'f1', inline: true, size: big })
    const second = entry({ fileId: 'f2', name: 'b.bin', inline: true, size: big })
    const bytes = new Uint8Array([104])
    expect(inlineOverflowEntries([first], () => bytes)).toEqual([])
    expect(inlineOverflowEntries([first, second], () => bytes)).toEqual([second])
    expect(inlineOverflowEntries([first, second], () => undefined)).toEqual([])
  })
})
