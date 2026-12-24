package protocol

// The record contract of the review protocol shared by the Team and the
// Server: one formal conclusion's record, the tracked finding it states,
// the Lead's atomic invitation that opens one review batch, and the
// assignment that binds each invited reviewer. The gating half — the replay
// that turns a round history into each finding's latest judgment and the
// delivery rule — lives in review_gate.go, so both sides validate approvals
// against exactly the same functions and neither a reviewer nor a delivery
// can silence, downgrade or forge its way past an unresolved blocker or
// evidence gap. Suggestions never block.

import (
	"errors"
	"fmt"
	"strings"
)

// Finding severities separate what the Lead must treat differently: a
// blocker must be resolved before an approval, a suggestion never blocks,
// a gap is a matter the reviewer could not judge for lack of evidence, and
// a reset demands a systematic rework: the same business rule fails across
// entry points, so patching the current case is not the fix. A reset is
// gated like a blocker and is settled only by a formal review — the
// complete candidate's delivery review, or a formally delegated specialist
// recheck with this round's basis.
const (
	SeverityBlocker    = "blocker"
	SeveritySuggestion = "suggestion"
	SeverityGap        = "gap"
	SeverityReset      = "reset"
)

// Finding statuses are one finding's latest judgment: open until a reviewer
// states otherwise, resolved when the fix is independently confirmed, and
// overturned when evidence shows the original judgment was wrong. Silence
// never changes a status.
const (
	StatusOpen       = "open"
	StatusResolved   = "resolved"
	StatusOverturned = "overturned"
)

const (
	KindSpecialist = "specialist"
	KindConsult    = "consult"
)

// DecisionInvite marks the Lead's invitation record: one atomic record that
// opens a review batch and binds its whole roster before any session starts.
// It states no judgment, so it can never pose as a reviewer's conclusion,
// and an old Server's contract refuses the unknown decision outright
// instead of misreading the new format.
const DecisionInvite = "invite"

// DecisionReset marks the Lead's design-reset record: one operational
// record that opens a systematic rework or states its progress, bound to
// the candidate it was opened on. It states the reset finding itself and
// no verdict, so it can never pose as a reviewer's conclusion or override
// a delivery judgment, and an old Server's contract refuses the unknown
// decision outright instead of misreading the new format.
const DecisionReset = "reset"

// A review history carries three kinds of records. A conclusion answers
// Decision approve/changes/wait. An invitation record — the Lead opening one
// review batch before any session starts — carries DecisionInvite and one
// assignment per invited reviewer: one atomic record binding the whole
// roster. Every conclusion of the batch answers the same invitation round in
// Invite, so the batch stands as one review unit: its verdicts are judged
// together and only an independent re-review supersedes them. An invitation
// states no judgment, so it can never pose as a reviewer's conclusion, and
// an old contract refuses the unknown decision outright instead of
// misreading the new format. A design-reset record — the Lead opening a
// systematic rework or stating its progress — carries DecisionReset and the
// reset finding itself, still without a verdict: only a reviewer's formal
// conclusion can settle a reset, so the Lead can open, restate and keep
// one, never wave it away.

// A ReviewAssignment is one reviewer's entry in the Lead's invitation: the
// member id the reviewer runs under, the frozen definition and version it
// will run with, the organizational kind it is commissioned with (empty for
// the delivery review that can publish, specialist, consult), and — for a
// specialist — the formal scope the delivery must satisfy. The record is
// the single authoritative source of the review organization: renaming,
// replacing or removing the member never erases what was invited, because
// the requirement lives in the recorded history, never in the live roster.
type ReviewAssignment struct {
	Member   string `json:"member"`             // team member id that reviews
	Reviewer string `json:"reviewer,omitempty"` // definition ID or builtin
	Guidance string `json:"guidance,omitempty"` // content version of that definition
	Kind     string `json:"kind,omitempty"`     // empty delivery, specialist, consult
	Scope    string `json:"scope,omitempty"`    // formal scope a specialist is held to
}

// Validate checks one assignment's contract: a member that will review, the
// exact definition and version it runs with, a known organizational kind,
// and — for a specialist — the formal scope the delivery must satisfy.
func (a ReviewAssignment) Validate() error {
	if strings.TrimSpace(a.Member) == "" {
		return errors.New("an assignment names the member that will review")
	}
	if a.Reviewer == "" || a.Guidance == "" {
		return fmt.Errorf("assignment %q binds the definition and the version it will run with", a.Member)
	}
	switch a.Kind {
	case "", KindSpecialist, KindConsult:
	default:
		return fmt.Errorf("kind %q is not specialist or consult", a.Kind)
	}
	if a.Kind == KindSpecialist && strings.TrimSpace(a.Scope) == "" {
		return fmt.Errorf("specialist assignment %q names the formal scope the delivery must satisfy", a.Member)
	}
	return nil
}

