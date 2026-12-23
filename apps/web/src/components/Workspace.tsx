import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { apiGet } from '../api/client'
import type { ConvView, Item, ItemsResponse, Message, ProjectsResponse, TalkTurn } from '../api/types'
import { normalizeConvView } from '../lib/derive'
import type { FocusIssue, OpsLocateTarget } from './ops/contracts'
import Canvas from './Canvas'
import ChatPane from './ChatPane'
import ConversationList from './ConversationList'
import StartPage from './StartPage'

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
  focusIssue?: FocusIssue | null
  onFocusConsumed?: () => void
  /** Issue #646: forward the replay's cross-entry locates to the shell. */
  onLocate?: (target: OpsLocateTarget) => void
}

function discussionConvId(project: string, issue: string): string {
  return `issue:${project}#${issue}`
}

function readDiscussion(project: string, issue: string) {
  return apiGet<ConvView>(
    `/api/issues/discussion?project=${encodeURIComponent(project)}&issue=${encodeURIComponent(issue)}`,
  )
}

function discussionError(err: unknown) {
  return err instanceof Error ? `读取工单讨论失败：${err.message}` : '读取工单讨论失败'
}

export default function Workspace({ focusIssue, onFocusConsumed, onLocate }: WorkspaceProps) {
  const [projects, setProjects] = useState<string[]>([])
  const [modelEnabled, setModelEnabled] = useState(true)
  const [roundTimeoutMs, setRoundTimeoutMs] = useState<number>()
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
  const [projectFilter, setProjectFilter] = useState('')
  const [listOpen, setListOpen] = useState(false)
  const [mobilePane, setMobilePane] = useState<'chat' | 'details'>('chat')
  // One shared in-flight state for every desk action (approve, pause, reply…):
  // the left decision card and the right delivery card each render an
  // approve entry, and both must disable together so an in-flight
  // /api/actions request can never be submitted twice.
  const [actionBusy, setActionBusy] = useState(false)

  const convGen = useRef(0)
  const loadingDetail = useRef(false)
  const listGen = useRef(0)
  const itemsGen = useRef(0)
  // The conversation the user intends to view, updated the moment a
  // selection is made (not on render): refreshes started by an older
  // view must follow the new target, never reopen the old conversation
  // after they return.
  const selectedIdRef = useRef<string | null>(null)
  // A failed refresh of the displayed view keeps its snapshot and composer.
  const displayedIdRef = useRef<string | null>(null)
  const [approvalError, setApprovalError] = useState<{ intent: object; message: string } | null>(null)
  // Conflict (409) notice from the desk approve entries. It must survive
  // a head change and entry remounts, so it lives here and only clears
  // on the next approve attempt, a selection change or a new requirement.
  const [deskNotice, setDeskNotice] = useState<string | null>(null)

  const itemOf = useCallback(
    (c: ConvView) => {
      if (!c.issue_id) return undefined
      const open = items.find((i) => i.project === c.project && i.issue.id === c.issue_id)
      if (open) return open
      return discussionItem &&
        discussionItem.project === c.project &&
        discussionItem.issue.id === c.issue_id
        ? discussionItem
        : undefined
    },
    [items, discussionItem],
  )

  const refreshList = useCallback(async () => {
    const mine = ++listGen.current
    try {
      const d = await apiGet<{ conversations: ConvView[] }>('/api/conversations')
      if (mine !== listGen.current) return
      setConvs((d.conversations ?? []).map(normalizeConvView))
      setListLoaded(true)
      setListError(null)
    } catch (err) {
      if (mine !== listGen.current) return
      setListError(err instanceof Error ? err.message : '读取会话列表失败')
    }
  }, [])

  const refreshItems = useCallback(async () => {
    const mine = ++itemsGen.current
    try {
      const d = await apiGet<ItemsResponse>('/api/items')
      if (mine !== itemsGen.current) return
      setItems(d.items ?? [])
    } catch {
      // The desk list is an enhancement over the conversation snapshot;
      // a failed read keeps the last known items instead of blanking the
      // workbench. The next tick retries.
    }
  }, [])

  const openConv = useCallback(
    async (id: string) => {
      const mine = ++convGen.current
      loadingDetail.current = true
      selectedIdRef.current = id
      if (displayedIdRef.current !== id) setDiscussionReadError(null)
      setIssueTarget(null)
      try {
        const c = await apiGet<ConvView>(`/api/conversations/${encodeURIComponent(id)}`)
        if (mine !== convGen.current) return // switched away mid-flight: drop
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
            if (mine !== convGen.current) return
            const msgs = Array.isArray(d.messages) ? d.messages : []
            setIssueDiscussion({ convId: id, project: c.project, issueId: c.issue_id, messages: msgs })
            setDiscussionItem(d.item ?? null)
            setDiscussionReadError(null)
          } catch (err) {
            if (mine !== convGen.current) return
            setDiscussionReadError(discussionError(err))
          }
        } else {
          setIssueDiscussion(null)
          setDiscussionItem(null)
          setDiscussionReadError(null)
        }
      } catch (err) {
        if (mine !== convGen.current) return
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
      } finally {
        if (mine === convGen.current) loadingDetail.current = false
      }
    },
    [],
  )

  // The conversation-less entry: /api/issues/discussion answers for any
  // ticket the desk knows, including closed history and tickets that only
  // ever had a Feishu/development session (development conversations are
  // intentionally absent from /api/conversations). The returned snapshot
  // carries the issue comments and the current desk item, so the same
  // dev-mode ChatPane/Canvas opens immediately and the first comment is
  // delivered by project+issue.
  const openIssueDiscussion = useCallback(async (project: string, issue: string) => {
    const mine = ++convGen.current
    // The server assigns a conversation ID on the first send. Keep the view
    // keyed by the issue throughout so that assigning the ID keeps the draft.
    const selection = discussionConvId(project, issue)
    loadingDetail.current = true
    selectedIdRef.current = selection
    if (displayedIdRef.current !== selection) setDiscussionReadError(null)
    try {
      const d = await readDiscussion(project, issue)
      if (mine !== convGen.current) return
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
      setIssueTarget({ project: targetProject, issue: targetIssue })
      setIssueDiscussion(null)
      setDiscussionItem(d.item ?? null)
      setDetailError(null)
      setDiscussionReadError(null)
      setError(null)
      setListOpen(false)
    } catch (err) {
      if (mine !== convGen.current) return
      if (displayedIdRef.current === selection) {
        setDiscussionReadError(discussionError(err))
        return
      }
      setConv(null)
      setSelectedId(null)
      selectedIdRef.current = null
      displayedIdRef.current = null
      setIssueTarget(null)
      setIssueDiscussion(null)
      setDiscussionItem(null)
      setError(discussionError(err))
    } finally {
      if (mine === convGen.current) loadingDetail.current = false
    }
  }, [])

  const select = useCallback(
    (id: string) => {
      setDeskNotice(null)
      setDetailError(null)
      void openConv(id)
      setMobilePane('chat')
      setListOpen(false)
    },
    [openConv],
  )

  const refreshSelected = useCallback(
    async (origin?: string) => {
      // A refresh belongs to the conversation it was started from: if the
      // user has already moved elsewhere, only the list/items get
      // refreshed — the old conversation is never reopened.
      const target = selectedIdRef.current
      if (target && (!origin || target === origin)) {
        if (issueTarget) await openIssueDiscussion(issueTarget.project, issueTarget.issue)
        else await openConv(target)
      }
      void refreshList()
      void refreshItems()
    },
    [issueTarget, openConv, openIssueDiscussion, refreshList, refreshItems],
  )

  const newRequirement = useCallback(() => {
    convGen.current++ // in-flight detail responses die here
    loadingDetail.current = false
    selectedIdRef.current = null
    displayedIdRef.current = null
    setSelectedId(null)
    setConv(null)
    setIssueTarget(null)
    setIssueDiscussion(null)
    setDeskNotice(null)
    setDetailError(null)
    setDiscussionReadError(null)
    setDiscussionItem(null)
    setError(null)
    setListOpen(false)
  }, [])

  const onCreated = useCallback(
    (turn: TalkTurn) => {
      selectedIdRef.current = turn.conversation_id
      displayedIdRef.current = turn.conversation_id
      setDeskNotice(null)
      setDetailError(null)
      setDiscussionReadError(null)
      setConv({
        id: turn.conversation_id,
        kind: 'web',
        project: turn.item?.project ?? '',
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
    [openConv, refreshList],
  )

  // The ops jump: once the conversation list is known, open the matching
  // conversation, or open the project+issue development dialog directly when
  // no related session exists. A failed list read never concludes "no
  // session" — the request stays pending and is retried on the next load.
  useEffect(() => {
    if (!focusIssue) return
    const match = convs.find((c) => c.project === focusIssue.project && c.issue_id === focusIssue.issue)
    if (match) {
      void openConv(match.id)
      setMobilePane('chat')
      onFocusConsumed?.()
    } else if (listLoaded) {
      void openIssueDiscussion(focusIssue.project, focusIssue.issue)
      setMobilePane('chat')
      onFocusConsumed?.()
    }
  }, [focusIssue, convs, listLoaded, openConv, openIssueDiscussion, onFocusConsumed])

  // Initial load + background refresh while visible (old console cadence).
  useEffect(() => {
    let stopped = false
    const bootstrap = async () => {
      try {
        const d = await apiGet<ProjectsResponse>('/api/projects')
        if (!stopped) {
          setProjects(d.projects ?? [])
          setModelEnabled(d.model_enabled !== false)
          setRoundTimeoutMs(d.round_timeout_ms)
        }
      } catch (err) {
        if (!stopped) setError(err instanceof Error ? err.message : '读取项目失败')
      }
      void refreshList()
      void refreshItems()
    }
    void bootstrap()
    const timer = setInterval(() => {
      if (document.hidden || stopped) return
      void refreshList()
      void refreshItems()
    }, 30000)
    return () => {
      stopped = true
      clearInterval(timer)
    }
  }, [refreshList, refreshItems])

  const project = conv?.project
  const issue = conv?.issue_id
  const directDiscussion = issueTarget !== null
  useEffect(() => {
    if (!project || !issue || !selectedId) return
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
        setDiscussionItem(d.item ?? null)
        setDiscussionReadError(null)
      } catch (err) {
        if (current()) setDiscussionReadError(discussionError(err))
      } finally {
        reading = false
      }
    }, 5_000)
    return () => {
      stopped = true
      clearInterval(timer)
    }
  }, [project, issue, selectedId, directDiscussion])

  const selectedTurn = useMemo(
    () => (selectedId && conv ? itemOf(conv) : undefined),
    [selectedId, conv, itemOf],
  )

  const approveIntent = useMemo(() => ({ current: null as string | null }),
    [selectedId, project, issue, selectedTurn?.status, selectedTurn?.pr?.head])
  const approval = {
    approveIntent,
    actionBusy,
    onActionBusyChange: setActionBusy,
    onConflict: (message: string | null) => {
      if (selectedIdRef.current === selectedId) setDeskNotice(message)
    },
    onApprovalError: (message: string | null) => {
      if (selectedIdRef.current === selectedId) setApprovalError(message ? { intent: approveIntent, message } : null)
    },
    onRefresh: () => void refreshSelected(selectedId ?? undefined),
  }
  const notice = detailError ?? discussionReadError ?? (approvalError?.intent === approveIntent ? approvalError.message : null)

  return (
    <div className="flex min-h-0 flex-1" data-testid="workspace">
      <div className={`${listOpen ? 'fixed inset-0 z-40 bg-surface lg:static lg:z-auto' : 'hidden lg:block'} lg:border-r lg:border-line`}>
        <ConversationList
          conversations={convs}
          itemOf={itemOf}
          projects={projects}
          projectFilter={projectFilter}
          onFilterChange={setProjectFilter}
          selectedId={selectedId}
          onSelect={select}
          onNew={newRequirement}
          modelEnabled={modelEnabled}
          open={listOpen}
          onClose={() => setListOpen(false)}
        />
      </div>

      {conv ? (
        <div className="flex min-h-0 flex-1 flex-col lg:grid lg:grid-cols-2">
          {notice && (
            <div role="alert" className="rounded-lg bg-danger/10 px-3 py-2 text-sm text-danger lg:col-span-2">
              {notice}
            </div>
          )}
          {deskNotice && (
            <div role="status" data-testid="desk-notice" className="rounded-lg bg-danger/10 px-3 py-2 text-sm text-danger lg:col-span-2">
              {deskNotice}
            </div>
          )}
          <section className={`flex min-h-0 flex-col ${mobilePane === 'chat' ? '' : 'hidden lg:flex'}`}>
            <ChatPane
              key={selectedId}
              conv={conv}
              issueMessages={
                issueDiscussion &&
                issueDiscussion.convId === conv.id &&
                issueDiscussion.project === conv.project &&
                issueDiscussion.issueId === (conv.issue_id ?? '')
                  ? issueDiscussion.messages
                  : null
              }
              item={selectedTurn}
              modelEnabled={modelEnabled}
              roundTimeoutMs={roundTimeoutMs}
              {...approval}
            />
          </section>
          <div className={`min-h-0 ${mobilePane === 'details' ? '' : 'hidden lg:block'}`}>
            <Canvas
              conv={conv}
              item={selectedTurn}
              onLocate={onLocate}
              {...approval}
            />
          </div>
        </div>
      ) : (
        <div className="min-h-0 flex-1 overflow-y-auto">
          {error ? (
            <div role="alert" className="mx-auto mt-10 max-w-md rounded-lg bg-danger/10 px-3 py-2 text-sm text-danger">
              {error}
            </div>
          ) : (
            <StartPage projects={projects} modelEnabled={modelEnabled} roundTimeoutMs={roundTimeoutMs} onCreated={onCreated} />
          )}
        </div>
      )}

      {/* Mobile pane switcher + sidebar opener */}
      <div className="fixed bottom-4 left-1/2 z-30 flex -translate-x-1/2 items-center gap-2 lg:hidden">
        {conv && (
          <>
            <button
              type="button"
              onClick={() => setMobilePane('chat')}
              className={`rounded-full px-3 py-1.5 text-sm shadow ${mobilePane === 'chat' ? 'bg-accent text-white' : 'bg-surfaceRaised text-ink'}`}
            >
              对话
            </button>
            <button
              type="button"
              onClick={() => setMobilePane('details')}
              className={`rounded-full px-3 py-1.5 text-sm shadow ${mobilePane === 'details' ? 'bg-accent text-white' : 'bg-surfaceRaised text-ink'}`}
            >
              进展与详情
            </button>
          </>
        )}
        {!listOpen && (
          <button
            type="button"
            aria-label="打开会话列表"
            onClick={() => setListOpen(true)}
            className="rounded-full bg-surfaceRaised px-3 py-1.5 text-sm text-ink shadow"
          >
            会话
          </button>
        )}
      </div>

      {listError && (
        <div role="alert" className="fixed right-4 top-16 z-30 max-w-xs rounded-lg bg-danger/10 px-3 py-2 text-sm text-danger">
          {listError}
        </div>
      )}
    </div>
  )
}
