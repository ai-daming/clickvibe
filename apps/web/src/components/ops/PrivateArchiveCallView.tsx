// Call-original detail view for the Web private archive drill-down (#646):
// input/output originals, tools, materials, native session entries and the
// per-request usage facts with their exact evidence state.

import {
  factEvidence,
  type PrivateArchiveCall,
  type PrivateArchiveFact,
  type PrivateArchiveRecord,
} from './privateArchiveModel'
import {
  aggregateNum,
  DigestAuthLink,
  numOrMissing,
  safeJson,
  textOrMissing,
} from './PrivateArchiveShared'

function formatCost(cost: PrivateArchiveFact['cost']): string {
  if (!cost) return '未知（无费用依据）'
  if (typeof cost.amount !== 'number') {
    return `金额未知 · 依据 ${cost.basis || '未记录'} · 币种 ${cost.currency || '未记录'} · 来源 ${cost.source || '未记录'}`
  }
  const parts = [
    `${cost.amount}${cost.currency ? ` ${cost.currency}` : ''}`,
    `依据 ${cost.basis || '未记录'}`,
    `来源 ${cost.source || '未记录'}`,
  ]
  if (cost.pricing_version) parts.push(`价格版本 ${cost.pricing_version}`)
  return parts.join(' · ')
}

function FactRow({ fact }: { fact: PrivateArchiveFact }) {
  const evidence = factEvidence(fact)
  const evidenceLabel =
    evidence === 'reported' ? '已报告' : evidence === 'true-zero' ? '真实零' : '未报告（缺失）'
  const tokens = [
    ['输入', fact.input_tokens],
    ['输出', fact.output_tokens],
    ['缓存读', fact.cache_read_tokens],
    ['缓存写', fact.cache_write_tokens],
  ]
    .map(([label, v]) => `${label} ${typeof v === 'number' ? v : '未报告'}`)
    .join(' · ')
  const identity = fact.request_id || fact.message_id || `序号 ${numOrMissing(fact.index)}`
  const citation = fact.file
    ? `${fact.file}${typeof fact.line === 'number' ? `:${fact.line}` : ''}`
    : '未记录（缺失）'
  const switched = fact.previous_model || fact.previous_provider || fact.switch_reason
  return (
    <li className="rounded bg-surfaceRaised p-2 ring-1 ring-line" data-testid="private-archive-fact">
      <p className="text-xs">
        {evidenceLabel} · {fact.model || '模型未记录'} · {fact.provider || '供应商未记录'} ·{' '}
        {fact.cli || 'CLI 未记录'} · 请求 {identity}
      </p>
      <p className="text-xs text-inkMuted">{tokens}</p>
      <p className="text-xs text-inkMuted">费用：{formatCost(fact.cost)}</p>
      <p className="text-xs text-inkMuted">
        时间：{fact.occurred_at || '未记录'} · 来源：{fact.origin || '未记录'} · 引用原件：{citation}
      </p>
      {typeof fact.is_error === 'boolean' && (
        <p className="text-xs text-inkMuted">
          请求结果：{fact.is_error ? '错误' : '成功'}
          {fact.stop_reason ? ` · 停止原因 ${fact.stop_reason}` : ''}
          {fact.error_kind ? ` · 错误类型 ${fact.error_kind}` : ''}
        </p>
      )}
      {switched && (
        <p className="text-xs text-inkMuted">
          失败切换：此前模型 {fact.previous_model || '未记录'} / 供应商{' '}
          {fact.previous_provider || '未记录'} · 原因 {fact.switch_reason || '未记录'}
        </p>
      )}
      {fact.raw_usage !== undefined && (
        <details className="mt-1">
          <summary className="cursor-pointer text-xs text-inkMuted">原始 usage 数据</summary>
          <pre className="mt-1 overflow-x-auto whitespace-pre-wrap break-all text-xs">{safeJson(fact.raw_usage)}</pre>
        </details>
      )}
    </li>
  )
}

