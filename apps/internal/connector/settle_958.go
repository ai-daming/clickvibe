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
	if it.Result != nil && it.Result.Kind == protocol.ResultNoChanges {
		f.NoChanges = true
	}
	return f
}

// SettleDeliveries runs one settlement pass over one conversation's start
// groups (#958). Under the lock it picks every group whose submission is
// done (RoundDone) but whose delivery is not yet settled, and the actual
// issues whose authoritative fact is still missing or not terminal; the
// desk reads then happen without the state lock; confirmed facts are
// merged back, persisted, and only then is each newly settled group
// dispatched to the registered notifiers (still outside the lock, root
// anchor included). The return value lists the groupIDs newly settled by
// this pass — already settled groups short-circuit with zero reads, so
// the pass is idempotent and safe to call after every trigger. A failed
// or cancelled read keeps the prior facts and simply leaves the group
// unsettled; nothing is invented.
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
	// Pick unsettled groups and the issues worth reading: an issue whose
	// fact is already terminal never reads again; a still-live fact re-reads
	// because real ends (close, cancel) arrive later.
	reads := map[string]bool{} // issue id → needs read
	var groupIDs []string      // groups this pass may settle, in order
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
			if it.Withdrawn || it.IssueID == "" {
				continue
			}
			f, ok := rec.Facts[it.IssueID]
			if !ok || !deliveryFactTerminal(f) {
				reads[it.IssueID] = true
				need = true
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
	now := e.st.now()
	for issue := range reads {
		it := e.statusItem(ctx, project, protocol.Issue{ID: issue})
		if it.Status == "" {
			continue // a failed read invents no status; the fact stays absent
		}
		fetched[issue] = deliveryIssueFactFromItem(it, now)
	}

	e.mu.Lock()
	c = e.st.st.Convs[convID]
	if c == nil {
		e.mu.Unlock()
		return nil
	}
	var settled []string
	for _, g := range c.StartGroups {
		if g.Phase != RoundDone {
			continue
		}
		rec := c.DeliverySettles[g.ID]
		if rec.Settled {
			continue
		}
		merge := false
		for issue := range fetched {
			if _, ok := rec.Facts[issue]; !ok || !deliveryFactTerminal(rec.Facts[issue]) {
				merge = true
				break
			}
		}
		if merge {
			if rec.Facts == nil {
				rec.Facts = map[string]deliveryIssueFact{}
			}
			for issue, f := range fetched {
				if old, ok := rec.Facts[issue]; !ok || !deliveryFactTerminal(old) {
					rec.Facts[issue] = f
				}
			}
			if c.DeliverySettles == nil {
				c.DeliverySettles = map[string]deliverySettle{}
			}
			c.DeliverySettles[g.ID] = rec
		}
		// Re-evaluate against the merged facts: a group all of whose
		// non-withdrawn items now hold terminal 工单 facts settles.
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
			f, ok := fresh.Facts[it.IssueID]
			if !ok || !deliveryFactTerminal(f) {
				allDone = false
				break
			}
		}
		if allDone {
			fresh.Settled = true
			fresh.At = e.st.now()
			if c.DeliverySettles == nil {
				c.DeliverySettles = map[string]deliverySettle{}
			}
			c.DeliverySettles[g.ID] = fresh
			settled = append(settled, g.ID)
		}
	}
	if len(settled) > 0 {
		// The settle fact is durable before any dispatch; a save failure
		// keeps the in-memory settle and the group unsettled-on-disk, and
		// the next pass re-derives the same fact (merge is monotone).
		if err := e.saveLocked(); err != nil {
			e.logf("交付摘要结算落盘失败 %s", errMessage(err, e.secrets))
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

// settleOnIssueEvent is the engine's desk event hook: a real 工单 event
// (close, cancel, merge — every authoritative state change the desk emits)
// triggers a settlement pass for the conversations whose start groups hold
// that issue. The pass runs on its own goroutine: the desk's event chain
// must never wait on settlement network reads.
func (e *Engine) settleOnIssueEvent(it protocol.Item, _ protocol.Comment) {
	if it.Issue.ID == "" {
		return
	}
	go e.settleForIssue(it.Issue.ID)
}

// settleForIssue settles every conversation whose unsettled start group
// holds the named issue. Unknown or unrelated issues short-circuit under
// the lock with no network read.
func (e *Engine) settleForIssue(issue string) {
	e.mu.Lock()
	var convIDs []string
	for id, c := range e.st.st.Convs {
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
	for _, id := range convIDs {
		e.SettleDeliveries(context.Background(), id)
	}
}
