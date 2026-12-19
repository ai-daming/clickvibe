package team

import (
	"context"
	"fmt"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The team side of the review contract: what a formal reviewer conclusion
// records, how findings stay tracked across rounds, reviewers and claims,
// and how the history reaches whoever reviews next. The replay and the
// approval gate live in the protocol package, so the Team and the Server
// enforce exactly the same rules. The program binds the objective facts —
// round, reviewer identity, guidance version, candidate, baseline and issue
// version — so identity and version never depend on the model transcribing
// them; the reviewer states the judgment itself. A minimal decision with
// only a natural summary stays valid.

// findingState reconstructs the tracker from the run's history.
func findingState(rounds []protocol.Review) map[string]protocol.Finding {
	return protocol.ReplayFindings(rounds)
}

// openFindings lists the findings a decision still has to answer for.
func openFindings(rounds []protocol.Review) []protocol.Finding {
	return protocol.UnresolvedFindings(rounds, nil)
}

// validateReviewHandoff checks a reviewer's structured handoff at the tool
// boundary, before any record exists, so the reviewer gets the diagnosis and
// can restate it in the same session: findings must carry their own
// contract, each tracked finding is stated once, referenced IDs must be
// tracked and cannot restate the severity a finding was recorded with, a
// new finding enters open, a non-code object must resolve to exactly one
// archived content, and a full approval must answer for every open blocker
// and evidence gap after this round's own judgments — silence never closes
// a finding, a restated severity never downgrades one. An approval naming
// an object is a partial pass: it is recorded, never published, so it is
// not gated by the candidate's open findings.
func (t *team) validateReviewHandoff(op *operation) error {
	t.mu.Lock()
	rounds := append([]protocol.Review(nil), t.rounds...)
	t.mu.Unlock()
	if op.ObjectDigest != "" && op.Object == "" {
		return fmt.Errorf("an object digest needs the object it digests")
	}
	if op.Object != "" {
		archived, err := t.resolveArtifact(op.Object)
		if err != nil {
			return err
		}
		if op.ObjectDigest != "" && op.ObjectDigest != archived {
			return fmt.Errorf("object %s: the stated digest does not match the archived content", op.Object)
		}
		// Lock the program-resolved digest into the accepted handoff: the
		// record is built only from exactly this content, so a same-named
		// object republished before the record is built is refused instead
		// of silently rebinding the review to different bytes.
		op.lockedDigest = archived
	}
	if err := protocol.ValidateFindingRefs(rounds, op.Findings); err != nil {
		return err
	}
	tracked := findingState(rounds)
	seen := map[string]bool{}
	for i := range op.Findings {
		f := op.Findings[i]
		if err := f.Validate(); err != nil {
			return fmt.Errorf("finding %d: %v", i+1, err)
		}
		if f.ID != "" {
			if seen[f.ID] {
				return fmt.Errorf("finding %q is stated more than once; state each tracked finding once", f.ID)
			}
			seen[f.ID] = true
			if prev, ok := tracked[f.ID]; ok && prev.Severity != f.Severity {
				return fmt.Errorf("finding %q stays %s: a restatement cannot change the severity it was recorded with", f.ID, prev.Severity)
			}
		} else if f.Status == protocol.StatusResolved || f.Status == protocol.StatusOverturned {
			return fmt.Errorf("a new finding enters the tracker open; state its id to judge one the history holds: %q", f.Title)
		}
	}
	if op.Action != "approve" || op.Object != "" {
		return nil
	}
	if open := protocol.UnresolvedFindings(rounds, op.Findings); len(open) > 0 {
		return fmt.Errorf("approval over unresolved findings %s: state each one's fate — resolved or overturned with this round's basis", protocol.FormatFindings(open))
	}
	return nil
}

// resolveArtifact resolves a shared artifact name to its archived content
// digest, so a non-code review object binds the bytes actually published
// instead of the model's transcription. The name must match exactly one
// archived content across members: an unknown name and a name published
// with conflicting contents are both refused — the program binds the
// object, never the model's word.
func (t *team) resolveArtifact(name string) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	digest := ""
	conflict := false
	for _, m := range t.members {
		if m.archived == nil {
			continue
		}
		if d, ok := m.archived[name]; ok {
			if digest != "" && digest != d {
				conflict = true
			}
			digest = d
		}
	}
	switch {
	case digest == "":
		return "", fmt.Errorf("object %q is not in the shared archive; name a file a member published through CV_ARTIFACT_DIR", name)
	case conflict:
		return "", fmt.Errorf("object %q matches several archived contents; name the exact file", name)
	}
	return digest, nil
}

