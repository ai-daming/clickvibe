package server

// Desk execution for issue #955: DeskPrepare and DeskRelease.
//
// DeskPrepare validates the current revision's whole item set against
// backend facts BEFORE any write (pre-write DeskConflict findings), then
// creates the pending new items and confirms the reuse items,
// independently: items with no unresolved dependency run in parallel, one
// item's failure never blocks or releases another, and a dependent item is
// attempted only after its prerequisites carry exact issue IDs (its
// Depends-on reference is rendered from those real IDs). Every created
// ticket carries the temporary-ignore label from the creation write (#951
// CreateWithTemporaryIgnore), so nothing is claimable until DeskRelease
// removes the label per item after the durable associations and backend
// facts are verified.
//
// DeskRelease removes the temporary-ignore label of one item at a time,
// each only after verification against facts: before the FIRST removal of
// a call the exact complete persisted current association map sent by the
// trusted adapter is compared against the series' own durable records, the
// request receipt bound to the item's RequestID names exactly the recorded
// issue, the fresh backend readback carries the project's required label
// and every Depends-on reference of the item's prerequisites. Native
// links are established and verified across the group before any release.
// Requested holds stay protected. For the other items the
// removal itself re-verifies ownership through the existing #951
// fail-closed path (RemoveTemporaryIgnore). The release receipt is
// appended only after the readback confirms the label gone; a restart
// resumes with the remaining items and released items are never rebuilt.
//
// Fencing: every durable state transition runs under the series' shared
// per-series lock (lockSeries) — the same lock DeskSubmit uses — as one
// short load-modify-save with no host I/O held across it. Inside the
// closing transaction of an operation the state's current revision is
// re-checked, and a dispatched outcome is merged only when its immutable
// attempt identity (the item's request ID) still matches the current
// record. A newer accepted revision fences all later admissions of the
// old revision (they report stale-revision through a structured
// DeskError); an already dispatched operation may finish and its
// completed facts are merged by attempt identity, even onto a withdrawn
// record — which then keeps its ignore label and is only ever reported.
//
// Recovery: DeskPrepare with revision 0 recovers the Server's own
// authoritative current revision. Unknown write results are reconciled
// read-only from the immutable attempted facts (the persisted attempt's
// request marker); a withdrawn item is never created by reconciliation —
// its facts are adopted read-only or the item stays reported as unknown.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/host"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// deskScopeKnown verifies the scope names the bound series and carries the
// closure the series accepted first. Project and series mismatches are
// unknown-series errors; a closure mismatch is an authorization failure —
// neither is a business conflict, so both surface as errors the transport
// layer can reject on.
func deskScopeKnown(st *deskSeriesState, scope p.DeskScope) error {
	if st == nil || st.Project != scope.Project || st.Series != scope.SeriesKey {
		return os.ErrNotExist
	}
	if st.Auth == nil || st.Auth.Scope.Closure != scope.Closure {
		return fmt.Errorf("desk series %s was authorized by a different closure", st.Series)
	}
	return nil
}

// deskHasDependsOnRef reports whether the issue body names a Depends-on
// reference resolving to prereqID in the project, using the same line
// grammar the claim admission reads.
func deskHasDependsOnRef(body, project, prereqID string) bool {
	for _, ref := range dependencies(p.Issue{Body: body}) {
		if ref == project+"#"+prereqID || ref == "#"+prereqID {
			return true
		}
	}
	return false
}

// deskRenderBody renders one item's attempted-write body: the immutable
// intent body plus one Depends-on line naming the real issue numbers of the
// item's resolved prerequisites. A prerequisite without an exact ID is
// never rendered — the caller only attempts an item whose prerequisites all
// carry exact IDs.
func deskRenderBody(intent p.DeskItemIntent, ids map[string]string) string {
	var refs []string
	for _, dep := range intent.DependsOn {
		if id := ids[dep]; id != "" {
			refs = append(refs, "#"+id)
		}
	}
	if len(refs) == 0 {
		return intent.Body
	}
	return strings.TrimRight(intent.Body, "\n") + "\n\nDepends-on: " + strings.Join(refs, ", ")
}

// deskBounded truncates a diagnostic to a bounded single line.
func deskBounded(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.ReplaceAll(err.Error(), "\n", " ")
	if len(msg) > 240 {
		msg = msg[:240]
	}
	return msg
}

// deskTopoOrder splits the pending keys into dependency waves: wave n holds
// keys whose prerequisites all sit in earlier waves and already resolve to
// exact IDs. Keys outside the pending set never enter the plan. A cycle
// among pending keys (defensively re-checked here even though submit
// rejects one) yields no wave for the cyclic keys: they are reported, never
// written.
func deskTopoOrder(records map[string]deskItemRecord, ids map[string]string) [][]string {
	remaining := map[string]bool{}
	for key, rec := range records {
		if rec.State == p.DeskItemPending && !rec.Withdrawn {
			remaining[key] = true
		}
	}
	done := map[string]bool{}
	for key, id := range ids {
		// Only a confirmed state with an exact ID releases dependents; an
		// unknown result blocks them until facts confirm it.
		if id != "" {
			switch rec := records[key]; rec.State {
			case p.DeskItemCreated, p.DeskItemReused, p.DeskItemReleased:
				done[key] = true
			}
		}
	}
	var waves [][]string
	for len(remaining) > 0 {
		var wave []string
		for key := range remaining {
			ready := true
			// The effective persisted edges (deskItemRecord.DependsOn — old
			// edges survive newer requests that omit them) order the waves.
			for _, dep := range records[key].DependsOn {
				if !done[dep] {
					ready = false
					break
				}
			}
			if ready {
				wave = append(wave, key)
			}
		}
		if len(wave) == 0 {
			// Everything left waits on something that never resolves: a
			// cycle or an unknown-result prerequisite. Leave them
			// unattempted; their state and warnings say so.
			break
		}
		sort.Strings(wave)
		waves = append(waves, wave)
		for _, key := range wave {
			delete(remaining, key)
			done[key] = true
		}
	}
	return waves
}

// deskStaleError builds the structured stale-revision DeskError every
// fenced desk operation reports. The current revision travels so the
// caller converges instead of guessing.
func deskStaleError(revision, current p.DeskRevision) *p.DeskError {
	return &p.DeskError{Revision: current, Conflicts: []p.DeskConflict{{
		Reason: p.DeskConflictStaleRevision,
		Detail: fmt.Sprintf("revision %d is no longer current; the series is at revision %d", revision, current),
	}}}
}

