package server

// The desk write-time authorization checkpoint for #955: the gate the
// desk execution (DeskPrepare/DeskRelease) puts into the host call's
// context so the two backends' actual external writes — issue creation
// with the temporary-ignore label, and the ignore-label removal — are
// re-checked against the durable authorization immediately before they
// are issued. This file is only the checkpoint: DeskPrepare and
// DeskRelease stay the execution workers' responsibility.
//
// Contract:
//
//   - A newer authorization persisted between the preparation and the
//     write (DeskSubmit accepted a higher revision) refuses the old
//     write: stale revisions cannot write, even when their operation was
//     already prepared.
//   - An item withdrawn by the current authorization refuses both the
//     create and the release of that item.
//   - An old pending attempt whose outcome is unknown, or an item with a
//     confirmed issue ID, refuses a second create: only read-only fact
//     reconciliation is allowed until DeskPrepare resolves the item
//     from backend facts. The one exception is the write attempt itself:
//     a gate constructed for the attempt ordinal and revision that the
//     durable record marks as in-flight (Attempt/AttemptRevision) is
//     that very write's authorization, so it passes; a gate with any
//     other identity — a different attempt, a stale revision, or a gate
//     not bound to an attempt at all — is refused. The host's own
//     pre-write replay read (find by request marker) still runs before
//     the checkpoint and is unaffected.
//   - A series with no durable state, or a request ID no item of the
//     series carries, refuses as an invalid reference.
//   - Without a gate in the context, hosts behave exactly as before.
//
// Race note: the gate reads the durable state in one atomic file read
// and holds no lock; a submit that lands between the check and the host
// write is settled afterwards by the execution worker's revision
// re-check and receipt reconciliation, exactly as any already dispatched
// operation is. The checkpoint fences later old operations; it does not
// retroactively undo a write that raced past it.

import (
	"errors"
	"fmt"
	"os"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// deskWriteGate is the Server-backed DeskWriteGate for one series, the
// revision its operation was prepared under, and the write attempt it
// was built for (0 = not bound to a recorded attempt).
type deskWriteGate struct {
	s        *Server
	project  string
	series   string
	revision p.DeskRevision
	attempt  int
}

// DeskWriteGateFor returns the write-time gate for one series prepared
// under the given revision and persisted attempt ordinal. The desk
// execution persists Attempt/AttemptRevision on the item record before
// calling this, then passes the returned gate to host calls via
// protocol.WithDeskWriteGate. attempt must be positive for a write that
// may pass an unknown-state item; 0 is a read-only reconciliation gate.
func (s *Server) DeskWriteGateFor(project, series string, revision p.DeskRevision, attempt int) p.DeskWriteGate {
	return &deskWriteGate{s: s, project: project, series: series, revision: revision, attempt: attempt}
}

func (g *deskWriteGate) AllowWrite(op p.DeskWriteOp, requestID string) error {
	refuse := func(conflicts ...p.DeskConflict) error {
		return &p.DeskError{Revision: g.revision, Conflicts: conflicts}
	}
	st, err := g.s.loadDeskState(g.project, g.series)
	if errors.Is(err, os.ErrNotExist) {
		return refuse(deskConflictf("", p.DeskConflictInvalidReference,
			"the series has no accepted authorization; nothing may write"))
	}
	if err != nil {
		return fmt.Errorf("desk state read: %w", err)
	}
	if st.Current > g.revision {
		return refuse(deskConflictf("", p.DeskConflictStaleRevision,
			"a newer authorization (revision %d) has been accepted; the revision-%d write is refused", st.Current, g.revision))
	}
	if st.Current < g.revision {
		return refuse(deskConflictf("", p.DeskConflictInvalidReference,
			"revision %d has not been accepted; the current revision is %d", g.revision, st.Current))
	}
	key := st.deskItemKeyOfRequest(requestID)
	if key == "" {
		return refuse(deskConflictf("", p.DeskConflictInvalidReference,
			"no item of this authorization carries this request identity"))
	}
	rec := st.Items[key]
	if rec.Withdrawn {
		return refuse(deskConflictf(key, p.DeskConflictInvalidReference,
			"item %q was withdrawn by a later authorization", key))
	}
	if op != p.DeskWriteCreate {
		return nil
	}
	if rec.IssueID != "" {
		return refuse(deskConflictf(key, p.DeskConflictInvalidReference,
			"item %q already has confirmed issue %s; check the recorded facts instead of writing again", key, rec.IssueID))
	}
	if rec.State == p.DeskItemUnknown {
		// This very attempt's authorized write passes; every other identity
		// — a restart-pending 待查, an older attempt, a gate not bound to an
		// attempt — may only be settled by read-only facts, never rewrite.
		if !(g.attempt > 0 && rec.Attempt == g.attempt && rec.AttemptRevision == g.revision) {
			return refuse(deskConflictf(key, p.DeskConflictInvalidReference,
				"item %q has a dispatched attempt with unknown outcome; only read-only fact checks are allowed until it is reconciled", key))
		}
	}
	return nil
}

// deskItemKeyOfRequest returns the item key of the current authorization
// that carries the given request identity, or "" when none does.
// Withdrawn records are matched too, so a withdrawn item is refused with
// its own key rather than as an unknown request.
func (st *deskSeriesState) deskItemKeyOfRequest(requestID string) string {
	if requestID == "" {
		return ""
	}
	// Hosts see the request identity through the ordinary create path,
	// which binds the digested request ID (hash(project, id)); the desk
	// records carry the raw per-item identity. Accept both spellings.
	matches := func(itemID string) bool {
		return itemID != "" && (itemID == requestID || hash(st.Project, itemID) == requestID)
	}
	if st.Auth != nil {
		for _, it := range st.Auth.Items {
			if matches(it.RequestID) {
				return it.Key
			}
		}
	}
	for key, rec := range st.Items {
		if matches(rec.Intent.RequestID) {
			return key
		}
	}
	return ""
}
