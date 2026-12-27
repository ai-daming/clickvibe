package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Structured operation audit. One trusted internal entry writes every
// manual action, channel receipt and delivery attempt into the existing
// issue event log (or the unrouted audit log when no project/issue is
// known), so the ordinary log query, export and archive lifecycle carry it.
// The entry is the only writer: it normalizes/redacts the optional Audit
// payload, validates the scope and makes Event.ID the idempotency key.
const auditLogDirName = "auditlog"

func (s *Server) auditLogDir() string {
	return filepath.Join(s.root, auditLogDirName)
}

func validAuditID(id string) bool {
	if id == "" || len(id) > 160 || id == "." || id == ".." {
		return false
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
		default:
			return false
		}
	}
	return true
}

// normalizeAudit bounds and redacts the structured payload before it can
// enter the archive. Identifiers keep their exact characters (the redactor
// only removes credential patterns and whitespace); prose fields keep
// their phase and cause bounded. An all-empty payload stays nil so older
// events and their archive fingerprints are unchanged.
// auditClean strips control characters, then applies the shared credential
// redaction and single-line collapse, and finally bounds the field. It
// works on a copy: the caller's payload is never edited.
func auditClean(v string, limit int) string {
	v = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, v)
	return clipRunes(p.Diagnostic(v), limit)
}

func normalizeAudit(a *p.Audit) *p.Audit {
	if a == nil {
		return nil
	}
	out := &p.Audit{
		Source:    auditClean(a.Source, 80),
		Entry:     auditClean(a.Entry, 80),
		Actor:     auditClean(a.Actor, 160),
		RequestID: auditClean(a.RequestID, 200),
		MessageID: auditClean(a.MessageID, 200),
		Version:   auditClean(a.Version, 200),
		Outcome:   auditClean(a.Outcome, 80),
		Reason:    auditClean(a.Reason, 400),
		Effect:    auditClean(a.Effect, 400),
	}
	if a.CI != nil {
		// The structured CI diagnosis travels sanitized like every other
		// audit field; its evidence was already bounded and redacted by the
		// host that read it, and the bounds here are a second, larger net.
		ci := &p.CIDiagnosis{Head: auditClean(a.CI.Head, 200), Note: auditClean(a.CI.Note, 400)}
		for _, f := range a.CI.Failed {
			ci.Failed = append(ci.Failed, p.CIFailure{
				Job:   auditClean(f.Job, 200),
				Cause: auditClean(f.Cause, 400),
				Log:   auditClean(f.Log, 2000),
				URL:   auditClean(f.URL, 400),
			})
		}
		out.CI = ci
	}
	if *out == (p.Audit{}) {
		return nil
	}
	return out
}

// errAuditConflict is the same-ID different-fact refusal shared by the
// online record and the issue archive. It is permanent: preserving the
// second fact for replay cannot resolve it.
var errAuditConflict = errors.New("event ID conflict")

// RecordAudit is the optional protocol.AuditRecorder capability channels
// use. It records only local archive facts, never performs an external
// write, and is idempotent on Event.ID. A nil error means archived; a
// preserved-pending or unpreserved fact is reported as a bounded error.
func (s *Server) RecordAudit(ctx context.Context, e p.Event) error {
	res := s.PreserveAudit(ctx, e)
	switch res.Outcome {
	case p.AuditArchived:
		return nil
	case p.AuditPreservedPending:
		return errors.New("审计已保全待补: " + res.Diagnostic)
	default:
		return errors.New("审计未能保全: " + res.Diagnostic)
	}
}

// prepareAudit validates and canonicalizes one trusted internal audit
// event without touching storage: scope, redaction, derived ID and time
// are fixed once so a preserved copy replays as exactly the same fact.
func (s *Server) prepareAudit(e p.Event) (p.Event, error) {
	e.ArchivePhase = ""
	e.ArtifactStatus = ""
	e.ArtifactPinned = false
	e.Audit = normalizeAudit(e.Audit)
	if e.Issue != "" && e.Project == "" {
		return e, errors.New("audit event issue without project")
	}
	if e.Project != "" {
		if _, ok := s.projects[e.Project]; !ok {
			return e, errors.New("unknown project")
		}
	}
	if e.Kind == "" {
		return e, errors.New("missing audit event kind")
	}
	if e.ID == "" {
		e.ID = hash("audit", e.Project, e.Issue, eventFingerprint(e))
	}
	if !validAuditID(e.ID) {
		return e, errors.New("invalid audit event ID")
	}
	if e.Time == "" {
		e.Time = s.now().UTC().Format(time.RFC3339Nano)
	} else {
		e.Time = utcEventTime(e.Time)
	}
	return e, nil
}

// recordAudit persists one trusted internal audit event through the shared
// durable preservation entry, so a manual or delivery fact is preserved
// before its archive attempt and an unavailable archive can never silently
// drop it. A non-archived outcome is reported as a bounded error. The
// caller must not hold s.archive.
func (s *Server) recordAudit(e p.Event) error {
	return s.RecordAudit(context.Background(), e)
}