// deskFlight tracks the create attempts that are currently dispatched
// (admitted, persisted, write still running or its recording pending), on
// this Server instance. It closes the one window the durable record alone
// cannot: a concurrent prepare must never re-admit an item whose write is
// still in flight, even when the backend's marker search misses (a Local
// store can hide a landed write; a laggy backend hides any). The registry
// is process- and instance-local by design: after a real restart it is
// empty and recovery settles the attempt read-only from the persisted
// AttemptFacts. It never blocks a new authorization or an independent
// item — only the one item whose attempt is active.
func deskFlightKey(project, series, key string) string {
	return deskSeriesID(project, series) + "/" + key
}

// deskFlightBegin registers the attempt under the registry lock. The lazy
// initialization of the map happens inside the same critical section: two
// series admitting their first concurrent items must never both observe a
// nil map outside the lock and silently reset each other's registrations.
// It is called from the admission transaction, while the series lock is
// held and BEFORE the durable save lands, so the persisted Unknown state
// can never become visible to another goroutine before the attempt is
// registered here (the registry lock itself nests safely under the
// series lock — they are distinct mutexes).
func (s *Server) deskFlightBegin(project, series, key string, attempt int) {
	s.deskFlightMu.Lock()
	defer s.deskFlightMu.Unlock()
	if s.deskFlight == nil {
		s.deskFlight = map[string]int{}
	}
	s.deskFlight[deskFlightKey(project, series, key)] = attempt
}

// deskFlightEnd removes the registration of exactly the named attempt: a
// finished attempt can never delete the registration of a newer attempt
// that admitted the same item while the older write was still running.
func (s *Server) deskFlightEnd(project, series, key string, attempt int) {
	s.deskFlightMu.Lock()
	defer s.deskFlightMu.Unlock()
	if s.deskFlight[deskFlightKey(project, series, key)] == attempt {
		delete(s.deskFlight, deskFlightKey(project, series, key))
	}
}

// deskFlightActive returns the attempt ordinal currently dispatched for
// the item on this Server, or 0 when none is.
func (s *Server) deskFlightActive(project, series, key string) int {
	s.deskFlightMu.Lock()
	defer s.deskFlightMu.Unlock()
	return s.deskFlight[deskFlightKey(project, series, key)]
}

// deskTransact runs one short durable state transition of the series
// under the shared per-series lock: fn reads the fresh state, mutates it
// in memory and must not perform host I/O; the mutated state is saved
// atomically before the lock is released. It is the ONLY way execution
// mutates desk state, so concurrent operations of one series merge their
// records instead of clobbering, and no state save can interleave with
// DeskSubmit's authorization write.
func (s *Server) deskTransact(ctx context.Context, project, series string, fn func(st *deskSeriesState)) error {
	return s.deskTransactOnSaveErr(ctx, project, series, fn, nil)
}

// deskTransactOnSaveErr is deskTransact with one addition: when the durable
// save fails, onSaveErr runs while the series lock is still held, before the
// next operation of the series can acquire the lock and act on the
// unpersisted state. A caller that mutated state inside fn can thereby undo
// its instance-level side effects in the same critical interval — a failed
// save consumes no persisted attempt ordinal, so an immediate retry of the
// same item re-reads Pending, re-admits and registers the very same ordinal,
// and any cleanup this attempt still owes must happen before that retry can
// even begin.
func (s *Server) deskTransactOnSaveErr(ctx context.Context, project, series string, fn func(st *deskSeriesState), onSaveErr func()) error {
	unlock, err := s.lockSeries(ctx, project, series)
	if err != nil {
		return err
	}
	defer unlock()
	st, err := s.loadDeskState(project, series)
	if err != nil {
		return err
	}
	fn(st)
	if err := s.saveDeskState(st); err != nil {
		if onSaveErr != nil {
			onSaveErr()
		}
		return err
	}
	return nil
}

// deskRead reads the series state under the shared per-series lock.
func (s *Server) deskRead(ctx context.Context, project, series string) (*deskSeriesState, error) {
	unlock, err := s.lockSeries(ctx, project, series)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return s.loadDeskState(project, series)
}

