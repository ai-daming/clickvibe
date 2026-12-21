package server

// The delivery audit: a continuous, replay-safe history of one issue's
// delivery chain — every external write attempt and its confirmed,
// unknown or refused outcome, the hosted-CI verdicts, candidate lane
// changes, armed waits and pauses, returns to the Lead and notification
// emissions. Events go into the issue's ordinary event log (the same
// directory every log query and the issue archive walk), so a human
// operation, its delivery writes and their final effects are queryable
// as one history, and pre-existing history without these events simply
// shows nothing instead of a guess.
//
// The audit is a projection of facts the delivery chain already
// verified: it records request identities the chain reuses (the stable
// per-stage request id, the candidate head, the wait attempt number),
// never authorization or new project facts, and it never performs an
// external write. A record failure notes the loss and leaves the
// delivery chain untouched — the audit must never add a failure mode to
// the delivery it observes.

import (
	"os"
	"path/filepath"
	"strconv"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// deliveryKind is the event kind every delivery audit record carries.
const deliveryKind = "delivery"

// deliveryDir is the subdirectory of the issue's event directory the
// delivery audit records live in: bounded, id-deduplicated facts that
// never join the archival sweep, read only by a query that asks for
// their kind.
const deliveryDir = "delivery"

// The outcome vocabulary of one delivery audit event.
const (
	// attemptOpen names the window in which the external write may be
	// issued: the pending receipt marker is already persisted, the write
	// is being handed to the host. A crash in this window leaves the
	// open attempt recorded, and the later reconciliation completes the
	// history by reading — never a second write.
	attemptOpen = "attempt"
	// confirmed says a read verified the write's effect on the platform.
	attemptConfirmed = "confirmed"
	// unconfirmed says the write was issued but no read could confirm
	// its effect; the record keeps the bounded cause.
	attemptUnconfirmed = "unconfirmed"
	// refused says no write was issued: either the step's own pre-write
	// read failed transiently, or a deterministic refusal stopped the
	// chain with its real cause (an expired candidate, an external
	// change — always distinguishable from a delivered approval).
	attemptRefused = "refused"
	// failed names an external verdict against the candidate — a hosted
	// CI failure with the jobs the gate judged.
	attemptFailed = "failed"
	// waiting names one armed automatic backoff of the delivery chain.
	attemptWaiting = "waiting"
	// paused names the exhausted wait that stopped for a human.
	attemptPaused = "paused"
	// noted names a state change without an external write: a lane park,
	// a notification emission, the final delivery result.
	attemptNoted = "noted"
)

// deliveryAttempt is the attempt discriminator of one audit record: the
// delivery chain's persisted wait count at the moment of the event. A
// crash-replay of the same attempt derives the same number and the same
// event identity, so the record is written once; a genuine retry after a
// counted failure carries the next number and its own record — earlier
// attempts stay queryable.
func deliveryAttempt(d *decision) string {
	if d == nil || d.Wait == nil {
		return "0"
	}
	return strconv.Itoa(d.Wait.Count)
}

// deliveryReq is the stable request identity of one delivery stage on
// one exact candidate: a replayed write or a re-driven recovery against
// the same candidate derives the same request id, so the audit ties
// every record of the stage — attempt, confirmation, reconciliation —
// to the same request.
func deliveryReq(pr p.Project, i p.Issue, stage, head string) string {
	return hash(pr.Name, i.ID, stage, head)
}

// auditDelivery records one delivery-chain fact as an event in the
// issue's log directory. The event id is derived from the request
// identity, outcome and attempt number: an idempotent replay — a lost
// response reconciled by reading, a duplicate callback, a restarted
// Server re-deriving the same chain state — maps to the same id and
// never writes a second record, while the bounded, redacted detail
// keeps the why beside the what.
func (s *Server) auditDelivery(pr p.Project, i p.Issue, d *decision, stage, outcome, detail string) {
	head := ""
	if x := d.Delivery; x != nil {
		head = x.PR.Head
	}
	e := p.Event{
		Project:   pr.Name,
		Issue:     i.ID,
		ID:        hash(deliveryReq(pr, i, stage, head), outcome, deliveryAttempt(d)),
		Time:      s.now().UTC().Format(time.RFC3339Nano),
		Agent:     "server",
		Role:      "server",
		Kind:      deliveryKind,
		To:        stage + "/" + outcome,
		Candidate: head,
		Text:      p.Diagnostic(detail),
	}
	// The archive lock serializes the write with the archival sweep and
	// the log queries, like every other record in this directory.
	s.archive.Lock()
	defer s.archive.Unlock()
	dir := filepath.Join(s.logdir(pr.Name, i.ID), deliveryDir)
	// The file name follows the directory's own identity convention — the
	// event id — so the archive sweep reads, dedupes and packs the record
	// like any other event in this directory.
	path := filepath.Join(dir, e.ID+".json")
	if _, err := os.Stat(path); err == nil {
		return
	} else if !os.IsNotExist(err) {
		s.issueArchNote("delivery audit stat "+pr.Name+"#"+i.ID, err)
		return
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		s.issueArchNote("delivery audit "+pr.Name+"#"+i.ID, err)
		return
	}
	if err := s.atomicWrite(path, e); err != nil {
		s.issueArchNote("delivery audit "+pr.Name+"#"+i.ID, err)
	}
}

// auditWriteRefused records the outcome of an external write that
// provably never issued (a typed transient failure of the step's own
// pre-write read) or that the platform deterministically refused.
func (s *Server) auditWriteRefused(pr p.Project, i p.Issue, d *decision, stage, detail string) {
	s.auditDelivery(pr, i, d, stage, attemptRefused, "写入未发出："+detail)
}

// auditWriteUnconfirmed records an external write whose outcome is
// unknown: the write was issued and the confirmation read is lost. The
// pending receipt stays; only a later read completes the history.
func (s *Server) auditWriteUnconfirmed(pr p.Project, i p.Issue, d *decision, stage, detail string) {
	s.auditDelivery(pr, i, d, stage, attemptUnconfirmed, "写入已发出，回执未确认："+detail)
}

// auditOpen names the window before an external write: the pending
// receipt marker is persisted, the write follows. The detail is
// deterministic — a crash-replay derives the same record, never a
// second one.
func (s *Server) auditOpen(pr p.Project, i p.Issue, d *decision, stage, detail string) {
	s.auditDelivery(pr, i, d, stage, attemptOpen, detail)
}

// auditConfirmed records a read-verified external effect.
func (s *Server) auditConfirmed(pr p.Project, i p.Issue, d *decision, stage, detail string) {
	s.auditDelivery(pr, i, d, stage, attemptConfirmed, detail)
}
