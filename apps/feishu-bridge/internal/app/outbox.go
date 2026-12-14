package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/bridge"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// runOutboxCtx stops polling as soon as the drain (admission) context is
// cancelled; the in-flight item finishes on the operation context.
func (a *App) runOutboxCtx(drain, op context.Context) error {
	ticker := time.NewTicker(outboxPollEvery)
	defer ticker.Stop()
	for {
		// Stop before the first poll after cancellation.
		if drain.Err() != nil {
			return nil
		}
		if err := a.pollOutboxCtx(drain, op); err != nil {
			return err
		}
		select {
		case <-drain.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// pollOutbox is the single-context wrapper for direct callers/tests.
func (a *App) pollOutbox(ctx context.Context) error { return a.pollOutboxCtx(ctx, ctx) }

func (a *App) pollOutboxCtx(drain, op context.Context) error {
	items, err := a.Store.PendingOutbox(drain, outboxBatchLimit)
	if err != nil {
		if drain.Err() != nil {
			return nil
		}
		return fmt.Errorf("pending outbox: %w", err)
	}
	for _, item := range items {
		// Drain gate between items: an admitted item is delivered to
		// completion (durable ack included) on the operation context; the
		// next untouched item stays pending for the next process.
		if drain.Err() != nil {
			return nil
		}
		a.deliver(op, item)
	}
	return nil
}

// deliver performs one outbox item. Errors are logged and the item stays
// pending; BeginOutbox parks it after the retry deadline so Feishu-side
// client-UUID deduplication can never be exceeded. Items are delivered
// sequentially in insertion order, so per-issue ordering of text sends is
// preserved locally without holding unrelated topics back any further than
// this single loop already does.
func (a *App) deliver(ctx context.Context, item store.Outbox) {
	var p store.OutboundPayload
	if len(item.Payload) > 0 {
		if err := json.Unmarshal(item.Payload, &p); err != nil {
			a.logger().Error("outbox payload undecodable; parked item stays for inspection",
				"key", item.Key)
			return
		}
	}
	if p.AttentionCard != nil && p.AttentionDelivery.Dispatching() {
		a.parkAttentionDelivery(item, p.AttentionDelivery, p.AttentionNotBeforeMS, "dispatch checkpoint from a previous delivery attempt")
		return
	}
	// A journaled dispatch checkpoint (written by a prior process or
	// version) makes the row ambiguous: park it locally against its durable
	// target — before any Feishu call, route decision or attempt clock —
	// keeping the checkpoint visible. Only a definite rejection observed on
	// a live gated PATCH call may ever convert such a row to text.
	if p.IntakeCard != nil && p.ExecutionCardPatchMessageID != "" {
		a.parkCardPatch(item, p.ExecutionCardPatchMessageID, cardDeliveryPhase(p.IntakeCard, item.Key),
			"dispatch checkpoint journaled by a prior process",
			cardPatchWording(strings.HasPrefix(p.IntakeCard.Anchor, "execution-card:")))
		return
	}

	// Discovery scan items are daemon mutations, not Feishu sends: they have
	// no Feishu expiry and only complete after the daemon accepted them.
	if p.ScanRepo != "" {
		a.deliverScan(ctx, item, p)
		return
	}

	client := a.Bots[item.Bot]
	if client == nil {
		a.logger().Error("outbox item references unknown bot", "key", item.Key, "bot", item.Bot)
		return
	}
	// Route guard: rows left behind by an older bot/chat configuration must
	// never be delivered into a group that is no longer routed.
	route, ok := a.Config.Route(item.Bot, item.ChatID)
	if !ok {
		a.logger().Error("outbox item has no matching configured route; left pending", "key", item.Key, "bot", item.Bot)
		return
	}

	// Remote-intake rows (assistant text and per-item artifacts, issue
	// #506) have their own gated, verify-before-replay delivery; the generic
	// begin/send path below never sees them.
	if strings.HasPrefix(item.Key, store.RemoteIntakeReplyPrefix) && !item.Root {
		a.deliverRemoteIntake(ctx, item, client, route, &p)
		return
	}

	if target := p.LeadReply; target != nil {
		binding, err := a.Store.BindingByDaemonTask(ctx, target.NodeID, target.TaskID)
		if err != nil {
			a.logger().Warn("Lead reply delivery could not verify binding", "key", item.Key,
				"cause", store.RootReactionPersistenceCause(err))
			return
		}
		repo, _, _ := strings.Cut(target.IssueKey, "#")
		if binding.IssueKey != target.IssueKey || !strings.EqualFold(strings.TrimSpace(route.Repo), repo) ||
			item.Root || item.RootMessageID == "" || p.ReplyTo != "" ||
			item.Bot != binding.Bot || item.ChatID != binding.ChatID || item.RootMessageID != binding.RootMessageID {
			a.logger().Warn("Lead reply delivery binding changed; item kept pending", "key", item.Key)
			return
		}
	}

	// A refusal fallback's INITIAL text send picks up the newest eligible
	// lifecycle state queued since staging (issue #417 review): the re-render
	// is durable before the send and strictly bounded to rows never
	// attempted — once dispatch has begun the text is immutable, retries
	// keep the same payload and UUID, and uncertain sends are never
	// replayed into a rewrite. A best-effort refresh failure or a lost race
	// sends the staged text unchanged; that boundary is documented. Derived
	// closure rows (keys below the update span) never refresh: their staged
	// text is their final identity, so a newer closure cannot repaint them
	// into a duplicate of its own bottom text. Both fallback classes first
	// cross the round fence (issue #417 review F5): a newer resumed round of
	// the same conversation that has already resolved above this row stops
	// the staged text from landing below it — before the first send and
	// before every retry, without touching the stable UUID or the payload,
	// and without ever claiming the fenced text was delivered.
	if p.IntakeCard == nil && p.ArchivedExecutionCard != nil &&
		strings.HasPrefix(item.Key, store.ExecutionFallbackKeyPrefix) {
		if a.fenceExecutionFallbackBelowNewerRound(ctx, item, &p) {
			return
		}
		if item.FirstAttemptAt.IsZero() && !strings.Contains(item.Key, store.ExecutionCardUpdateInfix) {
			a.refreshExecutionFallbackBeforeFirstDispatch(ctx, item.Key, &p)
		}
	}
	eligible, err := a.Store.BeginOutbox(ctx, item.Key)
	if err != nil {
		if card := p.IntakeCard; card != nil && strings.HasPrefix(card.Anchor, "notice:intake:") &&
			!store.IsPreflightNoticeKey(item.Key) && !store.IsPreflightRecoveryKey(item.Key) {
			phase := cardDeliveryPhase(card, item.Key)
			if card.Anchor == item.Key {
				phase = "intake:anchor"
			}
			a.logger().Error("begin Intake card outbox failed", "key", item.Key,
				"phase", phase, "cause", store.RootReactionPersistenceCause(err))
		} else {
			a.logger().Error("begin outbox failed", "key", item.Key)
		}
		return
	}
	if !eligible {
		// Parked past the retry deadline, quarantined as oversized preflight
		// proof, or not pending anymore.
		if item.PreflightProofOversized() {
			a.logger().Warn("oversized preflight proof parked before attempt; kept for operator",
				"key", item.Key, "phase", "preflight:text")
		}
		return
	}
	// Issue #455 release hardening: both wait text kinds carry a durable
	// single-dispatch checkpoint. A marker from a prior attempt is an
	// unknown outcome — park locally, never a second remote write. Fresh
	// rows pass the wait-notice episode gate (identity evidence only) and
	// then claim the checkpoint before their one send.
	waitTextKind := ""
	switch {
	case p.WaitNotice != nil:
		waitTextKind = "wait-notice"
	case strings.HasPrefix(item.Key, "wait-group:"):
		waitTextKind = "wait-group"
	}
	if waitTextKind != "" {
		if p.WaitNoticeDispatching {
			a.parkWaitText(ctx, item, waitTextKind, "dispatch checkpoint from a previous delivery attempt")
			return
		}
		if p.WaitNotice != nil && !a.deliverWaitNoticeGate(ctx, item, &p) {
			return
		}
		if !a.claimWaitTextDispatch(ctx, item, waitTextKind) {
			return
		}
	}
	if p.AttentionCard != nil {
		a.deliverAttention(ctx, item, client, p)
		return
	}
	if p.IntakeCard != nil {
		if a.deliverIntakeCard(ctx, item, client, &p) {
			return
		}
	} else if strings.HasPrefix(item.Key, executionCardAnchorPrefix) {
		p.Text = safeExecutionCardText(p.Text)
	}

	// Reaction-only rows carry no text: they react on the exact target
	// message and complete ONLY after Feishu accepted the reaction. Feishu
	// treats the same reaction by the same bot on the same message as
	// semantically idempotent, so a transport-level success is the commit.
	if p.Text == "" && p.Reaction != "" {
		a.deliverReaction(ctx, item, client, p)
		return
	}

	sendCtx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()

	log := a.logger()
	if p.LeadReply != nil {
		log = log.With("phase", "lead-reply:send")
	} else if store.IsPreflightRecoveryKey(item.Key) {
		log = log.With("phase", "preflight:recovery-text")
	} else if p.ArchivedExecutionCard != nil {
		// A converted card row (definite-rejection or superseded fallback):
		// ordinary text retries keep a bounded phase in every log line.
		log = log.With("phase", "execution:fallback-text")
	}
	var sent feishu.SentMessage
	if item.Root {
		// Root items create the topic; the root message id is only known
		// after the send, so it must be empty here.
		sent, err = client.SendTextWithMentions(sendCtx, item.ChatID, "", p.Text, item.Key, p.MentionOpenIDs)
	} else {
		root := p.ReplyTo
		if root == "" {
			root = item.RootMessageID
		}
		if root == "" {
			// Never send a reply without an actual message id to thread on.
			a.logger().Error("outbox reply has no root message id; left pending", "key", item.Key)
			return
		}
		sent, err = client.SendTextWithMentions(sendCtx, item.ChatID, root, p.Text, item.Key, p.MentionOpenIDs)
	}
	if err != nil {
		if ctx.Err() == nil {
			// The client's error surface is the shared bounded, redacted
			// contract (typed transport causes, status and semantic codes —
			// never URLs, bodies or credentials), so the cause is safe to log
			// beside the key.
			log.Error("feishu send failed; kept pending", "key", item.Key,
				"cause", err.Error())
		}
		if waitTextKind != "" {
			// Issue #455: the checkpoint was claimed before this POST, so the
			// outcome is unknown (ambiguous, torn or lost response — and a
			// definite refusal is deterministic anyway). Park locally with
			// the bounded, single-line redacted cause: no second remote
			// write without operator reconciliation.
			a.parkWaitText(ctx, item, waitTextKind, err.Error())
		}
		return
	}

	var completeErr error
	if strings.HasPrefix(item.Key, store.RemoteIntakeReplyPrefix) && !item.Root {
		completeErr = a.Store.CompleteRemoteIntakeReply(ctx, item.Key, sent.MessageID, sent.ThreadID, sent.SentAtMS)
	} else {
		completeErr = a.Store.CompleteOutbox(ctx, item.Key, sent.MessageID, sent.ThreadID)
	}
	if err := completeErr; err != nil {
		log.Error("complete outbox failed", "key", item.Key,
			"cause", store.RootReactionPersistenceCause(err))
		return
	}

	if p.Reaction != "" {
		target := p.ReplyTo
		if target == "" {
			target = sent.MessageID
		}
		if target != "" {
			reactCtx, reactCancel := context.WithTimeout(ctx, sendTimeout)
			if err := client.React(reactCtx, target, p.Reaction); err != nil && ctx.Err() == nil {
				a.logger().Error("feishu reaction failed", "key", item.Key)
			}
			reactCancel()
		}
	}
}

// mergedPhase is the terminal lifecycle phase whose card renders the
// compact merged layout (issue #240).
const mergedPhase = "merged"

// executionCardAnchorPrefix is the anchor prefix of execution-progress
// rows; the suffix carries the issue key.
const executionCardAnchorPrefix = "execution-card:"

// anchorIssueKey recovers an issue key from an execution card or a resumed round.
func anchorIssueKey(anchor string) string {
	key := strings.TrimPrefix(anchor, executionCardAnchorPrefix)
	if rest, id, ok := strings.Cut(key, "/resume/"); ok {
		if n, err := strconv.Atoi(id); err != nil || n <= 0 {
			return ""
		}
		key = rest
	}
	if !issueKeyRe.MatchString(key) {
		return ""
	}
	return key
}

func cardDeliveryPhase(card *store.IntakeCard, key string) string {
	if card.Phase == "" && card.Finished && strings.HasPrefix(card.Anchor, "notice:intake:") &&
		!store.IsPreflightNoticeKey(key) && !store.IsPreflightRecoveryKey(key) {
		return "intake:finalize"
	}
	return card.Phase
}

// deliverIntakeCard returns false when the ordinary final text should be
// sent. A progress write is optional, while final responses stay durable.
// The payload pointer lets the definite-rejection and superseded conversion
// paths swap the durable fallback text in, so the send below delivers the
// exact persisted text now and on every retry.
func (a *App) deliverIntakeCard(ctx context.Context, item store.Outbox, client *feishu.Client, p *store.OutboundPayload) bool {
	card := p.IntakeCard
	execution := strings.HasPrefix(card.Anchor, executionCardAnchorPrefix)
	mergedFallback := !item.Root && p.MergedExecutionCardFallback()
	phrases := cardPatchWording(execution)
	phase := cardDeliveryPhase(card, item.Key)
	// Shared topic rule: an ordinary row's topic is its payload reply; an
	// execution row falls back to its effective root (PendingOutbox filled a
	// blank raw root from the binding).
	root := store.EffectiveCardPatchRoot(*p, item.RootMessageID, "")
	// Complete carries the create receipt's server timestamp (and thread)
	// into the topic timeline when the response included them (issue #417
	// review): the card row's comparable authoritative creation fact.
	complete := func(messageID, threadID string, sentAtMS int64) {
		var err error
		if messageID != "" && sentAtMS > 0 {
			err = a.Store.CompleteOutboxCreate(ctx, item.Key, messageID, threadID, sentAtMS)
		} else {
			err = a.Store.CompleteOutbox(ctx, item.Key, messageID)
		}
		if err != nil && ctx.Err() == nil {
			a.logger().Error("complete intake card outbox failed", "key", item.Key,
				"phase", phase, "cause", store.RootReactionPersistenceCause(err))
		}
	}
	completeEmpty := func() { complete("", "", 0) }
	if card.Heartbeat && (!execution || item.Key == card.Anchor || card.Finished || !card.CardOnly || p.Text != "") {
		completeEmpty()
		return true
	}
	sendCtx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	content := feishu.IntakeCardContent{
		Summary: cardSummaryLines(card), Timeline: cardTimeline(card), Result: p.Text,
		Finished: card.Finished, WaitingForInput: card.WaitingForInput, Phase: card.Phase,
		Execution: hasExecutionCardContent(card), Heartbeat: card.Heartbeat,
	}
	if execution && a.Config != nil {
		content.LogsURL = a.Config.TaskLogsURL(p.ExecutionTaskID)
	}
	if content.Execution {
		content.Result = safeExecutionCardText(content.Result)
	} else {
		content.Result = bridge.RedactCredentials(content.Result)
	}
	issueKey := item.IssueKey
	merged := card.Phase == mergedPhase
	if merged {
		content.MergedTitle = safeExecutionCardText(card.MergedTitle)
		if len(card.PRURL) <= 2048 && safeExecutionCardText(card.PRURL) == card.PRURL {
			content.MergedLink = card.PRURL
		}
		content.MergedTiming = safeExecutionCardText(card.MergedTiming)
		content.MergedTokens = safeExecutionCardText(card.MergedTokens)
		content.MergedPartial = card.PartialDelivery
		if issueKey == "" && execution {
			issueKey = anchorIssueKey(card.Anchor)
		}
	}
	if repo, number, ok := strings.Cut(issueKey, "#"); ok {
		content.IssueURL = issueURL(repo, issueKey)
		if merged {
			content.MergedIssue = "#" + number
		}
	}
	if item.Key == card.Anchor {
		sent, err := client.ReplyIntakeCard(sendCtx, root, item.Key, content)
		switch {
		case err == nil:
			complete(sent.MessageID, sent.ThreadID, sent.SentAtMS)
		case errors.Is(err, feishu.ErrIntakeCardRejected):
			// Feishu definitively processed and refused the create. A refused
			// reply-card create must not strand the accepted reply's status
			// (the ordinary acknowledgement was suppressed because this card
			// owns it), and a refused final create must not strand the
			// lifecycle state: stage the durable plain-text fallback BEFORE
			// anything is sent. One transaction completes the refused row
			// without a receipt (payload kept untouched for inspection; the
			// sent status alone stops any re-dispatch) and stages the derived
			// text row outside the projection namespace, so the fallback
			// never overrides newer queued projections. It delivers on a
			// later pass under its own deterministic identity; until the
			// conversion persists the row stays pending and the deterministic
			// refusal simply repeats. Plain progress creates keep the
			// established create-retry/park contract and ordinary Intake rows
			// keep their completion behavior below.
			if execution && (card.ReplyCard || card.Finished) {
				// Fold the newest lifecycle snapshot queued for the same
				// anchor/task into the fallback, so a backlog of newer
				// running/reviewing/final rows (which can only complete
				// silently once the anchor is dead) never leaves a stale
				// "requeued" claim as the last visible status. The store
				// re-verifies the newest row inside the conversion and
				// aborts when it changed since this read.
				latest, latestErr := a.Store.NewestExecutionAnchorUpdate(ctx, card.Anchor, p.ExecutionTaskID, item.ID)
				if latestErr != nil && !errors.Is(latestErr, store.ErrNotFound) {
					if ctx.Err() == nil {
						a.logger().Warn("execution create fallback scope read failed; row stays pending",
							"key", item.Key, "phase", phase, "error", err,
							"persist_cause", store.RootReactionPersistenceCause(latestErr))
					}
					return true
				}
				latestKey := ""
				if latestErr == nil {
					latestKey = latest.Key
				}
				text := executionCreateFallbackText(card, p, &latest, latestErr == nil)
				if ferr := a.Store.PrepareExecutionCreateTextFallback(ctx, item.Key, latestKey, text); ferr != nil {
					if ctx.Err() == nil {
						a.logger().Warn("execution create text fallback not prepared; row stays pending",
							"key", item.Key, "phase", phase, "error", err,
							"persist_cause", store.RootReactionPersistenceCause(ferr))
					}
					return true
				}
				if ctx.Err() == nil {
					a.logger().Warn("execution card create refused; durable text fallback staged",
						"key", item.Key, "phase", phase, "error", err)
				}
				return true
			}
			a.logger().Warn("intake card unavailable",
				"key", item.Key, "phase", card.Phase, "error", err)
			completeEmpty()
		default:
			// Every other safe failure — a pre-dispatch token error with its
			// HTTP status (e.g. an auth endpoint 503), a typed transport
			// cause, or a bounded semantic refusal — is logged with the key
			// and the create phase. The row stays pending for the ordinary
			// retry: a pre-dispatch failure sent nothing, while a
			// post-dispatch one may have landed and is still safe to retry
			// because the create is keyed by the row's stable idempotency
			// UUID, which Feishu deduplicates.
			if ctx.Err() == nil {
				a.logger().Warn("intake card create failed; kept pending",
					"key", item.Key, "phase", card.Phase, "cause", err.Error())
			}
		}
		return true
	}
	anchor, err := a.Store.OutboxItem(ctx, card.Anchor)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		if !execution && !store.IsPreflightNoticeKey(item.Key) && !store.IsPreflightRecoveryKey(item.Key) && ctx.Err() == nil {
			a.logger().Warn("read Intake card anchor failed; kept pending",
				"key", item.Key, "phase", phase, "cause", store.RootReactionPersistenceCause(err))
		}
		return true
	}
	if anchor.Status == store.OutboxPending {
		return true
	}
	if card.Finished && (execution || len(card.Timeline) == 0 || len(card.ExecutionSteps) == 0 ||
		len(card.Groups) == 0 || len(card.Workers) == 0) {
		latest, err := a.Store.LatestIntakeCardProgress(ctx, card.Anchor, item.ID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			a.logger().Warn("hydrate finish card history failed; kept pending",
				"key", item.Key, "phase", phase, "cause", store.RootReactionPersistenceCause(err))
			return true
		}
		var progress store.OutboundPayload
		if json.Unmarshal(latest.Payload, &progress) == nil &&
			(p.ExecutionTaskID == "" || progress.ExecutionTaskID == "" || p.ExecutionTaskID == progress.ExecutionTaskID) {
			history := progress.IntakeCard
			if history == nil {
				history = progress.ArchivedExecutionCard
			}
			if history != nil {
				// Hydration fills only what is missing (issue #288): Groups,
				// Workers and legacy history on final cards — history already
				// present on the final snapshot is never overwritten.
				if len(card.Timeline) == 0 {
					card.Timeline = history.Timeline
				}
				if len(card.ExecutionSteps) == 0 {
					card.ExecutionSteps = history.ExecutionSteps
					card.OmittedSteps = history.OmittedSteps
				}
				if len(card.Groups) == 0 {
					card.Groups = history.Groups
				}
				if len(card.Workers) == 0 {
					card.Workers = history.Workers
				}
				if p.ExecutionTaskID == progress.ExecutionTaskID {
					bridge.FillExecutionUsage(card, history)
				}
				content.Timeline = cardTimeline(card)
				content.Summary = cardSummaryLines(card)
				content.Execution = hasExecutionCardContent(card)
				if content.Execution {
					content.Result = safeExecutionCardText(p.Text)
				}
			}
		}
	}
	// The text-bearing fallback is built from the same sanitized sections
	// the card carries, before the claim, so the superseded conversion can
	// persist it inside the claim transaction and the definite-rejection
	// conversion inside its own.
	fallback := ""
	if cardPatchTextBearing(card, p) || (mergedFallback && root != "") {
		fallback = cardFallbackText(card, p.Text, len(p.MentionOpenIDs))
		if mergedFallback && fallback == content.Result {
			fallback = ""
		}
	}
	if !store.CardPatchRootEligible(anchor, root, execution, item.IssueKey) ||
		anchor.MessageID == "" || anchor.Bot != item.Bot || anchor.ChatID != item.ChatID {
		if cardPatchTextBearing(card, p) {
			p.Text = fallback
			return false
		}
		if card.Phase == "intake:close" {
			var original store.OutboundPayload
			if json.Unmarshal(anchor.Payload, &original) != nil || !original.IntakeCreateSkipped {
				a.logger().Warn("remote Intake card closure unconfirmed",
					"key", item.Key, "phase", card.Phase, "cause", "no eligible anchor delivery receipt")
			}
		}
		// Issue #417 review F3: a closure/wait update of a definitively
		// refused anchor must not vanish with the silent completion — the
		// later terminal state surfaces once at the topic bottom under its
		// own durable identity. The helper decides fold, supersede or stage
		// and owns the row's completion; false keeps today's silent contract
		// (no refusal proof, foreign task, ordinary progress rows).
		if execution && item.Key != card.Anchor && (card.Finished || card.WaitingForInput) {
			if a.resolveStrandedExecutionClosure(ctx, item, anchor, card, p, completeEmpty) {
				return true
			}
		}
		completeEmpty()
		return true
	}
	if execution {
		newer, err := a.Store.HasNewerExecutionCardUpdate(ctx, item, anchor, root)
		if err != nil {
			a.logger().Warn("execution card coalescing lookup failed; kept pending",
				"key", item.Key, "phase", card.Phase, "cause", store.RootReactionPersistenceCause(err))
			return true
		}
		if newer {
			completeEmpty()
			return true
		}
		// Issue #417: the below-card race (a visible message arriving after
		// enqueue) is decided inside the durable first-claim transaction —
		// see BeginExecutionCardPatch — so auth and gate work cannot open a
		// window above newer conversation. Merged and final rows keep their
		// visibility there; already claimed or parked rows park as before.
	}
	// Every progress-card update — execution-card phase rows and ordinary
	// Intake rows alike — goes through the one strict gated PATCH path: the
	// durable claim runs inside the client's beforeDispatch gate and every
	// uncertain outcome parks the row instead of ever replaying a write.
	return a.deliverCardPatch(ctx, item, client, card, p, content, anchor.MessageID,
		func(messageID string) { complete(messageID, "", 0) }, phrases, fallback)
}

// resolveStrandedExecutionClosure resolves one eligible closure/wait update
// row whose anchor create was definitively refused (issue #417 review F3):
// the anchor is dead (sent without a receipt), so the row can never PATCH a
// card and the plain silent completion made the later terminal state
// invisible. Proof of the refused chain is the anchor's durable refusal
// fallback row (execution-fallback:<anchor>) carrying the archived snapshot
// — never a missing message id alone — and a row naming a different task or
// pointing at another effective recipient/topic than the proof never folds
// or stages (the no-anchor-eligibility branch also runs on wrong-topic
// anchors). The decision, in order:
//
//  1. Wait: while the same-scope initial fallback row is still pending —
//     attempted or not — the closure row stays pending and decides nothing:
//     a pending fallback is not proof of delivery, its payload can still
//     change (the first-dispatch refresh), and its send may still be in
//     flight. Outbox dispatch retries the lower-id initial first on every
//     poll, so the wait is bounded by its own retry deadline (park).
//  2. Fold: once the initial fallback resolved durably (a sent receipt or
//     a parked disposition), its payload text is final. If it already
//     equals the fold-render of THIS closure (the first-dispatch refresh
//     folded it as its newest source), the state is visible in that sent
//     text — or recoverable in the parked terminal record — exactly once;
//     the row completes silently. A parked payload carrying only the older
//     state does not swallow the closure: it stages instead.
//  3. Supersede: a newer eligible closure row of the same anchor/task
//     exists — the older closure stays silent so an outdated status never
//     lands below the later one; the newer row carries the state.
//  4. Stage: convert the row durably (PrepareExecutionClosureTextFallback)
//     so the closure appears once at the bottom under its own stable
//     identity, atomically with the undeliverable row's disposition, and
//     only after the initial text resolved — the terminal can never be
//     sent first with the older queued text landing below it on a later
//     retry. The initial sent text row is never rewritten, the frozen card
//     is never PATCHed, and a failed conversion leaves the closure row
//     pending for a deterministic insert-or-hit retry — never replayed,
//     never permanently swallowed.
//
// Every read is a bounded point read or update-span walk; no new Feishu
// phase and no scheduling read is introduced. The helper returns whether it
// took ownership of the row's completion; false falls back to the ordinary
// silent completion (no proof, foreign task or topic, ordinary progress
// rows).
func (a *App) resolveStrandedExecutionClosure(ctx context.Context, item store.Outbox, anchor store.Outbox, card *store.IntakeCard, p *store.OutboundPayload, completeEmpty func()) bool {
	phase := cardDeliveryPhase(card, item.Key)
	fallback, err := a.Store.OutboxItem(ctx, store.ExecutionFallbackKeyPrefix+card.Anchor)
	if errors.Is(err, store.ErrNotFound) {
		return false // no durable refusal proof: keep the silent contract
	}
	if err != nil {
		if ctx.Err() == nil {
			a.logger().Warn("execution closure proof read failed; row stays pending",
				"key", item.Key, "phase", phase, "persist_cause", store.RootReactionPersistenceCause(err))
		}
		return true
	}
	var fb store.OutboundPayload
	if json.Unmarshal(fallback.Payload, &fb) != nil || fb.ArchivedExecutionCard == nil ||
		fb.ArchivedExecutionCard.Anchor != card.Anchor {
		return false
	}
	if p.ExecutionTaskID != "" && fb.ExecutionTaskID != "" && p.ExecutionTaskID != fb.ExecutionTaskID {
		return false // foreign task on a refused anchor: never fold or stage
	}
	// Effective recipient/topic scope: the derived bottom text must land on
	// the topic the refused chain lived on. The sender's topic rule applies
	// to both rows (PendingOutbox already filled the binding's blank raw
	// root); blank legacy bot/chat columns stay compatible.
	closureRoot := p.ReplyTo
	if closureRoot == "" {
		closureRoot = item.RootMessageID
	}
	proofRoot := fb.ReplyTo
	if proofRoot == "" {
		proofRoot = fallback.RootMessageID
	}
	if closureRoot == "" || closureRoot != proofRoot ||
		(fallback.Bot != "" && item.Bot != "" && fallback.Bot != item.Bot) ||
		(fallback.ChatID != "" && item.ChatID != "" && fallback.ChatID != item.ChatID) {
		return false // foreign topic or recipient: keep the silent contract
	}
	if fallback.Status == store.OutboxPending {
		// A pending initial fallback — attempted or not — is not proof of
		// delivery and its payload can still change: decide nothing yet, the
		// lower-id initial retries first on every poll.
		return true
	}
	// The initial fallback resolved durably (sent receipt or parked
	// disposition): its payload text is final. Fold-render exactly what the
	// first-dispatch refresh would have persisted had it folded this closure
	// as its newest source; equality proves the state is already visible in
	// that sent text, or recoverable in the parked terminal record, once —
	// with no new metadata and regardless of restarts or older rows.
	closure := item
	if foldText := executionCreateFallbackText(fb.ArchivedExecutionCard, &fb, &closure, true); foldText == fb.Text {
		completeEmpty()
		return true
	}
	// Issue #417 review F5: qualifying newer-round evidence — a confirmed
	// card receipt, or a definitively refused create whose matched durable
	// refusal fallback took responsibility for the newer state — supersedes
	// the stranded wait/closure and keeps the silent completion: the derived
	// row could only land below that receipt or replacement text. A merely
	// pending round, or a round resolved without any visible or recoverable
	// replacement (sent-empty plain progress, parked), never erases the
	// still-current wait here: the closure stages durably and the dispatch
	// boundary re-decides on the then-current evidence. Heartbeat or
	// checkpoint activity never qualifies as a round.
	firstAnchor, _, _ := strings.Cut(card.Anchor, "/resume/")
	// The cursor is the closure's own round create row id, not the closure
	// row's id: a newer round can be enqueued before the closure row (the
	// SSE event order) and must still supersede it (issue #417 review F5).
	_, roundErr := a.Store.NewerExecutionRoundEvidence(ctx, firstAnchor, p.ExecutionTaskID, anchor.ID, item, closureRoot)
	if roundErr != nil && !errors.Is(roundErr, store.ErrNotFound) {
		if ctx.Err() == nil {
			a.logger().Warn("execution closure cross-round fence read failed; row stays pending",
				"key", item.Key, "phase", phase, "persist_cause", store.RootReactionPersistenceCause(roundErr))
		}
		return true
	}
	if roundErr == nil {
		completeEmpty() // the newer round's receipt or replacement orders above anything this row could stage
		return true
	}
	newer, err := a.Store.NewerExecutionClosureExists(ctx, item, card.Anchor, p.ExecutionTaskID)
	if err != nil {
		if ctx.Err() == nil {
			a.logger().Warn("execution closure supersession read failed; row stays pending",
				"key", item.Key, "phase", phase, "persist_cause", store.RootReactionPersistenceCause(err))
		}
		return true
	}
	if newer {
		completeEmpty() // the newer closure row carries the state
		return true
	}
	text := executionCreateFallbackText(card, p, nil, false)
	if err := a.Store.PrepareExecutionClosureTextFallback(ctx, item.Key, text); err != nil {
		if ctx.Err() == nil {
			a.logger().Warn("execution closure bottom text not staged; row stays pending",
				"key", item.Key, "phase", phase, "persist_cause", store.RootReactionPersistenceCause(err))
		}
		return true
	}
	if ctx.Err() == nil {
		a.logger().Info("refused-anchor closure staged as durable bottom text",
			"key", item.Key, "phase", phase)
	}
	// The conversion completed the row (idempotent re-completion is a no-op).
	completeEmpty()
	return true
}

// cardPatchTextBearing reports whether an ordinary final snapshot must keep
// its durable text when the card write can no longer happen: the exact
// fallback precondition shared by the definite-rejection and superseded
// paths (a finished, non-CardOnly card carrying non-empty text).
func cardPatchTextBearing(card *store.IntakeCard, p *store.OutboundPayload) bool {
	return card.Finished && !card.CardOnly && p.Text != ""
}

// cardPatchPhrases carries the operation prefix ("execution card" or
// "intake card") from which the shared gated card-PATCH helper builds its
// diagnostic messages: execution rows keep their established strings,
// ordinary Intake rows log the correct operation.
type cardPatchPhrases struct{ op string }

// cardPatchWording returns the wording for an execution-card row (true) or
// an ordinary Intake progress row (false).
func cardPatchWording(execution bool) cardPatchPhrases {
	if execution {
		return cardPatchPhrases{op: "execution card"}
	}
	return cardPatchPhrases{op: "intake card"}
}

func (ph cardPatchPhrases) parked() string { return ph.op + " parked for human verification" }

func (ph cardPatchPhrases) blocked() string {
	return ph.op + " patch blocked before dispatch; kept pending"
}

func (ph cardPatchPhrases) rejected() string { return ph.op + " patch rejected" }

func (ph cardPatchPhrases) parkFailed() string {
	return ph.op + " park failed; claimed row stays pending for a local park"
}

func (ph cardPatchPhrases) claimFailed() string { return ph.op + " patch claim failed" }

// errCardPatchClaimBlocked blocks the HTTP PATCH when the durable claim
// finds the row already journaled for the same target: the earlier
// claimant's dispatch outcome is unknown, so this attempt must not write.
var errCardPatchClaimBlocked = errors.New("card patch already claimed for this target")

// deliverCardPatch delivers one progress-card update row (execution-card
// phase rows and ordinary Intake rows alike) through the durable
// single-write PATCH contract and reports whether the item is handled (true)
// or the ordinary final text send should proceed (false). The claim
// (BeginExecutionCardPatch) runs inside the client's beforeDispatch gate,
// immediately before the one HTTP PATCH: nothing is journaled for a write
// that never reaches the wire, and a CAS miss returns a sentinel that blocks
// the request. The checkpoint transaction is also authoritative for
// supersession: a first claim can be refused (ErrOutboxSuperseded) based on
// delivery evidence for the same target or local Intake finalization. A
// recovery closure can also defer to an unclaimed Intake final. These are
// distinct from "already claimed" and from storage errors. A superseded
// text-bearing final leaves the transaction converted to ordinary text. The
// text-bearing conversions persist the exact prebuilt fallback text
// (final text plus the card's sanitized sections) so the ordinary send now
// and on every retry delivers that identical text. An acknowledged PATCH
// completes with the anchor receipt; a definite Feishu refusal (wrapped
// ErrIntakeCardRejected) is logged with its bounded status and Feishu code
// and keeps the prior fallback rules — the durable text conversion
// (PrepareCardPatchTextFallback) runs BEFORE the fallback text may be sent,
// and until it persists the journaled marker still blocks any PATCH and no
// text goes out; every uncertain outcome after a successful claim (torn
// connection, cancellation after dispatch, 5xx, unparseable response) parks
// the row against its journaled target for local human verification — never
// replayed, never read back, never replaced by fallback text, never given a
// fabricated receipt. A pre-dispatch failure (auth, cancellation before the
// gate, claim store error) sends nothing and leaves the row unclaimed and
// pending so a later poll can attempt its first PATCH. The claim store
// error is converted to the shared typed bounded persistence category
// before the transport wraps it, so no raw driver SQL, trigger text, path
// or injected content can reach a log line through the wrapped cause.
func (a *App) deliverCardPatch(ctx context.Context, item store.Outbox, client *feishu.Client, card *store.IntakeCard, p *store.OutboundPayload, content feishu.IntakeCardContent, messageID string, complete func(string), phrases cardPatchPhrases, fallback string) bool {
	durableFallback := store.CardPatchFallback{Text: fallback}
	if fallback != "" && (strings.HasPrefix(card.Anchor, executionCardAnchorPrefix) || len(card.RunUsage) != 0) {
		durableFallback.History = card
	}
	textBearing := cardPatchTextBearing(card, p)
	completeEmpty := func() { complete("") }
	var supersededFallback store.CardPatchFallback
	if textBearing {
		supersededFallback = durableFallback
	}
	claimed := false
	phase := cardDeliveryPhase(card, item.Key)
	sendCtx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	err := client.PatchExecutionCard(sendCtx, messageID, content, func(dispatchCtx context.Context) error {
		first, err := a.Store.BeginExecutionCardPatch(dispatchCtx, item.Key, messageID, supersededFallback)
		if err != nil {
			if errors.Is(err, store.ErrOutboxSuperseded) || errors.Is(err, store.ErrIntakeClosureDeferred) ||
				errors.Is(err, store.ErrExecutionHeartbeatDeferred) {
				return err
			}
			// The raw store error can embed driver SQL, trigger messages,
			// table or file names and arbitrary injected content: convert
			// it to the typed bounded category here, before the transport
			// wraps the cause and every later logger renders it verbatim.
			return fmt.Errorf("%s: %s", phrases.claimFailed(),
				store.RootReactionPersistenceCause(err))
		}
		if !first {
			return errCardPatchClaimBlocked
		}
		claimed = true
		return nil
	})
	switch {
	case err == nil:
		complete(messageID)
	case errors.Is(err, store.ErrExecutionHeartbeatDeferred):
		return true
	case errors.Is(err, feishu.ErrIntakeCardRejected):
		// Feishu definitively processed and refused the write. Eligible
		// merged CardOnly rows carry pre-rendered text for this branch.
		// The typed cause carries the bounded status and Feishu code.
		warning := phrases.rejected()
		if card.Phase == "intake:close" {
			warning = "remote Intake card closure unconfirmed after PATCH rejection"
		}
		a.logger().Warn(warning, "key", item.Key, "phase", phase, "error", err)
		if claimed && (textBearing || (card.CardOnly && fallback != "")) {
			// Convert the claimed row to an ordinary text row BEFORE the
			// fallback send: the row key (the stable Feishu client UUID) and
			// recipient survive byte-exact, so the send stays idempotent.
			// The exact rendered fallback is persisted in that transaction
			// and sent below, so now and on every retry the identical text
			// goes out. Until the conversion persists, the journaled marker
			// still blocks every future PATCH and no text may be sent — the
			// next poll parks the row locally before any Feishu call.
			if ferr := a.Store.PrepareCardPatchTextFallback(ctx, item.Key, messageID, durableFallback); ferr != nil {
				if ctx.Err() == nil {
					a.logger().Warn("card patch text fallback not prepared; claimed row stays pending",
						"key", item.Key, "phase", phase, "cause", err.Error(),
						"persist_cause", store.RootReactionPersistenceCause(ferr))
				}
				return true
			}
			p.Text = fallback
			p.ArchivedExecutionCard = durableFallback.History
			return false
		}
		completeEmpty()
	case errors.Is(err, store.ErrIntakeClosureDeferred):
		// The other final gets its first attempt before this recovery row.
		// Keep the recovery available if that attempt definitively fails.
		return true
	case errors.Is(err, store.ErrOutboxSuperseded):
		// The checkpoint refused the first claim before any reservation or
		// request; the transaction already resolved the durable state (a
		// text-bearing final left it converted to ordinary text).
		if textBearing {
			// Ordinary stale finals keep the durable text fallback — the
			// exact rendered fallback already persisted by the claim
			// transaction: the ordinary send proceeds below with the row's
			// stable idempotency UUID, and later retries never re-enter the
			// PATCH/claim path.
			if ctx.Err() == nil {
				a.logger().Warn("stale card patch superseded; keeping durable text fallback",
					"key", item.Key, "phase", phase, "cause", err.Error())
			}
			p.Text = fallback
			p.ArchivedExecutionCard = durableFallback.History
			return false
		}
		// Stale progress (and card-only finals): mark locally done without
		// a fabricated receipt. A persistence failure leaves it pending
		// with its durable supersession evidence.
		if cerr := a.Store.CompleteOutbox(ctx, item.Key, ""); cerr != nil && ctx.Err() == nil {
			a.logger().Warn("complete superseded card patch failed; row stays pending",
				"key", item.Key, "phase", phase, "cause", err.Error(),
				"persist_cause", store.RootReactionPersistenceCause(cerr))
			return true
		}
		if ctx.Err() == nil {
			a.logger().Warn("stale card patch superseded; resolved locally without a receipt",
				"key", item.Key, "phase", phase, "cause", err.Error())
		}
		return true
	case errors.Is(err, errCardPatchClaimBlocked):
		// This attempt sent nothing, but the earlier claimant may already
		// have dispatched: the row is ambiguous, so park it like any other
		// claimed row.
		a.parkCardPatch(item, messageID, phase, err.Error(), phrases)
	case claimed:
		// Dispatched but not acknowledged: the write may have landed (a
		// cancellation after dispatch obscures the receipt too). Park for
		// human verification.
		a.parkCardPatch(item, messageID, phase, err.Error(), phrases)
	default:
		// Failed before any dispatch (auth, cancellation, claim store
		// error): nothing was sent and the row stayed unclaimed and
		// pending, so a later poll can attempt its first PATCH.
		if ctx.Err() == nil {
			a.logger().Warn(phrases.blocked(),
				"key", item.Key, "phase", phase, "error", err)
		}
	}
	return true
}

// parkCardPatch parks a claimed progress-card row against its journaled
// target for local human verification, on a short detached context (the
// shared persistence window of persistRootReactionOutcome) so an app
// shutdown cannot lose the park. The store re-verifies the stored target in
// the parking transaction itself. A qualifying preflight notice row parks
// and stages its plain-text recovery in that one transaction
// (ParkPreflightNoticeWithRecovery); every other row parks exactly as
// before (ParkExecutionCardPatch). If the park cannot persist, the marker
// still blocks every future PATCH and the next poll or restart parks the
// row locally before any Feishu call. A failed park keeps the remote
// failure cause alongside the typed bounded persist category; neither ever
// echoes raw driver or trigger text.
func (a *App) parkCardPatch(item store.Outbox, target, phase, cause string, phrases cardPatchPhrases) {
	preflight := store.IsPreflightNoticeKey(item.Key)
	if phase == "" && preflight {
		phase = "preflight:card-patch"
	}
	err := a.persistRootReactionOutcome(func(ctx context.Context) error {
		if preflight {
			return a.Store.ParkPreflightNoticeWithRecovery(ctx, item.Key, target)
		}
		return a.Store.ParkExecutionCardPatch(ctx, item.Key, target)
	})
	log := a.logger()
	if err != nil {
		log.Warn(phrases.parkFailed(),
			"key", item.Key, "phase", phase, "message", target, "cause", cause,
			"persist_cause", store.RootReactionPersistenceCause(err))
		return
	}
	log.Warn(phrases.parked(),
		"key", item.Key, "phase", phase, "message", target, "cause", cause)
}

// executionCreateFallbackText renders the durable plain-text status a
// refused execution-card create must keep visible: the newest applicable
// lifecycle state of the refused chain plus, only on explicit reply
// evidence, the accepted reply's acknowledgement — followed by the card's
// sanitized sections through the same renderer the covered-card fallbacks
// use. The SOURCE is selected first (the newest lifecycle snapshot queued
// for the same anchor/task — a pending update alone is no delivery proof,
// but its daemon-observed state is the only chance to make it visible once
// the anchor is dead — else the refused row's own snapshot), and the
// wording is then derived from the source phase on every path: final,
// active or queued. The reply acknowledgement requires explicit evidence
// (the refused row or the folded snapshot marked ReplyCard), so a final
// without an accepted reply never claims one and no active or final state
// ever presents a stale "requeued". The text stays inside the ordinary
// outgoing budget so the derived send never clips.
func executionCreateFallbackText(card *store.IntakeCard, p *store.OutboundPayload, latest *store.Outbox, hasLatest bool) string {
	source := card
	text := p.Text
	if hasLatest && latest != nil {
		var snapshot store.OutboundPayload
		if err := json.Unmarshal(latest.Payload, &snapshot); err == nil && snapshot.IntakeCard != nil {
			source = snapshot.IntakeCard
			text = snapshot.Text
		}
	}
	// Explicit reply evidence: the refused row carried the accepted reply
	// (its ordinary acknowledgement was suppressed), or the folded snapshot
	// marks one. A final clearing the marker keeps only its own status.
	replyEvidence := card.ReplyCard || source.ReplyCard
	var intro string
	switch {
	case source.Finished || source.WaitingForInput:
		if replyEvidence {
			intro = "已收到你的答复。"
		}
	case executionFallbackActive(source.Phase):
		if replyEvidence {
			intro = "已收到你的答复，任务继续执行中。"
		} else {
			intro = "任务继续执行中。"
		}
	default:
		if replyEvidence {
			intro = "已收到你的答复，任务已重新排队，继续处理。"
		} else {
			intro = "以下为当前任务进展。"
		}
	}
	final := text
	switch {
	case strings.TrimSpace(final) == "":
		final = intro
		if final == "" {
			final = "以下为当前任务进展。"
		}
	case intro != "":
		final = intro + "\n" + final
	}
	return cardFallbackText(source, final, len(p.MentionOpenIDs))
}

// fenceExecutionFallbackBelowNewerRound is the dispatch-boundary half of
// the cross-round fence (issue #417 review F5): a staged refusal fallback —
// a refused create's initial text or a stranded closure's derived bottom
// text — must never be SENT once a newer resumed round of the same
// conversation has already resolved above it with qualifying evidence: a
// confirmed card receipt, or a definitively refused create whose matched
// durable refusal fallback took responsibility for the newer state. It
// runs before the first send and before every retry of a pending row,
// decides on durable row evidence only, and never rewrites the payload or
// UUID; a fenced row completes without a receipt — an unproven round send
// never counts as delivered, so a merely pending (including parked
// pending) round, or a round resolved without any visible or recoverable
// replacement (sent-empty plain progress), keeps the staged text eligible:
// id order still lands it above a pending round's own dispatch, and an
// empty round left nothing above to misorder against. The cursor is the
// text's own round create row id, not the deciding row's id: rounds
// enqueued between the stage decision and the derived row's insert (the
// SSE race), or rows staged by an older binary, still fence. Every fence
// read failure — anchor probe, evidence walk, completion — keeps the row
// pending UNSENT with a bounded redacted cause; the check guards this very
// send, so an undecided fence never releases it. True means the caller
// must not send: the row was completed, or a persistence failure left it
// pending for the next poll's deterministic re-fence.
func (a *App) fenceExecutionFallbackBelowNewerRound(ctx context.Context, item store.Outbox, p *store.OutboundPayload) bool {
	const phase = "execution:fallback-text"
	arch := p.ArchivedExecutionCard
	if arch == nil || !strings.HasPrefix(arch.Anchor, executionCardAnchorPrefix) {
		return false // no scopeable anchor: never coalesce on a guess
	}
	// The cursor is the text's own round create row id, not the deciding
	// row's id: rounds enqueued between the stage decision and the derived
	// row's insert (the SSE race), or rows staged by an older binary, still
	// fence (issue #417 review F5).
	roundAnchor, err := a.Store.OutboxItem(ctx, arch.Anchor)
	if err != nil {
		if ctx.Err() == nil {
			a.logger().Warn("execution fallback cross-round fence read failed; row stays pending unsent",
				"key", item.Key, "phase", phase,
				"persist_cause", store.RootReactionPersistenceCause(err))
		}
		return true
	}
	firstAnchor, _, _ := strings.Cut(arch.Anchor, "/resume/")
	root := p.ReplyTo
	if root == "" {
		root = item.RootMessageID
	}
	round, err := a.Store.NewerExecutionRoundEvidence(ctx, firstAnchor, p.ExecutionTaskID, roundAnchor.ID, item, root)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		if ctx.Err() == nil {
			a.logger().Warn("execution fallback cross-round fence read failed; row stays pending unsent",
				"key", item.Key, "phase", phase,
				"persist_cause", store.RootReactionPersistenceCause(err))
		}
		return true
	}
	if err != nil {
		return false // no qualifying newer round: the staged text still orders first or lands on an empty topic
	}
	if cerr := a.Store.CompleteOutbox(ctx, item.Key, ""); cerr != nil && ctx.Err() == nil {
		a.logger().Warn("execution fallback cross-round fence completion failed; row stays pending unsent",
			"key", item.Key, "phase", "execution:fallback-text",
			"persist_cause", store.RootReactionPersistenceCause(cerr))
		return true
	}
	if ctx.Err() == nil {
		a.logger().Info("execution fallback resolved without sending; a newer round orders above it",
			"key", item.Key, "phase", phase, "round", round.Key)
	}
	return true
}

// refreshExecutionFallbackBeforeFirstDispatch re-renders one staged
// refusal fallback's text from the newest applicable lifecycle snapshot and
// persists it before the initial send. Best-effort: a scope-read failure, a
// persistence failure, or a lost consistency race (a newer update row
// appeared between read and verify — retried once against the new newest
// row) sends the staged text unchanged. Identical re-renders skip the
// write. p is updated in place so this dispatch and every later retry of
// the same attempt carry the folded text.
func (a *App) refreshExecutionFallbackBeforeFirstDispatch(ctx context.Context, key string, p *store.OutboundPayload) {
	anchor := ""
	if p.ArchivedExecutionCard != nil {
		anchor = p.ArchivedExecutionCard.Anchor
	}
	if anchor == "" {
		return
	}
	read := func() (store.Outbox, error) {
		return a.Store.NewestExecutionAnchorUpdate(ctx, anchor, p.ExecutionTaskID, 0)
	}
	latest, err := read()
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) && ctx.Err() == nil {
			a.logger().Warn("execution fallback re-render read failed; sending staged text",
				"key", key, "phase", "execution:fallback-text",
				"persist_cause", store.RootReactionPersistenceCause(err))
		}
		// No applicable lifecycle row exists (the conversion itself had none
		// to fold — update rows of the anchor always carry a higher id): the
		// staged text already renders the newest applicable state, so reusing
		// it unchanged never feeds rendered text back through the renderer
		// (issue #417 review F4).
		return
	}
	latestKey := ""
	if err == nil {
		latestKey = latest.Key
	}
	text := executionCreateFallbackText(p.ArchivedExecutionCard, p, &latest, err == nil)
	if text == p.Text {
		return // the staged text already carries the newest state
	}
	for attempt := 0; attempt < 2; attempt++ {
		ferr := a.Store.RefreshExecutionFallbackText(ctx, key, latestKey, text)
		if ferr == nil {
			p.Text = text
			if ctx.Err() == nil {
				a.logger().Info("execution fallback re-rendered before first dispatch",
					"key", key, "phase", "execution:fallback-text")
			}
			return
		}
		if errors.Is(ferr, store.ErrConflict) && attempt == 0 {
			// A newer lifecycle row appeared since the read: re-read once
			// so this dispatch folds it instead of the staged claim.
			latest, err = read()
			if err != nil {
				break
			}
			latestKey = ""
			if err == nil {
				latestKey = latest.Key
			}
			text = executionCreateFallbackText(p.ArchivedExecutionCard, p, &latest, err == nil)
			if text == p.Text {
				return
			}
			continue
		}
		if ctx.Err() == nil {
			a.logger().Warn("execution fallback re-render refused; sending staged text",
				"key", key, "phase", "execution:fallback-text",
				"persist_cause", store.RootReactionPersistenceCause(ferr))
		}
		return
	}
	if ctx.Err() == nil {
		a.logger().Warn("execution fallback re-render lost twice; sending staged text",
			"key", key, "phase", "execution:fallback-text")
	}
}