// DeskPrepare validates and reconciles the named revision and drives its
// pending items to created/reused state. Revision 0 is the recovery
// entry: the Server resolves and answers under its own authoritative
// current revision. A stale revision is refused with a structured
// DeskError before any write.
func (s *Server) DeskPrepare(ctx context.Context, scope p.DeskScope, revision p.DeskRevision) (p.DeskPrepareResult, error) {
	st, err := s.deskRead(ctx, scope.Project, scope.SeriesKey)
	if err != nil {
		return p.DeskPrepareResult{}, err
	}
	if scopeErr := deskScopeKnown(st, scope); scopeErr != nil {
		return p.DeskPrepareResult{}, scopeErr
	}
	if revision == 0 {
		// Recover-current: the Server is the single authority for what is
		// current; a restart or a superseded round never needs a locally
		// remembered revision.
		revision = st.Current
		if revision == 0 {
			return p.DeskPrepareResult{}, fmt.Errorf("desk series %s has no accepted revision to recover", scope.SeriesKey)
		}
	}
	if revision != st.Current {
		// Fenced: nothing is written, the current states travel inside the
		// structured conflict so the caller can converge instead of
		// guessing.
		return p.DeskPrepareResult{}, deskStaleError(revision, st.Current)
	}
	h := s.hosts[scope.Project]

	// Facts pass, before any write: verify reuse targets, collect the
	// exact IDs already known (created, reused, released items), and
	// reconcile unknown results from the attempted facts. Host reads run
	// outside the series lock; each confirmed fact is recorded in its own
	// short transaction.
	ids := map[string]string{}
	var conflicts []p.DeskConflict
	for key, rec := range st.Items {
		switch rec.State {
		case p.DeskItemCreated, p.DeskItemReused, p.DeskItemReleased:
			if rec.IssueID != "" {
				ids[key] = rec.IssueID
			}
		}
	}
	for key, rec := range st.Items {
		if rec.Withdrawn {
			if rec.State == p.DeskItemUnknown {
				// A withdrawn unknown result is reconciled read-only from
				// the immutable attempted facts; a withdrawn item is never
				// created and never released.
				if _, e := s.deskReconcileUnknown(ctx, scope.Project, scope.SeriesKey, key, revision); e != nil {
					conflicts = append(conflicts, p.DeskConflict{Key: key,
						Reason: p.DeskConflictInvalidReference,
						Detail: "the withdrawn item's facts could not be reconciled: " + deskBounded(e)})
				}
			}
			continue
		}
		switch rec.State {
		case p.DeskItemCreated, p.DeskItemReused, p.DeskItemReleased, p.DeskItemBlocked:
			continue
		}
		if rec.Intent.Kind == p.DeskItemReuse {
			current, e := h.Get(ctx, rec.Intent.ReuseIssueID)
			if e != nil {
				conflicts = append(conflicts, p.DeskConflict{Key: key, Reason: p.DeskConflictInvalidReference,
					Detail: "the reuse target could not be read from the backend; it was not confirmed"})
				continue
			}
			if current.Closed || current.ID == "" {
				conflicts = append(conflicts, p.DeskConflict{Key: key, Reason: p.DeskConflictInvalidReference,
					Detail: "the reuse target does not resolve to an open issue of this project"})
				continue
			}
			ids[key] = current.ID
			s.deskRecordItem(ctx, scope.Project, scope.SeriesKey, key, revision, func(rec *deskItemRecord) {
				rec.State, rec.IssueID = p.DeskItemReused, current.ID
			})
			continue
		}
		if rec.State == p.DeskItemUnknown {
			// An unknown write result is reconciled from the immutable
			// attempted facts before any retry: the marker search answers
			// whether the create landed. Reconciliation never creates a
			// withdrawn item and never re-writes an unknown intent.
			found, e := s.deskReconcileUnknown(ctx, scope.Project, scope.SeriesKey, key, revision)
			if e == nil && found {
				if rec2, ok := st.Items[key]; ok {
					ids[key] = rec2.IssueID
				}
				continue
			}
		}
	}
	// Re-read after the reuse pass so withdrawal decisions the caller made
	// meanwhile are honored in the conflict pass below.
	if st, err = s.deskRead(ctx, scope.Project, scope.SeriesKey); err != nil {
		return p.DeskPrepareResult{}, err
	}
	for key, rec := range st.Items {
		if rec.State != p.DeskItemPending || rec.Withdrawn {
			continue
		}
		blocked := false
		for _, dep := range rec.DependsOn {
			depRec, ok := st.Items[dep]
			if !ok {
				conflicts = append(conflicts, p.DeskConflict{Key: key, Reason: p.DeskConflictInvalidReference,
					Detail: "depends on key " + dep + " which is not part of this revision"})
				blocked = true
				continue
			}
			if depRec.Withdrawn {
				// The edge is never edited: the dependent stops with the
				// conflict instead of silently dropping the dependency.
				conflicts = append(conflicts, p.DeskConflict{Key: key, Reason: p.DeskConflictPrerequisiteRemoved,
					Detail: "depends on withdrawn item " + dep + "; the dependency is preserved and the item stops"})
				blocked = true
			}
		}
		if blocked {
			s.deskRecordItem(ctx, scope.Project, scope.SeriesKey, key, revision, func(rec *deskItemRecord) {
				if rec.State == p.DeskItemPending {
					rec.State = p.DeskItemBlocked
					rec.Warnings = []string{"a prerequisite was removed or is invalid; the item stopped before any write"}
				}
			})
		}
	}
	// Defensive cycle re-check over the still-pending graph.
	if cyc := deskFindCycle(st); cyc != "" {
		conflicts = append(conflicts, p.DeskConflict{Reason: p.DeskConflictDependencyCycle,
			Detail: "the dependency graph contains a cycle through " + cyc + "; no item of the cycle writes"})
	}

	// Create pass, wave by wave; independent items run concurrently.
	// Warnings — stale-revision fences and persistence failures alike —
	// are collected under a mutex: every non-empty warning is reported,
	// never dropped.
	plan := deskTopoOrder(st.Items, ids)
	var (
		warnMu sync.Mutex
		wg     sync.WaitGroup
	)
	for _, wave := range plan {
		for _, key := range wave {
			wg.Add(1)
			go func(key string) {
				defer wg.Done()
				fenced, warning := s.deskPrepareItem(ctx, scope, revision, key)
				if warning == "" {
					return
				}
				reason := p.DeskConflictInvalidReference
				if fenced {
					reason = p.DeskConflictStaleRevision
				}
				warnMu.Lock()
				defer warnMu.Unlock()
				conflicts = append(conflicts, p.DeskConflict{Key: key, Reason: reason, Detail: warning})
			}(key)
		}
		wg.Wait()
	}

	st, err = s.deskRead(ctx, scope.Project, scope.SeriesKey)
	if err != nil {
		return p.DeskPrepareResult{}, err
	}
	if st.Current != revision {
		// A newer revision was accepted while we worked: report it, keep
		// the already dispatched outcomes recorded by attempt identity.
		conflicts = append(conflicts, p.DeskConflict{Reason: p.DeskConflictStaleRevision,
			Detail: fmt.Sprintf("revision %d was superseded while preparing; the series is at revision %d", revision, st.Current)})
	}
	return p.DeskPrepareResult{Revision: st.Current, Items: deskSnapshotItems(st), Conflicts: conflicts}, nil
}

