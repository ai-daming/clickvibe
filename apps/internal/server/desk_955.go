package server

// Desk capability state shell for issue #955, wave 1.
//
// This file lands the storage boundary, the revision fence and the exact
// Desk method signatures on Server. It contains no business
// implementation: DeskSubmit, DeskPrepare and DeskRelease return
// errDeskPending until the wave-2 workers land them. No existing
// production entry point changes.
//
// Ownership map for the follow-up workers (each owns one file area):
//
//   - Server authorization/persistence worker: fill DeskSubmit — CAS
//     check under lockSeries, persist the deskAuthorization and the full
//     deskSeriesState via saveDeskState BEFORE any host write, assign the
//     revision, keep prior authorizations in History.
//   - Server execution worker: fill DeskPrepare and DeskRelease —
//     validation before writes (DeskConflict), unknown-result
//     reconciliation from facts, and ignore-label release only after the
//     Connector's durable current associations match the revision, with
//     DeskReceipts appended via appendDeskReceipt. Take leaseItem per
//     item mutation and re-check state.revision == the operated revision
//     inside the lease (stale-revision fence); a newer accepted revision
//     fences later old operations, an already dispatched operation may
//     finish and be reconciled.
//   - Connector/intakeapi adapter worker: expose the three calls through
//     the Connector's trusted closure scope (p.DeskScope.Closure) only;
//     never accept Intake-asserted project/conversation/identity. Old
//     endpoints stay untouched.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// errDeskPending marks Desk methods whose implementation is a later wave.
// It is the shared protocol sentinel so the intakeapi adapter can map it to
// "capability not enabled" without importing the server package. Callers
// must treat it as "capability not enabled", never as failure of an
// authorized write.
var errDeskPending = p.ErrDeskNotEnabled

// deskAuthorization is the persisted current authorization of one series:
// the exact accepted revision, its full immutable item intents and the
// trusted Connector closure it came from. It is written before any host
// write so a restart always knows what was authorized even when nothing
// was created yet.
type deskAuthorization struct {
	Revision   p.DeskRevision     `json:"revision"`
	Scope      p.DeskScope        `json:"scope"`
	Items      []p.DeskItemIntent `json:"items"`
	AcceptedAt time.Time          `json:"accepted_at"`
}

// deskItemRecord is one item's durable state within the series: its
// immutable intent, its current phase and the exact issue ID once a
// backend readback confirmed one. IssueID is never filled from a write
// response alone.
type deskItemRecord struct {
	Intent    p.DeskItemIntent `json:"intent"`
	State     p.DeskItemState  `json:"state"`
	IssueID   string           `json:"issue_id,omitempty"`
	DependsOn []string         `json:"depends_on,omitempty"`
	Warnings  []string         `json:"warnings,omitempty"`
	// Withdrawn marks an item that the current authorization no longer
	// contains. Every withdrawn item keeps its durable record so removed
	// prerequisites stay resolvable from facts: a withdrawn created item
	// keeps its ignore label and recorded facts and is only ever
	// reported, never closed or deleted; a withdrawn never-attempted item
	// keeps only the withdrawal marker (its intent stays in History) and
	// can never be created later.
	Withdrawn bool `json:"withdrawn,omitempty"`
	// Attempt identifies the in-flight write attempt: the ordinal the
	// desk execution persists (together with AttemptRevision) immediately
	// before it puts the write gate into the host call's context, 0 when
	// no write is in flight. This is the minimal contract with the
	// execution worker (DeskPrepare/DeskRelease): the pair lets the
	// write gate distinguish THIS attempt's authorized write from a
	// pending attempt whose outcome is unknown (a restart-pending 待查
	// state), which may only be settled by read-only facts and can never
	// rewrite. After a restart the worker must reconcile the facts first;
	// a re-write is a new attempt with a new ordinal only after the item
	// left the unknown state.
	Attempt         int            `json:"attempt,omitempty"`
	AttemptRevision p.DeskRevision `json:"attempt_revision,omitempty"`
	// AttemptFacts is the immutable dispatch record persisted together
	// with Attempt/AttemptRevision BEFORE the host write: the exact item
	// request identity and the rendered body (title, body with the real
	// Depends-on references) the write dispatches. Recovery reconciles an
	// interrupted attempt from these facts; a recording transaction merges
	// a completed outcome only when the attempt identity still matches the
	// current record, so a concurrent operation or a newer authorization
	// can never overwrite an attempt record.
	AttemptFacts *deskAttempt `json:"attempt_facts,omitempty"`
}

// deskAttempt is the immutable dispatch record of one create attempt,
// kept in deskItemRecord.AttemptFacts. The attempt's revision travels in
// deskItemRecord.AttemptRevision — the single source of the pair the
// write gate checks.
type deskAttempt struct {
	RequestID string    `json:"request_id"`
	Title     string    `json:"title"`
	Body      string    `json:"body"`
	StartedAt time.Time `json:"started_at"`
}

// deskEscrow snapshots the phase results of one revision, separately from
// receipts: escrow answers "what does the Server currently believe",
// receipts answer "what was durably confirmed on the backend". Recovery
// compares the two instead of trusting either alone.
type deskEscrow struct {
	Revision p.DeskRevision     `json:"revision"`
	Items    []p.DeskItemResult `json:"items"`
	At       time.Time          `json:"at"`
}