// executionFallbackActive reports whether the refused chain's newest
// snapshot claims an active phase, so the fallback never presents a stale
// "requeued" status for work that already moved on.
func executionFallbackActive(phase string) bool {
	switch phase {
	case "running", "reviewing", "merging":
		return true
	}
	return false
}

func cardWorkerSummary(card *store.IntakeCard) []string {
	if len(card.Workers) == 0 {
		return nil
	}
	var running, finished, failed int
	for _, worker := range card.Workers {
		switch worker.Status {
		case "running":
			running++
		case "done", "completed", "succeeded":
			finished++
		default:
			failed++
		}
	}
	lines := []string{fmt.Sprintf("本轮已派发 %d 个 Worker · 执行中 %d · 已完成 %d · 未完成 %d",
		len(card.Workers), running, finished, failed)}
	start := max(0, len(card.Workers)-12)
	if start > 0 {
		lines = append(lines, fmt.Sprintf("另外 %d 个 Worker 已在本轮派发", start))
	}
	for _, worker := range card.Workers[start:] {
		var status string
		switch worker.Status {
		case "running":
			status = bridge.SanitizeSummary(safeExecutionCardText(worker.Activity), 180)
			if status == "" {
				status = "已派发"
			}
		case "done", "completed", "succeeded":
			status = "已完成"
		default:
			status = "未完成"
		}
		if worker.Status != "running" && worker.Activity != "" {
			// Legacy persisted rows predate the bridge-side redaction, so the
			// rendered failure cause is filtered defensively here too.
			status += " · " + bridge.SanitizeSummary(safeExecutionCardText(worker.Activity), 120)
		}
		if runes := []rune(status); len(runes) > 180 {
			status = string(runes[:179]) + "…"
		}
		title := bridge.SanitizeSummary(safeExecutionCardText(withExecutionRoleIcon(worker.Title)), cardGroupTitleCap)
		// Issue #440: every displayed Worker row carries its name, the
		// actually observed start (Beijing time), its status or latest
		// action, and its actual model with separate in/out counters.
		// Unknown values stay "—"; unknown usage never renders as 0.
		segments := []string{title, executionWorkerStart(card, worker), status}
		if usage := bridge.ExecutionUsageSuffix(card, "worker", worker.ActorID, worker.RunID); usage != "" {
			segments = append(segments, usage)
		} else {
			segments = append(segments, "—")
		}
		lines = append(lines, strings.Join(segments, " · "))
	}
	return lines
}

