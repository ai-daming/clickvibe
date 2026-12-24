package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"reflect"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/obs"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// recordRound persists one formal review conclusion — one invitation event
// of a review roster, or the Lead's design-reset record — the current claim
// made while its run continues.
// The Server checks that the claim is still the valid one, that the record
// is complete and well-formed, that it binds the exact candidate and
// baseline it judged and a version this execution could actually have seen
// — the claimed one or the platform's current one, which the Team adopts
// after a mid-run edit — and that it is the next consecutive round of the
// recorded history, so no team can write out of order, leave a gap or
// rewrite what earlier reviewers concluded. The claim-time snapshot (the
// rounds the claim received in its job) is the boundary: a round the
// snapshot already holds belongs to an earlier execution and is never
// accepted again, not even byte for byte.
//
// A conclusion answering an invitation is bound to that invitation: the
// invitation event must sit in the recorded history under this claim — a
// conclusion never answers an invitation an earlier execution received —
// and the conclusion must answer it under its own assignment. The invited
// definition and guidance version, the organizational kind, the assigned
// formal scope, the exact candidate binding and the object's baseline and
// version binding are all copied from the recorded invitation, never taken
// from the reviewer's word, no invitation can commission a reserved
// participant name, each invited member concludes the invitation once, and
// only a member the invitation actually commissioned can conclude it — a
// forged member id, a borrowed assignment or an object that does not bind
// the invitation's material refuses the record; a partial pass of an archived
// object inside a candidate invitation binds that candidate context and its
// content digest, and never publishes the candidate. A conclusion without an invitation is the default single
// reviewer: it may follow a completed review unit as the independent
// re-review, but it can never step in front of a delivery invitation the
// history still holds open — the invited reviewers stand or fall together,
// and a default vote must not cover a group that has not spoken. Once the
// history holds a newer invitation or an independent conclusion, a late
// answer to an older batch refuses after the idempotent tail check: a slow
// reviewer can never override the newer organization's verdict.
//
// An approval is validated against the same gating replay the Team uses: an
// open formal blocker or evidence gap the record does not resolve or
// overturn — with this round's basis — refuses the record. Consult
// conclusions inform the Lead but never gate, so a consult approval is not
// held to them, and only a formal judgment closes a formal finding for
// gating purposes. An invited conclusion is gated against its
// invitation-time snapshot instead of the whole history: the reviewers of
// one invitation judge the same snapshot, so a co-member's conclusion that
// landed first never blocks the write, and only an independent re-review
// retires what the unit disagreed on. An approval naming an archived object
// is a partial pass: it records without a Git candidate and never gates on
// the candidate's open findings, and delivery refuses it outright. The
// record is context for independent judgment, never an authorization:
// delivery keeps recomputing the exact candidate, version and approval from
// the recorded history.
//
// History is append-only: a round recorded again under the same number is
// accepted only when it is this claim byte-for-byte re-submitting the tail
// it recorded — the retry path for an ambiguous write — and a different
// record under a recorded round is a refused rewrite, so no team — not even
// a stale one that still holds a valid-looking claim — can rewrite what
// earlier reviewers concluded or re-own another claim's round.
func (s *Server) recordRound(ctx context.Context, key string, r p.Review) error {
	j, unlock, err := s.locked(ctx, key)
	if err != nil {
		return err
	}
	defer unlock()
	if err := r.Validate(); err != nil {
		return err
	}
	if r.Object == "" && (r.Head == "" || r.Base == "") {
		return errors.New("a review record binds the exact candidate and baseline it judged")
	}
	fresh, err := s.hosts[j.Project.Name].Get(ctx, j.Issue.ID)
	if err != nil {
		return err
	}
	if r.Digest != j.Digest && r.Digest != digest(fresh) {
		return errors.New("the review record binds neither the claimed issue version nor the platform's current one; check the version this round actually judged")
	}
	d, err := readDecision(ctx, j.Project, j.Issue.ID)
	if err != nil {
		return err
	}
	// The claimed rounds are the claim-time snapshot: every round at or
	// before it belongs to an earlier execution. Replaying one — under the
	// old number, verbatim or not — can never become this claim's record.
	for i := range d.Rounds {
		prev := d.Rounds[i]
		if prev.Round != r.Round {
			continue
		}
		if i == len(d.Rounds)-1 && r.Round > len(j.Rounds) && sameReview(prev, r) {
			// This claim re-submitting the exact tail it recorded is an
			// idempotent duplicate: the retry path for an ambiguous write.
			return nil
		}
		return fmt.Errorf("review round %d is already recorded; history cannot be rewritten or replayed", r.Round)
	}
	if r.Round != len(d.Rounds)+1 {
		return fmt.Errorf("review round %d is out of order: the next recorded round must be %d", r.Round, len(d.Rounds)+1)
	}
	// A conclusion answering an invitation is bound to it: the invitation
	// event must be recorded, under this claim, for this member, with the
	// same object binding — a record cannot claim an invitation that does
	// not exist, review under someone else's assignment, or slip a foreign
	// object past an object-bound review.
	gate := d.Rounds
	if r.Invite > 0 {
		inv := p.InvitationOf(d.Rounds, r.Invite)
		if inv == nil {
			return fmt.Errorf("review round %d answers invitation %d, but no invitation event with that round is recorded", r.Round, r.Invite)
		}
		if inv.Round <= len(j.Rounds) {
			return fmt.Errorf("review round %d answers invitation %d, which is part of the history this claim received; the invitation of an earlier execution is never answered by this one — re-invite the review under the live claim", r.Round, r.Invite)
		}
		a := inv.Assignment(r.Member)
		if a == nil {
			return fmt.Errorf("review round %d names member %q, but the invitation at round %d binds no reviewer under that id: a conclusion is bound to its own assignment", r.Round, r.Member, r.Invite)
		}
		// A late answer the recorded history already moved past is refused:
		// once a later invitation re-organized the review, or a default
		// single-reviewer conclusion superseded the batch, an older
		// invitation's verdict can no longer arrive — otherwise a slow
		// member of batch A could override batch B's veto (or the independent
		// conclusion) that already stands later in the history. The exact
		// tail re-submission above stays the only retry path.
		for i := range d.Rounds {
			later := d.Rounds[i]
			if later.Round <= inv.Round {
				continue
			}
			if later.Decision == p.DecisionInvite {
				return fmt.Errorf("review round %d answers invitation %d, but the invitation at round %d re-organized the review; that batch is superseded and its late conclusions are refused — a fresh invitation decides now", r.Round, r.Invite, later.Round)
			}
			if later.Kind == "" && later.Invite == 0 && later.Decision != p.DecisionInvite && later.Decision != p.DecisionReset {
				return fmt.Errorf("review round %d answers invitation %d, but the independent conclusion at round %d already superseded that batch; a late conclusion cannot overturn it — invite a fresh review instead", r.Round, r.Invite, later.Round)
			}
		}
		if r.Reviewer != a.Reviewer || r.Guidance != a.Guidance {
			return fmt.Errorf("review round %d was invited as %s at guidance %s, not %s at %s: a conclusion runs the definition its assignment bound", r.Round, a.Reviewer, a.Guidance, r.Reviewer, r.Guidance)
		}
		if r.Kind != a.Kind {
			return fmt.Errorf("review round %d was invited as a %s reviewer, not a %s one: the program binds each conclusion's kind from its assignment", r.Round, kindLabel(a.Kind), kindLabel(r.Kind))
		}
		if r.Assigned != a.Scope {
			return fmt.Errorf("review round %d was assigned the formal scope %q, not %q: the program copies the assigned scope from the invitation, never from the reviewer's word", r.Round, a.Scope, r.Assigned)
		}
		if inv.Object != "" {
			if r.Object != inv.Object || r.ObjectDigest != inv.ObjectDigest {
				return fmt.Errorf("review round %d is invited for object %s (%s) and every conclusion of the batch binds that object and its archived content", r.Round, inv.Object, shortDigest(inv.ObjectDigest))
			}
			if r.Base != inv.Base || r.Digest != inv.Digest {
				return fmt.Errorf("review round %d is invited for object %s on baseline %s at issue version %s; every conclusion of the batch binds exactly that baseline and version", r.Round, inv.Object, shortDigest(inv.Base), shortDigest(inv.Digest))
			}
			if r.Head != "" {
				return fmt.Errorf("review round %d belongs to an object review; the batch binds the archived object, not a Git candidate", r.Round)
			}
		} else {
			// A conclusion of a candidate invitation binds the invited
			// candidate and baseline even when it names an archived object as
			// a partial pass: that record is kept and verified by name and
			// content digest, and delivery refuses it as a partial pass rather
			// than publishing the candidate.
			if r.Head != inv.Head || r.Base != inv.Base || r.Digest != inv.Digest {
				return fmt.Errorf("review round %d is invited for candidate %s on baseline %s at issue version %s; every conclusion of the batch binds exactly that candidate", r.Round, shortDigest(inv.Head), shortDigest(inv.Base), shortDigest(inv.Digest))
			}
		}
		for i := range d.Rounds {
			if d.Rounds[i].Invite == r.Invite && d.Rounds[i].Member == r.Member {
				return fmt.Errorf("member %q already concluded invitation round %d in review round %d; one invitation carries one verdict per reviewer — a fresh independent re-review needs a new invitation", r.Member, r.Invite, d.Rounds[i].Round)
			}
		}
		gate = p.SnapshotBefore(d.Rounds, r.Invite)
	} else if r.Kind == "" && r.Decision != p.DecisionInvite && r.Decision != p.DecisionReset {
		// The default single reviewer can follow a completed review unit as
		// its independent re-review, but it can never cover a delivery
		// invitation the history still holds open: the invited reviewers
		// stand or fall together, and a default vote must not step in front
		// of the group that has not spoken. The Lead's design-reset record
		// organizes nobody and supersedes nothing, so it lands any time.
		if open := openDeliveryInvite(d.Rounds); open > 0 {
			return fmt.Errorf("the delivery invitation at round %d is still open — its invited reviewers have not all concluded; a conclusion without an invitation cannot stand in for the invited review unit", open)
		}
	}
	if err := findingRefs(d.Rounds, r.Findings, gate); err != nil {
		return err
	}
	if r.Object != "" {
		// A non-code object binds the bytes actually archived this task: the
		// stated digest must name content in this claim's artifact archive
		// and hash to it. A fabricated, foreign or corrupted digest is a
		// diagnosable refusal — nothing enters the history.
		if err := verifyArchivedObject(s.artifactDir(j.Project.Name, j.Issue.ID), r.Object, r.ObjectDigest); err != nil {
			return err
		}
	}
	if r.Decision == "approve" {
		// The shared kind rule: a consult conclusion gates on nothing, a
		// partial object pass never gates the candidate, a specialist
		// answers the snapshot's open blockers and evidence gaps — it is
		// never required to adjudicate another reviewer's systemic finding
		// — and the delivery review answers every open blocker, gap and
		// design reset.
		if open := p.UnresolvedForReview(r.Kind, r.Object, gate, r.Findings); len(open) > 0 {
			return fmt.Errorf("approval over unresolved findings %s: state each one's fate — resolved or overturned with this round's basis", p.FormatFindings(open))
		}
	}
	d.Rounds = append(d.Rounds, r)
	return d.save(ctx, j.Project, j.Issue.ID)
}

