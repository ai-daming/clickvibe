// #1087: prominent failure notice shared by identity saves and the project
// fallback-model panel. A #1082 capability-gate 422 carries the Server's
// missing CLI/model target and per-Runner diagnostics; they are displayed in
// full (bounded by the API parser) instead of a generic "请求失败（422）".
// Non-422/other failures keep the readable ApiError message.

import type { CapabilityFailure } from '../../api/capabilityFailure'

export interface CapabilityFailureNoticeProps {
  title: string
  error: Error
  capability?: CapabilityFailure
  onRetry?: () => void
  retryDisabled?: boolean
  className?: string
}

const STATE_LABELS: Record<string, string> = {
  unavailable: '不可用',
  unknown: '未知',
  offline: '离线',
  available: '可用',
}

function stateLabel(state: string): string {
  if (state === '') return '无状态'
  return STATE_LABELS[state] ? `${STATE_LABELS[state]}（${state}）` : state
}

export default function CapabilityFailureNotice({
  title,
  error,
  capability,
  onRetry,
  retryDisabled = false,
  className = '',
}: CapabilityFailureNoticeProps) {
  return (
    <div
      role="alert"
      data-testid="capability-failure"
      className={`rounded-md border-2 border-danger bg-surface p-2.5 text-xs text-danger ${className}`}
    >
      <div className="flex flex-wrap items-center justify-between gap-2">
        <strong className="text-sm">{title}</strong>
        {onRetry && (
          <button
            type="button"
            className="cv-id-btn cv-id-btn-danger"
            onClick={onRetry}
            disabled={retryDisabled}
          >
            重试
          </button>
        )}
      </div>
      {capability ? (
        <>
          <p className="mt-1 font-semibold text-ink">{capability.error}</p>
          {capability.runners.length > 0 ? (
            <ul className="mt-1.5 space-y-1" aria-label="Server 能力校验各 Runner 原因">
              {capability.runners.map((r, i) => (
                <li key={`${r.runner}:${i}`} className="rounded border border-danger/40 bg-surfaceRaised px-2 py-1">
                  <span className="font-mono font-semibold text-ink">{r.runner || '未知 Runner'}</span>
                  <span className="mx-1 text-inkMuted">· {stateLabel(r.state)}</span>
                  <span className="break-words">{r.reason || '未提供原因'}</span>
                </li>
              ))}
            </ul>
          ) : (
            <p className="mt-1 text-inkMuted">
              当前没有在线 Runner 可满足该配置；请检查 Runner 在线状态与能力探测后重试。
            </p>
          )}
        </>
      ) : (
        <p className="mt-1 text-ink">{error.message}</p>
      )}
      <p className="mt-1 text-[11px] text-inkMuted">
        写入未持久化：草稿已保留，可按原因修改后重试（重试会发送当前最新草稿）。
      </p>
    </div>
  )
}