// A Finding is one tracked review finding. ID is assigned by the program
// when the finding is first reported and stays its identity across rounds
// and reviewers: a later reviewer references the ID to state what became of
// it, and a finding nobody mentions stays open. Severity separates what the
// Lead must treat differently; Status is the latest judgment, always backed
// by Basis — the evidence this round's judgment rests on. Severity is bound
// to the finding's identity when it is first recorded and is never updated
// by a later reference, so a blocker cannot be restated into a suggestion
// to sneak past an approval; overturning it — with this round's basis — is
// the way to retire a wrong judgment.
type Finding struct {
	ID       string `json:"id,omitempty"`
	Severity string `json:"severity"` // blocker, suggestion, gap
	Title    string `json:"title"`
	Detail   string `json:"detail,omitempty"` // location, trigger, impact, reproduction basis
	Status   string `json:"status,omitempty"` // open, resolved, overturned
	Basis    string `json:"basis,omitempty"`
}

// Validate checks one finding's contract: a known severity, a stated
// subject, and — because resolving or overturning a finding is itself a
// judgment — the basis behind either.
func (f Finding) Validate() error {
	switch f.Severity {
	case SeverityBlocker, SeveritySuggestion, SeverityGap, SeverityReset:
	default:
		return fmt.Errorf("severity %q is not blocker, suggestion, gap or reset", f.Severity)
	}
	if strings.TrimSpace(f.Title) == "" {
		return errors.New("a finding needs a title")
	}
	switch f.Status {
	case "", StatusOpen, StatusResolved, StatusOverturned:
	default:
		return fmt.Errorf("status %q is not open, resolved or overturned", f.Status)
	}
	if (f.Status == StatusResolved || f.Status == StatusOverturned) && strings.TrimSpace(f.Basis) == "" {
		return fmt.Errorf("a %s finding needs the basis it was judged on", f.Status)
	}
	return nil
}

type Review struct {
	// Decision marks the record type: approve, changes or wait for a
	// conclusion; DecisionInvite for the Lead's atomic event that opens one
	// review batch and binds its whole roster before any session starts.
	Decision string `json:"decision"`
	Message  string `json:"message"`
	Head     string `json:"head"`
	Base     string `json:"base"`
	Digest   string `json:"digest"`
	// The structured review contract. The program binds the objective
	// facts — the round number, the reviewer identity, the guidance version
	// the judgment ran under, and the candidate, baseline and issue version
	// — while the reviewer states the judgment itself: what it reviewed,
	// the acceptance situation, the verification basis, the architecture
	// judgment and the tracked findings. Everything here is optional so
	// minimal decisions and older teams keep working; the review-record
	// endpoint enforces the complete contract.
	Round    int    `json:"round,omitempty"`    // program-assigned per-issue sequence
	Reviewer string `json:"reviewer,omitempty"` // specialist ID or builtin
	Member   string `json:"member,omitempty"`   // team member id that made this record
	Guidance string `json:"guidance,omitempty"` // content version of the guidance in force
	// Kind is the organizational role bound by the program on a conclusion:
	// empty reviews the complete candidate and is the only kind that can
	// publish it, specialist is a formal review of one declared scope the
	// delivery must satisfy, and consult informs the Lead without ever
	// gating a delivery. Older records without a kind are delivery reviews.
	// An invitation binds each reviewer's kind inside its assignments, never
	// at the record level.
	Kind  string `json:"kind,omitempty"`
	Scope string `json:"scope,omitempty"` // what this review actually covered
	// Assigned is the formal scope the Lead's invitation bound this
	// conclusion to. The program copies it from the invitation event, never
	// from the reviewer's word, so the delivery check can demand exactly the
	// scope that was invited — Scope stays what the reviewer says it covered.
	Assigned string `json:"assigned,omitempty"`
	// Invite is the round of the invitation record this conclusion answers;
	// zero for the default single reviewer and every record from before the
	// roster protocol. All conclusions answering one invitation form one
	// review unit: they judged the same invitation-time snapshot, so their
	// disagreements stand until an independent re-review judges them.
	Invite       int       `json:"invite,omitempty"`
	Acceptance   string    `json:"acceptance,omitempty"`    // acceptance situation against the requirements
	Object       string    `json:"object,omitempty"`        // reviewed object when no Git diff names it; an approval naming one is a partial pass and never publishes the candidate
	ObjectDigest string    `json:"object_digest,omitempty"` // content digest of that object
	Evidence     string    `json:"evidence,omitempty"`      // verification basis
	Architecture string    `json:"architecture,omitempty"`  // architecture judgment
	Findings     []Finding `json:"findings,omitempty"`      // this round's judgments
	// Assignments carries the invited roster on the invitation record only:
	// one entry per reviewer, all sharing this record's round as their
	// batch's invitation. A conclusion never carries assignments — it
	// judges, it organizes nobody.
	Assignments []ReviewAssignment `json:"assignments,omitempty"`
	// Basis is the optional verifiable basis a formal conclusion records
	// with its judgment: the plan, feedback and check facts it rested on
	// and the mandatory-evidence snapshot still pending (see ReviewBasis,
	// #820). Optional everywhere, so older records keep the legacy shape;
	// an invitation and a reset state no judgment and refuse one. Because
	// the field lives on the record itself, a sameReview comparison over
	// reflect.DeepEqual and a retry that re-reports the same basis stay
	// equal without any special handling.
	Basis *ReviewBasis `json:"basis,omitempty"`
}

