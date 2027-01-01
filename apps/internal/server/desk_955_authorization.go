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
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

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
		a.KeepIgnored != b.KeepIgnored || a.Title != b.Title || a.Body != b.Body || a.RequestID != b.RequestID ||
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
			if strings.TrimSpace(it.Title) == "" {
				conflicts = append(conflicts, deskConflictf(it.Key, p.DeskConflictInvalidReference,
					"new item needs a non-blank title"))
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
	// Create request identities must be unique within one authorization:
	// a duplicate would make the second create alias the first issue
	// (or fail after the first one already exists). The identity is the
	// per-item RequestID scoped to the stable series/item key; execution
	// re-verifies uniqueness against backend facts before writes.
	seenReq := map[string]string{}
	for _, it := range req.Items {
		if prior, dup := seenReq[it.RequestID]; dup {
			conflicts = append(conflicts, deskConflictf(it.Key, p.DeskConflictInvalidReference,
				"request_id duplicates item %q within this authorization", prior))
			continue
		}
		seenReq[it.RequestID] = it.Key
	}
	for _, key := range deskCycleKeys(req.Items) {
		conflicts = append(conflicts, deskConflictf(key, p.DeskConflictDependencyCycle,
			"item participates in a dependency cycle"))
	}
	return conflicts
}

