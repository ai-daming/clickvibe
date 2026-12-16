'use client'

import { useState } from 'react'
import { Button } from '@/components/ui/button'
import { redactSecrets, toSingleLine } from '@/lib/api-error'
import { type MaterialSummary, materialContentUrl, type Run, type Session } from './intake-api'
import { describeMaterialState } from './intake-materials'
import {
  MaterialPreviewModal,
  type MaterialPreviewTarget,
  materialKind,
  previewFailureMessage,
} from './material-preview'

const ACTION_LABELS: Record<string, string> = {
  confirm: '确认并实施',
  approve_issue_edit: '确认正文修改',
  pause: '暂停',
  cancel: '取消',
  resume: '恢复',
  reuse: '复用',
  new: '新建',
}

const TERMINAL = new Set(['completed', 'cancelled'])

const STATUS_LABELS: Record<string, string> = {
  collecting: '收集信息中',
  processing: '处理中',
  awaiting_confirmation: '等待确认',
  awaiting_duplicate: '等待选择沿用或新建',
  awaiting_preflight: '等待预检',
  paused: '已暂停',
  completed: '已建单',
  cancelled: '已取消',
  retrying: '自动重试中，无需操作',
  write_unknown: '写入结果待管理员核对',
}

const SPEC_STATUS_LABELS: Record<string, string> = {
  pending: '待处理',
  analyzing: '规格分析中',
  question: '等待补充',
  blocked: '规格受阻',
  satisfied: '可能已满足，待核对',
  ready: '规格就绪',
  admitted: '已进入实施',
}

const ROLE_LABELS: Record<string, string> = {
  original: '原件',
  derived: '派生件',
  artifact: '展示稿',
}

const DELIVERY_LABELS: Record<string, string> = {
  delivered: '已交付',
  failed: '交付失败',
  pending: '待交付',
  unknown: '交付未知',
}

function deliveryChipText(attachment: { delivery_state?: string; delivered_message_id?: string }): string | null {
  const state = attachment.delivery_state
  if (!state) return null
  const label = DELIVERY_LABELS[state]
  if (!label) return null
  return label
}

function statusText(status: string): string {
  if (Object.hasOwn(STATUS_LABELS, status)) return STATUS_LABELS[status] ?? status
  return `状态：${status}`
}

function specStatusText(status: string | undefined): string | null {
  if (!status) return null
  if (Object.hasOwn(SPEC_STATUS_LABELS, status)) return SPEC_STATUS_LABELS[status] ?? status
  return `规格状态：${status}`
}

const RUN_PHASE_LABELS: Record<string, string> = {
  clarification: 'Lead 对话',
  summary: '建单摘要',
  dedupe: '查重核对',
}

const RUN_STATUS_LABELS: Record<string, string> = {
  running: '进行中',
  ok: '完成',
  failed: '失败',
  interrupted: '已中断',
}

function runLine(run: Run): string {
  const phase = RUN_PHASE_LABELS[run.phase] ?? run.phase
  const status = RUN_STATUS_LABELS[run.status] ?? run.status
  const parts = [`${phase} ${status}`]
  const tool = [run.backend, run.provider].filter(Boolean).join('/')
  if (tool) parts.push(tool)
  if (run.model && run.actual_model && run.actual_model !== run.model) {
    parts.push(`配置 ${run.model}`, `实际 ${run.actual_model}`)
  } else if (run.model && !run.actual_model) {
    parts.push(`配置 ${run.model}`, '实际 未报告')
  } else if (run.actual_model) {
    parts.push(`实际 ${run.actual_model}`)
  }
  parts.push(`输入 Token ${run.tokens_in ?? '未报告'}`, `输出 Token ${run.tokens_out ?? '未报告'}`)
  if (run.started_at && run.finished_at && run.finished_at >= run.started_at) {
    parts.push(`${Math.round((run.finished_at - run.started_at) / 1000)}s`)
  }
  if (run.cause) parts.push(redactSecrets(toSingleLine(run.cause)).slice(0, 300))
  return parts.join(' · ')
}

function safeIssueUrl(raw: unknown): string | null {
  if (typeof raw !== 'string') return null
  let url: URL
  try {
    url = new URL(raw)
  } catch {
    return null
  }
  if (url.protocol !== 'https:') return null
  if (url.username || url.password) return null
  if (url.host !== 'github.com') return null
  const parts = url.pathname.split('/').filter(Boolean)
  if (parts.length !== 4 || parts[2] !== 'issues') return null
  if (!/^\d+$/.test(parts[3] ?? '')) return null
  return url.toString()
}

