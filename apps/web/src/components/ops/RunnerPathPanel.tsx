import { useState } from 'react'
import type { RunnerPathKind, RunnerStatusView } from '../../api/types'
import { TriangleAlert } from 'lucide-react'
import { PATH_KINDS } from './runnerCapabilities'
import {
  isRuntimeMissing,
  pathKindLabel,
  pathObservationText,
  RUNTIME_MISSING_HINT,
  isRedactedPath,
  type RunnerPathUiState,
} from './runnerManagementModel'
import { btnCls, FeedbackBox, inputCls } from './RunnerManagementControls'
import { Badge } from './RuntimePresentation'
import type { RuntimeRunner } from './runtimeModel'

export function StatusBadge({ runner }: { runner: RuntimeRunner | Pick<RunnerStatusView, 'online'> }) {
  if (runner.online === true) return <Badge tone="ok">在线</Badge>
  if (runner.online === false) return <Badge tone="off">离线</Badge>
  return <Badge tone="warn">联系状态未上报</Badge>
}

export function WarningList({
  title,
  items,
  testId,
}: {
  title: string
  items: { key: string; text: string }[]
  testId: string
}) {
  if (!items.length) return null
  return (
    <div
      role="alert"
      data-testid={testId}
      className="flex items-start gap-2 rounded-lg bg-danger/10 px-3 py-2 text-sm text-danger"
    >
      <TriangleAlert size={15} aria-hidden="true" className="mt-0.5 shrink-0" />
      <div className="min-w-0 space-y-1">
        <div className="font-medium">{title}</div>
        <ul className="list-disc space-y-1 pl-5 text-xs [overflow-wrap:anywhere]">
          {items.map((item) => (
            <li key={item.key}>{item.text}</li>
          ))}
        </ul>
      </div>
    </div>
  )
}

