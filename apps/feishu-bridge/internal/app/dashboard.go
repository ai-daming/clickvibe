package app

// The durable group attention dashboard stage (issue #243): one supervised,
// serialized refresh loop per process that keeps exactly one Schema 2.0
// dashboard card alive per route with `attention_dashboard: true`. The card
// is created only when actionable work exists (an open needs_input /
// ready_to_merge / reconcile attention matching the route's repo), pinned
// once best-effort, then updated in place through strict one-shot PATCHes
// guarded by durable content fingerprints.
//
// Persisted dispatch markers guard every write. Ambiguous PATCHes reconcile
// by exact message reads. Expired messages rotate only after the old pin is
// safely retired. Incomplete reads preserve the confirmed view and wake a
// bounded recovery cadence for the affected routes.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// dashboardDebounce bounds the coalescing window between a wake signal and
// the refresh pass. A package var so offline tests can shorten it without
// touching production tuning.
var (
	dashboardDebounce     = 2 * time.Second
	dashboardReadRecovery = 30 * time.Second
)

// dashboardReconcileTimeout bounds one read-only reconciliation GET.
const dashboardReconcileTimeout = 15 * time.Second
const dashboardReconcileAttempts = 5

// dashboardMaxDownstreamIDs caps the dependent issue keys rendered per row;
// the count is always exact and the overflow is disclosed inline.
const dashboardMaxDownstreamIDs = 6

// errDashboardClaimBlocked reports that another writer owns the in-flight
// dispatch window; nothing was sent.
var errDashboardClaimBlocked = errors.New("dashboard dispatch already claimed")

// dashboardEnabled reports whether any route enables the dashboard stage.
func dashboardEnabled(cfg *config.Config) bool {
	if cfg == nil {
		return false
	}
	for _, route := range cfg.Routes {
		if route.AttentionDashboard {
			return true
		}
	}
	return false
}