// deskReconcileUnknown resolves one unknown item against backend facts
// through the immutable attempted facts (the persisted attempt's request
// marker). A landed, still-ignored issue is adopted as created (the
// receipt is appended from the confirmed facts); anything else leaves the
// item unknown with its warning — an unknown intent never re-writes, and
// a withdrawn item is adopted read-only, never created and never
// released. found reports whether the item is now resolved.
func (s *Server) deskReconcileUnknown(ctx context.Context, project, series, key string, revision p.DeskRevision) (bool, error) {
	h := s.hosts[project]
	if h == nil {
		return false, errors.New("project not found")
	}
	// The attempt identity is read under the series lock: the request ID
	// the dispatch actually persisted, falling back to the intent's.
	requestID := ""
	if st, e := s.deskRead(ctx, project, series); e != nil {
		return false, e
	} else if cur, ok := st.Items[key]; ok {
		if cur.AttemptFacts != nil && cur.AttemptFacts.RequestID != "" {
			requestID = cur.AttemptFacts.RequestID
		} else {
			requestID = cur.Intent.RequestID
		}
	} else {
		return false, nil
	}
	found, foundOK, e := host.RecoverCreate(ctx, h, hash(project, requestID))
	if e != nil || !foundOK || found.ID == "" {
		if e != nil {
			return false, e
		}
		// A marker-search miss is a fact only when the backend's misses
		// are final; then nothing landed and the item may be retried.
		// Otherwise the result stays unconfirmed — never re-written.
		if host.CreateMissFinal(s.projects[project].Kind) {
			s.deskRecordItem(ctx, project, series, key, revision, func(r *deskItemRecord) {
				if r.State != p.DeskItemUnknown {
					return
				}
				if a := s.deskFlightActive(project, series, key); a > 0 && a == r.Attempt {
					// The recorded attempt is dispatched right now: its
					// outcome is simply not known yet, never a final miss.
					r.Warnings = []string{"the recorded attempt is still in flight; the marker miss is not a fact yet"}
					return
				}
				r.State = p.DeskItemPending
				r.Warnings = []string{"the marker search confirms nothing landed; the item may be attempted again"}
			})
		} else {
			s.deskRecordItem(ctx, project, series, key, revision, func(r *deskItemRecord) {
				if r.State == p.DeskItemUnknown {
					r.Warnings = []string{"the marker search cannot confirm the result; it stays unconfirmed — verify the backend"}
				}
			})
		}
		return false, nil
	}
	adopted := false
	err := s.deskTransact(ctx, project, series, func(st *deskSeriesState) {
		if st.Current != revision {
			return
		}
		cur := st.Items[key]
		if cur.State != p.DeskItemUnknown {
			return
		}
		if a := s.deskFlightActive(project, series, key); a > 0 && a == cur.Attempt {
			// The recorded attempt is still dispatched: its own recording
			// transaction settles the outcome; reconciliation stays out.
			return
		}
		cur.IssueID = found.ID
		if cur.Withdrawn {
			// Read-only reconciliation of a withdrawn item: the facts are
			// adopted, the item keeps its ignore label and is only ever
			// reported; it is never created again and never released.
			if hasTemporaryIgnore(found) {
				cur.State = p.DeskItemCreated
			}
			cur.Warnings = []string{"withdrawn item reconciled read-only from the attempted facts; it keeps its ignore label and is only reported"}
			adopted = true
		} else if hasTemporaryIgnore(found) {
			cur.State = p.DeskItemCreated
			cur.Warnings = nil
			adopted = true
			s.deskAppendReceiptLocked(st, p.DeskReceipt{
				Key: key, IssueID: found.ID, Op: p.DeskReceiptCreate, Revision: revision, At: time.Now(),
				Detail: "adopted from backend facts",
			})
		} else {
			cur.Warnings = []string{"the issue landed but its fresh read does not show " + p.TemporaryIgnoreLabel + "; it is not protected — verify the backend"}
		}
		st.Items[key] = cur
		st.Escrow = &deskEscrow{Revision: revision, Items: deskSnapshotItems(st), At: time.Now()}
	})
	if err != nil {
		return false, err
	}
	return adopted, nil
}

// deskFindCycle reports one key on a dependency cycle of still-pending,
// non-withdrawn items, or "" when none.
func deskFindCycle(st *deskSeriesState) string {
	const (
		white, grey, black = 0, 1, 2
	)
	color := map[string]int{}
	var visit func(key string) string
	visit = func(key string) string {
		rec, ok := st.Items[key]
		if !ok || rec.State != p.DeskItemPending || rec.Withdrawn {
			return ""
		}
		switch color[key] {
		case grey:
			return key
		case black:
			return ""
		}
		color[key] = grey
		// Cycle detection runs on the effective persisted edges, not the
		// request intent: an old edge kept by deskItemRecord.DependsOn is a
		// real dependency and must keep the graph acyclic.
		for _, dep := range rec.DependsOn {
			if c := visit(dep); c != "" {
				return c
			}
		}
		color[key] = black
		return ""
	}
	for key := range st.Items {
		if c := visit(key); c != "" {
			return c
		}
	}
	return ""
}