export function CallBody({
  call,
  conversation,
  authorized,
  attachmentsReady,
}: {
  call: PrivateArchiveCall
  conversation: string
  authorized: Map<string, PrivateArchiveRecord>
  attachmentsReady: boolean
}) {
  const facts = Array.isArray(call.facts) ? call.facts : []
  const tools = Array.isArray(call.tools) ? call.tools : []
  const materials = Array.isArray(call.material) ? call.material : []
  const native = Array.isArray(call.native) ? call.native : []
  const usage = call.usage && typeof call.usage === 'object' ? call.usage : null
  return (
    <div className="space-y-3 text-sm">
      <div className="space-y-1 text-xs text-inkMuted">
        <p>
          调用：{call.kind || '未标注'} · 结果：{call.outcome || '未记录'}
          {call.cause ? ` · 原因：${call.cause}` : ''}
        </p>
        <p>
          CLI：{call.cli || '未记录'} · 模型：{call.model || '未记录'} · 会话：{call.session || '未记录'}
          {call.native_session ? ` · 原生会话 ${call.native_session}` : ''}
        </p>
        {(typeof call.launch === 'number' || typeof call.attempt === 'number') && (
          <p>
            启动 {numOrMissing(call.launch)} · 尝试 {numOrMissing(call.attempt)}
          </p>
        )}
        {(call.decision || typeof call.draft_version === 'number' || call.issue) && (
          <p>
            判断：{call.decision || '未记录'} · 草案版本：
            {typeof call.draft_version === 'number' ? `v${call.draft_version}` : '未记录'} · 工单：
            {call.issue || '未关联'}
          </p>
        )}
      </div>

      <div data-testid="private-archive-call-input">
        <h4 className="text-xs font-medium text-inkMuted">调用输入原文</h4>
        <pre className="mt-1 max-h-96 overflow-y-auto whitespace-pre-wrap break-words rounded bg-surfaceRaised p-2 text-xs ring-1 ring-line">
          {textOrMissing(call.input)}
        </pre>
      </div>

      <div data-testid="private-archive-call-output">
        <h4 className="text-xs font-medium text-inkMuted">调用输出原文</h4>
        <pre className="mt-1 max-h-96 overflow-y-auto whitespace-pre-wrap break-words rounded bg-surfaceRaised p-2 text-xs ring-1 ring-line">
          {textOrMissing(call.output)}
        </pre>
      </div>

      <div data-testid="private-archive-call-usage" className="rounded-lg bg-surfaceRaised p-2 ring-1 ring-line">
        <h4 className="text-xs font-medium">用量</h4>
        {usage ? (
          <>
            <p className="text-xs text-inkMuted">
              请求数：{aggregateNum(usage.requests)} · 输入 tokens：{aggregateNum(usage.input_tokens)} · 输出
              tokens：{aggregateNum(usage.output_tokens)}
            </p>
            <p className="text-xs text-inkMuted">汇总计数不区分真实零与未采集；逐请求明细以 Facts 为准。</p>
          </>
        ) : (
          <p className="text-xs text-inkMuted">汇总用量未记录（缺失）。</p>
        )}
        {facts.length > 0 ? (
          <div className="mt-2" data-testid="private-archive-call-facts">
            <p className="text-xs text-inkMuted">逐请求用量明细（{facts.length} 条）</p>
            <ul className="mt-1 space-y-1">
              {facts.map((f, i) => (
                <FactRow key={`${f.request_id || f.message_id || i}`} fact={f} />
              ))}
            </ul>
          </div>
        ) : (
          <p className="mt-1 text-xs text-inkMuted">
            逐请求用量明细未记录（缺失）；旧记录仅有汇总计数时无法区分真实零与未报告。
          </p>
        )}
      </div>

      {tools.length > 0 && (
        <div data-testid="private-archive-call-tools">
          <h4 className="text-xs font-medium text-inkMuted">工具调用（{tools.length}）</h4>
          <ul className="mt-1 space-y-2">
            {tools.map((t, i) => (
              <li key={`${t.name || 'tool'}-${i}`} className="rounded bg-surfaceRaised p-2 ring-1 ring-line">
                <p className="text-xs">工具：{t.name || '未命名'}</p>
                <p className="mt-1 text-xs text-inkMuted">输入</p>
                <pre className="whitespace-pre-wrap break-words text-xs">{textOrMissing(t.input)}</pre>
                <p className="mt-1 text-xs text-inkMuted">输出</p>
                <pre className="whitespace-pre-wrap break-words text-xs">{textOrMissing(t.output)}</pre>
              </li>
            ))}
          </ul>
        </div>
      )}

      {materials.length > 0 && (
        <div data-testid="private-archive-call-materials">
          <h4 className="text-xs font-medium text-inkMuted">读取材料（{materials.length}）</h4>
          <ul className="mt-1 space-y-1 text-xs">
            {materials.map((m, i) => (
              <li key={`${m.ref || 'material'}-${i}`} className="flex flex-wrap items-center gap-2">
                <span>{m.ref || '未记录引用'}</span>
                {typeof m.version === 'number' && <span>v{m.version}</span>}
                {m.digest && <span className="break-all font-mono">{m.digest}</span>}
                <DigestAuthLink
                  conversation={conversation}
                  digest={m.digest}
                  authorized={authorized}
                  attachmentsReady={attachmentsReady}
                />
              </li>
            ))}
          </ul>
        </div>
      )}

      {native.length > 0 && (
        <div data-testid="private-archive-call-native">
          <h4 className="text-xs font-medium text-inkMuted">原生会话原件（{native.length}）</h4>
          <ul className="mt-1 space-y-1 text-xs">
            {native.map((n, i) => (
              <li key={`${n.rel || 'native'}-${i}`} className="flex flex-wrap items-center gap-2">
                <span>{n.rel || '未记录路径'}</span>
                {typeof n.size === 'number' && <span>{n.size} 字节</span>}
                {n.digest && <span className="break-all font-mono">{n.digest}</span>}
                <DigestAuthLink
                  conversation={conversation}
                  digest={n.digest}
                  authorized={authorized}
                  attachmentsReady={attachmentsReady}
                />
              </li>
            ))}
          </ul>
        </div>
      )}
    </div>
  )
}
