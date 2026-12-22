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
	"context"
	"errors"
	"strconv"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// deliveryKind is the event kind every delivery audit record carries.
const deliveryKind = "delivery"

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
	// passed names an external verdict for the candidate: the hosted
	// gate's own pre-merge read saw every required check green, verified
	// where the merge the gate then allowed carries the proof.
	attemptPassed = "passed"
	// waiting names one armed automatic backoff of the delivery chain.
	attemptWaiting = "waiting"
	// paused names the exhausted wait that stopped for a human.
	attemptPaused = "paused"
	// noted names a state change without an external write of the
	// delivery chain itself: a lane park, a notification emission or the
	// settlement of its channel callback (whose platform outcome the
	// channel's own audit carries), the final delivery result.
	attemptNoted = "noted"
)

// deliveryAttempt is the attempt discriminator of one audit record: the
// delivery chain's persisted wait count of exactly this stage at the
// moment of the event. A crash-replay of the same attempt derives the
// same number and the same event identity, so the record is written
// once; a genuine retry after a counted failure carries the next number
// and its own record — earlier attempts stay queryable.
func deliveryAttempt(d *decision, stage string) string {
	if d == nil || d.Wait == nil || d.Wait.Kind != stage {
		return "0"
	}
	return strconv.Itoa(d.Wait.Count)
}

// deliveryReq is the stable request identity of one delivery stage on
// one exact candidate: a replayed write or a re-driven recovery against
// the same candidate derives the same request id, so the audit ties
// every record of the stage — attempt, confirmation, reconciliation —
// to the same request.
func deliveryReq(pr p.Project, i p.Issue, stage, head string, round int) string {
	return hash(pr.Name, i.ID, stage, head, strconv.Itoa(round))
}

// auditDelivery records one delivery-chain fact through the Server's
// trusted shared archive entry: one event in the issue's ordinary event
// directory — the same store every log query and the #636 archival sweep
// walk — so a human operation, its delivery writes and their final
// effects share one lifecycle: online, packed, and deduplicated by the
// archive's own fingerprints, and every non-archived write is durably
// preserved by the shared #706 preservation: the canonical event is kept
// under auditspool/, shown as a bounded gap, and replayed exactly once
// once the archive is writable again — recovery writes only the audit
// record, never a delivery write. The event id is derived from the request
// identity, review round, outcome and attempt number: an idempotent
// replay — a lost response reconciled by reading, a duplicate callback,
// a restarted Server re-deriving the same chain state — maps to the
// same id and never writes a second record, while a new review round of
// the same candidate, or a counted retry of the same stage, derives a
// new id and keeps its own record. The bounded, redacted detail keeps
// the why beside the what, in the text and in the structured payload.
// A record failure notes the loss and leaves the delivery chain
// untouched — the audit never adds a failure mode to what it observes.
func (s *Server) auditDelivery(pr p.Project, i p.Issue, d *decision, stage, outcome, detail string, reqID ...string) {
	s.auditDeliveryRec(pr, i, d, stage, outcome, detail, nil, reqID...)
}

// auditDeliveryCI records one delivery-chain fact with the structured
// hosted-CI diagnosis the chain actually read attached: every round's run
// identity, pinned link and failure evidence stays queryable in the event
// history — a later round never overwrites an earlier one's evidence,
// unlike the single handoff snapshot.
func (s *Server) auditDeliveryCI(pr p.Project, i p.Issue, d *decision, stage, outcome, detail string, ci *p.CIDiagnosis) {
	s.auditDeliveryRec(pr, i, d, stage, outcome, detail, ci)
}

func (s *Server) auditDeliveryRec(pr p.Project, i p.Issue, d *decision, stage, outcome, detail string, ci *p.CIDiagnosis, reqID ...string) {
	head, round := "", 0
	if x := d.Delivery; x != nil {
		head, round = x.PR.Head, x.Review.Round
	}
	audit := p.Audit{Source: "server", Outcome: outcome}
	switch outcome {
	case attemptRefused, attemptUnconfirmed, attemptFailed:
		audit.Reason = detail
	default:
		audit.Effect = detail
	}
	audit.RequestID = deliveryReq(pr, i, stage, head, round)
	if len(reqID) > 0 {
		audit.RequestID = reqID[0]
	}
	e := p.Event{
		Project:     pr.Name,
		Issue:       i.ID,
		Time:        s.now().UTC().Format(time.RFC3339Nano),
		Agent:       "server",
		Role:        "server",
		Kind:        deliveryKind,
		To:          stage + "/" + outcome,
		Candidate:   head,
		ReviewRound: round,
		Text:        p.Diagnostic(detail),
		Audit:       &audit,
	}
	if ci != nil {
		audit.CI = ci
	}
	// The id is the authored fact plus the attempt number: an exact
	// replay — a lost response reconciled by reading, a duplicate
	// callback, a restarted Server re-deriving the same chain state —
	// maps to the same id and never writes a second record, while a new
	// review round of the same candidate, a counted retry of the same
	// stage, or a genuinely different cause of the same stage outcome
	// each keep their own record.
	e.ID = hash(eventFingerprint(e), deliveryAttempt(d, stage))
	// The shared preservation writes through even a canceled request and
	// keeps the canonical fact across restart; nothing here repeats an
	// external write.
	if res := s.PreserveAudit(context.Background(), e); res.Outcome != p.AuditArchived {
		// One bounded diagnostic line, never a delivery failure and never
		// a second write attempt; a preserved fact stays visible as a gap
		// until recovery supplements it, while an unpreserved fact is
		// stated explicitly instead of being silently dropped.
		cause := "审计未能保全: " + res.Diagnostic
		if res.Outcome == p.AuditPreservedPending {
			cause = "审计已保全待补: " + res.Diagnostic
		}
		s.issueArchNote("delivery audit "+pr.Name+"#"+i.ID, errors.New(cause))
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
