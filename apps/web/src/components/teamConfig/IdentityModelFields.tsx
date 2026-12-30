// #1087 model override fields for the 「团队与规范」 identity editor: the
// three optional model-preference scalars of protocol/identity.go's
// IdentityModel — which agent CLI, which model on that CLI, and (collapsed
// under 高级选项) which thinking effort. Empty fields inherit; clearing
// everything reports onChange(null) so the parent keeps the inherited state.
//
// Truthfulness invariants (issue #1087 / shared scope):
//  - The Server validates tokens only at save; there is NO pre-save
//    capability validation endpoint and NO verified CLI/model pair data.
//    This component therefore keeps shape hints (mirroring
//    protocol.ValidIdentityCLI/Model/Effort) and states plainly that the
//    observation data is not a validation pass — it never fakes a
//    validation result. The CLI and model controls are backed by the real
//    #1079 observations (cli_tools, model_catalog) aggregated across online
//    Runners (identityCLIObservation.ts): CLI first, then that CLI's
//    observed models, with the count of online Runners shown. Values that
//    are not currently reported (including an unreported stored config)
//    stay visible, editable and clearable; they are labelled as unreported,
//    never dropped. Absence of a report reads as unknown, known
//    unavailable is labelled separately, and only a CLI with at least one
//    online-runner 'available' observation is presented as available.
//  - The 本项目兜底模型 setting has no API yet (see api/team.ts header);
//    it is the parent's concern and is not rendered here.
//
// Loading /api/status keeps the user's draft: a status failure never blocks
// editing, it only shows a bounded error with a retry.

import { useCallback, useEffect, useState } from 'react'
import { getStatus } from '../../api/team'
import type { IdentityModel } from '../../api/team'
import type { StatusResponse } from '../../api/types'
import {
  validIdentityCLI,
  validIdentityEffort,
  validIdentityModel,
} from './identityModelFields'
import {
  aggregateCLIObservations,
  type CLIObservationAggregate,
} from './identityCLIObservation'

export interface IdentityModelFieldsProps {
  value: IdentityModel | null | undefined
  onChange: (value: IdentityModel | null) => void
  disabled?: boolean
}

interface Draft {
  cli: string
  model: string
  effort: string
}

function toDraft(value: IdentityModel | null | undefined): Draft {
  return {
    cli: value?.cli ?? '',
    model: value?.model ?? '',
    effort: value?.effort ?? '',
  }
}

function shapeIssues(draft: Draft): string[] {
  const issues: string[] = []
  const cli = draft.cli.trim()
  const model = draft.model.trim()
  const effort = draft.effort.trim()
  if (cli !== '' && !validIdentityCLI(cli)) {
    issues.push('CLI 需为小写字母或数字开头、可含 . _ - 的短标识（如 codex / claude / pi）')
  }
  if (model !== '' && !validIdentityModel(model)) {
    issues.push('模型需为模型名或 provider/model 形式，最多一个 /，不含空格')
  }
  if (effort !== '' && !validIdentityEffort(effort)) {
    issues.push('effort 需为小写字母开头的单词（如 high / minimal）')
  }
  return issues
}

