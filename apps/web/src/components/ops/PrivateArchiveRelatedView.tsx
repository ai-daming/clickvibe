// Related-record presentation for the Web private archive drill-down
// (#646): the located target record body (message/draft/decision/attachment)
// and the conversation's on-demand message, decision/receipt and attachment
// lists. All output is plain React text, never interpreted as HTML.

import type { ReactNode } from 'react'
import { CallBody } from './PrivateArchiveCallView'
import { DigestAuthLink, textOrMissing } from './PrivateArchiveShared'
import type {
  ArchiveIndex,
  PrivateArchiveAttachment,
  PrivateArchiveCall,
  PrivateArchiveDecision,
  PrivateArchiveDraft,
  PrivateArchiveMessage,
  PrivateArchiveRecord,
} from './privateArchiveModel'

const MAX_RELATED_ROWS = 200

function MessageBody({
  message,
  conversation,
  byKey,
  authorized,
  relatedReady,
}: {
  message: PrivateArchiveMessage
  conversation: string
  byKey: Map<string, PrivateArchiveRecord>
  authorized: Map<string, PrivateArchiveRecord>
  relatedReady: boolean
}) {
  const refs = Array.isArray(message.attachments) ? message.attachments : []
  const direction =
    message.direction === 'in' ? '用户输入' : message.direction === 'out' ? '会话回复' : '未记录'
  return (
    <div className="space-y-1 text-sm">
      <p className="text-xs text-inkMuted">
        方向：{direction} · 发送者：{message.sender || '未记录'}
      </p>
      <pre className="whitespace-pre-wrap break-words rounded bg-surfaceRaised p-2 text-xs ring-1 ring-line">
        {textOrMissing(message.text)}
      </pre>
      {message.raw && (
        <p className="break-all text-xs text-inkMuted">
          原始会话引用：<span className="font-mono">{message.raw}</span>
        </p>
      )}
      {refs.length > 0 && (
        <ul className="space-y-1 text-xs" data-testid="private-archive-message-attachments">
          {refs.map((ref) => {
            if (!relatedReady) {
              return (
                <li key={ref} className="text-inkMuted">
                  附件引用 {ref}：归档附件记录尚未完整加载，无法确认原件。
                </li>
              )
            }
            const rec = byKey.get(ref)
            if (!rec) {
              return (
                <li key={ref} className="text-inkMuted">
                  附件引用 {ref}：本会话归档中未找到对应附件记录。
                </li>
              )
            }
            if (!rec.attachment) {
              return (
                <li key={ref} className="text-inkMuted">
                  附件引用 {ref}：{rec.missing ? `原件缺失：${rec.missing}` : '无附件载荷（缺失）'}。
                </li>
              )
            }
            const a = rec.attachment
            return (
              <li key={ref} className="flex flex-wrap items-center gap-2">
                <span>附件引用 {ref} · {a.name || '未命名'}</span>
                {a.digest && <span className="break-all font-mono">{a.digest}</span>}
                <DigestAuthLink
                  conversation={conversation}
                  digest={a.digest}
                  authorized={authorized}
                  attachmentsReady={relatedReady}
                />
              </li>
            )
          })}
        </ul>
      )}
    </div>
  )
}

function DraftBody({ draft }: { draft: PrivateArchiveDraft }) {
  const duplicates = Array.isArray(draft.duplicates) ? draft.duplicates : []
  return (
    <div className="space-y-1 text-sm">
      <p className="text-xs text-inkMuted">
        草案版本：{typeof draft.version === 'number' ? `v${draft.version}` : '未记录'} · 请求：
        {draft.request_id || '未记录'}
      </p>
      <p className="text-sm">标题：{draft.title || '未记录'}</p>
      <pre className="whitespace-pre-wrap break-words rounded bg-surfaceRaised p-2 text-xs ring-1 ring-line">
        {textOrMissing(draft.body)}
      </pre>
      {duplicates.length > 0 && (
        <p className="text-xs text-inkMuted">
          疑似重复：
          {duplicates.map((d) => `${d.id || '未知'}#${d.title || ''}`).join('、')}
        </p>
      )}
    </div>
  )
}

const ACTION_LABELS: Record<string, string> = {
  confirm: '确认建单',
  refuse: '拒绝',
  reuse: '复用已有工单',
  start: '开始开发',
  create: '直接建单',
}

const OUTCOME_LABELS: Record<string, string> = {
  created: '已建单',
  reused: '已复用',
  refused: '已拒绝',
  pending: '待处理',
  write_unknown: '写入结果未知（待核对）',
}

function DecisionBody({ decision }: { decision: PrivateArchiveDecision }) {
  const action = decision.action
    ? `${ACTION_LABELS[decision.action] || decision.action}（${decision.action}）`
    : '未记录'
  const outcome = decision.outcome
    ? `${OUTCOME_LABELS[decision.outcome] || decision.outcome}（${decision.outcome}）`
    : '未记录'
  return (
    <div className="space-y-1 text-sm" data-testid="private-archive-decision-body">
      <p className="text-xs text-inkMuted">
        动作：{action} · 操作者：{decision.actor || '未记录'} · 草案版本：
        {typeof decision.draft_version === 'number' ? `v${decision.draft_version}` : '未记录'} · 工单：
        {decision.issue || '未关联'} · 请求：{decision.request_id || '未记录'} · 结果：{outcome}
      </p>
      {typeof decision.text === 'string' && (
        <pre className="whitespace-pre-wrap break-words rounded bg-surfaceRaised p-2 text-xs ring-1 ring-line">
          {textOrMissing(decision.text)}
        </pre>
      )}
    </div>
  )
}