// runAttentionDashboard is the supervised dashboard stage: one serialized
// loop that refreshes every enabled route's card. It exits only when the
// drain context is cancelled; per-pass errors are logged with bounded,
// redacted single-line causes and never fail the bridge.
func (a *App) runAttentionDashboard(drain, operation context.Context) error {
	// Databases already stamped at the current schema version by an earlier
	// binary never re-run migrate(), so the enabled worker initializes the
	// dashboard table once at startup; a failure is a supervision error.
	if err := a.Store.EnsureDashboardSchema(drain); err != nil {
		return errors.New("dashboard schema: " + store.RootReactionPersistenceCause(err))
	}
	// An event refreshes all routes. Idle recovery only visits routes with
	// incomplete scans or with a known PATCH still within its GET budget.
	type patchRecovery struct {
		generation string
		remaining  int
	}
	recovery := make(map[int]patchRecovery)
	var results map[int]dashboardRefreshResult
	refresh := func(only map[int]bool) {
		next := a.dashboardPass(drain, operation, only)
		for i, result := range next {
			patch := recovery[i]
			switch {
			case result.pendingPatch == "":
				delete(recovery, i)
			case patch.generation != result.pendingPatch:
				recovery[i] = patchRecovery{result.pendingPatch, dashboardReconcileAttempts}
			}
		}
		for i := range recovery {
			if _, pending := next[i]; !pending && (only == nil || only[i]) {
				delete(recovery, i)
			}
		}
		results = next
	}
	refresh(nil)
	for drain.Err() == nil {
		due := make(map[int]bool)
		for i, result := range results {
			if result.incomplete {
				due[i] = true
			}
		}
		for i, patch := range recovery {
			if patch.remaining > 0 {
				due[i] = true
			}
		}
		wait := drain
		cancel := func() {}
		if len(due) > 0 {
			wait, cancel = context.WithTimeout(drain, dashboardReadRecovery)
		}
		err := a.Bridge.DashboardRefresh(wait)
		cancel()
		if drain.Err() != nil {
			return nil
		}
		if errors.Is(err, context.DeadlineExceeded) {
			for i := range due {
				patch := recovery[i]
				if patch.remaining > 0 {
					patch.remaining--
					recovery[i] = patch
				}
			}
			refresh(due)
			continue
		}
		if err != nil {
			return err
		}
		timer := time.NewTimer(dashboardDebounce)
		select {
		case <-drain.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
		a.Bridge.CoalesceDashboardRefresh()
		refresh(nil)
	}
	return nil
}

type dashboardRefreshResult struct {
	incomplete   bool
	pendingPatch string // owning generation of a PATCH awaiting evidence
}

// dashboardPass shares one lazy snapshot fanout. A parked route can first
// check the exact message without scanning tasks. Pass nil for all routes.
func (a *App) dashboardPass(ctx, operation context.Context, only map[int]bool) map[int]dashboardRefreshResult {
	results := make(map[int]dashboardRefreshResult)
	var (
		snapshots     *digestSnapshots
		downstreamIDs map[string][]string
	)
	snapshot := func() (*digestSnapshots, map[string][]string) {
		if snapshots == nil {
			snapshots = a.digestNodeSnapshots(ctx)
			for _, snapshot := range snapshots.byNode {
				if !dashboardSnapshotComplete(snapshot) {
					snapshots.failed = append(snapshots.failed, snapshot.nodeID)
					a.logger().Warn("dashboard snapshot incomplete; keeping the last good view", "node", snapshot.nodeID)
				}
			}
			if !snapshots.partial() {
				downstreamIDs = digestDownstreamIDs(snapshots)
			}
		}
		return snapshots, downstreamIDs
	}
	for i, route := range a.Config.Routes {
		if ctx.Err() != nil {
			break
		}
		if !route.AttentionDashboard || (only != nil && !only[i]) {
			continue
		}
		client := a.Routing[lowerRepo(route.Repo)]
		bot := a.Bots[route.Bot]
		if client == nil || bot == nil {
			a.logger().Warn("dashboard route lacks a daemon owner or bot", "repo", route.Repo, "bot", route.Bot)
			continue
		}
		result := a.dashboardRouteRefresh(ctx, operation, bot, route, client, snapshot)
		if result.incomplete || result.pendingPatch != "" {
			results[i] = result
		}
	}
	return results
}

func dashboardSnapshotComplete(snapshot *digestSnapshot) bool {
	// The daemon emits an empty JSON array when no tasks exist. An omitted
	// or null list and missing dependency data do not establish emptiness.
	if snapshot.tasks == nil {
		return false
	}
	for _, task := range snapshot.tasks {
		if task.State == "" || (task.State == "waiting_deps" && task.DependsOn == nil) {
			return false
		}
	}
	return true
}

// dashboardItemView is one dashboard row. key/stage/reason are stable IDs
// and human labels only; downstreamIDs carries the distinct direct
// waiting_deps dependent keys from the persisted DependsOn edges.
type dashboardItemView struct {
	key           string
	stage         string
	reason        string
	issueLink     string
	prLink        string
	downstreamIDs []string
}

// dashboardPendingEffectReason maps the trusted pending_effect kind — the
// enum prefix before the colon — onto a closed set of human labels for
// reconcile rows. The raw suffix (a revision SHA) and any unknown or empty
// kind never render: the card carries no raw or private fields.
func dashboardPendingEffectReason(pendingEffect string) string {
	kind, _, _ := strings.Cut(pendingEffect, ":")
	switch kind {
	case "merge":
		return "核对原因：待确认合并结果"
	case "verify_merge":
		return "核对原因：待核实合并"
	case "close_issue":
		return "核对原因：待关闭 Issue"
	case "create_pr":
		return "核对原因：待创建 PR"
	case "update_pr_body":
		return "核对原因：待更新 PR 描述"
	case "update_github_metadata":
		return "核对原因：待核实 Issue 正文或 PR 标题更新"
	default:
		return ""
	}
}

// dashboardKindReason returns the fixed safe reason label for an open
// attention kind — fixed Chinese labels only, never the raw prompt or any
// raw/private field. Reconcile rows keep their trusted pending-effect label
// when one is present and otherwise fall back to the fixed label.
func dashboardKindReason(kind, pendingEffect string) string {
	switch kind {
	case "needs_input":
		return "原因：需要人工答复或补充信息"
	case "ready_to_merge":
		return "原因：等待人工批准合并"
	case "reconcile_required":
		if reason := dashboardPendingEffectReason(pendingEffect); reason != "" {
			return reason
		}
		return "原因：需要人工核对"
	default:
		return ""
	}
}

// dashboardLineBudget is the per-line rune budget dashboardItemLine
// enforces itself, safely inside the renderer's 600-rune row bound.
const dashboardLineBudget = 480

// dashboardItemLine renders one bounded row: stable issue key, human stage,
// the fixed safe reason, and the exact direct waiting_deps dependent count.
// Dependent keys are admitted in order while the line fits the
// budget; the count and the inline overflow suffix (「等 N 个」) always
// survive, even with the longest issue identifiers.
func dashboardItemLine(it dashboardItemView) string {
	line := it.key + " · " + it.stage
	if it.reason != "" {
		line += " · " + it.reason
	}
	ids := it.downstreamIDs
	if len(ids) == 0 {
		return line + " · 下游阻塞 0 个"
	}
	runes := func(s string) int { return utf8.RuneCountInString(s) }
	head := line + fmt.Sprintf(" · 下游阻塞 %d 个：", len(ids))
	overflow := fmt.Sprintf(" 等 %d 个", len(ids))
	shown := min(len(ids), dashboardMaxDownstreamIDs)
	for {
		rendered := head + strings.Join(ids[:shown], "、")
		if shown < len(ids) {
			rendered += overflow
		}
		if runes(rendered) <= dashboardLineBudget || shown == 0 {
			if shown == 0 {
				// Even one identifier cannot fit: keep the exact count with
				// an explicit disclosure instead of a truncated list.
				return line + fmt.Sprintf(" · 下游阻塞 %d 个（标识过长未逐一展示）", len(ids))
			}
			return rendered
		}
		shown--
	}
}

// dashboardRouteItems collects the route's dashboard rows from its owning
// node's snapshot: candidates in attention states are confirmed against the
// live detail's open attention (kind + task identity + canonical issue key,
// state and repo) exactly like the scheduled digest. There is no minimum
// age, there are no mention or binding reads. Failed required reads keep
// the last good view. Candidates beyond the detail display budget are
// reported separately as unverified.
func (a *App) dashboardRouteItems(ctx context.Context, client *daemonclient.Client, route config.Route,
	snapshots *digestSnapshots, downstreamIDs map[string][]string) ([]dashboardItemView, int, bool) {
	if snapshots.partial() {
		return nil, 0, false
	}
	complete := true
	node := snapshots.snapshot(client.ID())
	if node == nil {
		// The route's own node is invisible: nothing can be confirmed live.
		return nil, 0, false
	}
	routeRepo, err := store.CanonicalRepo(route.Repo)
	if err != nil {
		return nil, 0, false
	}
	// A slow node must not consume the pass: bound the whole per-route
	// detail scan in addition to each GET's own timeout.
	scanCtx, cancelScan := context.WithTimeout(ctx, digestRouteScanTimeout)
	defer cancelScan()

	type candidate struct {
		task      daemonclient.Task
		key, kind string
	}
	var candidates []candidate
	for _, task := range node.tasks {
		kind, ok := digestAttentionStates[task.State]
		if !ok || !strings.EqualFold(strings.TrimSpace(task.Repo), routeRepo) {
			continue
		}
		// A candidate row with omitted/null identity fields is malformed:
		// the pass becomes incomplete rather than silently hiding an item
		// that may still be actionable (never a false green).
		if task.ID == "" {
			complete = false
			continue
		}
		listedKey, err := store.CanonicalIssueKey(task.IssueKey)
		if err != nil || !strings.HasPrefix(listedKey, routeRepo+"#") {
			complete = false
			continue
		}
		candidates = append(candidates, candidate{task, listedKey, kind})
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].key < candidates[j].key })
	limit := min(len(candidates), maxDigestDetailFetches)
	var items []dashboardItemView
	for _, candidate := range candidates[:limit] {
		task, listedKey, kind := candidate.task, candidate.key, candidate.kind
		if scanCtx.Err() != nil {
			complete = false
			continue
		}
		detailCtx, cancel := context.WithTimeout(scanCtx, digestDetailTimeout)
		detail, err := client.Task(detailCtx, task.ID)
		cancel()
		if err != nil {
			// Failure isolation: the refresh is incomplete and the caller
			// preserves the last good view.
			complete = false
			a.logger().Warn("dashboard detail failed; refresh incomplete",
				"node", client.ID(), "cause", client.ErrorSummary(err))
			continue
		}
		key, err := store.CanonicalIssueKey(detail.IssueKey)
		if err != nil || key != listedKey || detail.ID != task.ID || detail.State == "" ||
			!strings.EqualFold(strings.TrimSpace(detail.Repo), routeRepo) {
			complete = false
			continue
		}
		attention := digestLiveAttention(&detail.Task, detail.Attention, kind, task)
		if attention == nil {
			if detail.Attention != nil && detail.Attention.Status != "resolved" {
				complete = false
			}
			continue
		}
		issueRepo, issueNumber, _ := strings.Cut(key, "#")
		items = append(items, dashboardItemView{
			key:           key,
			stage:         digestStageLabel[kind],
			reason:        dashboardKindReason(kind, detail.Task.PendingEffect),
			issueLink:     digestIssueLink(issueRepo, issueNumber),
			prLink:        digestPRLink(detail.Task, routeRepo),
			downstreamIDs: downstreamIDs[key],
		})
	}
	return items, len(candidates) - limit, complete
}