// deskSeriesState is the whole durable state of one series: the current
// revision, the current authorization, known prior authorizations
// (History), per-item records, the latest escrow snapshot and the file
// offset of the receipt log.
type deskSeriesState struct {
	Project string                    `json:"project"`
	Series  string                    `json:"series"`
	Current p.DeskRevision            `json:"current"`
	Auth    *deskAuthorization        `json:"auth,omitempty"`
	History []deskAuthorization       `json:"history,omitempty"`
	Items   map[string]deskItemRecord `json:"items"`
	Escrow  *deskEscrow               `json:"escrow,omitempty"`
	// Closure is the immutable scoped credential binding: the series key
	// accepts submits only from the closure of its first accepted submit.
	// Persisted so the binding survives restarts.
	Closure string `json:"closure,omitempty"`
	// ReceiptsCount is the number of receipts in receipts.json; the log
	// itself is append-only so a torn append can be detected and cut.
	ReceiptsCount int `json:"receipts_count"`
}

// deskSeriesID is the stable on-disk identity of one bound series: the
// project binding is part of the identity, so a series key can never be
// rebound to another project.
func deskSeriesID(project, series string) string {
	return hash("desk", project, series)
}

func (s *Server) deskDir(project, series string) string {
	return filepath.Join(s.root, "desk", deskSeriesID(project, series))
}

func (s *Server) deskStatePath(project, series string) string {
	return filepath.Join(s.deskDir(project, series), "state.json")
}

// deskReceiptsPath is the append-only per-item create/release receipt log,
// kept separately from state.json and escrow.json so a confirmed receipt
// survives even when the in-memory phase snapshot is lost.
func (s *Server) deskReceiptsPath(project, series string) string {
	return filepath.Join(s.deskDir(project, series), "receipts.json")
}

// loadDeskState reads the series state. os.ErrNotExist means the series
// was never bound; any other error is reported as-is (never swallowed).
func (s *Server) loadDeskState(project, series string) (*deskSeriesState, error) {
	b, err := os.ReadFile(s.deskStatePath(project, series))
	if err != nil {
		return nil, err
	}
	var st deskSeriesState
	if err := json.Unmarshal(b, &st); err != nil {
		return nil, fmt.Errorf("desk state %s: %w", deskSeriesID(project, series), err)
	}
	return &st, nil
}

// saveDeskState atomically replaces the series state via the Server's
// ordinary atomic write path. Callers must hold lockSeries.
func (s *Server) saveDeskState(st *deskSeriesState) error {
	if err := os.MkdirAll(s.deskDir(st.Project, st.Series), 0o700); err != nil {
		return fmt.Errorf("desk dir %s: %w", deskSeriesID(st.Project, st.Series), err)
	}
	return s.atomicWrite(s.deskStatePath(st.Project, st.Series), st)
}

// appendDeskReceipt and the append-only receipts log are implemented in
// desk_955_execution.go, as part of the series transactions of the
// execution worker.

// deskFence is the revision fence boundary. There is deliberately no
// finer-grained state lock:
//
//   - lockSeries keys on (project, series) and is held by EVERY durable
//     desk state transaction — DeskSubmit's authorization CAS and every
//     execution load-modify-save (admission, result recording, receipt
//     append) — as one short transition with no host I/O held across it.
//     This makes an old operation structurally unable to interleave its
//     save with a newer authorization's save.
//   - DeskSubmit additionally holds lockDeskProject, one lock per
//     project, across the cross-series create-identity scan and the
//     atomic save. Two different series of the same project submitting
//     concurrently both scan sibling state and both save under that one
//     lock, so only one of them can observe an unowned RequestID and
//     claim it — the check and the durable write are one atomic step.
//     Different projects still key on distinct locks and stay fully
//     independent. The lock is taken only after the series lock, is
//     held by no other code path, and spans only local desk-state reads
//     and the existing saveDeskState — never host or external I/O.
//   - Independent host creates of different items run concurrently
//     outside the lock; they fence against a newer accepted revision by
//     re-checking the current revision and matching the immutable attempt
//     identity inside their own recording transaction, so an already
//     dispatched operation may finish and be reconciled while later old
//     operations are refused.
//
// Lock order: lockSeries first, then lockDeskProject (DeskSubmit only);
// a transaction never nests any other lock. No path takes lockDeskProject
// and then a series lock, so the two cannot cycle.
type deskFence interface {
	leaseItem(ctx context.Context, project, series, key string) (func(), error)
	lockSeries(ctx context.Context, project, series string) (func(), error)
	lockDeskProject(ctx context.Context, project string) (func(), error)
}

// leaseItem implements deskFence.lesseeItem on the existing keyed locks.
func (s *Server) leaseItem(ctx context.Context, project, series, key string) (func(), error) {
	return s.lockKey(ctx, lockKey{project: project, kind: lockKindDeskItem, id: deskSeriesID(project, series) + "/" + key}, false)
}

// lockSeries implements deskFence.lockSeries on the existing keyed locks.
func (s *Server) lockSeries(ctx context.Context, project, series string) (func(), error) {
	return s.lockKey(ctx, lockKey{project: project, kind: lockKindDeskSeries, id: deskSeriesID(project, series)}, false)
}

// lockDeskProject implements deskFence.lockDeskProject. It keys on the
// project alone: two series of one project serialize their cross-series
// identity admission, while different projects hold different keys and
// never block each other.
func (s *Server) lockDeskProject(ctx context.Context, project string) (func(), error) {
	return s.lockKey(ctx, lockKey{project: project, kind: lockKindDeskProject}, false)
}

// DeskSubmit is implemented in desk_955_authorization.go; the signature
// here is the agreed final contract.

// DeskPrepare and DeskRelease are implemented in desk_955_execution.go.
