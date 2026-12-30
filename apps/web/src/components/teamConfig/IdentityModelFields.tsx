// #1087 model override fields for the 「团队与规范」 identity editor: the
// three optional model-preference scalars of protocol/identity.go's
// IdentityModel — which agent CLI, which model on that CLI, and (collapsed
// under 高级选项) which thinking effort. Empty fields inherit; clearing
// everything reports onChange(null) so the parent keeps the inherited state.
//
// Truthfulness invariants (issue #1087 / shared scope):
//  - The Server validates tokens only at save; there is NO pre-save
//    capability validation endpoint and NO verified CLI/model pair data.
//    This component therefore offers free-form fields with shape hints
//    (mirroring protocol.ValidIdentityCLI/Model/Effort) and states plainly
//    that capability validation cannot run — it never fakes a validation
//    pass or a pair-verified picker. Linked CLI→model selects and Runner
//    counts are left out for the same reason: /api/status model_logins is
//    provider-level login state, not pair availability, and is surfaced
//    read-only and labelled as such.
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
  aggregateProviderLogins,
  validIdentityCLI,
  validIdentityEffort,
  validIdentityModel,
  type ProviderLoginAggregate,
} from './identityModelFields'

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
          setStatusError('无法读取 Runner 能力状态（加载失败），登录观测不可用。')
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
  const aggregate: ProviderLoginAggregate | null = status
    ? aggregateProviderLogins(status.runners)
    : null

  const inputClass =
    'w-full rounded border border-line bg-surface px-2 py-1 text-sm text-ink disabled:opacity-50'

  return (
    <div data-testid="identity-model-fields" className="rounded-md bg-surface p-2">
      <div className="mb-1 text-xs font-medium text-inkMuted">模型覆盖（留空则继承）</div>
      <div className="grid grid-cols-1 gap-2 sm:grid-cols-2">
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
      </div>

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
        ) : aggregate === null ? null : !aggregate.observed ? (
          <span>
            在线 Runner 未上报模型登录观测（旧版 Runner 或 Server），登录可用性未知。
          </span>
        ) : (
          <span>
            在线 Runner 模型登录观测（provider 级，仅登录状态，不代表具体 CLI/模型组合可用）：
            {aggregate.providers
              .map(
                (p) =>
                  `${p.id} ${p.ready} 在线 / ${p.unavailable} 不可用 / ${p.unknown} 未知`,
              )
              .join('；')}
            。当前没有保存前的 CLI/模型能力校验接口，无法验证此覆盖组合的真实可用性。
          </span>
        )}
      </div>
    </div>
  )
}