// dashboardCardContent renders the trusted card body for a scan result.
// Zero items yields the green empty view; the renderer picks the header
// title and color, and applies its own overflow budget.
func dashboardCardContent(items []dashboardItemView, unverified int) feishu.DashboardCardContent {
	card := feishu.DashboardCardContent{Unverified: unverified}
	for _, it := range items {
		card.Items = append(card.Items, feishu.DashboardItem{
			Line:      dashboardItemLine(it),
			IssueLink: it.issueLink,
			PRLink:    it.prLink,
		})
	}
	return card
}

// dashboardFingerprint is the deterministic payload fingerprint: SHA-256
// over the exact rendered card content. The rendered content carries no
// timestamps or wall-clock-derived fields, so equal views hash equally
// across restarts and processes.
func dashboardFingerprint(rendered string) string {
	sum := sha256.Sum256([]byte(rendered))
	return hex.EncodeToString(sum[:])
}

// dashboardUUIDKey derives the create idempotency key hashed into the
// Feishu UUID. A replacement create carries the released lineage in cause,
// keeping its UUID distinct from the dead card's create UUID inside
// Feishu's create-dedup window (replaying the original key could hand back
// the recalled message's id and loop). The components cannot collide: bot
// names match the identifier grammar (no ':'), chats and replaced message
// ids carry no ':' in the relevant positions, and the preimage parses
// uniquely right-to-left.
func dashboardUUIDKey(bot, chatID, cause string) string {
	key := "dashboard:" + bot + ":" + chatID
	if lineage, ok := strings.CutPrefix(cause, store.DashboardReplacedCausePrefix); ok {
		key += "@replaced" + lineage
	}
	return key
}

