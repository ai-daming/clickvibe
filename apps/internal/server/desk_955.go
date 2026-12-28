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

// appendDeskReceipt appends one confirmed receipt to the receipts log.
// Callers must hold the item's lease; wave 2 implements the bounded,
// torn-append-tolerant append.
func (s *Server) appendDeskReceipt(project, series string, r p.DeskReceipt) error {
	return errDeskPending
}

// deskFence is the revision fence boundary, kept as small as possible.
// There is deliberately no lock that serializes independent creates:
//
//   - leaseItem keys on (project, series, item key): the same item
//     serializes across retries, different items proceed in parallel.
//   - lockSeries keys on (project, series): it is held only by a
//     submit/authorize that reads and advances the current revision
//     (CAS). Item mutations never take it; they fence against a newer
//     accepted revision by re-checking the revision inside their own
//     item lease instead, so an already dispatched operation may finish
//     and be reconciled while later old operations are refused.
//
// Lock order: lockSeries, then leaseItem; never reverse.
type deskFence interface {
	leaseItem(ctx context.Context, project, series, key string) (func(), error)
	lockSeries(ctx context.Context, project, series string) (func(), error)
}

// leaseItem implements deskFence.lesseeItem on the existing keyed locks.
func (s *Server) leaseItem(ctx context.Context, project, series, key string) (func(), error) {
	return s.lockKey(ctx, lockKey{project: project, kind: lockKindDeskItem, id: deskSeriesID(project, series) + "/" + key}, false)
}

// lockSeries implements deskFence.lockSeries on the existing keyed locks.
func (s *Server) lockSeries(ctx context.Context, project, series string) (func(), error) {
	return s.lockKey(ctx, lockKey{project: project, kind: lockKindDeskSeries, id: deskSeriesID(project, series)}, false)
}

// DeskSubmit is implemented in desk_955_authorization.go; the signature
// here is the agreed final contract.

// DeskPrepare validates and reconciles the named revision: pre-write
// conflicts (missing/removed prerequisite, invalid reference, dependency
// cycle), per-item states and bounded warnings, resolving unknown write
// results from backend facts. Wave 2 implements it; the signature is
// final.
func (s *Server) DeskPrepare(ctx context.Context, scope p.DeskScope, revision p.DeskRevision) (p.DeskPrepareResult, error) {
	return p.DeskPrepareResult{}, errDeskPending
}

// DeskRelease removes the temporary-ignore label of the named items of the
// given revision, each only after the Connector's durable current
// associations match that revision and backend facts are verified from
// readback, and records the exact create/release receipts. Wave 2
// implements it; the signature is final.
func (s *Server) DeskRelease(ctx context.Context, req p.DeskReleaseRequest) (p.DeskReleaseResult, error) {
	return p.DeskReleaseResult{}, errDeskPending
}
