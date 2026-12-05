package app

// The durable group attention dashboard stage (issue #243): one supervised,
// serialized refresh loop per process that keeps exactly one Schema 2.0
// dashboard card alive per route with `attention_dashboard: true`. The card
// is created only when actionable work exists (an open needs_input /
// ready_to_merge / reconcile attention matching the route's repo), pinned
// once best-effort, then updated in place through strict one-shot PATCHes
// guarded by durable content fingerprints.
//
// Dispatch safety model (mirrors the digest's invariant: never blindly
// retry a write):
//   - every create/PATCH acquires its durable dispatch marker (CAS on state
//     + generation) inside the transport's beforeDispatch gate — after
//     token + request preparation, immediately before the one HTTP request;
//   - the acknowledged receipt commits the message id and the successful
//     content hash atomically; a failed receipt persistence quarantines;
//   - uncertain create outcomes quarantine durably (the card may or may not
//     exist while we hold no message id — never re-created, never replaced,
//     across restarts, until a human decides);
//   - ambiguous PATCH outcomes quarantine durably or reconcile through a
//     read-only GET with proven remote equality before releasing;
//   - only the exact documented missing/recalled message response
//     (Feishu code 230011 at HTTP 400) authorizes a replacement create —
//     never a generic 404/403/429/5xx, auth failure, malformed or
//     truncated reply, or timeout;
//   - the pin is one-shot best-effort: its durable marker commits before
//     the transport and never retries, so failures only log redacted
//     warnings while the card remains operable.
//
// Refresh triggers are nonblocking capacity-one signals from the bridge
// (startup bootstrap, SSE resync, task.updated, attention.changed). The
// loop debounces on a bounded window, coalesces the burst, and a signal
// arriving during an in-flight refresh is preserved for the next pass.
// Frames that cannot affect the dashboard (run progress, heartbeats) never
// signal. Incomplete required reads (node snapshot failures, detail GET
// failures, exhausted budget) preserve the last good view — the card is
// never refreshed into a false green or a silently incomplete list.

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
var dashboardDebounce = 2 * time.Second

