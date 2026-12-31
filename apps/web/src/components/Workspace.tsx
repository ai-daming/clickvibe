import { useCallback, useEffect, useId, useLayoutEffect, useMemo, useRef, useState } from 'react'
import { apiGet } from '../api/client'
import type { ConvView, Item, ItemsResponse, Message, TalkTurn } from '../api/types'
import { ArrowLeft, GitBranch, Layers, PanelRight, X } from 'lucide-react'
import {
  ProjectNav,
  ProjectPicker,
  pages,
  useProjectScope,
  type ProjectNavPage as Page,
  type ProjectScope,
} from './ProjectNav'
import { itemRunClock, type IssueRunClock } from '../lib/issueRunClock'
import ProjectPage from './ProjectPage'
import { normalizeConvView } from '../lib/derive'
import { todoTotal } from './todoModel'
import type { FocusIssue, OpsLocateTarget } from './ops/contracts'
import { navigationType, readConfigReturn, writeConfigReturn, type ConfigReturnOrigin } from '../workbenchNav'
import { openItems } from './ops/dependencyGraphModel'
import type { LogLocate, UsageLocate } from './ops/locate'
import Canvas, { type CanvasTeamProps } from './Canvas'
import ChatPane from './ChatPane'
import { createBodyDecisionStore, type BodyDecisionStore } from './bodyDecisionStore'
import { itemWaitId } from './chatIssueState'
import { associatedIssues } from './conversationGroups'
import ConversationList, { ConversationHistory, recentConversationLimit } from './ConversationList'
import StartPage, { type FirstSends } from './StartPage'
import WorkbenchHome from './workbench/WorkbenchHome'
import TicketDetail, { type DiscussionRead, type TicketQuote } from './TicketDetail'
import ConversationTodos from './team/ConversationTodos'
import { approvalCandidateKey, type ApprovalHost } from './ApproveButton'
import { useApprovalHost } from './approvalRecovery'
import TeamDialog from './team/TeamDialog'
import { useTeamDetail } from './team/useTeamDetail'
import type { TeamMemberKey } from './team/contracts'

// Workspace owns the workbench data: projects, the conversation list, the
// selected conversation's snapshot and the desk items of bound issues.
// Every fetch carries a generation ticket so a late response from a
// superseded scope (conversation switched mid-flight) is discarded and can
// never overwrite the currently selected conversation.
//
// focusIssue is the shared entry point for the ops jump contract: opening
// the standalone (project, issue) ticket work page. That page reads
// /api/issues/discussion, which works for any ticket the desk knows
// (including history); the related requirements conversation stays a pure
// Intake view and is never turned into the ticket's execution shell (#1145).
// onFocusConsumed lets App clear the request.

interface WorkspaceProps {
  onNavigate?: () => void
  onReturnToSystem?: () => void
  active?: boolean
  focusIssue?: FocusIssue | null
  onFocusConsumed?: () => void
  /** Issue #646: forward the replay's cross-entry locates to the shell. */
  onLocate?: (target: OpsLocateTarget) => void
  /** Issue #841: open another project's issue from the shared team dialog. */
  onOpenIssue?: (project: string, issue: string) => void
  /** Issue #946: initial project named by a shared /?project=X link. */
  initialProject?: string
  /** Issue #946: one-shot project-only deep-link request (popstate). */
  deepLink?: { project: string; nonce: number; hold?: boolean }
  /** Issue #946: report the settled project+issue selection for the address bar. */
  onWorkbenchLink?: (sel: { project: string; issue: string | null }) => void
}

function discussionConvId(project: string, issue: string): string {
  return `issue:${project}#${issue}`
}