// dashboardRouteRefresh brings one route's durable card in line with the
// route's live state: restart-safety quarantine, optional read-only
// reconciliation, the bounded scan, and the guarded create/PATCH dispatch.
func (a *App) dashboardRouteRefresh(ctx, operation context.Context, bot *feishu.Client, route config.Route,
	client *daemonclient.Client, snapshot func() (*digestSnapshots, map[string][]string)) dashboardRefreshResult {
	card, err := a.Store.DashboardCard(ctx, route.Bot, route.ChatID)
	if err != nil {
		a.logger().Warn("dashboard card lookup failed", "repo", route.Repo,
			"cause", store.RootReactionPersistenceCause(err))
		return dashboardRefreshResult{}
	}
	if card != nil {
		switch card.State {
		case store.DashboardCreating, store.DashboardPatching:
			// A marker found outside a dispatch can be a crash leftover.
			// Reconcile a known message immediately, even on an idle startup.
			if err := a.Store.QuarantineDashboard(ctx, route.Bot, route.ChatID, card.Generation,
				"in-flight write from a previous run"); err != nil {
				a.logger().Warn("dashboard leftover quarantine failed", "repo", route.Repo,
					"cause", store.RootReactionPersistenceCause(err))
				if card.State == store.DashboardPatching {
					return dashboardRefreshResult{pendingPatch: card.Generation}
				}
				return dashboardRefreshResult{}
			}
			card.State = store.DashboardQuarantined
			fallthrough
		case store.DashboardQuarantined, store.DashboardUnpinning:
			generation := card.Generation
			var pending bool
			card, pending = a.dashboardReconcile(ctx, bot, route, card)
			if card == nil {
				if pending {
					return dashboardRefreshResult{pendingPatch: generation}
				}
				return dashboardRefreshResult{}
			}
		}
	}

	snapshots, downstreamIDs := snapshot()
	items, unverified, complete := a.dashboardRouteItems(ctx, client, route, snapshots, downstreamIDs)
	if !complete {
		a.logger().Warn("dashboard reads incomplete; keeping the last good view", "repo", route.Repo)
		return dashboardRefreshResult{incomplete: true}
	}
	rendered, err := feishu.RenderDashboardCard(dashboardCardContent(items, unverified))
	if err != nil {
		a.logger().Warn("dashboard render failed; keeping the last good view", "repo", route.Repo, "cause", err.Error())
		return dashboardRefreshResult{}
	}
	hash := dashboardFingerprint(rendered)
	if card != nil && card.State == store.DashboardRetiring {
		if !a.dashboardRetire(ctx, operation, bot, route, card) {
			return dashboardRefreshResult{}
		}
		card = dashboardReplacement(card)
	}
	switch {
	case card == nil || card.State == store.DashboardAbsent:
		if len(items) == 0 && (card == nil || !strings.HasPrefix(card.Cause, store.DashboardReplacedCausePrefix)) {
			return dashboardRefreshResult{} // A new route needs confirmed actionable work to create.
		}
		a.dashboardDispatchCreate(ctx, operation, bot, route, card, rendered, hash)
	case card.State == store.DashboardLive:
		if card.ContentHash != hash {
			return dashboardRefreshResult{pendingPatch: a.dashboardDispatchPatch(ctx, operation, bot, route, card, rendered, hash)}
		} else if card.PinState == store.DashboardPinPending {
			a.dashboardDispatchPin(ctx, operation, bot, route, card.MessageID)
		}
	}
	return dashboardRefreshResult{}
}