// dashboardReconcileTimeout bounds one read-only reconciliation GET.
const dashboardReconcileTimeout = 15 * time.Second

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
func (a *App) runAttentionDashboard(drain, _ context.Context) error {
	// Databases already stamped at the current schema version by an earlier
	// binary never re-run migrate(), so the enabled worker initializes the
	// dashboard table once at startup; a failure is a supervision error.
	if err := a.Store.EnsureDashboardSchema(drain); err != nil {
		return errors.New("dashboard schema: " + store.RootReactionPersistenceCause(err))
	}
	// Startup: one refresh immediately (the bridge bootstrap signal may
	// still be in flight; the pass is idempotent and coalescing is free).
	a.dashboardPass(drain)
	for drain.Err() == nil {
		if err := a.Bridge.DashboardRefresh(drain); err != nil {
			return nil // shutdown: supervision drains
		}
		// Coalesce the burst within a fixed window. Once the pass starts,
		// the mailbox holds any new signal for the next refresh.
		timer := time.NewTimer(dashboardDebounce)
		select {
		case <-drain.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
		a.Bridge.CoalesceDashboardRefresh()
		a.dashboardPass(drain)
	}
	return nil
}

// dashboardPass performs one refresh over every enabled route, sharing one
// bounded parallel snapshot pass (and the downstream dependent index) the
// same way the scheduled digest does.
func (a *App) dashboardPass(ctx context.Context) {
	var (
		snapshots     *digestSnapshots
		downstreamIDs map[string][]string
	)
	for _, route := range a.Config.Routes {
		if ctx.Err() != nil {
			return
		}
		if !route.AttentionDashboard {
			continue
		}
		client := a.Routing[lowerRepo(route.Repo)]
		if client == nil {
			a.logger().Warn("dashboard route has no owning daemon node", "repo", route.Repo)
			continue
		}
		bot := a.Bots[route.Bot]
		if bot == nil {
			a.logger().Warn("dashboard route references unknown bot", "bot", route.Bot, "repo", route.Repo)
			continue
		}
		if snapshots == nil {
			snapshots = a.digestNodeSnapshots(ctx)
			for _, snapshot := range snapshots.byNode {
				if !dashboardSnapshotComplete(snapshot) {
					a.logger().Warn("dashboard snapshot incomplete; keeping the last good view", "node", snapshot.nodeID)
					return
				}
			}
			downstreamIDs = digestDownstreamIDs(snapshots)
		}
		a.dashboardRouteRefresh(ctx, bot, route, client, snapshots, downstreamIDs)
	}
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
// age, no mentions and no binding reads. complete=false reports that a
// required read failed or was skipped (own node invisible, any configured
// node invisible — which would understate the downstream counts — or a
// detail GET failure / exhausted budget); the caller must then preserve the
// last good view instead of refreshing.
func (a *App) dashboardRouteItems(ctx context.Context, client *daemonclient.Client, route config.Route,
	snapshots *digestSnapshots, downstreamIDs map[string][]string) ([]dashboardItemView, bool) {
	complete := snapshots != nil && !snapshots.partial()
	if client == nil || snapshots == nil {
		return nil, false
	}
	node := snapshots.snapshot(client.ID())
	if node == nil {
		// The route's own node is invisible: nothing can be confirmed live.
		return nil, false
	}
	routeRepo, err := store.CanonicalRepo(route.Repo)
	if err != nil {
		return nil, false
	}
	// A slow node must not consume the pass: bound the whole per-route
	// detail scan in addition to each GET's own timeout.
	scanCtx, cancelScan := context.WithTimeout(ctx, digestRouteScanTimeout)
	defer cancelScan()

	var items []dashboardItemView
	detailBudget := maxDigestDetailFetches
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
		if scanCtx.Err() != nil || detailBudget == 0 {
			complete = false
			continue
		}
		detailBudget--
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
	sort.Slice(items, func(i, j int) bool { return items[i].key < items[j].key })
	return items, complete
}

// dashboardCardContent renders the trusted card body for a scan result.
// Zero items yields the green empty view; the renderer picks the header
// title and color, and applies its own overflow budget.
func dashboardCardContent(items []dashboardItemView) feishu.DashboardCardContent {
	card := feishu.DashboardCardContent{}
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
func (a *App) dashboardRouteRefresh(ctx context.Context, bot *feishu.Client, route config.Route,
	client *daemonclient.Client, snapshots *digestSnapshots, downstreamIDs map[string][]string) {
	card, err := a.Store.DashboardCard(ctx, route.Bot, route.ChatID)
	if err != nil {
		a.logger().Warn("dashboard card lookup failed", "repo", route.Repo,
			"cause", store.RootReactionPersistenceCause(err))
		return
	}
	if card != nil {
		switch card.State {
		case store.DashboardCreating, store.DashboardPatching:
			// The serialized loop never observes its own dispatch, so an
			// in-flight row is a previous run's crash leftover: its POST may
			// or may not have landed and the outcome is unknown. Durable
			// quarantine across restarts and replacement.
			if err := a.Store.QuarantineDashboard(ctx, route.Bot, route.ChatID, card.Generation,
				"in-flight write from a previous run"); err != nil {
				a.logger().Warn("dashboard leftover quarantine failed", "repo", route.Repo,
					"cause", store.RootReactionPersistenceCause(err))
				return
			}
			a.logger().Warn("dashboard card quarantined; in-flight write from a previous run", "repo", route.Repo)
			return
		case store.DashboardQuarantined:
			if !a.dashboardReconcile(ctx, bot, route, card) {
				return // still quarantined: no dispatch
			}
			if card, err = a.Store.DashboardCard(ctx, route.Bot, route.ChatID); err != nil || card == nil ||
				card.State != store.DashboardLive {
				a.logger().Warn("dashboard card state after reconciliation is unusable", "repo", route.Repo,
					"cause", store.RootReactionPersistenceCause(err))
				return
			}
		}
		// A live row whose pin never started (e.g. the process crashed after
		// the create receipt) may still attempt its FIRST pin: the one-shot
		// marker makes that attempt single-fire, while pinning, pinned and
		// failed rows never repeat it.
		if card.State == store.DashboardLive && card.MessageID != "" && card.PinState == store.DashboardPinPending {
			a.dashboardDispatchPin(ctx, bot, route, card.MessageID)
		}
	}

	items, complete := a.dashboardRouteItems(ctx, client, route, snapshots, downstreamIDs)
	if !complete {
		// Preserve the last good view: never refresh into a false green or
		// a silently incomplete list.
		a.logger().Warn("dashboard reads incomplete; keeping the last good view", "repo", route.Repo)
		return
	}
	rendered, err := feishu.RenderDashboardCard(dashboardCardContent(items))
	if err != nil {
		a.logger().Warn("dashboard render failed; keeping the last good view", "repo", route.Repo, "cause", err.Error())
		return
	}
	hash := dashboardFingerprint(rendered)

	switch {
	case card == nil || card.State == store.DashboardAbsent:
		if len(items) == 0 {
			return // create only for actionable work
		}
		a.dashboardDispatchCreate(ctx, bot, route, card, rendered, hash)
	case card.State == store.DashboardLive:
		if card.ContentHash == hash {
			return // unchanged: the guarded fingerprint suppresses the PATCH
		}
		a.dashboardDispatchPatch(ctx, bot, route, card, rendered, hash)
	}
}

// dashboardReconcile attempts the read-only reconciliation of a quarantined
// card. It runs only for a quarantined PATCH whose message id and intended
// content are both known — an uncertain create holds no message id and
// stays quarantined for human action. The GET never retries within the
// call; a failure keeps the quarantine for a later pass. The quarantine is
// released only on proven remote equality with the intended (pending)
// content — the read-only GET must show that the ambiguous PATCH is exactly
// the current remote view. Equality with the last acknowledged view alone
// proves nothing (a write that timed out may still be in flight server-side
// and land later, and an old view cannot rule that out), so it never
// releases; neither does any other remote content. The release presents the
// quarantined attempt's identity (generation + pending fingerprint).
func (a *App) dashboardReconcile(ctx context.Context, bot *feishu.Client, route config.Route, card *store.DashboardCard) bool {
	if card.MessageID == "" || card.PendingContent == "" || card.PendingHash == "" {
		a.logger().Warn("dashboard card quarantined; uncertain create needs human reconciliation",
			"repo", route.Repo, "cause", card.Cause)
		return false
	}
	getCtx, cancel := context.WithTimeout(ctx, dashboardReconcileTimeout)
	remote, err := bot.GetCardMessage(getCtx, card.MessageID)
	cancel()
	if err != nil {
		a.logger().Warn("dashboard reconciliation read failed; quarantine kept",
			"repo", route.Repo, "cause", err.Error())
		return false
	}
	if feishu.DashboardContentEqual(remote, card.PendingContent) {
		if err := a.Store.ReleaseDashboardQuarantine(ctx, route.Bot, route.ChatID, card.Generation, card.PendingHash, card.PendingContent); err != nil {
			a.logger().Warn("dashboard reconciliation release failed; quarantine kept", "repo", route.Repo,
				"cause", store.RootReactionPersistenceCause(err))
			return false
		}
		a.logger().Info("dashboard card reconciled; quarantined patch is the remote view", "repo", route.Repo)
		return true
	}
	a.logger().Warn("dashboard reconciliation found a different remote view; quarantine kept", "repo", route.Repo)
	return false
}

// dashboardDispatchCreate performs the card create with the durable CAS
// claim in the transport's beforeDispatch gate (after token + request
// preparation, immediately before the one POST), commits the message id and
// successful content hash on receipt, and classifies every outcome.
func (a *App) dashboardDispatchCreate(ctx context.Context, bot *feishu.Client, route config.Route,
	card *store.DashboardCard, rendered, hash string) {
	cause := ""
	if card != nil {
		cause = card.Cause
	}
	generation := ""
	claimed := false
	gate := func(gateCtx context.Context) error {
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
	}
	sendCtx, cancel := context.WithTimeout(ctx, sendTimeout)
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
			a.quarantineDashboard(ctx, route, generation,
				"create receipt persist failed: "+store.RootReactionPersistenceCause(perr))
			return
		}
		a.logger().Info("dashboard card created", "repo", route.Repo)
		a.dashboardDispatchPin(ctx, bot, route, sent.MessageID)
	case errors.Is(err, errDashboardClaimBlocked):
		a.logger().Warn("dashboard create blocked; claimed elsewhere", "repo", route.Repo)
	case !claimed:
		// Nothing was sent (claim/DB error): the row is untouched and the
		// next pass retries from scratch.
		a.logger().Warn("dashboard create blocked before dispatch; kept unclaimed",
			"repo", route.Repo, "cause", err.Error())
	case errors.Is(err, feishu.ErrIntakeCardRejected):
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
		a.quarantineDashboard(ctx, route, generation, "dashboard create outcome unknown: "+err.Error())
	}
}

// dashboardDispatchPatch performs the guarded fingerprint PATCH: the CAS
// (live + known hash → patching with the intended content persisted) runs
// in the transport's beforeDispatch gate; the receipt commits the new
// fingerprint. Definite refusals release the old view (card operable); the
// exact documented missing/recalled response authorizes the replacement;
// everything ambiguous quarantines for read-only reconciliation.
func (a *App) dashboardDispatchPatch(ctx context.Context, bot *feishu.Client, route config.Route,
	card *store.DashboardCard, rendered, hash string) {
	generation := ""
	claimed := false
	gate := func(gateCtx context.Context) error {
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
	}
	sendCtx, cancel := context.WithTimeout(ctx, sendTimeout)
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
			a.quarantineDashboard(ctx, route, generation,
				"patch receipt persist failed: "+store.RootReactionPersistenceCause(perr))
			return
		}
		a.logger().Info("dashboard card updated", "repo", route.Repo)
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
			return
		}
		replacement := &store.DashboardCard{
			Bot: route.Bot, ChatID: route.ChatID,
			Cause: store.DashboardReplacedCausePrefix + card.MessageID,
		}
		a.dashboardDispatchCreate(ctx, bot, route, replacement, rendered, hash)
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
		a.quarantineDashboard(ctx, route, generation, "dashboard patch outcome unknown: "+err.Error())
	}
}

