import type { RunnerCapabilitiesView } from '../../api/types'
import { Kv } from './RuntimePresentation'
import {
  formatEntries,
  formatIntake,
  formatModelLogins,
  formatPlatform,
} from './runnerCapabilities'

// Issue #1064: read-only capability block on one runtime Runner card.
// Online cards show the latest heartbeat observation. An offline or
// contact-unknown carrier can never present a capability as currently
// available: any value that still reaches it is labelled last-reported
// history, and a missing block (the normal offline Server response) stays
// unknown.
export default function RunnerCapabilitiesPanel({
  capabilities,
  online,
}: {
  capabilities?: RunnerCapabilitiesView
  online?: boolean
}) {
  if (online === true) {
    return (
      <div
        data-testid="runtime-runner-capabilities"
        className="rounded-md bg-surface p-2"
      >
        <div className="mb-1 text-xs font-medium text-inkMuted">能力状态（本次在线上报）</div>
        {capabilities === undefined && (
          <p className="mb-1 text-xs text-inkMuted">
            能力状态未上报（旧版 Runner 或 Server），以下均保持未知。
          </p>
        )}
        <Kv label="平台" value={formatPlatform(capabilities?.platform)} />
        <Kv label="模型登录" value={formatModelLogins(capabilities?.model_logins)} />
        <Kv label="Intake" value={formatIntake(capabilities?.intake)} />
        <Kv
          label="附加入口"
          value={formatEntries(capabilities?.entries)}
        />
      </div>
    )
  }

  const contact = online === false ? '离线' : '联系状态未上报'
  return (
    <div
      data-testid="runtime-runner-capabilities"
      className="rounded-md bg-surface p-2"
    >
      <div className="mb-1 text-xs font-medium text-inkMuted">
        能力状态 · 最近一次上报（{online === false ? '历史' : contact}，不代表当前实时可用）
      </div>
      {capabilities === undefined ? (
        <p className="text-xs text-inkMuted">
          Runner 当前{contact}且未上报能力状态：平台、模型登录与 Intake 状态未知。
        </p>
      ) : (
        <>
          <p className="mb-1 text-xs text-inkMuted">
            Runner 当前{contact}，以下仅为最近一次上报的历史记录，不代表当前实时可用。
          </p>
          <Kv label="平台" value={formatPlatform(capabilities.platform)} />
          <Kv label="模型登录" value={formatModelLogins(capabilities.model_logins, true)} />
          <Kv label="Intake" value={formatIntake(capabilities.intake, true)} />
          <Kv
            label="附加入口"
            value={formatEntries(capabilities.entries, true)}
          />
        </>
      )}
    </div>
  )
}