func dashboardReplacement(card *store.DashboardCard) *store.DashboardCard {
	return &store.DashboardCard{State: store.DashboardAbsent, Cause: store.DashboardReplacedCausePrefix + card.MessageID}
}

// dashboardReconcile uses exact message disappearance or the intended PATCH
// body as proof. Old content cannot rule out a delayed write.
func (a *App) dashboardReconcile(ctx context.Context, bot *feishu.Client, route config.Route, card *store.DashboardCard) (*store.DashboardCard, bool) {
	if card.MessageID == "" || card.PendingContent == "" || card.PendingHash == "" {
		a.logger().Warn("dashboard card quarantined; uncertain create needs human reconciliation",
			"repo", route.Repo, "cause", card.Cause)
		return nil, false
	}
	getCtx, cancel := context.WithTimeout(ctx, dashboardReconcileTimeout)
	remote, err := bot.GetCardMessage(getCtx, card.MessageID)
	cancel()
	if errors.Is(err, feishu.ErrDashboardCardMissing) {
		if err := a.Store.ReleaseDashboardReplacement(ctx, route.Bot, route.ChatID, card.Generation, card.MessageID); err != nil {
			if card.State == store.DashboardUnpinning {
				a.logDashboardRetirement(route, card.MessageID, errors.New(store.RootReactionPersistenceCause(err)))
				return nil, false
			}
			a.logDashboardPatchQuarantine(route, card.MessageID, "disappearance receipt could not be saved: "+store.RootReactionPersistenceCause(err))
			return nil, true
		}
		return dashboardReplacement(card), false
	}
	if card.State == store.DashboardUnpinning {
		a.logDashboardRetirement(route, card.MessageID, err)
		return nil, false
	}
	if err != nil {
		a.logDashboardPatchQuarantine(route, card.MessageID, err.Error())
		return nil, true
	}
	if !feishu.DashboardContentEqual(remote, card.PendingContent) {
		a.logDashboardPatchQuarantine(route, card.MessageID, "remote view differs from the intended update")
		return nil, true
	}
	if err := a.Store.ReleaseDashboardQuarantine(ctx, route.Bot, route.ChatID, card.Generation, card.PendingHash, card.PendingContent); err != nil {
		a.logDashboardPatchQuarantine(route, card.MessageID, "reconciliation receipt could not be saved: "+store.RootReactionPersistenceCause(err))
		return nil, true
	}
	card.State = store.DashboardLive
	card.Content, card.ContentHash = card.PendingContent, card.PendingHash
	return card, false
}

func (a *App) logDashboardPatchQuarantine(route config.Route, messageID, cause string) {
	a.logger().Warn("dashboard PATCH quarantined; if permitted, ask a chat administrator to recall this exact dashboard message, then restart the bridge to verify its disappearance",
		"repo", route.Repo, "message_id", messageID, "cause", cause)
}

// dashboardRetire only releases an expired card after a confirmed unpin or
// when the durable pin outcome proves the bridge never pinned this message.
func (a *App) dashboardRetire(ctx, operation context.Context, bot *feishu.Client, route config.Route, card *store.DashboardCard) bool {
	if ctx.Err() != nil {
		return false
	}
	if card.PinState != store.DashboardPinPending && card.PinState != store.DashboardPinRefused {
		claimed := false
		unpinCtx, cancel, gate := dashboardWriteContext(ctx, operation, func(gateCtx context.Context) error {
			if err := a.Store.BeginDashboardUnpin(gateCtx, route.Bot, route.ChatID, card.Generation, card.MessageID); err != nil {
				return errors.New("dashboard unpin claim: " + store.RootReactionPersistenceCause(err))
			}
			claimed = true
			return nil
		})
		err := bot.UnpinDashboardCard(unpinCtx, card.MessageID, gate)
		cancel()
		if err != nil {
			if claimed {
				a.logDashboardRetirement(route, card.MessageID, err)
			} else if ctx.Err() == nil {
				a.logger().Warn("dashboard unpin blocked before dispatch", "repo", route.Repo, "cause", err.Error())
			}
			return false
		}
	}
	if err := a.persistRootReactionOutcome(func(persistCtx context.Context) error {
		return a.Store.ReleaseDashboardUnpinned(persistCtx, route.Bot, route.ChatID, card.Generation, card.MessageID)
	}); err != nil {
		a.logDashboardRetirement(route, card.MessageID, errors.New(store.RootReactionPersistenceCause(err)))
		return false
	}
	return true
}