// deskPrepareItem creates one pending new item. Sequence per item:
//
//  1. Admission transaction under the series lock: the revision is still
//     current, the item is pending and its prerequisites carry exact IDs —
//     the immutable attempt (rendered body with the real Depends-on IDs,
//     the item's request ID) is persisted BEFORE any host write.
//  2. The host create runs with no lock held.
//  3. Recording transaction under the series lock: the current revision
//     is re-checked and the outcome is merged only when the attempt
//     identity (the item's request ID) still matches the current record —
//     a stale result can never overwrite a newer authorization, but the
//     completed facts of a dispatched operation are merged by identity,
//     even onto a withdrawn record (read-only for it).
//
// fenced reports whether a newer revision won while the item ran.
func (s *Server) deskPrepareItem(ctx context.Context, scope p.DeskScope, revision p.DeskRevision, key string) (fenced bool, warning string) {
	// 1. Admission: persist the attempt before the write.
	var body, title, requestID string
	var attemptOrdinal int
	admitted := false
	err := s.deskTransactOnSaveErr(ctx, scope.Project, scope.SeriesKey, func(st *deskSeriesState) {
		if st.Current != revision {
			return
		}
		rec, ok := st.Items[key]
		if !ok || rec.State != p.DeskItemPending || rec.Withdrawn {
			return
		}
		ids := deskConfirmedIDs(st)
		// Admission gates on the effective persisted edges (same source as
		// the topology, cycle and conflict passes), so a prerequisite kept
		// from an older authorization still blocks the write.
		for _, dep := range rec.DependsOn {
			if ids[dep] == "" {
				return
			}
		}
		body = deskRenderBody(rec.Intent, ids)
		title = rec.Intent.Title
		requestID = rec.Intent.RequestID
		admitted = true
		// The attempt identity the write gate checks: the ordinal is
		// persisted together with AttemptRevision and the immutable dispatch
		// facts BEFORE the gate is put into the host call's context, and
		// atomically with it the item leaves pending: while the write is in
		// flight its outcome is unconfirmed (unknown), so no concurrent
		// prepare can re-admit it and no miss can be mistaken for a fact.
		rec.Attempt++
		rec.AttemptRevision = revision
		rec.AttemptFacts = &deskAttempt{
			RequestID: requestID,
			Title:     title,
			Body:      body,
			StartedAt: time.Now(),
		}
		rec.State = p.DeskItemUnknown
		rec.Warnings = nil
		attemptOrdinal = rec.Attempt
		st.Items[key] = rec
		// Register the in-flight attempt inside the admission transaction's
		// synchronous interval, BEFORE the durable save lands: once the
		// persisted Unknown state is visible, this attempt is necessarily
		// registered, so a concurrent prepare (or a recovery) can never
		// mistake a backend search miss for the fact that nothing landed.
		s.deskFlightBegin(scope.Project, scope.SeriesKey, key, attemptOrdinal)
	}, func() {
		// The admission did not persist: unregister this attempt while the
		// series lock is still held. A failed save consumes no persisted
		// ordinal, so an immediate retry of the same item re-admits with the
		// very same ordinal — this cleanup must be done before that retry's
		// registration can exist, or it would delete the live one.
		s.deskFlightEnd(scope.Project, scope.SeriesKey, key, attemptOrdinal)
	})
	if err != nil {
		return false, "the attempt could not be persisted: " + deskBounded(err)
	}
	if !admitted {
		// Never admitted (fenced, blocked prerequisites or already done).
		return false, ""
	}
	// The dispatched write is in flight: while it runs, no other operation
	// may settle this item from a search miss. The deferred cleanup names
	// this attempt's identity, so it can never unregister a newer attempt
	// that admitted the same item while this write was running.
	defer s.deskFlightEnd(scope.Project, scope.SeriesKey, key, attemptOrdinal)

	// 2. The dispatched write, outside every lock. It replays the exact
	// attempted content persisted in step 1. The write gate travels in the
	// context: both backends re-check the durable authorization
	// immediately before the actual external write.
	writeCtx := p.WithDeskWriteGate(ctx, s.DeskWriteGateFor(scope.Project, scope.SeriesKey, revision, attemptOrdinal))
	issue, err := s.CreateWithTemporaryIgnore(writeCtx, scope.Project, title, body, requestID)

	// Recording: merge the completed facts by attempt identity, fenced
	// on the current authorization.
	e := s.deskTransact(ctx, scope.Project, scope.SeriesKey, func(st *deskSeriesState) {
		cur, ok := st.Items[key]
		if !ok || cur.Intent.RequestID != requestID ||
			cur.Attempt != attemptOrdinal || cur.AttemptRevision != revision {
			// Not the same write: the attempt identity (request ID plus the
			// exact Attempt/AttemptRevision pair) does not match the current
			// record, so nothing of this operation may be merged — a newer
			// attempt or a newer authorization owns the record. The
			// dispatched outcome stays in the request receipt and the next
			// prepare of the current revision reconciles it from facts.
			return
		}
		switch cur.State {
		case p.DeskItemCreated, p.DeskItemReused, p.DeskItemReleased:
			// A confirmed issue is never overwritten backwards.
			return
		}
		receipt := false
		superseded := st.Current != revision
		switch {
		case err == nil && issue.ID != "":
			cur.State, cur.IssueID = p.DeskItemCreated, issue.ID
			cur.Warnings = nil
			receipt = true
		case issue.ID != "":
			// A known issue travelled with the failure: the identity is kept,
			// the protection state is unverified — facts must be checked
			// before any retry, so the item is unknown, never re-written.
			cur.State = p.DeskItemUnknown
			if cur.IssueID == "" {
				cur.IssueID = issue.ID
			}
			cur.Warnings = []string{"the create result is not confirmed: " + deskBounded(err)}
		case err != nil && p.Preflight(err):
			// Definite pre-write failure: nothing landed, a retry may run the
			// whole create again.
			cur.State = p.DeskItemPending
			cur.Warnings = []string{"the create did not run: " + deskBounded(err)}
		default:
			cur.State = p.DeskItemUnknown
			cur.Warnings = []string{"the create result could not be confirmed: " + deskBounded(err)}
		}
		if superseded {
			// The completed facts of the dispatched operation are merged by
			// attempt identity even though a newer revision won: a created
			// issue keeps its real existence (a withdrawn record keeps its
			// Withdrawn flag, its ignore label and is only ever reported);
			// the merged record never claims a release.
			cur.Warnings = append(cur.Warnings,
				fmt.Sprintf("recorded from superseded revision %d's attempt under the same request identity; reconcile from the backend facts", revision))
			fenced = true
			warning = fmt.Sprintf("revision %d was superseded while preparing %s; the completed facts were merged by attempt identity", revision, key)
		}
		st.Items[key] = cur
		st.Escrow = &deskEscrow{Revision: st.Current, Items: deskSnapshotItems(st), At: time.Now()}
		if receipt {
			s.deskAppendReceiptLocked(st, p.DeskReceipt{
				Key: key, IssueID: issue.ID, Op: p.DeskReceiptCreate, Revision: revision, At: time.Now(),
			})
		}
	})
	if e != nil {
		return fenced, "the create outcome could not be persisted: " + deskBounded(e)
	}
	return fenced, warning
}

// deskConfirmedIDs collects the exact issue IDs of confirmed items only
// (created, reused or released): an unknown result never releases a
// dependent.
func deskConfirmedIDs(st *deskSeriesState) map[string]string {
	ids := map[string]string{}
	for key, rec := range st.Items {
		if rec.IssueID == "" {
			continue
		}
		switch rec.State {
		case p.DeskItemCreated, p.DeskItemReused, p.DeskItemReleased:
			ids[key] = rec.IssueID
		}
	}
	return ids
}