// writeAudit writes one already-canonical audit event into the
// authoritative archive with the existing replay/dedupe/conflict
// semantics. The caller must not hold s.archive.
func (s *Server) writeAudit(e p.Event) error {
	scoped := e.Project != "" && e.Issue != ""
	dir := s.auditLogDir()
	if scoped {
		dir = s.logdir(e.Project, e.Issue)
	}
	s.archive.Lock()
	defer s.archive.Unlock()
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	path := filepath.Join(dir, e.ID+".json")
	if b, err := os.ReadFile(path); err == nil {
		var old p.Event
		if err = json.Unmarshal(b, &old); err != nil {
			return err
		}
		if sameAuditEvent(old, e) {
			return nil
		}
		return errAuditConflict
	} else if !os.IsNotExist(err) {
		return err
	}
	if scoped {
		if dedup, err := s.lookupArchived(s.iaDir(e.Project, e.Issue), e.ID, e); err != nil {
			return err
		} else if dedup {
			return nil
		}
	}
	if err := s.atomicWrite(path, e); err != nil {
		return err
	}
	source := "online"
	if !scoped {
		source = "auditlog"
	}
	s.indexOnlineEvent(e, source, filepath.Base(path))
	return nil
}

// sameAuditEvent compares the authored facts (never the server-filled time)
// of one audit record; the same ID with a differing fact is a conflict.
func sameAuditEvent(a, b p.Event) bool {
	if a.Project != b.Project || a.Issue != b.Issue {
		return false
	}
	return eventFingerprint(a) == eventFingerprint(b)
}

// Manual action audit -----------------------------------------------------

// manualAuditText preserves the legacy human audit Text semantics: the
// approved candidate head, the proposal digest, or the action text.
func manualAuditText(a p.Action) string {
	switch a.Action {
	case "approve":
		return a.Head
	case "adopt_body", "reject_body":
		return a.Digest
	default:
		return a.Text
	}
}

func manualAuditVersion(a p.Action) string {
	switch a.Action {
	case "adopt_body", "reject_body":
		return a.Digest
	default:
		return ""
	}
}

func manualAuditEntry(a p.Action) string {
	switch a.Source {
	case "feishu":
		return "feishu_card"
	case "web":
		if a.Action == "adopt_body" || a.Action == "reject_body" {
			return "web_body"
		}
		return "web_actions"
	default:
		return ""
	}
}

// manualAuditID keeps a request-bound action idempotent across replays:
// the same request ID and outcome is one receipt, while an accepted and a
// rejected attempt of different requests stay distinguishable.
func manualAuditID(a p.Action, outcome string) string {
	if a.RequestID != "" {
		return hash("action-audit", a.Project, a.Issue, a.Action, a.RequestID, outcome)
	}
	return token()
}

// auditAction writes one manual-operation audit record. Outcome separates
// accepted decisions from rejected attempts (including stale candidates)
// and Effect/Reason carry the bounded final result and cause.
func (s *Server) auditAction(a p.Action, outcome, reason, effect string) error {
	candidate := a.Head
	e := p.Event{
		ID:        manualAuditID(a, outcome),
		Project:   a.Project,
		Issue:     a.Issue,
		Role:      "human",
		Agent:     "operator",
		Kind:      a.Action,
		Time:      s.now().UTC().Format(time.RFC3339Nano),
		Text:      manualAuditText(a),
		Candidate: candidate,
		Audit: &p.Audit{
			Source:    a.Source,
			Entry:     manualAuditEntry(a),
			Actor:     a.Actor,
			RequestID: a.RequestID,
			MessageID: a.MessageID,
			Version:   manualAuditVersion(a),
			Outcome:   outcome,
			Reason:    reason,
			Effect:    effect,
		},
	}
	res, permanent := s.preserveAudit(e)
	if !permanent {
		// Archived, durably preserved pending or a both-writes-failed gap:
		// the audit result is reported through the bounded status/query
		// gap view and never overrides the business result of the action.
		return nil
	}
	return errors.New("审计未能保全: " + res.Diagnostic)
}

// Keep the human instruction even if its subsequent external effect fails.
func (s *Server) audit(a p.Action) error {
	return s.auditAction(a, "accepted", "", "")
}

// refuse records a rejected manual attempt and returns the same error the
// caller would have returned, preserving every existing refusal wording.
func (s *Server) refuse(a p.Action, reason string) error {
	return s.refuseEffect(a, reason, "")
}

func (s *Server) refuseEffect(a p.Action, reason, effect string) error {
	if err := s.auditAction(a, "rejected", reason, effect); err != nil {
		return fmt.Errorf("%s（审计记录失败：%s）", reason, Safe(err))
	}
	return errors.New(reason)
}