// dashboardWriteContext stops preparation on drain, then gives the durable
// claim both cancellation signals. A committed claim owns the send, which
// thereafter only observes the operation context and the transport timeout.
func dashboardWriteContext(drain, operation context.Context, claim func(context.Context) error) (
	context.Context, context.CancelFunc, func(context.Context) error,
) {
	request, cancel := context.WithTimeout(operation, sendTimeout)
	stopDrain := context.AfterFunc(drain, cancel)
	if drain.Err() != nil {
		cancel()
	}
	gate := func(requestCtx context.Context) error {
		stopDrain()
		if err := drain.Err(); err != nil {
			return err
		}
		if err := requestCtx.Err(); err != nil {
			return err
		}
		claimCtx, cancelClaim := context.WithCancel(drain)
		stopRequest := context.AfterFunc(requestCtx, cancelClaim)
		defer stopRequest()
		defer cancelClaim()
		return claim(claimCtx)
	}
	return request, func() { stopDrain(); cancel() }, gate
}

func (a *App) logDashboardRetirement(route config.Route, messageID string, err error) {
	cause := "old dashboard message still exists"
	if err != nil {
		cause = err.Error()
	}
	a.logger().Warn("dashboard rotation parked; ask a chat administrator to recall the old dashboard, then restart the bridge if no task event arrives",
		"repo", route.Repo, "message_id", messageID, "cause", cause)
}

// dashboardDispatchCreate performs the card create with the durable CAS
// claim in the transport's beforeDispatch gate (after token + request
// preparation, immediately before the one POST), commits the message id and
// successful content hash on receipt, and classifies every outcome.
func (a *App) dashboardDispatchCreate(ctx, operation context.Context, bot *feishu.Client, route config.Route,
	card *store.DashboardCard, rendered, hash string) {
	if ctx.Err() != nil {
		return
	}
	cause := ""
	if card != nil {
		cause = card.Cause
	}
	generation := ""
	claimed := false
	sendCtx, cancel, gate := dashboardWriteContext(ctx, operation, func(gateCtx context.Context) error {
		gen, acquired, err := a.Store.BeginDashboardCreate(gateCtx, route.Bot, route.ChatID, hash, rendered)
		if err != nil {
			return errors.New("dashboard create claim: " + store.RootReactionPersistenceCause(err))
		}
		if !acquired {
			return errDashboardClaimBlocked
		}
		generation = gen
		claimed = true
		return nil
	})
	defer cancel()
	sent, err := bot.SendDashboardCard(sendCtx, route.ChatID, dashboardUUIDKey(route.Bot, route.ChatID, cause), rendered, gate)
	// Finalize persists run on a detached grace context: a cancelled or
	// expired pass context must never block recording a landed write's
	// outcome (completion or uncertainty).
	persist := func(fn func(persistCtx context.Context) error) error {
		return a.persistRootReactionOutcome(fn)
	}
	switch {
	case err == nil:
		// Receipt: the message id and the successful content hash land
		// atomically; a failed DB receipt must quarantine across restarts
		// and replacement (the card may exist while we hold no message id).
		if perr := persist(func(persistCtx context.Context) error {
			return a.Store.CompleteDashboardCreate(persistCtx, route.Bot, route.ChatID, generation, sent.MessageID)
		}); perr != nil {
			a.quarantineDashboard(route, generation, "",
				"create receipt persist failed: "+store.RootReactionPersistenceCause(perr))
			return
		}
		a.logger().Info("dashboard card created", "repo", route.Repo)
		a.dashboardDispatchPin(ctx, operation, bot, route, sent.MessageID)
	case errors.Is(err, errDashboardClaimBlocked):
		a.logger().Warn("dashboard create blocked; claimed elsewhere", "repo", route.Repo)
	case !claimed:
		// Nothing was sent (claim/DB error): the row is untouched and the
		// next pass retries from scratch.
		a.logger().Warn("dashboard create blocked before dispatch; kept unclaimed",
			"repo", route.Repo, "cause", err.Error())
	case errors.Is(err, feishu.ErrIntakeCardRejected), errors.Is(err, feishu.ErrDashboardCardRefused):
		// Definite refusal: Feishu processed and refused the create, so
		// nothing exists remotely; release for a clean retry.
		a.logger().Warn("dashboard create refused; released for retry", "repo", route.Repo, "cause", err.Error())
		if rerr := persist(func(persistCtx context.Context) error {
			return a.Store.ReleaseDashboardCreate(persistCtx, route.Bot, route.ChatID, generation)
		}); rerr != nil {
			a.logger().Error("dashboard create release persist failed", "repo", route.Repo,
				"cause", store.RootReactionPersistenceCause(rerr))
		}
	default:
		// Uncertain: the POST may or may not have created the card.
		a.quarantineDashboard(route, generation, "", "dashboard create outcome unknown: "+err.Error())
	}
}