// deskSnapshotItems projects the series' per-item records into result
// items, in stable key order; withdrawn entries are marked as such so a
// caller can always distinguish what the current authorization no longer
// contains.
func deskSnapshotItems(st *deskSeriesState) []p.DeskItemResult {
	keys := make([]string, 0, len(st.Items))
	for key := range st.Items {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make([]p.DeskItemResult, 0, len(keys))
	for _, key := range keys {
		rec := st.Items[key]
		out = append(out, p.DeskItemResult{Key: key, State: rec.State, IssueID: rec.IssueID, Warnings: rec.Warnings, Withdrawn: rec.Withdrawn})
	}
	return out
}

// deskRecordItem applies fn to one item record in its own short series
// transaction, fenced on the current revision and never regressing a
// known issue ID. ok reports whether the record was written.
func (s *Server) deskRecordItem(ctx context.Context, project, series string, key string, revision p.DeskRevision, fn func(rec *deskItemRecord)) bool {
	ok := false
	err := s.deskTransact(ctx, project, series, func(st *deskSeriesState) {
		if st.Current != revision {
			return
		}
		rec, present := st.Items[key]
		if !present {
			return
		}
		keep := rec.IssueID
		fn(&rec)
		if rec.IssueID == "" {
			rec.IssueID = keep
		}
		// The effective dependency edges stay exactly as persisted:
		// deskItemRecord.DependsOn is the single source the release checks
		// read, and re-recording the item never rewrites it from the intent
		// (an old edge whose prerequisite a newer request omitted is a real
		// dependency of the created issue and must keep blocking).
		st.Items[key] = rec
		st.Escrow = &deskEscrow{Revision: revision, Items: deskSnapshotItems(st), At: time.Now()}
		ok = true
	})
	return err == nil && ok
}

// deskVerifyReleaseGroup checks every currently authorized item against
// backend facts, BEFORE any release subset runs: nothing unconfirmed may
// stay invisible — an item without an exact issue ID (pending, unknown
// result or blocked) fails the whole group with its own reason, a reuse
// item verifies its number resolves on the backend (it never had a create
// receipt and never enters a label write), a created item's durable
// request receipt must name exactly the recorded issue and its body must
// carry every confirmed prerequisite's Depends-on reference, and no
// direct prerequisite on the item's effective persisted dependency edges
// (deskItemRecord.DependsOn — old edges survive newer requests that omit
// them) may have been withdrawn. It returns per-key bounded failure
// warnings; an empty map means the whole group verified.
func (s *Server) deskVerifyReleaseGroup(ctx context.Context, st *deskSeriesState) map[string]string {
	fails := map[string]string{}
	h := s.hosts[st.Project]
	if h == nil {
		for key, rec := range st.Items {
			if !rec.Withdrawn && rec.State != p.DeskItemReleased {
				fails[key] = "the project's backend is unavailable; no item can be verified"
			}
		}
		return fails
	}
	pr := s.projects[st.Project]
	ids := deskResolvedIDs(st)
	for key, rec := range st.Items {
		if rec.Withdrawn || rec.State == p.DeskItemReleased {
			continue
		}
		for _, dep := range rec.DependsOn {
			if depRec, ok := st.Items[dep]; ok && depRec.Withdrawn {
				fails[key] = "prerequisite " + dep + " was withdrawn by the current authorization; the release is blocked"
				break
			}
		}
		if _, bad := fails[key]; bad {
			continue
		}
		if rec.IssueID == "" {
			switch rec.State {
			case p.DeskItemUnknown:
				fails[key] = "the item's write result is still unknown; reconcile it from the backend facts before any release"
			case p.DeskItemBlocked:
				fails[key] = "the item is blocked by an invalid or withdrawn prerequisite; it was never created"
			default:
				fails[key] = "the item has not been created yet and carries no issue number; nothing of this group may be released"
			}
			continue
		}
		current, e := h.Get(ctx, rec.IssueID)
		if e != nil {
			fails[key] = "the issue's current facts could not be read: " + deskBounded(e)
			continue
		}
		if current.ID != rec.IssueID {
			fails[key] = "the issue number no longer resolves to the recorded issue; reconcile from the backend facts"
			continue
		}
		if pr.RequiredLabel != "" && !hasRequiredLabel(pr, current) {
			fails[key] = "the fresh read lacks the required label"
			continue
		}
		if rec.State == p.DeskItemReused {
			// A reuse never received a create write of ours: there is no
			// create receipt to check and no ignore label to remove.
			continue
		}
		rcpt, rcptErr := deskRequestReceipt(s.root, st.Project, rec.Intent.RequestID)
		if rcptErr != nil {
			fails[key] = "no durable create record for this item's request; releasing without the original request credential risks an untraceable association"
			continue
		}
		if rcpt.Issue.ID != rec.IssueID {
			fails[key] = "the durable create record does not match the recorded issue"
			continue
		}
		if v, ok := h.(p.RequestMarkerVerifier); ok && !v.IssueHasRequestMarker(current, hash(st.Project, rec.Intent.RequestID)) {
			fails[key] = "the issue no longer carries this request's marker"
			continue
		}
		if rcpt.RemovePending && hasTemporaryIgnore(current) {
			fails[key] = "an earlier removal is unconfirmed and the label is present"
			continue
		}
		if rcpt.IgnoreRemoved && hasTemporaryIgnore(current) {
			fails[key] = "the ignore label was applied again after release"
			continue
		}
		// Every applicable repository fact is verified BEFORE any release
		// state, in every path: the body's Depends-on references are
		// checked even when this request's own removal already landed, so
		// an externally deleted dependency can never let the first issue
		// through on the strength of its persisted release credential.
		depFail := ""
		for _, dep := range rec.DependsOn {
			if depID := ids[dep]; depID != "" && !deskHasDependsOnRef(current.Body, st.Project, depID) {
				depFail = "the issue body does not carry the Depends-on reference to prerequisite " + dep
				break
			}
		}
		if depFail != "" {
			fails[key] = depFail
			continue
		}
		if current.Closed || !slices.Equal(nativeRefs(pr, current.Body), nativeRefs(pr, deskRenderBody(rec.Intent, ids))) {
			fails[key] = "issue closed or direct dependencies changed since authorization"
			continue
		}
		if !hasTemporaryIgnore(current) {
			if rcpt.RemovePending && !rec.Intent.KeepIgnored {
				// The removal was dispatched. Reconcile the fresh absence
				// under the request lock before recording a release.
				continue
			}
			if rcpt.IgnoreRemoved {
				// This request's own removal already landed and its
				// readback confirmed the absence (the desk release receipt
				// may never have persisted, e.g. a crash before the
				// append): a legitimate recovery, verified by the original
				// attempt's persisted release credential — after every
				// other repository fact checked above.
				continue
			}
			fails[key] = "the fresh read no longer carries " + p.TemporaryIgnoreLabel + " and this request has no confirmed removal; the label was changed outside the desk flow — verify the backend"
		}
	}
	return fails
}

// DeskRelease removes the temporary-ignore label of the named items, each
// only after the durable associations and backend facts verify. Revision
// 0 recovers the current revision; a stale revision is refused with a
// structured DeskError before any removal.
func (s *Server) DeskRelease(ctx context.Context, req p.DeskReleaseRequest) (p.DeskReleaseResult, error) {
	// Serialize release attempts for this series, without blocking newer
	// authorization revisions during host I/O.
	unlock, err := s.leaseItem(ctx, req.Scope.Project, req.Scope.SeriesKey, "release")
	if err != nil {
		return p.DeskReleaseResult{}, err
	}
	defer unlock()
	st, err := s.deskRead(ctx, req.Scope.Project, req.Scope.SeriesKey)
	if err != nil {
		return p.DeskReleaseResult{}, err
	}
	if scopeErr := deskScopeKnown(st, req.Scope); scopeErr != nil {
		return p.DeskReleaseResult{}, scopeErr
	}
	revision := req.Revision
	if revision == 0 {
		revision = st.Current
		if revision == 0 {
			return p.DeskReleaseResult{}, fmt.Errorf("desk series %s has no accepted revision to recover", req.Scope.SeriesKey)
		}
	}
	if revision != st.Current {
		// Fenced: nothing is removed, no label is touched.
		return p.DeskReleaseResult{}, deskStaleError(revision, st.Current)
	}

	// Before the FIRST removal of this call: when the trusted adapter
	// sends its persisted current association map, it must match the
	// series' own durable records exactly — every current, non-withdrawn
	// item with a confirmed issue ID is present with the exact same issue
	// and no unknown or conflicting entry exists. A mismatch refuses the
	// whole call before any label is touched. The whole-group fact
	// verification below checks the Server's own durable associations
	// regardless.
	refused := false
	expected := map[string]string{}
	for key, rec := range st.Items {
		if rec.Withdrawn || rec.IssueID == "" {
			continue
		}
		switch rec.State {
		case p.DeskItemCreated, p.DeskItemReused, p.DeskItemReleased:
			expected[key] = rec.IssueID
		}
	}
	if len(req.Associations) > 0 {
		exact := len(expected) == len(req.Associations)
		for k, v := range expected {
			if req.Associations[k] != v {
				exact = false
				break
			}
		}
		if !exact {
			refused = true
		}
	}

	// Whole-group fact verification before ANY release subset: every
	// currently authorized item still holding its ignore label is checked
	// against the backend — the issue number resolves on this project's
	// host and carries the required label, its durable request receipt
	// names exactly the recorded issue, every confirmed prerequisite's
	// Depends-on reference is present in its body, and no direct
	// prerequisite was withdrawn by the current authorization. Any group
	// failure refuses the whole call before any label is touched.
	groupFails := s.deskVerifyReleaseGroup(ctx, st)
	if !refused && len(groupFails) == 0 {
		if key, e := s.deskNativeDependencies(ctx, st); e != nil {
			groupFails[key] = "工单依赖未确认，保留忽略标签：" + deskBounded(e)
		} else if _, ok := s.hosts[st.Project].(p.IssueDependencyHost); ok {
			groupFails = s.deskVerifyReleaseGroup(ctx, st)
		}
	}
	if len(groupFails) > 0 {
		refused = true
	}

	if refused {
		// Name every group failure so the caller sees the full unconfirmed
		// set, not only the keys it asked about.
		failedKeys := make([]string, 0, len(groupFails))
		for k := range groupFails {
			failedKeys = append(failedKeys, k)
		}
		sort.Strings(failedKeys)
		groupNote := ""
		if len(failedKeys) > 0 {
			parts := make([]string, 0, len(failedKeys))
			for _, k := range failedKeys {
				parts = append(parts, k+": "+groupFails[k])
			}
			groupNote = "whole-group fact check failed (" + strings.Join(parts, "; ") + ")"
		} else {
			groupNote = "the persisted current association map does not match the series' durable records exactly"
		}
		items := make([]p.DeskItemResult, 0, len(req.Keys))
		for _, key := range req.Keys {
			rec, ok := st.Items[key]
			res := p.DeskItemResult{Key: key, State: p.DeskItemUnknown,
				Warnings: []string{groupNote + "; no label was touched"}}
			if ok {
				res.State, res.IssueID, res.Withdrawn = rec.State, rec.IssueID, rec.Withdrawn
				if warn, bad := groupFails[key]; bad {
					res.Warnings = []string{warn}
				}
			}
			items = append(items, res)
		}
		return p.DeskReleaseResult{Revision: revision, Items: items}, nil
	}

	knownReceipts, _, err := s.deskLoadReceipts(req.Scope.Project, req.Scope.SeriesKey)
	if err != nil {
		return p.DeskReleaseResult{}, err
	}
	released := map[string]bool{}
	for _, r := range knownReceipts {
		if r.Op == p.DeskReceiptRelease && r.Revision == revision {
			released[r.Key] = true
		}
	}

	items := make([]p.DeskItemResult, 0, len(req.Keys))
	var outReceipts []p.DeskReceipt
	stopped := false
	for _, key := range req.Keys {
		rec := st.Items[key]
		if stopped {
			items = append(items, p.DeskItemResult{Key: key, State: rec.State, IssueID: rec.IssueID, Withdrawn: rec.Withdrawn, Warnings: []string{"a previous removal was not confirmed; no further release attempted"}})
			continue
		}
		res, rc := s.deskReleaseItem(ctx, req.Scope, revision, key, released[key])
		items = append(items, res)
		if rc != nil {
			outReceipts = append(outReceipts, *rc)
		}
		if res.State != p.DeskItemReleased && res.State != p.DeskItemReused && !res.KeptIgnored {
			stopped = true
		}
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Key < items[j].Key })
	return p.DeskReleaseResult{Revision: revision, Items: items, Receipts: outReceipts}, nil
}