func sameReview(a, b p.Review) bool { return reflect.DeepEqual(a, b) }

// reviewRounds serves the issue's recorded formal review history under the
// live claim. It is read-only and grants no authority: a record write whose
// outcome is unknown is reconciled by checking these authoritative facts
// before the Team adopts a conclusion or re-submits the exact same record.
// No claim, an expired claim or another issue's claim is refused like every
// other claim-bound execution operation.
func (s *Server) reviewRounds(ctx context.Context, key string) ([]p.Review, error) {
	j, err := s.current(key, false)
	if err != nil {
		return nil, err
	}
	d, err := readDecision(ctx, j.Project, j.Issue.ID)
	if err != nil {
		return nil, err
	}
	if d.Rounds == nil {
		return []p.Review{}, nil
	}
	return d.Rounds, nil
}

// kindLabel names an organizational review kind for a diagnosis: an empty
// kind is the delivery review that can publish the candidate.
func kindLabel(kind string) string {
	switch kind {
	case p.KindSpecialist:
		return "specialist"
	case p.KindConsult:
		return "consult"
	}
	return "delivery"
}

// shortDigest bounds a digest or revision for a refusal message.
func shortDigest(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	if s == "" {
		return "none"
	}
	return s
}

// openDeliveryInvite reports the round of the latest record that opens a
// complete-candidate review — a delivery-kind invitation — when its invited
// delivery reviewers have not all concluded, or 0 when the latest delivery
// review opening is a conclusion (or no invitation is open at all). The
// default single reviewer may follow a completed unit as the independent
// re-review, but a still-open invitation stands in the way: a conclusion
// without an invitation must not cover a group that has not spoken.
func openDeliveryInvite(rounds []p.Review) int {
	open := 0
	for i := range rounds {
		r := rounds[i]
		if r.Decision == p.DecisionInvite && len(p.InvitedDelivery(&r)) > 0 {
			open = r.Round
			continue
		}
		if r.Kind == "" && r.Invite == 0 && r.Decision != p.DecisionInvite && r.Decision != p.DecisionReset {
			open = 0 // an independent default conclusion supersedes the open unit
		}
	}
	if open == 0 {
		return 0
	}
	inv := p.InvitationOf(rounds, open)
	concluded := map[string]bool{}
	for i := range rounds {
		if rounds[i].Invite == open && rounds[i].Kind == "" {
			concluded[rounds[i].Member] = true
		}
	}
	for _, m := range p.InvitedDelivery(inv) {
		if !concluded[m] {
			return open
		}
	}
	return 0
}