// dashboardDispatchPatch performs the guarded fingerprint PATCH: the CAS
// (live + known hash → patching with the intended content persisted) runs
// in the transport's beforeDispatch gate; the receipt commits the new
// fingerprint. Definite refusals release the old view (card operable); the
// exact documented missing/recalled response authorizes the replacement;
// everything ambiguous quarantines for read-only reconciliation.
func (a *App) dashboardDispatchPatch(ctx, operation context.Context, bot *feishu.Client, route config.Route,
	card *store.DashboardCard, rendered, hash string) string {
	if ctx.Err() != nil {
		return ""
	}
	generation := ""
	claimed := false
	sendCtx, cancel, gate := dashboardWriteContext(ctx, operation, func(gateCtx context.Context) error {
		gen, acquired, err := a.Store.BeginDashboardPatch(gateCtx, route.Bot, route.ChatID, card.MessageID, card.ContentHash, hash, rendered)
		if err != nil {
			return errors.New("dashboard patch claim: " + store.RootReactionPersistenceCause(err))
		}
		if !acquired {
			return errDashboardClaimBlocked
		}
		generation = gen
		claimed = true
		return nil
	})
	defer cancel()
	err := bot.PatchDashboardCard(sendCtx, card.MessageID, rendered, gate)
	persist := func(fn func(persistCtx context.Context) error) error {
		return a.persistRootReactionOutcome(fn)
	}
	switch {
	case err == nil:
		if perr := persist(func(persistCtx context.Context) error {
			return a.Store.CompleteDashboardPatch(persistCtx, route.Bot, route.ChatID, generation)
		}); perr != nil {
			a.quarantineDashboard(route, generation, card.MessageID,
				"patch receipt persist failed: "+store.RootReactionPersistenceCause(perr))
			return generation
		}
		a.logger().Info("dashboard card updated", "repo", route.Repo)
		if card.PinState == store.DashboardPinPending {
			a.dashboardDispatchPin(ctx, operation, bot, route, card.MessageID)
		}
	case errors.Is(err, errDashboardClaimBlocked):
		a.logger().Warn("dashboard patch blocked; claimed elsewhere", "repo", route.Repo)
	case !claimed:
		a.logger().Warn("dashboard patch blocked before dispatch; kept live",
			"repo", route.Repo, "cause", err.Error())
	case errors.Is(err, feishu.ErrDashboardCardMissing):
		// The exact documented missing/recalled response proved the card is
		// gone: the authorized replacement returns the row to absent (pin
		// reset, distinct UUID lineage), and this same pass continues with
		// the replacement create for the still-actionable content.
		a.logger().Warn("dashboard card missing or recalled; replacement authorized",
			"repo", route.Repo, "cause", err.Error())
		if rerr := persist(func(persistCtx context.Context) error {
			return a.Store.ReleaseDashboardReplacement(persistCtx, route.Bot, route.ChatID, generation, card.MessageID)
		}); rerr != nil {
			a.logger().Error("dashboard replacement persist failed", "repo", route.Repo,
				"cause", store.RootReactionPersistenceCause(rerr))
			return ""
		}
		a.dashboardDispatchCreate(ctx, operation, bot, route, dashboardReplacement(card), rendered, hash)
	case errors.Is(err, feishu.ErrDashboardCardExpired):
		if rerr := persist(func(persistCtx context.Context) error {
			return a.Store.MarkDashboardRetiring(persistCtx, route.Bot, route.ChatID, generation, card.MessageID)
		}); rerr != nil {
			a.logger().Warn("dashboard expiration persist failed", "repo", route.Repo,
				"cause", store.RootReactionPersistenceCause(rerr))
			return ""
		}
		retiring := *card
		retiring.Generation = generation
		if a.dashboardRetire(ctx, operation, bot, route, &retiring) {
			a.dashboardDispatchCreate(ctx, operation, bot, route, dashboardReplacement(card), rendered, hash)
		}
	case errors.Is(err, feishu.ErrDashboardCardRefused):
		// Definite not-applied refusal: the card stays operable with its
		// acknowledged view; the next refresh retries from the same
		// fingerprint.
		a.logger().Warn("dashboard patch refused; card unchanged", "repo", route.Repo, "cause", err.Error())
		if rerr := persist(func(persistCtx context.Context) error {
			return a.Store.ReleaseDashboardPatch(persistCtx, route.Bot, route.ChatID, generation)
		}); rerr != nil {
			a.logger().Error("dashboard patch release persist failed", "repo", route.Repo,
				"cause", store.RootReactionPersistenceCause(rerr))
		}
	default:
		// Ambiguous: durable quarantine, later released only through the
		// read-only GET reconciliation with proven remote equality.
		a.quarantineDashboard(route, generation, card.MessageID, "dashboard patch outcome unknown: "+err.Error())
		return generation
	}
	return ""
}

