'use client'

import { type ChangeEvent, type DragEvent, type FormEvent, useCallback, useEffect, useRef, useState } from 'react'
import { Button } from '@/components/ui/button'
import { asApiFailure, redactSecrets, toSingleLine } from '@/lib/api-error'
import { createIdempotencyKey } from '@/lib/http'
import { useSessionStore } from '@/session/store'
import type { InputAttachment } from './intake-api'
import { recordingSupported, startAudioRecording, startScreenRecording, stopRecording } from './intake-capture'
import {
  createDraft,
  defaultDraftStorage,
  draftStorageKey,
  loadDraft,
  type MaterialDraft,
  saveDraft,
  withDraftError,
  withDraftMaterial,
  withoutDraftFile,
} from './intake-draft-store'
import { probeMaterialUpload, probeRestoredMaterials, resumeMaterialUpload } from './intake-materials'

const MAX_FILE_BYTES = 50 * 1024 * 1024
export const INLINE_ATTACHMENT_MAX_BYTES = 20 * 1024 * 1024
export const INLINE_TOTAL_MAX_BYTES = INLINE_ATTACHMENT_MAX_BYTES

export interface ComposerSendOptions {
  inputId?: string | undefined
  parentMessageId?: string | undefined
}

export interface ComposerAttachmentEntry {
  fileId: string
  name: string
  size: number
  contentType: string
  operationId: string
  phase: 'uploading' | 'received' | 'error'
  materialId?: string | undefined
  materialState?: string | undefined
  localUrl?: string | undefined
  lastModified?: number | undefined
  inline?: boolean | undefined
  unverified?: boolean | undefined
  error?: string | undefined
}

export function composerAttachments(entries: ComposerAttachmentEntry[]): InputAttachment[] {
  return entries
    .filter((entry) => entry.phase === 'received' && entry.materialId)
    .map((entry) => ({ id: entry.materialId, name: entry.name, content_type: entry.contentType || undefined }))
}

function bytesToBase64(bytes: Uint8Array): string {
  let binary = ''
  const chunk = 0x8000
  for (let start = 0; start < bytes.length; start += chunk) {
    binary += String.fromCharCode(...bytes.subarray(start, start + chunk))
  }
  return btoa(binary)
}

export function composerInlineAttachments(
  entries: ComposerAttachmentEntry[],
  bytesFor: (fileId: string) => Uint8Array | undefined,
): InputAttachment[] {
  const attachments: InputAttachment[] = []
  let total = 0
  for (const entry of entries) {
    if (!entry.inline || entry.phase !== 'received' || entry.size > INLINE_ATTACHMENT_MAX_BYTES) continue
    if (total + entry.size > INLINE_TOTAL_MAX_BYTES) continue
    const bytes = bytesFor(entry.fileId)
    if (!bytes) continue
    total += entry.size
    attachments.push({
      name: entry.name,
      content_type: entry.contentType || undefined,
      data_base64: bytesToBase64(bytes),
    })
  }
  return attachments
}

export function inlineOverflowEntries(
  entries: ComposerAttachmentEntry[],
  bytesFor: (fileId: string) => Uint8Array | undefined,
): ComposerAttachmentEntry[] {
  const overflow: ComposerAttachmentEntry[] = []
  let total = 0
  for (const entry of entries) {
    if (!entry.inline || entry.phase !== 'received' || entry.size > INLINE_ATTACHMENT_MAX_BYTES) continue
    if (!bytesFor(entry.fileId)) continue
    if (total + entry.size > INLINE_TOTAL_MAX_BYTES) {
      overflow.push(entry)
      continue
    }
    total += entry.size
  }
  return overflow
}

export function inlineTotalBytes(entries: ComposerAttachmentEntry[]): number {
  return entries.reduce((sum, entry) => (entry.inline ? sum + entry.size : sum), 0)
}