// #953: a legacy direct-entry discussion is keyed by a synthetic issue id
// until the server assigns a real conversation id — it names no source
// conversation, so the detail opened from it must stay source-less (only
// 带引用新建对话, never 回原会话). A server-returned id is the verified
// source (#952 associations): a direct entry to a second linked ticket
// that carries the bound conversation's id may return to it.
function hasSourceConversation(conv: Pick<ConvView, 'id'>): boolean {
  return !conv.id.startsWith('issue:')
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

// #847/#946 F1: the rules-page origin persistence lives in the history
// entry state (workbenchNav.ts) — see that module for the browser facts
// and the restore rules. Workspace only reads and writes through it.

export default function Workspace(props: WorkspaceProps) {
  const state = useProjectScope(props.focusIssue, props.initialProject)
  // Approval recovery (request identity, failed-readback lock and in-flight
  // state) outlives the per-project ProjectDesk remount, keyed by candidate.
  const approvalHost = useApprovalHost()
  // Keep the page and each project's recent visits across project switches.
  // #946/#847: the rules-page origin is bound to the history entry it was
  // saved from. It restores the rules page only on a genuine reload of, or
  // history return to, that entry: an explicit open of a link — including
  // a same-address one, which Chromium reports as a "navigate" with the
  // old entry's state still attached — is the user's intent, so the stale
  // marker is cleared and the desk lands. The origin never rewrites a
  // shared address or resurrects after navigation.
  const initialReturn = readConfigReturn()
  const initialNavType = useRef(navigationType()).current
  const restoreConfig =
    initialNavType !== 'navigate' &&
    !!initialReturn &&
    !props.deepLink?.project &&
    (!props.focusIssue ||
      (props.focusIssue.project === initialReturn.project && props.focusIssue.issue === initialReturn.issue))
  const [page, setPage] = useState<Page>(() => (restoreConfig ? 'config' : 'desk'))
  // Body-decision recovery lives for this Workspace lifetime, keyed by
  // project + issue, so switching tickets or projects keeps an unknown
  // write scoped to its ticket without browser persistence.
  const [bodyDecisionStore] = useState(createBodyDecisionStore)
  // The detail-read sequence shares this Workspace lifetime with the
  // decision store, so a pending write's baseline stays comparable after a
  // project switch remounts ProjectDesk.
  const detailReadSeq = useRef(0)
  const startDetailRead = useCallback(() => ++detailReadSeq.current, [])
  const detailReadStarted = useCallback(() => detailReadSeq.current, [])
  const [recent, setRecent] = useState(() => new Map<string, string[]>())
  // #946: a project-only popstate target selects that project exactly once.
  // The applied nonce is remembered so later project switches by the user
  // are never overridden by the stale request.
  const appliedDeepLink = useRef(0)
  // #946/#847 F1: a popstate back to the original root entry holds the
  // address sync so the popped / keeps its entry — a project-only push
  // here would drop the forward history. Any explicit user navigation
  // (project select, rules page, conversation open) releases the hold.
  const [rootHold, setRootHold] = useState(0)
  const releaseRootHold = useCallback(() => setRootHold(0), [])
  useEffect(() => {
    const link = props.deepLink
    if (!link || link.nonce <= appliedDeepLink.current) return
    appliedDeepLink.current = link.nonce
    if (!link.project) {
      // An issue focus popstate leaves the deep link alone; only a real
      // root popstate (hold) owns the empty-project request.
      if (link.hold) setRootHold(link.nonce)
      return
    }
    setRootHold(0)
    if (props.focusIssue?.project) return
    if (!state.projects.length || !state.projects.includes(link.project)) return
    if (state.project !== link.project) state.select(link.project)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [props.deepLink, props.focusIssue?.project, rootHold, state.projects, state.project])
  // #946/#847 F1: history returned onto the very entry the rules page was
  // opened from — the rules page comes back on that entry's address, and
  // the origin is re-bound so a following refresh keeps it.
  const restoredOrigin = props.focusIssue?.restoreConfig
  useEffect(() => {
    if (!restoredOrigin) return
    setRootHold(0)
    setConfigReturn(restoredOrigin)
    setPage('config')
    props.onFocusConsumed?.()
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [restoredOrigin])
  // A fresh in-app or history focus always wins over the root hold: the
  // address it resolves to must reach the bar.
  useEffect(() => {
    if (props.focusIssue && rootHold) setRootHold(0)
  }, [props.focusIssue, rootHold])
  // #946/#847 F1: an explicit same-address open arrives as a "navigate"
  // load with the old entry's state still attached (Chromium keeps it).
  // The stale marker is cleared so the tab's next reload stays on the
  // issue page instead of resurrecting the rules page.
  const wipedNavigateOrigin = useRef(false)
  useEffect(() => {
    if (initialNavType !== 'navigate' || wipedNavigateOrigin.current) return
    wipedNavigateOrigin.current = true
    if (initialReturn) setConfigReturn(null)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [])
  // #847: the project rules page remembers the approval card it was opened
  // from, so 返回工单 leads back to the exact issue across the project switch
  // and across a refresh of the same tab. The stored origin is cleared on
  // any navigation away; a missing candidate falls back without opening
  // another issue.
  const [configReturn, setConfigReturnRaw] = useState<ConfigReturnOrigin | null>(() => initialReturn)
  const setConfigReturn = useCallback((value: ConfigReturnOrigin | null) => {
    writeConfigReturn(value)
    setConfigReturnRaw(value)
  }, [])
  const openProjectRules = useCallback(
    (project: string, issue: string) => {
      releaseRootHold()
      setConfigReturn({ project, issue })
      if (project && project !== state.project) state.select(project)
      setPage('config')
    },
    [state, setConfigReturn, releaseRootHold],
  )
  // The composer unmounts on navigation. Keep unresolved first sends for this workbench.
  const [firstSends] = useState<FirstSends>(() => new Map())
  const rememberConversation = useCallback((project: string, id: string) => {
    setRecent((previous) => {
      const ids = previous.get(project) ?? []
      if (ids[0] === id) return previous
      const next = [id, ...ids.filter((entry) => entry !== id)].slice(0, recentConversationLimit)
      return new Map(previous).set(project, next)
    })
  }, [])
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
  // Approval recovery state stays in the Workspace-level host above.
  return (
    <ProjectDesk
      key={scope.project}
      scope={scope}
      page={page}
      setPage={setPage}
      bodyDecisionStore={bodyDecisionStore}
      startDetailRead={startDetailRead}
      detailReadStarted={detailReadStarted}
      recentIds={recent.get(scope.project) ?? []}
      rememberConversation={rememberConversation}
      firstSends={firstSends}
      approvalHost={approvalHost}
      configReturn={configReturn}
      onClearConfigReturn={() => setConfigReturn(null)}
      rootHold={rootHold}
      onReleaseRootHold={releaseRootHold}
      onWorkbenchLink={props.onWorkbenchLink}
      onOpenProjectRules={openProjectRules}
      {...props}
    />
  )
}

function ProjectDesk({
  page,
  setPage,
  scope,
  bodyDecisionStore,
  startDetailRead,
  detailReadStarted,
  focusIssue,
  onFocusConsumed,
  onLocate,
  onOpenIssue,
  active = true,
  onNavigate,
  onReturnToSystem,
  approvalHost,
  recentIds,
  rememberConversation,
  firstSends,
  configReturn,
  onClearConfigReturn,
  onOpenProjectRules,
  onWorkbenchLink,
  deepLink,
  rootHold,
  onReleaseRootHold,
}: WorkspaceProps & {
  scope: ProjectScope
  page: Page
  setPage: (page: Page) => void
  approvalHost: ApprovalHost
  bodyDecisionStore: BodyDecisionStore
  startDetailRead: () => number
  detailReadStarted: () => number
  recentIds: string[]
  rememberConversation: (project: string, id: string) => void
  firstSends: FirstSends
  configReturn: { project: string; issue: string } | null
  onClearConfigReturn: () => void
  onOpenProjectRules: (project: string, issue: string) => void
  onWorkbenchLink?: (sel: { project: string; issue: string | null }) => void
  deepLink?: { project: string; nonce: number; hold?: boolean }
  rootHold: number
  onReleaseRootHold: () => void
}) {
  const { project: current, directory } = scope
  const modelEnabled = directory?.model_enabled !== false
  const roundTimeoutMs = directory?.round_timeout_ms
  const [itemsError, setItemsError] = useState<string | null>(null)
  const [itemsLoading, setItemsLoading] = useState(true)
  // #839: whether this project has had one successful items read. A failed
  // refresh after that keeps the last result on screen (marked as stale);
  // before it, the failure is shown without rows. ProjectDesk remounts per
  // project, so the flag never crosses a project switch.
  const [itemsHadResult, setItemsHadResult] = useState(false)
  const [details, setDetails] = useState(false)
  const [wideDetails, setWideDetails] = useState(false)
  // Issue #841: the shared team dialog is bound to one exact project+issue.
  // It is cleared on project remount, selection/issue change and leaving the
  // workspace so no previous member or team data can leak into a new scope.
  const [teamDialog, setTeamDialog] = useState<{
    project: string
    issue: string
    member?: TeamMemberKey | null
    /** True only when the dialog was opened from the dependency graph
     *  (#844): those targets must still be open rows of the project list
     *  to stay actionable. Pre-existing rail, discussion and historical
     *  list entries may validly open a team for an issue that is absent
     *  from /api/items (history, clickvibe:ignore), so the open-membership
     *  guard never applies to them. */
    fromGraph?: boolean
  } | null>(null)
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
  const [itemsRaw, setItemsRaw] = useState<Item[]>([])
  // Issue #1005: the execution statistics load independently of the list
  // (GET /api/items/runtime) and are kept as their own projection keyed by
  // issue id, so a list refresh can never wipe them and a statistics
  // refresh can never overwrite the list. A failure never blocks the list
  // or the todo page; a previous successful read keeps its fields on
  // screen and the notice says so, mirroring the list's stale rules.
  const [runtimeStats, setRuntimeStats] = useState<Record<string, Pick<Item, 'first_start' | 'start_missing' | 'usage'>>>({})
  const [runtimeError, setRuntimeError] = useState<string | null>(null)
  const [runtimeHadResult, setRuntimeHadResult] = useState(false)
  const [itemsOrder, setItemsOrder] = useState(0)
  // The discussion and list endpoints read the same clock. Keep newer
  // discussion clocks even when their conversation is no longer selected.
  const [discussionClocks, setDiscussionClocks] = useState<Record<string, { order: number; clock: IssueRunClock }>>({})
  const items = useMemo(
    () =>
      itemsRaw.map((it) => {
        const stats = runtimeStats[it.issue.id]
        const timing = discussionClocks[it.issue.id]
        const clock = timing && timing.order > itemsOrder ? timing.clock : undefined
        return stats || clock ? { ...it, ...stats, ...clock } : it
      }),
    [itemsRaw, runtimeStats, discussionClocks, itemsOrder],
  )
  // #953: the standalone ticket detail dialog. Keyed by exact project+issue
  // and optionally the originating conversation; closing it never unmounts
  // the conversation underneath, so the composer draft and position stay.
  // It dies with the per-project ProjectDesk remount, so it never crosses
  // projects.
  const [ticketDetail, setTicketDetail] = useState<{
    project: string
    issue: string
    conversationId?: string
  } | null>(null)
  // #953: one removable record quote waiting for its target conversation —
  // either the original one (handed to its composer once it accepts quotes)
  // or a new requirements conversation (StartPage sends it as `record`).
  // Cleared on any other selection or explicit removal; a project switch
  // remounts ProjectDesk, so quotes never cross projects.
  const [pendingQuote, setPendingQuote] = useState<TicketQuote | null>(null)
  // The conversation the quote is destined for ('' = the next new
  // requirements conversation). Any other selection drops the quote.
  const [pendingQuoteFor, setPendingQuoteFor] = useState<string>('')
  const snapshotReadSeq = useRef(0)
  const [selectedId, setSelectedId] = useState<string | null>(null)
  const [conv, setConv] = useState<ConvView | null>(null)
  // #1145: the standalone (project, issue) ticket work page's recovery read
  // must return the exact snapshot object the desk renders next, so the
  // pending-operation review state can compare it safely.
  const publishedIssueRef = useRef<ConvView | null>(null)
  // issueTarget marks the standalone (project, issue) ticket work page:
  // refresh and recovery re-read /api/issues/discussion instead of treating
  // it as a requirements conversation.
  const [issueTarget, setIssueTarget] = useState<{ project: string; issue: string; conversationId?: string } | null>(null)
  // #953: a real direct/legacy ticket entry that landed on a conversation via
  // a server-verified association (#952) rather than the conversation's own
  // issue_id. The workbench link keeps naming the exact ticket the entry
  // named — the displayed conversation's bound issue must not rewrite the
  // address while this ticket's standalone detail is what the user opened.
  // Cleared by any other selection, a group click, a new requirement or a
  // non-associated focus, so it never outlives the entry that set it.
  const [focusedTicket, setFocusedTicket] = useState<{ project: string; issue: string } | null>(null)
  // #839: a proposal row asks for the issue pane's body tab. Bound to the
  // conversation it was opened for and cleared by ordinary selection.
  const [bodyTabHint, setBodyTabHint] = useState<{ project: string; issue: string; nonce: number } | null>(null)
  const bodyTabNonce = useRef(0)
  // #946/#841: the ops jump must be applied once per focus request. The real
  // App consumes focusIssue right away, but until it does a late conversation-
  // list read re-runs the focus effect; re-applying the same request would
  // close a team dialog the user had just opened.
  const appliedFocus = useRef<FocusIssue | null>(null)
  // Authoritative ticket detail read for the conversation currently shown.
  // Body content, its proposal and body-decision eligibility all come from
  // this same-project, same-issue snapshot; the open /api/items list remains
  // the source for other desk/approval views. Switching ticket clears it so
  // a previous ticket's detail can never authorize the newly visible body.
  const [bodyDetail, setBodyDetail] = useState<{
    project: string
    issue: string
    seq: number
    order: number
    item: Item
  } | null>(null)
  // A failed discussion refresh leaves the last shown detail readable, but
  // it must not keep claiming an answered question over a newer items read.
  const [detailFailure, setDetailFailure] = useState<{
    project: string
    issue: string
    order: number
  } | null>(null)
  const detailAppliedSeq = useRef(0)
  const applyDetail = useCallback((project: string, issue: string, read: { seq: number; order: number }, item?: Item) => {
    if (!item || item.project !== project || item.issue.id !== issue) return
    // An older-started read that arrives late never replaces a newer detail.
    if (read.seq < detailAppliedSeq.current) return
    detailAppliedSeq.current = read.seq
    setBodyDetail({ project, issue, seq: read.seq, order: read.order, item })
    setDiscussionClocks((clocks) => ({ ...clocks, [issue]: { order: read.order, clock: itemRunClock(item) } }))
    setDetailFailure((failed) =>
      failed && failed.project === project && failed.issue === issue && failed.order < read.order ? null : failed,
    )
  }, [])
  const noteDetailFailure = useCallback((project: string, issue: string, order: number) => {
    setDetailFailure((failed) => failed && failed.order > order ? failed : { project, issue, order })
  }, [])
  const startProjectDetailRead = useCallback(() => ({
    seq: startDetailRead(),
    order: ++snapshotReadSeq.current,
  }), [startDetailRead])
  // The standalone detail reuses its own discussion read for approval and
  // clock facts. Record its order when the request starts, including when
  // a slow logs read delays publishing the discussion result.
  const ticketDetailRef = useRef(ticketDetail)
  ticketDetailRef.current = ticketDetail
  const onTicketDetailDiscussionReadStart = useCallback(() => {
    const target = ticketDetailRef.current
    const read = startProjectDetailRead()
    return (d: DiscussionRead) => {
      if (!target || ticketDetailRef.current !== target) return
      applyDetail(target.project, target.issue, read, d.item)
    }
  }, [applyDetail, startProjectDetailRead])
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
  // Non-approval desk actions (pause, reply, body decisions) stay isolated
  // to this project mount; approval in-flight state lives in approvalHost.
  const [deskActionBusy, setDeskActionBusy] = useState(false)

  const convGen = useRef(0)
  useLayoutEffect(() => () => { convGen.current++ }, [])
  const loadingDetail = useRef(false)
  // Successful detail reads of a ticket carry the sequence assigned when the
  // read started, paired with the item they returned. The body decision can
  // only treat a read as completed while that same detail is the one shown.
  const detailRead = useMemo(
    () => ({
      started: detailReadStarted,
      last: bodyDetail ? { project: bodyDetail.project, issue: bodyDetail.issue, seq: bodyDetail.seq } : null,
    }),
    [detailReadStarted, bodyDetail],
  )
  const listGen = useRef(0)
  const itemsGen = useRef(0)
  // Issue #1005: the statistics read has its own generation ticket, so a
  // late runtime response can never be applied to a newer list scope.
  const runtimeGen = useRef(0)
  const locateNonce = useRef(0)
  // The conversation the user intends to view, updated the moment a
  // selection is made (not on render): refreshes started by an older
  // view must follow the new target, never reopen the old conversation
  // after they return.
  const selectedIdRef = useRef<string | null>(null)
  // A failed refresh of the displayed view keeps its snapshot and composer.
  const displayedIdRef = useRef<string | null>(null)
  // Conflict (409) notice from the desk approve entries. It must survive
  // a head change and entry remounts, so it lives here and only clears
  // on the next approve attempt, a selection change or a new requirement.
  const [deskNotice, setDeskNotice] = useState<string | null>(null)

  // #953: the single authoritative per-(project+issue) fact selection,
  // shared by the legacy conversation entry (itemOf), the work-start
  // groups and the conversation todos (itemFor). Desk items are the
  // base; the displayed ticket's discussion detail read supplements
  // them under the same staleness/failure rules for every entry.
  const itemFacts = useCallback(
    (project: string, issue: string) => {
      const open = items.find((i) => i.project === project && i.issue.id === issue)
      const detail = bodyDetail && bodyDetail.project === project && bodyDetail.issue === issue
        ? bodyDetail
        : undefined
      const fresh = detail?.item
      if (!fresh || !detail) return open
      if (!open) return fresh
      // The issue discussion read refreshes every few seconds and carries
      // the same desk item. Keep the desk list's item when both report the
      // same question, but keep result facts from whichever read is newer.
      if (fresh.question_id === open.question_id) {
        if (detail.order > itemsOrder) {
          if (fresh.status !== open.status) return { ...fresh, issue: open.issue }
          if (fresh.result) {
            const sameFact =
              open.result &&
              open.result.kind === fresh.result.kind &&
              open.result.detail === fresh.result.detail &&
              open.result.wait_id === fresh.result.wait_id &&
              open.result.question === fresh.result.question
            if (!sameFact) return { ...open, result: fresh.result }
          }
          return open
        }
        // The list can be newer than the discussion read. A verified question
        // from the detail still fills the same wait only; a different hold or
        // a failed/no-change fact never inherits another wait's question.
        const waitId = itemWaitId(open)
        if (
          waitId &&
          waitId === itemWaitId(fresh) &&
          open.status === fresh.status &&
          open.result &&
          fresh.result &&
          open.result.kind === 'needs_input' &&
          fresh.result.kind === 'needs_input' &&
          fresh.result.question &&
          !open.result.question
        ) {
          return { ...open, result: { ...open.result, question: fresh.result.question } }
        }
        return open
      }
      if (
        detailFailure &&
        detailFailure.project === project &&
        detailFailure.issue === issue &&
        detailFailure.order > detail.order &&
        itemsOrder > detailFailure.order
      ) {
        // The discussion reread failed after this detail, and the items list
        // landed newer: trust the list instead of the stale question detail.
        return open
      }
      if (fresh.question_id) {
        // A different list-side wait identity means the list refresh replaced
        // the hold the detail's question belonged to; until a discussion read
        // started after that refresh re-verifies the new identity, the stale
        // question must not stand. Otherwise a new live question from the
        // discussion wins; when the list has already cleared the question,
        // only a later discussion read may introduce a fresh one again
        // (never resurrect an older question).
        if (itemWaitId(open) && itemWaitId(open) !== itemWaitId(fresh) && detail.order <= itemsOrder) return open
        return (open.question_id || detail.order > itemsOrder) ? fresh : open
      }
      // A cleared live question is authoritative: old options disappear as
      // soon as any read reports the question answered/changed.
      return fresh
    },
    [items, itemsOrder, bodyDetail, detailFailure],
  )
  const itemOf = useCallback(
    (c: ConvView) => (c.issue_id ? itemFacts(c.project, c.issue_id) : undefined),
    [itemFacts],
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
      const message = `读取 ${current} 的会话列表失败`
      setListError(err instanceof Error ? `${message}：${err.message}` : message)
      return false
    }
  }, [current])

  // Issue #1005: the statistics read never blocks or fails the list — it
  // only fills the runtime fields (first_start, start_missing, usage) of
  // this project's rows. A successful read replaces the whole projection
  // for this project: the response names exactly the rows whose runtime
  // fields exist now (keyed by issue id), so a row it does not name loses
  // its previous fields and an absent field proves the field is gone. A
  // failure — including a response without a valid items array, which
  // cannot be read as an empty projection — keeps the previous projection
  // and is reported through runtimeError without touching items.
  const refreshRuntime = useCallback(async () => {
    const mine = ++runtimeGen.current
    try {
      const d = await apiGet<{ items?: { project: string; issue_id: string; first_start?: Item['first_start']; start_missing?: Item['start_missing']; usage?: Item['usage'] }[] }>(
        `/api/items/runtime?project=${encodeURIComponent(current)}`,
      )
      if (mine !== runtimeGen.current) return
      // A response without a valid items array proves nothing about the
      // projection: treating it as an empty success would silently wipe
      // the previous statistics. It follows the same failure path.
      if (!Array.isArray(d.items)) {
        setRuntimeError('执行统计响应缺少有效的 items 数组')
        return
      }
      const rows = d.items.filter((r) => r && r.project === current)
      // A successful read replaces the whole projection: a row it names
      // with absent fields proves the fields are gone; rows are keyed by
      // issue id within this project-scoped read.
      const next: Record<string, Pick<Item, 'first_start' | 'start_missing' | 'usage'>> = {}
      for (const r of rows) next[r.issue_id] = { first_start: r.first_start, start_missing: r.start_missing, usage: r.usage }
      setRuntimeStats(next)
      setRuntimeError(null)
      setRuntimeHadResult(true)
    } catch (err) {
      if (mine !== runtimeGen.current) return
      const message = '读取执行统计失败'
      setRuntimeError(err instanceof Error ? err.message : message)
    }
  }, [current])

  const refreshItems = useCallback(async () => {
    const mine = ++itemsGen.current
    const order = ++snapshotReadSeq.current
    // The statistics load independently (#1005): it is started with the
    // list but can neither block it nor fail it, and its own generation
    // ticket discards a response that arrives after a newer scope.
    void refreshRuntime()
    setItemsLoading(true)
    try {
      // The lightweight list (#1005) keeps the original response shape
      // without the runtime statistics wiring, so an event scan holding
      // the archive lock cannot delay the list, the todo page or the
      // sidebar count.
      const d = await apiGet<ItemsResponse>(`/api/items?project=${encodeURIComponent(current)}&runtime=omit`)
      if (mine !== itemsGen.current) return false
      // A missing/invalid items array is not an empty refresh: the previous
      // same-scope result stays on screen behind a bounded object failure.
      if (!Array.isArray(d.items)) {
        setItemsError('读取工单失败：响应缺少有效的 items 数组')
        return false
      }
      setItemsRaw(d.items.filter((i) => i.project === current))
      setItemsOrder(order)
      setDiscussionClocks((clocks) =>
        Object.fromEntries(Object.entries(clocks).filter(([, timing]) => timing.order > order)),
      )
      setItemsError(null)
      setItemsHadResult(true)
      return true
    } catch (err) {
      if (mine === itemsGen.current) setItemsError(err instanceof Error ? err.message : '读取工单失败')
      return false
    } finally {
      if (mine === itemsGen.current) setItemsLoading(false)
    }
  }, [current, refreshRuntime])

  // A selection in flight has no write target. A refresh of the same
  // selection, however, must keep its mounted composer and attachments.
  const beginSelection = useCallback((id: string) => {
    loadingDetail.current = true
    selectedIdRef.current = id
    if (displayedIdRef.current === id) return
    // A refresh of the displayed selection keeps the open team dialog;
    // only a real selection change closes it.
    setTeamDialog(null)
    displayedIdRef.current = null
    setSelectedId(id)
    setConv(null)
    setError(null)
    setDetailError(null)
    setDiscussionReadError(null)
    setDeskNotice(null)
    approvalHost.clearNotices()
    setIssueTarget(null)
    setBodyDetail(null)
    setDetailFailure(null)
  }, [approvalHost])

  const openConv = useCallback(
    async (id: string, checking = false): Promise<ConvView | false | undefined> => {
      // Opening a conversation is the user's (or a resolved link's) real
      // navigation: release the popped-root address hold so the desk can
      // sync the new address again.
      onReleaseRootHold()
      const mine = ++convGen.current
      beginSelection(id)
      try {
        const c = await apiGet<ConvView>(`/api/conversations/${encodeURIComponent(id)}`)
        if (mine !== convGen.current) return undefined // switched away mid-flight: drop
        if (c.id !== id || c.project !== current) throw new Error('会话与当前项目不匹配，请重新打开')
        const snapshot = normalizeConvView(c)
        setDetailError(null)
        setConv(snapshot)
        setSelectedId(id)
        selectedIdRef.current = id
        displayedIdRef.current = id
        rememberConversation(current, id)
        setError(null)
        if (checking) {
          // Publish the verified row while refreshing the project collections.
          // The new list generation discards any pre-check response still in flight.
          if (snapshot.kind !== 'development') {
            setConvs((previous) => previous.some((entry) => entry.id === id)
              ? previous.map((entry) => entry.id === id ? snapshot : entry)
              : [snapshot, ...previous])
          }
          void refreshList()
          void refreshItems()
        }
        // #1145: a requirements conversation never loads the ticket
        // discussion stream or mounts ticket execution surfaces, even when
        // it carries issue_id/issues. Those belong to the standalone
        // (project, issue) ticket work page only.
        setIssueDiscussion(null)
        setBodyDetail(null)
        setDetailFailure(null)
        setDiscussionReadError(null)
        // A successful read returns the displayed snapshot. A stale response
        // discarded above returned undefined after its read succeeded.
        if (checking) return snapshot
        return snapshot
      } catch (err) {
        if (mine !== convGen.current) return false
        if (checking) throw err
        const scope = `读取 ${current} 的会话失败`
        const message = err instanceof Error ? `${scope}：${err.message}` : scope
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
    [current, beginSelection, refreshItems, refreshList, rememberConversation, onReleaseRootHold],
  )

  const readIntakeSnapshotRef = useRef<(id: string) => Promise<ConvView | undefined>>(async () => undefined)
  const readIntakeSnapshot = useCallback((id: string) => readIntakeSnapshotRef.current(id), [])

  // The standalone (project, issue) ticket work page: /api/issues/discussion
  // answers for any ticket the desk knows, including closed history and
  // tickets that only ever had a Feishu/development session (development
  // conversations are intentionally absent from /api/conversations). The
  // returned snapshot carries the issue comments and the current desk item,
  // so the standalone ChatPane/Canvas opens immediately and messages are
  // delivered by project+issue — never through a requirements conversation.
  const openIssueDiscussion = useCallback(
    async (project: string, issue: string): Promise<boolean | undefined> => {
      const mine = ++convGen.current
      // The server assigns a conversation ID on the first send. Keep the view
      // keyed by the issue throughout so that assigning the ID keeps the draft.
      const selection = discussionConvId(project, issue)
      beginSelection(selection)
      setIssueTarget({ project, issue })
      const detailSnapshot = startProjectDetailRead()
      try {
        const d = await readDiscussion(project, issue)
        // A stale success after the scope moved on is dropped, never a
        // failed refresh (mirrors openConv's undefined drop).
        if (mine !== convGen.current) return undefined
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
        publishedIssueRef.current = view
        setSelectedId(selection)
        displayedIdRef.current = selection
        // #953/#1145: remember the server-verified backing conversation (if
        // any) so the ticket detail can still navigate back to the original
        // requirements conversation for a quote, while the work page itself
        // stays keyed by exact (project, issue).
        const sourceConversationId = typeof d.id === 'string' && d.id && !d.id.startsWith('issue:') ? d.id : undefined
        setIssueTarget({ project, issue, conversationId: sourceConversationId })
        // #953: a snapshot without a server-assigned conversation id is the
        // legacy source-less direct entry — its synthetic view has no
        // assistant route and no public-comment composer may serve it. Open
        // the standalone ticket detail directly: goal, events,
        // comments, review and result, an explicit TicketNote write, and
        // quoting into a NEW requirements conversation. A snapshot carrying
        // the bound conversation's id (#952 verified association) keeps the
        // conversation view with its real source. An entry that already
        // opened this exact ticket's detail with a quote-back conversation
        // keeps that origin (#1145).
        if (!hasSourceConversation(view)) {
          setTicketDetail((prev) =>
            prev && prev.project === targetProject && prev.issue === targetIssue
              ? prev
              : { project: targetProject, issue: targetIssue },
          )
        }
        setIssueDiscussion(null)
        applyDetail(project, issue, detailSnapshot, d.item)
        setDetailError(null)
        setDiscussionReadError(null)
        setError(null)
        return true
      } catch (err) {
        // A response that arrives after the scope moved on is dropped, like
        // openConv's stale snapshot: it counts neither as success nor as a
        // failed refresh (the approval readback must not invent a failure).
        if (mine !== convGen.current) return undefined
        noteDetailFailure(project, issue, detailSnapshot.order)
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
    [beginSelection, startProjectDetailRead, applyDetail, noteDetailFailure],
  )

  // #1145: a pending standalone ticket write checks its outcome by
  // re-reading that exact (project, issue) discussion instead of a
  // conversation endpoint, and returns the snapshot object the desk
  // publishes next so its review state can compare it safely.
  const issueTargetRef = useRef(issueTarget)
  issueTargetRef.current = issueTarget
  readIntakeSnapshotRef.current = async (id: string) => {
    if (issueTargetRef.current) {
      const target = issueTargetRef.current
      const ok = await openIssueDiscussion(target.project, target.issue)
      if (ok === false) return undefined
      return publishedIssueRef.current ?? undefined
    }
    if (selectedIdRef.current !== id || displayedIdRef.current !== id) return
    // The recovery read is a detail refresh itself. It supersedes any
    // older read and gives the pane exactly the normalized view we display.
    const result = await openConv(id, true)
    return result === false ? undefined : result
  }

  // Issue #946: mirror the settled selection into the address bar. The
  // reported issue is the one the user is actually looking at: the direct
  // issue target, or the bound issue of the displayed conversation. An
  // in-flight detail read (selection made, snapshot not yet shown) waits —
  // it must not publish a project-only address for a link about to name an
  // issue. A failed or restricted read still reports the requested target:
  // the link keeps naming the exact resource the user cannot open, and the
  // visible error explains why. A pending focusIssue (shared project+issue
  // link, ops jump) owns the next address; syncing before it resolves would
  // briefly overwrite the target with a project-only one.
  const linkIssue = issueTarget
    ? issueTarget.issue
    : focusedTicket && focusedTicket.project === current
      ? focusedTicket.issue
      : selectedId && conv
      ? conv.issue_id || null
      : page === 'config' && configReturn && configReturn.project === current
        ? configReturn.issue
        : null
  const linkLoading = !issueTarget && !!selectedId && !conv
  // #946: a project-only popstate onto the already-mounted desk must leave
  // the project page, not keep showing the previous issue. The desk owns
  // its selection, so it consumes the same deepLink the workspace used and
  // clears the displayed issue/requirements entry exactly once (same
  // reset as 新建需求, including killing in-flight detail reads).
  // Until the link is consumed, the address sync below holds off: a stale
  // in-flight read must never publish an issue address over the popped
  // project-only one.
  const appliedDeskLink = useRef(0)
  const deskLinkPending = !!deepLink && deepLink.nonce > appliedDeskLink.current
  useEffect(() => {
    if (!deepLink || deepLink.nonce <= appliedDeskLink.current) return
    appliedDeskLink.current = deepLink.nonce
    // A project-only address — an explicit link or a popstate — is real
    // navigation: the restored rules page follows the address, and the
    // origin is cleared so it cannot revive later.
    onClearConfigReturn()
    if (page === 'config') setPage('desk')
    // #946/#847 F1: a popstate back to the original root entry resets the
    // desk selection but keeps the address as it is: the workspace holds
    // the sync, so the popped / keeps its entry and the forward history.
    if (deepLink.hold) {
      if (selectedIdRef.current || issueTarget) newRequirement()
      return
    }
    if (deepLink.project !== current || focusIssue?.project) return
    if (selectedIdRef.current || issueTarget) newRequirement()
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [deepLink, current, focusIssue?.project, page, setPage, onClearConfigReturn])
  useEffect(() => {
    // #946/#847 F1: while the popped root entry holds the address, the
    // desk must not push a project-only address over it.
    if (focusIssue || linkLoading || deskLinkPending || rootHold) return
    onWorkbenchLink?.({ project: current, issue: linkIssue })
  }, [focusIssue, linkLoading, deskLinkPending, rootHold, linkIssue, current, onWorkbenchLink])

  const select = useCallback(
    (id: string, preserveQuote = false) => {
      setDeskNotice(null)
      setDetailError(null)
      setProjectLocate(null)
      setBodyTabHint(null)
      setTicketDetail(null)
      // A quote waits for its own destination conversation only; selecting
      // anything else drops it instead of silently re-attaching it.
      if (!preserveQuote && pendingQuoteFor !== id) {
        setPendingQuote(null)
        setPendingQuoteFor('')
      }
      setFocusedTicket(null)
      onFocusConsumed?.()
      void openConv(id)
      setPage('desk')
      setDetails(false)
      onNavigate?.()
    },
    [openConv, onNavigate, onFocusConsumed, pendingQuoteFor],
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
          ? (await openIssueDiscussion(issueTarget.project, issueTarget.issue)) !== false
          : (await openConv(target)) !== false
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
    setTeamDialog(null)
    setTicketDetail(null)
    selectedIdRef.current = null
    displayedIdRef.current = null
    setSelectedId(null)
    setConv(null)
    publishedIssueRef.current = null
    setIssueTarget(null)
    setFocusedTicket(null)
    setIssueDiscussion(null)
    setBodyTabHint(null)
    setDeskNotice(null)
    approvalHost.clearNotices()
    setDetailError(null)
    setDiscussionReadError(null)
    setBodyDetail(null)
    setDetailFailure(null)
    setError(null)
    setDetails(false)
    setPage('desk')
  }, [approvalHost])

  const onCreated = useCallback(
    (turn: TalkTurn) => {
      if (turn.item && turn.item.project !== current) {
        setDeskNotice('讨论回执与当前项目不匹配，请检查会话列表。')
        void refreshList()
        return
      }
      // A quote aimed at a new conversation binds to the conversation the
      // server just named, so it survives opening it.
      setPendingQuoteFor((target) => (target === '' ? turn.conversation_id : target))
      if (selectedIdRef.current) {
        void refreshList()
        return
      }
      // A turn receipt identifies the conversation. The first snapshot
      // determines which composer can be shown.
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
    const sameFocus =
      appliedFocus.current &&
      appliedFocus.current.project === focusIssue.project &&
      appliedFocus.current.issue === focusIssue.issue &&
      appliedFocus.current.nonce === focusIssue.nonce
    if (sameFocus) return
    // #946/#847 F1: history returned onto the rules origin entry. The
    // workspace-level restore effect owns the page switch and origin
    // re-bind; this desk only steps aside without touching either.
    if (focusIssue.restoreConfig) {
      appliedFocus.current = focusIssue
      onFocusConsumed?.()
      return
    }
    // #847/#946: a refreshed tab whose URL names the same issue the stored
    // rules-page origin came from stays on the rules page; the focus request
    // is consumed without switching to the desk. Any later focus request is
    // real navigation (popstate forward, ops jump) and wins over the stored
    // origin — including a matching target, which lands on the issue.
    if (
      page === 'config' &&
      focusIssue.nonce === 1 &&
      configReturn &&
      configReturn.project === focusIssue.project &&
      configReturn.issue === focusIssue.issue
    ) {
      appliedFocus.current = focusIssue
      onFocusConsumed?.()
      return
    }
    if (page === 'config') onClearConfigReturn()
    setProjectLocate(null)
    setBodyTabHint(null)
    // #1145: every exact (project, issue) ticket entry — ops jump, workbench
    // link, deep link — lands on the standalone ticket work page, never on
    // a requirements conversation turned into a dev-mode shell. The related
    // conversation stays a pure requirements discussion; the standalone
    // page's own detail entry keeps the quote-back source.
    if (listLoaded) {
      appliedFocus.current = focusIssue
      setTeamDialog(null)
      setFocusedTicket({ project: focusIssue.project, issue: focusIssue.issue })
      void openIssueDiscussion(focusIssue.project, focusIssue.issue)
      setPage('desk')
      setDetails(false)
      onFocusConsumed?.()
    }
  }, [focusIssue, current, convs, listLoaded, openIssueDiscussion, onFocusConsumed, page, configReturn, onClearConfigReturn])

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

  useEffect(() => {
    if (!active) setTeamDialog(null)
  }, [active])
  // Issue #1005: entering 「待我处理」 from another page refreshes this
  // project's list (and, through it, the statistics) immediately instead
  // of waiting for the next poll. The first render of a page does not
  // re-trigger: the active-load effect already owns the initial read.
  const enteredPage = useRef(page)
  useEffect(() => {
    if (enteredPage.current === page) return
    enteredPage.current = page
    if (page === 'todo' && active) void refreshItems()
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [page, active])

  const project = conv?.project
  const issue = conv?.issue_id
  const directDiscussion = issueTarget !== null
  useEffect(() => {
    // #1145: only the standalone (project, issue) ticket work page polls
    // the ticket discussion; a requirements conversation never does.
    if (!active || !directDiscussion || !project || !issue || !selectedId) return
    let stopped = false
    let reading = false
    const timer = setInterval(async () => {
      if (document.hidden || reading || loadingDetail.current || selectedIdRef.current !== selectedId) return
      const mine = convGen.current
      const current = () => !stopped && mine === convGen.current
      reading = true
      const detailSnapshot = startProjectDetailRead()
      try {
        const d = await readDiscussion(project, issue)
        if (!current()) return
        const messages = Array.isArray(d.messages) ? d.messages : []
        // This entry is the standalone ticket work page: the discussion is
        // its snapshot. A server-assigned conversation id is recorded as the
        // quote-back source, never as a dev-mode conversation view.
        setConv((view) => {
          if (!view) return view
          const next = { ...view, id: d.id || view.id, messages }
          publishedIssueRef.current = next
          return next
        })
        if (typeof d.id === 'string' && d.id && !d.id.startsWith('issue:')) {
          setIssueTarget((prev) =>
            prev && prev.project === project && prev.issue === issue && prev.conversationId !== d.id
              ? { ...prev, conversationId: d.id }
              : prev,
          )
        }
        applyDetail(project, issue, detailSnapshot, d.item)
        setDiscussionReadError(null)
      } catch (err) {
        if (current()) {
          noteDetailFailure(project, issue, detailSnapshot.order)
          setDiscussionReadError(discussionError(err, project, issue))
        }
      } finally {
        reading = false
      }
    }, 5_000)
    return () => {
      stopped = true
      clearInterval(timer)
    }
  }, [active, directDiscussion, project, issue, selectedId, startProjectDetailRead, applyDetail, noteDetailFailure])

  const selectedTurn = useMemo(() => (directDiscussion && selectedId && conv ? itemOf(conv) : undefined), [directDiscussion, selectedId, conv, itemOf])
  // The body tab and its decision belong to the visible same-issue detail.
  // Other approval/action surfaces keep using the desk item above.
  const selectedBodyItem = useMemo(() => {
    if (!directDiscussion || !selectedId || !conv) return undefined
    if (conv.issue_id && bodyDetail && bodyDetail.project === conv.project && bodyDetail.issue === conv.issue_id) {
      return bodyDetail.item
    }
    return selectedTurn
  }, [selectedId, conv, bodyDetail, selectedTurn])

  // Unified approval candidate identity (project+issue+head+base): status,
  // conversation id and selection are deliberately left out so locks,
  // unconfirmed request identities and reads survive record/project switches
  // for the same candidate and never cross candidates.
  const approvalKey = useMemo(
    () => selectedTurn
      ? approvalCandidateKey(selectedTurn.project, selectedTurn.issue.id, selectedTurn.pr?.head ?? '', selectedTurn.pr?.base ?? '')
      : '',
    [selectedTurn],
  )
  // Issue #841: one shared team-detail read for the right rail and the
  // standalone team dialog. When the dialog belongs to the selected issue it
  // reuses the rail scope (same read, no refetch); when it was opened directly
  // from the list for another issue the hook follows the dialog's scope and
  // the rail receives no cross-issue data.
  const selectedTeamProject = directDiscussion && conv?.issue_id ? conv.project : ''
  const selectedTeamIssue = conv?.issue_id ?? ''
  const selectedTeamItem = items.find((it) => it.project === selectedTeamProject && it.issue.id === selectedTeamIssue) ?? selectedTurn
  const dialogOnSelectedIssue =
    !!teamDialog &&
    teamDialog.project === selectedTeamProject &&
    teamDialog.issue === selectedTeamIssue
  const dialogItem = teamDialog
    ? (items.find((it) => it.project === teamDialog.project && it.issue.id === teamDialog.issue) ??
      (bodyDetail &&
      bodyDetail.project === teamDialog.project &&
      bodyDetail.issue === teamDialog.issue
        ? bodyDetail.item
        : undefined))
    : undefined
  // Only an actually visible rail (desktop unfolded, or the opened narrow
  // drawer) or an open team dialog may trigger the team read. A hidden desk,
  // inactive workspace, collapsed wide rail and closed narrow drawer all pass
  // an empty scope so no background read keeps running for unseen content.
  const railVisible =
    active &&
    (page === 'desk' || !!focusIssue) &&
    !!selectedTeamProject &&
    !!selectedTeamIssue &&
    (wideDetails ? !railHidden : details)
  const activeDialog = active ? teamDialog : null
  const teamScope = activeDialog
    ? dialogOnSelectedIssue
      ? { project: selectedTeamProject, issue: selectedTeamIssue, item: selectedTeamItem }
      : { project: activeDialog.project, issue: activeDialog.issue, item: dialogItem }
    : railVisible
      ? { project: selectedTeamProject, issue: selectedTeamIssue, item: selectedTeamItem }
      : { project: '', issue: '' }
  const team = useTeamDetail(teamScope)
  const teamForRail: CanvasTeamProps | undefined =
    selectedTeamProject && selectedTeamIssue
      ? {
          data: teamDialog && !dialogOnSelectedIssue ? null : team.data,
          loading: teamDialog && !dialogOnSelectedIssue ? false : team.loading,
          error: teamDialog && !dialogOnSelectedIssue ? null : team.error,
          onRetry: team.onRetry,
          onOpenTeam: () => openTeam(selectedTeamProject, selectedTeamIssue),
          onSelectMember: (member) => openTeam(selectedTeamProject, selectedTeamIssue, member),
        }
      : undefined
  const approveIntent = approvalHost.intent(approvalKey)
  const approvalBusy = selectedTurn ? approvalHost.busy(approvalKey) : false
  const actionBusy = deskActionBusy || approvalBusy
  const readError = detailError ?? discussionReadError ?? itemsError
  const approval = {
    approveIntent,
    actionBusy,
    onActionBusyChange: setDeskActionBusy,
    onConflict: (message: string | null) => {
      if (selectedIdRef.current === selectedId) setDeskNotice(message)
    },
    // Host-aware ApproveButton writes through approvalHost with its owner/op
    // token; these fallbacks keep the legacy ApprovalProps contract complete.
    onApprovalError: (_message: string | null) => {},
    onApproved: (_message: string | null) => {},
    onRefresh: () => refreshSelected(selectedId ?? undefined),
    readError,
    approvalHost,
  }
  // An approval warning only applies while the candidate is still waiting
  // for approval; a readback that moved it to queue/merged is settled state.
  const approvalMessage = selectedTurn?.status === 'approval' ? approvalHost.error(approvalKey) : null
  const approvalNotice = approvalHost.notice(approvalKey)
  const notice = approvalMessage ?? detailError ?? discussionReadError

  const openItem = (target: string, id: string, tab?: 'body') => {
    if (target !== current) return
    setProjectLocate(null)
    setTeamDialog(null)
    const hint = tab === 'body' ? { project: target, issue: id, nonce: ++bodyTabNonce.current } : null
    // #1145: every ticket entry opens the exact (project, issue) standalone
    // ticket work page; requirements conversations are never reused as the
    // ticket's execution shell. The address keeps naming the ticket.
    setDeskNotice(null)
    setBodyTabHint(hint)
    setPage('desk')
    setDetails(false)
    setFocusedTicket({ project: current, issue: id })
    // #1145: the entry lands on the standalone ticket work page itself; its
    // ticket detail (with the quote-back conversation) opens from the rail.
    void openIssueDiscussion(current, id)
  }
  const openTeam = (target: string, id: string, member?: TeamMemberKey | null, fromGraph?: boolean) => {
    if (!target || !id || target !== current) return
    setTeamDialog({ project: target, issue: id, member: member ?? null, fromGraph })
  }
  const closeTeam = () => setTeamDialog(null)
  // #844: only a graph-originated team dialog is bound to the graph's
  // open-item scope. Its target must remain an open row of the project's
  // list (the same open predicate the graph draws); a refresh that delivers,
  // closes or removes it closes the dialog instead of acting on a node that
  // no longer exists. Dialogs opened from the rail, the discussion or the
  // historical list keep their prior behaviour and are never closed by this
  // guard.
  useEffect(() => {
    if (!teamDialog || !teamDialog.fromGraph) return
    if (
      !openItems(items).some(
        (it) => it.project === teamDialog.project && it.issue.id === teamDialog.issue,
      )
    ) {
      setTeamDialog(null)
    }
  }, [items, teamDialog])
  const locateFromTeam = (target: OpsLocateTarget) => {
    setTeamDialog(null)
    handleLocate(target)
  }
  // #953/#1145: quote a specific record. Back to the original requirements
  // conversation navigates there (the standalone ticket work page is never
  // the quote destination) and lands the quote chip in that conversation's
  // composer. Without a source conversation the quote rides into a new
  // requirements conversation (StartPage sends it as `record`).
  const askWithQuote = useCallback((quote: TicketQuote, target: 'original' | 'new') => {
    const origin = ticketDetail
    setTicketDetail(null)
    if (target === 'original' && origin?.conversationId) {
      setPendingQuote(quote)
      setPendingQuoteFor(origin.conversationId)
      select(origin.conversationId, true)
      return
    }
    newRequirement()
    setPendingQuote(quote)
    setPendingQuoteFor('')
  }, [ticketDetail, newRequirement, select])
  const dropPendingQuote = useCallback(() => {
    setPendingQuote(null)
    setPendingQuoteFor('')
  }, [])
  const openIssueFromTeam = (targetProject: string, targetIssue: string) => {
    setTeamDialog(null)
    if (targetProject === current) openItem(targetProject, targetIssue)
    else onOpenIssue?.(targetProject, targetIssue)
  }
  // #1084: the workbench home aggregates across projects. A same-project
  // target follows the existing in-project issue entry; a foreign project
  // uses the shell jump contract, which lands the workspace on that exact
  // project+issue.
  const openFromWorkbench = (project: string, issue: string, tab?: 'body') => {
    if (project === current) openItem(project, issue, tab)
    else onOpenIssue?.(project, issue)
  }
  const openWorkbenchSession = (project: string, id: string, issueId?: string) => {
    if (project === current) select(id)
    else if (issueId) onOpenIssue?.(project, issueId)
    else scope.select(project)
  }
  const go = (next: Page) => {
    onFocusConsumed?.()
    setTeamDialog(null)
    setDetails(false)
    setProjectLocate(null)
    onClearConfigReturn()
    if (next === 'desk') newRequirement()
    else setPage(next)
    onNavigate?.()
  }
  const search = useCallback(() => {
    onFocusConsumed?.()
    setTeamDialog(null)
    setDetails(false)
    setProjectLocate(null)
    setPage('list')
    onNavigate?.()
    requestAnimationFrame(() => document.querySelector<HTMLInputElement>('input[aria-label="搜索当前项目工单"]')?.focus())
  }, [onNavigate, onFocusConsumed])
  useEffect(() => {
    if (!active) return
    const shortcut = (event: KeyboardEvent) => {
      if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === 'k') {
        event.preventDefault()
        search()
      }
      if (event.key === 'Escape' && details && !teamDialog) closeDetails()
    }
    document.addEventListener('keydown', shortcut)
    return () => document.removeEventListener('keydown', shortcut)
  }, [active, search, details, closeDetails, teamDialog])

  // A restored rules page (config) owns the view even while a URL focus
  // issue is pending: the focus effect above consumes a matching request
  // without forcing the desk, and a non-matching request is a new user
  // intent that navigates away from the config page first.
  const desk = page === 'desk' || (!!focusIssue && page !== 'config')
  // #1145: the ticket address in the heading belongs to the standalone
  // ticket work page only; a requirements conversation always reads 需求讨论.
  const heading = !desk ? pages[page] : directDiscussion && issue ? '#' + issue : conv ? '需求讨论' : pages.desk
  // #953: work-start groups and conversation todos resolve per-issue
  // facts through the same selection as the legacy entry above.
  const itemFor = itemFacts
  const conversationList = {
    conversations: convs,
    itemOf,
    // #1145: a standalone ticket entry still highlights the conversation
    // row it came from (the exact project+issue's related conversation),
    // so the sidebar keeps pointing at the entry the user opened.
    selectedId: desk
      ? (focusedTicket && focusedTicket.project === current
        ? convs.find(
            (c) =>
              c.issue_id === focusedTicket.issue ||
              (c.project === focusedTicket.project && associatedIssues(c).includes(focusedTicket.issue)),
          )?.id ?? selectedId
        : selectedId)
      : null,
    onSelect: select,
    modelEnabled,
    itemFor,
    onOpenGroup: (c: ConvView, issue: string) => {
      // #1145: a work-start group goes straight to that ticket's standalone
      // (project, issue) work page — including a second linked ticket —
      // while the conversation list row stays a pure requirements entry.
      openItem(c.project, issue)
    },
  }
  const showConversations = listLoaded || convs.length > 0
  return (
    <>
      {active && (
        <aside className="cv-side" aria-label="会话列表">
          <ProjectPicker scope={scope} />
          <div className="cv-scroll">
            <ProjectNav
              page={page}
              activeSession={!!selectedId || !!focusIssue}
              count={todoTotal(items)}
              go={go}
              search={search}
            >
              {listError && page !== 'conversations' && (
                <p role="alert" className="cv-error">
                  {listError}
                </p>
              )}
              {showConversations && <ConversationList {...conversationList} recentIds={recentIds} />}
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
              <ArrowLeft size={15} aria-hidden="true" /> 返回系统与管理
            </button>
          </div>
        )}
        {!desk && active && (
          <div className="cv-page">
            {page === 'conversations' ? (
              <ConversationHistory {...conversationList} loaded={showConversations} error={listError} refresh={refreshList} />
            ) : page === 'workbench' ? (
              <WorkbenchHome
                projects={scope.projects}
                active={active}
                onOpenIssue={openFromWorkbench}
                onOpenSession={openWorkbenchSession}
                onSwitchProject={scope.select}
                onNewSession={newRequirement}
                onOpenTodo={() => go('todo')}
              />
            ) : (
              <ProjectPage
                key={`${page}:${projectLocate?.nonce ?? 0}`}
                page={page}
                scope={scope}
                items={items}
                error={itemsError}
                stale={itemsHadResult}
                loading={itemsLoading}
                runtimeError={runtimeError}
                runtimeStale={runtimeHadResult}
                refresh={() => void refreshItems()}
                openIssue={openItem}
                configReturn={configReturn}
                onClearConfigReturn={onClearConfigReturn}
                onReturnToIssue={(project, issue) => {
                  onClearConfigReturn()
                  setPage('desk')
                  if (project === current) openItem(project, issue)
                  else onOpenIssue?.(project, issue)
                }}
                onOpenTeam={(target, id) => openTeam(target, id)}
                onGraphOpenTeam={(target, id) => openTeam(target, id, undefined, true)}
                onLocate={handleLocate}
                initialLocate={projectLocate?.locate ?? null}
              />
            )}
          </div>
        )}
        <div className={desk ? 'flex min-h-0 flex-1 flex-col' : 'hidden'}>
          {approvalNotice && (
            <div role="status" data-testid="approval-notice" className="rounded-lg bg-ok/10 px-3 py-2 text-sm text-ok">
              {approvalNotice}
            </div>
          )}
          {notice && (
            <div role="alert" className="cv-error">
              {notice}
              {(detailError || discussionReadError) && conv && '。当前显示最近一次读到的记录，请重试读取并核对后再操作。'}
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
                  bodyItem={selectedBodyItem}
                  standalone={directDiscussion}
                  bodyDecisionStore={bodyDecisionStore}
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
                  // #953: the quote returned from the ticket detail rides
                  // into this conversation's composer as a removable chip.
                  quote={pendingQuote && pendingQuoteFor === conv.id ? pendingQuote : null}
                  onQuoteRemove={dropPendingQuote}
                  readIntakeSnapshot={readIntakeSnapshot}
                  onLocate={handleLocate}
                  targetBranch={scope.info?.base}
                  onOpenProjectRules={
                    directDiscussion && conv.project && conv.issue_id
                      ? () => onOpenProjectRules(conv.project, conv.issue_id as string)
                      : undefined
                  }
                  detailRead={detailRead}
                  bodyTabHint={
                    bodyTabHint && conv.project === bodyTabHint.project && conv.issue_id === bodyTabHint.issue
                      ? { tab: 'body', nonce: bodyTabHint.nonce }
                      : null
                  }
                  onOpenIssue={openItem}
                  itemFor={itemFacts}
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
                  standalone={directDiscussion}
                  onOpenIssue={openItem}
                  onLocate={handleLocate}
                  team={teamForRail}
                  onOpenDetail={
                    directDiscussion && conv.project && conv.issue_id
                      ? () => {
                          // #1145: the quote-back source is the displayed
                          // conversation's real id; a synthetic direct-entry
                          // view falls back to the server-verified related
                          // conversation so quoting can still return to the
                          // original requirements discussion.
                          const issue = conv.issue_id as string
                          const related = hasSourceConversation(conv)
                            ? conv.id
                            : convs.find((c) => c.project === conv.project && associatedIssues(c).includes(issue))?.id
                          setTicketDetail({ project: conv.project, issue, conversationId: related })
                        }
                      : undefined
                  }
                  {...approval}
                />
                {directDiscussion && (
                  <div className="px-4 pb-3">
                    <ConversationTodos
                      key={selectedId}
                      conv={conv}
                      itemFor={itemFor}
                      onConflict={(message: string) => {
                        if (selectedIdRef.current === selectedId) setDeskNotice(message)
                      }}
                      onRefresh={() => refreshSelected(selectedId ?? undefined)}
                    />
                  </div>
                )}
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
                firstSends={firstSends}
                quote={pendingQuote}
                onQuoteRemove={dropPendingQuote}
              />
            </div>
          )}
        </div>
      </main>
      {teamDialog && active && (
        <TeamDialog
          project={teamDialog.project}
          issue={teamDialog.issue}
          data={team.data}
          loading={team.loading}
          error={team.error}
          onRetry={team.onRetry}
          onClose={closeTeam}
          initialMember={teamDialog.member ?? null}
          onLocate={locateFromTeam}
          onOpenIssue={openIssueFromTeam}
        />
      )}
      {ticketDetail && active && (
        <TicketDetail
          // #953: keyed by the exact target so switching tickets remounts
          // with that ticket's own kept note draft and request identity —
          // A→B→A never crosses or merges two tickets' unsent content.
          key={`${ticketDetail.project}\u0000${ticketDetail.issue}`}
          project={ticketDetail.project}
          issue={ticketDetail.issue}
          conversationId={ticketDetail.conversationId}
          onClose={() => setTicketDetail(null)}
          onAsk={askWithQuote}
          onDiscussionReadStart={onTicketDetailDiscussionReadStart}
        />
      )}
    </>
  )
}
