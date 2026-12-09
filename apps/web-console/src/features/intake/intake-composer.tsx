'use client'

import type { ChangeEvent, FormEvent } from 'react'
import { useCallback, useRef, useState } from 'react'
import { Button } from '@/components/ui/button'
import type { Input } from './intake-api'

const MAX_TOTAL_BYTES = 20 * 1024 * 1024

type Attachment = NonNullable<Input['attachments']>[number]

function readFile(file: File): Promise<Uint8Array> {
  return new Promise((resolve, reject) => {
    const reader = new FileReader()
    reader.onload = () => resolve(new Uint8Array(reader.result as ArrayBuffer))
    reader.onerror = () => reject(reader.error ?? new Error('read failed'))
    reader.readAsArrayBuffer(file)
  })
}

function toBase64(bytes: Uint8Array): string {
  let out = ''
  const chunk = 0x8000
  for (let i = 0; i < bytes.length; i += chunk) {
    out += String.fromCharCode(...bytes.subarray(i, i + chunk))
  }
  return btoa(out)
}

export function IntakeComposer({
  disabled,
  onSend,
}: {
  disabled: boolean
  onSend: (text: string, attachments: NonNullable<Input['attachments']>) => Promise<void>
}) {
  const [text, setText] = useState('')
  const [files, setFiles] = useState<File[]>([])
  const [error, setError] = useState<string | null>(null)
  const [busy, setBusy] = useState(false)
  const inflight = useRef(false)

  const locked = disabled || busy

  const onSubmit = useCallback(
    async (e: FormEvent) => {
      e.preventDefault()
      if (disabled || inflight.current) return
      inflight.current = true
      setBusy(true)
      setError(null)
      try {
        if (!text.trim() && files.length === 0) return
        const totalBytes = files.reduce((sum, file) => sum + file.size, 0)
        if (totalBytes > MAX_TOTAL_BYTES) {
          throw new Error('Combined attachments exceed 20 MB limit.')
        }
        const attachments: Attachment[] = []
        for (const file of files) {
          const bytes = await readFile(file)
          attachments.push({
            name: file.name || 'attachment',
            content_type: file.type || 'application/octet-stream',
            data_base64: toBase64(bytes),
          })
        }
        await onSend(text, attachments)
        // Parent remounts on success; draft intentionally preserved on failure only.
      } catch (err) {
        setError(err instanceof Error ? err.message : 'Failed to send message.')
      } finally {
        inflight.current = false
        setBusy(false)
      }
    },
    [disabled, files, onSend, text],
  )

  const onPick = useCallback((e: ChangeEvent<HTMLInputElement>) => {
    const picked = Array.from(e.currentTarget.files ?? [])
    setFiles((prev) => [...prev, ...picked])
    e.currentTarget.value = ''
  }, [])

  const remove = useCallback((name: string, size: number) => {
    setFiles((prev) => prev.filter((f) => f.name !== name || f.size !== size))
  }, [])

  return (
    <form onSubmit={onSubmit} className="flex flex-col gap-2 p-2 border-t">
      {files.length > 0 && (
        <ul className="flex flex-wrap gap-2 text-xs">
          {files.map((f, i) => (
            <li key={`${f.name}:${f.size}:${i}`} className="flex items-center gap-1 rounded bg-muted px-2 py-1">
              <span className="truncate max-w-[12rem]">{f.name}</span>
              <button
                type="button"
                aria-label={`Remove ${f.name}`}
                disabled={locked}
                onClick={() => remove(f.name, f.size)}
              >
                ×
              </button>
            </li>
          ))}
        </ul>
      )}
      <label htmlFor="intake-composer-text" className="sr-only">
        Message
      </label>
      <textarea
        id="intake-composer-text"
        value={text}
        onChange={(e) => {
          if (!locked) setText(e.target.value)
        }}
        readOnly={locked}
        rows={3}
        placeholder={locked ? 'Disabled' : 'Type a message…'}
        className="resize-y rounded border bg-transparent p-2 text-sm"
      />
      <div className="flex items-center gap-2">
        <input
          id="intake-composer-file"
          type="file"
          multiple
          aria-label="Attach files"
          onChange={onPick}
          disabled={locked}
          className="min-w-0 max-w-full text-xs"
        />
        <Button type="submit" disabled={locked}>
          {busy ? 'Sending…' : 'Send'}
        </Button>
      </div>
      {error && (
        <p role="alert" className="text-xs text-destructive">
          {error}
        </p>
      )}
    </form>
  )
}

export default IntakeComposer
