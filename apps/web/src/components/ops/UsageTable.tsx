import {
  basisText,
  costAmountText,
  dateText,
  dimText,
  rowKey,
  tokenText,
  type UsageRowView,
} from './usageModel'

// Aggregate usage table (issue #646): one row per /api/usage grouping across
// day/project/issue/channel/role/agent/device/CLI/provider/model. Counts keep
// reported / true-zero / missing apart, nil token sums stay "未知", cost
// buckets keep basis/source/pricing version and unknown costs are never
// folded into an amount. Selecting a row drives the parent's drill-down.

function CostCell({ row }: { row: UsageRowView }) {
  const costs = row.costs ?? []
  const unknown = typeof row.cost_unknown === 'number' ? row.cost_unknown : null
  if (costs.length === 0 && !unknown) {
    return <span className="text-inkMuted">无可用费用记录</span>
  }
  return (
    <div className="space-y-0.5">
      {costs.length === 0 && (
        <div className="text-inkMuted">无可用费用记录</div>
      )}
      {costs.map((c, i) => (
        <div key={i} data-testid="usage-row-cost">
          {costAmountText(c)} · {basisText(c.basis)}
          {c.source ? ` · 来源 ${c.source}` : ' · 来源未记录'}
          {c.pricing_version ? ` · 定价版本 ${c.pricing_version}` : ''} · {c.requests} 次
        </div>
      ))}
      {unknown !== null && unknown > 0 && (
        <div className="text-inkMuted">费用未知 {unknown} 次</div>
      )}
      {unknown === null && (
        <div className="text-inkMuted">费用未知计数未提供</div>
      )}
    </div>
  )
}

interface UsageTableProps {
  rows: UsageRowView[]
  selectedKey: string | null
  onSelect?: (key: string | null) => void
}

export default function UsageTable({ rows, selectedKey, onSelect }: UsageTableProps) {
  return (
    <div
      role="region"
      aria-label="用量聚合表（窄屏可横向滚动）"
      tabIndex={0}
      className="overflow-x-auto rounded-lg ring-1 ring-line"
    >
      <table aria-label="用量聚合" className="min-w-full text-left text-xs">
        <thead className="bg-surfaceRaised text-inkMuted">
          <tr>
            {[
              '日期',
              '项目',
              '工单',
              '渠道',
              '角色',
              '成员',
              '设备',
              'CLI',
              '供应商',
              '模型',
              '请求',
              '已报告',
              '真实零',
              '缺报',
              '输入',
              '输出',
              '缓存读',
              '缓存写',
              '费用',
              ...(onSelect ? ['操作'] : []),
            ].map((h) => (
              <th key={h} scope="col" className="whitespace-nowrap px-2 py-1 font-medium">
                {h}
              </th>
            ))}
          </tr>
        </thead>
        <tbody>
          {rows.map((row) => {
            const key = rowKey(row)
            const active = selectedKey === key
            return (
              <tr
                key={key}
                data-testid="usage-row"
                className={
                  active
                    ? 'border-t border-line bg-accentSoft/40 align-top'
                    : 'border-t border-line align-top'
                }
              >
                <td className="whitespace-nowrap px-2 py-1">{dateText(row.date)}</td>
                <td className="px-2 py-1">{dimText(row.project)}</td>
                <td className="px-2 py-1">{dimText(row.issue)}</td>
                <td className="px-2 py-1">{dimText(row.channel)}</td>
                <td className="px-2 py-1">{dimText(row.role)}</td>
                <td className="px-2 py-1">{dimText(row.agent)}</td>
                <td className="px-2 py-1">{dimText(row.device)}</td>
                <td className="px-2 py-1">{dimText(row.cli)}</td>
                <td className="px-2 py-1">{dimText(row.provider)}</td>
                <td className="px-2 py-1">{dimText(row.model)}</td>
                <td className="px-2 py-1">{row.requests}</td>
                <td className="px-2 py-1">{row.reported}</td>
                <td className="px-2 py-1">{row.true_zero}</td>
                <td className="px-2 py-1">{row.missing}</td>
                <td className="whitespace-nowrap px-2 py-1">
                  {tokenText(row.input_tokens)}
                </td>
                <td className="whitespace-nowrap px-2 py-1">
                  {tokenText(row.output_tokens)}
                </td>
                <td className="whitespace-nowrap px-2 py-1">
                  {tokenText(row.cache_read_tokens)}
                </td>
                <td className="whitespace-nowrap px-2 py-1">
                  {tokenText(row.cache_write_tokens)}
                </td>
                <td className="px-2 py-1">
                  <CostCell row={row} />
                </td>
                {onSelect && <td className="whitespace-nowrap px-2 py-1">
                  <button
                    type="button"
                    className="rounded border border-line px-2 py-0.5 hover:text-ink"
                    onClick={() => onSelect(active ? null : key)}
                  >
                    {active ? '取消下钻' : '下钻明细'}
                  </button>
                </td>}
              </tr>
            )
          })}
        </tbody>
      </table>
    </div>
  )
}