// Assignment returns the invitation's assignment for the named member, or
// nil when this invitation binds no reviewer under that member id.
func (r *Review) Assignment(member string) *ReviewAssignment {
	for i := range r.Assignments {
		if r.Assignments[i].Member == member {
			return &r.Assignments[i]
		}
	}
	return nil
}

// Validate checks one formal review record's completeness: a real decision
// with a stated conclusion, the program-bound identity and round, findings
// that carry their own contract and reference each tracker ID once, and —
// when the record approves — no open finding of a severity its kind must
// answer (gatesApproval). An approval naming an object is a partial pass
// of that object: the unresolved-finding gate does not apply to it, and
// delivery refuses an object round outright, so it can never publish the
// candidate. A specialist approval may hold a design reset open — it
// approves its own scope, and the reset gates the delivery, not its scope
// — while a delivery approval cannot: it settles the reset first. A reset
// is settled only by a formal review: the complete candidate's delivery
// review, or a specialist under its formal delegation that states the
// scope this recheck actually covered; a consult, a partial object pass
// and the Lead's reset record never settle one. It applies
// to records written while a run is live; delivered results from older
// teams are checked by the delivery gates instead.
func (r Review) Validate() error {
	switch r.Decision {
	case "approve", "changes", "wait":
	case DecisionInvite:
		return r.validateInvite()
	case DecisionReset:
		return r.validateReset()
	default:
		return fmt.Errorf("decision %q is not approve, changes, wait, %s or %s", r.Decision, DecisionInvite, DecisionReset)
	}
	if r.Basis != nil {
		if err := r.Basis.Valid(); err != nil {
			return fmt.Errorf("review basis: %w", err)
		}
	}
	switch r.Kind {
	case "", KindSpecialist, KindConsult:
	default:
		return fmt.Errorf("kind %q is not specialist or consult", r.Kind)
	}
	if (r.Kind == KindSpecialist || r.Kind == KindConsult) && r.Invite <= 0 {
		return fmt.Errorf("a %s conclusion answers its recorded invitation; carry the invitation round it was commissioned by", r.Kind)
	}
	if r.Invite < 0 {
		return errors.New("an invitation round is a positive round number")
	}
	if r.Assigned != "" && r.Invite <= 0 {
		return errors.New("an assigned scope is bound by the recorded invitation the conclusion answers; a conclusion without an invitation carries no assigned scope")
	}
	if r.Invite > 0 && r.Member == "" {
		return errors.New("an invited conclusion binds the member that made it")
	}
	if r.Member == "lead" {
		return fmt.Errorf("member %q is the built-in Lead: it records design resets only, never a reviewer's conclusion — no reviewer assignment can hold that identity, so no conclusion can settle a reset under it", r.Member)
	}
	if len(r.Assignments) > 0 {
		return errors.New("assignments live on the invitation record; a conclusion judges, it organizes nobody")
	}
	if strings.TrimSpace(r.Message) == "" {
		return errors.New("a review record needs the reviewer's conclusion")
	}
	if r.Round < 1 {
		return errors.New("a review record needs its program-assigned round")
	}
	if r.Reviewer == "" || r.Guidance == "" {
		return errors.New("a review record needs the reviewer identity and the guidance version in force")
	}
	if r.ObjectDigest != "" && r.Object == "" {
		return errors.New("an object digest needs the object it digests")
	}
	if r.Object != "" && r.ObjectDigest == "" {
		return errors.New("a reviewed object binds the content digest it was judged at")
	}
	seen := map[string]bool{}
	for i := range r.Findings {
		if err := r.Findings[i].Validate(); err != nil {
			return fmt.Errorf("finding %d: %w", i+1, err)
		}
		f := r.Findings[i]
		if f.ID != "" {
			if seen[f.ID] {
				return fmt.Errorf("finding %q is stated more than once in this record; state each tracked finding once", f.ID)
			}
			seen[f.ID] = true
		}
		if f.Severity == SeverityReset && (f.Status == StatusResolved || f.Status == StatusOverturned) {
			if msg := SettleResetRefusal(r.Kind, r.Object, r.Assigned, r.Scope); msg != "" {
				return fmt.Errorf("finding %q: %s", f.ID, msg)
			}
		}
		if r.Object == "" && r.Decision == "approve" && (f.Status == "" || f.Status == StatusOpen) && gatesApproval(r.Kind, f.Severity) {
			return fmt.Errorf("an approval cannot stand on the unresolved %s finding %q", f.Severity, f.Title)
		}
	}
	return nil
}