export function canSendComposerDraft(text: string, entries: ComposerAttachmentEntry[], recording = false): boolean {
  if (recording) return false
  if (entries.some((entry) => entry.phase === 'uploading')) return false
  if (entries.some((entry) => entry.phase === 'error' || entry.unverified)) return false
  return text.trim() !== '' || entries.some((entry) => entry.phase === 'received')
}

export function sendBlockedHint(entries: ComposerAttachmentEntry[], recording = false): string | null {
  if (recording) return '录音或录屏尚未结束，请先停止后再发送'
  if (entries.some((entry) => entry.phase === 'uploading')) return '有附件仍在上传，请等待完成后再发送'
  if (entries.some((entry) => entry.phase === 'error' || entry.unverified))
    return '有附件核对未完成或上传失败，不会被随本次发送；请移除该附件或重试'
  return null
}

export function matchRestoredFile(
  entries: ComposerAttachmentEntry[],
  file: { name: string; size: number; lastModified?: number | undefined },
): ComposerAttachmentEntry | undefined {
  return entries.find(
    (entry) =>
      !entry.materialId &&
      entry.name === file.name &&
      entry.size === file.size &&
      (entry.lastModified === undefined || file.lastModified === undefined || entry.lastModified === file.lastModified),
  )
}

function describeFailure(cause: unknown): string {
  const failure = asApiFailure(cause)
  const detail = failure.kind === 'network' ? failure.cause : failure.message || `HTTP ${failure.status ?? ''}`
  if (failure.kind === 'server' && failure.status === 413) return '文件超出 50 MB 限制'
  return toSingleLine(redactSecrets(detail)).slice(0, 200)
}

function readFileBytes(file: File): Promise<Uint8Array> {
  return new Promise((resolve, reject) => {
    const reader = new FileReader()
    reader.onload = () => resolve(new Uint8Array(reader.result as ArrayBuffer))
    reader.onerror = () => reject(reader.error ?? new Error('read failed'))
    reader.readAsArrayBuffer(file)
  })
}

function restoredToEntry(file: MaterialDraft['files'][number]): ComposerAttachmentEntry {
  if (file.inline && !file.material) {
    return {
      fileId: file.fileId,
      name: file.name,
      size: file.size,
      contentType: file.contentType,
      operationId: file.operationId,
      lastModified: file.lastModified,
      phase: 'error',
      inline: true,
      unverified: false,
      error: '内联附件无法在刷新后恢复内容，请重新选择该文件',
    }
  }
  return {
    fileId: file.fileId,
    name: file.name,
    size: file.size,
    contentType: file.contentType,
    operationId: file.operationId,
    lastModified: file.lastModified,
    phase: file.material ? 'received' : 'error',
    materialId: file.material?.id,
    materialState: file.material?.state,
    unverified: !file.material,
    error: file.material ? undefined : '正在核对上传结果…',
  }
}

export interface IntakeComposerProps {
  disabled: boolean
  repo?: string
  sessionId?: string
  quote?: { messageId: string; version: number } | null
  onClearQuote?: () => void
  onSend: (text: string, attachments: InputAttachment[], options: ComposerSendOptions) => Promise<boolean>
}

