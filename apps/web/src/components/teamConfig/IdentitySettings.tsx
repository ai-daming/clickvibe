import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { ApiError } from '../../api/client'
import type { CapabilityFailure } from '../../api/capabilityFailure'
import CapabilityFailureNotice from './CapabilityFailureNotice'
import IdentityModelFields from './IdentityModelFields'
import IdentityPreviewPane from './IdentityPreviewPane'
import ProjectFallbackModel from './ProjectFallbackModel'
import {
  ROLE_OPTIONS,
  ROLE_TOOL_CATALOG,
  composeDraftPreview,
  dedupeSnippetRefs,
  draftIdentityModel,
  isDeletable,
  proposeIdentityId,
  roleLabel,
  seedIdentityDraft,
  seedOverlayDraft,
  type IdentityDraft,
} from './identityDraftModel'
import './IdentitySettings.css'
import PixelAvatar from '../PixelAvatar'
import type {
  IdentityModel,
  IdentityOverlay,
  IdentityPreviewResponse,
  IdentityRole,
  ProjectIdentitiesView,
  PromptSnippet,
  TeamIdentity,
} from '../../api/team'
import {
  createGlobalIdentity,
  createProjectIdentity,
  deleteGlobalIdentity,
  deleteProjectIdentity,
  deleteProjectOverlay,
  getProjects,
  listGlobalIdentities,
  listProjectIdentities,
  previewIdentity,
  setProjectOverlay,
  updateGlobalIdentity,
  updateProjectIdentity,
} from '../../api/team'
import type { ProjectsResponse } from '../../api/types'

// #1087 「团队与规范 → 成员身份与提示词」: global + per-project unified
// identity management. Frontend-only: all reads/writes go through the real
// team API in ../../api/team. The parent tab shell owns the global snippet
// library (props snippets/snippetsReady) and keeps this component mounted
// after first visit; unsaved drafts live here, keyed per scope + identity,
// so scope switches, tab switches and failed saves never lose input.
//
// The right-hand preview always shows the authoritative stored layer-1 base
// and closing notice fetched from POST /api/identities/preview; the layer-2
// sections are recomposed locally from the current draft (identityDraftModel,
// mirroring identity_prompt.go) and are labelled as browser drafts — the
// server never previews a draft. An unsaved new identity uses the built-in
// identity of its chosen role as the stored base.
//
// Model-bearing writes go through the Server's #1082 config-time capability
// gate: a 422 response carries the missing CLI/model target and per-Runner
// diagnostics, rendered prominently without dropping the draft, and retry
// re-submits the latest draft. The project fallback tier lives in its own
// component (ProjectFallbackModel) and reads/writes the real /api/models
// project routes; there is no separate pre-check endpoint.

export interface IdentitySettingsProps {
  snippets: PromptSnippet[]
  snippetsReady: boolean
}

type Scope = 'global' | string // string = project name

interface PendingNew {
  id: string
  name: string
  role: IdentityRole
}

interface SaveFailure {
  action: string
  error: Error
  capability?: CapabilityFailure
}

function draftKey(scope: Scope, identityKey: string): string {
  return `${scope}:${identityKey}`
}

function LoadError({ message, onRetry }: { message: string; onRetry: () => void }) {
  return (
    <div role="alert" className="rounded border border-danger/40 bg-surface p-2 text-xs text-danger">
      <p>{message}</p>
      <button type="button" className="cv-id-btn mt-1" onClick={onRetry}>
        重试
      </button>
    </div>
  )
}

