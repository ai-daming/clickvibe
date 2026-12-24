// Viewable messages of one actual member instance inside the team detail
// (#841). The collaboration report only carries message locators (parties,
// recorded time, event id); each message body is read on demand through the
// existing authorized /api/logs/event path via LogOriginal. Missing legacy
// locators/bodies stay explicit and an open original is scoped to the exact
// member so switching member or scope never shows another conversation.

import { useState } from 'react'
import type { OpsLocateTarget } from '../ops/contracts'
import LogOriginal from '../ops/LogOriginal'
import type { ReplayConversationMessage } from '../replay/contracts'
import { logTarget } from '../replay/locateTargets'
import { Badge, LocateBtn } from '../replay/ui'
import type { TeamMemberSummary } from './contracts'

function ConversationRow({
  project,
  issue,
  member,
  memberKey,
  message,
  index,
  onLocate,
}: {
  project: string
  issue: string
  member: TeamMemberSummary
  memberKey: string
  message: ReplayConversationMessage
  index: number
  onLocate?: (target: OpsLocateTarget) => void
}) {
  const [open, setOpen] = useState(false)
  const id = (message.id ?? '').trim()
  const time = (message.time ?? '').trim()
  const scopeReady = Boolean(project && issue)
  const canExpand = Boolean(id && scopeReady)
  return (
    <li
      className="min-w-0 space-y-1 rounded-lg bg-surface p-2 ring-1 ring-line"
      data-testid="member-conversation-item"
    >
      <div className="flex flex-wrap items-center gap-2 text-xs text-inkMuted">
        {time ? (
          <time dateTime={time} className="break-all">
            {time}
          </time>
        ) : (
          <span>时间未记录</span>
        )}
        <Badge>消息</Badge>
        <span className="break-all">
          {(message.from || '发送方未记录') + ' → ' + (message.to || '接收方未记录')}
        </span>
      </div>
      {message.missing && (
        <p className="text-xs text-inkMuted">
          原文未保留或不可读（旧记录可能缺少正文或事件 ID），不据此推断消息内容。
        </p>
      )}
      <div className="flex flex-wrap items-center gap-2">
        {canExpand ? (
          <button
            type="button"
            className="rounded border border-line px-2 py-0.5 text-xs hover:text-ink"
            aria-expanded={open}
            onClick={() => setOpen((value) => !value)}
          >
            {open ? '收起原文' : '展开原文'}
          </button>
        ) : id ? (
          <span className="text-xs text-inkMuted">缺少项目或工单范围，无法读取原文。</span>
        ) : (
          <span className="text-xs text-inkMuted">旧记录缺少事件 ID，无法定位原文。</span>
        )}
        <LocateBtn
          label="查找相关消息日志"
          target={logTarget(project, issue, {
            kind: 'message',
            session: member.session,
            agent: member.id,
          })}
          onLocate={onLocate}
        />
      </div>
      {open && canExpand && (
        <LogOriginal
          key={`${memberKey}\u001f${id}`}
          event={{
            id,
            time,
            kind: 'message',
            agent: message.from || '',
            role: '',
            text: '',
            project,
            issue,
            to: message.to,
            session: member.session,
          }}
          index={index}
        />
      )}
    </li>
  )
}

export default function TeamMemberConversation({
  project,
  issue,
  member,
  memberKey,
  conversation,
  onLocate,
}: {
  project: string
  issue: string
  member: TeamMemberSummary
  memberKey: string
  conversation: ReplayConversationMessage[]
  onLocate?: (target: OpsLocateTarget) => void
}) {
  if (conversation.length === 0) return null
  return (
    <section
      aria-label="可见消息原文"
      data-testid="member-conversation"
      className="min-w-0 space-y-2 rounded-lg bg-surfaceRaised p-3 ring-1 ring-line"
    >
      <div className="flex flex-wrap items-center gap-2">
        <h3 className="text-sm font-semibold">可见消息</h3>
        <span className="text-xs text-inkMuted">
          仅该成员参与的已记录消息；正文按需从授权日志原文读取
        </span>
      </div>
      <ol className="space-y-2" key={memberKey}>
        {conversation.map((message, index) => (
          <ConversationRow
            key={`${memberKey}\u001f${message.id ?? ''}\u001f${index}`}
            project={project}
            issue={issue}
            member={member}
            memberKey={memberKey}
            message={message}
            index={index}
            onLocate={onLocate}
          />
        ))}
      </ol>
    </section>
  )
}
