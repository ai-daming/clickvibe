import { useCallback, useEffect, useRef, useState, type ClipboardEvent } from 'react'
import { Paperclip } from 'lucide-react'
import { formatBytes } from '../lib/derive'
import {
  MAX_ATTACHMENT_COUNT,
  MAX_ATTACHMENT_BYTES,
  filesFromTransfer,
  validateAttachments,
  type PendingFile,
} from '../lib/attachments'

// AttachmentEditor owns the pending attachment set for one composer: file
// uploads (drag & drop, paste, picker) plus name/reference rows. The 10
// item / 50 MiB limits are enforced here before anything is sent, matching
// the server's own contract in apps/internal/dialog/types.go.
export interface AttachmentSet {
  files: PendingFile[]
  refs: { name: string; ref: string }[]
}

interface Props {
  value: AttachmentSet
  onChange: (next: AttachmentSet) => void
  onError: (message: string) => void
  disabled?: boolean
  compact?: boolean
}

export default function AttachmentEditor({ value, onChange, onError, disabled, compact }: Props) {
  const [dragOver, setDragOver] = useState(false)
  const fileInput = useRef<HTMLInputElement>(null)

  const addFiles = useCallback(
    (list: FileList | File[] | null) => {
      const next = appendFiles(value, Array.from(list ?? []), onError)
      if (next) onChange(next)
    },
    [value, onChange, onError],
  )

  // Revoke every live object URL on unmount. The cleanup reads the latest
  // set through a ref (not the mount-time closure), so files added after
  // mounting are revoked too and previews never leak.
  const valueRef = useRef(value)
  valueRef.current = value
  useEffect(() => {
    return () => {
      for (const f of valueRef.current.files) if (f.previewUrl) URL.revokeObjectURL(f.previewUrl)
    }
  }, [])

  const removeFile = (idx: number) => {
    const f = value.files[idx]
    if (f?.previewUrl) URL.revokeObjectURL(f.previewUrl)
    onChange({ ...value, files: value.files.filter((_, i) => i !== idx) })
  }

  const addRef = () => {
    if (value.files.length + value.refs.length >= MAX_ATTACHMENT_COUNT) {
      onError(`附件上限 ${MAX_ATTACHMENT_COUNT} 个（含引用）`)
      return
    }
    onChange({ ...value, refs: [...value.refs, { name: '', ref: '' }] })
  }

  const setRef = (idx: number, patch: Partial<{ name: string; ref: string }>) => {
    onChange({ ...value, refs: value.refs.map((r, i) => (i === idx ? { ...r, ...patch } : r)) })
  }

  const removeRef = (idx: number) => {
    onChange({ ...value, refs: value.refs.filter((_, i) => i !== idx) })
  }

  const total = totalOf(value)

  return (
    <div
      data-testid="attachment-dropzone"
      onPaste={(e) => addPastedFiles(e, value, onChange, onError)}
      onDragOver={(e) => {
        e.preventDefault()
        setDragOver(true)
      }}
      onDragLeave={() => setDragOver(false)}
      onDrop={(e) => {
        e.preventDefault()
        setDragOver(false)
        e.stopPropagation()
        if (!disabled) addFiles(e.dataTransfer.files)
      }}
      className={dragOver ? 'rounded-lg border-2 border-dashed border-accent p-2' : 'rounded-lg border-2 border-dashed border-line p-2'}
    >
      <div className="flex flex-wrap items-center gap-2">
        <button
          type="button"
          disabled={disabled}
          onClick={() => fileInput.current?.click()}
          className="rounded-md border border-line bg-surfaceRaised px-2 py-1 text-xs text-ink hover:bg-surface"
        >
          {compact ? <><Paperclip size={18} /><span className="sr-only">添加文件</span></> : '添加文件'}
        </button>
        {!compact && <button
          type="button"
          disabled={disabled}
          onClick={addRef}
          className="rounded-md border border-line bg-surfaceRaised px-2 py-1 text-xs text-ink hover:bg-surface"
        >
          添加引用
        </button>}
        {total > 0 && (
          <span className="text-xs text-inkMuted">
            {value.files.length + value.refs.length} 项 · {formatBytes(total)}
          </span>
        )}
        {!compact && <span className="text-xs text-inkMuted">最多 10 项（含引用），合计 50 MiB</span>}
        <input
          ref={fileInput}
          type="file"
          multiple
          className="hidden"
          aria-label="选择要上传的文件"
          onChange={(e) => {
            addFiles(e.target.files)
            e.target.value = ''
          }}
        />
      </div>
      {value.files.length > 0 && (
        <ul className="mt-2 space-y-1" aria-label="待发送文件">
          {value.files.map((f, idx) => (
            <li key={idx} className="flex items-center gap-2 text-xs">
              <FileThumb pending={f} />
              <span className="text-ink">
                {f.file.name}（{formatBytes(f.file.size)}）
              </span>
              <button
                type="button"
                disabled={disabled}
                aria-label={`移除 ${f.file.name}`}
                onClick={() => removeFile(idx)}
                className="text-danger hover:underline"
              >
                移除
              </button>
            </li>
          ))}
        </ul>
      )}
      {value.refs.length > 0 && (
        <ul className="mt-2 space-y-1" aria-label="待发送引用">
          {value.refs.map((r, idx) => (
            <li key={idx} className="flex items-center gap-1">
              <input
                aria-label={`引用 ${idx + 1} 名称`}
                placeholder="附件名称"
                value={r.name}
                disabled={disabled}
                onChange={(e) => setRef(idx, { name: e.target.value })}
                className="w-36 rounded border border-line px-1 py-0.5 text-xs"
              />
              <input
                aria-label={`引用 ${idx + 1} 地址`}
                placeholder="可核实的引用（仓库路径或 URL）"
                value={r.ref}
                disabled={disabled}
                onChange={(e) => setRef(idx, { ref: e.target.value })}
                className="flex-1 rounded border border-line px-1 py-0.5 text-xs"
              />
              <button
                type="button"
                disabled={disabled}
                onClick={() => removeRef(idx)}
                aria-label={`移除引用 ${idx + 1}`}
                className="text-danger hover:underline"
              >
                删除
              </button>
            </li>
          ))}
        </ul>
      )}
    </div>
  )
}

