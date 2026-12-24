import { useState } from 'react'
import type { Attachment } from '../api/types'
import { formatBytes, isImageType, previewMaterialPath } from '../lib/derive'

// MaterialView renders one message attachment. Server-created materials are
// only ever addressed through the current conversation's own authorized
// path (ref must match it exactly); reference attachments stay links.
export default function MaterialView({ convID, a }: { convID: string; a: Attachment }) {
  const [zoom, setZoom] = useState(false)
  const [thumbFailed, setThumbFailed] = useState(false)
  const path = a.id ? previewMaterialPath(convID, a) : null
  const name = a.name || '附件'
  return (
    <div className="mt-1 min-w-0 break-words rounded-lg bg-surface p-2 text-xs">
      <div className="font-medium text-ink">
        {name}
        {typeof a.size === 'number' ? `（${formatBytes(a.size)}）` : ''}
      </div>
      {a.description && <div className="text-inkMuted">{a.description}</div>}
      {path === null ? (
        a.id ? (
          // An id whose ref does not point at this conversation's material
          // path is refused outright: never rendered, never downloaded.
          <div className="text-danger">材料地址校验失败，已禁止展示或下载</div>
        ) : a.ref && /^https?:\/\//i.test(a.ref) ? (
          <a href={a.ref} target="_blank" rel="noopener noreferrer" className="text-accent underline">
            {a.ref}
          </a>
        ) : (
          a.ref && <span className="text-inkMuted">{a.ref}</span>
        )
      ) : (
        <div className="mt-1 flex flex-wrap items-center gap-2">
          {isImageType(a.content_type) &&
            (thumbFailed ? (
              <span className="text-inkMuted" role="status">无法预览 {name}，可下载原文件</span>
            ) : (
              <button type="button" aria-label={`放大 ${a.name || '图片'}`} onClick={() => setZoom(true)}>
                <img src={path} alt={a.name || ''} loading="lazy" className="max-h-24 rounded" onError={() => setThumbFailed(true)} />
              </button>
            ))}
          <a
            href={`${path}?download=1`}
            download={a.name || 'material'}
            aria-label={`下载 ${name}`}
            className="text-accent underline"
          >
            下载
          </a>
        </div>
      )}
      {zoom && path && (
        <div
          role="dialog"
          aria-label="图片预览"
          className="fixed inset-0 z-50 flex items-center justify-center bg-black/60 p-6"
          onClick={() => setZoom(false)}
        >
          <img src={path} alt={name} className="max-h-full max-w-full rounded-lg bg-surfaceRaised"
            onError={() => { setZoom(false); setThumbFailed(true) }} />
        </div>
      )}
    </div>
  )
}
