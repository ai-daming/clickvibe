package connector

// Durable single-item start-group association (#958). The shared Desk
// chain (#957) records a StartGroup only for ActiveScope starts; the
// classic single-item round — the「开始开发」button on a draft without a
// scope, the explicit confirm, an authorized natural-language start and
// the recovery of an already-created receipt — bound its issue through
// createGuarded / reuseLocked without any group receipt, so the
// settlement pass (#958) never saw that delivery. These helpers append
// exactly one durable single-item group per start request, keyed by the
// request ID: a retry or resume of the SAME request never appends a
// second group, and ordinary read-only rounds never reach these call
// sites at all. The group is born RoundDone — the single-item round has
// no release phase, the issue is created and running — and the settle
// pass reads it like any other group: only a real issue ID and a
// confirmed terminal tick settle it. A failed binding persist rolls the
// appended group back with the rest, exactly like the Desk chain does.

import (
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// singleGroupPrefix marks a single-item start group. The rest of the ID
// is the create/reuse request ID, which makes the identity deterministic:
// the same request reconciled later (uncertain write, callback replay,
// restart) finds its group instead of appending a twin.
const singleGroupPrefix = "sgs-"

func singleGroupID(key string) string { return singleGroupPrefix + key }

// hasStartGroupItemLocked reports whether a durable single-item group
// already owns this request key. The identity is the deterministic group
// ID alone ("sgs-"+key): only this package's shape ever carries that ID,
// so a scope item whose proposal LocalID happens to equal the request
// key can never be mistaken for the same request.
func hasStartGroupItemLocked(c *conversation, key string) bool {
	if key == "" {
		return false
	}
	id := singleGroupID(key)
	for _, g := range c.StartGroups {
		if g.ID == id {
			return true
		}
	}
	return false
}

// appendSingleStartGroupLocked records one durable single-item start
// group for the confirmed binding. It is a no-op (false, no write) when
// the same request key is already associated, so a resume of an
// uncertain create or a replayed reuse never duplicates the group. The
// caller persists the group with its own binding save and drops it again
// on persist failure via dropSingleStartGroupLocked.
func appendSingleStartGroupLocked(c *conversation, key, title, issueID string, reused bool, round string, at time.Time) bool {
	if key == "" || issueID == "" || hasStartGroupItemLocked(c, key) {
		return false
	}
	g := StartGroup{
		ID:        singleGroupID(key),
		Round:     round,
		Revision:  0, // the classic single-item round never submits a Desk revision
		Phase:     RoundDone,
		Single:    true,
		UpdatedAt: at,
	}
	g.Items = []ScopeItemOutcome{{
		LocalID: key, Key: key, Title: title,
		State:   protocol.DeskItemReleased,
		IssueID: issueID,
		Reused:  reused,
	}}
	c.StartGroups = append(c.StartGroups, g)
	return true
}

// dropSingleStartGroupLocked removes the single-item group this call
// site just appended after its binding save failed: the receipt must
// never outlive the facts it was appended with. Only a group this
// package's shape appended (one item, deterministic ID) is dropped.
func dropSingleStartGroupLocked(c *conversation, key string) {
	id := singleGroupID(key)
	for i := range c.StartGroups {
		g := c.StartGroups[i]
		if g.ID == id && len(g.Items) == 1 && g.Items[0].Key == key {
			c.StartGroups = append(c.StartGroups[:i], c.StartGroups[i+1:]...)
			return
		}
	}
}