// executionWorkerStart renders the Worker's actually observed start (issue
// #440). Only a real frame timestamp held by the run ledger (issue #397)
// qualifies — receipt times and render times are never guessed. The
// worker's actor-matched ledger entry wins over an exact-run duplicate, so
// a reconciled actor never inherits another entry's start; a worker
// observed queued without any observed start shows 未开始, and a start that
// was never observed (mid-flight recovery, evicted ledger entry) stays
// unknown.
func executionWorkerStart(card *store.IntakeCard, worker store.ExecutionWorker) string {
	var byActor, byRun *store.ExecutionRun
	for i := range card.ActiveRuns {
		run := &card.ActiveRuns[i]
		if run.Role != "worker" {
			continue
		}
		if worker.ActorID != "" && run.ActorID == worker.ActorID {
			byActor = run
		} else if worker.RunID != 0 && run.RunID == worker.RunID {
			byRun = run
		}
	}
	latest := byActor
	if latest == nil {
		latest = byRun
	}
	if latest != nil && !latest.StartedAt.IsZero() {
		return executionTime(latest.StartedAt) + " 开始"
	}
	if worker.Status == "running" && (worker.Activity == "" || worker.Activity == "已派发") {
		return "未开始"
	}
	return "—"
}

// cardSummaryLines renders the card's summary: the per-round Worker counts
// plus one bounded line per displayed Worker (issue #440). The standalone
// active-run summary of issue #397 no longer renders; the persisted run
// ledger stays the Worker start/usage evidence instead.
func cardSummaryLines(card *store.IntakeCard) []string {
	lines := cardWorkerSummary(card)
	if card.WaitSummary != "" {
		// Issue #455: the parked external-wait line leads the card body; the
		// worker summary (if any) follows it. The payload text is bridge-
		// generated, but rendered failure causes are filtered defensively
		// like every other execution surface.
		lines = append([]string{safeExecutionCardText(card.WaitSummary)}, lines...)
	}
	return lines
}