export default function IdentitySettings({ snippets, snippetsReady }: IdentitySettingsProps) {
  const [scope, setScope] = useState<Scope>('global')

  // ---- server data ----
  const [projects, setProjects] = useState<ProjectsResponse | null>(null)
  const [projectsError, setProjectsError] = useState<string | null>(null)
  const [globalIdentities, setGlobalIdentities] = useState<TeamIdentity[] | null>(null)
  const [globalError, setGlobalError] = useState<string | null>(null)
  const [projectViews, setProjectViews] = useState<Record<string, ProjectIdentitiesView>>({})
  // Load errors are keyed per project so a failure on one project never
  // suppresses the initial load of another project.
  const [projectErrors, setProjectErrors] = useState<Record<string, string>>({})

  // ---- editor state ----
  const [selectedId, setSelectedId] = useState<string | null>(null)
  const [drafts, setDrafts] = useState<Record<string, IdentityDraft>>({})
  const [pendingNew, setPendingNew] = useState<PendingNew | null>(null)
  const [modalOpen, setModalOpen] = useState(false)
  const [modalName, setModalName] = useState('')
  const [modalRole, setModalRole] = useState<IdentityRole>('worker')
  const [modalError, setModalError] = useState<string | null>(null)

  // ---- preview state ----
  // Each stored-preview request carries a token; only the response of the
  // latest request may touch storedPreview/loading/error, so a slow response
  // for a previous selection can never overwrite the current one.
  const previewReqRef = useRef(0)
  const [storedPreview, setStoredPreview] = useState<IdentityPreviewResponse | null>(null)
  const [previewLoading, setPreviewLoading] = useState(false)
  const [previewError, setPreviewError] = useState<string | null>(null)
  // Bumped after a successful write so the stored preview refetches.
  const [previewNonce, setPreviewNonce] = useState(0)
  const [builtinPreviews, setBuiltinPreviews] = useState<Partial<Record<IdentityRole, IdentityPreviewResponse>>>({})

  // ---- save state ----
  const [saving, setSaving] = useState(false)
  const [saveFailure, setSaveFailure] = useState<SaveFailure | null>(null)
  const [fallbackBusy, setFallbackBusy] = useState(false)
  // A failed save keeps a retry plan bound to the draft key it was started
  // for. The plan re-derives the request body from the *current* draft at
  // retry time, so edits made after a failed *save* are what gets submitted;
  // switching scope/identity clears the plan so retry can never target a
  // different key. Plans marked `staleOnEdit` (reset/delete/clear-style
  // operations) are instead dropped on any later edit of the same draft:
  // re-running their DELETE would wipe the new edits on success, so the
  // regular save button takes over instead.
  const saveRetryRef = useRef<{ key: string; staleOnEdit?: boolean; run: (d: IdentityDraft) => void } | null>(null)
  // #1087 race guards: project-view reads are ordered per project by
  // `viewReadSeqRef`, so two reads of one project can never land out of
  // order. Successful fallback-model commits are counted per project in
  // `defaultWriteGenRef`: a read started before such a commit still applies
  // the fresh identity fields from its response, but keeps the locally
  // committed `default` instead of the read's pre-write one. Writes and
  // reads are serialized by the shared busy lock; a failed fallback write
  // never bumps the generation, so a successful identity save's refresh is
  // never dropped.
  const defaultWriteGenRef = useRef<Record<string, number>>({})
  const viewReadSeqRef = useRef<Record<string, number>>({})

  const loadProjects = useCallback(() => {
    setProjectsError(null)
    getProjects()
      .then(setProjects)
      .catch((e: Error) => setProjectsError(e.message))
  }, [])
  useEffect(loadProjects, [loadProjects])

  const loadGlobal = useCallback(() => {
    setGlobalError(null)
    listGlobalIdentities()
      .then((r) => setGlobalIdentities(r.identities))
      .catch((e: Error) => setGlobalError(e.message))
  }, [])
  useEffect(loadGlobal, [loadGlobal])

  const loadProjectView = useCallback((project: string) => {
    const readSeq = (viewReadSeqRef.current[project] ?? 0) + 1
    viewReadSeqRef.current[project] = readSeq
    const defaultGenMark = defaultWriteGenRef.current[project] ?? 0
    setProjectErrors((prev) => ({ ...prev, [project]: '' }))
    listProjectIdentities(project)
      .then((view) => {
        // Only a newer read of the same project drops this response; data
        // from other projects' reads or writes never interferes (#1087).
        if (viewReadSeqRef.current[project] !== readSeq) return
        setProjectViews((prev) => {
          // A fallback-model commit of this project that happened after the
          // read started owns the `default` field; the read still refreshes
          // the identity fields (a failed fallback write bumps nothing, so
          // ordinary refreshes always land).
          const committed = prev[project]
          if ((defaultWriteGenRef.current[project] ?? 0) !== defaultGenMark && committed) {
            return { ...prev, [project]: { ...view, default: committed.default } }
          }
          return { ...prev, [project]: view }
        })
      })
      .catch((e: Error) => {
        if (viewReadSeqRef.current[project] !== readSeq) return
        setProjectErrors((prev) => ({ ...prev, [project]: e.message }))
      })
  }, [])

  useEffect(() => {
    if (scope !== 'global' && !projectViews[scope] && !projectErrors[scope]) loadProjectView(scope)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [scope])

  const view = scope === 'global' ? null : (projectViews[scope] ?? null)

  // Editing-context resolution for the current selection.
  const editing = useMemo(() => {
    if (pendingNew) return { pending: pendingNew as PendingNew, identity: null as TeamIdentity | null, overlay: null as IdentityOverlay | null, isProjectLocal: scope !== 'global' }
    if (!selectedId) return null
    if (scope === 'global') {
      const identity = globalIdentities?.find((i) => i.id === selectedId) ?? null
      return identity ? { pending: null, identity, overlay: null, isProjectLocal: false } : null
    }
    if (!view) return null
    const local = view.local.find((i) => i.id === selectedId)
    if (local) return { pending: null, identity: local, overlay: null, isProjectLocal: true }
    const identity = view.identities.find((i) => i.id === selectedId) ?? null
    if (!identity) return null
    return { pending: null, identity, overlay: view.overlays?.[selectedId] ?? null, isProjectLocal: false }
  }, [pendingNew, selectedId, scope, globalIdentities, view])

  const identityKey = pendingNew ? `pending:${pendingNew.id}` : (selectedId ?? '')
  const key = draftKey(scope, identityKey)

  // The draft for the current selection, seeded lazily from the stored
  // record; edits persist it so scope/tab switches and failed saves keep it.
  const draft: IdentityDraft = useMemo(() => {
    if (!editing) return null as unknown as IdentityDraft
    if (drafts[key]) return drafts[key]
    if (editing.pending) {
      return {
        name: editing.pending.name,
        description: '',
        prompt: '',
        snippetIds: [],
        enabled: true,
        overlayMode: 'append',
        promptAppend: '',
        snippetIdsAppend: [],
        model: null,
        effort: '',
        tools: null,
      }
    }
    if (scope === 'global' || editing.isProjectLocal) return seedIdentityDraft(editing.identity!)
    return seedOverlayDraft(editing.identity!, editing.overlay)
  }, [editing, drafts, key, scope])

  const updateDraft = useCallback(
    (patch: Partial<IdentityDraft> | ((d: IdentityDraft) => Partial<IdentityDraft>)) => {
      // A write in flight locks every control that could rewrite or switch
      // this identity's draft (#1087 regression): a late success clears the
      // whole draft via afterSave, so edits typed during the request would
      // be silently lost. The disabled attributes are the visible half of
      // this guard; this no-op is the uniform half.
      if (saving || fallbackBusy) return
      setDrafts((prev) => {
        const current = prev[key] ?? draft
        if (!current) return prev
        const p = typeof patch === 'function' ? patch(current) : patch
        return { ...prev, [key]: { ...current, ...p } }
      })
      // Editing after a failed reset/delete invalidates that retry plan
      // (#1087): applying it would re-run the old destructive DELETE and
      // drop the new edits on success. The failure notice goes with it so
      // the regular save becomes the only action for the changed draft.
      const plan = saveRetryRef.current
      if (plan && plan.key === key && plan.staleOnEdit) {
        const current = drafts[key] ?? draft
        if (current) {
          const p = typeof patch === 'function' ? patch(current) : patch
          const rec = current as unknown as Record<string, unknown>
          const changed = Object.keys(p).some((k) =>
            JSON.stringify(rec[k]) !== JSON.stringify((p as Record<string, unknown>)[k]),
          )
          if (changed) {
            saveRetryRef.current = null
            setSaveFailure(null)
          }
        }
      }
    },
    [key, draft, drafts, saving, fallbackBusy],
  )

  const role: IdentityRole = editing?.pending?.role ?? editing?.identity?.role ?? 'worker'

  // ---- authoritative stored preview ----
  const refreshStoredPreview = useCallback(() => {
    const token = ++previewReqRef.current
    const stale = () => token !== previewReqRef.current
    setPreviewError(null)
    setPreviewLoading(true)
    if (!editing || editing.pending) {
      // Unsaved new identity: the built-in identity of its role is the
      // authoritative stored base. Fetched once per role, globally scoped.
      const cached = builtinPreviews[role]
      if (cached) {
        setStoredPreview(cached)
        setPreviewLoading(false)
        return
      }
      previewIdentity({ id: role })
        .then((resp) => {
          if (stale()) return
          setBuiltinPreviews((prev) => ({ ...prev, [role]: resp }))
          setStoredPreview(resp)
        })
        .catch((e: Error) => {
          if (!stale()) setPreviewError(e.message)
        })
        .finally(() => {
          if (!stale()) setPreviewLoading(false)
        })
      return
    }
    previewIdentity({ project: scope === 'global' ? undefined : scope, id: editing.identity!.id })
      .then((resp) => {
        if (stale()) return
        setStoredPreview(resp)
      })
      .catch((e: Error) => {
        if (!stale()) setPreviewError(e.message)
      })
      .finally(() => {
        if (!stale()) setPreviewLoading(false)
      })
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [editing, scope, role, builtinPreviews])

  useEffect(() => {
    setStoredPreview(null)
    setSaveFailure(null)
    saveRetryRef.current = null
    if (editing) refreshStoredPreview()
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [key, scope, selectedId, pendingNew?.id, pendingNew?.role, previewNonce])

  const preview = useMemo(() => {
    if (!draft) return null
    return composeDraftPreview({
      scope: scope === 'global' ? 'global' : 'project',
      draft,
      isProjectLocal: editing?.isProjectLocal ?? false,
      isInheritedGlobal: scope !== 'global' && !!editing && !editing.pending && !editing.isProjectLocal,
      globalIdentity: globalIdentities?.find((i) => i.id === (editing?.identity?.id ?? '')) ?? null,
      storedSegments: storedPreview?.segments ?? null,
      snippets,
    })
  }, [draft, scope, editing, globalIdentities, storedPreview, snippets])

  // ---- identity list for the current scope ----
  const identityList: TeamIdentity[] = useMemo(() => {
    if (scope === 'global') return globalIdentities ?? []
    const resolved = view?.identities ?? []
    return [...resolved, ...(view?.local ?? [])]
  }, [scope, globalIdentities, view])

  // ---- save / delete / overlay reset ----
  // `busy` is the single write lock across both write families (#1087):
  // identity writes and fallback-model writes never overlap, so neither can
  // start a shared read that clobbers the other's committed result.
  const runSave = (action: string, fn: () => Promise<unknown>, after: () => void) => {
    if (saving || fallbackBusy) return
    setSaving(true)
    setSaveFailure(null)
    fn()
      .then(after)
      .catch((e: unknown) => {
        const error = e instanceof Error ? e : new Error('操作失败，请稍后重试')
        const capability = e instanceof ApiError ? e.capability : undefined
        setSaveFailure({ action, error, capability })
      })
      .finally(() => setSaving(false))
  }

  const identityBody = (d: IdentityDraft, id: string, r: IdentityRole): TeamIdentity => ({
    id,
    name: d.name.trim(),
    description: d.description.trim() || undefined,
    role: r,
    prompt: d.prompt.trim() || undefined,
    snippet_ids: d.snippetIds,
    model: draftIdentityModel(d),
    tools: d.tools,
    enabled: d.enabled,
  })

  const overlayBody = (d: IdentityDraft): IdentityOverlay =>
    d.overlayMode === 'override'
      ? {
          mode: 'override',
          prompt: d.prompt.trim(),
          snippet_ids: d.snippetIds,
          model: draftIdentityModel(d),
          tools: d.tools,
          enabled: d.enabled,
        }
      : {
          mode: 'append',
          prompt_append: d.promptAppend.trim(),
          snippet_ids_append: d.snippetIdsAppend,
          model: draftIdentityModel(d),
          tools: d.tools,
          enabled: d.enabled,
        }

  const afterSave = (refresh: () => void, clearKey?: string) => () => {
    saveRetryRef.current = null
    if (clearKey) setDrafts((prev) => { const { [clearKey]: _drop, ...rest } = prev; return rest })
    setPendingNew(null)
    setPreviewNonce((n) => n + 1) // stored data changed: refetch the authoritative preview
    refresh()
  }

  const handleSave = () => {
    if (!editing || !draft || saving || fallbackBusy) return
    // `run` receives the draft as an argument so a retry re-reads the
    // latest edits instead of the snapshot captured at the failed save.
    const run = (d: IdentityDraft) => {
      if (editing.pending) {
        const body = identityBody(d, editing.pending.id, editing.pending.role)
        if (scope === 'global') {
          runSave(
            '保存',
            () => createGlobalIdentity(body),
            afterSave(loadGlobal, key),
          )
        } else {
          runSave(
            '保存',
            () => createProjectIdentity(scope, body),
            afterSave(() => { loadProjectView(scope); loadGlobal() }, key),
          )
        }
        return
      }
      if (scope === 'global') {
        const id = editing.identity!.id
        runSave(
          '保存',
          () => updateGlobalIdentity(id, identityBody(d, id, editing.identity!.role)),
          afterSave(loadGlobal, key),
        )
      } else if (editing.isProjectLocal) {
        const id = editing.identity!.id
        runSave(
          '保存',
          () => updateProjectIdentity(scope, id, identityBody(d, id, editing.identity!.role)),
          afterSave(() => { loadProjectView(scope); loadGlobal() }, key),
        )
      } else {
        const id = editing.identity!.id
        runSave(
          '保存',
          () => setProjectOverlay(scope, id, overlayBody(d)),
          afterSave(() => loadProjectView(scope), key),
        )
      }
    }
    saveRetryRef.current = { key, run }
    run(draft)
  }

  const handleResetOverlay = () => {
    if (!editing || editing.pending || editing.isProjectLocal || scope === 'global') return
    const id = editing.identity!.id
    const run = () =>
      runSave(
        '恢复完全继承',
        () => deleteProjectOverlay(scope, id),
        afterSave(() => loadProjectView(scope), key),
      )
    saveRetryRef.current = { key, staleOnEdit: true, run: () => run() }
    run()
  }

  const handleDelete = () => {
    if (!editing || editing.pending || !isDeletable(editing.identity!)) return
    if (saving || fallbackBusy) return
    const id = editing.identity!.id
    const run = () => {
      if (scope === 'global') {
        runSave(
          '删除身份',
          () => deleteGlobalIdentity(id),
          afterSave(() => {
            loadGlobal()
            setSelectedId(null)
          }, key),
        )
      } else {
        runSave(
          '删除身份',
          () => deleteProjectIdentity(scope, id),
          afterSave(() => {
            loadProjectView(scope)
            loadGlobal()
            setSelectedId(null)
          }, key),
        )
      }
    }
    saveRetryRef.current = { key, staleOnEdit: true, run: () => run() }
    run()
  }

  const retrySave = () => {
    if (saving || fallbackBusy) return
    const plan = saveRetryRef.current
    if (!plan || plan.key !== key || !editing || !draft) return
    plan.run(draft)
  }

  const updateProjectDefault = useCallback((project: string, model: IdentityModel | null) => {
    // Only a successful fallback commit advances this project's write
    // generation and patches the `default` field (#1087).
    defaultWriteGenRef.current[project] = (defaultWriteGenRef.current[project] ?? 0) + 1
    setProjectViews((prev) => {
      const view = prev[project]
      if (!view) return prev
      return { ...prev, [project]: { ...view, default: model } }
    })
  }, [])

  const handleFallbackBusy = useCallback((busy: boolean) => {
    // No generation bump here: the busy lock alone serializes writes, and
    // an in-flight (possibly failing) fallback request must not invalidate
    // concurrent project reads of other projects.
    setFallbackBusy(busy)
  }, [])

  // ---- create modal ----
  // A pending new identity holds an unsaved draft (also after a failed
  // save). Switching scope or selection would strand it, so discard is
  // confirmed explicitly; declining keeps the pending draft in place.
  const confirmDiscardPending = () => {
    if (!pendingNew) return true
    // eslint-disable-next-line no-alert
    return window.confirm(`「${pendingNew.name}」尚未保存，离开将丢弃这份新身份草稿。确定放弃吗？`)
  }

  const leavePending = () => {
    if (!pendingNew) return true
    if (!confirmDiscardPending()) return false
    // Confirmed discard drops the pending draft from the map too, so
    // recreating an identity with the same name cannot revive the old
    // abandoned input (its id is derived deterministically from the name).
    const dropped = draftKey(scope, `pending:${pendingNew.id}`)
    setDrafts((prev) => {
      if (!prev[dropped]) return prev
      const { [dropped]: _drop, ...rest } = prev
      return rest
    })
    setPendingNew(null)
    return true
  }

  const openModal = () => {
    setModalName('')
    setModalRole('worker')
    setModalError(null)
    setModalOpen(true)
  }

  const confirmModal = () => {
    const name = modalName.trim()
    if (!name) {
      setModalError('请填写身份名称')
      return
    }
    const existing = identityList.map((i) => i.id)
    const id = proposeIdentityId(name, existing)
    if (existing.includes(id)) {
      setModalError('按名称生成的标识与现有身份冲突，请换个名称')
      return
    }
    // An unsaved new identity may already exist (including after a failed
    // save). Creating a new draft would silently replace it, so reuse the
    // leavePending confirmation and cleanup before the new draft is made;
    // declining keeps the old draft and the modal open.
    if (!leavePending()) return
    setPendingNew({ id, name, role: modalRole })
    setSelectedId(id)
    setModalOpen(false)
  }

  // ---- rendering ----
  const projectNames = projects?.projects ?? []

  const renderScopeSwitcher = () => (
    <div className="flex flex-wrap items-center gap-1.5" role="tablist" aria-label="管理范围">
      <button
        type="button"
        role="tab"
        aria-selected={scope === 'global'}
        disabled={saving || fallbackBusy}
        className={`cv-id-tab ${scope === 'global' ? 'cv-id-tab-active' : ''}`}
        onClick={() => {
          if (scope === 'global') return
          if (!leavePending()) return
          setSelectedId(null)
          setScope('global')
        }}
      >
        全局默认
      </button>
      {projectNames.map((name) => (
        <button
          key={name}
          type="button"
          role="tab"
          aria-selected={scope === name}
          disabled={saving || fallbackBusy}
          className={`cv-id-tab ${scope === name ? 'cv-id-tab-active' : ''}`}
          onClick={() => {
          if (name === scope) return
          if (!leavePending()) return
          setSelectedId(null)
          setScope(name)
        }}
        >
          {name}
        </button>
      ))}
    </div>
  )

  const mountedIds = useMemo(() => {
    if (!draft) return new Set<string>()
    if (scope !== 'global' && editing && !editing.pending && !editing.isProjectLocal && draft.overlayMode === 'append') {
      return new Set(dedupeSnippetRefs([editing.identity?.snippet_ids ?? [], draft.snippetIdsAppend]))
    }
    return new Set(draft.snippetIds)
  }, [draft, scope, editing])

  const toggleSnippet = (snippetId: string) => {
    if (scope !== 'global' && editing && !editing.pending && !editing.isProjectLocal && draft.overlayMode === 'append') {
      const inherited = (editing.identity?.snippet_ids ?? []).includes(snippetId)
      if (inherited) return // inherited mounts are not locally removable in append mode
      updateDraft((d) => ({
        snippetIdsAppend: d.snippetIdsAppend.includes(snippetId)
          ? d.snippetIdsAppend.filter((s) => s !== snippetId)
          : [...d.snippetIdsAppend, snippetId],
      }))
      return
    }
    updateDraft((d) => ({
      snippetIds: d.snippetIds.includes(snippetId) ? d.snippetIds.filter((s) => s !== snippetId) : [...d.snippetIds, snippetId],
    }))
  }

  const toolsCustom = draft?.tools !== null && draft?.tools !== undefined
  const catalog = ROLE_TOOL_CATALOG[role]

  const toggleTool = (name: string) => {
    updateDraft((d) => {
      const list = d.tools ?? []
      return { tools: list.includes(name) ? list.filter((t) => t !== name) : [...list, name] }
    })
  }

  if (!snippetsReady) {
    return (
      <div className="cv-id-root p-4 text-sm text-inkMuted">
        全局规范片段库加载中，身份编辑将在片段库就绪后开放。
      </div>
    )
  }

  return (
    <div className="cv-id-root space-y-3">
      <div className="cv-id-toolbar rounded border border-line bg-surfaceRaised p-2.5">
        <div className="mb-1.5 text-xs font-semibold text-inkMuted">管理范围</div>
        {projectsError ? (
          <LoadError message={`项目列表加载失败：${projectsError}`} onRetry={loadProjects} />
        ) : (
          renderScopeSwitcher()
        )}
      </div>

      <ProjectFallbackModel
        project={scope === 'global' ? null : scope}
        loaded={scope !== 'global' && !!view}
        stored={scope !== 'global' && view ? (view.default ?? null) : null}
        loadError={scope === 'global' ? null : (projectErrors[scope] || null)}
        onCommitted={updateProjectDefault}
        onBusyChange={handleFallbackBusy}
        disabled={saving || fallbackBusy}
      />

      <div className="cv-id-grid grid gap-3">
        {/* left: identity list */}
        <aside className="cv-id-pane-list rounded border border-line bg-surfaceRaised p-3" aria-label="身份列表">
          <div className="mb-2 flex items-center justify-between">
            <span className="text-xs font-semibold text-inkMuted">
              成员身份（{identityList.length}{pendingNew ? ' + 1 未保存' : ''}）
            </span>
            <button type="button" className="cv-id-btn cv-id-btn-primary" onClick={openModal} disabled={saving || fallbackBusy}>
              + 新增身份
            </button>
          </div>
          {globalError && <LoadError message={`全局身份加载失败：${globalError}`} onRetry={loadGlobal} />}
          {scope !== 'global' && projectErrors[scope] && (
            <LoadError message={`项目身份加载失败：${projectErrors[scope]}`} onRetry={() => loadProjectView(scope)} />
          )}
          <ul className="space-y-1">
            {identityList.map((identity) => (
              <li key={identity.id}>
                <button
                  type="button"
                  disabled={saving || fallbackBusy}
                  className={`cv-id-item w-full ${selectedId === identity.id && !pendingNew ? 'cv-id-item-active' : ''}`}
                  onClick={() => {
                  if (!pendingNew) {
                    setSelectedId(identity.id)
                    return
                  }
                  if (identity.id === selectedId) return
                  if (!leavePending()) return
                  setSelectedId(identity.id)
                }}
                >
                  <PixelAvatar name={identity.name} role={identity.role} />
                  <span className="font-semibold text-ink">{identity.name}</span>
                  <span className="cv-id-pill">{roleLabel(identity.role)}</span>
                  {scope !== 'global' && view?.local.some((l) => l.id === identity.id) && (
                    <span className="cv-id-pill">项目专属</span>
                  )}
                  {identity.enabled === false && <span className="cv-id-pill cv-id-pill-danger">已停用</span>}
                </button>
              </li>
            ))}
            {pendingNew && (
              <li>
                <button type="button" className="cv-id-item w-full cv-id-item-active cv-id-item-pending" onClick={() => setSelectedId(pendingNew.id)}>
                  <span className="font-semibold text-ink">{pendingNew.name}</span>
                  <span className="cv-id-pill">{roleLabel(pendingNew.role)}</span>
                  <span className="cv-id-pill cv-id-pill-danger">未保存</span>
                </button>
              </li>
            )}
          </ul>
        </aside>

        {/* middle: editor */}
        <section className="cv-id-pane-editor rounded border border-line bg-surfaceRaised p-4" aria-label="身份编辑">
          {!editing || !draft ? (
            <p className="text-sm text-inkMuted">从左侧选择一个身份，或新增身份开始编辑。</p>
          ) : (
            <div className="space-y-3 text-xs">
              <div className="flex flex-wrap items-start justify-between gap-2 border-b border-line pb-2">
                <div>
                  <div className="text-sm font-bold text-ink">
                    {draft.name || editing.identity?.name}
                    {!editing.pending && <span className="cv-id-pill ml-1">{roleLabel(role)}</span>}
                    {scope !== 'global' && editing.isProjectLocal && <span className="cv-id-pill ml-1">项目专属</span>}
                    {scope !== 'global' && !editing.pending && !editing.isProjectLocal && (
                      <span className="cv-id-pill ml-1">继承自全局</span>
                    )}
                  </div>
                  {!editing.pending && isDeletable(editing.identity!) ? (
                    <button type="button" className="cv-id-btn cv-id-btn-danger mt-1" onClick={handleDelete} disabled={saving || fallbackBusy}>
                      删除身份
                    </button>
                  ) : (
                    !editing.pending && <span className="cv-id-pill">基础身份不可删除</span>
                  )}
                </div>
                <label className="flex items-center gap-1">
                  <input
                    type="checkbox"
                    checked={draft.enabled}
                    disabled={saving || fallbackBusy}
                    onChange={(e) => updateDraft({ enabled: e.target.checked })}
                  />
                  启用
                </label>
              </div>

              {scope !== 'global' && !editing.pending && !editing.isProjectLocal && (
                <div className="rounded bg-surface p-2.5">
                  <div className="mb-1.5 font-semibold text-ink">项目定制方式</div>
                  <div className="flex gap-1.5">
                    <button
                      type="button"
                      disabled={saving || fallbackBusy}
                      className={`cv-id-btn ${draft.overlayMode === 'append' ? 'cv-id-btn-primary' : ''}`}
                      onClick={() =>
                        updateDraft((d) =>
                          d.overlayMode === 'append'
                            ? {}
                            : { overlayMode: 'append', promptAppend: '', snippetIdsAppend: [] },
                        )
                      }
                    >
                      默认追加
                    </button>
                    <button
                      type="button"
                      disabled={saving || fallbackBusy}
                      className={`cv-id-btn ${draft.overlayMode === 'override' ? 'cv-id-btn-primary' : ''}`}
                      onClick={() =>
                        updateDraft((d) =>
                          d.overlayMode === 'override'
                            ? {}
                            : { overlayMode: 'override', prompt: d.prompt || editing.identity!.prompt || '', snippetIds: [...d.snippetIds] },
                        )
                      }
                    >
                      克隆独立（覆盖）
                    </button>
                  </div>
                  {draft.overlayMode === 'append' && (
                    <button type="button" className="cv-id-btn mt-1.5" onClick={handleResetOverlay} disabled={saving || fallbackBusy}>
                      恢复完全继承（删除项目覆盖）
                    </button>
                  )}
                </div>
              )}
              {scope !== 'global' && editing.isProjectLocal && !editing.pending && (
                <div className="rounded bg-surface p-2 text-inkMuted">项目专属新建身份，无全局上层继承。</div>
              )}

              <label className="block space-y-1">
                <span className="font-semibold text-ink">名称</span>
                <input
                  type="text"
                  className="cv-id-input"
                  value={draft.name}
                  disabled={saving || fallbackBusy}
                  onChange={(e) => updateDraft({ name: e.target.value })}
                />
              </label>

              {/* The description is a global/own-record field; a clone-override
                  does not replace it, so it stays read-only there. */}
              {!(scope !== 'global' && !editing.pending && !editing.isProjectLocal && draft.overlayMode === 'override') && (
                <label className="block space-y-1">
                  <span className="font-semibold text-ink">定位说明</span>
                  <textarea
                    className="cv-id-input"
                    rows={2}
                    value={draft.description}
                    disabled={saving || fallbackBusy}
                    onChange={(e) => updateDraft({ description: e.target.value })}
                  />
                </label>
              )}

              <label className="block space-y-1">
                <span className="font-semibold text-ink">
                  {scope !== 'global' && !editing.pending && !editing.isProjectLocal && draft.overlayMode === 'append'
                    ? '项目追加提示词'
                    : scope !== 'global' && !editing.pending && !editing.isProjectLocal && draft.overlayMode === 'override'
                      ? '项目覆盖提示词（整体替换全局层）'
                      : '层 2：专业提示词'}
                </span>
                {scope !== 'global' && !editing.pending && !editing.isProjectLocal && draft.overlayMode === 'append' ? (
                  <textarea
                    className="cv-id-input"
                    rows={6}
                    value={draft.promptAppend}
                    disabled={saving || fallbackBusy}
                    onChange={(e) => updateDraft({ promptAppend: e.target.value })}
                  />
                ) : (
                  <textarea
                    className="cv-id-input"
                    rows={6}
                    value={draft.prompt}
                    disabled={saving || fallbackBusy}
                    onChange={(e) => updateDraft({ prompt: e.target.value })}
                  />
                )}
              </label>

              <fieldset className="space-y-1.5">
                <legend className="font-semibold text-ink">挂载全局规范片段</legend>
                {snippets.length === 0 ? (
                  <p className="text-inkMuted">片段库为空，可先在「全局规范片段库」中新增。</p>
                ) : (
                  <ul className="grid grid-cols-1 gap-1.5 sm:grid-cols-2">
                    {snippets.map((sn) => {
                      const inherited =
                        scope !== 'global' &&
                        !!editing && !editing.pending && !editing.isProjectLocal &&
                        draft.overlayMode === 'append' &&
                        (editing.identity?.snippet_ids ?? []).includes(sn.id)
                      return (
                        <li key={sn.id}>
                          <label className={`cv-id-snippet flex items-start gap-2 ${inherited ? 'cv-id-snippet-inherited' : ''}`}>
                            <input
                              type="checkbox"
                              className="mt-0.5"
                              checked={mountedIds.has(sn.id)}
                              disabled={inherited || saving}
                              onChange={() => toggleSnippet(sn.id)}
                            />
                            <span className="min-w-0">
                              <span className="block truncate font-medium text-ink">{sn.name}</span>
                              <span className="block text-[11px] text-inkMuted">
                                {sn.id}
                                {inherited ? ' · 继承自全局' : ''}
                              </span>
                            </span>
                          </label>
                        </li>
                      )
                    })}
                  </ul>
                )}
              </fieldset>

              <div className="rounded bg-surface p-2.5 space-y-2">
                <div className="font-semibold text-ink">模型覆盖（先选 CLI，再选模型；留空使用兜底模型）</div>
                <IdentityModelFields
                  value={draft.model ?? null}
                  disabled={saving || fallbackBusy}
                  onChange={(v: IdentityModel | null) =>
                    updateDraft({ model: v ? { cli: v.cli, model: v.model } : null })
                  }
                />
              </div>

              <details className="rounded bg-surface p-2.5">
                <summary className="cursor-pointer select-none font-semibold text-ink">高级选项（effort 与工具收窄）</summary>
                <div className="mt-2 space-y-2">
                  <label className="block space-y-1">
                    <span className="font-medium text-ink">effort（留空继承）</span>
                    <input
                      type="text"
                      className="cv-id-input"
                      value={draft.effort}
                      disabled={saving || fallbackBusy}
                      onChange={(e) => updateDraft({ effort: e.target.value })}
                      placeholder="如 high"
                    />
                    <span className="block text-[11px] text-inkMuted">仅格式提示：小写字母开头的短标识，服务端在保存时校验。</span>
                  </label>
                  <fieldset className="space-y-1.5">
                    <legend className="font-medium text-ink">工具白名单</legend>
                    <label className="flex items-center gap-1.5">
                      <input
                        type="radio"
                        name={`tools-${key}`}
                        checked={!toolsCustom}
                        disabled={saving || fallbackBusy}
                        onChange={() => updateDraft({ tools: null })}
                      />
                      继承该权限范围的完整工具集
                    </label>
                    <label className="flex items-center gap-1.5">
                      <input
                        type="radio"
                        name={`tools-${key}`}
                        checked={toolsCustom}
                        disabled={saving || fallbackBusy}
                        onChange={() => updateDraft({ tools: [] })}
                      />
                      自定义白名单（只能做减法收窄）
                    </label>
                    {toolsCustom && (
                      <ul className="flex flex-wrap gap-1.5">
                        {catalog.map((name) => (
                          <li key={name}>
                            <label className={`cv-id-tool ${draft.tools?.includes(name) ? 'cv-id-tool-on' : ''}`}>
                              <input
                                type="checkbox"
                                checked={draft.tools?.includes(name) ?? false}
                                disabled={saving || fallbackBusy}
                                onChange={() => toggleTool(name)}
                              />
                              {name}
                            </label>
                          </li>
                        ))}
                      </ul>
                    )}
                    <span className="block text-[11px] text-inkMuted">
                      工具名单为编辑辅助，最终以服务端保存时按权限上限的校验为准。
                    </span>
                  </fieldset>
                </div>
              </details>

              <div className="flex flex-wrap items-center gap-2 border-t border-line pt-2">
                <button type="button" className="cv-id-btn cv-id-btn-primary" onClick={handleSave} disabled={saving || fallbackBusy}>
                  {saving ? '保存中…' : '保存'}
                </button>
                {!saveFailure && <span className="text-inkMuted">改动在保存前仅保留在本页草稿中。</span>}
              </div>
              {saveFailure && (
                <CapabilityFailureNotice
                  title={`${saveFailure.action}失败`}
                  error={saveFailure.error}
                  capability={saveFailure.capability}
                  onRetry={retrySave}
                  retryDisabled={saving || fallbackBusy}
                />
              )}
            </div>
          )}
        </section>

        {/* right: live preview */}
        <div className="cv-id-pane-preview rounded border border-line bg-surfaceRaised p-4">
          {preview ? (
            <IdentityPreviewPane
              segments={preview.segments}
              draftFlags={preview.draftFlags}
              hasStoredBase={preview.hasStoredBase}
              missingSnippetIds={preview.missingSnippetIds}
              previewError={previewError}
              onRetryPreview={refreshStoredPreview}
              previewLoading={previewLoading}
            />
          ) : (
            <p className="text-sm text-inkMuted">选择身份后显示完整提示词预览。</p>
          )}
        </div>
      </div>

      {/* single-role create modal */}
      {modalOpen && (
        <div className="cv-id-modal" role="dialog" aria-modal="true" aria-label="新增身份">
          <div className="cv-id-modal-card rounded border border-line bg-surfaceRaised p-4 text-xs">
            <h2 className="mb-2 text-sm font-bold text-ink">新增身份（{scope === 'global' ? '全局' : `项目 ${scope}`}）</h2>
            <label className="mb-2 block space-y-1">
              <span className="font-semibold text-ink">名称</span>
              <input type="text" className="cv-id-input" value={modalName} onChange={(e) => setModalName(e.target.value)} />
            </label>
            <fieldset className="mb-2">
              <legend className="font-semibold text-ink">权限（单选，创建后不可更改）</legend>
              <ul className="mt-1 space-y-1">
                {ROLE_OPTIONS.map((r) => (
                  <li key={r.value}>
                    <label className="flex items-start gap-2">
                      <input
                        type="radio"
                        name="identity-role"
                        className="mt-0.5"
                        checked={modalRole === r.value}
                        onChange={() => setModalRole(r.value)}
                      />
                      <span>
                        <span className="font-medium text-ink">{r.label}</span>
                        <span className="block text-[11px] text-inkMuted">{r.hint}</span>
                      </span>
                    </label>
                  </li>
                ))}
              </ul>
            </fieldset>
            {modalError && (
              <p role="alert" className="mb-2 text-danger">
                {modalError}
              </p>
            )}
            <div className="flex justify-end gap-1.5">
              <button type="button" className="cv-id-btn" onClick={() => setModalOpen(false)}>
                取消
              </button>
              <button type="button" className="cv-id-btn cv-id-btn-primary" onClick={confirmModal}>
                创建草稿
              </button>
            </div>
          </div>
        </div>
      )}
    </div>
  )
}