// buildReviewRecord assembles one formal conclusion's record: the
// reviewer's judgment plus the facts only the program can bind. Tracked
// references are validated, new findings get their program-assigned IDs,
// and a stated non-code object is bound to the archived content digest.
func (t *team) buildReviewRecord(rev *member, op operation, cand, decision string) (protocol.Review, error) {
	t.mu.Lock()
	rounds := append([]protocol.Review(nil), t.rounds...)
	digest, base := t.job.Digest, t.job.Base
	t.mu.Unlock()
	rec := protocol.Review{
		Decision: decision, Message: op.Summary,
		Head: cand, Base: base, Digest: digest,
		Round: len(rounds) + 1,
		Scope: op.Scope, Acceptance: op.Acceptance,
		Evidence: op.Evidence, Architecture: op.Architecture,
	}
	if rev.prof != nil {
		rec.Reviewer = rev.prof.def.ID
		rec.Guidance = rev.prof.version
	} else {
		rec.Reviewer = "builtin"
		rec.Guidance = defaultVersion(rev.role, rev.argv)
	}
	// The actual team member is bound explicitly; Reviewer stays the
	// definition the judgment ran under.
	rec.Member = rev.id
	if op.Object != "" {
		archived, err := t.resolveArtifact(op.Object)
		if err != nil {
			return protocol.Review{}, err
		}
		if op.lockedDigest == "" {
			return protocol.Review{}, fmt.Errorf("object %s: the handoff was never accepted at the tool boundary; a record binds only the digest the accepted handoff locked", op.Object)
		}
		if archived != op.lockedDigest {
			return protocol.Review{}, fmt.Errorf("object %s: the archived content changed after the handoff was accepted (%s → %s); restate the handoff over the current object — a record never silently rebinds new content", op.Object, op.lockedDigest, archived)
		}
		rec.Object = op.Object
		rec.ObjectDigest = archived
	}
	tracked := findingState(rounds)
	for i := range op.Findings {
		f := op.Findings[i]
		if f.ID == "" {
			f.ID = protocol.NextFindingID(append(rounds, rec))
		} else if _, ok := tracked[f.ID]; !ok {
			return protocol.Review{}, fmt.Errorf("unknown finding %q", f.ID)
		}
		if f.Status == "" {
			f.Status = protocol.StatusOpen
		}
		rec.Findings = append(rec.Findings, f)
	}
	return rec, rec.Validate()
}

// trackRound appends one recorded conclusion to the run's history. It runs
// only after the Server accepted the record: the run's numbering, tracker
// and prompts mirror what the Server actually holds, so a failed or
// ambiguous write cannot desynchronize the next round number or silently
// reuse a finding's fate.
func (t *team) trackRound(r protocol.Review) {
	t.mu.Lock()
	t.rounds = append(t.rounds, r)
	t.mu.Unlock()
}

// persistRound pushes a conclusion to the Server while the run continues,
// so an interrupted run never loses what the reviewer already concluded.
// The caller decides what a failed record means: an approval whose record
// did not land never publishes and never carries, a changes or wait stays a
// visible gap to the Lead. An unknown outcome is never retried — the next
// conclusion would collide with a possibly-recorded round — and the next
// claim reads the Server's records back.
func (t *team) persistRound(ctx context.Context, r protocol.Review) error {
	rec, ok := t.sink.(protocol.ReviewRecorder)
	if !ok {
		return nil
	}
	return rec.RecordReview(ctx, r)
}

// cutText bounds one rendered text on rune boundaries and marks the cut,
// so findings in any language stay valid UTF-8 in the prompts.
func cutText(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) <= max {
		return s
	}
	cut := 0
	for i := range s {
		if i > max {
			break
		}
		cut = i
	}
	return s[:cut] + " …"
}

