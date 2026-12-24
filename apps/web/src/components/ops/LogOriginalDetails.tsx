import type {
  LogAttachmentView,
  LogEventView,
  LogJournalFileView,
  LogJournalView,
  LogOriginalView,
} from '../../api/types'
import {
  attachmentBlocked,
  attachmentStatusLabel,
  formatBytes,
  journalFileLabel,
  journalFileStatusLabel,
  journalKindLabel,
  outcomeLabel,
  phaseLabel,
  safeDownloadName,
  shortDigest,
  storageLabel,
  type ItemState,
} from './logOriginalModel'

// Presentational details of one expanded log original: event metadata,
// authoritative body or explicit missing/empty/compacted state, structured
// journal projection (associations, gaps, files), attachments with pin and
// download controls, and the audit/CI receipt. All failure state arrives
// from the owning LogOriginal so one failed file never hides the body.

export default function OriginalReady({
  original,
  pinnedOverrides,
  pinning,
  pinErrors,
  downloads,
  onPin,
  onDownload,
}: {
  original: LogOriginalView
  pinnedOverrides: Record<string, boolean>
  pinning: Record<string, boolean>
  pinErrors: Record<string, string>
  downloads: Record<string, ItemState>
  onPin?: (att: LogAttachmentView) => Promise<void>
  onDownload: (key: string, url: string, filename: string) => Promise<void>
}) {
  const ev = original.event
  const origin = original.origin
  const journal = original.journal
  const attachments = original.attachments ?? []
  const originDigest = origin.digest ?? ''
  const showOriginDownload =
    Boolean(origin.download_url) &&
    !attachments.some((a) => a.digest === originDigest) &&
    !attachmentBlocked(ev.artifact_status)
  const originKey = `origin:${originDigest}`
  const originFallback = `original-${shortDigest(originDigest || 'unknown')}`

  return (
    <div className="space-y-3">
      <section aria-label="事件元数据">
        <h4 className="font-medium text-ink">事件元数据</h4>
        <dl className="mt-1 grid grid-cols-[auto_1fr] gap-x-2 gap-y-0.5 text-inkMuted">
          {ev.time && <Meta label="时间" value={ev.time} />}
          <Meta
            label="范围"
            value={`${ev.project || '项目未记录'}${ev.issue ? ` #${ev.issue}` : ' · 工单未记录'}`}
          />
          {ev.id && <Meta label="事件 ID" value={ev.id} mono />}
          <Meta label="类型" value={ev.kind || '未知'} />
          <Meta label="主体" value={`${ev.agent || '未知'}${ev.role ? ` · ${ev.role}` : ''}`} />
          {ev.to && <Meta label="目标" value={ev.to} mono />}
          {ev.profile && (
            <Meta
              label="档案"
              value={`${ev.profile.name || ev.profile.id}${ev.profile.id && ev.profile.name ? `（${ev.profile.id}）` : ''}`}
            />
          )}
          {ev.member && (
            <Meta
              label="成员定义"
              value={[
                ev.member.name,
                ev.member.specialist,
                ev.member.version ? `版本 ${ev.member.version}` : '',
              ]
                .filter(Boolean)
                .join(' · ')}
            />
          )}
          {typeof ev.delegation === 'number' && <Meta label="派工轮次" value={`第 ${ev.delegation} 轮`} />}
          {ev.session && <Meta label="session" value={ev.session} mono />}
          {ev.candidate && <Meta label="候选提交" value={ev.candidate} mono />}
          {ev.commits && ev.commits.length > 0 && (
            <Meta label="交付提交" value={ev.commits.join('、')} mono />
          )}
          {typeof ev.review_round === 'number' && (
            <Meta label="正式评审轮次" value={`第 ${ev.review_round} 轮`} />
          )}
          {ev.call && <Meta label="调用标识" value={ev.call} mono />}
          {ev.provider && <Meta label="供应商" value={ev.provider} />}
          {ev.model && <Meta label="模型" value={ev.model} />}
          {ev.result && <Meta label="结果" value={ev.result} />}
          {ev.pr && <Meta label="PR" value={ev.pr} mono />}
          {ev.archive_phase && <Meta label="归档阶段" value={phaseLabel(ev.archive_phase)} />}
          {ev.artifact_status && (
            <Meta label="原件状态" value={attachmentStatusLabel(ev.artifact_status)} />
          )}
          {ev.artifact_pinned && <Meta label="长期保留" value="已置顶长期保留" />}
        </dl>
      </section>

      <section aria-label="原件来源">
        <h4 className="font-medium text-ink">原件来源</h4>
        <dl className="mt-1 grid grid-cols-[auto_1fr] gap-x-2 gap-y-0.5 text-inkMuted">
          <Meta label="存储" value={storageLabel(origin.storage)} />
          {origin.phase && <Meta label="阶段" value={phaseLabel(origin.phase)} />}
          {origin.archive && <Meta label="归档文件" value={origin.archive} mono />}
          {origin.segment && <Meta label="分段" value={origin.segment} mono />}
          {origin.path && <Meta label="路径" value={origin.path} mono />}
          {origin.digest && <Meta label="原件摘要" value={origin.digest} mono />}
          {typeof origin.size === 'number' && (
            <Meta label="大小" value={formatBytes(origin.size) ?? String(origin.size)} />
          )}
        </dl>
        {showOriginDownload && origin.download_url && (
          <div className="mt-1 flex flex-wrap items-center gap-2">
            <DownloadControl
              label={originFallback}
              state={downloads[originKey]}
              onClick={() => void onDownload(originKey, origin.download_url as string, originFallback)}
            />
          </div>
        )}
      </section>

      <section aria-label="展开原文">
        <h4 className="font-medium text-ink">
          {ev.kind === 'journal' ? '摘要原文' : ev.kind === 'command' ? '命令与输出' : '完整原文'}
        </h4>
        <EventText event={ev} originStorage={origin.storage} />
      </section>

      {ev.kind === 'journal' && !journal && (
        <div role="alert" className="text-danger">
          journal 摘要无法解析或缺失，无法展示关联与原件文件。
        </div>
      )}
      {journal && <JournalSection journal={journal} downloads={downloads} onDownload={onDownload} />}

      <section aria-label="附件与原件">
        <h4 className="font-medium text-ink">附件与原件</h4>
        {attachments.length === 0 ? (
          <p className="mt-1 text-inkMuted">未列出附件。</p>
        ) : (
          <ul className="mt-1 space-y-1">
            {attachments.map((att, i) => {
              const pinned = pinnedOverrides[att.digest] ?? att.pinned ?? false
              const busy = Boolean(pinning[att.digest])
              const filename = safeDownloadName(
                att.path,
                `original-${shortDigest(att.digest || 'unknown')}`,
              )
              const key = `att:${att.digest}:${i}`
              const blocked = attachmentBlocked(att.status)
              const canDownload = Boolean(att.download_url) && !blocked
              return (
                <li key={key} className="rounded bg-surfaceRaised p-2 ring-1 ring-line">
                  <div className="flex flex-wrap items-center gap-2 text-inkMuted">
                    <span className="font-mono">{shortDigest(att.digest || '无摘要')}</span>
                    {att.kind && <span>{att.kind}</span>}
                    {att.path && <span className="break-all font-mono">{att.path}</span>}
                    {typeof att.size === 'number' && <span>{formatBytes(att.size)}</span>}
                    <span>{attachmentStatusLabel(att.status)}</span>
                    {pinned ? (
                      <span className="text-ink">已长期保留</span>
                    ) : (
                      onPin && (
                        <button
                          type="button"
                          disabled={busy}
                          className="rounded border border-line px-2 py-0.5 hover:text-ink disabled:opacity-50"
                          onClick={() => void onPin(att)}
                        >
                          {busy ? '置顶中…' : '置顶长期保留'}
                        </button>
                      )
                    )}
                    {canDownload && att.download_url && (
                      <DownloadControl
                        label={filename}
                        state={downloads[key]}
                        onClick={() => void onDownload(key, att.download_url as string, filename)}
                      />
                    )}
                  </div>
                  {blocked && (
                    <p className="mt-1 text-inkMuted">
                      {att.status === 'expired'
                        ? '原件已过期，无法下载。'
                        : att.status === 'corrupt'
                          ? '原件已损坏，无法下载。'
                          : '原件缺失，无法下载。'}
                    </p>
                  )}
                  {!blocked && !att.download_url && (
                    <p className="mt-1 text-inkMuted">没有可用的下载地址。</p>
                  )}
                  {pinErrors[att.digest] && (
                    <p role="alert" className="mt-1 text-danger">
                      {pinErrors[att.digest]}
                    </p>
                  )}
                </li>
              )
            })}
          </ul>
        )}
      </section>

      {ev.audit && <AuditSection audit={ev.audit} />}
    </div>
  )
}

function Meta({ label, value, mono }: { label: string; value: string; mono?: boolean }) {
  return (
    <>
      <dt>{label}</dt>
      <dd className={mono ? 'break-all font-mono text-ink' : 'break-words text-ink'}>{value}</dd>
    </>
  )
}

function EventText({ event, originStorage }: { event: LogEventView; originStorage: string }) {
  if (originStorage === 'missing') {
    return (
      <p className="mt-1 text-danger">
        原文缺失：该记录的位置信息仍在，但原始正文当前不可读或未保留。
      </p>
    )
  }
  if (event.text === '') {
    if (event.archive_phase === 'compacted') {
      return (
        <p className="mt-1 text-inkMuted">
          正文缺失：该旧版精简记录未保留原文，不能当作真实空正文。
        </p>
      )
    }
    return <p className="mt-1 text-inkMuted">已读取该记录，正文为空。</p>
  }
  return (
    <pre className="mt-1 max-h-96 overflow-auto whitespace-pre-wrap break-words rounded bg-surfaceRaised p-2 font-mono text-ink">
      {event.text}
    </pre>
  )
}

function JournalSection({
  journal,
  downloads,
  onDownload,
}: {
  journal: LogJournalView
  downloads: Record<string, ItemState>
  onDownload: (key: string, url: string, filename: string) => Promise<void>
}) {
  const files = journal.files ?? []
  const gaps = journal.gaps ?? []
  return (
    <section aria-label="journal 记录" data-testid="log-journal">
      <h4 className="font-medium text-ink">journal 记录</h4>
      <dl className="mt-1 grid grid-cols-[auto_1fr] gap-x-2 gap-y-0.5 text-inkMuted">
        <Meta label="生产者" value={journalKindLabel(journal.kind)} />
        {journal.session && <Meta label="session" value={journal.session} mono />}
        {journal.member && <Meta label="成员" value={journal.member} mono />}
        {journal.role && <Meta label="角色" value={journal.role} />}
        {typeof journal.delegation === 'number' && (
          <Meta label="派工轮次" value={`第 ${journal.delegation} 轮`} />
        )}
        {typeof journal.launch === 'number' && <Meta label="启动序号" value={String(journal.launch)} />}
        {typeof journal.attempt === 'number' && <Meta label="尝试" value={String(journal.attempt)} />}
        {journal.instance && <Meta label="运行实例" value={journal.instance} mono />}
        {journal.cli && <Meta label="CLI" value={journal.cli} />}
        {journal.model && <Meta label="模型" value={journal.model} />}
        {journal.argv_key && <Meta label="参数摘要" value={journal.argv_key} mono />}
        {journal.started_at && <Meta label="开始" value={journal.started_at} />}
        {journal.ended_at && <Meta label="结束" value={journal.ended_at} />}
        {journal.outcome && <Meta label="结果" value={outcomeLabel(journal.outcome)} />}
        {journal.cause && <Meta label="原因" value={journal.cause} />}
      </dl>
      {journal.outcome === 'interrupted' && (
        <p className="mt-1 text-danger">已中断：未完成结束记录，以下保留已采集的明确事实。</p>
      )}
      <div className="mt-2">
        <h5 className="font-medium text-ink">记录缺口</h5>
        {gaps.length === 0 ? (
          <p className="text-inkMuted">未记录明确缺口。</p>
        ) : (
          <ul className="mt-0.5 list-disc space-y-0.5 pl-4 text-inkMuted">
            {gaps.map((gap, i) => (
              <li key={i} className="break-words">
                {gap}
              </li>
            ))}
          </ul>
        )}
      </div>
      <div className="mt-2">
        <h5 className="font-medium text-ink">journal 原件文件</h5>
        {files.length === 0 ? (
          <p className="text-inkMuted">未列出原件文件。</p>
        ) : (
          <ul className="mt-0.5 space-y-1">
            {files.map((f, i) => (
              <JournalFileItem
                key={`${f.rel}:${f.digest}:${i}`}
                file={f}
                index={i}
                downloads={downloads}
                onDownload={onDownload}
              />
            ))}
          </ul>
        )}
      </div>
    </section>
  )
}

function JournalFileItem({
  file,
  index,
  downloads,
  onDownload,
}: {
  file: LogJournalFileView
  index: number
  downloads: Record<string, ItemState>
  onDownload: (key: string, url: string, filename: string) => Promise<void>
}) {
  const friendly = journalFileLabel(file.rel)
  const key = `file:${file.rel}:${file.digest}:${index}`
  const online = file.status === 'online'
  const filename = safeDownloadName(file.rel, `original-${shortDigest(file.digest || 'unknown')}`)
  const size = formatBytes(file.size)
  return (
    <li className="rounded bg-surfaceRaised p-2 ring-1 ring-line">
      <div className="flex flex-wrap items-center gap-2 text-inkMuted">
        <span className="break-all font-mono text-ink">{file.rel}</span>
        {friendly && <span>（{friendly}）</span>}
        {file.digest && <span className="font-mono">摘要 {shortDigest(file.digest)}</span>}
        {size && <span>{size}</span>}
        <span>{journalFileStatusLabel(file.status)}</span>
        {online && file.download_url && (
          <DownloadControl
            label={filename}
            state={downloads[key]}
            onClick={() => void onDownload(key, file.download_url as string, filename)}
          />
        )}
      </div>
      {file.status === 'missing' && <p className="mt-1 text-inkMuted">原件缺失，无法下载。</p>}
      {file.status === 'corrupt' && <p className="mt-1 text-inkMuted">原件损坏，无法下载。</p>}
      {online && !file.download_url && (
        <p className="mt-1 text-inkMuted">未提供下载地址，无法下载。</p>
      )}
    </li>
  )
}

function AuditSection({ audit }: { audit: NonNullable<LogEventView['audit']> }) {
  const ci = audit.ci
  const failed = ci?.failed ?? []
  const entries: [string, string][] = [
    ['来源', audit.source ?? ''],
    ['入口', audit.entry ?? ''],
    ['操作人', audit.actor ?? ''],
    ['请求标识', audit.request_id ?? ''],
    ['消息/回执', audit.message_id ?? ''],
    ['看到的版本', audit.version ?? ''],
    ['结果', audit.outcome ?? ''],
    ['原因', audit.reason ?? ''],
    ['实际效果', audit.effect ?? ''],
  ]
  return (
    <section aria-label="审计与回执">
      <h4 className="font-medium text-ink">审计与回执</h4>
      <dl className="mt-1 grid grid-cols-[auto_1fr] gap-x-2 gap-y-0.5 text-inkMuted">
        {entries
          .filter(([, v]) => v !== '')
          .map(([label, value]) => (
            <Meta key={label} label={label} value={value} />
          ))}
        {ci && ci.head && <Meta label="CI 候选" value={ci.head} mono />}
        {ci && ci.note && <Meta label="CI 说明" value={ci.note} />}
      </dl>
      {failed.length > 0 && (
        <ul className="mt-1 space-y-0.5 text-inkMuted">
          {failed.map((f, i) => (
            <li key={`${f.job}:${i}`} className="break-words">
              失败检查 {f.job || '未知'}
              {f.cause ? `：${f.cause}` : ''}
              {f.log ? `；日志：${f.log}` : ''}
              {f.url ? `；链接：${f.url}` : ''}
            </li>
          ))}
        </ul>
      )}
    </section>
  )
}

function DownloadControl({
  label,
  state,
  onClick,
}: {
  label: string
  state?: ItemState
  onClick: () => void
}) {
  const busy = state?.status === 'loading'
  const failed = state?.status === 'error'
  return (
    <span className="inline-flex flex-wrap items-center gap-1">
      <button
        type="button"
        disabled={busy}
        aria-label={failed ? `重试下载 ${label}` : `下载 ${label}`}
        className="rounded border border-line px-2 py-0.5 hover:text-ink disabled:opacity-50"
        onClick={onClick}
      >
        {busy ? '下载中…' : failed ? '重试下载' : '下载'}
      </button>
      {failed && (
        <span role="alert" className="text-danger">
          {state?.message}
        </span>
      )}
    </span>
  )
}
