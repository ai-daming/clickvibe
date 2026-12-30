// #1087: the right-hand 「完整提示词预览」 pane of IdentitySettings.
// Presentational only: it renders one ordered segment list. The layer-1
// base, the stored layer-2 text and the closing notice come from
// POST /api/identities/preview; every draft-composed segment is passed in
// with `draft: true` and is visibly labelled as an unsaved browser-side
// composition — the server has never previewed a draft.

import type { PreviewSegment } from '../../api/team'

const KIND_STYLES: Record<PreviewSegment['kind'], { label: string; cls: string }> = {
  base: { label: '层 1 · 系统权限与流程底座', cls: 'border-muted' },
  global: { label: '层 2 · 全局专业指导', cls: 'border-accent' },
  project_override: { label: '层 2 · 项目覆盖/独立', cls: 'border-accent' },
  project_append: { label: '层 2 · 项目追加', cls: 'border-accent' },
  snippet: { label: '规范片段', cls: 'border-ok' },
  notice: { label: '系统声明', cls: 'border-muted' },
}

function segmentHeading(seg: PreviewSegment, draft: boolean): string {
  const base = KIND_STYLES[seg.kind]?.label ?? seg.kind
  if (!draft) return base
  return `${base} · 草稿（浏览器即时合成，未保存，非服务器预览）`
}

export interface IdentityPreviewPaneProps {
  segments: PreviewSegment[]
  /** Per-index flags marking which segments are locally composed drafts. */
  draftFlags: ReadonlyArray<boolean>
  /** true once the authoritative stored base segment is present. */
  hasStoredBase: boolean
  /** IDs mounted by the draft that the current snippet library lacks. */
  missingSnippetIds: ReadonlyArray<string>
  /** Shown when the authoritative stored preview failed to load. */
  previewError: string | null
  onRetryPreview: () => void
  previewLoading: boolean
}

export default function IdentityPreviewPane({
  segments,
  draftFlags,
  hasStoredBase,
  missingSnippetIds,
  previewError,
  onRetryPreview,
  previewLoading,
}: IdentityPreviewPaneProps) {
  const base = segments.find((s) => s.kind === 'base') ?? null
  const tail = segments.filter((s) => s.kind !== 'base')
  const baseFlag = base ? (draftFlags[segments.indexOf(base)] ?? false) : false

  const renderSegment = (seg: PreviewSegment, i: number) => {
    const style = KIND_STYLES[seg.kind] ?? { label: seg.kind, cls: 'border-muted' }
    return (
      <section
        key={`${seg.kind}:${seg.source ?? ''}:${i}`}
        data-testid={`preview-segment-${seg.kind}`}
        className={`cv-id-preview-seg border-l-4 ${style.cls} rounded bg-surfaceRaised p-2`}
      >
        <div className="mb-1 text-[11px] font-semibold text-inkMuted">
          {segmentHeading(seg, draftFlags[i] ?? false)}
        </div>
        <pre className="whitespace-pre-wrap font-sans text-xs leading-relaxed text-ink">{seg.body}</pre>
      </section>
    )
  }

  return (
    <div className="cv-id-preview flex min-h-0 flex-col gap-2 text-xs" aria-label="完整提示词实时预览">
      <div className="flex items-center justify-between">
        <span className="text-sm font-bold text-ink">完整提示词实时预览</span>
        {previewLoading && <span className="text-inkMuted">底座加载中…</span>}
      </div>

      {previewError && (
        <div role="alert" className="rounded border border-danger/40 bg-surface p-2">
          <p className="text-danger">存储版预览加载失败：{previewError}</p>
          <button type="button" className="cv-id-btn mt-1" onClick={onRetryPreview}>
            重试
          </button>
        </div>
      )}

      {missingSnippetIds.length > 0 && (
        <div role="alert" className="rounded border border-danger/40 bg-surface p-2 text-danger">
          以下挂载的规范片段不在当前片段库中，保存前请取消挂载或在片段库中补齐：{missingSnippetIds.join('、')}
        </div>
      )}

      {!hasStoredBase && !previewLoading && !previewError && (
        <div className="rounded border border-line bg-surface p-2 text-inkMuted">
          层 1 系统底座尚未加载，当前仅显示草稿层 2 与系统声明。
        </div>
      )}

      <div className="cv-id-preview-scroll min-h-0 flex-1 space-y-2 overflow-y-auto pr-1">
        {base && (
          <details className="cv-id-layer1 rounded bg-surfaceRaised" open>
            <summary className="cursor-pointer select-none p-2 text-[11px] font-semibold text-inkMuted">
              层 1 · 系统权限与流程底座（只读，可折叠）
            </summary>
            <div className="px-2 pb-2">{renderSegment(base, segments.indexOf(base))}</div>
          </details>
        )}
        {baseFlag && (
          <div role="alert" className="rounded border border-line bg-surface p-2 text-inkMuted">
            下方层 2 段落与挂载片段为当前未保存编辑的草稿合成。
          </div>
        )}
        {tail.map((seg) => renderSegment(seg, segments.indexOf(seg)))}
      </div>

      <p className="text-[11px] text-inkMuted">
        标注「草稿」的段落由浏览器按当前未保存的编辑即时合成；层 1 底座与系统声明取自服务器存储内容。草稿未经服务器预览或校验。
      </p>
    </div>
  )
}
