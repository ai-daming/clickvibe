// Attachment limits carried over from the legacy console and
// apps/internal/dialog/types.go: at most 10 items per round including
// references, files at most 50 MiB in total. Validation happens before any
// bytes are sent; the server re-checks regardless.

export const MAX_ATTACHMENT_COUNT = 10
export const MAX_ATTACHMENT_BYTES = 50 * 1024 * 1024

export interface PendingFile {
  file: File
  previewUrl?: string
}

export function totalBytes(files: { file: File }[]): number {
  return files.reduce((n, f) => n + f.file.size, 0)
}

// Returns a readable rejection reason, or null when the set is acceptable.
// refs are counted together with files against the same 10-item cap.
export function validateAttachments(files: { file: File }[], refCount: number): string | null {
  if (files.length + refCount > MAX_ATTACHMENT_COUNT) {
    return `附件上限 ${MAX_ATTACHMENT_COUNT} 个（含引用），请先移除部分再添加`
  }
  if (totalBytes(files) > MAX_ATTACHMENT_BYTES) {
    return '文件总计超过 50 MiB 上限，请先移除部分文件'
  }
  return null
}

// Files present on a paste or drop DataTransfer. Clipboard screenshot pastes
// may expose them through items (kind === 'file') or directly through files.
export function filesFromTransfer(dt: DataTransfer | null | undefined): File[] {
  if (!dt) return []
  const direct = dt.files ? Array.from(dt.files) : []
  if (direct.length) return direct
  const items = dt.items ? Array.from(dt.items) : []
  return items
    .filter((it) => it.kind === 'file')
    .map((it) => it.getAsFile())
    .filter((f): f is File => !!f)
}

export function newClientRef(): string {
  if (typeof crypto !== 'undefined' && crypto.randomUUID) return crypto.randomUUID()
  let s = ''
  for (let i = 0; i < 24; i++) s += '0123456789abcdef'[Math.floor(Math.random() * 16)]
  return 'cr-' + s
}