var executionCardZone = time.FixedZone("Asia/Shanghai", 8*60*60)

func executionTime(at time.Time) string {
	return at.In(executionCardZone).Format("15:04:05")
}

func withExecutionRoleIcon(line string) string {
	const dispatched = "已派发 "
	prefix, name := "", line
	if rest, ok := strings.CutPrefix(line, dispatched); ok {
		prefix, name = dispatched, rest
	}
	role, _, _ := strings.Cut(name, " ")
	role, _, _ = strings.Cut(role, "（")
	switch role {
	case "Lead":
		return prefix + "🧑‍✈️ " + name
	case "Worker":
		// Legacy persisted "Worker #<id>…" titles/lines lose the misleading
		// global run id here; current 🛠️-prefixed text passes through.
		return prefix + bridge.DisplayWorkerTitle(name)
	case "Review":
		return prefix + "🔍 " + name
	default:
		return line
	}
}

func hasExecutionCardContent(card *store.IntakeCard) bool {
	return strings.HasPrefix(card.Anchor, executionCardAnchorPrefix) || card.WaitSummary != "" ||
		len(card.Workers) != 0 || len(card.ExecutionSteps) != 0 || len(card.Groups) != 0
}

var privateExecutionPayload = regexp.MustCompile(`(?is)(^|[·：]\s*|\n)(?:bash\s+|运行命令\s*·\s*|(?:\S*/)?cv-worker\s+send\s+|向 Worker 发送指令\s*·\s*).+`)

