import type { OpsViewProps } from './contracts'
import { hasRequestEvidence } from './runtimeUsageEvidence'
import { attributionReason, SelectionFacts } from './RuntimeSelection'
import type { CredentialSelectionView } from './usageRuntimeContract'
import UsageOriginal from './UsageOriginal'
import UsagePrivateArchive from './UsagePrivateArchive'
import {
  basisText,
  costAmountText,
  dateText,
  detailLocatorRangeText,
  dimText,
  factState,
  isFallbackSwitch,
  originalCitationText,
  rawUsageText,
  recordLocatorText,
  stateLabel,
  teamRecordLogLocate,
  tokenText,
  type UsageDetailView,
} from './usageModel'

// One request of the usage drill-down (issue #646): the deduplicated fact
// with its token/cost evidence, failure + fallback-switch facts, archived
// record locator and original anchors. Original access is loaded on
// demand only; private Intake archive reads stay inside the owner-only
// UsagePrivateArchive component. Every absent field is shown as unrecorded,
// never as zero or a guessed link.

interface UsageDetailCardProps {
  detail: UsageDetailView
  selections?: CredentialSelectionView[]
  onLocate?: OpsViewProps['onLocate']
  onOpenIssue?: OpsViewProps['onOpenIssue']
}

export default function UsageDetailCard({
  detail,
  selections,
  onLocate,
  onOpenIssue,
}: UsageDetailCardProps) {
  const f = detail.fact
  const state = factState(f)
  const recordChannel = (detail.record_channel ?? '').trim()
  const isTeam = recordChannel === 'team'
  // Any recorded non-team archive channel is handed to the private archive
  // view, which explains channel rules and missing locator fields without
  // ever borrowing the currently selected project.
  const isPrivate = !isTeam && recordChannel !== ''
  const logLocate = teamRecordLogLocate(detail)
  const raw = rawUsageText(f.raw_usage)
  const switchFacts = isFallbackSwitch(f)
  const selection = detail.credential_attribution === 'known' && detail.credential_selection
    ? selections?.find((entry) => entry.id === detail.credential_selection && hasRequestEvidence(detail, entry))
    : undefined
  const reason = attributionReason(detail.credential_attribution_reason)

  const requestBits: string[] = []
  if (f.request_id) requestBits.push(`请求 ${f.request_id}`)
  if (f.message_id) requestBits.push(`消息 ${f.message_id}`)
  if (f.native_session_id) requestBits.push(`原生会话 ${f.native_session_id}`)
  if (f.api) requestBits.push(`API ${f.api}`)
  if (f.stop_reason) requestBits.push(`停止原因 ${f.stop_reason}`)
  if (typeof f.index === 'number') requestBits.push(`序号 ${f.index}`)

  return (
    <li
      className="min-w-0 rounded-lg bg-surfaceRaised p-3 ring-1 ring-line"
      data-testid="usage-detail"
    >
      <div className="flex flex-wrap items-center gap-2 text-xs text-inkMuted">
        <span>{dateText(detail.date)}</span>
        <span className="rounded bg-surface px-1.5 py-0.5 font-mono">{stateLabel(state)}</span>
        {f.is_error === true && (
          <span className="rounded bg-danger/10 px-1.5 py-0.5 text-danger">失败</span>
        )}
        {switchFacts && (
          <span className="rounded bg-accentSoft px-1.5 py-0.5 text-accent">
            失败切换尝试 {f.attempt && f.attempt > 0 ? f.attempt : '未记录'}
          </span>
        )}
        <span>
          {[detail.project, detail.issue].filter(Boolean).join(' # ') || '项目/工单未记录'}
        </span>
        <span>渠道 {dimText(detail.channel)}</span>
        <span>角色 {dimText(detail.role)}</span>
        <span>成员 {dimText(detail.agent)}</span>
        <span>设备 {dimText(detail.device)}</span>
        <span>CLI {dimText(detail.cli || f.cli)}</span>
        <span>供应商 {dimText(f.provider)}</span>
        <span>模型 {dimText(f.model)}</span>
      </div>

      <dl className="mt-2 grid grid-cols-2 gap-x-4 gap-y-1 text-xs sm:grid-cols-4">
        <div>
          <dt className="text-inkMuted">输入 tokens</dt>
          <dd>{tokenText(f.input_tokens)}</dd>
        </div>
        <div>
          <dt className="text-inkMuted">输出 tokens</dt>
          <dd>{tokenText(f.output_tokens)}</dd>
        </div>
        <div>
          <dt className="text-inkMuted">缓存读</dt>
          <dd>{tokenText(f.cache_read_tokens)}</dd>
        </div>
        <div>
          <dt className="text-inkMuted">缓存写</dt>
          <dd>{tokenText(f.cache_write_tokens)}</dd>
        </div>
      </dl>

      {detail.credential_attribution && (
        <section aria-label="请求运行归属" className="mt-2 space-y-1 rounded border border-line p-2 text-xs">
          {selection ? <SelectionFacts selection={selection} plan={detail.plan_name || detail.plan_id} launchTotals={false} /> : (
            <p>凭据与套餐归属未知{reason && ` · ${reason}`}</p>
          )}
        </section>
      )}

      <div className="mt-2 space-y-1 text-xs">
        <p data-testid="usage-detail-cost">
          费用：
          {f.cost === undefined || f.cost === null ? (
            <span>未报告（未知）</span>
          ) : (
            <span>
              {costAmountText(f.cost)} · 依据 {basisText(f.cost.basis)}
              {f.cost.source ? ` · 来源 ${f.cost.source}` : ' · 来源未记录'}
              {f.cost.pricing_version ? ` · 定价版本 ${f.cost.pricing_version}` : ''}
            </span>
          )}
        </p>
        <p data-testid="usage-detail-error">
          错误标记：
          {f.is_error === true ? '是（失败）' : f.is_error === false ? '否' : '未记录'}
          {f.error_kind ? ` · 错误类型 ${f.error_kind}` : ''}
        </p>
        {switchFacts ? (
          <p data-testid="usage-detail-switch">
            失败切换：尝试序号 {f.attempt && f.attempt > 0 ? f.attempt : '未记录'} · 切换前{' '}
            {dimText(f.previous_provider)} / {dimText(f.previous_model)} · 切换原因{' '}
            {f.switch_reason?.trim() || '未记录'}
          </p>
        ) : (
          <p className="text-inkMuted" data-testid="usage-detail-no-switch">
            切换记录：未记录（不据此判断首次尝试）
          </p>
        )}
        {requestBits.length > 0 && (
          <p className="break-words text-inkMuted">请求标识：{requestBits.join(' · ')}</p>
        )}
        <p className="break-words text-inkMuted">
          发生时间：{f.occurred_at?.trim() || '未知时间'}
        </p>
        <p data-testid="usage-detail-record" className="break-words text-inkMuted">
          {recordLocatorText(detail)}
        </p>
        {detail.record_event_id && (
          <p className="break-all font-mono text-inkMuted">
            原件事件 {detail.record_event_id}
          </p>
        )}
        {(detail.record_digest || detail.record_rel) && (
          <p className="break-all font-mono text-inkMuted">
            {detail.record_rel ? `原件文件 ${detail.record_rel}` : '原件文件未记录'}
            {detail.record_digest ? ` · 摘要 ${detail.record_digest}` : ' · 摘要未记录'}
          </p>
        )}
      </div>

      <p className="mt-2 break-words text-xs" data-testid="usage-original-citation">
        原件引用：{originalCitationText(f)}
      </p>

      {raw ? (
        <details className="mt-2 text-xs">
          <summary className="cursor-pointer">原始用量记录 (raw_usage)</summary>
          <pre className="mt-1 max-h-64 overflow-auto whitespace-pre-wrap break-all rounded bg-surface p-2">
            {raw}
          </pre>
        </details>
      ) : (
        <p className="mt-1 text-xs text-inkMuted">原始用量记录：未记录</p>
      )}

      {(onLocate && logLocate) || (onOpenIssue && detail.project && detail.issue) ? (
        <div className="mt-2 flex flex-wrap items-center gap-2 text-xs">
          {onOpenIssue && detail.project && detail.issue && (
            <button
              type="button"
              className="rounded border border-line px-2 py-0.5 hover:text-ink"
              onClick={() => onOpenIssue(detail.project as string, (detail.issue as string).replace(/^#/, ''))}
            >
              打开工单
            </button>
          )}
          {onLocate && logLocate && (
            <button
              type="button"
              data-testid="usage-to-logs"
              className="rounded border border-line px-2 py-0.5 hover:text-ink"
              title={
                detail.record_digest
                  ? '按已记录的归档原件摘要精确定位原始日志'
                  : '按启动 session 在原始日志正文中做子串搜索，可能命中同名记录或非目标字段，仅作线索'
              }
              onClick={() => onLocate({ view: 'logs', locate: logLocate })}
            >
              {detail.record_digest
                ? '在原始日志中定位该归档原件'
                : '在原始日志中搜索该启动记录（线索，非唯一）'}
            </button>
          )}
        </div>
      ) : null}

      {isTeam && (
        <UsageOriginal
          project={detail.project}
          issue={detail.issue}
          recordEventId={detail.record_event_id}
          recordDigest={detail.record_digest}
          recordRel={detail.record_rel}
          recordChannel={detail.record_channel}
          recordConversation={detail.record_conversation}
          recordKey={detail.record_key}
          recordKind={detail.record_kind}
          factFile={f.file}
          factLine={f.line}
        />
      )}
      {isPrivate && (
        <div className="mt-2">
          <UsagePrivateArchive
            recordChannel={detail.record_channel}
            recordConversation={detail.record_conversation}
            recordKey={detail.record_key}
            recordKind={detail.record_kind}
            callKind={detail.call_kind}
            project={detail.project}
            issue={detail.issue}
            recordTime={detail.record_time}
          />
        </div>
      )}
      {!isTeam && !isPrivate && (
        <p className="mt-2 text-xs text-inkMuted" data-testid="usage-original-missing-basis">
          原件定位依据缺失：该记录未提供可核验的归档范围。可定位范围：
          {detailLocatorRangeText(detail)}。
        </p>
      )}
    </li>
  )
}
