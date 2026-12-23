import { useCallback, useEffect, useId, useMemo, useRef, useState } from 'react'
import { apiGet } from '../api/client'
import type { ConvView, Item, ItemsResponse, Message, TalkTurn } from '../api/types'
import { ArrowLeft, GitBranch, Layers, PanelRight, X } from 'lucide-react'
import {
  ProjectNav,
  ProjectPicker,
  pages,
  pending,
  useProjectScope,
  type ProjectPage as Page,
  type ProjectScope,
} from './ProjectNav'
import ProjectPage from './ProjectPage'
import { normalizeConvView } from '../lib/derive'
import type { FocusIssue, OpsLocateTarget } from './ops/contracts'
import type { LogLocate, UsageLocate } from './ops/locate'
import Canvas from './Canvas'
import ChatPane from './ChatPane'
import ConversationList from './ConversationList'
import StartPage from './StartPage'
import type { ApprovalLock } from './ApproveButton'

// Workspace owns the workbench data: projects, the conversation list, the
// selected conversation's snapshot and the desk items of bound issues.
// Every fetch carries a generation ticket so a late response from a
// superseded scope (conversation switched mid-flight) is discarded and can
// never overwrite the currently selected conversation.
//
// focusIssue is the shared entry point for the ops jump contract: opening
// the conversation / development dialog of one project+issue. A related
// conversation from the list is opened directly; an issue with no related
// session opens its development dialog through /api/issues/discussion,
// which works for any ticket the desk knows (including history).
// onFocusConsumed lets App clear the request.

interface WorkspaceProps {
  onNavigate?: () => void
  onReturnToSystem?: () => void
  active?: boolean
  focusIssue?: FocusIssue | null
  onFocusConsumed?: () => void
  /** Issue #646: forward the replay's cross-entry locates to the shell. */
  onLocate?: (target: OpsLocateTarget) => void
}

function discussionConvId(project: string, issue: string): string {
  return `issue:${project}#${issue}`
}

async function readDiscussion(project: string, issue: string) {
  const data = await apiGet<ConvView>(
    `/api/issues/discussion?project=${encodeURIComponent(project)}&issue=${encodeURIComponent(issue)}`,
  )
  if (
    (data.project && data.project !== project) ||
    (data.issue_id && data.issue_id !== issue) ||
    (data.item && (data.item.project !== project || data.item.issue.id !== issue))
  ) {
    throw new Error('讨论与当前工单不匹配，请重新打开')
  }
  return data
}

function discussionError(err: unknown, project: string, issue: string) {
  const scope = `读取工单讨论失败（${project} #${issue}）`
  return err instanceof Error ? `${scope}：${err.message}` : scope
}

export default function Workspace(props: WorkspaceProps) {
  const state = useProjectScope(props.focusIssue)
  // Preserve which project page was open, never its project-specific data.
  const [page, setPage] = useState<Page>('desk')
  const scope = {
    ...state,
    select: (project: string) => {
      props.onFocusConsumed?.()
      state.select(project)
      props.onNavigate?.()
    },
  }
  if (!scope.project)
    return (
      <>
        <aside className="cv-side">{scope.projects.length > 0 && <ProjectPicker scope={scope} />}</aside>
        <main className="cv-main">
          {scope.error ? (
            <div className="m-auto p-6">
              <p role="alert" className="cv-error">
                {scope.error}
              </p>
              <button className="cv-button" onClick={scope.retry}>
                重试
              </button>
            </div>
          ) : (
            <p role="status" className="m-auto text-sm text-inkMuted">
              正在读取项目…
            </p>
          )}
        </main>
      </>
    )
  // Changing project disposes the entire old selection including write intents,
  // file previews and in-flight callbacks before rendering the new project.
  return <ProjectDesk key={scope.project} scope={scope} page={page} setPage={setPage} {...props} />
}

