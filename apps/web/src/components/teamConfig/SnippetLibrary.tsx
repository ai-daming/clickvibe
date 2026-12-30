import { useCallback, useEffect, useState } from 'react'
import { FileText, Plus } from 'lucide-react'
import { ApiError } from '../../api/client'
import {
  createSnippet,
  deleteSnippet,
  getSnippetReferences,
  updateSnippet,
} from '../../api/team'
import type { PromptSnippet } from '../../api/team'

// Issue #1087 (Wave 2, snippet slice): the 全局规范片段库 tab. The shell
// (TeamArea) owns the shared list read and hands the canonical array down;
// this component owns the CRUD forms and the per-snippet reference reads.
// After a confirmed create/edit/delete it reports the immediate canonical
// list back through onSnippetsChange so the identity tab's preview updates
// without dropping its drafts. All write failures keep the user's draft
// and show the readable error with a retry path.

export interface SnippetLibraryProps {
  snippets: PromptSnippet[]
  snippetsReady: boolean
  loadError: string | null
  onSnippetsChange: (next: PromptSnippet[]) => void
}

interface SnippetDraft {
  id: string
  name: string
  description: string
  tagsText: string
  body: string
}

const EMPTY_DRAFT: SnippetDraft = { id: '', name: '', description: '', tagsText: '', body: '' }

type Editing = { mode: 'create' } | { mode: 'edit'; target: PromptSnippet }

interface RefsState {
  refs: Record<string, string[]>
  errors: Record<string, string>
  loading: Record<string, boolean>
}

const EMPTY_REFS: RefsState = { refs: {}, errors: {}, loading: {} }

function parseTags(text: string): string[] {
  return text
    .split(/[,，\s]+/)
    .map((t) => t.trim())
    .filter(Boolean)
}

function formatTime(iso: string): string {
  const t = new Date(iso)
  return Number.isNaN(t.getTime()) ? iso : t.toLocaleString()
}

function errorMessage(err: unknown): string {
  return err instanceof ApiError || err instanceof Error
    ? err.message
    : '操作失败，请稍后重试'
}

function draftFrom(target: PromptSnippet): SnippetDraft {
  return {
    id: target.id,
    name: target.name,
    description: target.description ?? '',
    tagsText: (target.tags ?? []).join(', '),
    body: target.body,
  }
}