// Issue #1082/#1088: per-Runner custom-path editor. A save is a full
// replacement PUT; an offline/timeout result means the Server saved the
// configuration while the retest remains pending, so the saved paths and
// the pending status are reported separately and old observations stay
// labeled history, never current.
export function RunnerPathPanel({
  runnerId,
  runner,
  state,
  onAdd,
  onRemove,
  onRetest,
  onRefresh,
}: {
  runnerId: string
  runner: RuntimeRunner
  state: RunnerPathUiState | undefined
  onAdd: (kind: RunnerPathKind, path: string) => Promise<boolean>
  onRemove: (kind: RunnerPathKind, index: number) => Promise<boolean>
  onRetest: () => Promise<boolean>
  onRefresh: () => void
}) {
  const [kind, setKind] = useState<RunnerPathKind>('toolchain')
  const [path, setPath] = useState('')
  const [pending, setPending] = useState<'add' | 'remove' | 'retest' | null>(null)
  const [localError, setLocalError] = useState('')

  const config = state?.config
  const loaded = Boolean(config) && state?.loaded !== false
  const busy = pending !== null || state?.saving === true
  const knownOffline = config ? !config.online : runner.online === false
  const lastReport = config?.last_report
  const reportCurrent = Boolean(
    config &&
      lastReport &&
      lastReport.current &&
      lastReport.revision === config.revision,
  )

  async function add() {
    if (!loaded || busy) return
    if (!path.trim()) {
      setLocalError('请输入自定义补充路径')
      return
    }
    setLocalError('')
    setPending('add')
    try {
      const ok = await onAdd(kind, path)
      if (ok) setPath('')
    } finally {
      setPending(null)
    }
  }

  async function remove(targetKind: RunnerPathKind, index: number) {
    if (!loaded || busy) return
    setPending('remove')
    try {
      await onRemove(targetKind, index)
    } finally {
      setPending(null)
    }
  }

  async function retest() {
    if (!loaded || busy || !config?.paths.length) return
    setPending('retest')
    try {
      await onRetest()
    } finally {
      setPending(null)
    }
  }

  return (
    <section data-testid="management-paths" className="space-y-2 rounded-lg bg-surface p-2.5 text-xs">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h4 className="font-medium">自定义补充工具路径（区分开发工具 PATH 与 AI CLI 路径）</h4>
        {state?.loadedAt && (
          <span className="text-inkMuted">读取于 {state.loadedAt}</span>
        )}
      </div>
      {!config && state?.loading && (
        <p role="status" className="text-inkMuted">正在读取路径配置…</p>
      )}
      {!config && state?.error && (
        <div role="alert" data-testid="path-read-error" className="space-y-1.5 rounded-md bg-danger/10 px-2 py-1.5 text-danger">
          <p className="break-words">{state.error}</p>
          <p>路径配置读取未成功，当前状态未知；为避免覆盖未知配置，添加/移除/重测已禁用。</p>
          <button type="button" onClick={onRefresh} className={btnCls}>重试读取路径配置</button>
        </div>
      )}
      {config && state?.error && (
        <div role="status" data-testid="path-stale-notice" className="rounded-md bg-surfaceRaised px-2 py-1.5 text-inkMuted">
          路径配置刷新失败，沿用上次有效读取结果：{state.error}
        </div>
      )}
      {config && (
        <>
          {knownOffline && (
            <p data-testid="path-offline-note" className="rounded-md bg-surfaceRaised px-2 py-1.5 text-inkMuted">
              Runner 离线：当前无法立即重测；保存的路径配置将在 Runner 上线后下发并探测。
            </p>
          )}
          {!knownOffline && !config.paths_support && (
            <p data-testid="path-unsupported-note" className="rounded-md bg-danger/10 px-2 py-1.5 text-danger">
              该在线 Runner 未声明 paths-v1 路径探测支持：配置可保存，但无法完成重测，需升级 Runner。
            </p>
          )}
          <div className="flex flex-wrap items-center gap-2 text-inkMuted">
            <span>修订：{config.revision}</span>
            <span>路径探测支持：{config.paths_support ? 'paths-v1' : '未声明'}</span>
          </div>
          {config.paths.length === 0 ? (
            <p className="text-inkMuted">尚未配置自定义补充路径。</p>
          ) : (
            <ul className="space-y-1.5">
              {config.paths.map((entry) => {
                const result =
                  reportCurrent && lastReport
                    ? lastReport.results.find(
                        (obs) => obs.kind === entry.kind && obs.index === entry.index,
                      )
                    : undefined
                const text = pathObservationText(result)
                return (
                  <li
                    key={`${entry.kind}:${entry.index}`}
                    data-testid="path-row"
                    className="rounded-md bg-surfaceRaised px-2 py-1.5"
                  >
                    <div className="flex flex-wrap items-center justify-between gap-2">
                      <div className="min-w-0">
                        <Badge>{pathKindLabel(entry.kind)}</Badge>
                        {isRedactedPath(entry.path) && <Badge tone="warn">已脱敏</Badge>}
                        <code className="ml-1.5 break-all">{entry.path}</code>
                        <div
                          data-testid="path-result"
                          className={
                            text.tone === 'ok'
                              ? 'mt-1 text-ok'
                              : text.tone === 'off'
                                ? 'mt-1 text-danger'
                                : 'mt-1 text-inkMuted'
                          }
                        >
                          {text.text}
                        </div>
                        {isRuntimeMissing(result?.reason) && (
                          <div data-testid="path-runtime-hint" className="mt-1 text-inkMuted">
                            {RUNTIME_MISSING_HINT}
                          </div>
                        )}
                      </div>
                      <button
                        type="button"
                        data-testid="path-remove"
                        disabled={!loaded || busy}
                        onClick={() => void remove(entry.kind, entry.index)}
                        className={btnCls}
                      >
                        移除
                      </button>
                    </div>
                  </li>
                )
              })}
            </ul>
          )}
          {lastReport && !reportCurrent && (
            <p data-testid="path-history-note" className="text-inkMuted">
              最近一次上报为历史记录（修订 {lastReport.revision}，非当前修订 {config.revision}），不代表当前配置已探测。
            </p>
          )}
          <div className="flex flex-wrap items-end gap-1.5 border-t border-line pt-2">
            <label className="flex flex-col gap-1">
              <span className="text-inkMuted">路径类型</span>
              <select
                aria-label={`Runner ${runnerId} 路径类型`}
                data-testid="path-kind"
                value={kind}
                disabled={busy}
                onChange={(event) => setKind(event.target.value as RunnerPathKind)}
                className={inputCls}
              >
                {PATH_KINDS.map((value) => (
                  <option key={value} value={value}>{pathKindLabel(value)}</option>
                ))}
              </select>
            </label>
            <label className="flex min-w-[12rem] flex-1 flex-col gap-1">
              <span className="text-inkMuted">路径</span>
              <input
                type="text"
                aria-label={`Runner ${runnerId} 自定义路径`}
                data-testid="path-input"
                value={path}
                disabled={busy}
                placeholder="如 ~/tools/jdk-21/bin 或 ~/.local/bin"
                onChange={(event) => setPath(event.target.value)}
                className={`${inputCls} font-mono`}
              />
            </label>
            <button
              type="button"
              data-testid="path-add"
              disabled={!loaded || busy}
              onClick={() => void add()}
              className={btnCls}
            >
              {knownOffline ? '保存路径（离线待探测）' : '添加并探测'}
            </button>
            <button
              type="button"
              data-testid="path-retest"
              disabled={!loaded || busy || knownOffline || !config.paths.length}
              title={knownOffline ? 'Runner 离线时无法立即重测' : undefined}
              onClick={() => void retest()}
              className={btnCls}
            >
              {knownOffline ? '立即重测（离线不可用）' : '立即重测'}
            </button>
          </div>
          {localError && (
            <p role="alert" data-testid="path-local-error" className="text-danger">{localError}</p>
          )}
          {state?.writeError && (
            <div role="alert" data-testid="path-error" className="rounded-md bg-danger/10 px-2 py-1.5 text-danger">
              {state.writeError}
            </div>
          )}
          <FeedbackBox feedback={state?.feedback ?? null} testId="path-feedback" />
        </>
      )}
      {!config && !state?.error && !state?.loading && (
        <p className="text-inkMuted">路径配置尚未加载。</p>
      )}
    </section>
  )
}
