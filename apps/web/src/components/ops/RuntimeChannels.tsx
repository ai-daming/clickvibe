import type { ChannelStatusView } from '../../api/types'
import type { RuntimeViewProps } from './contracts'
import { Badge, Kv } from './RuntimePresentation'
import { FEISHU_NAMES, INTAKE_NAMES, formatTime, knownName } from './runtimeModel'

export default function RuntimeChannels({ status }: RuntimeViewProps) {
  const { channels } = status
  return (
    <section aria-label="渠道健康" className="space-y-2">
      <h3 className="text-sm font-semibold">渠道健康</h3>
      <div className="space-y-2">
        <ChannelRow
          label="Intake 讨论服务"
          channel={channels.intake}
          names={INTAKE_NAMES}
          atLabel="最近调用"
        />
        <ChannelRow
          label="飞书"
          channel={channels.feishu}
          names={FEISHU_NAMES}
          atLabel="最近状态时间"
        />
      </div>
    </section>
  )
}

function ChannelRow({
  label,
  channel,
  names,
  atLabel,
}: {
  label: string
  channel?: ChannelStatusView
  names: Record<string, string>
  atLabel: string
}) {
  const state = channel?.state
  const stateName = state === undefined ? '未收到状态' : knownName(names, state)
  const tone =
    state === 'ok' || state === 'connected' || state === 'webhook'
      ? 'ok'
      : state === 'error' || state === 'disconnected'
        ? 'off'
        : undefined
  return (
    <div
      data-testid="runtime-channel"
      className="flex flex-wrap items-center gap-2 rounded-lg bg-surfaceRaised px-3 py-2 ring-1 ring-line"
    >
      <span className="text-sm">{label}</span>
      <Badge tone={tone}>{stateName}</Badge>
      {channel?.at && <Kv label={atLabel} value={formatTime(channel.at)} />}
    </div>
  )
}