// bodyConflictErr carries the Server's refusal text unchanged while marking
// the error as a deterministic body-proposal conflict for errors.Is, so
// transports can classify it without the sentinel's English text leaking
// into the operator-visible message. The wrapped error keeps everything
// refuseEffect returned — including the audit-failure diagnostic.
type bodyConflictErr struct {
	err   error
	extra error // optional narrower marker (ErrBodyApplying) also matched
}

func (e *bodyConflictErr) Error() string { return e.err.Error() }

func (e *bodyConflictErr) Unwrap() error { return e.err }

func (e *bodyConflictErr) Is(target error) bool {
	return target == p.ErrBodyConflict || (e.extra != nil && target == e.extra)
}

// refuseBodyConflict records the rejection like refuseEffect and types the
// returned error as a deterministic body-proposal conflict, so the connector
// maps a write-time recheck refusal to 409 (a known conflict, refresh and
// re-decide) instead of an uncertain generic failure. The refusal text stays
// the single message the caller sees, and the audit-failure diagnostic of a
// failed audit write stays inside it.
func (s *Server) refuseBodyConflict(a p.Action, reason, effect string) error {
	err := s.refuseEffect(a, reason, effect)
	if err == nil {
		return nil
	}
	return &bodyConflictErr{err: err}
}

// refuseBodyApplying is refuseBodyConflict for the applying refusal: the
// proposal is still being written, so besides the generic conflict the error
// also matches protocol.ErrBodyApplying and a console can keep the same
// token usable for the explicit adopt/read-back recovery.
func (s *Server) refuseBodyApplying(a p.Action, reason, effect string) error {
	err := s.refuseEffect(a, reason, effect)
	if err == nil {
		return nil
	}
	return &bodyConflictErr{err: err, extra: p.ErrBodyApplying}
}

// auditFailure records a failed manual attempt whose error is returned to
// the caller (for example an external comment write that was not
// confirmed). The original error is kept intact.
func (s *Server) auditFailure(a p.Action, err error, effect string) error {
	if ae := s.auditAction(a, "failed", Safe(err), effect); ae != nil {
		return errors.Join(err, ae)
	}
	return err
}

// candidateEffect renders the current candidate fact a rejected attempt is
// compared against, never replacing the seen version the event carries.
func candidateEffect(head string) string {
	if head == "" {
		return "当前没有可审批候选"
	}
	return "当前候选 " + head
}

// manualDecisionEffect states the accepted action's durable effect so a
// query can read the decision and its result without parsing wording.
func manualDecisionEffect(a p.Action, d *decision) string {
	switch a.Action {
	case "pause":
		return "工单已暂停"
	case "cancel":
		return "工单已取消"
	case "resume":
		if d != nil && d.Hold == "approval" {
			return "已恢复至待批准"
		}
		return "已恢复并退回上一轮交付"
	case "reply":
		return "补充要求已记录，上一轮交付已退回"
	case "partial":
		return "已记录部分交付，上一轮交付已退回"
	default:
		return ""
	}
}

// auditApprovalJudgment records the current candidate's approval decision with
// the original human's channel credentials and both Git comparison endpoints.
func (s *Server) auditApprovalJudgment(pr p.Project, i p.Issue, d *decision, stage string, judgment approvalJudgment) {
	x := d.Delivery
	t := judgment.Inherited
	if t == nil {
		if judgment.NeedsApproval {
			if stage == "queue" {
				s.auditDelivery(pr, i, d, stage, attemptNoted, "不沿用原批准，需重新人工审批："+judgment.Reason)
			} else {
				s.auditDelivery(pr, i, d, stage, attemptRefused, judgment.Reason)
			}
		}
		return
	}
	comparison := "受保护路径差异与原候选一致"
	if wide, _ := branchApprovalRequirement(pr); wide {
		comparison = "整份业务改动与原候选一致"
	}
	detail := fmt.Sprintf("沿用原人工批准：原批准候选 %s（基线 %s），当前候选 %s（基线 %s），%s，免二次审批。审批凭据 渠道 %s，操作者 %s，请求 %s。",
		t.Head, t.Base, x.PR.Head, x.PR.Base, comparison, t.Source, t.Actor, t.RequestID)
	if err := s.recordAudit(p.Event{
		Project: pr.Name, Issue: i.ID, Agent: "server", Role: "server", Kind: deliveryKind,
		To: stage + "/" + attemptNoted, Candidate: x.PR.Head, ReviewRound: x.Review.Round, Text: p.Diagnostic(detail),
		Audit: &p.Audit{
			Source: t.Source, Actor: t.Actor, RequestID: t.RequestID, MessageID: t.MessageID,
			Entry: "approval_reuse", Version: x.PR.Base, Outcome: attemptNoted, Effect: comparison,
		},
	}); err != nil {
		s.issueArchNote("approval audit "+pr.Name+"#"+i.ID, err)
	}
}