// findingRefs checks the record's finding entries against the recorded
// history: every finding in a persisted record carries its tracker ID (the
// program assigns new ids, so nothing enters the replay untracked), a
// reference must name a finding the record's own snapshot tracks — an
// invited reviewer cannot reference a co-member's conclusion it never saw —
// a known finding cannot restate the severity it was first recorded with,
// and a brand-new finding enters open — a resolution is a judgment over
// something already recorded — carrying exactly the tracker ID the program
// would assign next over the full recorded history, so no hand-written ID
// can enter the tracker out of order or close a finding nobody recorded.
// The reviewer's own handoff is stricter still: there a new finding never
// carries an ID; the program assigns it.
func findingRefs(rounds []p.Review, stated []p.Finding, gate []p.Review) error {
	for i := range stated {
		if stated[i].ID == "" {
			return fmt.Errorf("finding %d: every finding in a recorded round carries its tracker ID; the program assigns new ids", i+1)
		}
	}
	tracked := p.ReplayFindings(gate)
	hist := rounds
	for _, f := range stated {
		prev, ok := tracked[f.ID]
		if ok {
			if prev.Severity != f.Severity {
				return fmt.Errorf("finding %q stays %s: a restatement cannot change the severity it was recorded with", f.ID, prev.Severity)
			}
			continue
		}
		if f.Status == p.StatusResolved || f.Status == p.StatusOverturned {
			return fmt.Errorf("finding %q is new to the tracker and cannot arrive %s; record it open first", f.ID, f.Status)
		}
		next := p.NextFindingID(hist)
		if f.ID != next {
			return fmt.Errorf("unknown finding %q: judge the ids the recorded history holds, or take the next tracker id %s for a new finding", f.ID, next)
		}
		hist = append(hist, p.Review{Findings: []p.Finding{f}})
	}
	return nil
}

