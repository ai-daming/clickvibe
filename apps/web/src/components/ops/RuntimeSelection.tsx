import type { CredentialRefView, CredentialSelectionView, UsageRuntimeExecutionView } from './usageRuntimeContract'
import { executionAttempts } from './runtimeUsageEvidence'

const selectionLabels: Record<string, string> = {
  initial: '初始选择',
  'cooldown-skip': '冷却跳过',
  'failure-switch': '失败切换',
}
const outcomeLabels: Record<string, string> = {
  confirmed: '已有用量证据',
  unreported: '请求已执行，用量缺报',
  failed: '失败',
  unknown: '结果未知',
}
const failureLabels: Record<string, string> = {
  rate_limited: '限流',
  quota_exhausted: '额度耗尽',
  auth_failed: '认证失败',
  timeout: '超时',
  error: '调用错误',
  cooldown_skipped: '冷却跳过',
}
const reasonLabels: Record<string, string> = {
  'pre-archive': '旧归档未记录',
  'unlinked-request': '缺少请求关联证据',
  'session-rotated': '会话复用期间凭据发生变化',
}

export function attributionReason(reason?: string) {
  return reason ? (reasonLabels[reason] ?? reason) : ''
}

export function executionOutcome(execution: UsageRuntimeExecutionView) {
  return [
    outcomeLabels[execution.selection.outcome] ?? '结果未知',
    execution.failure_class && (failureLabels[execution.failure_class] ?? '错误类型未知'),
  ].filter(Boolean).join(' · ')
}

export function credentialText(credential?: CredentialRefView) {
  if (credential?.state === 'identified' && credential.id) {
    return [credential.subject, credential.id].filter(Boolean).join(' · ')
  }
  if (credential?.state === 'unconfigured') return '未配置'
  return credential?.reason ? `未知（${credential.reason}）` : '未知'
}

export function SelectionFacts({
  selection, plan, launchTotals = true,
}: { selection: CredentialSelectionView; plan?: string; launchTotals?: boolean }) {
  return (
    <div className="space-y-1 break-words text-xs">
      <p>
        {selectionLabels[selection.kind] ?? '选择原因未知'} · 候选 {selection.candidate_position + 1}
        {' · '}{outcomeLabels[selection.outcome] ?? '结果未知'}
        {selection.launch.attempt ? ` · 尝试 ${selection.launch.attempt}` : ''}
        {' · 发生于 '}{selection.occurred_at ?? '未知'}
      </p>
      <p>CLI {selection.cli ?? '未知'} · 模型 {selection.model ?? '未知'} · Provider {selection.provider ?? '未知'}</p>
      <p>凭据 {credentialText(selection.credential)} · 当前套餐 {plan ?? '未知'}</p>
      {selection.kind === 'failure-switch' && (
        <p>
          切换方向 {selection.previous_provider ?? '未知'} / {selection.previous_model ?? '未知'}
          {' → '}{selection.provider ?? '未知'} / {selection.model ?? '未知'}
          {' · 原因 '}{selection.switch_reason ?? '未知'}
        </p>
      )}
      {selection.skipped?.map((skip) => (
        <p key={skip.position}>跳过候选 {skip.position + 1} · 原因 {skip.reason ?? '未知'}</p>
      ))}
      {launchTotals && <p>
        {selection.requests === undefined ? '请求数未知' : (
          `请求 ${selection.requests} · 已报告 ${selection.reported ?? 0} · 真实零 ${selection.true_zero ?? 0} · 缺报 ${selection.missing ?? 0}`
        )}
      </p>}
      {(selection.record_key || selection.id) && (
        <p className="break-all text-inkMuted">
          归档 {[selection.record_channel, selection.record_conversation, selection.record_key, selection.id].filter(Boolean).join(' / ')}
        </p>
      )}
    </div>
  )
}

export function ExecutionFacts({ execution }: { execution: UsageRuntimeExecutionView }) {
  const attempts = executionAttempts(execution)
  return (
    <div className="space-y-2">
      <p className="text-sm font-medium">
        最终观测：{executionOutcome(execution)}
        {' · '}{attempts.length} 条尝试记录
      </p>
      {execution.end_outcome && (
        <p className="break-words text-xs text-inkMuted">
          终止结果 {execution.end_outcome}
          {execution.end_cause && ` · 终止原因 ${execution.end_cause}`}
          {' · 主用切换原因保留在各尝试记录中'}
        </p>
      )}
      <ol className="space-y-2">
        {attempts.map((attempt, index) => (
          <li key={index} className="rounded border border-line p-2">
            <SelectionFacts
              selection={attempt}
              plan={index === attempts.length - 1 ? execution.plan_name || execution.plan_id : undefined}
            />
          </li>
        ))}
      </ol>
    </div>
  )
}