function attachmentStateChip(material: MaterialSummary | undefined) {
  if (!material) return null
  if (material.state === 'received' || material.state === 'ready') return null
  const state = material.state ?? 'received'
  return (
    <span className="rounded bg-muted px-1.5 py-0.5 text-xs text-muted-foreground">{describeMaterialState(state)}</span>
  )
}

export interface IntakeActionOptions {
  createOnly?: boolean
  publishMaterialIds?: string[]
}

export function IntakeConversation({
  session,
  disabled,
  materials,
  onAction,
  onQuote,
  onCorrect,
  onSelect,
}: {
  session: Session
  disabled: boolean
  materials: Record<string, MaterialSummary>
  onAction: (kind: string, options?: IntakeActionOptions) => void
  onQuote: (messageId: string) => void
  onCorrect: (messageId: string) => void
  onSelect: (messageId: string) => void
}) {
  const [preview, setPreview] = useState<MaterialPreviewTarget | null>(null)
  const [brokenMedia, setBrokenMedia] = useState<string[]>([])
  const [publication, setPublication] = useState<{ key: string; ids: string[] }>()
  const key = `${session.id}:${session.revision}`
  const publishMaterialIds = publication?.key === key ? publication.ids : []
  const messages = Array.isArray(session.messages) ? session.messages : []
  const actions = (Array.isArray(session.actions) ? session.actions : []).filter((a: string) =>
    Object.hasOwn(ACTION_LABELS, a),
  )
  const issueUrl = safeIssueUrl(session.issue_url)
  const errorText = session.error ? redactSecrets(toSingleLine(String(session.error))).slice(0, 300) : null
  const linked = !session.spec_enabled && (session.spec_status === 'pending' || session.spec_status === 'admitted')
  const specSummary = linked ? undefined : session.spec_summary
  const specStatus =
    linked && session.spec_status === 'pending'
      ? session.unanalyzed_inputs
        ? 'Lead 正在处理补充'
        : session.create_only
          ? null
          : '等待准入和依赖核对'
      : specStatusText(session.spec_status)
  const terminal = TERMINAL.has(session.status)
  const actionDisabled = (a: string) => disabled || (terminal && a !== 'approve_issue_edit')
  const versionOf = (messageId: string | undefined) => {
    if (!messageId) return null
    const index = messages.findIndex((m) => m.id === messageId)
    if (index < 0) return null
    return messages[index]?.version ?? messages[index]?.sequence ?? index + 1
  }

  const openPreview = (attachment: { id?: string; name: string; content_type?: string }) => {
    if (!attachment.id || preview) return
    setPreview({
      sessionId: session.id,
      materialId: attachment.id,
      name: attachment.name,
      contentType: attachment.content_type,
    })
  }

  const markBrokenMedia = (key: string) => {
    setBrokenMedia((prev) => (prev.includes(key) ? prev : [...prev, key]))
  }

  return (
    <div className="flex flex-col gap-3 rounded-md border border-border bg-background p-3">
      <div role="status" className="text-sm font-medium text-foreground">
        {statusText(session.status)}
      </div>

      {session.create_only ? (
        <p className="rounded border border-border bg-muted px-2 py-1 text-xs text-muted-foreground">
          本会话只建单，不进入实施
        </p>
      ) : null}

      {specStatus || specSummary || session.spec_question ? (
        <div className="flex flex-col gap-1 rounded border border-border bg-muted p-2 text-sm">
          {specStatus ? <p className="text-xs font-medium text-foreground">{specStatus}</p> : null}
          {specSummary ? (
            <div className="text-xs text-muted-foreground">
              <p className="font-medium text-foreground">规格摘要</p>
              <p className="whitespace-pre-wrap break-words">{String(specSummary)}</p>
            </div>
          ) : null}
          {session.spec_question ? (
            <div className="text-xs text-muted-foreground">
              <p className="font-medium text-foreground">需要你补充</p>
              <p className="whitespace-pre-wrap break-words">{String(session.spec_question)}</p>
              <p className="mt-1">请直接在下方输入框补充</p>
            </div>
          ) : null}
        </div>
      ) : null}

      {errorText ? (
        <div role="alert" className="rounded border border-border bg-muted p-2 text-xs break-all text-muted-foreground">
          {errorText}
        </div>
      ) : null}

      <div className="flex flex-col gap-2">
        {messages.map((m, index) => {
          const quotedVersion = versionOf(m.parent_message_id)
          const correctedVersion = versionOf(m.replaces_message_id)
          const decisions =
            m.decisions ??
            (session.decisions ?? []).filter(
              (entry) => entry.kind === 'decision' && entry.basis === m.id && entry.source_id && !entry.revoked_by,
            )
          return (
            <div key={m.id ?? index} className="rounded border border-border bg-muted p-2">
              <div className="flex flex-wrap items-center gap-2 text-xs text-muted-foreground">
                <span>{m.role === 'user' ? '你' : 'Lead'}</span>
                <span>{`第${m.version ?? m.sequence ?? index + 1}版`}</span>
                {quotedVersion ? (
                  <span className="rounded bg-background px-1.5 py-0.5">{`引用第${quotedVersion}版`}</span>
                ) : null}
                {correctedVersion ? (
                  <span className="rounded bg-background px-1.5 py-0.5">{`更正第${correctedVersion}版`}</span>
                ) : null}
                <button
                  type="button"
                  aria-label="引用此版本"
                  data-message-id={m.id}
                  disabled={disabled}
                  onClick={() => m.id && onQuote(m.id)}
                  className="rounded border border-border px-1.5 py-0.5 text-xs text-foreground disabled:opacity-50"
                >
                  引用此版
                </button>
                {m.role === 'user' ? (
                  <button
                    type="button"
                    aria-label="更正此版本"
                    data-correct-id={m.id}
                    disabled={disabled}
                    onClick={() => m.id && onCorrect(m.id)}
                    className="rounded border border-border px-1.5 py-0.5 text-xs text-foreground disabled:opacity-50"
                  >
                    更正
                  </button>
                ) : (
                  <button
                    type="button"
                    aria-label="选择此版本"
                    data-select-id={m.id}
                    disabled={disabled}
                    onClick={() => m.id && onSelect(m.id)}
                    className="rounded border border-border px-1.5 py-0.5 text-xs text-foreground disabled:opacity-50"
                  >
                    选择
                  </button>
                )}
              </div>
              <div className="whitespace-pre-wrap break-words text-sm text-foreground">{String(m.text ?? '')}</div>
              {decisions.length > 0 ? (
                <ul className="mt-1 flex flex-wrap gap-1 text-xs text-muted-foreground">
                  {decisions.map((d, i) => (
                    <li key={`${m.id}:decision:${i}:${d.subject}`} className="rounded bg-background px-1.5 py-0.5">
                      {`选择第${d.version ?? versionOf(d.source_id)}版 · ${String(d.subject ?? '')}`}
                    </li>
                  ))}
                </ul>
              ) : null}
              {Array.isArray(m.attachments) && m.attachments.length > 0 ? (
                <ul className="mt-2 flex flex-col gap-2">
                  {m.attachments.map((attachment, j) => {
                    const materialId = attachment.id
                    const summary = materialId ? materials[materialId] : undefined
                    const a = {
                      ...attachment,
                      name: summary?.name || attachment.name,
                      content_type: summary?.content_type || attachment.content_type || '',
                    }
                    const kind = materialKind(a.content_type)
                    const contentUrl = a.id ? materialContentUrl(session.id, a.id) : null
                    const roleLabel = summary?.role ? ROLE_LABELS[summary.role] : undefined
                    const deliveryText = deliveryChipText(a)
                    const mediaKey = a.id ?? `${a.name}:${j}`
                    const mediaBroken = brokenMedia.includes(mediaKey)
                    return (
                      <li key={mediaKey} className="flex flex-col gap-1">
                        <div className="flex flex-wrap items-center gap-2 text-xs text-muted-foreground">
                          <span className="truncate max-w-full">{String(a.name ?? '')}</span>
                          {roleLabel ? <span className="rounded bg-background px-1.5 py-0.5">{roleLabel}</span> : null}
                          {deliveryText ? (
                            <span title={a.delivered_message_id} className="rounded bg-background px-1.5 py-0.5">
                              {deliveryText}
                            </span>
                          ) : null}
                          {attachmentStateChip(summary)}
                        </div>
                        {actions.includes('confirm') &&
                        m.role === 'user' &&
                        materialId &&
                        summary?.role === 'original' &&
                        /\.(png|jpe?g|gif)$/i.test(a.name) &&
                        kind === 'image' ? (
                          <label className="flex items-center gap-2 text-xs">
                            <input
                              type="checkbox"
                              aria-label={`允许将${a.name}发布到 GitHub`}
                              checked={publishMaterialIds.includes(materialId)}
                              disabled={
                                actionDisabled('confirm') ||
                                (publishMaterialIds.length >= 8 && !publishMaterialIds.includes(materialId))
                              }
                              onChange={(event) =>
                                setPublication({
                                  key,
                                  ids: event.target.checked
                                    ? [...publishMaterialIds, materialId]
                                    : publishMaterialIds.filter((id) => id !== materialId),
                                })
                              }
                            />
                            随 Issue 发布到 GitHub（仓库读者可见）
                          </label>
                        ) : null}
                        {contentUrl && kind === 'image' ? (
                          <img
                            src={contentUrl}
                            alt={String(a.name ?? '')}
                            onError={() => markBrokenMedia(mediaKey)}
                            className="max-h-48 w-auto max-w-full rounded border border-border object-contain"
                          />
                        ) : null}
                        {contentUrl && kind === 'audio' ? (
                          <audio
                            controls
                            src={contentUrl}
                            onError={() => markBrokenMedia(mediaKey)}
                            className="w-full"
                            aria-label={`回听 ${String(a.name ?? '')}`}
                          >
                            <track kind="captions" />
                          </audio>
                        ) : null}
                        {contentUrl && kind === 'video' ? (
                          <video
                            controls
                            src={contentUrl}
                            onError={() => markBrokenMedia(mediaKey)}
                            className="max-h-64 w-full rounded border border-border"
                          >
                            <track kind="captions" />
                          </video>
                        ) : null}
                        {mediaBroken ? (
                          <p role="alert" className="text-xs text-destructive">
                            {previewFailureMessage(null, true)}
                          </p>
                        ) : null}
                        {contentUrl && kind === 'file' ? (
                          <p className="text-xs text-muted-foreground">该格式暂不支持在线查看，请下载原文件</p>
                        ) : null}
                        {contentUrl ? (
                          <div className="flex flex-wrap gap-2">
                            {kind === 'image' ? (
                              <Button
                                variant="outline"
                                size="sm"
                                aria-label="放大查看原图"
                                onClick={() => openPreview(a)}
                              >
                                放大查看原图
                              </Button>
                            ) : null}
                            {kind === 'html' ? (
                              <Button variant="outline" size="sm" onClick={() => openPreview(a)}>
                                隔离打开可点击预览
                              </Button>
                            ) : null}
                            {kind === 'markdown' ? (
                              <Button variant="outline" size="sm" onClick={() => openPreview(a)}>
                                查看 Markdown
                              </Button>
                            ) : null}
                            <a
                              href={contentUrl}
                              download={String(a.name ?? 'material')}
                              className="inline-flex items-center rounded-md border border-border px-2 py-1 text-sm text-primary"
                            >
                              下载原文件
                            </a>
                          </div>
                        ) : (
                          <p className="text-xs text-muted-foreground">
                            {kind === 'file'
                              ? '该格式暂不支持在线查看，且缺少材料标识，无法下载'
                              : '旧会话附件缺少材料标识，无法在线查看或下载'}
                          </p>
                        )}
                      </li>
                    )
                  })}
                </ul>
              ) : null}
            </div>
          )
        })}
      </div>

      {issueUrl ? (
        <a
          href={issueUrl}
          target="_blank"
          rel="noreferrer"
          title={session.issue_key ?? undefined}
          className="text-sm underline text-foreground"
        >
          查看 Issue
        </a>
      ) : null}

      {Array.isArray(session.runs) && session.runs.length > 0 ? (
        <ul className="flex flex-col gap-1 rounded border border-border bg-muted p-2">
          {session.runs.map((run, i) => (
            <li key={`${run.phase}:${run.started_at ?? i}`} className="text-xs break-all text-muted-foreground">
              {runLine(run)}
            </li>
          ))}
        </ul>
      ) : null}

      {actions.length > 0 ? (
        <div className="flex flex-wrap gap-2">
          {actions.map((a) =>
            a === 'confirm' ? (
              <div key={a} className="flex flex-wrap gap-2">
                <Button
                  disabled={actionDisabled(a)}
                  data-action-kind={a}
                  onClick={() => onAction(a, { publishMaterialIds })}
                >
                  {ACTION_LABELS[a]}
                </Button>
                <Button
                  variant="outline"
                  disabled={actionDisabled(a)}
                  data-action-kind={a}
                  onClick={() => onAction(a, { createOnly: true, publishMaterialIds })}
                >
                  只建单
                </Button>
              </div>
            ) : (
              <Button
                key={a}
                variant={a === 'approve_issue_edit' ? 'default' : 'outline'}
                disabled={actionDisabled(a)}
                data-action-kind={a}
                onClick={() => onAction(a)}
              >
                {ACTION_LABELS[a]}
              </Button>
            ),
          )}
        </div>
      ) : null}

      {preview ? <MaterialPreviewModal target={preview} onClose={() => setPreview(null)} /> : null}
    </div>
  )
}

export default IntakeConversation