// validateInvite checks one invitation record: the Lead's atomic opening of
// one review batch before any session starts. It binds the whole roster —
// each reviewer's member id, definition version, organizational kind and
// formal scope live per assignment — plus the candidate or archived object
// the batch judges, and states no judgment: no findings, no record-level
// kind, member or reviewer, so it can never pose as a reviewer's
// conclusion. Every reviewer of the batch shares this record's round as the
// invitation its conclusion answers.
func (r Review) validateInvite() error {
	switch {
	case r.Kind != "":
		return errors.New("an invitation binds each reviewer's kind inside its assignments, not at the record level")
	case r.Member != "":
		return errors.New("an invitation is the Lead's one record for the whole roster; its assignments name the reviewers, not the record")
	case r.Reviewer != "" || r.Guidance != "":
		return errors.New("an invitation binds each reviewer's definition and guidance version inside its assignments, not at the record level")
	case r.Scope != "" || r.Assigned != "":
		return errors.New("an invitation binds each specialist's formal scope inside its assignments, not at the record level")
	case r.Basis != nil:
		return errors.New("an invitation states no judgment, so it records no review basis")
	}
	if r.Round < 1 {
		return errors.New("an invitation event needs its program-assigned round")
	}
	if r.Invite != 0 {
		return errors.New("an invitation event answers no invitation")
	}
	if strings.TrimSpace(r.Message) == "" {
		return errors.New("an invitation event states the brief the roster was invited with")
	}
	if len(r.Findings) > 0 {
		return errors.New("an invitation event states no findings; only a reviewer's conclusion judges")
	}
	if len(r.Assignments) == 0 {
		return errors.New("an invitation binds its reviewers; the assignment list cannot be empty")
	}
	seen := map[string]bool{}
	for i := range r.Assignments {
		if err := r.Assignments[i].Validate(); err != nil {
			return fmt.Errorf("assignment %d: %w", i+1, err)
		}
		m := r.Assignments[i].Member
		if !ValidID(m) {
			return fmt.Errorf("member %q is reserved or unsafe: an invited reviewer runs under its own safe member id, never a built-in participant name", m)
		}
		if seen[m] {
			return fmt.Errorf("member %q is assigned twice in one invitation; every reviewer of a batch runs under its own member id", m)
		}
		seen[m] = true
	}
	if r.ObjectDigest != "" && r.Object == "" {
		return errors.New("an object digest needs the object it digests")
	}
	if r.Object != "" {
		if r.ObjectDigest == "" {
			return errors.New("a reviewed object binds the content digest it was judged at")
		}
		if r.Head != "" {
			return errors.New("an object invitation binds the archived object, not a Git candidate; the conclusions of its batch bind the object too")
		}
		return nil
	}
	if r.Head == "" || r.Base == "" || r.Digest == "" {
		return errors.New("an invitation binds the exact candidate it opens review for — head, baseline and issue version — or one archived object with its digest")
	}
	return nil
}