// deskReleaseItem releases one item after verifying the durable
// association and the backend facts. All host I/O runs outside the series
// lock; each durable transition is a short series transaction fenced on
// the current authorization.
func (s *Server) deskReleaseItem(ctx context.Context, scope p.DeskScope, revision p.DeskRevision, key string, alreadyReleased bool) (p.DeskItemResult, *p.DeskReceipt) {
	st, err := s.deskRead(ctx, scope.Project, scope.SeriesKey)
	if err != nil {
		return p.DeskItemResult{Key: key, State: p.DeskItemUnknown,
			Warnings: []string{"the series state could not be read: " + deskBounded(err)}}, nil
	}
	rec, ok := st.Items[key]
	if !ok {
		return p.DeskItemResult{Key: key, State: p.DeskItemUnknown,
			Warnings: []string{"unknown key for this series"}}, nil
	}
	res := p.DeskItemResult{Key: key, State: rec.State, IssueID: rec.IssueID, Withdrawn: rec.Withdrawn}
	if rec.Withdrawn {
		// A withdrawn ticket keeps its ignore label and its recorded
		// outcome: never released, never closed, never deleted.
		res.Warnings = append(res.Warnings, "the item was withdrawn; it keeps its ignore label and is left untouched")
		return res, nil
	}
	if alreadyReleased || rec.State == p.DeskItemReleased {
		res.State = p.DeskItemReleased
		return res, nil
	}
	if rec.State == p.DeskItemReused {
		// A reuse never carried the ignore label and never gets a create
		// receipt: no label write, no receipt — the reused issue follows
		// the ordinary claim rules already, and its recorded state stays.
		current, e := s.hosts[scope.Project].Get(ctx, rec.IssueID)
		if e != nil || current.ID != rec.IssueID || current.Closed {
			res.Warnings = append(res.Warnings, "the reuse target could not be confirmed on the backend; nothing was touched")
			return res, nil
		}
		res.Warnings = append(res.Warnings, "reused issue: already claimable by the ordinary rules; no label write and no receipt")
		return res, nil
	}
	if rec.State != p.DeskItemCreated && rec.State != p.DeskItemReused {
		res.Warnings = append(res.Warnings, "the item is not confirmed created or reused; nothing was released")
		return res, nil
	}
	if rec.IssueID == "" {
		res.Warnings = append(res.Warnings, "the item has no confirmed issue ID; nothing was released")
		return res, nil
	}

	// Durable association: the request receipt bound to the item's
	// RequestID must name exactly the recorded issue. One read serves the
	// association check and the release credential below.
	rcpt, rcptErr := deskRequestReceipt(s.root, scope.Project, rec.Intent.RequestID)
	if rcptErr != nil {
		res.Warnings = append(res.Warnings, "no durable create record for this item's request; the label was left unchanged")
		return res, nil
	}
	if rcpt.Issue.ID != rec.IssueID {
		res.Warnings = append(res.Warnings, "the durable create record does not match the recorded issue; the label was left unchanged")
		return res, nil
	}

	// Backend facts, fresh read: the issue must belong to this project's
	// host and carry the required label, or the item stays ignored.
	h := s.hosts[scope.Project]
	current, e := h.Get(ctx, rec.IssueID)
	if e != nil {
		res.Warnings = append(res.Warnings, "the issue's current facts could not be read; the label was left unchanged: "+deskBounded(e))
		return res, nil
	}
	pr := s.projects[scope.Project]
	if pr.RequiredLabel != "" && !hasRequiredLabel(pr, current) {
		res.Warnings = append(res.Warnings, "the fresh read lacks the required label; the label was left unchanged")
		return res, nil
	}
	// Every prerequisite's Depends-on reference is verified BEFORE any
	// release recording, in every path — including the recovery below:
	// a dependency deleted externally must never let the first issue be
	// recorded released on the strength of its persisted credential.
	ids := deskResolvedIDs(st)
	for _, dep := range rec.DependsOn {
		if depID := ids[dep]; depID != "" && !deskHasDependsOnRef(current.Body, scope.Project, depID) {
			res.Warnings = append(res.Warnings, "the issue body does not carry the Depends-on reference to prerequisite "+dep+"; the label was left unchanged")
			return res, nil
		}
	}
	if !hasTemporaryIgnore(current) && !(rcpt.RemovePending && !rec.Intent.KeepIgnored) {
		if rcpt.IgnoreRemoved {
			// This request's own removal already landed and its readback
			// confirmed the absence (the desk release receipt may never
			// have persisted): the recovery records the release from the
			// persisted credential and the fresh facts — no write. Every
			// other repository fact has been verified above.
			out, rcOut := s.deskRecordReleaseOutcome(ctx, scope, revision, key, rec.Intent.RequestID, current)
			return out, rcOut
		}
		res.Warnings = append(res.Warnings, "the fresh read no longer carries "+p.TemporaryIgnoreLabel+" and this request has no confirmed removal; the label was changed outside the desk flow — verify the backend; the label was left unchanged")
		return res, nil
	}

	if rec.Intent.KeepIgnored {
		if st.Current != revision {
			res.Warnings = append(res.Warnings, "the authorization changed before hold confirmation")
			return res, nil
		}
		res.KeptIgnored = true
		return res, nil
	}
	// The removal itself re-verifies ownership through the existing #951
	// fail-closed path and reads back fresh. The shared write gate travels
	// in the context: both backends re-check the durable authorization
	// (current revision, not withdrawn) immediately before the actual
	// label removal.
	releaseCtx := p.WithDeskWriteGate(ctx, s.DeskWriteGateFor(scope.Project, scope.SeriesKey, revision, 0))
	released, e := s.RemoveTemporaryIgnore(releaseCtx, scope.Project, rec.IssueID, rec.Intent.RequestID)
	if e != nil {
		if released.ID == rec.IssueID {
			res.IssueID = released.ID
		}
		res.Warnings = append(res.Warnings, "ignore label removal not confirmed: "+deskBounded(e))
		return res, nil
	}
	return s.deskRecordReleaseOutcome(ctx, scope, revision, key, rec.Intent.RequestID, released)
}