// The generated usage separator is a standalone slash between two counters.
var executionUsageSeparator = regexp.MustCompile(`(入 [0-9.]+[KMB]?) / (出 [0-9.]+[KMB]?)`)
var protectedExecutionUsageSeparator = regexp.MustCompile(`(入 [0-9.]+[KMB]?) ／ (出 [0-9.]+[KMB]?)`)

// Legacy snapshots can contain raw command bodies, including multiline instructions.
func safeExecutionCardText(text string) string {
	const hiddenPayload = "${1}[REDACTED]"
	// Match command prefixes before a path can hide the executable name.
	text = privateExecutionPayload.ReplaceAllString(text, hiddenPayload)
	// Mask complete paths while their quotes are still intact. A credential
	// rule can consume the opening quote of a path in a legacy key value.
	text = executionUsageSeparator.ReplaceAllString(text, "$1 ／ $2")
	text = bridge.RedactExecutionPaths(text)
	safe := bridge.RedactCredentials(text)
	if safe != text {
		safe = bridge.RedactExecutionPaths(privateExecutionPayload.ReplaceAllString(safe, hiddenPayload))
	}
	return protectedExecutionUsageSeparator.ReplaceAllString(safe, "$1 / $2")
}

// executionTimelineEntry is one unified 处理过程 entry (issue #440): every
// Lead, Worker, Reviewer and shared phase event renders on one
// chronological line with Beijing time, source role and action. Entries
// without an observed time (legacy persisted lines) keep their stored
// order ahead of timed entries, so legacy snapshots render unchanged.
type executionTimelineEntry struct {
	at, since time.Time
	count     int
	// actor renders the source-role prefix of a per-actor detail event;
	// shared lines carry their role inside the text and leave actor empty.
	actor string
	// identity limits folding to adjacent repeated actions of the same
	// executor: the persisted group identity for detail events, the
	// transport-notice identity for shared notice steps, and the empty
	// identity only for identical consecutive legacy lines.
	identity string
	text     string
}

