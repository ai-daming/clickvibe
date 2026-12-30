// #1087 project-scope 「本项目兜底模型」 panel. Reads the current tier from
// the project view (GET /api/projects/{project}/identities echoes its
// `default`, apps/internal/server/identity_ops.go) and writes/clears through
// the real #1082 management routes:
//
//	PUT    /api/models/config/project/{project}  {"model": {...}}
//	DELETE /api/models/config/project/{project}
//
// The Server runs its config-time capability gate before persisting and
// answers 422 with {error, runners} on refusal; those diagnostics are shown
// prominently and the per-project draft stays intact. Retry re-submits the
// latest draft (including switching a failed save to DELETE when all fields
// were cleared). Per-project drafts/failures survive scope switches; an
// in-flight write locks edits and notifies the parent so scope switching is
// disabled until it settles. The CLI → model picker and online Runner
// observations are reused from IdentityModelFields.

import { useEffect, useRef, useState } from 'react'
import { ApiError } from '../../api/client'
import type { CapabilityFailure } from '../../api/capabilityFailure'
import {
  clearProjectDefaultModel,
  setProjectDefaultModel,
  type IdentityModel,
  type ModelsConfigResult,
} from '../../api/team'
import CapabilityFailureNotice from './CapabilityFailureNotice'
import IdentityModelFields from './IdentityModelFields'

export interface ProjectFallbackModelProps {
  /** Current project scope, or null while the global scope is selected. */
  project: string | null
  /** True once the project view read has resolved (stored is authoritative). */
  loaded: boolean
  /** The stored project fallback tier from the project view, null = unset. */
  stored: IdentityModel | null
  /** Project view read failure (its retry lives beside the shared project read). */
  loadError: string | null
  /** Reports an accepted write so the parent's project view stays current. */
  onCommitted: (project: string, model: IdentityModel | null) => void
  /** Notifies the parent while a write is in flight (locks scope switching). */
  onBusyChange?: (busy: boolean) => void
  /** Disabled by a concurrent sibling operation (identity save). */
  disabled?: boolean
}

type FailureAction = 'save' | 'clear'

interface Failure {
  action: FailureAction
  error: Error
  capability?: CapabilityFailure
}

export function normalizeModelInput(model: IdentityModel | null | undefined): IdentityModel | null {
  if (!model) return null
  const cli = (model.cli ?? '').trim()
  const name = (model.model ?? '').trim()
  const effort = (model.effort ?? '').trim()
  if (cli === '' && name === '' && effort === '') return null
  const out: IdentityModel = {}
  if (cli !== '') out.cli = cli
  if (name !== '') out.model = name
  if (effort !== '') out.effort = effort
  return out
}

export function sameProjectModel(
  a: IdentityModel | null | undefined,
  b: IdentityModel | null | undefined,
): boolean {
  return JSON.stringify(normalizeModelInput(a)) === JSON.stringify(normalizeModelInput(b))
}

function removeKey<T>(record: Record<string, T>, key: string): Record<string, T> {
  if (!Object.prototype.hasOwnProperty.call(record, key)) return record
  const next = { ...record }
  delete next[key]
  return next
}

