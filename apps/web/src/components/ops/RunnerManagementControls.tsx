import { useEffect, useRef, useState } from 'react'
import type { IdentityModelView } from '../../api/types'
import {
  formatModelSpec,
  listCLIChoices,
  listModelChoices,
  type Feedback,
} from './runnerManagementModel'
import type { RuntimeRunner } from './runtimeModel'

// Issue #1088: shared management controls — feedback box and the two-step
// CLI -> model selector used by global fallback and each Runner default.
// Options carry the online-capable Runner count; the saved value is rendered
// independently from the unsaved draft so a failed save never overwrites
// valid configuration on screen.

export const inputCls =
  'min-w-0 rounded-lg border border-line bg-surfaceRaised px-2 py-1.5 text-sm text-ink disabled:opacity-60'
export const btnCls =
  'cursor-pointer rounded-lg border border-line px-2.5 py-1.5 text-sm hover:bg-surface disabled:cursor-not-allowed disabled:opacity-60'

export function FeedbackBox({
  feedback,
  testId,
}: {
  feedback: Feedback | null
  testId: string
}) {
  if (!feedback) return null
  const cls =
    feedback.tone === 'ok'
      ? 'border-ok/40 bg-ok/10 text-ink'
      : feedback.tone === 'warn'
        ? 'border-line bg-surfaceRaised text-ink'
        : 'border-danger/40 bg-danger/10 text-danger'
  return (
    <div
      role={feedback.tone === 'off' ? 'alert' : 'status'}
      data-testid={testId}
      className={`space-y-1 rounded-lg border px-3 py-2 text-xs ${cls}`}
    >
      <p className="break-words leading-5">{feedback.text}</p>
      {feedback.issues && feedback.issues.length > 0 && (
        <ul className="list-disc space-y-1 pl-5 [overflow-wrap:anywhere]">
          {feedback.issues.map((issue, index) => (
            <li key={`${issue.runner}-${index}`}>
              Runner <span className="font-mono">{issue.runner}</span>（{issue.state}）：{issue.reason}
            </li>
          ))}
        </ul>
      )}
    </div>
  )
}

export function ModelEditor({
  testPrefix,
  saved,
  runners,
  disabled,
  saving,
  allowClear,
  onSave,
  onClear,
}: {
  testPrefix: string
  saved: IdentityModelView | null
  runners: RuntimeRunner[]
  disabled: boolean
  saving: boolean
  allowClear: boolean
  onSave: (model: IdentityModelView) => Promise<boolean>
  onClear: () => Promise<boolean>
}) {
  const savedKey = `${saved?.cli ?? ''}\u0000${saved?.model ?? ''}\u0000${saved?.effort ?? ''}`
  const [draft, setDraft] = useState(() => ({
    cli: saved?.cli ?? '',
    model: saved?.model ?? '',
  }))
  const dirty = useRef(false)

  useEffect(() => {
    if (!dirty.current) {
      setDraft({ cli: saved?.cli ?? '', model: saved?.model ?? '' })
    }
    // savedKey captures the saved value fields that seed the draft.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [savedKey])

  const cliChoices = listCLIChoices(runners, draft.cli || saved?.cli || undefined)
  const modelChoices = listModelChoices(runners, draft.cli, draft.model || undefined)
  const canSave = !disabled && !saving && Boolean(draft.cli && draft.model)
  const hasSaved = saved !== null && (Boolean(saved.cli) || Boolean(saved.model))

  async function save() {
    if (!canSave) return
    const ok = await onSave({ cli: draft.cli, model: draft.model })
    if (ok) dirty.current = false
  }

  async function clear() {
    const ok = await onClear()
    if (ok) {
      dirty.current = false
      setDraft({ cli: '', model: '' })
    }
  }

  return (
    <div className="space-y-2" data-testid={`${testPrefix}-editor`}>
      <div className="flex flex-wrap items-center gap-2 text-xs">
        <span className="text-inkMuted">已保存：</span>
        <span data-testid={`${testPrefix}-saved`} className="font-medium break-words">
          {saved === null ? '未设置' : formatModelSpec(saved)}
        </span>
      </div>
      <div className="flex flex-wrap items-center gap-1.5 text-xs">
        <label className="flex min-w-0 flex-wrap items-center gap-1">
          <span className="text-inkMuted">CLI</span>
          <select
            aria-label={`${testPrefix} Agent CLI`}
            data-testid={`${testPrefix}-cli`}
            value={draft.cli}
            disabled={disabled || saving}
            onChange={(event) => {
              dirty.current = true
              setDraft({ cli: event.target.value, model: '' })
            }}
            className={inputCls}
          >
            <option value="">请选择 Agent CLI</option>
            {cliChoices.map((choice) => (
              <option key={choice.value} value={choice.value}>
                {choice.label}
              </option>
            ))}
          </select>
        </label>
        <span aria-hidden="true">→</span>
        <label className="flex min-w-0 flex-wrap items-center gap-1">
          <span className="text-inkMuted">模型</span>
          <select
            aria-label={`${testPrefix} 模型`}
            data-testid={`${testPrefix}-model`}
            value={draft.model}
            disabled={disabled || saving || !draft.cli}
            onChange={(event) => {
              dirty.current = true
              setDraft((current) => ({ ...current, model: event.target.value }))
            }}
            className={inputCls}
          >
            <option value="">
              {draft.cli
                ? modelChoices.length
                  ? '请选择模型'
                  : '该 CLI 尚未探测到模型'
                : '请先选择 CLI'}
            </option>
            {modelChoices.map((choice) => (
              <option key={choice.value} value={choice.value}>
                {choice.label}
              </option>
            ))}
          </select>
        </label>
        <button
          type="button"
          data-testid={`${testPrefix}-save`}
          disabled={!canSave}
          onClick={() => void save()}
          className={btnCls}
        >
          {saving ? '保存中…' : '保存'}
        </button>
        {allowClear && hasSaved && (
          <button
            type="button"
            data-testid={`${testPrefix}-clear`}
            disabled={disabled || saving}
            onClick={() => void clear()}
            className={btnCls}
          >
            清除
          </button>
        )}
      </div>
      {draft.cli && modelChoices.length === 0 && (
        <p className="text-xs text-inkMuted">
          该 CLI 在当前在线 Runner 的模型清单中尚无可用模型，无法保存；可先补充 AI CLI 路径并重测。
        </p>
      )}
    </div>
  )
}