// deskRequestReceipt reads the durable request receipt of one desk item's
// create request. The receipt's IgnoreRemoved flag is the original
// attempt's persisted release credential: it is set only after THIS
// request's removal landed and a fresh readback confirmed the absence.
func deskRequestReceipt(root, project, requestID string) (requestReceipt, error) {
	data, e := os.ReadFile(deskReceiptPath(root, project, requestID))
	if e != nil {
		return requestReceipt{}, e
	}
	var rcpt requestReceipt
	if e := json.Unmarshal(data, &rcpt); e != nil {
		return requestReceipt{}, e
	}
	return rcpt, nil
}

// deskResolvedIDs collects the exact issue IDs the series currently knows.
func deskResolvedIDs(st *deskSeriesState) map[string]string {
	ids := map[string]string{}
	for key, rec := range st.Items {
		if rec.IssueID != "" {
			ids[key] = rec.IssueID
		}
	}
	return ids
}

// deskRecordReleaseOutcome merges one completed release (already verified
// by the fresh readback) into the series state by attempt identity. It is
// the single recording path for both the ordinary removal and the recovery
// of a removal whose receipt never persisted.
func (s *Server) deskRecordReleaseOutcome(ctx context.Context, scope p.DeskScope, revision p.DeskRevision, key, requestID string, released p.Issue) (p.DeskItemResult, *p.DeskReceipt) {
	rc := p.DeskReceipt{Key: key, IssueID: released.ID, Op: p.DeskReceiptRelease, Revision: revision, At: time.Now()}
	out := p.DeskItemResult{Key: key, State: p.DeskItemReleased, IssueID: released.ID}
	var rcOut *p.DeskReceipt = &rc
	e := s.deskTransact(ctx, scope.Project, scope.SeriesKey, func(stNow *deskSeriesState) {
		cur, ok := stNow.Items[key]
		if !ok || cur.Intent.RequestID != requestID {
			// The attempt identity does not match the current record: a
			// newer authorization owns this key. The dispatched removal may
			// have landed on the backend — its fact stays in the request
			// receipt and the new revision's recovery reconciles it; it
			// must not be recorded onto a record it does not belong to.
			if ok {
				out.State, out.IssueID = cur.State, cur.IssueID
			}
			out.Warnings = append(out.Warnings,
				fmt.Sprintf("revision %d was superseded while the release ran; the outcome was not recorded — reconcile from the backend facts", revision))
			rcOut = nil
			return
		}
		superseded := stNow.Current != revision
		cur.State, cur.IssueID, cur.Warnings = p.DeskItemReleased, released.ID, nil
		if superseded {
			// The completed operation's fact is merged by attempt identity
			// even though a newer revision won: the label removal really
			// happened on the backend, so the record and the receipt keep
			// it, visibly marked as recorded from the superseded revision.
			cur.Warnings = []string{
				fmt.Sprintf("released from superseded revision %d's operation under the same request identity; verified by the readback", revision)}
			out.Warnings = append(out.Warnings, cur.Warnings[0])
		}
		stNow.Items[key] = cur
		stNow.Escrow = &deskEscrow{Revision: stNow.Current, Items: deskSnapshotItems(stNow), At: time.Now()}
		s.deskAppendReceiptLocked(stNow, rc)
	})
	if e != nil {
		return out, nil
	}
	return out, rcOut
}
