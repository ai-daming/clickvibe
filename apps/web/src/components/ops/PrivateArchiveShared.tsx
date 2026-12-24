// Formatting helpers and the authority-checked attachment link shared by
// the private archive record views (issue #646). A download link is only
// emitted when the loaded archive of this exact conversation holds the
// matching Attachment record, mirroring server/intakearchive.go.

import {
  archiveAttachmentHref,
  looksLikeDigest,
  type PrivateArchiveRecord,
} from './privateArchiveModel'

export function textOrMissing(v: unknown): string {
  if (typeof v !== 'string') return '未记录（缺失）'
  return v.length > 0 ? v : '（空）'
}

export function numOrMissing(v: unknown): string {
  return typeof v === 'number' ? String(v) : '未记录'
}

export function aggregateNum(v: unknown): string {
  // IntakeUsage aggregates cannot distinguish an unreported counter from a
  // real zero (the source struct holds plain ints). A non-positive value is
  // therefore shown as unreported, never as a fabricated zero; the
  // per-request pointers below preserve explicit zeros correctly.
  return typeof v === 'number' && v > 0 ? String(v) : '未报告'
}

export function safeJson(v: unknown): string {
  try {
    const s = JSON.stringify(v, null, 2)
    return s === undefined ? String(v) : s
  } catch {
    return String(v)
  }
}

export function DigestAuthLink({
  conversation,
  digest,
  authorized,
  attachmentsReady,
}: {
  conversation: string
  digest?: string
  authorized: Map<string, PrivateArchiveRecord>
  attachmentsReady: boolean
}) {
  if (!looksLikeDigest(digest)) {
    return <span className="text-inkMuted">无有效摘要，无法下载</span>
  }
  if (authorized.has(digest)) {
    return (
      <a
        className="text-accent underline"
        href={archiveAttachmentHref(conversation, digest)}
      >
        下载原件
      </a>
    )
  }
  if (!attachmentsReady) {
    return <span className="text-inkMuted">归档附件授权依据尚未完整加载，暂不可下载</span>
  }
  return <span className="text-inkMuted">本会话归档无对应附件记录，不可下载</span>
}
