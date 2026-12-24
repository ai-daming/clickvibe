import { useState } from 'react'
import { ApiError, apiGet } from '../../api/client'
import type { ReplayApproval, ReplayReport } from '../replay/contracts'
import { parseTimelinePage, type ReplayLogEvent, type TimelinePage } from '../replay/logEvents'
import { parseReplayReport } from '../replay/parse'
import type { RuntimeViewProps } from './contracts'
import { Kv } from './RuntimePresentation'
import { formatTime, hasOwn, isDateString } from './runtimeModel'

type SourceActions = Pick<RuntimeViewProps, 'onOpenIssue' | 'onLocate'>

type Read<T> =
  | { state: 'idle' | 'loading' }
  | { state: 'loaded'; value: T }
  | { state: 'failed'; error: string }

const APPROVAL_LOGS = '/api/logs?kind=approve&page=1'
const actionButton = 'min-h-8 rounded-md border border-line px-2 py-1 text-xs text-accent hover:bg-surface'

function failureDetail(error: unknown): string {
  return error instanceof ApiError ? error.message : '返回的数据异常'
}

export default function AuditDecisions({ onOpenIssue, onLocate }: SourceActions) {
  const [read, setRead] = useState<Read<TimelinePage>>({ state: 'idle' })
  const page = read.state === 'loaded' ? read.value : undefined
  const events = page?.events.filter(event => event.kind === 'approve' && event.role === 'human') ?? []
  const incomplete = page && (page.complete !== true || page.dropped > 0 || Boolean(page.incomplete?.length))

  async function load() {
    setRead({ state: 'loading' })
    try {
      const raw = await apiGet<unknown>(APPROVAL_LOGS)
      setRead({ state: 'loaded', value: parseTimelinePage(raw) })
    } catch (error) {
      setRead({ state: 'failed', error: failureDetail(error) })
    }
  }

  return (
    <section aria-label="人工审批记录" className="space-y-3 rounded-lg bg-surfaceRaised p-3 ring-1 ring-line">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h3 className="text-sm font-semibold">人工审批记录</h3>
        <button type="button" className={actionButton} disabled={read.state === 'loading'} onClick={() => void load()}>
          {read.state === 'failed' ? '重试读取审批日志' : page ? '刷新审批日志' : '读取人工审批记录'}
        </button>
      </div>
      {read.state === 'loading' && <p role="status" className="text-sm text-inkMuted">正在读取人工审批日志…</p>}
      {read.state === 'failed' && (
        <p role="alert" className="break-words text-sm text-danger">
          人工审批日志读取失败。全部项目 · GET {APPROVAL_LOGS} · {read.error}
        </p>
      )}
      {incomplete && page ? (
        <div className="space-y-1 break-words text-sm text-danger">
          <p>人工审批日志未完整读取。全部项目 · GET {APPROVAL_LOGS}</p>
          {page.incomplete?.map((gap, index) => (
            <p key={index} className="text-xs">
              {gap.scope === '*' ? '系统范围' : gap.scope} · <span>{gap.reason}</span>
            </p>
          ))}
        </div>
      ) : page && !events.length && <p className="text-sm text-inkMuted">本次未查到人工审批记录。</p>}
      {events.map(event => (
        <ApprovalAction
          key={JSON.stringify([event.project, event.issue, event.id])}
          event={event}
          onOpenIssue={onOpenIssue}
          onLocate={onLocate}
        />
      ))}
      {page?.nextCursor && onLocate && (
        <button type="button" className={actionButton} onClick={() => onLocate({ view: 'logs', locate: { project: '', kind: 'approve' } })}>
          在原始日志查看更多审批记录
        </button>
      )}
    </section>
  )
}

const ACTION_OUTCOMES: Record<string, string> = {
  accepted: '审批动作已受理',
  rejected: '审批动作被拒绝',
  failed: '审批动作失败',
}