function AttachmentBody({
  attachment,
  record,
  conversation,
  authorized,
  relatedReady,
}: {
  attachment: PrivateArchiveAttachment | null | undefined
  record: PrivateArchiveRecord
  conversation: string
  authorized: Map<string, PrivateArchiveRecord>
  relatedReady: boolean
}) {
  if (!attachment) {
    return (
      <p className="text-xs text-inkMuted">
        {record.missing ? `原件缺失：${record.missing}` : '该附件记录没有原件载荷（缺失）。'}
      </p>
    )
  }
  return (
    <div className="space-y-1 text-sm">
      <p className="text-xs text-inkMuted">
        附件：{attachment.name || '未命名'} · 类型：{attachment.content_type || '未识别'} · 大小：
        {typeof attachment.size === 'number' ? `${attachment.size} 字节` : '未记录'}
      </p>
      <p className="break-all text-xs text-inkMuted">
        摘要：<span className="font-mono">{attachment.digest || '未记录'}</span>
      </p>
      {record.missing && (
        <p role="note" className="text-xs text-danger">
          记录标记缺失：{record.missing}
        </p>
      )}
      <p className="text-xs">
        <DigestAuthLink
          conversation={conversation}
          digest={attachment.digest}
          authorized={authorized}
          attachmentsReady={relatedReady}
        />
      </p>
    </div>
  )
}

function recordMissingNote(record: PrivateArchiveRecord) {
  if (!record.missing) return null
  return (
    <p role="note" className="text-xs text-danger" data-testid="private-archive-missing-gap">
      原件缺失：{record.missing}
    </p>
  )
}

export function TargetArchiveRecord({
  record,
  conversation,
  byKey,
  authorized,
  relatedReady,
}: {
  record: PrivateArchiveRecord
  conversation: string
  byKey: Map<string, PrivateArchiveRecord>
  authorized: Map<string, PrivateArchiveRecord>
  relatedReady: boolean
}) {
  let body: ReactNode
  if (record.kind === 'call') {
    body = record.call ? (
      <CallBody
        call={record.call}
        conversation={conversation}
        authorized={authorized}
        attachmentsReady={relatedReady}
      />
    ) : (
      <p className="text-xs text-inkMuted">该调用记录没有可展示的原文载荷（缺失）。</p>
    )
  } else if (record.kind === 'message') {
    body = record.message ? (
      <MessageBody
        message={record.message}
        conversation={conversation}
        byKey={byKey}
        authorized={authorized}
        relatedReady={relatedReady}
      />
    ) : (
      <p className="text-xs text-inkMuted">该消息记录没有可展示的原文载荷（缺失）。</p>
    )
  } else if (record.kind === 'draft') {
    body = record.draft ? (
      <DraftBody draft={record.draft} />
    ) : (
      <p className="text-xs text-inkMuted">该草案记录没有可展示的载荷（缺失）。</p>
    )
  } else if (record.kind === 'decision') {
    body = record.decision ? (
      <DecisionBody decision={record.decision} />
    ) : (
      <p className="text-xs text-inkMuted">该决定记录没有可展示的载荷（缺失）。</p>
    )
  } else if (record.kind === 'attachment') {
    body = (
      <AttachmentBody
        attachment={record.attachment}
        record={record}
        conversation={conversation}
        authorized={authorized}
        relatedReady={relatedReady}
      />
    )
  } else {
    body = <p className="text-xs text-inkMuted">该记录类型暂无可展示的原文载荷。</p>
  }
  return (
    <section
      aria-label="目标归档记录"
      data-testid="private-archive-target"
      className="rounded-lg bg-surfaceRaised p-3 ring-1 ring-line"
    >
      <div className="mb-2 flex flex-wrap items-center gap-2 text-xs text-inkMuted">
        <strong className="text-ink">目标记录</strong>
        <span className="break-all font-mono">{record.key}</span>
        <span className="rounded bg-surface px-1.5 py-0.5">{record.kind}</span>
        {record.time && <span>{record.time}</span>}
        <span>序号 {typeof record.seq === 'number' ? record.seq : '未记录'}</span>
        {record.scope?.project && <span>{record.scope.project}</span>}
        {record.scope?.user && <span>{record.scope.user}</span>}
      </div>
      {recordMissingNote(record)}
      <div className="mt-2">{body}</div>
    </section>
  )
}

function truncationNote(total: number) {
  if (total <= MAX_RELATED_ROWS) return null
  return (
    <p role="note" className="text-xs text-inkMuted">
      仅显示前 {MAX_RELATED_ROWS} 条，共 {total} 条；其余记录仍保存在归档中，展示截断不影响原件留存。
    </p>
  )
}