func cardTimeline(card *store.IntakeCard) []string {
	if !hasExecutionCardContent(card) {
		lines := make([]string, 0, len(card.Timeline))
		for _, line := range card.Timeline {
			lines = append(lines, bridge.RedactCredentials(line))
		}
		return lines
	}
	entries := make([]executionTimelineEntry, 0, len(card.Timeline)+len(card.ExecutionSteps))
	for _, line := range card.Timeline {
		entries = append(entries, executionTimelineEntry{text: line})
	}
	for _, step := range card.ExecutionSteps {
		entries = append(entries, executionTimelineEntry{at: step.At, since: step.Since, count: step.Count,
			identity: executionNoticeIdentity(step.Notice), text: step.Text})
	}
	for _, group := range card.Groups {
		actor := clipCardRunes(safeExecutionCardText(withExecutionRoleIcon(group.Title)), cardGroupTitleCap)
		identity := group.Role + "\x00" + group.ActorID + "\x00" + strconv.FormatInt(group.RunID, 10) + "\x00" + group.Title
		for _, event := range group.Events {
			entries = append(entries, executionTimelineEntry{at: event.At, since: event.Since, count: event.Count,
				actor: actor, identity: identity, text: event.Text})
		}
	}
	// Out-of-order arrivals (late frames, reconciled duplicate groups) still
	// render in event order; equal times keep the stored observation order.
	slices.SortStableFunc(entries, func(a, b executionTimelineEntry) int {
		switch {
		case a.at.IsZero() && b.at.IsZero():
			return 0
		case a.at.IsZero():
			return -1
		case b.at.IsZero():
			return 1
		default:
			return a.at.Compare(b.at)
		}
	})
	// Only adjacent repeated actions of the same executor fold, keeping the
	// established range-and-count form; a cross-role event between them
	// preserves the interleaved order.
	folded := make([]executionTimelineEntry, 0, len(entries))
	for _, entry := range entries {
		if n := len(folded); n > 0 && !entry.at.IsZero() && !folded[n-1].at.IsZero() &&
			!entry.at.Before(folded[n-1].at) && folded[n-1].identity == entry.identity &&
			folded[n-1].text == entry.text {
			last := &folded[n-1]
			if last.since.IsZero() {
				last.since = last.at
			}
			last.at, last.count = entry.at, max(last.count, 1)+max(entry.count, 1)
			continue
		}
		folded = append(folded, entry)
	}
	lines := make([]string, 0, len(folded))
	for _, entry := range folded {
		prefix := ""
		if !entry.at.IsZero() {
			prefix = executionTime(entry.at)
			if entry.count > 1 && !entry.since.IsZero() {
				if first := executionTime(entry.since); first != prefix {
					prefix = first + "–" + prefix
				}
			}
			prefix += " · "
		}
		if entry.actor != "" {
			// A display clip can cut a redaction marker or its enclosing
			// quote. Normalize the already-redacted line before adjoining
			// other history, so a dangling quote never lets a later
			// credential pass swallow the following lines.
			text := safeExecutionCardText(clipCardRunes(safeExecutionCardText(entry.text), cardGroupLineCap))
			if text == "" {
				continue // never render a bare actor without its action
			}
			lines = append(lines, prefix+entry.actor+" · "+text+executionFoldCount(entry.count))
			continue
		}
		text := safeExecutionCardText(withExecutionRoleIcon(entry.text))
		if text == "" {
			continue
		}
		lines = append(lines, prefix+text+executionFoldCount(entry.count))
	}
	// Keep the full card comfortably within Feishu's JSON size guidance,
	// including the Worker summary and JSON escaping. The renderer's exact
	// twice-encoded wire budget (feishu.intakeCardJSON) trims the front of
	// this window under pressure, so this bound only caps the history.
	const historyBytes = 12 * 1024
	var used int
	first := len(lines)
	for oldest := max(0, len(lines)-store.ExecutionHistoryLimit); first > oldest; {
		encoded, _ := json.Marshal(lines[first-1])
		if used+len(encoded)+1 > historyBytes {
			break
		}
		first--
		used += len(encoded) + 1
	}
	if omitted := card.OmittedSteps + first; omitted > 0 {
		return append([]string{fmt.Sprintf("另有 %d 条较早记录", omitted)}, lines[first:]...)
	}
	return lines
}