export function IntakeComposer({
  disabled,
  repo = '',
  sessionId,
  quote = null,
  onClearQuote,
  onSend,
}: IntakeComposerProps) {
  const user = useSessionStore((state) => state.user)
  const storage = defaultDraftStorage()
  const [text, setText] = useState('')
  const [entries, setEntries] = useState<ComposerAttachmentEntry[]>([])
  const [error, setError] = useState<string | null>(null)
  const [busy, setBusy] = useState(false)
  const [recording, setRecording] = useState(false)
  const [finalizing, setFinalizing] = useState(false)
  const [starting, setStarting] = useState(false)
  const [legacyInline, setLegacyInline] = useState(false)
  const entriesRef = useRef<ComposerAttachmentEntry[]>([])
  const scopeTokenRef = useRef(0)
  const probeAbortRef = useRef<AbortController | null>(null)
  const bytesRef = useRef<Map<string, Uint8Array>>(new Map())
  const recorderRef = useRef<MediaRecorder | null>(null)
  const mountedRef = useRef(true)
  const scope = sessionId ? (`session:${sessionId}` as const) : (`repo:${repo}` as const)
  const storageKey = user && (sessionId || repo !== '') ? draftStorageKey(String(user.id), scope) : ''
  const draftMode = storageKey !== ''
  const locked = disabled || busy || starting

  entriesRef.current = entries

  useEffect(() => {
    mountedRef.current = true
    return () => {
      mountedRef.current = false
      stopRecording(recorderRef.current)
      recorderRef.current = null
      for (const entry of entriesRef.current) {
        if (entry.localUrl) URL.revokeObjectURL(entry.localUrl)
      }
    }
  }, [])

  const updateEntry = useCallback(
    (fileId: string, update: (entry: ComposerAttachmentEntry) => ComposerAttachmentEntry) => {
      if (!mountedRef.current) return
      setEntries((prev) => prev.map((entry) => (entry.fileId === fileId ? update(entry) : entry)))
    },
    [],
  )

  const runUpload = useCallback(
    async (entry: ComposerAttachmentEntry, bytes: Uint8Array) => {
      if (!mountedRef.current) return
      const target = sessionId
        ? { kind: 'session' as const, sessionId }
        : {
            kind: 'draft' as const,
            repo,
            createKey: storageKey === '' ? '' : createDraft(storage, storageKey).createKey,
          }
      updateEntry(entry.fileId, (current) => ({ ...current, phase: 'uploading', error: undefined }))
      try {
        const view = await resumeMaterialUpload(target, {
          operationId: entry.operationId,
          name: entry.name,
          contentType: entry.contentType,
          data: bytes,
        })
        updateEntry(entry.fileId, (current) => ({
          ...current,
          phase: 'received',
          materialId: view.id,
          materialState: view.state,
          error: undefined,
        }))
        bytesRef.current.delete(entry.fileId)
        if (draftMode) {
          const draft = loadDraft(storage, storageKey)
          if (draft)
            saveDraft(storage, storageKey, withDraftMaterial(draft, entry.fileId, { id: view.id, state: view.state }))
        }
      } catch (cause) {
        const message = describeFailure(cause)
        updateEntry(entry.fileId, (current) => ({ ...current, phase: 'error', error: message }))
        if (draftMode) {
          const draft = loadDraft(storage, storageKey)
          if (draft) saveDraft(storage, storageKey, withDraftError(draft, entry.fileId, message))
        }
      }
    },
    [draftMode, repo, sessionId, storage, storageKey, updateEntry],
  )

  const probeTarget = useCallback(
    (createKey: string) =>
      sessionId ? ({ kind: 'session' as const, sessionId } as const) : { kind: 'draft' as const, repo, createKey },
    [repo, sessionId],
  )

  const adoptProbeResult = useCallback(
    (
      key: string,
      result: {
        fileId: string
        status: string
        material?: { id: string; state: string }
        message?: string
      },
    ) => {
      if (!mountedRef.current) return
      setEntries((prev) =>
        prev.map((entry) => {
          if (entry.fileId !== result.fileId) return entry
          if (result.status === 'received' && result.material) {
            return {
              ...entry,
              phase: 'received' as const,
              materialId: result.material.id,
              materialState: result.material.state,
              unverified: false,
              error: undefined,
            }
          }
          if (result.status === 'missing') {
            return {
              ...entry,
              phase: 'error' as const,
              unverified: false,
              error: '服务器没有该上传记录，请移除后重新选择该文件',
            }
          }
          return { ...entry, unverified: true, error: `核对上传结果失败：${result.message ?? '未知原因'}` }
        }),
      )
      if (storageKey !== key) return
      const draft = loadDraft(storage, key)
      if (!draft) return
      if (result.status === 'received' && result.material) {
        saveDraft(storage, key, withDraftMaterial(draft, result.fileId, result.material))
      } else if (result.status === 'missing') {
        saveDraft(storage, key, withDraftError(draft, result.fileId, '服务器没有该上传记录，请移除后重新选择该文件'))
      }
    },
    [storage, storageKey],
  )

  const addFiles = useCallback(
    (picked: File[]) => {
      if (picked.length === 0 || locked || !mountedRef.current) return
      setError(null)
      let batchInlineBytes = 0
      for (const file of picked) {
        const restored = matchRestoredFile(entriesRef.current, {
          name: file.name,
          size: file.size,
          lastModified: file.lastModified,
        })
        const operationId = restored?.operationId ?? createIdempotencyKey()
        const fileId = restored?.fileId ?? createIdempotencyKey()
        const contentType = file.type || 'application/octet-stream'
        const inline = legacyInline
        const overInlineTotal =
          inline &&
          inlineTotalBytes(entriesRef.current.filter((candidate) => candidate.inline && candidate.phase !== 'error')) +
            batchInlineBytes +
            file.size >
            INLINE_TOTAL_MAX_BYTES
        const localUrl = URL.createObjectURL(file)
        const entry: ComposerAttachmentEntry = {
          fileId,
          name: file.name || 'attachment',
          size: file.size,
          contentType,
          operationId,
          phase: 'uploading',
          localUrl,
          lastModified: file.lastModified,
          inline,
        }
        setEntries((prev) => [...prev.filter((candidate) => candidate.fileId !== fileId), entry])
        if (draftMode) {
          const draft = createDraft(storage, storageKey)
          saveDraft(storage, storageKey, {
            ...draft,
            files: [
              ...draft.files.filter((candidate) => candidate.fileId !== fileId),
              {
                fileId,
                name: entry.name,
                size: entry.size,
                contentType,
                operationId,
                lastModified: file.lastModified,
                inline,
              },
            ],
          })
        }
        if (overInlineTotal) {
          const message = '内联附件总量超出 20 MiB 限制，请取消内联后以材料方式上传'
          updateEntry(fileId, (current) => ({ ...current, phase: 'error', error: message }))
          if (draftMode) {
            const draft = loadDraft(storage, storageKey)
            if (draft) saveDraft(storage, storageKey, withDraftError(draft, fileId, message))
          }
          continue
        }
        if (inline) batchInlineBytes += file.size
        if (file.size > MAX_FILE_BYTES) {
          updateEntry(fileId, (current) => ({ ...current, phase: 'error', error: '文件超出 50 MB 限制' }))
          if (draftMode) {
            const draft = loadDraft(storage, storageKey)
            if (draft) saveDraft(storage, storageKey, withDraftError(draft, fileId, '文件超出 50 MB 限制'))
          }
          continue
        }
        if (legacyInline && file.size > INLINE_ATTACHMENT_MAX_BYTES) {
          const message = '超出内联 20 MiB 限制，请取消内联后以材料方式上传'
          updateEntry(fileId, (current) => ({ ...current, phase: 'error', error: message }))
          if (draftMode) {
            const draft = loadDraft(storage, storageKey)
            if (draft) saveDraft(storage, storageKey, withDraftError(draft, fileId, message))
          }
          continue
        }
        void readFileBytes(file)
          .then((bytes) => {
            bytesRef.current.set(fileId, bytes)
            if (entry.inline) {
              updateEntry(fileId, (current) => ({ ...current, phase: 'received', error: undefined }))
              return
            }
            return runUpload(entry, bytes)
          })
          .catch((cause: unknown) => {
            const message = cause instanceof Error ? cause.message : '文件读取失败'
            updateEntry(fileId, (current) => ({ ...current, phase: 'error', error: message }))
          })
      }
    },
    [draftMode, legacyInline, locked, runUpload, storage, storageKey, updateEntry],
  )

  const restoreDraft = useCallback(() => {
    if (storageKey === '') return
    const draft = loadDraft(storage, storageKey)
    if (!draft) return
    const token = ++scopeTokenRef.current
    probeAbortRef.current?.abort()
    const controller = new AbortController()
    probeAbortRef.current = controller
    const key = storageKey
    setEntries(draft.files.map(restoredToEntry))
    const pending = draft.files.filter((file) => !file.material && !file.inline)
    if (pending.length === 0) return
    void probeRestoredMaterials(probeTarget(draft.createKey), pending, controller.signal).then((results) => {
      if (token !== scopeTokenRef.current || controller.signal.aborted || !mountedRef.current) return
      for (const result of results) adoptProbeResult(key, result)
    })
  }, [adoptProbeResult, probeTarget, storage, storageKey])

  useEffect(() => {
    restoreDraft()
  }, [restoreDraft])

  const removeEntry = useCallback(
    (fileId: string) => {
      const entry = entriesRef.current.find((candidate) => candidate.fileId === fileId)
      if (entry?.localUrl) URL.revokeObjectURL(entry.localUrl)
      bytesRef.current.delete(fileId)
      setEntries((prev) => prev.filter((candidate) => candidate.fileId !== fileId))
      if (draftMode) {
        const draft = loadDraft(storage, storageKey)
        if (draft) saveDraft(storage, storageKey, withoutDraftFile(draft, fileId))
      }
    },
    [draftMode, storage, storageKey],
  )

  const recheckEntry = useCallback(
    async (fileId: string) => {
      setError(null)
      const entry = entriesRef.current.find((candidate) => candidate.fileId === fileId)
      if (!entry || entry.phase === 'received' || !entry.unverified) return
      const draft = loadDraft(storage, storageKey)
      if (!draft) {
        updateEntry(fileId, (current) => ({ ...current, error: '草稿已失效，请移除后重新添加该文件' }))
        return
      }
      const result = await probeMaterialUpload(probeTarget(draft.createKey), {
        fileId,
        operationId: entry.operationId,
      })
      if (!mountedRef.current) return
      adoptProbeResult(storageKey, result)
    },
    [adoptProbeResult, probeTarget, storage, storageKey, updateEntry],
  )

  const retryEntry = useCallback(
    async (fileId: string) => {
      setError(null)
      const entry = entriesRef.current.find((candidate) => candidate.fileId === fileId)
      if (!entry || entry.phase === 'received') return
      const bytes = bytesRef.current.get(fileId)
      if (!bytes) {
        updateEntry(fileId, (current) => ({
          ...current,
          error: '缺少文件内容，请重新选择该文件（已接收的不会重复上传）',
        }))
        return
      }
      if (entry.inline) {
        updateEntry(fileId, (current) => ({ ...current, phase: 'received', error: undefined }))
        return
      }
      await runUpload(entry, bytes)
    },
    [runUpload, updateEntry],
  )

  const onPick = useCallback(
    (event: ChangeEvent<HTMLInputElement>) => {
      addFiles(Array.from(event.currentTarget.files ?? []))
      event.currentTarget.value = ''
    },
    [addFiles],
  )

  const onPaste = useCallback(
    (event: React.ClipboardEvent<HTMLTextAreaElement>) => {
      const pasted = Array.from(event.clipboardData?.files ?? [])
      if (pasted.length === 0) return
      event.preventDefault()
      addFiles(pasted)
    },
    [addFiles],
  )

  const onDrop = useCallback(
    (event: DragEvent<HTMLFormElement>) => {
      event.preventDefault()
      const dropped = Array.from(event.dataTransfer?.files ?? [])
      if (dropped.length > 0) addFiles(dropped)
    },
    [addFiles],
  )

  const haltRecording = useCallback(() => {
    if (!recorderRef.current) return
    setFinalizing(true)
    stopRecording(recorderRef.current)
    recorderRef.current = null
  }, [])

  const startRecording = useCallback(
    async (kind: 'audio' | 'screen') => {
      setError(null)
      if (recorderRef.current || finalizing) {
        haltRecording()
        return
      }
      if (starting) return
      if (!recordingSupported()) {
        setError(
          kind === 'audio' ? '当前浏览器不支持录音，请直接上传音频文件' : '当前浏览器不支持录屏，请直接上传视频文件',
        )
        return
      }
      setStarting(true)
      try {
        const onFile = (file: File | null) => {
          recorderRef.current = null
          setRecording(false)
          setFinalizing(false)
          if (file && mountedRef.current) addFiles([file])
        }
        const recorder = kind === 'audio' ? await startAudioRecording(onFile) : await startScreenRecording(onFile)
        if (!mountedRef.current) {
          stopRecording(recorder)
          return
        }
        recorder.addEventListener('stop', () => setFinalizing(false))
        recorderRef.current = recorder
        setRecording(true)
      } catch {
        recorderRef.current = null
        setRecording(false)
        setError(
          kind === 'audio'
            ? '麦克风权限被拒绝或不可用，请直接上传音频文件'
            : '屏幕录制已取消或不可用，请直接上传视频文件',
        )
      } finally {
        setStarting(false)
      }
    },
    [addFiles, finalizing, haltRecording, starting],
  )

  const toggleAudioRecording = useCallback(() => startRecording('audio'), [startRecording])
  const toggleScreenRecording = useCallback(() => startRecording('screen'), [startRecording])

  const onSubmit = useCallback(
    async (event: FormEvent) => {
      event.preventDefault()
      const captureLive = recording || finalizing || starting
      if (locked || !canSendComposerDraft(text, entriesRef.current, captureLive)) return
      if (recorderRef.current) {
        haltRecording()
        setError('已停止录音或录屏，附件就绪后请重新发送')
        return
      }
      setBusy(true)
      setError(null)
      try {
        const attachments = [
          ...composerAttachments(entriesRef.current),
          ...composerInlineAttachments(entriesRef.current, (fileId) => bytesRef.current.get(fileId)),
        ]
        if (attachments.length === 0 && text.trim() === '') return
        if (inlineOverflowEntries(entriesRef.current, (fileId) => bytesRef.current.get(fileId)).length > 0) {
          setError('内联附件总量超出 20 MiB 限制，请取消内联后以材料方式上传')
          return
        }
        let inputId: string | undefined
        if (draftMode) {
          const draft = createDraft(storage, storageKey)
          if (draft.createKey === '') throw new Error('草稿编号缺失，请刷新页面后重试')
          inputId = draft.createKey
        }
        const sent = await onSend(text, attachments, { inputId, parentMessageId: quote?.messageId })
        if (!sent) return
        for (const entry of entriesRef.current) {
          if (entry.localUrl) URL.revokeObjectURL(entry.localUrl)
        }
        bytesRef.current.clear()
        setEntries([])
        setText('')
        onClearQuote?.()
      } catch (cause) {
        setError(describeFailure(cause))
      } finally {
        setBusy(false)
      }
    },
    [
      draftMode,
      haltRecording,
      locked,
      onClearQuote,
      onSend,
      quote,
      recording,
      finalizing,
      starting,
      storage,
      storageKey,
      text,
    ],
  )

  const captureLive = recording || finalizing || starting
  const sendBlocked = locked || !canSendComposerDraft(text, entries, captureLive)
  const blockedHint = sendBlockedHint(entries, captureLive)

  return (
    <form
      onSubmit={onSubmit}
      onDragOver={(event) => event.preventDefault()}
      onDrop={onDrop}
      className="flex flex-col gap-2 border-t p-2"
    >
      {quote ? (
        <div className="flex flex-wrap items-center gap-2 rounded bg-muted px-2 py-1 text-xs text-muted-foreground">
          <span>{`引用第${quote.version}版`}</span>
          <button type="button" onClick={onClearQuote} className="rounded border border-border px-1.5 py-0.5">
            取消引用
          </button>
        </div>
      ) : null}
      {entries.length > 0 && (
        <ul className="flex flex-col gap-2 text-xs">
          {entries.map((entry) => (
            <li key={entry.fileId} className="flex flex-col gap-1 rounded bg-muted px-2 py-1.5">
              <div className="flex flex-wrap items-center gap-2">
                {entry.localUrl && entry.contentType.startsWith('image/') ? (
                  <img
                    src={entry.localUrl}
                    alt={entry.name}
                    className="h-10 w-10 rounded border border-border object-cover"
                  />
                ) : null}
                <span className="truncate max-w-[12rem]">{entry.name}</span>
                <span className="rounded bg-background px-1.5 py-0.5">
                  {entry.phase === 'uploading'
                    ? '上传中'
                    : entry.phase === 'error'
                      ? '失败'
                      : entry.inline
                        ? '待发送'
                        : '已接收'}
                </span>
                <button
                  type="button"
                  aria-label={`移除 ${entry.name}`}
                  disabled={locked}
                  onClick={() => removeEntry(entry.fileId)}
                  className="rounded border border-border px-1.5 py-0.5"
                >
                  移除
                </button>
                {entry.phase === 'error' ? (
                  <button
                    type="button"
                    aria-label={entry.unverified ? `重新核对 ${entry.name}` : `重试上传 ${entry.name}`}
                    disabled={locked}
                    onClick={() => void (entry.unverified ? recheckEntry(entry.fileId) : retryEntry(entry.fileId))}
                    className="rounded border border-border px-1.5 py-0.5"
                  >
                    {entry.unverified ? '重新核对' : '重试'}
                  </button>
                ) : null}
              </div>
              {entry.phase === 'error' && entry.error ? (
                <p role="alert" className="text-destructive">
                  {entry.error}
                </p>
              ) : null}
            </li>
          ))}
        </ul>
      )}
      <label htmlFor="intake-composer-text" className="sr-only">
        需求描述（可直接粘贴截图）
      </label>
      <textarea
        id="intake-composer-text"
        value={text}
        onChange={(event) => {
          if (!locked) setText(event.target.value)
        }}
        onPaste={onPaste}
        readOnly={locked}
        rows={3}
        placeholder={locked ? '已停用' : '描述需求，可直接粘贴截图、拖入文件，或使用录音/录屏；纯附件也可发送'}
        className="resize-y rounded border bg-transparent p-2 text-sm"
      />
      <div className="flex flex-wrap items-center gap-2">
        <label
          htmlFor="intake-composer-file"
          className="inline-flex cursor-pointer items-center rounded-md border border-border px-2 py-1.5 text-sm text-foreground"
        >
          添加文件
        </label>
        <input
          id="intake-composer-file"
          type="file"
          multiple
          aria-label="添加附件"
          onChange={onPick}
          disabled={locked}
          className="sr-only"
        />
        <label className="inline-flex items-center gap-1 text-sm text-foreground">
          <input
            type="checkbox"
            checked={legacyInline}
            disabled={locked}
            onChange={(event) => setLegacyInline(event.target.checked)}
            aria-label="以内联旧版方式发送小附件"
          />
          小附件内联（≤20MiB）
        </label>
        <Button type="button" variant="outline" size="sm" disabled={locked} onClick={() => void toggleAudioRecording()}>
          {recording ? '停止录音' : '录音'}
        </Button>
        <Button
          type="button"
          variant="outline"
          size="sm"
          disabled={locked}
          onClick={() => void toggleScreenRecording()}
        >
          {recording ? '停止录屏' : '录屏'}
        </Button>
        <Button type="submit" disabled={sendBlocked} size="sm">
          {busy ? '发送中…' : captureLive ? '录音处理中…' : '发送'}
        </Button>
      </div>
      {blockedHint ? <p className="text-xs text-muted-foreground">{blockedHint}</p> : null}
      {error && (
        <p role="alert" className="text-xs text-destructive">
          {error}
        </p>
      )}
    </form>
  )
}

export default IntakeComposer