// Shared by the dropzone and the composer's onPaste path: validate the whole
// resulting set (files + refs against the 10-item cap and 50 MiB total)
// before adding, so an over-limit paste is rejected whole and never leaves
// a partial pending list.
export function appendFiles(
  value: AttachmentSet,
  files: File[],
  onError: (message: string) => void,
): AttachmentSet | null {
  if (!files.length) return null
  const next = [...value.files, ...files.map((file) => ({ file }))]
  const err = validateAttachments(next, value.refs.length)
  if (err) {
    onError(err)
    return null
  }
  return { ...value, files: next }
}

export function addPastedFiles(
  event: ClipboardEvent<HTMLElement>,
  value: AttachmentSet,
  onChange: (next: AttachmentSet) => void,
  onError: (message: string) => void,
): void {
  const files = filesFromTransfer(event.clipboardData)
  if (!files.length) return
  // Keep ordinary text pastes untouched; a pure file/screenshot paste is
  // consumed so the browser does not also insert a filename into the draft.
  const hasText = !!event.clipboardData?.getData?.('text/plain')
  if (!hasText) event.preventDefault()
  const next = appendFiles(value, files, onError)
  if (next) onChange(next)
}

function totalOf(v: AttachmentSet): number {
  return v.files.reduce((n, f) => n + f.file.size, 0)
}

function FileThumb({ pending }: { pending: PendingFile }) {
  const isImage = pending.file.type.startsWith('image/')
  const [failed, setFailed] = useState(false)
  const url = (pending.previewUrl ??= isImage ? URL.createObjectURL(pending.file) : undefined)
  if (!isImage || failed || !url) {
    return (
      <span aria-hidden className="inline-block h-8 w-8 rounded bg-surface text-center text-[10px] leading-8 text-inkMuted">
        文件
      </span>
    )
  }
  return (
    <img
      src={url}
      alt=""
      className="h-8 w-8 rounded object-cover"
      onError={() => setFailed(true)}
      onLoad={(e) => {
        if (!(e.target as HTMLImageElement).naturalWidth) setFailed(true)
      }}
    />
  )
}

export { MAX_ATTACHMENT_BYTES, MAX_ATTACHMENT_COUNT }

export function addDroppedFiles(files: FileList, value: AttachmentSet,
  change: (v: AttachmentSet) => void, error: (msg: string) => void) {
  const next = appendFiles(value, Array.from(files), error)
  if (next) change(next)
}
