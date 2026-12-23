import type { ChannelStatusView } from '../../api/types'
import type { RuntimeViewProps } from './contracts'
import { Badge, Kv } from './RuntimePresentation'
import { FEISHU_NAMES, INTAKE_NAMES, formatTime, hasOwn } from './runtimeModel'

const INTAKE_IMPACT: Record<string, string> = {
  disabled: '此部署未启用新需求讨论。',
  unknown: '尚无调用结果可核实新需求讨论是否可用。',
  ok: '最近一次新需求讨论调用成功。',
  error: '最近一次调用失败，新需求讨论可能受影响。',
}

const FEISHU_IMPACT: Record<string, string> = {
  disabled: '此部署未启用飞书消息和卡片交互。',
  webhook: '飞书通过 Webhook 接收事件，未提供连通性观测。',
  connecting: '飞书长连接正在建立，消息和卡片动作的接收尚未确认。',
  connected: '已观测到飞书长连接，单条消息或卡片的送达可在日志中核实。',
  disconnected: '飞书长连接接收受影响，飞书消息和卡片动作可能无法进入系统。',
}

export default function RuntimeChannels({ status }: RuntimeViewProps) {
  const { channels, problems } = status
  return (
    <section aria-label="渠道健康" className="space-y-3">
      {problems?.channels?.map(note => (
        <p key={note} className="text-sm text-danger">{note}</p>
      ))}
      <div className="grid gap-3 lg:grid-cols-2">
        <ChannelCard
          label="Intake 讨论服务"
          channel={channels.intake}
          names={INTAKE_NAMES}
          impact={INTAKE_IMPACT}
          atLabel="最近调用"
        />
        <ChannelCard
          label="飞书"
          channel={channels.feishu}
          names={FEISHU_NAMES}
          impact={FEISHU_IMPACT}
          atLabel="最近状态时间"
        />
      </div>
      <p className="text-sm text-inkMuted">已有工单仍可在项目工作台处理。</p>
    </section>
  )
}

function ChannelCard({
  label, channel, names, impact, atLabel,
}: {
  label: string
  channel?: ChannelStatusView
  names: Record<string, string>
  impact: Record<string, string>
  atLabel: string
}) {
  const state = channel?.state ?? ''
  const stateName = hasOwn(names, state) ? names[state] : '未收到状态'
  const description = hasOwn(impact, state) ? impact[state] : '暂时无法核实此渠道的影响。'
  const tone =
    state === 'ok' || state === 'connected' ? 'ok'
      : state === 'error' || state === 'disconnected' ? 'off'
        : state === 'connecting' ? 'warn' : undefined
  return (
    <article data-testid="runtime-channel" className="min-w-0 space-y-2 rounded-lg bg-surfaceRaised p-3 ring-1 ring-line">
      <div className="flex flex-wrap items-center gap-2">
        <h3 className="text-sm font-semibold">{label}</h3>
        <Badge tone={tone}>{stateName}</Badge>
      </div>
      <p className="text-sm text-inkMuted">{description}</p>
      {channel?.at && <Kv label={atLabel} value={formatTime(channel.at)} />}
    </article>
  )
}