function ProjectDesk({
  page,
  setPage,
  scope,
  focusIssue,
  onFocusConsumed,
  onLocate,
  active = true,
  onNavigate,
  onReturnToSystem,
}: WorkspaceProps & { scope: ProjectScope; page: Page; setPage: (page: Page) => void }) {
  const { project: current, directory } = scope
  const modelEnabled = directory?.model_enabled !== false
  const roundTimeoutMs = directory?.round_timeout_ms
  const [itemsError, setItemsError] = useState<string | null>(null)
  const [itemsLoading, setItemsLoading] = useState(true)
  const [details, setDetails] = useState(false)
  const [wideDetails, setWideDetails] = useState(false)
  const railId = useId()
  const conversation = useRef<HTMLElement>(null)
  const detailButton = useRef<HTMLButtonElement>(null)
  const closeButton = useRef<HTMLButtonElement>(null)
  const closeDetails = useCallback(() => {
    setDetails(false)
    detailButton.current?.focus({ preventScroll: true })
  }, [])
  useEffect(() => {
    const wide = window.matchMedia?.('(min-width: 1140px)')
    if (!wide) return
    const resize = () => {
      setWideDetails(wide.matches)
      if (wide.matches) setDetails(false)
    }
    resize()
    wide.addEventListener('change', resize)
    return () => wide.removeEventListener('change', resize)
  }, [])
  useEffect(() => {
    if (!details) return
    const pane = conversation.current
    if (pane) pane.inert = true
    closeButton.current?.focus()
    return () => {
      if (pane) pane.inert = false
    }
  }, [details])
  const [railHidden, setRailHidden] = useState(false)
  const [projectLocate, setProjectLocate] = useState<{
    locate: LogLocate | UsageLocate
    nonce: number
  } | null>(null)
  const [convs, setConvs] = useState<ConvView[]>([])
  const [items, setItems] = useState<Item[]>([])
  const [selectedId, setSelectedId] = useState<string | null>(null)
  const [conv, setConv] = useState<ConvView | null>(null)
  // issueTarget marks a conversation-less development dialog opened by
  // project+issue: refresh re-reads /api/issues/discussion instead of a
  // conversation id that may not exist yet.
  const [issueTarget, setIssueTarget] = useState<{ project: string; issue: string } | null>(null)
  // The desk's single-issue read can return a closed item missing from the
  // open /api/items list; keep it as a fallback for the selected issue.
  const [discussionItem, setDiscussionItem] = useState<Item | null>(null)
  // Issue-side discussion of the bound conversation, keyed by conversation
  // and issue identity. The key makes stale data from a previously opened
  // conversation invisible during the in-flight discussion fetch: setConv(B)
  // renders immediately with B's own snapshot while A's discussion result is
  // still held, and it can never be shown against B.
  const [issueDiscussion, setIssueDiscussion] = useState<{
    convId: string
    project: string
    issueId: string
    messages: Message[]
  } | null>(null)
  const [error, setError] = useState<string | null>(null)
  const [detailError, setDetailError] = useState<string | null>(null)
  const [discussionReadError, setDiscussionReadError] = useState<string | null>(null)
  const [listError, setListError] = useState<string | null>(null)
  const [listLoaded, setListLoaded] = useState(false)
  // One shared in-flight state for every desk action (approve, pause, reply…):
  // the left decision card and the right delivery card each render an
  // approve entry, and both must disable together so an in-flight
  // /api/actions request can never be submitted twice.
  const [actionBusy, setActionBusy] = useState(false)

  const convGen = useRef(0)
  const loadingDetail = useRef(false)
  const listGen = useRef(0)
  const itemsGen = useRef(0)
  const locateNonce = useRef(0)
  // The conversation the user intends to view, updated the moment a
  // selection is made (not on render): refreshes started by an older
  // view must follow the new target, never reopen the old conversation
  // after they return.
  const selectedIdRef = useRef<string | null>(null)
  // A failed refresh of the displayed view keeps its snapshot and composer.
  const displayedIdRef = useRef<string | null>(null)
  const [approvalError, setApprovalError] = useState<{ intent: object; message: string } | null>(null)
  // Real approval receipt notice, scoped to the candidate (head/base) so it
  // survives the status moving to queue/merged but never crosses candidates.
  const [approvalNotice, setApprovalNotice] = useState<{ key: string; message: string } | null>(null)
  // Failed-readback approval locks live in the workspace keyed by candidate
  // identity so switching collaboration records (which remounts the timeline)
  // and returning cannot silently drop the lock.
  const [approvalLocks, setApprovalLocks] = useState<Record<string, ApprovalLock>>({})
  const onApprovalLockChange = useCallback((key: string, lock: ApprovalLock | null) => {
    setApprovalLocks((prev) => {
      if (lock) return prev[key] === lock ? prev : { ...prev, [key]: lock }
      if (!(key in prev)) return prev
      const next = { ...prev }
      delete next[key]
      return next
    })
  }, [])
  // Preserve the request identity of an unconfirmed approval across a record
  // switch so a later retry reconciles the same write instead of duplicating it.
  const approveIntents = useRef(new Map<string, { current: string | null }>())
  // Conflict (409) notice from the desk approve entries. It must survive
  // a head change and entry remounts, so it lives here and only clears
  // on the next approve attempt, a selection change or a new requirement.
  const [deskNotice, setDeskNotice] = useState<string | null>(null)

  const itemOf = useCallback(
    (c: ConvView) => {
      if (!c.issue_id) return undefined
      const open = items.find((i) => i.project === c.project && i.issue.id === c.issue_id)
      if (open) return open
      return discussionItem && discussionItem.project === c.project && discussionItem.issue.id === c.issue_id
        ? discussionItem
        : undefined
    },
    [items, discussionItem],
  )

  const refreshList = useCallback(async () => {
    const mine = ++listGen.current
    try {
      const d = await apiGet<{ conversations: ConvView[] }>('/api/conversations')
      if (mine !== listGen.current) return false
      setConvs((d.conversations ?? []).filter((c) => c.project === current).map(normalizeConvView))
      setListLoaded(true)
      setListError(null)
      return true
    } catch (err) {
      if (mine !== listGen.current) return false
      setListError(err instanceof Error ? err.message : '读取会话列表失败')
      return false
    }
  }, [current])

  const refreshItems = useCallback(async () => {
    const mine = ++itemsGen.current
    setItemsLoading(true)
    try {
      const d = await apiGet<ItemsResponse>(`/api/items?project=${encodeURIComponent(current)}`)
      if (mine !== itemsGen.current) return false
      setItems((d.items ?? []).filter((i) => i.project === current))
      setItemsError(null)
      return true
    } catch (err) {
      if (mine === itemsGen.current) setItemsError(err instanceof Error ? err.message : '读取工单失败')
      return false
    } finally {
      if (mine === itemsGen.current) setItemsLoading(false)
    }
  }, [current])

  // A selection in flight has no write target. A refresh of the same
  // selection, however, must keep its mounted composer and attachments.
  const beginSelection = useCallback((id: string) => {
    loadingDetail.current = true
    selectedIdRef.current = id
    if (displayedIdRef.current === id) return
    displayedIdRef.current = null
    setSelectedId(id)
    setConv(null)
    setError(null)
    setDetailError(null)
    setDiscussionReadError(null)
    setDeskNotice(null)
    setApprovalNotice(null)
    setIssueTarget(null)
    setDiscussionItem(null)
  }, [])

  const openConv = useCallback(
    async (id: string): Promise<boolean> => {
      const mine = ++convGen.current
      beginSelection(id)
      let discussionOk = true
      try {
        const c = await apiGet<ConvView>(`/api/conversations/${encodeURIComponent(id)}`)
        if (mine !== convGen.current) return false // switched away mid-flight: drop
        if (c.id !== id || c.project !== current) throw new Error('会话与当前项目不匹配，请重新打开')
        setDetailError(null)
        setConv(normalizeConvView(c))
        setSelectedId(id)
        selectedIdRef.current = id
        displayedIdRef.current = id
        setError(null)
        if (c.issue_id && c.project) {
          // The bound conversation snapshot carries only the user's own
          // messages plus status templates; the Lead's questions and the
          // issue-side discussion live in /api/issues/discussion, which the
          // server merges with this conversation's own server notices.
          try {
            const d = await readDiscussion(c.project, c.issue_id)
            if (mine !== convGen.current) return false
            const msgs = Array.isArray(d.messages) ? d.messages : []
            setIssueDiscussion({ convId: id, project: c.project, issueId: c.issue_id, messages: msgs })
            if (d.item) setDiscussionItem(d.item)
            setDiscussionReadError(null)
          } catch (err) {
            if (mine !== convGen.current) return false
            setDiscussionReadError(discussionError(err, c.project, c.issue_id))
            discussionOk = false
          }
        } else {
          setIssueDiscussion(null)
          setDiscussionItem(null)
          setDiscussionReadError(null)
        }
        return discussionOk
      } catch (err) {
        if (mine !== convGen.current) return false
        const message = err instanceof Error ? err.message : '读取会话失败'
        if (displayedIdRef.current === id) {
          // A refresh of the conversation the user is looking at failed:
          // keep the last snapshot and the composer (typed input never
          // drops); surface the failure in the corner banner instead.
          setDetailError(message)
        } else {
          setConv(null)
          setError(message)
        }
        return false
      } finally {
        if (mine === convGen.current) loadingDetail.current = false
      }
    },
    [current, beginSelection],
  )

  // The conversation-less entry: /api/issues/discussion answers for any
  // ticket the desk knows, including closed history and tickets that only
  // ever had a Feishu/development session (development conversations are
  // intentionally absent from /api/conversations). The returned snapshot
  // carries the issue comments and the current desk item, so the same
  // dev-mode ChatPane/Canvas opens immediately and the first comment is
  // delivered by project+issue.
  const openIssueDiscussion = useCallback(
    async (project: string, issue: string): Promise<boolean> => {
      const mine = ++convGen.current
      // The server assigns a conversation ID on the first send. Keep the view
      // keyed by the issue throughout so that assigning the ID keeps the draft.
      const selection = discussionConvId(project, issue)
      beginSelection(selection)
      setIssueTarget({ project, issue })
      try {
        const d = await readDiscussion(project, issue)
        if (mine !== convGen.current) return false
        const targetProject = d.project || project
        const targetIssue = d.issue_id || issue
        const view = normalizeConvView({
          ...d,
          id: d.id || selection,
          kind: d.kind || 'development',
          project: targetProject,
          issue_id: targetIssue,
          updated_at: d.updated_at || new Date().toISOString(),
        })
        setConv(view)
        setSelectedId(selection)
        displayedIdRef.current = selection
        setIssueDiscussion(null)
        if (d.item) setDiscussionItem(d.item)
        setDetailError(null)
        setDiscussionReadError(null)
        setError(null)
        return true
      } catch (err) {
        if (mine !== convGen.current) return false
        if (displayedIdRef.current === selection) {
          setDiscussionReadError(discussionError(err, project, issue))
          return false
        }
        setError(discussionError(err, project, issue))
        return false
      } finally {
        if (mine === convGen.current) loadingDetail.current = false
      }
    },
    [beginSelection],
  )

  const select = useCallback(
    (id: string) => {
      setDeskNotice(null)
      setDetailError(null)
      setProjectLocate(null)
      onFocusConsumed?.()
      void openConv(id)
      setPage('desk')
      setDetails(false)
      onNavigate?.()
    },
    [openConv, onNavigate, onFocusConsumed],
  )

  // Project observation keeps issue/member/call locates inside the current
  // project instead of bouncing to the system center. A locate belongs to
  // its recorded project: a foreign project is handed to the shell, and a
  // project switch remounts ProjectDesk so no old locate survives.
  const handleLocate = useCallback(
    (target: OpsLocateTarget) => {
      setDetails(false)
      if (target.view === 'collab') {
        onLocate?.(target)
        return
      }
      const targetProject = target.locate.project?.trim()
      if (targetProject && targetProject !== current) {
        onLocate?.(target)
        return
      }
      setProjectLocate({ locate: target.locate, nonce: ++locateNonce.current })
      setPage(target.view)
      onNavigate?.()
    },
    [current, onLocate, onNavigate],
  )

  const refreshSelected = useCallback(
    async (origin?: string): Promise<boolean> => {
      // A refresh belongs to the conversation it was started from: if the
      // user has already moved elsewhere, only the list/items get
      // refreshed — the old conversation is never reopened.
      const target = selectedIdRef.current
      let selectedOk = true
      if (target && (!origin || target === origin)) {
        selectedOk = issueTarget
          ? await openIssueDiscussion(issueTarget.project, issueTarget.issue)
          : await openConv(target)
      }
      const [, itemsOk] = await Promise.all([refreshList(), refreshItems()])
      // Approval readback needs both the selected discussion/item and the
      // desk item list to have been read successfully.
      return selectedOk && itemsOk
    },
    [issueTarget, openConv, openIssueDiscussion, refreshList, refreshItems],
  )

  const newRequirement = useCallback(() => {
    convGen.current++ // in-flight detail responses die here
    loadingDetail.current = false
    setProjectLocate(null)
    selectedIdRef.current = null
    displayedIdRef.current = null
    setSelectedId(null)
    setConv(null)
    setIssueTarget(null)
    setIssueDiscussion(null)
    setDeskNotice(null)
    setApprovalNotice(null)
    setDetailError(null)
    setDiscussionReadError(null)
    setDiscussionItem(null)
    setError(null)
    setDetails(false)
    setPage('desk')
  }, [])

  const onCreated = useCallback(
    (turn: TalkTurn) => {
      if (turn.item && turn.item.project !== current) {
        setDeskNotice('讨论回执与当前项目不匹配，请检查会话列表。')
        void refreshList()
        return
      }
      if (selectedIdRef.current) {
        void refreshList()
        return
      }
      selectedIdRef.current = turn.conversation_id
      displayedIdRef.current = turn.conversation_id
      setDeskNotice(null)
      setDetailError(null)
      setDiscussionReadError(null)
      setConv({
        id: turn.conversation_id,
        kind: 'web',
        project: current,
        messages: [],
        drafts: [],
        confirms: {},
        updated_at: new Date().toISOString(),
      })
      setSelectedId(turn.conversation_id)
      setIssueTarget(null)
      setDiscussionItem(null)
      // The talk response is only a turn receipt; the authoritative
      // snapshot (project, messages, draft) comes from reading the real
      // conversation right after creation.
      void openConv(turn.conversation_id)
      void refreshList()
    },
    [openConv, refreshList, current],
  )

  // The ops jump: once the conversation list is known, open the matching
  // conversation, or open the project+issue development dialog directly when
  // no related session exists. A failed list read never concludes "no
  // session" — the request stays pending and is retried on the next load.
  useEffect(() => {
    if (!focusIssue || focusIssue.project !== current) return
    setProjectLocate(null)
    const match = convs.find((c) => c.project === focusIssue.project && c.issue_id === focusIssue.issue)
    if (match) {
      void openConv(match.id)
      setPage('desk')
      setDetails(false)
      onFocusConsumed?.()
    } else if (listLoaded) {
      void openIssueDiscussion(focusIssue.project, focusIssue.issue)
      setPage('desk')
      setDetails(false)
      onFocusConsumed?.()
    }
  }, [focusIssue, current, convs, listLoaded, openConv, openIssueDiscussion, onFocusConsumed])

  useEffect(() => {
    if (!active) return
    const refresh = () => {
      void refreshList()
      void refreshItems()
    }
    refresh()
    const timer = setInterval(() => {
      if (!document.hidden) refresh()
    }, 30000)
    return () => clearInterval(timer)
  }, [active, refreshList, refreshItems])

  const project = conv?.project
  const issue = conv?.issue_id
  const directDiscussion = issueTarget !== null
  useEffect(() => {
    if (!active || !project || !issue || !selectedId) return
    let stopped = false
    let reading = false
    const timer = setInterval(async () => {
      if (document.hidden || reading || loadingDetail.current || selectedIdRef.current !== selectedId) return
      const mine = convGen.current
      const current = () => !stopped && mine === convGen.current
      reading = true
      try {
        const d = await readDiscussion(project, issue)
        if (!current()) return
        const messages = Array.isArray(d.messages) ? d.messages : []
        if (directDiscussion) {
          // This entry has no pre-binding history. The discussion is its snapshot.
          setConv((view) => view && { ...view, id: d.id || view.id, messages })
        } else {
          setIssueDiscussion({ convId: selectedId, project, issueId: issue, messages })
        }
        if (d.item) setDiscussionItem(d.item)
        setDiscussionReadError(null)
      } catch (err) {
        if (current()) setDiscussionReadError(discussionError(err, project, issue))
      } finally {
        reading = false
      }
    }, 5_000)
    return () => {
      stopped = true
      clearInterval(timer)
    }
  }, [active, project, issue, selectedId, directDiscussion])

  const selectedTurn = useMemo(() => (selectedId && conv ? itemOf(conv) : undefined), [selectedId, conv, itemOf])

  // Candidate identity for approval receipts: status is deliberately left
  // out so the real "approved" receipt survives the queue/merge readback,
  // while a new head/base or selection starts a fresh identity.
  const candidateKey = useMemo(
    () => JSON.stringify([selectedId, project, issue, selectedTurn?.pr?.head ?? '', selectedTurn?.pr?.base ?? '']),
    [selectedId, project, issue, selectedTurn?.pr?.head, selectedTurn?.pr?.base],
  )
  useEffect(() => {
    setApprovalNotice(null)
  }, [candidateKey])
  const approveIntentKey = JSON.stringify([
    selectedId, project ?? '', issue ?? '', selectedTurn?.pr?.head ?? '', selectedTurn?.pr?.base ?? '', selectedTurn?.status ?? '',
  ])
  const approveIntent = useMemo(() => {
    const existing = approveIntents.current.get(approveIntentKey)
    if (existing) return existing
    const created = { current: null as string | null }
    approveIntents.current.set(approveIntentKey, created)
    return created
  }, [approveIntentKey])
  const readError = detailError ?? discussionReadError ?? itemsError
  const approval = {
    approveIntent,
    actionBusy,
    onActionBusyChange: setActionBusy,
    onConflict: (message: string | null) => {
      if (selectedIdRef.current === selectedId) setDeskNotice(message)
    },
    onApprovalError: (message: string | null) => {
      if (selectedIdRef.current === selectedId)
        setApprovalError(message ? { intent: approveIntent, message } : null)
    },
    onApproved: (message: string | null) => {
      if (selectedIdRef.current === selectedId)
        setApprovalNotice(message ? { key: candidateKey, message } : null)
    },
    onRefresh: () => refreshSelected(selectedId ?? undefined),
    readError,
    approvalLocks,
    onApprovalLockChange,
  }
  const approvalMessage = approvalError?.intent === approveIntent ? approvalError.message : null
  const notice = approvalMessage ?? detailError ?? discussionReadError

  const openItem = (target: string, id: string) => {
    if (target !== current) return
    setProjectLocate(null)
    const linked = convs.find((c) => c.issue_id === id)
    if (linked) select(linked.id)
    else {
      setDeskNotice(null)
      setPage('desk')
      setDetails(false)
      void openIssueDiscussion(current, id)
    }
  }
  const go = (next: Page) => {
    onFocusConsumed?.()
    setDetails(false)
    setProjectLocate(null)
    if (next === 'desk') newRequirement()
    else setPage(next)
    onNavigate?.()
  }
  const search = useCallback(() => {
    onFocusConsumed?.()
    setDetails(false)
    setProjectLocate(null)
    setPage('list')
    onNavigate?.()
    requestAnimationFrame(() => document.querySelector<HTMLInputElement>('.cv-search input')?.focus())
  }, [onNavigate, onFocusConsumed])
  useEffect(() => {
    if (!active) return
    const shortcut = (event: KeyboardEvent) => {
      if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === 'k') {
        event.preventDefault()
        search()
      }
      if (event.key === 'Escape' && details) closeDetails()
    }
    document.addEventListener('keydown', shortcut)
    return () => document.removeEventListener('keydown', shortcut)
  }, [active, search, details, closeDetails])

  const desk = page === 'desk' || !!focusIssue
  const heading = !desk ? pages[page] : issue ? '#' + issue : conv ? '需求讨论' : pages.desk
  return (
    <>
      {active && (
        <aside className="cv-side" aria-label="会话列表">
          <ProjectPicker scope={scope} />
          <div className="cv-scroll">
            <ProjectNav
              page={page}
              activeSession={!!conv}
              count={items.filter(pending).length}
              go={go}
              search={search}
            >
              {listError && (
                <p role="alert" className="cv-error">
                  {listError}
                </p>
              )}
              <ConversationList
                conversations={convs}
                itemOf={itemOf}
                selectedId={desk ? selectedId : null}
                onSelect={select}
                modelEnabled={modelEnabled}
              />
            </ProjectNav>
          </div>
          {directory?.version && <div className="cv-version">ClickVibe · {directory.version}</div>}
        </aside>
      )}
      <main className="cv-main" data-testid="workspace">
        <div className="cv-bar">
          <span className="cv-mark">
            <Layers />
          </span>
          <span
            className="truncate"
            data-testid="workspace-project-name"
            title={scope.info?.repo ? `${current} · ${scope.info.repo}` : current}
          >
            {current}
          </span>
          <span>/</span>
          <b className="truncate">{heading}</b>
          {scope.info?.base && (
            <code title={scope.info.base}>
              <GitBranch size={14} />
              <span className="truncate">{scope.info.base}</span>
            </code>
          )}
          {desk && conv && (
            <button
              ref={detailButton}
              className="cv-icon cv-toggle"
              aria-label="进展与详情面板"
              aria-controls={railId}
              aria-expanded={wideDetails ? !railHidden : details}
              onClick={() => {
                if (wideDetails) setRailHidden((v) => !v)
                else if (details) closeDetails()
                else setDetails(true)
              }}
            >
              <PanelRight />
            </button>
          )}
        </div>
        {onReturnToSystem && (
          <div className="flex shrink-0 border-b border-line px-3 py-1.5 sm:px-5">
            <button
              type="button"
              className="inline-flex min-h-8 items-center gap-1.5 rounded px-2 text-sm font-medium text-accent hover:bg-accentSoft"
              onClick={onReturnToSystem}
            >
              <ArrowLeft size={15} aria-hidden="true" /> 返回系统中心
            </button>
          </div>
        )}
        {!desk && active && (
          <div className="cv-page">
            <ProjectPage
              key={`${page}:${projectLocate?.nonce ?? 0}`}
              page={page}
              scope={scope}
              items={items}
              error={itemsError}
              loading={itemsLoading}
              refresh={() => void refreshItems()}
              openIssue={openItem}
              onLocate={handleLocate}
              initialLocate={projectLocate?.locate ?? null}
            />
          </div>
        )}
        <div className={desk ? 'flex min-h-0 flex-1 flex-col' : 'hidden'}>
          {approvalNotice?.key === candidateKey && (
            <div role="status" data-testid="approval-notice" className="rounded-lg bg-ok/10 px-3 py-2 text-sm text-ok">
              {approvalNotice.message}
            </div>
          )}
          {notice && (
            <div role="alert" className="cv-error">
              {notice}
              {(detailError || discussionReadError) && (
                <button type="button" className="ml-2 underline" onClick={() => void refreshSelected()}>
                  重试读取
                </button>
              )}
            </div>
          )}
          {deskNotice && (
            <div role="status" data-testid="desk-notice" className="cv-error">
              {deskNotice}
            </div>
          )}
          {conv ? (
            <div className="cv-thread">
              <section ref={conversation} className="flex min-h-0 min-w-0 flex-1 flex-col">
                <ChatPane
                  key={selectedId}
                  conv={conv}
                  item={selectedTurn}
                  issueMessages={
                    issueDiscussion &&
                    issueDiscussion.convId === conv.id &&
                    issueDiscussion.project === conv.project &&
                    issueDiscussion.issueId === (conv.issue_id ?? '')
                      ? issueDiscussion.messages
                      : null
                  }
                  modelEnabled={modelEnabled}
                  roundTimeoutMs={roundTimeoutMs}
                  onLocate={handleLocate}
                  targetBranch={scope.info?.base}
                  {...approval}
                />
              </section>
              {details && <button type="button" tabIndex={-1} className="cv-veil" aria-label="返回对话" onClick={closeDetails} />}
              <div
                id={railId}
                className={`cv-rail${details ? ' opened' : ''}${railHidden ? ' tucked' : ''}`}
                role={details ? 'dialog' : undefined}
                aria-label={details ? '进展与详情' : undefined}
                aria-modal={details || undefined}
                onKeyDown={(event) => {
                  if (!details || event.key !== 'Tab') return
                  const controls = Array.from(
                    event.currentTarget.querySelectorAll<HTMLElement>('button:not(:disabled), a[href], summary'),
                  ).filter((control) => control.offsetParent !== null)
                  const first = controls[0]
                  const last = controls[controls.length - 1]
                  const edge = event.shiftKey ? first : last
                  if (document.activeElement !== edge) return
                  event.preventDefault()
                  const next = event.shiftKey ? last : first
                  next?.focus()
                }}
              >
                <button
                  className="cv-icon cv-close"
                  aria-label="关闭详情"
                  ref={closeButton}
                  onClick={closeDetails}
                >
                  <X />
                </button>
                <Canvas
                  key={selectedId}
                  conv={conv}
                  item={selectedTurn}
                  onLocate={handleLocate}
                  {...approval}
                />
              </div>
            </div>
          ) : error ? (
            <div role="alert" className="cv-error">
              {error}
              <button type="button" className="ml-2 underline" onClick={() => void refreshSelected()}>
                重试读取
              </button>
            </div>
          ) : selectedId || focusIssue ? (
            <p role="status" className="m-auto text-sm text-inkMuted">
              {listError && focusIssue ? listError : '正在打开会话…'}
            </p>
          ) : (
            <div className="cv-start">
              <StartPage
                project={current}
                info={scope.info}
                read={scope.read}
                modelEnabled={modelEnabled}
                roundTimeoutMs={roundTimeoutMs}
                onCreated={onCreated}
              />
            </div>
          )}
        </div>
      </main>
    </>
  )
}