// renderRound renders one recorded conclusion for the prompts of whoever
// reviews or leads next: the program-bound facts, the stated judgment, and
// the findings this round dealt with.
func renderRound(r protocol.Review) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Round %d — %s by reviewer %s (guidance %s)", r.Round, r.Decision, r.Reviewer, r.Guidance)
	if r.Head != "" {
		fmt.Fprintf(&b, ", candidate %s", short(r.Head))
	}
	if r.Base != "" {
		fmt.Fprintf(&b, ", baseline %s", short(r.Base))
	}
	if r.Digest != "" {
		fmt.Fprintf(&b, ", issue version %s", short(r.Digest))
	}
	b.WriteString("\n")
	for _, pair := range [][2]string{
		{"Scope", r.Scope}, {"Acceptance", r.Acceptance}, {"Object", renderObject(r)},
		{"Evidence", r.Evidence}, {"Architecture", r.Architecture},
	} {
		if pair[1] != "" {
			fmt.Fprintf(&b, "%s: %s\n", pair[0], cutText(pair[1], 800))
		}
	}
	for _, f := range r.Findings {
		fmt.Fprintf(&b, "- %s (%s", f.ID, f.Severity)
		if f.Status != "" && f.Status != protocol.StatusOpen {
			fmt.Fprintf(&b, ", %s", f.Status)
		} else {
			b.WriteString(", open")
		}
		fmt.Fprintf(&b, "): %s\n", f.Title)
		if f.Detail != "" {
			fmt.Fprintf(&b, "  detail: %s\n", cutText(f.Detail, 400))
		}
		if f.Basis != "" {
			fmt.Fprintf(&b, "  basis: %s\n", cutText(f.Basis, 400))
		}
	}
	if r.Message != "" {
		fmt.Fprintf(&b, "Conclusion: %s\n", cutText(r.Message, 800))
	}
	return b.String()
}

func renderObject(r protocol.Review) string {
	if r.Object == "" {
		return ""
	}
	if r.ObjectDigest != "" {
		return fmt.Sprintf("%s (digest %s)", r.Object, short(r.ObjectDigest))
	}
	return r.Object
}

// reviewHistory renders the issue's formal review history for the Lead and
// the Reviewer: every recorded conclusion with its scope, findings and
// basis, so any change of reviewer keeps the other reviewers' findings and
// how to re-check them.
func (t *team) reviewHistory() string {
	t.mu.Lock()
	rounds := append([]protocol.Review(nil), t.rounds...)
	t.mu.Unlock()
	if len(rounds) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("# Review history\n\nEvery formal conclusion recorded for this issue, oldest first. Findings nobody mentioned again stay open; resolved and overturned judgments carry the basis they were judged on.\n\n")
	for _, r := range rounds {
		b.WriteString(renderRound(r))
		b.WriteString("\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// previousFindings renders the tracked findings for the Reviewer: each
// finding's latest state and the basis behind it, with what a re-review
// must state about each one.
func (t *team) previousFindings() string {
	t.mu.Lock()
	rounds := append([]protocol.Review(nil), t.rounds...)
	t.mu.Unlock()
	state := findingState(rounds)
	if len(state) == 0 {
		return ""
	}
	ids := make([]string, 0, len(state))
	for id := range state {
		ids = append(ids, id)
	}
	protocol.SortFindingIDs(ids)
	var b strings.Builder
	b.WriteString("# Previous findings\n\nThese findings are tracked across rounds. Re-judge each one on this candidate: reference it by ID with status open, resolved or overturned and this round's basis. A finding you do not mention stays open. An approval must answer for every open blocker and evidence gap.\n\n")
	for _, id := range ids {
		f := state[id]
		fmt.Fprintf(&b, "- %s (%s, %s): %s\n", f.ID, f.Severity, f.Status, f.Title)
		if f.Detail != "" {
			fmt.Fprintf(&b, "  detail: %s\n", cutText(f.Detail, 400))
		}
		if f.Basis != "" {
			fmt.Fprintf(&b, "  basis: %s\n", cutText(f.Basis, 400))
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// workerFindings renders the still-open blockers for a reworking Worker, so
// rework knows which tracked findings its round has to address.
func (t *team) workerFindings() string {
	t.mu.Lock()
	rounds := append([]protocol.Review(nil), t.rounds...)
	t.mu.Unlock()
	open := openFindings(rounds)
	if len(open) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("Open tracked findings:\n")
	for _, f := range open {
		fmt.Fprintf(&b, "- %s (%s): %s\n", f.ID, f.Severity, f.Title)
		if f.Detail != "" {
			fmt.Fprintf(&b, "  detail: %s\n", cutText(f.Detail, 400))
		}
	}
	return strings.TrimRight(b.String(), "\n")
}