// appendRound adds a delivered review to the issue's history. Only a
// verified legacy result — an unnumbered review in the genuine old format —
// is inserted here, numbered after the recorded rounds: deliveredRound has
// already refused everything that is not a genuine legacy record, so the
// number is simply the next one. A structured round was recorded while the
// run was live and is never appended twice.
func appendRound(rounds []p.Review, r p.Review) []p.Review {
	if r.Round != 0 {
		return rounds
	}
	r.Round = len(rounds) + 1
	return append(rounds, r)
}

// deliveredRound verifies a ready result's review against the history
// recorded before delivery. snap is the size of the recorded history this
// claim received at claim time — the boundary between earlier executions'
// conclusions and this claim's own records. The Server recomputes the
// delivery decision from that history instead of trusting the submitting
// team. A snapshot round needs a verified interrupted delivery. Every
// structured round must be byte-identical to its recorded form and the
// latest delivery-kind conclusion the full history still supports. A later
// formal conclusion supersedes an earlier approval; a consult conclusion
// never does, a delivery invitation nobody answered yet supersedes it, and
// open formal findings block any delivery. An approval naming a non-code
// object is a partial pass and never publishes the candidate. A legacy
// result carries no round and no structured field — the genuine old format
// only: anything else stripped of its number is refused, as is a legacy
// approval from a claim that already recorded structured rounds. Legacy
// keeps the older delivery semantics — the Server numbers it at delivery —
// and it can stand only on a history it is able to read: any new-format
// record — an invitation event, an invited kind, an assigned scope — is
// beyond the legacy contract, so a legacy approval never publishes over it
// and an old team can never bypass the newer gates. While a formal blocker
// or evidence gap is still open, an unnumbered approval must not publish.
// Consult conclusions never gate, so they cannot block a legacy delivery
// either.
func (s *Server) deliveredRound(ctx context.Context, d *decision, j p.Job, r p.Result) error {
	snap := len(j.Rounds)
	v := r.Review
	if v.Object != "" {
		return errors.New("submission: a partial approval of a non-code object never publishes the candidate; review the candidate itself and deliver that approval")
	}
	if v.Round > 0 {
		if v.Round <= snap {
			if j.Recovery != nil && j.Recovery.Head == r.Head {
				// The recovery claim resubmits the recorded approval it was
				// handed: re-verify the basis and the named evidence gaps
				// against the Server's current truth instead of demanding a
				// complete receipt that never existed (#820).
				return s.verifyRecovery(ctx, j, *d, r)
			}
			return s.verifyResume(ctx, j, *d, r)
		}
		var prev *p.Review
		for i := range d.Rounds {
			if d.Rounds[i].Round == v.Round {
				prev = &d.Rounds[i]
				break
			}
		}
		if prev == nil {
			return fmt.Errorf("submission: review round %d was never recorded under this claim; record the conclusion through the review entry before delivering", v.Round)
		}
		if !sameReview(*prev, v) {
			return errors.New("submission: the delivered review differs from the recorded round with the same number; history cannot be rewritten")
		}
		rec, reasons := p.DeliveryReadiness(d.Rounds, v.Head, v.Base, v.Digest)
		if len(reasons) > 0 {
			return fmt.Errorf("submission: the recorded review history does not support delivery: %s", strings.Join(reasons, "; "))
		}
		if !sameReview(rec, v) {
			return fmt.Errorf("submission: review round %d is superseded by recorded round %d; only the latest delivery conclusion the history supports can publish", v.Round, rec.Round)
		}
		// A fresh delivery of a newly recorded approval also needs its own
		// review session fully archived: the approval's basis binds journal
		// summaries whose Files originals must all sit in the archive
		// (#820).
		if err := s.verifyApprovalEvidence(ctx, j, rec); err != nil {
			return err
		}
		return nil
	}
	if !legacyReview(v) {
		return errors.New("submission: an unnumbered review with structured fields is not a legacy record; deliver the recorded round instead")
	}
	for i := range d.Rounds {
		if d.Rounds[i].Round > snap {
			return errors.New("submission: this claim already recorded structured review rounds; deliver the recorded round instead of an unnumbered legacy approval")
		}
	}
	if v.Decision != "approve" {
		return nil
	}
	// A legacy review can only stand on a history it is able to read: any
	// new-format record — an invitation event, an invited kind, an assigned
	// scope — is beyond the legacy contract, so a legacy approval can never
	// publish over it and an old team can never bypass the newer gates.
	for i := range d.Rounds {
		if modernRound(d.Rounds[i]) {
			return errors.New("submission: the recorded review history holds records a legacy review cannot answer — invitation events, invited kinds or assigned scopes; deliver through the recorded round instead")
		}
	}
	if open := p.UnresolvedGating(d.Rounds, nil); len(open) > 0 {
		return fmt.Errorf("submission: the recorded history still holds unresolved findings %s; a review bound to a recorded round must resolve or overturn each one before the candidate publishes", p.FormatFindings(open))
	}
	return nil
}