export default function SnippetLibrary({
  snippets,
  snippetsReady,
  loadError,
  onSnippetsChange,
}: SnippetLibraryProps) {
  const [editing, setEditing] = useState<Editing | null>(null)
  const [draft, setDraft] = useState<SnippetDraft>(EMPTY_DRAFT)
  const [saving, setSaving] = useState(false)
  const [saveError, setSaveError] = useState<string | null>(null)
  const [confirmDeleteId, setConfirmDeleteId] = useState<string | null>(null)
  const [deleteError, setDeleteError] = useState<string | null>(null)
  const [deleting, setDeleting] = useState(false)
  const [refsState, setRefsState] = useState<RefsState>(EMPTY_REFS)

  // ---- reference scopes (引用范围) ----

  const loadRefs = useCallback(async (id: string) => {
    setRefsState((prev) => ({
      ...prev,
      loading: { ...prev.loading, [id]: true },
      errors: { ...prev.errors, [id]: '' },
    }))
    try {
      const res = await getSnippetReferences(id)
      setRefsState((prev) => ({
        ...prev,
        refs: { ...prev.refs, [id]: res.refs },
        loading: { ...prev.loading, [id]: false },
      }))
    } catch (err) {
      setRefsState((prev) => ({
        ...prev,
        errors: { ...prev.errors, [id]: errorMessage(err) },
        loading: { ...prev.loading, [id]: false },
      }))
    }
  }, [])

  useEffect(() => {
    for (const s of snippets) {
      if (refsState.refs[s.id] === undefined && refsState.errors[s.id] === undefined && !refsState.loading[s.id]) {
        void loadRefs(s.id)
      }
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [snippets, loadRefs])

  const retryRefs = (id: string) => {
    void loadRefs(id)
  }

  // ---- create / edit ----

  const openCreate = () => {
    setDraft(EMPTY_DRAFT)
    setSaveError(null)
    setEditing({ mode: 'create' })
  }

  const openEdit = (target: PromptSnippet) => {
    setDraft(draftFrom(target))
    setSaveError(null)
    setEditing({ mode: 'edit', target })
  }

  const closeEditor = () => {
    setEditing(null)
    setDraft(EMPTY_DRAFT)
    setSaveError(null)
  }

  const setField = (field: keyof SnippetDraft) => (e: { target: { value: string } }) => {
    setDraft((prev) => ({ ...prev, [field]: e.target.value }))
  }

  const submit = async () => {
    if (saving || !editing) return
    const name = draft.name.trim()
    const body = draft.body
    if (!name || !body) {
      setSaveError('名称与规范正文不能为空')
      return
    }
    if (editing.mode === 'create' && !draft.id.trim()) {
      setSaveError('片段标识 ID 不能为空')
      return
    }
    setSaving(true)
    setSaveError(null)
    const writeBody = {
      name,
      description: draft.description.trim() || undefined,
      tags: parseTags(draft.tagsText),
      body,
    }
    try {
      if (editing.mode === 'create') {
        const created = await createSnippet({ ...writeBody, id: draft.id.trim() })
        onSnippetsChange([...snippets, created])
      } else {
        // Update must leave the body id empty or matching the URL target.
        const saved = await updateSnippet(editing.target.id, writeBody)
        onSnippetsChange(snippets.map((s) => (s.id === editing.target.id ? saved : s)))
      }
      closeEditor()
    } catch (err) {
      // Server conflict (409) and any other failure keep the draft open.
      setSaveError(errorMessage(err))
    } finally {
      setSaving(false)
    }
  }

  // ---- delete ----

  const requestDelete = (id: string) => {
    setDeleteError(null)
    setConfirmDeleteId(id)
  }

  const confirmDelete = async () => {
    if (deleting || !confirmDeleteId) return
    setDeleting(true)
    setDeleteError(null)
    try {
      await deleteSnippet(confirmDeleteId)
      onSnippetsChange(snippets.filter((s) => s.id !== confirmDeleteId))
      setConfirmDeleteId(null)
    } catch (err) {
      // A referenced snippet (409) or any other failure keeps the list
      // intact and shows why, so the user can unmount it first.
      setDeleteError(errorMessage(err))
    } finally {
      setDeleting(false)
    }
  }

  const refsLabel = (id: string) => {
    if (refsState.loading[id]) return '引用范围加载中…'
    const err = refsState.errors[id]
    if (err) return null
    const refs = refsState.refs[id] ?? []
    return refs.length ? `引用范围：${refs.join('、')}` : '引用范围：暂无身份引用'
  }

  if (!snippetsReady && !loadError) {
    return (
      <div className="rounded-lg border border-line bg-surfaceRaised p-4 text-sm text-inkMuted">
        正在加载全局规范片段库…
      </div>
    )
  }

  return (
    <div className="space-y-3">
      <div className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-line bg-surfaceRaised p-3.5">
        <div>
          <h2 className="flex items-center gap-1.5 text-sm font-semibold text-ink">
            <FileText size={16} /> 全局规范片段库（全局唯一 · 按需勾选）
          </h2>
          <p className="mt-0.5 text-xs text-inkMuted">
            不按项目拆库，所有项目按需勾选启用，未勾选不生效。
          </p>
        </div>
        <button type="button" className="cv-btn cv-btn-primary px-3 py-1.5 text-xs" onClick={openCreate}>
          <Plus size={14} className="mr-1 inline" /> 新增规范片段
        </button>
      </div>

      {deleteError && (
        <div role="alert" className="cv-error">
          删除失败：{deleteError}
        </div>
      )}

      {snippets.length === 0 ? (
        <div className="rounded-lg border border-line bg-surfaceRaised p-4 text-sm text-inkMuted">
          片段库为空，点击「新增规范片段」创建第一条全局规范。
        </div>
      ) : (
        <ul className="grid grid-cols-1 gap-3 md:grid-cols-2" aria-label="规范片段列表">
          {snippets.map((s) => (
            <li key={s.id} className="space-y-2 rounded-lg border border-line bg-surfaceRaised p-3.5 text-xs">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <span className="text-sm font-semibold text-ink">{s.name}</span>
                <span className="flex items-center gap-1.5">
                  {(s.tags ?? []).map((tag) => (
                    <span key={tag} className="rounded-full bg-surface px-2 py-0.5 text-inkMuted">
                      #{tag}
                    </span>
                  ))}
                  <button type="button" className="cv-btn px-2 py-0.5" onClick={() => openEdit(s)}>
                    编辑
                  </button>
                  {confirmDeleteId === s.id ? (
                    <span className="flex items-center gap-1">
                      <button
                        type="button"
                        className="cv-btn px-2 py-0.5"
                        onClick={confirmDelete}
                        disabled={deleting}
                      >
                        确认删除
                      </button>
                      <button
                        type="button"
                        className="cv-btn px-2 py-0.5"
                        onClick={() => {
                          setConfirmDeleteId(null)
                          setDeleteError(null)
                        }}
                      >
                        取消
                      </button>
                    </span>
                  ) : (
                    <button type="button" className="cv-btn px-2 py-0.5" onClick={() => requestDelete(s.id)}>
                      删除
                    </button>
                  )}
                </span>
              </div>
              {s.description && <p className="text-inkMuted">{s.description}</p>}
              <details>
                <summary className="cursor-pointer text-inkMuted">规范正文</summary>
                <pre className="mt-1 max-h-56 overflow-auto whitespace-pre-wrap rounded border border-line bg-surface p-2 leading-relaxed">{s.body}</pre>
              </details>
              <div className="text-inkMuted">
                <code className="mr-2">{s.id}</code>
                <span className="mr-2">v{s.version}</span>
                <span>更新于 {formatTime(s.updated_at)}</span>
              </div>
              <div className="text-inkMuted">
                {refsState.errors[s.id] ? (
                  <span>
                    引用范围加载失败：{refsState.errors[s.id]}
                    <button type="button" className="cv-btn ml-2 px-2 py-0.5" onClick={() => retryRefs(s.id)}>
                      重试
                    </button>
                  </span>
                ) : (
                  refsLabel(s.id)
                )}
              </div>
            </li>
          ))}
        </ul>
      )}

      {editing && (
        <div
          className="fixed inset-0 z-50 flex items-center justify-center bg-black/60 p-4"
          role="dialog"
          aria-modal="true"
          aria-label={editing.mode === 'create' ? '新增规范片段' : `编辑规范片段：${draft.name}`}
        >
          <div className="w-full max-w-lg space-y-3 rounded-lg border border-line bg-surface p-4 text-xs sm:p-5">
            <div className="flex items-center justify-between border-b border-line pb-2">
              <h3 className="text-sm font-semibold text-ink">
                {editing.mode === 'create' ? '新增规范片段（全局唯一共享库）' : '编辑规范片段'}
              </h3>
              <button type="button" className="cv-btn px-2 py-0.5" aria-label="关闭" onClick={closeEditor}>
                ✕
              </button>
            </div>
            <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
              <label className="space-y-1">
                <span className="text-inkMuted">标识 ID</span>
                <input
                  type="text"
                  value={draft.id}
                  onChange={setField('id')}
                  placeholder="如 go-test"
                  disabled={editing.mode === 'edit'}
                  className="w-full rounded border border-line bg-surfaceRaised px-2.5 py-1.5 disabled:opacity-60"
                />
              </label>
              <label className="space-y-1">
                <span className="text-inkMuted">名称</span>
                <input
                  type="text"
                  value={draft.name}
                  onChange={setField('name')}
                  placeholder="如 Java 构建规范"
                  className="w-full rounded border border-line bg-surfaceRaised px-2.5 py-1.5"
                />
              </label>
            </div>
            <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
              <label className="space-y-1">
                <span className="text-inkMuted">描述</span>
                <input
                  type="text"
                  value={draft.description}
                  onChange={setField('description')}
                  className="w-full rounded border border-line bg-surfaceRaised px-2.5 py-1.5"
                />
              </label>
              <label className="space-y-1">
                <span className="text-inkMuted">标签（逗号分隔）</span>
                <input
                  type="text"
                  value={draft.tagsText}
                  onChange={setField('tagsText')}
                  placeholder="如 通用, Go"
                  className="w-full rounded border border-line bg-surfaceRaised px-2.5 py-1.5"
                />
              </label>
            </div>
            <label className="block space-y-1">
              <span className="text-inkMuted">规范正文</span>
              <textarea
                rows={5}
                value={draft.body}
                onChange={setField('body')}
                placeholder={'1. …\n2. …'}
                className="w-full rounded border border-line bg-surfaceRaised px-2.5 py-1.5"
              />
            </label>
            {saveError && (
              <div role="alert" className="cv-error">
                保存失败：{saveError}
              </div>
            )}
            <div className="flex justify-end gap-2">
              <button type="button" className="cv-btn px-3 py-1.5" onClick={closeEditor}>
                取消
              </button>
              <button type="button" className="cv-btn cv-btn-primary px-3.5 py-1.5" onClick={submit} disabled={saving}>
                {saving ? '保存中…' : '保存片段'}
              </button>
            </div>
          </div>
        </div>
      )}
    </div>
  )
}
