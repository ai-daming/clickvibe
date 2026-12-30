import type { LogEventView } from '../api/types'
import { formatInstant } from './team/format'

const technicalKinds = new Map([
  ['original', '归档文件'], ['journal', '执行日志'], ['tool_call', '工具调用'],
  ['tool_result', '工具结果'], ['command', '执行命令'], ['profile', '成员配置'],
])

const eventNames = new Map([
  ['note', '工作记录'], ['progress', '工作进展'], ['start', '开始工作'],
  ['worker_started', '开始执行'], ['assign', '分配任务'], ['message', '团队消息'],
  ['done', '完成任务'], ['failure', '执行失败'], ['stop', '停止执行'],
  ['decision', '评审结论'], ['adopt', '采纳改动'], ['artifact', '交付材料'],
  ['review', '评审'], ['approval', '审批'], ['worker_answer', '成员回复'],
])

const agentNames = new Map([
  ['system', '系统'], ['team', '团队'], ['lead', '负责人'], ['worker', '开发成员'], ['reviewer', '评审成员'],
])

function describeEvent(event: LogEventView) {
  const raw = event.summary || event.text || ''
  const name = event.member?.name || agentNames.get(event.agent) || event.agent
  if (event.kind === 'note') {
    if (raw.startsWith('development progress save failed')) {
      const historyMismatch = /Worker (\d+) start is not an ancestor of Worker \1 head/.test(raw)
      const text = historyMismatch
        ? '未能保存开发进度。一名开发成员的代码改动没有基于开工时的版本。'
        : '开发进度保存失败。'
      return { name, label: '保存开发进度', text }
    }
    if (raw.startsWith('development progress saved for ')) {
      return { name, label: '保存开发进度', text: '开发进度已保存。' }
    }
    const done = raw.match(/^worker (\S+) done:\s*([\s\S]+)/)
    if (done) return { name: done[1], label: '完成任务', text: done[2].replace(/ \(commits: [^)]*\) \(item .*?, round \d+\)$/, '') }
  }
  const label = technicalKinds.get(event.kind) || eventNames.get(event.kind) || event.kind || '事件'
  return { name, label, text: raw }
}

type QuoteEvent = (id: string, label: string) => void

function EventList({ events, onQuote }: { events: LogEventView[]; onQuote: QuoteEvent }) {
  return (
    <ul className="mt-2 space-y-2">
      {events.map((event) => {
        const { name, label, text } = describeEvent(event)
        const raw = event.summary || event.text
        return (
          <li key={event.id} className="rounded-lg bg-surface px-2 py-1.5 [overflow-wrap:anywhere]">
            <p className="text-xs text-inkMuted">
              {[formatInstant(event.time), name, label].filter(Boolean).join(' · ')}
            </p>
            <p className="mt-0.5 whitespace-pre-wrap">{text}</p>
            {raw && raw !== text && (
              <details className="mt-1 text-xs text-inkMuted">
                <summary className="cursor-pointer">查看原始记录</summary>
                <p className="whitespace-pre-wrap">{raw}</p>
              </details>
            )}
            {!!event.commits?.length && (
              <p className="mt-0.5 text-xs text-inkMuted">提交：{event.commits.map((commit) => commit.slice(0, 12)).join('、')}</p>
            )}
            <button
              type="button"
              className="cv-button mt-1"
              data-testid={`ticket-quote-event-${event.id}`}
              onClick={() => onQuote(event.id, label)}
            >
              引用此事件提问
            </button>
          </li>
        )
      })}
    </ul>
  )
}

export function TicketEvents({ events, onQuote }: { events: LogEventView[]; onQuote: QuoteEvent }) {
  const work = events.filter(event => !technicalKinds.has(event.kind))
  const technical = events.filter(event => technicalKinds.has(event.kind))
  return (
    <>
      {work.length > 0 && <EventList events={work} onQuote={onQuote} />}
      {technical.length > 0 && (
        <details className="mt-2">
          <summary className="cursor-pointer text-sm text-inkMuted">技术记录 · {technical.length} 条</summary>
          <EventList events={technical} onQuote={onQuote} />
        </details>
      )}
    </>
  )
}