// dashboardDispatchPin performs the best-effort one-shot pin. The durable
// marker (pending → pinning, bound to the exact message id) commits inside
// the transport's after-prep gate — after token and request preparation,
// immediately before the send — and once it leaves pending the pin is never
// attempted again: no retry of the same pin, and a pinning marker left
// behind by a crashed process stays terminal. Failures log bounded redacted
// warnings while the card remains operable.
func (a *App) dashboardDispatchPin(ctx context.Context, bot *feishu.Client, route config.Route, messageID string) {
	claimed := false
	gate := func(gateCtx context.Context) error {
		acquired, err := a.Store.BeginDashboardPin(gateCtx, route.Bot, route.ChatID, messageID)
		if err != nil {
			return errors.New("dashboard pin claim: " + store.RootReactionPersistenceCause(err))
		}
		if !acquired {
			return errDashboardClaimBlocked
		}
		claimed = true
		return nil
	}
	pinCtx, cancel := context.WithTimeout(ctx, sendTimeout)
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
func (a *App) quarantineDashboard(ctx context.Context, route config.Route, generation, cause string) {
	err := a.persistRootReactionOutcome(func(persistCtx context.Context) error {
		return a.Store.QuarantineDashboard(persistCtx, route.Bot, route.ChatID, generation, cause)
	})
	if err != nil {
		a.logger().Error("dashboard quarantine persist failed", "repo", route.Repo,
			"cause", cause, "persist_cause", store.RootReactionPersistenceCause(err))
		return
	}
	a.logger().Warn("dashboard card quarantined", "repo", route.Repo, "cause", cause)
}