// executionNoticeIdentity renders the folded identity of a shared notice
// step; ordinary steps share the empty identity, so only their identical
// consecutive text can ever fold.
func executionNoticeIdentity(notice store.ExecutionNotice) string {
	if notice == (store.ExecutionNotice{}) {
		return ""
	}
	return notice.TaskID + "\x00" + notice.ActorID + "\x00" + notice.Role + "\x00" + strconv.FormatInt(notice.RunID, 10)
}

// executionFoldCount renders the fold count suffix; single events stay bare.
func executionFoldCount(count int) string {
	if count > 1 {
		return fmt.Sprintf(" ×%d", count)
	}
	return ""
}

// cardGroupLineCap bounds one unified timeline activity line and
// cardGroupTitleCap one actor prefix at render time (issue #288, #440).
const (
	cardGroupTitleCap = 60
	cardGroupLineCap  = 200
)

// clipCardRunes bounds s to max runes with an ellipsis. Callers redact
// first, so the clip can never expose a secret fragment at the cut.
func clipCardRunes(s string, max int) string {
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max]) + "…"
}

// cardFallbackText builds the durable plain-text fallback for a finished
// text-bearing snapshot from the same sanitized sections the card carries:
// the final text comes first and is never clipped, then the worker summary,
// the grouped per-actor sections and the legacy timeline fill the remaining
// ordinary outgoing text budget. Sections that do not fit are dropped with
// a single ellipsis marker; the text stays inside the transport budget so
// the send never clips again.
func cardFallbackText(card *store.IntakeCard, final string, mentions int) string {
	if !hasExecutionCardContent(card) {
		return bridge.RedactCredentials(final)
	}
	// The fallback must be as safe as the card it replaces: the final text
	// is redacted (never clipped) before it anchors the rendered sections.
	text := safeExecutionCardText(final)
	sections := cardFallbackSections(card)
	if len(sections) == 0 {
		return text
	}
	room := feishu.PlainOutgoingBudget(mentions) - len([]rune(text)) - 2 // separating newlines
	if room <= 0 {
		return text
	}
	used, kept := 0, 0
	for _, line := range sections {
		cost := len([]rune(line)) + 1
		if used+cost > room-1 { // one rune of headroom for the ellipsis
			break
		}
		used += cost
		kept++
	}
	if kept == 0 {
		return text
	}
	joined := text + "\n" + strings.Join(sections[:kept], "\n")
	if kept < len(sections) {
		joined += "\n…"
	}
	// The converted execution row passes through the text redactor on
	// later polls. Persist the same canonical text as that replay path.
	return safeExecutionCardText(joined)
}