export default function ProjectFallbackModel({
  project,
  loaded,
  stored,
  loadError,
  onCommitted,
  onBusyChange,
  disabled = false,
}: ProjectFallbackModelProps) {
  // Drafts and failures are keyed by project so switching scopes (or the
  // component being hidden on global scope) never drops unsaved input.
  const [drafts, setDrafts] = useState<Record<string, IdentityModel | null>>({})
  const [savingProject, setSavingProject] = useState<string | null>(null)
  const [failures, setFailures] = useState<Record<string, Failure>>({})
  const [successes, setSuccesses] = useState<Record<string, string>>({})

  const aliveRef = useRef(true)
  const requestSeq = useRef(0)
  const busyCbRef = useRef(onBusyChange)
  busyCbRef.current = onBusyChange

  useEffect(() => {
    busyCbRef.current?.(savingProject !== null)
  }, [savingProject])

  useEffect(
    () => () => {
      aliveRef.current = false
      requestSeq.current += 1
      busyCbRef.current?.(false)
    },
    [],
  )

  const locked = disabled || savingProject !== null
  const storedModel = normalizeModelInput(stored)
  const hasDraft = project !== null && Object.prototype.hasOwnProperty.call(drafts, project)
  const current: IdentityModel | null = hasDraft ? drafts[project] : storedModel
  const dirty = hasDraft && !sameProjectModel(current, storedModel)
  const failure = project !== null ? failures[project] : undefined
  const success = project !== null ? (successes[project] ?? '') : ''

  const handleChange = (next: IdentityModel | null) => {
    if (project === null || locked || !loaded) return
    const normalized = normalizeModelInput(next)
    setDrafts((prev) => {
      if (sameProjectModel(normalized, storedModel)) return removeKey(prev, project)
      return { ...prev, [project]: normalized }
    })
    setSuccesses((prev) => removeKey(prev, project))
  }

  const perform = (
    targetProject: string,
    action: FailureAction,
    request: () => Promise<ModelsConfigResult>,
    committed: IdentityModel | null,
  ) => {
    const token = ++requestSeq.current
    setSavingProject(targetProject)
    setFailures((prev) => removeKey(prev, targetProject))
    setSuccesses((prev) => removeKey(prev, targetProject))
    request()
      .then((res) => {
        if (!aliveRef.current || token !== requestSeq.current) return
        setDrafts((prev) => removeKey(prev, targetProject))
        setFailures((prev) => removeKey(prev, targetProject))
        const matched = (res?.matched_runners ?? []).filter((id): id is string => typeof id === 'string' && id !== '')
        setSuccesses((prev) => ({
          ...prev,
          [targetProject]:
            action === 'clear' || committed === null
              ? '已清除本项目兜底模型。'
              : matched.length > 0
                ? `已保存本项目兜底模型；匹配在线 Runner：${matched.join('、')}`
                : '已保存本项目兜底模型。',
        }))
        onCommitted(targetProject, committed)
      })
      .catch((err: unknown) => {
        if (!aliveRef.current || token !== requestSeq.current) return
        const error = err instanceof Error ? err : new Error('请求失败，请稍后重试')
        const capability = err instanceof ApiError ? err.capability : undefined
        setFailures((prev) => ({
          ...prev,
          [targetProject]: { action, error, capability },
        }))
      })
      .finally(() => {
        if (!aliveRef.current || token !== requestSeq.current) return
        setSavingProject(null)
      })
  }

  const saveNow = () => {
    if (project === null || locked || !loaded) return
    const latest = normalizeModelInput(current)
    if (latest === null) {
      if (storedModel === null) return
      perform(project, 'save', () => clearProjectDefaultModel(project), null)
      return
    }
    perform(project, 'save', () => setProjectDefaultModel(project, latest), latest)
  }

  const clearNow = () => {
    if (project === null || locked || !loaded || storedModel === null) return
    perform(project, 'clear', () => clearProjectDefaultModel(project), null)
  }

  const retry = () => {
    if (!failure) return
    if (failure.action === 'clear') clearNow()
    else saveNow()
  }

  if (project === null) return null

  return (
    <section
      aria-label="本项目兜底模型"
      data-testid="project-fallback-model"
      className="rounded border border-line bg-surfaceRaised p-3 text-xs"
    >
      <div className="mb-1.5 flex flex-wrap items-center justify-between gap-1">
        <h2 className="text-sm font-bold text-ink">本项目兜底模型（{project}）</h2>
        <span className="text-[11px] text-inkMuted">
          优先级：本项目的身份模型 &gt; 本项目兜底 &gt; Runner 级默认 &gt; 全局兜底
        </span>
      </div>

      {!loaded ? (
        loadError ? (
          <p className="rounded border border-danger/40 bg-surface p-2 text-danger">
            项目数据读取失败，本项目兜底模型暂不可编辑；请在项目数据错误提示处重试。
          </p>
        ) : (
          <p className="text-inkMuted">正在读取项目 {project} 的本项目兜底模型…</p>
        )
      ) : (
        <div className="space-y-2">
          <IdentityModelFields
            value={current}
            disabled={locked}
            onChange={handleChange}
            heading="本项目兜底（先选 CLI，再选模型；留空不设置本项目兜底）"
            emptyOptionLabel="留空（使用下层兜底模型）"
          />
          <div className="flex flex-wrap items-center gap-2">
            <button
              type="button"
              className="cv-id-btn cv-id-btn-primary"
              onClick={saveNow}
              disabled={locked || !dirty}
            >
              {savingProject === project ? '保存中…' : '保存本项目兜底'}
            </button>
            <button
              type="button"
              className="cv-id-btn"
              onClick={clearNow}
              disabled={locked || storedModel === null}
            >
              清除本项目兜底
            </button>
            <span className="text-[11px] text-inkMuted">
              {dirty ? '有未保存的项目兜底改动，切换范围会保留草稿。' : '当前显示服务器已保存的本项目兜底设置。'}
            </span>
          </div>
          {success !== '' && (
            <p role="status" data-testid="project-fallback-success" className="text-ok">
              {success}
            </p>
          )}
          {failure && (
            <CapabilityFailureNotice
              title={failure.action === 'clear' ? '清除本项目兜底失败' : '保存本项目兜底失败'}
              error={failure.error}
              capability={failure.capability}
              onRetry={retry}
              retryDisabled={locked}
            />
          )}
        </div>
      )}
    </section>
  )
}