function decisionRelated(
  d: PrivateArchiveDecision,
  targetCall: PrivateArchiveCall | null,
  projectIssue?: string,
): boolean {
  if (d.issue && ((targetCall?.issue && d.issue === targetCall.issue) || (projectIssue && d.issue === projectIssue))) {
    return true
  }
  return (
    typeof d.draft_version === 'number' &&
    typeof targetCall?.draft_version === 'number' &&
    d.draft_version === targetCall.draft_version
  )
}

export function RelatedArchiveSections({
  index,
  conversation,
  targetCall,
  projectIssue,
}: {
  index: ArchiveIndex
  conversation: string
  targetCall: PrivateArchiveCall | null
  projectIssue?: string
}) {
  const messages = index.messages.slice(0, MAX_RELATED_ROWS)
  const decisions = index.decisions.slice(0, MAX_RELATED_ROWS)
  const attachmentRecords = index.attachmentRecords.slice(0, MAX_RELATED_ROWS)
  return (
    <div className="space-y-2">
      <details data-testid="private-archive-messages" className="rounded-lg bg-surfaceRaised p-2 ring-1 ring-line">
        <summary className="cursor-pointer text-sm">
          建单消息（{index.messages.length}）
        </summary>
        <div className="mt-2 space-y-2">
          {truncationNote(index.messages.length)}
          {index.messages.length === 0 ? (
            <p className="text-xs text-inkMuted">归档中没有消息记录。</p>
          ) : (
            <ul className="space-y-2">
              {messages.map((rec) => (
                <li key={rec.key} data-testid="private-archive-message" className="rounded bg-surface p-2">
                  <p className="mb-1 text-xs text-inkMuted">
                    <span className="break-all font-mono">{rec.key}</span>
                    {rec.time ? ` · ${rec.time}` : ''}
                    {typeof rec.seq === 'number' ? ` · 序号 ${rec.seq}` : ''}
                  </p>
                  {recordMissingNote(rec)}
                  {rec.message ? (
                    <MessageBody
                      message={rec.message}
                      conversation={conversation}
                      byKey={index.byKey}
                      authorized={index.authorized}
                      relatedReady
                    />
                  ) : (
                    !rec.missing && <p className="text-xs text-inkMuted">该消息记录没有原文载荷（缺失）。</p>
                  )}
                </li>
              ))}
            </ul>
          )}
        </div>
      </details>

      <details data-testid="private-archive-decisions" className="rounded-lg bg-surfaceRaised p-2 ring-1 ring-line">
        <summary className="cursor-pointer text-sm">
          建单决定与回执（{index.decisions.length}）
        </summary>
        <div className="mt-2 space-y-2">
          {truncationNote(index.decisions.length)}
          {index.decisions.length === 0 ? (
            <p className="text-xs text-inkMuted">归档中没有建单决定或回执记录。</p>
          ) : (
            <ul className="space-y-2">
              {decisions.map((rec) => {
                const related = rec.decision ? decisionRelated(rec.decision, targetCall, projectIssue) : false
                return (
                  <li key={rec.key} data-testid="private-archive-decision" className="rounded bg-surface p-2">
                    <p className="mb-1 flex flex-wrap items-center gap-2 text-xs text-inkMuted">
                      <span className="break-all font-mono">{rec.key}</span>
                      {rec.time && <span>{rec.time}</span>}
                      {typeof rec.seq === 'number' && <span>序号 {rec.seq}</span>}
                      {related && <span className="rounded bg-accentSoft px-1 text-accent">与目标调用关联</span>}
                    </p>
                    {recordMissingNote(rec)}
                    {rec.decision ? (
                      <DecisionBody decision={rec.decision} />
                    ) : (
                      !rec.missing && <p className="text-xs text-inkMuted">该决定记录没有载荷（缺失）。</p>
                    )}
                  </li>
                )
              })}
            </ul>
          )}
        </div>
      </details>

      <details data-testid="private-archive-attachments" className="rounded-lg bg-surfaceRaised p-2 ring-1 ring-line">
        <summary className="cursor-pointer text-sm">
          归档附件（{index.attachmentRecords.length}）
        </summary>
        <div className="mt-2 space-y-2">
          {truncationNote(index.attachmentRecords.length)}
          {index.attachmentRecords.length === 0 ? (
            <p className="text-xs text-inkMuted">归档中没有附件记录。</p>
          ) : (
            <ul className="space-y-2">
              {attachmentRecords.map((rec) => (
                <li key={rec.key} data-testid="private-archive-attachment" className="rounded bg-surface p-2">
                  <p className="mb-1 text-xs text-inkMuted">
                    附件记录 <span className="break-all font-mono">{rec.key}</span>
                    {rec.time ? ` · ${rec.time}` : ''}
                  </p>
                  <AttachmentBody
                    attachment={rec.attachment}
                    record={rec}
                    conversation={conversation}
                    authorized={index.authorized}
                    relatedReady
                  />
                </li>
              ))}
            </ul>
          )}
        </div>
      </details>
    </div>
  )
}
