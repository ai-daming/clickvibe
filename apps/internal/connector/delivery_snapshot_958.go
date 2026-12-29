package connector

// #958 connector injection: the round's settled delivery snapshots ride
// the dialog request. The conversation's own durable settlement records
// (DeliverySettles + StartGroups) are the single source: for each start
// group at least one of whose items is associated with this round, the
// helper attaches only those associated issues' evidence entries plus the
// minimal group binding (group ID, settle time). No group summary digest
// travels: the other items' titles, diagnostics and stage facts stay in
// the connector's durable state and never enter another conversation's
// round. Every evidence entry re-states its own group/version/project
// binding, so the read-back needs nothing else. The caller decides the
// authorized issue set — on a shared topic round it is the association set
// intersected with the topic's confirmed SharedIssues — and Intake
// re-filters against its own authorization on arrival, so a forged request
// cannot widen what a round sees. No model call, no Server read, no
// channel send: the snapshot is a pure projection of facts this connector
// already durably settled for this very conversation.

import (
	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// maxRoundDeliverySnapshots bounds one round's carried snapshots;
// StartGroups itself keeps the most recent 8 starts, so this only caps a
// pathologically wide association set.
const maxRoundDeliverySnapshots = 8

// deliverySnapshotsLocked builds the settled delivery snapshots for the
// given authorized issue IDs (the round's association set, intersected
// with the topic's disclosed SharedIssues on a shared round). On a shared
// round (shared=true) each evidence entry passes through the one shared
// free-text rule (redactSharedEvidence): the structured safe facts and
// anchors travel, private-record free text never does. Caller holds e.mu
// (the round path already runs under it): the helper reads the
// conversation's durable state directly instead of the locking accessors,
// which would deadlock. Newest groups come first so an issue delivered by
// several rounds resolves to its latest settled snapshot first.
func (e *Engine) deliverySnapshotsLocked(c *conversation, issueIDs []string, shared bool) []dialog.SettledDelivery {
	if c == nil || len(issueIDs) == 0 || len(c.StartGroups) == 0 {
		return nil
	}
	want := make(map[string]bool, len(issueIDs))
	for _, id := range issueIDs {
		if id != "" {
			want[id] = true
		}
	}
	if len(want) == 0 {
		return nil
	}
	var out []dialog.SettledDelivery
	for i := len(c.StartGroups) - 1; i >= 0 && len(out) < maxRoundDeliverySnapshots; i-- {
		g := c.StartGroups[i]
		rec := c.DeliverySettles[g.ID]
		if !rec.Settled {
			// Only durably settled groups travel: an unsettled group's
			// partial facts are never presented as a delivered version.
			continue
		}
		var evs []protocol.DeliveryItemEvidence
		for _, it := range g.Items {
			if it.Withdrawn || !want[it.IssueID] {
				continue
			}
			if ev := rec.Facts[it.IssueID].Evidence; ev != nil {
				e := *ev
				if shared {
					tmp := []protocol.DeliveryItemEvidence{e}
					redactSharedEvidence(tmp)
					e = tmp[0]
				}
				evs = append(evs, e)
			}
		}
		if len(evs) == 0 {
			continue
		}
		out = append(out, dialog.SettledDelivery{
			GroupID:  g.ID,
			At:       rec.At,
			Evidence: evs,
		})
	}
	return out
}

// snapshotScopeIntersect returns, in a's order, the ids present in both
// sets — the shared-round snapshot authorization (association ∩ disclosed).
func snapshotScopeIntersect(a, b []string) []string {
	set := make(map[string]bool, len(b))
	for _, id := range b {
		if id != "" {
			set[id] = true
		}
	}
	var out []string
	for _, id := range a {
		if id != "" && set[id] {
			out = append(out, id)
		}
	}
	return out
}