function ApprovalAction({ event, onOpenIssue, onLocate }: SourceActions & { event: ReplayLogEvent }) {
  const { project, issue, candidate, audit } = event
  const [read, setRead] = useState<Read<ReplayApproval | undefined>>({ state: 'idle' })
  const target = project && issue ? { project, issue } : undefined
  const scope = target ? `${target.project} #${target.issue}` : '未归属 · 系统范围'
  const outcome = audit?.outcome
  const source = audit?.source === 'feishu' ? '飞书' : audit?.source === 'web' ? '网页控制台' : audit?.source
  const canCheck = Boolean(target && candidate && outcome === 'accepted' && audit?.source && (audit.message_id || audit.request_id))

  async function checkReceipt() {
    if (!target) return
    setRead({ state: 'loading' })
    const path = `/api/logs/collaboration?${new URLSearchParams(target)}`
    try {
      const raw = await apiGet<unknown>(path)
      const report = parseReplayReport(raw, target.project, target.issue)
      if (!report) throw new Error('invalid collaboration report')
      const receipt = matchingApproval(event, report)
      if (!receipt && report.notes.length) throw new Error('incomplete collaboration report')
      setRead({ state: 'loaded', value: receipt })
    } catch (error) {
      setRead({ state: 'failed', error: failureDetail(error) })
    }
  }

  return (
    <article aria-label={scope} className="min-w-0 space-y-2 rounded-md bg-surface px-3 py-2 ring-1 ring-line">
      <div className="flex flex-wrap items-center gap-x-2 gap-y-1 text-sm">
        <h4 className="break-all font-medium">{scope}</h4>
        <span>{outcome && hasOwn(ACTION_OUTCOMES, outcome) ? ACTION_OUTCOMES[outcome] : '审批动作结果未确认'}</span>
        {isDateString(event.time) && <span className="text-xs text-inkMuted">{formatTime(event.time)}</span>}
      </div>
      <div className="grid gap-x-3 gap-y-1 sm:grid-cols-2">
        <Kv label="候选" value={candidate || '未记录'} />
        {source && <Kv label="渠道" value={source} />}
        {audit?.request_id && <Kv label="请求标识" value={audit.request_id} />}
        {audit?.message_id && <Kv label={audit.source === 'feishu' ? '原始卡片消息' : '来源消息'} value={audit.message_id} />}
      </div>
      <div className="flex flex-wrap gap-2">
        {target && (
          <button type="button" className={actionButton} onClick={() => onOpenIssue(target.project, target.issue)}>
            打开来源工单
          </button>
        )}
        {target && audit?.message_id && onLocate && (
          <button type="button" className={actionButton} onClick={() => onLocate({
            view: 'logs', locate: { ...target, messageId: audit.message_id },
          })}>
            按原始消息定位日志
          </button>
        )}
        {target && !audit?.message_id && candidate && onLocate && (
          <button type="button" className={actionButton} onClick={() => onLocate({
            view: 'logs', locate: { ...target, kind: 'approve', candidate },
          })}>
            按候选定位审批日志
          </button>
        )}
        {target && candidate && onLocate && (
          <button type="button" className={actionButton} onClick={() => onLocate({
            view: 'logs', locate: { ...target, kind: 'channel', candidate },
          })}>
            查看候选渠道回执日志
          </button>
        )}
        {canCheck && (
          <button type="button" className={actionButton} disabled={read.state === 'loading'} onClick={() => void checkReceipt()}>
            {read.state === 'failed' ? '重试核对批准凭据' : '核对批准凭据'}
          </button>
        )}
      </div>
      {!canCheck && <p className="text-xs text-inkMuted">未记录可关联的批准回执。</p>}
      {read.state === 'loading' && <p role="status" className="text-sm text-inkMuted">正在核对批准凭据…</p>}
      {read.state === 'failed' && (
        <p role="alert" className="break-words text-sm text-danger">
          批准凭据读取失败。{scope} · GET /api/logs/collaboration · {read.error}
        </p>
      )}
      {read.state === 'loaded' && (
        read.value ? <ApprovalReceipt receipt={read.value} />
          : <p className="text-sm text-inkMuted">未找到与此动作匹配的批准回执。</p>
      )}
    </article>
  )
}

// The action log can be written before the approval is persisted. Only a
// matching credential in the exact issue's collaboration report confirms it.
// A queue recheck can carry the original credential after delivery is cleared.
function matchingApproval(event: ReplayLogEvent, { delivery, lane }: ReplayReport): ReplayApproval | undefined {
  const audit = event.audit
  if (!event.candidate || !audit?.source || !(audit.request_id || audit.message_id)) return undefined
  return [delivery?.approval, ...(delivery?.approvals ?? []), lane?.approval].find(receipt =>
    receipt && receipt.head === event.candidate
    && receipt.source === audit.source
    && (!audit.actor || receipt.actor === audit.actor)
    && (!audit.request_id || receipt.request_id === audit.request_id)
    && (!audit.message_id || receipt.message_id === audit.message_id),
  )
}

function ApprovalReceipt({ receipt }: { receipt: ReplayApproval }) {
  return (
    <div className="space-y-1 rounded-md bg-surfaceRaised p-2 text-sm ring-1 ring-line">
      <p className="font-medium">已核实批准凭据</p>
      {receipt.base && <Kv label="批准绑定基线" value={receipt.base} />}
      {receipt.actor && <Kv label="批准操作者" value={receipt.actor} />}
      {receipt.message_id && <Kv label="凭据绑定的消息" value={receipt.message_id} />}
      {receipt.request_id && <Kv label="凭据绑定的请求" value={receipt.request_id} />}
    </div>
  )
}