export default function IdentityModelFields({
  value,
  onChange,
  disabled = false,
}: IdentityModelFieldsProps) {
  const [draft, setDraft] = useState<Draft>(() => toDraft(value))
  const [status, setStatus] = useState<StatusResponse | null>(null)
  const [statusError, setStatusError] = useState<string | null>(null)

  // Re-sync the local draft when the parent swaps in a different stored
  // value (issue switch, saved reload). Unsaved local edits are replaced —
  // the parent is the single source of truth for the current value.
  useEffect(() => {
    setDraft(toDraft(value))
  }, [value])

  const loadStatus = useCallback(() => {
    let cancelled = false
    setStatusError(null)
    getStatus()
      .then((res) => {
        if (!cancelled) setStatus(res)
      })
      .catch(() => {
        if (!cancelled) {
          setStatus(null)
          setStatusError('无法读取 Runner 能力状态（加载失败），CLI/模型观测不可用。')
        }
      })
    return () => {
      cancelled = true
    }
  }, [])

  useEffect(() => loadStatus(), [loadStatus])

  const emit = (next: Draft) => {
    setDraft(next)
    const cli = next.cli.trim()
    const model = next.model.trim()
    const effort = next.effort.trim()
    if (cli === '' && model === '' && effort === '') onChange(null)
    else onChange({ cli: cli || undefined, model: model || undefined, effort: effort || undefined })
  }

  const issues = shapeIssues(draft)
  const observed: CLIObservationAggregate | null = status
    ? aggregateCLIObservations(status.runners)
    : null
  const observedCLINames = new Set(observed?.clis.map((c) => c.id) ?? [])
  const draftCatalogEntry =
    observed && draft.cli.trim() !== ''
      ? observed.catalog.find((c) => c.cli === draft.cli.trim())
      : undefined
  const catalogHasModels =
    draftCatalogEntry !== undefined && draftCatalogEntry.models.length > 0

  const inputClass =
    'w-full rounded border border-line bg-surface px-2 py-1 text-sm text-ink disabled:opacity-50'

  const cliField =
    observed !== null && observed.cliObserved ? (
      <label className="block">
        <span className="mb-0.5 block text-xs text-inkMuted">CLI（在线 Runner 观测）</span>
        <select
          data-testid="model-cli-select"
          className={inputClass}
          value={draft.cli}
          disabled={disabled}
          onChange={(e) => emit({ ...draft, cli: e.target.value })}
        >
          <option value="">留空继承</option>
          {draft.cli.trim() !== '' && !observedCLINames.has(draft.cli.trim()) && (
            <option value={draft.cli}>{draft.cli}（未在观测中上报）</option>
          )}
          {observed.clis.map((c) => {
            const knownUnavailable = c.available === 0 && c.unavailable > 0
            const label =
              c.available > 0
                ? `${c.id}（${c.available} 在线可用）`
                : knownUnavailable
                  ? `${c.id}（已知不可用）`
                  : `${c.id}（未知）`
            return (
              <option key={c.id} value={c.id} disabled={knownUnavailable && c.id !== draft.cli}>
                {label}
              </option>
            )
          })}
        </select>
      </label>
    ) : (
      <label className="block">
        <span className="mb-0.5 block text-xs text-inkMuted">CLI</span>
        <input
          className={inputClass}
          value={draft.cli}
          disabled={disabled}
          placeholder="如 codex / claude / pi"
          onChange={(e) => emit({ ...draft, cli: e.target.value })}
        />
      </label>
    )

  const modelField =
    observed !== null && observed.catalogObserved && catalogHasModels ? (
      <label className="block">
        <span className="mb-0.5 block text-xs text-inkMuted">模型（{draft.cli.trim()} 观测目录）</span>
        <select
          data-testid="model-model-select"
          className={inputClass}
          value={draft.model}
          disabled={disabled}
          onChange={(e) => emit({ ...draft, model: e.target.value })}
        >
          <option value="">留空继承</option>
          {draft.model.trim() !== '' && !draftCatalogEntry!.models.includes(draft.model.trim()) && (
            <option value={draft.model}>{draft.model}（未在观测目录中）</option>
          )}
          {draftCatalogEntry!.models.map((m) => (
            <option key={m} value={m}>
              {m}
            </option>
          ))}
        </select>
      </label>
    ) : (
      <label className="block">
        <span className="mb-0.5 block text-xs text-inkMuted">模型</span>
        <input
          className={inputClass}
          value={draft.model}
          disabled={disabled}
          placeholder="如 glm-5.3 或 provider/model"
          onChange={(e) => emit({ ...draft, model: e.target.value })}
        />
      </label>
    )

  return (
    <div data-testid="identity-model-fields" className="rounded-md bg-surface p-2">
      <div className="mb-1 text-xs font-medium text-inkMuted">模型覆盖（留空则继承）</div>
      <div className="grid grid-cols-1 gap-2 sm:grid-cols-2">
        {cliField}
        {modelField}
      </div>

      {observed !== null && observed.catalogObserved && draft.cli.trim() !== '' && !catalogHasModels && (
        <p data-testid="model-catalog-missing" className="mt-1 text-xs text-inkMuted">
          {draft.cli.trim()} 未上报模型目录或目录为空：可用性未知，可保留手填值。
        </p>
      )}

      <details className="mt-2">
        <summary className="cursor-pointer text-xs text-inkMuted">高级选项</summary>
        <label className="mt-2 block">
          <span className="mb-0.5 block text-xs text-inkMuted">effort（思考强度，留空继承）</span>
          <input
            className={inputClass}
            value={draft.effort}
            disabled={disabled}
            placeholder="如 high / minimal"
            onChange={(e) => emit({ ...draft, effort: e.target.value })}
          />
        </label>
      </details>

      {issues.length > 0 && !disabled && (
        <ul data-testid="model-shape-issues" className="mt-2 text-xs text-red-600">
          {issues.map((issue) => (
            <li key={issue}>格式不通过（保存将被 Server 拒绝）：{issue}</li>
          ))}
        </ul>
      )}

      <div data-testid="model-availability" className="mt-2 text-xs text-inkMuted">
        {statusError !== null ? (
          <span>
            {statusError}{' '}
            <button
              type="button"
              className="underline disabled:opacity-50"
              disabled={disabled}
              onClick={() => loadStatus()}
            >
              重试
            </button>
          </span>
        ) : observed === null ? null : !observed.cliObserved && !observed.catalogObserved ? (
          <span>在线 Runner 未上报 CLI 与模型观测（旧版 Runner 或 Server），可用性未知。</span>
        ) : (
          <span>
            在线 Runner {observed.onlineRunners} 台。CLI 观测：
            {observed.cliObserved
              ? observed.clis
                  .map(
                    (c) =>
                      `${c.id} ${c.available} 在线可用 / ${c.unavailable} 不可用 / ${c.unknown} 未知`,
                  )
                  .join('；')
              : '未上报'}
            。模型目录：
            {observed.catalogObserved && observed.catalog.length > 0
              ? observed.catalog.map((c) => `${c.cli} ${c.models.length} 个模型`).join('；')
              : '未上报'}
            。以上为在线观测，不构成保存前能力校验。
          </span>
        )}
      </div>
    </div>
  )
}
