package connector

// Shared settlement and trigger for issue #958 (wave 2). The one
// per-start delivery summary may fire only when every remaining item of
// the start group reached a real end. The authority is the 工单 itself:
// each unsettled issue is read once per pass over the desk's own Item
// entry — never from a progress tick, which Web conversations never
// produce and whose confirmation depends on channel send success — and a
// confirmed read is persisted before anything is dispatched. The network
// reads happen strictly outside e.mu; the state lock never spans a desk
// call. A summary send failure never rolls back a settlement: the settle
// fact is durable first, and the recovery entry re-dispatches the same
// version for the channel's own slot gating to deduplicate.

import (
	"context"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// settleReadTimeout bounds one settle pass's desk reads: a slow or hung
// desk must never park the settle goroutine forever; the unconfirmed
// facts stay absent and the next trigger retries.
const settleReadTimeout = 30 * time.Second

// evidenceReadTimeout bounds one conditional evidence read: the evidence
// backend may be slow or absent, and its absence never blocks settlement —
// the fact persists without a payload plus an explicit gap, and the next
// trigger may retry the read.
const evidenceReadTimeout = 10 * time.Second

// SetDeliveryEvidenceSource registers the conditional evidence read
// boundary (#958). Optional: without it the settlement persists the
// confirmed 工单 facts alone, with an explicit per-item gap for the
// missing evidence payload. Assigned once at wiring time, before any
// settlement trigger can fire.
func (e *Engine) SetDeliveryEvidenceSource(r protocol.DeliveryEvidenceReader) {
	e.evidence = r
}

// readDeliveryEvidence performs one conditional, timeout-bounded batch
// evidence read outside the engine lock, using the production Server's
// unique batch signature: one call per project with exactly the issue
// identities this pass read. Only payloads whose IssueID is one of the
// requested issues come back — a mismatched or unknown payload is never
// persisted; the caller records the explicit gap.
func (e *Engine) readDeliveryEvidence(ctx context.Context, project string, issues []string) map[string]protocol.DeliveryItemEvidence {
	if e.evidence == nil || len(issues) == 0 {
		return nil
	}
	ectx, cancel := context.WithTimeout(ctx, evidenceReadTimeout)
	defer cancel()
	want := make(map[string]bool, len(issues))
	for _, id := range issues {
		want[id] = true
	}
	out := map[string]protocol.DeliveryItemEvidence{}
	for _, ev := range e.evidence.DeliveryItemEvidence(ectx, project, issues) {
		if !want[ev.IssueID] {
			continue
		}
		out[ev.IssueID] = ev
	}
	return out
}

// deliveryIssueFactFromItem projects one confirmed desk item read onto the
// settlement fact. A closed item records its verified close variant
// (merged PR, or no-changes result); every other status is recorded as the
// fact it is — paused (even with a merged PR, still awaiting its human
// decision) and still-executing statuses are real facts but never ends.
func deliveryIssueFactFromItem(it protocol.Item, at time.Time) deliveryIssueFact {
	f := deliveryIssueFact{Status: it.Status, At: at}
	if it.PR.Merged {
		f.Merged = true
	}
	if it.PR.Head != "" || it.PR.Base != "" || it.PR.URL != "" {
		f.Head, f.PRBase, f.PRURL = it.PR.Head, it.PR.Base, it.PR.URL
	}
	if it.Result != nil && it.Result.Kind == protocol.ResultNoChanges {
		f.NoChanges = true
	}
	return f
}

// summaryVersionLocked mirrors DeliverySummary.Version for the durable
// settle binding: the stable group identity plus the group's last
// confirmed change at settle time. Caller holds eng.mu.
func summaryVersionLocked(groupID string, at time.Time) string {
	return groupID + "/" + at.UTC().Format("060102150405")
}

// SettleDeliveries runs one settlement pass over one conversation's start
// groups (#958). Under the lock it picks every group whose submission is
// done (RoundDone) but whose delivery is not yet settled, and reads every
// one of the group's issues once more: a terminal fact is the state at its
// confirmation time, never an indefinite exemption, so the settle itself
// re-confirms against the desk before firing (a reopened or changed issue
// keeps the group unsettled). The desk reads then happen without the state lock; confirmed
// facts are merged back strictly per group — one group's Facts never
// absorbs another start's issues — persisted, and only then is each newly
// settled group dispatched to the registered notifiers (still outside the
// lock, root anchor included). The settle fact becomes durable before any
// dispatch: a save failure rolls the in-memory settle flags back, keeps the
// confirmed partial facts, and dispatches nothing, so the same pass re-derives
// and persists the settle on its next trigger. The return value lists the
// groupIDs newly settled by this pass — already settled groups short-circuit
// with zero reads, so the pass is idempotent and safe to call after every
// trigger. A failed or cancelled read keeps the prior facts and simply
// leaves the group unsettled; nothing is invented.
func (e *Engine) SettleDeliveries(ctx context.Context, convID string) []string {
	ctx, cancel := context.WithTimeout(ctx, settleReadTimeout)
	defer cancel()

	type pending struct{ issue string }
	e.mu.Lock()
	c := e.st.st.Convs[convID]
	if c == nil {
		e.mu.Unlock()
		return nil
	}
	root := c.Root
	project := c.Project
	// Pick unsettled groups and read every item once per pass: the settle
	// fires only on this pass's own successful reads (a failed or stale
	// confirmation never settles), so a group that becomes all-terminal
	// only after merging this pass's facts — one item already confirmed
	// terminal by an earlier pass, one real end arriving since — must
	// re-confirm the earlier fact here too. Picking only the issues whose
	// fact is missing or still live would leave the settle condition
	// unsatisfiable on exactly the pass that observed the last end, and no
	// later trigger would retry it (the #1030 hosted flake: the second
	// cancel's pass re-read only its own issue and could never settle).
	// Previously terminal facts are marked for confirmation, so the merge
	// still honours a reopen recorded before this pass's read.
	reads := map[string]bool{}   // issue id → needs read
	confirm := map[string]bool{} // issue id whose terminal fact this pass re-confirms
	var groupIDs []string        // groups this pass may settle, in order
	for _, g := range c.StartGroups {
		if g.Phase != RoundDone {
			continue
		}
		rec := c.DeliverySettles[g.ID]
		if rec.Settled {
			continue
		}
		need := false
		for _, it := range g.Items {
			if it.Withdrawn {
				continue
			}
			if it.IssueID == "" {
				continue
			}
			need = true
			reads[it.IssueID] = true
			if f, ok := rec.Facts[it.IssueID]; ok && deliveryFactTerminal(f) {
				confirm[it.IssueID] = true
			}
		}
		if need {
			groupIDs = append(groupIDs, g.ID)
		}
	}
	if len(reads) == 0 {
		e.mu.Unlock()
		return nil
	}
	e.mu.Unlock()

	// Network reads strictly outside the state lock; a failed read yields
	// no fact, never a guess.
	fetched := map[string]deliveryIssueFact{}
	evidence := map[string]protocol.DeliveryItemEvidence{}
	readOK := map[string]bool{} // issues with one successful authoritative read this pass
	terminal := []string{}      // issues whose confirmed read is a real end — evidence candidates
	now := e.st.now()
	for issue := range reads {
		it := e.statusItem(ctx, project, protocol.Issue{ID: issue})
		if it.Status == "" {
			continue // a failed read invents no status; the fact stays absent
		}
		fetched[issue] = deliveryIssueFactFromItem(it, now)
		readOK[issue] = true
		// Evidence is conditional on a confirmed end: only a terminal
		// reading makes the issue an evidence candidate.
		if deliveryFactTerminal(fetched[issue]) {
			terminal = append(terminal, issue)
		}
	}
	// One bounded batch evidence read per pass, on the production Server's
	// unique batch signature; per-issue absence stays an explicit gap.
	for issue, ev := range e.readDeliveryEvidence(ctx, project, terminal) {
		evidence[issue] = ev
	}

	e.mu.Lock()
	c = e.st.st.Convs[convID]
	if c == nil {
		e.mu.Unlock()
		return nil
	}
	var settled []string
	var reverted []string // groups whose in-memory settle must roll back
	for _, g := range c.StartGroups {
		if g.Phase != RoundDone {
			continue
		}
		rec := c.DeliverySettles[g.ID]
		if rec.Settled {
			continue
		}
		// Facts merge strictly within this group's own items: one start's
		// receipt never borrows another start's issues, even when one pass
		// reads several groups of the same conversation. A confirmation
		// re-read (this pass re-checked a terminal fact) overwrites — the
		// desk's current confirmed truth governs a reopen or change before
		// the end; an ordinary read never downgrades an already confirmed
		// partial result.
		groupIssues := map[string]bool{}
		for _, it := range g.Items {
			if !it.Withdrawn && it.IssueID != "" {
				groupIssues[it.IssueID] = true
			}
		}
		merge := false
		for issue := range groupIssues {
			if _, ok := fetched[issue]; ok {
				if _, rechecked := confirm[issue]; rechecked {
					merge = true
					break
				}
				if old, has := rec.Facts[issue]; !has || !deliveryFactTerminal(old) {
					merge = true
					break
				}
			}
		}
		if merge {
			if rec.Facts == nil {
				rec.Facts = map[string]deliveryIssueFact{}
			}
			for issue, f := range fetched {
				if !groupIssues[issue] {
					continue
				}
				if _, rechecked := confirm[issue]; rechecked {
					rec.Facts[issue] = f
					continue
				}
				if old, ok := rec.Facts[issue]; !ok || !deliveryFactTerminal(old) {
					rec.Facts[issue] = f
				}
			}
			// The evidence payload binds to this group's exact version and
			// issue identity and persists in the same transaction as the
			// settle fact; a missing payload stays an explicit gap.
			for issue := range groupIssues {
				if ev, ok := evidence[issue]; ok {
					f := rec.Facts[issue]
					// Bind the payload to this group's exact version, project,
					// issue identity and the confirmed desk status — the
					// "组版本 + 工单 + 候选" tuple a later audit or follow-up
					// verifies against. The candidate anchors stay evidence-owned:
					// the payload is accepted only when its PR head/base match
					// the confirmed candidate (expected head/base), otherwise
					// the mismatch stays an explicit gap, never a rewritten
					// anchor.
					if f.Head != "" && ev.PRHead != "" && ev.PRHead != f.Head ||
						f.PRBase != "" && ev.PRBase != "" && ev.PRBase != f.PRBase {
						continue
					}
					ev.Version = summaryVersionLocked(g.ID, g.UpdatedAt)
					ev.GroupID = g.ID
					ev.Project = c.Project
					ev.Status = f.Status
					ev.At = f.At.UTC().Format(time.RFC3339)
					// The desk-confirmed merge fact and candidate anchors fill
					// only what the projection did not confirm itself; a value
					// the Server recorded is never overwritten.
					ev.Merged = ev.Merged || f.Merged
					if ev.PRHead == "" {
						ev.PRHead = f.Head
					}
					if ev.PRBase == "" {
						ev.PRBase = f.PRBase
					}
					if ev.PRURL == "" {
						ev.PRURL = f.PRURL
					}
					f.Evidence = &ev
					rec.Facts[issue] = f
				}
			}
			if c.DeliverySettles == nil {
				c.DeliverySettles = map[string]deliverySettle{}
			}
			c.DeliverySettles[g.ID] = rec
		}
		// Re-evaluate against the merged facts: a group settles only when
		// every non-withdrawn item holds a terminal 工单 fact AND that fact
		// was re-confirmed by this pass's own successful read — a failed or
		// transiently unreadable confirmation keeps the group unsettled for
		// the next trigger to retry.
		fresh := c.DeliverySettles[g.ID]
		allDone := true
		for _, it := range g.Items {
			if it.Withdrawn {
				continue
			}
			if it.IssueID == "" {
				allDone = false
				break
			}
			if !readOK[it.IssueID] {
				allDone = false
				break
			}
			f, ok := fresh.Facts[it.IssueID]
			if !ok || !deliveryFactTerminal(f) {
				allDone = false
				break
			}
		}
		if allDone {
			fresh.Settled = true
			fresh.At = e.st.now()
			fresh.Version = summaryVersionLocked(g.ID, g.UpdatedAt)
			if c.DeliverySettles == nil {
				c.DeliverySettles = map[string]deliverySettle{}
			}
			c.DeliverySettles[g.ID] = fresh
			settled = append(settled, g.ID)
			reverted = append(reverted, g.ID)
		}
	}
	if len(settled) > 0 {
		// The settle fact is durable before any dispatch. A save failure
		// rolls the in-memory settle flags back — the confirmed partial
		// facts stay — and dispatches nothing: the group remains unsettled
		// on disk and in memory, and the next trigger re-derives and
		// persists the same settle (the merge above is deterministic on the
		// same facts).
		if err := e.saveLocked(); err != nil {
			for _, id := range reverted {
				rec := c.DeliverySettles[id]
				rec.Settled = false
				rec.At = time.Time{}
				c.DeliverySettles[id] = rec
			}
			settled = nil
			e.logf("交付摘要结算落盘失败，已回滚待下次触发重试 %s", errMessage(err, e.secrets))
		}
	}
	e.mu.Unlock()

	e.dispatchDeliverySummaries(convID, root, settled)
	return settled
}

// RecoverDeliveries is the startup recovery entry (#958): every
// conversation's unsettled groups settle through the same pass (an issue
// already closed or cancelled at first read settles immediately — 已结单
// 沿用), and every already-settled group is re-dispatched once so a lost
// summary send recovers by the same version the channel's slot gate
// deduplicates. Returns the groupIDs newly settled by this recovery.
func (e *Engine) RecoverDeliveries(ctx context.Context) []string {
	e.mu.Lock()
	ids := make([]string, 0, len(e.st.st.Convs))
	for id := range e.st.st.Convs {
		ids = append(ids, id)
	}
	e.mu.Unlock()

	var newly []string
	for _, id := range ids {
		newly = append(newly, e.SettleDeliveries(ctx, id)...)
	}

	// Re-dispatch every settled group once: the consumer's persisted slot
	// and DeliverySummary.Version gating turn the replay into a no-op when
	// the summary was already delivered.
	type redisp struct {
		convID, root string
		groups       []string
	}
	var replays []redisp
	e.mu.Lock()
	for id, c := range e.st.st.Convs {
		var groups []string
		for _, g := range c.StartGroups {
			if rec := c.DeliverySettles[g.ID]; rec.Settled {
				groups = append(groups, g.ID)
			}
		}
		if len(groups) > 0 {
			replays = append(replays, redisp{id, c.Root, groups})
		}
	}
	e.mu.Unlock()
	for _, r := range replays {
		e.dispatchDeliverySummaries(r.convID, r.root, r.groups)
	}
	return newly
}

// settleOnIssueEvent is the fallback desk event hook for a desk without
// the decision-event wake: a real 工单 event (close, cancel, merge — every
// authoritative state change the desk emits) triggers a settlement pass
// for the conversations whose start groups hold that issue. The pass runs
// on its own goroutine: the desk's event chain must never wait on
// settlement network reads.
func (e *Engine) settleOnIssueEvent(it protocol.Item, _ protocol.Comment) {
	if it.Issue.ID == "" {
		return
	}
	go e.settleForIssue(it.Project, it.Issue.ID)
}

// decisionEventSource is the shared wake capability (#958): a desk that
// announces committed decision transitions per (project, issue). The
// Server fires it from progressChanged — every committed decision save,
// including the Act cancel path that releases without an active lease and
// therefore never emits an issue message — so the wake covers Web-only
// and Feishu deployments alike and repeated or transiently failed
// settlement reads simply retry on the next real decision event.
type decisionEventSource interface {
	OnDecisionEvent(func(project, issue string))
}

// settleOnDecisionEvent is the shared wake hook: a committed decision
// transition on (project, issue) triggers the settlement pass for the
// conversations whose start groups hold exactly that project's issue.
// The Server already invokes each registered sink on its own goroutine,
// so the pass runs inside that detached task rather than spawning an
// untracked child: the decision chain still never waits on settlement
// network reads, and the Server's background quiescence covers it.
func (e *Engine) settleOnDecisionEvent(project, issue string) {
	if issue == "" {
		return
	}
	e.settleForIssue(project, issue)
}

// settleForIssue settles every conversation whose unsettled start group
// holds the named issue of exactly this project. Unknown or unrelated
// issues short-circuit under the lock with no network read. The return
// lists the groupIDs newly settled, across the conversations woken.
func (e *Engine) settleForIssue(project, issue string) []string {
	e.mu.Lock()
	var convIDs []string
	for id, c := range e.st.st.Convs {
		if project != "" && c.Project != project {
			continue
		}
		hit := false
		for _, g := range c.StartGroups {
			if g.Phase != RoundDone {
				continue
			}
			if rec := c.DeliverySettles[g.ID]; rec.Settled {
				continue
			}
			for _, it := range g.Items {
				if !it.Withdrawn && it.IssueID == issue {
					hit = true
					break
				}
			}
			if hit {
				break
			}
		}
		if hit {
			convIDs = append(convIDs, id)
		}
	}
	e.mu.Unlock()
	var settled []string
	for _, id := range convIDs {
		settled = append(settled, e.SettleDeliveries(context.Background(), id)...)
	}
	return settled
}

// settleOnGroupDone schedules one settlement pass after a start group's
// durable RoundDone transition (#958): the submission's completion —
// reached through any entry that shares this boundary (the explicit
// 「开始开发」click, an authorized natural-language round, a resume or
// reuse-confirm) — is itself a settle trigger, so an issue already closed
// or cancelled before the group finished settles in the same pass, never
// only at the next restart or channel event. The pass runs on its own
// goroutine and short-circuits when nothing is unsettled.
func (e *Engine) settleOnGroupDone(convID string) {
	e.settleWg.Add(1)
	go func() {
		defer e.settleWg.Done()
		e.SettleDeliveries(context.Background(), convID)
	}()
}

// waitSettlePasses waits for every settleOnGroupDone pass scheduled so far
// to finish. Tests use it to quiesce the scheduled passes before asserting
// which trigger settles a group; production behavior is unchanged.
func (e *Engine) waitSettlePasses() {
	e.settleWg.Wait()
}