// verifyArchivedObject confirms a record's non-code object binds content
// this task actually archived: the digest must be a 64-character lowercase
// SHA-256 naming a file in this claim's artifact archive, and the archived
// content must hash back to it. A fabricated digest, content from another
// task's archive and a corrupted entry all refuse with a diagnosable error,
// and the record never enters the history.
func verifyArchivedObject(dir, name, digest string) error {
	if len(digest) != 64 {
		return fmt.Errorf("object %s: digest %q is not a 64-character SHA-256 content digest", name, digest)
	}
	if _, err := hex.DecodeString(digest); err != nil || digest != strings.ToLower(digest) {
		return fmt.Errorf("object %s: digest %q is not lowercase hex", name, digest)
	}
	f, err := os.OpenInRoot(dir, digest)
	if err != nil {
		// An already-compressed formal artifact verifies through its
		// archived copy: the decompressed content must hash back too.
		adir := dir
		if cerr := decompressArtifact(adir, digest, io.Discard); cerr == nil {
			return nil
		}
		return fmt.Errorf("object %s: no archived content %s in this task's artifact archive; a review object binds content a member published through CV_ARTIFACT_DIR, never a stated digest", name, digest)
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("object %s: archived %s is not a regular content file", name, digest)
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return fmt.Errorf("object %s: read archived %s: %v", name, digest, err)
	}
	if got := fmt.Sprintf("%x", h.Sum(nil)); got != digest {
		return fmt.Errorf("object %s: archived %s hashes to %s; the archive entry is corrupt or was replaced", name, digest, got)
	}
	return nil
}