// deskDepends reports whether deps already names key.
func deskDepends(deps []string, key string) bool {
	for _, d := range deps {
		if d == key {
			return true
		}
	}
	return false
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
	// The cross-series create-identity check and the atomic save are one
	// step under the per-project Desk lock: two concurrent submits of
	// different series of this project cannot both observe an unowned
	// RequestID and both claim it. Different projects key on different
	// locks and stay independent. The lock spans only local desk-state
	// reads and the save — no host or external I/O is run while held.
	unlockProject, err := s.lockDeskProject(ctx, req.Scope.Project)
	if err != nil {
		return p.DeskSubmitResult{}, fmt.Errorf("desk project lock: %w", err)
	}
	defer unlockProject()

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

	// Create request identities stay owned by their item across the
	// whole durable history of the series: a different key (including a
	// historical withdrawn one) reusing another item's RequestID would
	// make every later fact lookup, receipt and gate decision mistake
	// the new write for the old order. The SAME key reusing its own
	// historical RequestID — a withdrawn item re-authorized with the
	// identity it was first dispatched under — stays compatible and is
	// resolved to its own record, never to another item's.
	requestOwner := map[string]string{}
	for key, rec := range st.Items {
		if id := rec.Intent.RequestID; id != "" && requestOwner[id] == "" {
			requestOwner[id] = key
		}
		if rec.AttemptFacts != nil && rec.AttemptFacts.RequestID != "" && requestOwner[rec.AttemptFacts.RequestID] == "" {
			requestOwner[rec.AttemptFacts.RequestID] = key
		}
	}
	// The same identity must not be owned by ANOTHER series of this
	// project either: the host create marker (hash(project, requestID))
	// and the request receipt path carry no series component, so a
	// cross-series reuse would make fact recovery alias the two orders
	// (agreed with the execution worker). Sibling series are enumerated
	// from their durable state files, which name their own project and
	// series. An absent sibling state (a directory with no state.json —
	// the series never persisted anything) is a confirmed no-owner; an
	// existing but unreadable or corrupt sibling state is NOT treated as
	// confirmed absence — the submit fails so the caller can retry after
	// the facts are restored, rather than admitting an aliased identity.
	// A foreign state (different project) cannot own this project's
	// identities and is skipped.
	crossOwner := map[string]string{}
	deskDir := filepath.Join(s.root, "desk")
	entries, err := os.ReadDir(deskDir)
	if err != nil && !os.IsNotExist(err) {
		return p.DeskSubmitResult{}, fmt.Errorf("desk: sibling series scan: %w", err)
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		b, err := os.ReadFile(filepath.Join(deskDir, e.Name(), "state.json"))
		if err != nil {
			if os.IsNotExist(err) {
				// The series directory exists but never persisted a
				// state file: no authorized items, no owner.
				continue
			}
			return p.DeskSubmitResult{}, fmt.Errorf("desk: cannot read sibling series state %s; ownership unconfirmed: %w", e.Name(), err)
		}
		var other deskSeriesState
		if json.Unmarshal(b, &other) != nil {
			return p.DeskSubmitResult{}, fmt.Errorf("desk: sibling series state %s is corrupt; ownership unconfirmed", e.Name())
		}
		if other.Project != req.Scope.Project || other.Series == "" || other.Series == req.Scope.SeriesKey {
			continue
		}
		for key, rec := range other.Items {
			ids := []string{rec.Intent.RequestID}
			if rec.AttemptFacts != nil {
				ids = append(ids, rec.AttemptFacts.RequestID)
			}
			for _, id := range ids {
				if id != "" && crossOwner[id] == "" {
					crossOwner[id] = other.Series + "/" + key
				}
			}
		}
	}
	for _, it := range req.Items {
		if it.RequestID == "" {
			continue
		}
		if owner := requestOwner[it.RequestID]; owner != "" && owner != it.Key {
			return p.DeskSubmitResult{}, &deskValidationError{Conflicts: []p.DeskConflict{
				deskConflictf(it.Key, p.DeskConflictInvalidReference,
					"request_id %q already belongs to item %q in this series; a different item must not reuse it", it.RequestID, owner),
			}}
		}
		if owner := crossOwner[it.RequestID]; owner != "" {
			return p.DeskSubmitResult{}, &deskValidationError{Conflicts: []p.DeskConflict{
				deskConflictf(it.Key, p.DeskConflictInvalidReference,
					"request_id %q already belongs to item %q of another series; the create marker would alias the two series", it.RequestID, owner),
			}}
		}
	}

	// Merge the new authorization into the durable per-item records.
	// Items absent from the new revision are withdrawn: their durable
	// record stays (Withdrawn=true) so a removed prerequisite is always
	// resolvable from facts — an attempted one keeps its created facts
	// and ignore-label protection, a never-attempted one keeps only the
	// withdrawal marker and can never be created later. The withdrawn
	// intents also stay in History.
	inNew := map[string]bool{}
	for _, it := range req.Items {
		inNew[it.Key] = true
	}
	items := map[string]deskItemRecord{}
	for key, rec := range st.Items {
		if inNew[key] {
			continue
		}
		rec.Withdrawn = true
		items[key] = rec
	}
	for _, it := range req.Items {
		rec := deskItemRecord{Intent: it, State: p.DeskItemPending, DependsOn: append([]string(nil), it.DependsOn...)}
		prior, hadPrior := st.Items[it.Key]
		if hadPrior && (prior.IssueID != "" || prior.State == p.DeskItemUnknown ||
			prior.Attempt > 0 || prior.AttemptFacts != nil) {
			// The write already happened, was dispatched with an unknown
			// outcome (including one created before an earlier withdrawal),
			// or carries an admitted in-flight attempt (the execution worker
			// persists Attempt/AttemptRevision/AttemptFacts BEFORE the host
			// write, while the record may still read Pending): the known
			// number and the exact attempt identity are reused whatever the
			// new revision says, so no duplicate is ever created and a lost
			// response can never trigger a second create — even with a
			// changed RequestID or content, or after withdrawal and re-add.
			// The original attempted intent stays immutable on the record; a
			// changed new payload cannot rewrite the original write content
			// and only warns — DeskPrepare decides the item's fate from
			// facts. Attempt, AttemptRevision and AttemptFacts travel
			// verbatim so the write gate still admits exactly this
			// attempt's authorized write after the re-authorization.
			rec.State = prior.State
			rec.IssueID = prior.IssueID
			rec.Intent = prior.Intent
			rec.Intent.KeepIgnored = it.KeepIgnored
			rec.Attempt = prior.Attempt
			rec.AttemptRevision = prior.AttemptRevision
			rec.AttemptFacts = prior.AttemptFacts
			if prior.State == p.DeskItemUnknown || (prior.Attempt > 0 && prior.IssueID == "") {
				rec.Warnings = append(rec.Warnings,
					fmt.Sprintf("item %s has an admitted attempt with unknown outcome; facts must be checked before any retry", it.Key))
			}
			if !deskIntentEqual(prior.Intent, it) {
				rec.Warnings = append(rec.Warnings,
					fmt.Sprintf("created item re-authorized with changed content in revision %d; original write stays authoritative", req.Revision))
			}
		}
		if hadPrior {
			rec.Warnings = append(rec.Warnings, prior.Warnings...)
			if prior.Withdrawn {
				rec.Warnings = append(rec.Warnings,
					fmt.Sprintf("item %s was withdrawn and is re-authorized in revision %d", it.Key, req.Revision))
			}
		}
		items[it.Key] = rec
	}
	// Effective dependencies of a surviving item: the new revision's
	// payload is authoritative, EXCEPT that a removed prerequisite stays
	// a necessary prerequisite. Any edge a surviving item previously held
	// to a key withdrawn by this revision is preserved — whether the new
	// payload still names it or not — with a warning; DeskPrepare reports
	// the formal conflict and blocks the dependent. A withdrawn
	// never-attempted prerequisite never rejects the revision and never
	// lets the old write through: the edge is preserved and the dependent
	// is blocked until the scope is resolved.
	for _, it := range req.Items {
		rec := items[it.Key]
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
			rec.Warnings = append(rec.Warnings,
				fmt.Sprintf("prerequisite %s was withdrawn; dependency preserved", dep))
		}
		if prior, hadPrior := st.Items[it.Key]; hadPrior && !rec.Withdrawn {
			for _, dep := range prior.DependsOn {
				if inNew[dep] || deskDepends(rec.DependsOn, dep) {
					continue
				}
				wd, ok := items[dep]
				if !ok || !wd.Withdrawn {
					continue
				}
				rec.DependsOn = append(rec.DependsOn, dep)
				rec.Warnings = append(rec.Warnings,
					fmt.Sprintf("prerequisite %s was withdrawn and remains necessary; dependency preserved despite the new revision omitting it", dep))
			}
		}
		items[it.Key] = rec
	}
	// Preserved edges can form cycles the new payload alone would not
	// show — including through the frozen edges of withdrawn records that
	// a surviving item now depends on. The effective dependency graph,
	// restricted to what surviving items can reach, is validated before
	// any write.
	graph := map[string][]string{}
	for key, rec := range items {
		deps := make([]string, 0, len(rec.DependsOn))
		for _, dep := range rec.DependsOn {
			if _, ok := items[dep]; ok {
				deps = append(deps, dep)
			}
		}
		graph[key] = deps
	}
	reach := map[string]bool{}
	queue := make([]string, 0, len(req.Items))
	for _, it := range req.Items {
		queue = append(queue, it.Key)
	}
	for len(queue) > 0 {
		key := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		if reach[key] {
			continue
		}
		reach[key] = true
		queue = append(queue, graph[key]...)
	}
	var effective []p.DeskItemIntent
	for key := range reach {
		effective = append(effective, p.DeskItemIntent{Key: key, DependsOn: graph[key]})
	}
	for _, key := range deskCycleKeys(effective) {
		return p.DeskSubmitResult{}, &deskValidationError{Conflicts: []p.DeskConflict{
			deskConflictf(key, p.DeskConflictDependencyCycle,
				"item participates in a dependency cycle after preserved prerequisite edges"),
		}}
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
