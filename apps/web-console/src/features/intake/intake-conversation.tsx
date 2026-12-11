import { Button } from '@/components/ui/button'
import { redactSecrets, toSingleLine } from '@/lib/api-error'
import type { Run, Session } from './intake-api'

const ACTION_LABELS: Record<string, string> = {
  confirm: '确认建单',
  pause: '暂停',
  cancel: '取消',
  resume: '恢复',
  reuse: '复用',
  new: '新建',
}

const STATUS_LABELS: Record<string, string> = {
  collecting: '收集信息中',
  processing: '处理中',
  awaiting_confirmation: '等待确认',
  awaiting_duplicate: '等待选择沿用或新建',
  awaiting_preflight: '等待预检',
  paused: '已暂停',
  completed: '已完成',
  cancelled: '已取消',
  retrying: '自动重试中，无需操作',
  write_unknown: '写入结果待管理员核对',
}

function statusText(status: string): string {
  if (Object.hasOwn(STATUS_LABELS, status)) return STATUS_LABELS[status] ?? status
  return `状态：${status}`
}

const RUN_PHASE_LABELS: Record<string, string> = {
  clarification: '需求澄清',
  summary: '建单摘要',
  dedupe: '查重核对',
}

const RUN_STATUS_LABELS: Record<string, string> = {
  running: '进行中',
  ok: '完成',
  failed: '失败',
  interrupted: '已中断',
}

function runLine(run: Run): string {
  const phase = RUN_PHASE_LABELS[run.phase] ?? run.phase
  const status = RUN_STATUS_LABELS[run.status] ?? run.status
  const parts = [`${phase} ${status}`]
  const tool = [run.backend, run.provider].filter(Boolean).join('/')
  if (tool) parts.push(tool)
  if (run.model && run.actual_model && run.actual_model !== run.model) {
    parts.push(`配置 ${run.model}`, `实际 ${run.actual_model}`)
  } else if (run.model && !run.actual_model) {
    parts.push(`配置 ${run.model}`, '实际 未报告')
  } else if (run.actual_model) {
    parts.push(`实际 ${run.actual_model}`)
  }
  parts.push(`输入 Token ${run.tokens_in ?? '未报告'}`, `输出 Token ${run.tokens_out ?? '未报告'}`)
  if (run.started_at && run.finished_at && run.finished_at >= run.started_at) {
    parts.push(`${Math.round((run.finished_at - run.started_at) / 1000)}s`)
  }
  if (run.cause) parts.push(redactSecrets(toSingleLine(run.cause)).slice(0, 300))
  return parts.join(' · ')
}

function safeIssueUrl(raw: unknown): string | null {
  if (typeof raw !== 'string') return null
  let url: URL
  try {
    url = new URL(raw)
  } catch {
    return null
  }
  if (url.protocol !== 'https:') return null
  if (url.username || url.password) return null
  if (url.host !== 'github.com') return null
  const parts = url.pathname.split('/').filter(Boolean)
  if (parts.length !== 4 || parts[2] !== 'issues') return null
  if (!/^\d+$/.test(parts[3] ?? '')) return null
  return url.toString()
}

export function IntakeConversation({
  session,
  disabled,
  onAction,
}: {
  session: Session
  disabled: boolean
  onAction: (kind: string) => void
}) {
  const messages = Array.isArray(session.messages) ? session.messages : []
  const actions = (Array.isArray(session.actions) ? session.actions : []).filter((a: string) =>
    Object.hasOwn(ACTION_LABELS, a),
  )
  const issueUrl = safeIssueUrl(session.issue_url)
  const errorText = session.error ? redactSecrets(toSingleLine(String(session.error))).slice(0, 300) : null

  return (
    <div className="flex flex-col gap-3 rounded-md border border-border bg-background p-3">
      <div role="status" className="text-sm font-medium text-foreground">
        {statusText(session.status)}
      </div>

      {errorText ? (
        <div role="alert" className="rounded border border-border bg-muted p-2 text-xs break-all text-muted-foreground">
          {errorText}
        </div>
      ) : null}

      <div className="flex flex-col gap-2">
        {messages.map((m) => (
          <div key={m.id} className="rounded border border-border bg-muted p-2">
            <div className="text-xs text-muted-foreground">{m.role === 'user' ? '你' : '助手'}</div>
            <div className="whitespace-pre-wrap break-words text-sm text-foreground">{String(m.text ?? '')}</div>
            {Array.isArray(m.attachments) && m.attachments.length > 0 ? (
              <ul className="mt-1 list-disc pl-4">
                {m.attachments.map((a, j) => (
                  <li key={`${a.name}:${j}`} className="text-xs text-muted-foreground">
                    {String(a.name ?? '')}
                  </li>
                ))}
              </ul>
            ) : null}
          </div>
        ))}
      </div>

      {issueUrl ? (
        <a
          href={issueUrl}
          target="_blank"
          rel="noreferrer"
          title={session.issue_key ?? undefined}
          className="text-sm underline text-foreground"
        >
          查看 Issue
        </a>
      ) : null}

      {Array.isArray(session.runs) && session.runs.length > 0 ? (
        <ul className="flex flex-col gap-1 rounded border border-border bg-muted p-2">
          {session.runs.map((run, i) => (
            <li key={`${run.phase}:${run.started_at ?? i}`} className="text-xs break-all text-muted-foreground">
              {runLine(run)}
            </li>
          ))}
        </ul>
      ) : null}

      {actions.length > 0 ? (
        <div className="flex flex-wrap gap-2">
          {actions.map((a) => (
            <Button
              key={a}
              variant={a === 'confirm' ? 'default' : 'outline'}
              disabled={disabled}
              onClick={() => onAction(a)}
            >
              {ACTION_LABELS[a]}
            </Button>
          ))}
        </div>
      ) : null}
    </div>
  )
}

export default IntakeConversation