// legacyReview reports whether an unnumbered review is the genuine old
// format: round zero — never a negative number — no structured field set,
// a Member binding included, and none of the roster-protocol fields — the
// organizational kind, the invitation round, the assigned scope or an
// assignment list, and never the invitation decision itself. A modern
// record missing only its round number is not legacy and must deliver
// through its recorded round.
func legacyReview(v p.Review) bool {
	return v.Round == 0 && v.Member == "" && v.Reviewer == "" && v.Guidance == "" &&
		v.Scope == "" && v.Acceptance == "" && v.Evidence == "" && v.Architecture == "" &&
		v.Object == "" && v.ObjectDigest == "" && len(v.Findings) == 0 &&
		v.Kind == "" && v.Assigned == "" && v.Invite == 0 && len(v.Assignments) == 0 &&
		v.Decision != p.DecisionInvite && v.Decision != p.DecisionReset
}

// modernRound reports whether a recorded round carries a field the legacy
// review contract cannot express: the invitation event, the Lead's
// design-reset record, a reset finding, an invited organizational kind, the
// invitation round a conclusion answers or the formal scope it was
// assigned. A history holding any of these is beyond what an unnumbered
// legacy approval can answer, so an old team can never bypass the newer
// gates — including the design reset, which a legacy review can neither
// see nor settle.
func modernRound(r p.Review) bool {
	if r.Decision == p.DecisionInvite || r.Decision == p.DecisionReset || r.Kind != "" ||
		r.Invite != 0 || r.Assigned != "" || len(r.Assignments) > 0 {
		return true
	}
	for i := range r.Findings {
		if r.Findings[i].Severity == p.SeverityReset {
			return true
		}
	}
	return false
}

