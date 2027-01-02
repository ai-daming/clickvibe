import type { PlanQuota } from './quotaPlansApi'

const attemptLabels: Record<string, string> = {
  fresh: '查询成功',
  stale: '读数已过期',
  unavailable: '查询失败',
  unknown: '额度未知',
  'not-provided': '未提供额度来源',
}
const reasons: Record<string, string> = {
  timeout: '超时',
  denied: '供应商拒绝',
  'rate-limited': '供应商限流',
  'unexpected-response': '供应商响应无法识别',
}
const windows: Record<string, string> = {
  'five-hour': '5 小时',
  weekly: '每周',
  'mcp-monthly': 'MCP 每月',
}
export const tiers: Record<string, string> = { lite: 'Lite', pro: 'Pro', max: 'Max' }
const percent = new Intl.NumberFormat('zh-CN', { style: 'percent', maximumFractionDigits: 2 })

function Timestamp({ value }: { value: string }) {
  return <time dateTime={value} title={value}>{new Date(value).toLocaleString()}</time>
}

function Source({ node, credential }: { node?: string; credential?: string }) {
  if (!node && !credential) return null
  return <>，来源 {node}{node && credential && ' / '}{credential && <code>{credential}</code>}</>
}

export default function QuotaReading({ quota, member = false }: { quota?: PlanQuota; member?: boolean }) {
  if (!quota || quota.data_state === 'missing') {
    return <p className="text-sm text-inkMuted">缺少额度上报</p>
  }
  const { attempt, snapshot } = quota
  const stale = quota.snapshot_stale || attempt?.state === 'stale'
  const attemptLabel = attemptLabels[attempt?.state ?? quota.data_state]
  const reason = reasons[attempt?.reason ?? '']
  return (
    <div className="space-y-2 break-words text-sm">
      {member && (quota.conflict || quota.data_state === 'conflict') && <p>可靠来源报告冲突</p>}
      {snapshot ? (
        <p>
          {member ? '凭据读数' : '额度读数'}{stale ? '（已过期）' : ''} <Timestamp value={snapshot.observed_at} />
          <Source node={quota.snapshot_source_node} credential={quota.snapshot_source_credential_id} />
        </p>
      ) : <p>{quota.data_state === 'unknown' && !attemptLabel ? '额度未知' : '暂无额度读数'}</p>}
      {attemptLabel && (
        <p>
          最近查询：{attemptLabel}{reason && `（${reason}）`}
          {attempt?.attempt_at && <> · <Timestamp value={attempt.attempt_at} /></>}
          <Source node={attempt?.source_node} credential={attempt?.source_credential_id} />
        </p>
      )}
      {!member && snapshot && (snapshot.windows?.length ? (
        <dl className="grid gap-2 sm:grid-cols-2 xl:grid-cols-3">
          {snapshot.windows.map((window) => (
            <div key={window.kind} className="rounded-lg border border-line px-3 py-2">
              <dt className="font-semibold">{windows[window.kind] ?? '其他窗口'}</dt>
              <dd>{window.used_ratio == null ? '用量未提供' : `已用 ${percent.format(window.used_ratio)}`}</dd>
              <dd>重置 {window.reset_at ? <Timestamp value={window.reset_at} /> : '时间未提供'}</dd>
            </div>
          ))}
        </dl>
      ) : <p>未提供额度窗口</p>)}
    </div>
  )
}