// cardFallbackSections collects the card's sanitized sections in render
// order: worker summary rows and the unified 处理过程 timeline (issue #440).
func cardFallbackSections(card *store.IntakeCard) []string {
	lines := cardSummaryLines(card)
	for i := range lines {
		lines[i] = safeExecutionCardText(lines[i])
	}
	return append(lines, cardTimeline(card)...)
}

// deliverReaction performs one reaction-only outbox item against the exact
// ReplyTo message id. Without a concrete target the item is rejected and
// stays pending for inspection; the empty-text send API is never called.
func (a *App) deliverReaction(ctx context.Context, item store.Outbox, client *feishu.Client, p store.OutboundPayload) {
	target := p.ReplyTo
	if target == "" {
		// Prefer the durable root receipt when the payload omitted it.
		target = item.RootMessageID
	}
	if target == "" {
		a.logger().Error("reaction outbox item has no target message id; left pending", "key", item.Key)
		return
	}
	reactCtx, cancel := context.WithTimeout(ctx, sendTimeout)
	err := client.React(reactCtx, target, p.Reaction)
	cancel()
	if err != nil {
		if ctx.Err() == nil {
			a.logger().Error("feishu reaction failed; kept pending", "key", item.Key)
		}
		return
	}
	if err := a.Store.CompleteOutbox(ctx, item.Key, ""); err != nil {
		a.logger().Error("complete reaction outbox failed",
			"key", item.Key, "cause", store.RootReactionPersistenceCause(err))
	}
}

// deliverScan calls the owning daemon node's discovery scan with the item
// key as Idempotency-Key. Only an accepted scan completes the item.
func (a *App) deliverScan(ctx context.Context, item store.Outbox, p store.OutboundPayload) {
	client := a.Routing[lowerRepo(p.ScanRepo)]
	if client == nil {
		a.logger().Error("scan item has no owning daemon node; left pending", "key", item.Key, "repo", p.ScanRepo)
		return
	}
	// Route guard: never wake a daemon for a repo that is no longer routed.
	if _, ok := a.Config.RepoRoute(p.ScanRepo); !ok {
		a.logger().Error("scan item repo has no configured route; left pending", "key", item.Key)
		return
	}
	scanCtx, cancel := context.WithTimeout(ctx, scanTimeout)
	defer cancel()
	if err := client.Scan(scanCtx, p.ScanRepo, item.Key); err != nil {
		if ctx.Err() == nil {
			a.logger().Error("daemon scan failed; kept pending", "key", item.Key)
		}
		return
	}
	if err := a.Store.CompleteOutbox(ctx, item.Key, ""); err != nil {
		a.logger().Error("complete scan outbox failed",
			"key", item.Key, "cause", store.RootReactionPersistenceCause(err))
	}
}