// reviewLog serves the issue's recorded review history to the console's
// authenticated reader: every formal conclusion with its round, reviewer,
// guidance version, scope, findings and evidence — the same records the
// teams' prompts render, queried read-only under the /api/logs/* path.
// It needs no execution claim, and no Team tool or public comment channel
// exposes it.
//
// With decision=1 the same path answers one aggregate object instead of the
// plain array: the shared readiness rule recomputed over the recorded
// history — whether it supports a delivery of the latest bound candidate,
// every blocking reason, and the round that would publish — next to the
// full history, so an authorized reader can see each party's conclusion and
// the exact pass or block basis. The read adds no write operation anywhere.
func (s *Server) reviewLog(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	project, issue := q.Get("project"), q.Get("issue")
	pr, ok := s.projects[project]
	if !ok || issue == "" {
		http.NotFound(w, r)
		return
	}
	d, err := readDecision(r.Context(), pr, issue)
	if err != nil {
		http.Error(w, obs.HTTPError(w, err.Error()), http.StatusUnprocessableEntity)
		return
	}
	if d.Rounds == nil {
		d.Rounds = []p.Review{}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if q.Get("decision") == "" {
		_ = json.NewEncoder(w).Encode(d.Rounds)
		return
	}
	// The aggregate judges the candidate the history's latest delivery
	// conclusion binds — the same scan the readiness rule runs: only a
	// delivery-kind conclusion or a delivery-kind invitation moves it. A
	// pure consult (or specialist, or object) invitation opens no delivery
	// review and must never pose as the candidate an approval would
	// publish; an empty history has none and cannot deliver.
	head, base, digest := "", "", ""
	for i := range d.Rounds {
		rr := d.Rounds[i]
		switch {
		case rr.Kind == "" && rr.Decision != p.DecisionInvite && rr.Decision != p.DecisionReset:
			head, base, digest = rr.Head, rr.Base, rr.Digest
		case rr.Decision == p.DecisionInvite && len(p.InvitedDelivery(&rr)) > 0:
			head, base, digest = rr.Head, rr.Base, rr.Digest
		}
	}
	rec, reasons := p.DeliveryReadiness(d.Rounds, head, base, digest)
	agg := struct {
		Ready       bool        `json:"ready"`
		Reasons     []string    `json:"reasons,omitempty"`
		Approval    *p.Review   `json:"approval,omitempty"`
		StaleResets []p.Finding `json:"stale_resets,omitempty"`
		Rounds      []p.Review  `json:"rounds"`
	}{Ready: len(reasons) == 0, Reasons: reasons, Rounds: d.Rounds}
	if len(reasons) == 0 {
		agg.Approval = &rec
	}
	// The design resets whose settlement does not apply to this candidate
	// and issue version, with their original tracker IDs: the next reviewer
	// picks each ID up, states this round's basis, and settles it again on
	// the work actually delivered.
	if head != "" {
		agg.StaleResets = p.UnsettledResets(d.Rounds, head, base, digest)
	}
	_ = json.NewEncoder(w).Encode(agg)
}
