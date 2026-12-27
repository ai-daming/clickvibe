package server

// DeskSubmit for issue #955: durable authorization of one series'
// complete item set under a monotonic revision, persisted BEFORE any
// host write, with an optimistic CAS on the current revision.
//
// Transaction shape (agreed with the execution and adapter workers):
//
//   - Pure structural validation runs first: scope shape, item shape,
//     key uniqueness, in-revision DependsOn references and dependency
//     cycles are all visible before anything is read or written.
//   - The only host I/O — verifying a reuse target exists in the scope's
//     project — happens before the series lock is taken. The series lock
//     is never held across host I/O.
//   - Under lockSeries only: closure/series binding checks, CAS check,
//     idempotent replay of an identical retry, withdrawal merge and the
//     atomic saveDeskState. A rejected submit leaves no state change; an
//     accepted submit leaves the full authorization on disk even if the
//     process dies before the first create.
//
// DeskSubmit writes no host content and no receipts: creation and
// release belong to DeskPrepare/DeskRelease (execution worker), and
// their receipts reuse the #951 operation evidence.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// deskHistoryLimit bounds how many superseded authorizations a series
// keeps. Withdrawn created facts stay in Items regardless; History only
// preserves the older attempted intents for audit.
const deskHistoryLimit = 32

// deskValidationError rejects a submit before any state change. The
// conflicts are the same pre-write findings DeskPrepare reports later;
// a submit that fails them never persisted an authorization.
type deskValidationError struct{ Conflicts []p.DeskConflict }

func (e *deskValidationError) Error() string {
	if len(e.Conflicts) == 0 {
		return "desk submit rejected"
	}
	return fmt.Sprintf("desk submit rejected: %s %s", e.Conflicts[0].Reason, e.Conflicts[0].Detail)
}

// deskConflictf builds one bounded finding.
func deskConflictf(key, reason, format string, args ...any) p.DeskConflict {
	detail := ""
	if format != "" {
		detail = fmt.Sprintf(format, args...)
	}
	return p.DeskConflict{Key: key, Reason: reason, Detail: detail}
}

// deskIntentEqual reports whether two intents are the identical
// authorized content: the only shape a duplicate submit may replay
// idempotently. DependsOn order is insignificant.
func deskIntentEqual(a, b p.DeskItemIntent) bool {
	if a.Key != b.Key || a.Kind != b.Kind || a.ReuseIssueID != b.ReuseIssueID ||
		a.Title != b.Title || a.Body != b.Body || a.RequestID != b.RequestID ||
		len(a.DependsOn) != len(b.DependsOn) {
		return false
	}
	x := append([]string(nil), a.DependsOn...)
	y := append([]string(nil), b.DependsOn...)
	sort.Strings(x)
	sort.Strings(y)
	for i := range x {
		if x[i] != y[i] {
			return false
		}
	}
	return true
}

// deskValidateSubmit runs the pure, no-I/O structural checks: scope and
// item shape, key uniqueness, valid kinds, in-revision references and
// dependency cycles. Everything it rejects is visible before any host
// read or write.
func deskValidateSubmit(req p.DeskSubmitRequest) []p.DeskConflict {
	var conflicts []p.DeskConflict
	if req.Scope.Project == "" || req.Scope.SeriesKey == "" || req.Scope.Closure == "" {
		conflicts = append(conflicts, deskConflictf("", p.DeskConflictInvalidReference,
			"scope must name project, series and closure"))
	}
	if req.Revision <= 0 {
		conflicts = append(conflicts, deskConflictf("", p.DeskConflictStaleRevision,
			"revision must be positive, got %d", req.Revision))
		return conflicts
	}
	keys := map[string]bool{}
	for _, it := range req.Items {
		switch {
		case it.Key == "":
			conflicts = append(conflicts, deskConflictf("", p.DeskConflictInvalidReference, "item key must not be empty"))
			continue
		case keys[it.Key]:
			conflicts = append(conflicts, deskConflictf(it.Key, p.DeskConflictInvalidReference, "duplicate item key"))
			continue
		}
		keys[it.Key] = true
		if it.RequestID == "" {
			conflicts = append(conflicts, deskConflictf(it.Key, p.DeskConflictInvalidReference,
				"request_id must not be empty"))
		}
		switch it.Kind {
		case p.DeskItemNew:
			if it.Title == "" {
				conflicts = append(conflicts, deskConflictf(it.Key, p.DeskConflictInvalidReference,
					"new item needs a title"))
			}
			if it.ReuseIssueID != "" {
				conflicts = append(conflicts, deskConflictf(it.Key, p.DeskConflictInvalidReference,
					"new item must not name a reuse issue"))
			}
		case p.DeskItemReuse:
			if it.ReuseIssueID == "" {
				conflicts = append(conflicts, deskConflictf(it.Key, p.DeskConflictInvalidReference,
					"reuse item needs an issue id"))
			}
		default:
			conflicts = append(conflicts, deskConflictf(it.Key, p.DeskConflictInvalidReference,
				"unknown item kind %q", it.Kind))
		}
	}
	for _, it := range req.Items {
		for _, dep := range it.DependsOn {
			if dep == it.Key {
				conflicts = append(conflicts, deskConflictf(it.Key, p.DeskConflictInvalidReference,
					"depends on itself"))
			}
		}
	}
	for _, key := range deskCycleKeys(req.Items) {
		conflicts = append(conflicts, deskConflictf(key, p.DeskConflictDependencyCycle,
			"item participates in a dependency cycle"))
	}
	return conflicts
}