// dashboardDispatchPin performs the best-effort one-shot pin. The durable
// marker (pending → pinning, bound to the exact message id) commits inside
// the transport's after-prep gate — after token and request preparation,
// immediately before the send — and once it leaves pending the pin is never
// attempted again: no retry of the same pin, and a pinning marker left
// behind by a crashed process stays terminal. Failures log bounded redacted
// warnings while the card remains operable.
func (a *App) dashboardDispatchPin(ctx, operation context.Context, bot *feishu.Client, route config.Route, messageID string) {
	if ctx.Err() != nil {
		return
	}
	claimed := false
	pinCtx, cancel, gate := dashboardWriteContext(ctx, operation, func(gateCtx context.Context) error {
		acquired, err := a.Store.BeginDashboardPin(gateCtx, route.Bot, route.ChatID, messageID)
		if err != nil {
			return errors.New("dashboard pin claim: " + store.RootReactionPersistenceCause(err))
		}
		if !acquired {
			return errDashboardClaimBlocked
		}
		claimed = true
		return nil
	})
	err := bot.PinDashboardCard(pinCtx, messageID, gate)
	cancel()
	switch {
	case errors.Is(err, errDashboardClaimBlocked):
		return // pinned, failed, or a crashed process's marker: never retried
	case !claimed:
		// Nothing was sent (claim/DB error); the marker is untouched.
		a.logger().Warn("dashboard pin blocked before dispatch", "repo", route.Repo, "cause", err.Error())
		return
	}
	ferr := a.persistRootReactionOutcome(func(persistCtx context.Context) error {
		if errors.Is(err, feishu.ErrDashboardPinRefused) {
			return a.Store.RefuseDashboardPin(persistCtx, route.Bot, route.ChatID, messageID)
		}
		return a.Store.FinishDashboardPin(persistCtx, route.Bot, route.ChatID, messageID, err == nil)
	})
	if ferr != nil {
		// A crashed process's marker stays terminal; nothing is retried.
		a.logger().Warn("dashboard pin outcome persist failed", "repo", route.Repo,
			"cause", store.RootReactionPersistenceCause(ferr))
	}
	if err != nil {
		a.logger().Warn("dashboard pin failed; card remains operable", "repo", route.Repo, "cause", err.Error())
		return
	}
	a.logger().Info("dashboard card pinned", "repo", route.Repo)
}

// quarantineDashboard parks the in-flight row durably. The persist runs on
// a detached grace context so an expired pass context can never block
// recording the uncertain outcome. If even the quarantine persist fails,
// the row stays in-flight and the next pass's restart-safety check
// quarantines it.
func (a *App) quarantineDashboard(route config.Route, generation, messageID, cause string) {
	err := a.persistRootReactionOutcome(func(persistCtx context.Context) error {
		return a.Store.QuarantineDashboard(persistCtx, route.Bot, route.ChatID, generation, cause)
	})
	if err != nil {
		a.logger().Error("dashboard quarantine persist failed", "repo", route.Repo,
			"cause", cause, "persist_cause", store.RootReactionPersistenceCause(err))
		return
	}
	if messageID != "" {
		a.logDashboardPatchQuarantine(route, messageID, cause)
		return
	}
	a.logger().Warn("dashboard card quarantined", "repo", route.Repo, "cause", cause)
}