// deskCycleKeys returns every item key that sits on a dependency cycle
// of the given item set.
func deskCycleKeys(items []p.DeskItemIntent) []string {
	deps := map[string][]string{}
	for _, it := range items {
		deps[it.Key] = it.DependsOn
	}
	const (
		unseen = 0
		open   = 1
		done   = 2
	)
	state := map[string]int{}
	var onStack []string
	var cyclic []string
	seen := map[string]bool{}
	var visit func(k string)
	visit = func(k string) {
		switch state[k] {
		case open:
			cyclic = append(cyclic, onStack...)
			for _, k2 := range onStack {
				seen[k2] = true
			}
			return
		case done:
			return
		}
		state[k] = open
		onStack = append(onStack, k)
		for _, d := range deps[k] {
			if state[d] != done {
				visit(d)
			}
		}
		onStack = onStack[:len(onStack)-1]
		state[k] = done
	}
	for k := range deps {
		if state[k] == unseen {
			visit(k)
		}
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// DeskSubmit replaces the series' authorized item set with the request's
// revision. See the file comment for the transaction shape and the
// shell comment for the fence contract.
func (s *Server) DeskSubmit(ctx context.Context, req p.DeskSubmitRequest) (p.DeskSubmitResult, error) {
	if conflicts := deskValidateSubmit(req); len(conflicts) > 0 {
		return p.DeskSubmitResult{}, &deskValidationError{Conflicts: conflicts}
	}
	if _, ok := s.projects[req.Scope.Project]; !ok {
		return p.DeskSubmitResult{}, &deskValidationError{Conflicts: []p.DeskConflict{
			deskConflictf("", p.DeskConflictInvalidReference, "unknown project %q", req.Scope.Project),
		}}
	}

	// Reuse verification is the only host I/O and runs outside the
	// series lock. A reuse target must exist and belong to this
	// project's host before the revision may be accepted.
	for _, it := range req.Items {
		if it.Kind != p.DeskItemReuse {
			continue
		}
		if _, err := s.hosts[req.Scope.Project].Get(ctx, it.ReuseIssueID); err != nil {
			return p.DeskSubmitResult{}, &deskValidationError{Conflicts: []p.DeskConflict{
				deskConflictf(it.Key, p.DeskConflictInvalidReference,
					"reuse target %s not verified in project: %s", it.ReuseIssueID, Safe(err)),
			}}
		}
	}

	unlock, err := s.lockSeries(ctx, req.Scope.Project, req.Scope.SeriesKey)
	if err != nil {
		return p.DeskSubmitResult{}, fmt.Errorf("desk series lock: %w", err)
	}
	defer unlock()

	st, err := s.loadDeskState(req.Scope.Project, req.Scope.SeriesKey)
	if errors.Is(err, os.ErrNotExist) {
		st = &deskSeriesState{Project: req.Scope.Project, Series: req.Scope.SeriesKey, Items: map[string]deskItemRecord{}}
	} else if err != nil {
		return p.DeskSubmitResult{}, fmt.Errorf("desk state read: %w", err)
	}

	// The series key binds to one project and one closure immutably on
	// first use; the binding is re-checked on every later submit.
	if st.Closure == "" {
		st.Closure = req.Scope.Closure
	} else if st.Closure != req.Scope.Closure {
		return p.DeskSubmitResult{}, &deskValidationError{Conflicts: []p.DeskConflict{
			deskConflictf("", p.DeskConflictStaleRevision,
				"closure does not match the series binding"),
		}}
	}

	// Idempotent replay: the exact identical authorized intent of the
	// current revision is accepted without any change.
	if st.Current == req.Revision && st.Auth != nil && st.Closure == req.Scope.Closure {
		if deskAuthMatches(st.Auth, req) {
			return deskReplayResult(st), nil
		}
		return p.DeskSubmitResult{}, &deskValidationError{Conflicts: []p.DeskConflict{
			deskConflictf("", p.DeskConflictStaleRevision,
				"revision %d is already current with different content", req.Revision),
		}}
	}

	// CAS and monotonicity: a submit advances the revision exactly one
	// step in the authorized direction; anything else is stale.
	if req.CAS != st.Current || req.Revision <= st.Current {
		return p.DeskSubmitResult{}, &deskValidationError{Conflicts: []p.DeskConflict{
			deskConflictf("", p.DeskConflictStaleRevision,
				"expected current revision %d (cas %d), requested %d", st.Current, req.CAS, req.Revision),
		}}
	}

	// Merge the new authorization into the durable per-item records.
	// Items absent from the new revision are withdrawn: their already
	// created facts stay untouched and ignored; never-attempted
	// withdrawn items are dropped (their intent stays in History) and
	// can never be created later.
	inNew := map[string]bool{}
	for _, it := range req.Items {
		inNew[it.Key] = true
	}
	items := map[string]deskItemRecord{}
	for key, rec := range st.Items {
		if inNew[key] {
			continue
		}
		switch rec.State {
		case p.DeskItemPending:
			// never attempted: drop, the withdrawn work is not created
		default:
			rec.Withdrawn = true
			items[key] = rec
		}
	}
	for _, it := range req.Items {
		rec := deskItemRecord{Intent: it, State: p.DeskItemPending, DependsOn: append([]string(nil), it.DependsOn...)}
		if prior, ok := st.Items[it.Key]; ok && !prior.Withdrawn && prior.IssueID != "" {
			// The issue already exists: its number is reused whatever
			// the new revision says. A changed intent cannot rewrite the
			// original write content; the warning makes that explicit
			// and DeskPrepare decides the item's fate from facts.
			rec.State = prior.State
			rec.IssueID = prior.IssueID
			rec.Warnings = append(rec.Warnings, prior.Warnings...)
			if !deskIntentEqual(prior.Intent, it) {
				rec.Warnings = append(rec.Warnings,
					fmt.Sprintf("created item re-authorized with changed content in revision %d; original write stays authoritative", req.Revision))
			}
		}
		items[it.Key] = rec
	}
	// A surviving item that still depends on a key outside the revision
	// may only name a preserved withdrawn record (the removed-prerequisite
	// case); anything else is an invalid reference, visible before any
	// write. A preserved prerequisite keeps the edge and warns;
	// DeskPrepare reports the formal conflict and blocks the dependent.
	for _, it := range req.Items {
		for _, dep := range it.DependsOn {
			if inNew[dep] {
				continue
			}
			wd, ok := items[dep]
			if !ok || !wd.Withdrawn {
				return p.DeskSubmitResult{}, &deskValidationError{Conflicts: []p.DeskConflict{
					deskConflictf(it.Key, p.DeskConflictInvalidReference,
						"depends on %q outside the revision", dep),
				}}
			}
			rec := items[it.Key]
			rec.Warnings = append(rec.Warnings,
				fmt.Sprintf("prerequisite %s was withdrawn; dependency preserved", dep))
			items[it.Key] = rec
		}
	}

	if st.Auth != nil {
		st.History = append(st.History, *st.Auth)
		if len(st.History) > deskHistoryLimit {
			st.History = st.History[len(st.History)-deskHistoryLimit:]
		}
	}
	st.Auth = &deskAuthorization{Revision: req.Revision, Scope: req.Scope, Items: append([]p.DeskItemIntent(nil), req.Items...), AcceptedAt: s.now()}
	st.Current = req.Revision
	st.Items = items
	if err := s.saveDeskState(st); err != nil {
		return p.DeskSubmitResult{}, fmt.Errorf("desk state save: %w", err)
	}
	return deskResultOf(st, req.Revision), nil
}

// deskAuthMatches reports whether a stored authorization is the exact
// identical intent of a retry request.
func deskAuthMatches(auth *deskAuthorization, req p.DeskSubmitRequest) bool {
	if auth.Revision != req.Revision || len(auth.Items) != len(req.Items) {
		return false
	}
	byKey := map[string]p.DeskItemIntent{}
	for _, it := range auth.Items {
		byKey[it.Key] = it
	}
	for _, it := range req.Items {
		prior, ok := byKey[it.Key]
		if !ok || !deskIntentEqual(prior, it) {
			return false
		}
	}
	return true
}

// deskReplayResult rebuilds the accepted submit result from durable
// state, so an identical retry observes the same acceptance.
func deskReplayResult(st *deskSeriesState) p.DeskSubmitResult {
	return deskResultOf(st, st.Auth.Revision)
}

// deskResultOf reports each item of the named revision with its current
// durable record state.
func deskResultOf(st *deskSeriesState, rev p.DeskRevision) p.DeskSubmitResult {
	var items []p.DeskItemResult
	if st.Auth != nil && st.Auth.Revision == rev {
		for _, it := range st.Auth.Items {
			rec := st.Items[it.Key]
			items = append(items, p.DeskItemResult{
				Key: it.Key, State: rec.State, IssueID: rec.IssueID, Warnings: rec.Warnings,
			})
		}
	}
	return p.DeskSubmitResult{Revision: rev, Items: items}
}

// deskWithdrawnOf is a small read helper for the execution worker: the
// withdrawn marker of one item key in the current state.
func (s *Server) deskWithdrawnOf(project, series, key string) (bool, error) {
	st, err := s.loadDeskState(project, series)
	if err != nil {
		return false, err
	}
	rec := st.Items[key]
	return rec.Withdrawn, nil
}
