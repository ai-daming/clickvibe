package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The #820 delivery-recovery path. When a delivery was interrupted before
// its final ready receipt — the Runner failed after the formal approval was
// recorded, and the approved candidate survives in the formal task branch
// or the saved development progress — the next dispatch names, in the
// Job's Recovery block, the recorded approval it could still verify, so
// the taking-over team reuses that approval and produces only the
// mandatory delivery evidence Missing lists. The complete receipt keeps
// its precedence: while it resumes, the job travels as ResumeEvidence and
// no recovery is named. A recorded receipt that cannot resume — the
// progress is retained, the receipt's log original is gone, the human
// feedback moved — does not by itself invalidate the recorded approval;
// recovery re-verifies its basis and names it only when that basis still
// supports the actual recovery candidate. Approval of an unverifiable
// basis is never presumed:
// any mismatched plan, check list, superseding conclusion or unknown basis
// takes the ordinary flow.
//
// Job.Head keeps its formal task-branch semantics everywhere; Recovery.Head
// is the actual recovery candidate the recorded approval binds — the same
// commit when it sits on the formal branch, the saved progress candidate
// when the approval judged work that only progress holds.

// offerRecovery runs at dispatch, under the issue lock, after the complete
// receipt path had its chance: a job whose claim carries no ResumeEvidence
// — no receipt at all, or a recorded receipt that cannot resume — may
// name a verifiable recorded approval instead. A live body proposal keeps
// the acceptance basis undecided, so it blocks recovery like it blocks the
// receipt path.
func (s *Server) offerRecovery(ctx context.Context, j *p.Job, jp *p.JobProgress, d decision) {
	if j.Recovery != nil || j.ResumeEvidence != "" || liveProposal(&d, j.Issue) {
		return
	}
	// There is at most one recovery candidate: the actual recovery state
	// is either the differing saved progress or the formal head — never
	// both, and the old head never falls back over the other.
	cand, ok := recoveryCandidate(*j, jp)
	if !ok {
		return
	}
	// A hosted-CI failure bound to this candidate — directly, or through
	// the handoff's queue derivation when the checks ran on its synthesized
	// candidate — is still owed its Lead repair: the diagnosis travels in
	// the handoff and the Lead must actually start on it before any
	// recorded approval re-delivers the same failing commit (#988). A
	// failure bound to another candidate never blocks this one.
	if d.Handoff.BindsCI(cand) {
		return
	}
	if cand != j.Head {
		if err := verifyObject(ctx, j.Project.Path, cand); err != nil {
			return
		}
	}
	rec, missing, changed, err := s.recoveryPlan(ctx, *j, cand, d)
	if err != nil {
		slog.Info("delivery recovery unavailable", "project", j.Project.Name, "issue", j.Issue.ID,
			"candidate", shortDigest(cand), "reason", Safe(err))
		return
	}
	j.Recovery = &p.DeliveryRecovery{Head: rec.Head, Missing: missing, FeedbackChanged: changed}
}

// recoveryCandidate names the actual recovery candidate: the saved
// progress candidate when the progress ref holds work beyond the formal
// head — that state, not the old formal head, is what a takeover would
// recover — and the formal head only when no differing progress exists.
// The old formal head never substitutes for an uncovered candidate and
// never falls back over unreviewed progress: the recorded approval must
// bind the actual recovery candidate or recovery is refused (#820).
func recoveryCandidate(j p.Job, jp *p.JobProgress) (string, bool) {
	if jp != nil && jp.Candidate != "" && jp.Candidate != j.Head {
		return jp.Candidate, true
	}
	return j.Head, j.Head != ""
}

// recoveryPlan verifies, against the Server's persisted facts, that the
// recorded history still supports delivering the exact recovery candidate
// on the strength of an approval whose basis is provably unchanged. It
// returns that recorded approval, the mandatory evidence still missing
// (Pending minus what the archive already confirms), and whether human
// feedback arrived after the approval — a change the Lead reads and judges
// before reusing anything. Any unverifiable fact refuses with a reason and
// the ordinary flow applies.
func (s *Server) recoveryPlan(ctx context.Context, j p.Job, candidate string, d decision) (p.Review, []p.EvidenceItem, bool, error) {
	rec, why := p.DeliveryReadiness(d.Rounds, candidate, j.Base, j.Digest)
	if len(why) > 0 {
		return p.Review{}, nil, false, errors.New(strings.Join(why, "; "))
	}
	if rec.Decision != "approve" || rec.Object != "" {
		return p.Review{}, nil, false, errors.New("the recorded delivery conclusion is not a full-candidate approval")
	}
	// The reused round must be a structurally complete approval with the
	// delivery evidence it published — the same bar the archived receipt
	// path holds (archivedReady), never a weaker reuse gate.
	if err := rec.Validate(); err != nil {
		return p.Review{}, nil, false, fmt.Errorf("the recorded approval is incomplete: %w", err)
	}
	if strings.TrimSpace(rec.Evidence) == "" {
		return p.Review{}, nil, false, errors.New("the recorded approval carries no delivery evidence")
	}
	if rec.Basis == nil {
		return p.Review{}, nil, false, errors.New("the recorded approval carries no review basis; it cannot be re-checked")
	}
	if rec.Head != candidate || rec.Base != j.Base || rec.Digest != j.Digest {
		// The candidate asked about is not the one the approval judged —
		// most notably an unreviewed progress candidate the old approval
		// never covered. No fallback to any other recorded head.
		return p.Review{}, nil, false, errors.New("the recorded approval binds another candidate, baseline or issue version")
	}
	if err := rec.Basis.Valid(); err != nil {
		return p.Review{}, nil, false, fmt.Errorf("the recorded approval's basis is malformed: %w", err)
	}
	if rec.Basis.Pending == nil {
		return p.Review{}, nil, false, errors.New("the recorded approval collected no pending-evidence snapshot; the delivery gaps cannot be enumerated")
	}
	// The plan the review judged is the plan recorded for that exact issue
	// version. A re-bound or revised plan changed the review basis: the
	// ordinary flow re-reviews. A review conducted without a recorded plan
	// stays recoverable on its other bound facts, but never over a plan
	// that appeared afterwards.
	switch {
	case d.Spec == "" && d.SpecDigest == "":
		if j.Project.RequireSpec {
			// A project that requires a recorded plan cannot recover an
			// approval conducted without one: the delivery gate demands a
			// bound plan the recovery could never produce.
			return p.Review{}, nil, false, errors.New("the project requires a recorded plan and the reviewed issue version has none")
		}
		if rec.Basis.Spec != "" || rec.Basis.SpecDigest != "" {
			return p.Review{}, nil, false, errors.New("the recorded plan for the reviewed issue version changed")
		}
	case d.SpecDigest == rec.Digest:
		if rec.Basis.SpecDigest != rec.Digest || rec.Basis.Spec != d.Spec {
			return p.Review{}, nil, false, errors.New("the recorded plan for the reviewed issue version changed")
		}
	default:
		return p.Review{}, nil, false, errors.New("the recorded plan for the reviewed issue version changed")
	}
	// An empty digest is unknown, never "no feedback": the claim-time
	// digest of even an empty thread is non-empty (FeedbackDigest of the
	// marshalled row list). A basis without the digest cannot re-check the
	// feedback basis and refuses recovery — it never presumes a match.
	if rec.Basis.FeedbackHuman == "" {
		return p.Review{}, nil, false, errors.New("the recorded approval names no human-feedback digest; its feedback basis cannot be re-checked")
	}
	// A mismatch flags the change for the Lead's judgment; it is not a
	// silent refusal and not a silent reuse.
	changed := j.FeedbackHuman != rec.Basis.FeedbackHuman
	// A changed check list changed what the round's checks covered. An
	// absent fingerprint with checks configured is equally unverifiable;
	// with no checks configured an absent fingerprint is the recorded
	// no-checks set.
	if rec.Basis.Checks == "" && len(j.Project.Checks) > 0 || rec.Basis.Checks != "" && rec.Basis.Checks != p.CheckSet(j.Project.Checks) {
		return p.Review{}, nil, false, errors.New("the configured check list changed since the recorded approval")
	}
	missing := make([]p.EvidenceItem, 0, len(rec.Basis.Pending))
	for _, item := range rec.Basis.Pending {
		if err := s.confirmedEvidence(ctx, j, item); err != nil {
			// The Missing copy carries the actual archive gap, bounded and
			// redacted to one line with its identifying digests and event
			// anchors kept. The recorded approval's Note and Key stay
			// untouched: Note is free description, Key is the identity.
			gap := item
			gap.Note = Safe(err)
			missing = append(missing, gap)
		}
	}
	return rec, missing, changed, nil
}

// confirmedEvidence re-checks one pending ledger entry against what this
// issue's archive actually holds: an entry anchored to an archived event
// names that exact event file, and the material it describes must be
// there — a streamed original through its manifest, an artifact through
// its archived content. A missing or mismatched anchor is a named gap,
// never a presumption of preservation.
func (s *Server) confirmedEvidence(ctx context.Context, j p.Job, item p.EvidenceItem) error {
	adir := s.artifactDir(j.Project.Name, j.Issue.ID)
	if item.Kind == p.EvidenceKindReview && item.Event != "" {
		// A review-evidence entry anchors the deterministic journal summary
		// event of one reviewer launch. The summary alone never passes: its
		// every Files entry — model originals, native evidence, meta — must
		// sit in the original store with a present manifest, so the approval's
		// own review basis survives a takeover, not just a description of it.
		b, err := os.ReadFile(filepath.Join(s.logdir(j.Project.Name, j.Issue.ID), item.Event+".json"))
		if err != nil {
			return fmt.Errorf("journal summary %s is not archived", shortDigest(item.Event))
		}
		var event p.Event
		if json.Unmarshal(b, &event) != nil {
			return fmt.Errorf("journal summary %s is unreadable", shortDigest(item.Event))
		}
		if event.Kind != p.JournalKind {
			return fmt.Errorf("archived event %s is not a journal summary", shortDigest(item.Event))
		}
		var summary p.JournalSummary
		if json.Unmarshal([]byte(event.Text), &summary) != nil || summary.Version != 1 {
			return fmt.Errorf("journal summary %s is unreadable", shortDigest(item.Event))
		}
		// An empty Files list describes a launch that archived nothing: it
		// is not a proof of preservation. A reviewer launch's summary always
		// names at least the model bodies its session produced, and every
		// entry must be a well-formed original the store can re-check.
		if len(summary.Files) == 0 {
			return fmt.Errorf("journal summary %s names no archived files", shortDigest(item.Event))
		}
		for _, f := range summary.Files {
			if !p.ArtifactDigest(f.Digest) {
				return fmt.Errorf("journal original of summary %s does not name a content digest", shortDigest(item.Event))
			}
			m, err := openOriginalManifest(adir, f.Digest)
			if err != nil {
				return fmt.Errorf("journal original %s of summary %s is not archived", shortDigest(f.Digest), shortDigest(item.Event))
			}
			if f.Size >= 0 && m.Size != f.Size {
				return fmt.Errorf("journal original %s of summary %s holds %d bytes, the summary says %d", shortDigest(f.Digest), shortDigest(item.Event), m.Size, f.Size)
			}
			if err := confirmedOriginalSegments(adir, m); err != nil {
				return fmt.Errorf("journal original %s of summary %s is not fully archived: %w", shortDigest(f.Digest), shortDigest(item.Event), err)
			}
		}
		return nil
	}
	if item.Event != "" {
		b, err := os.ReadFile(filepath.Join(s.logdir(j.Project.Name, j.Issue.ID), item.Event+".json"))
		// A missing anchor file is a named gap: the Runner registers content
		// and its archive event together (pending_evidence), so content
		// whose archive event has not landed yet cannot be confirmed — an
		// event-only artifact likewise has nothing but its anchor. Only a
		// readable, matching anchor plus the content checks below confirm.
		if err != nil {
			if item.Digest == "" {
				return fmt.Errorf("artifact anchored by event %s is not archived", shortDigest(item.Event))
			}
			return fmt.Errorf("%s %s is missing its archive event %s: content without a confirmed archive event cannot be confirmed", item.Kind, shortDigest(item.Digest), shortDigest(item.Event))
		}
		var event p.Event
		if json.Unmarshal(b, &event) != nil {
			return fmt.Errorf("archived event %s is unreadable", shortDigest(item.Event))
		}
		switch item.Kind {
		case p.OriginalKind:
			if event.Kind != p.OriginalKind || event.To != item.Digest {
				return fmt.Errorf("archived event %s is not the original %s", shortDigest(item.Event), shortDigest(item.Digest))
			}
		case p.EvidenceKindArtifact:
			if event.Kind != "artifact" || item.Digest != "" && event.To != item.Digest {
				return fmt.Errorf("archived event %s is not the artifact %s", shortDigest(item.Event), shortDigest(item.Digest))
			}
			// An event-only entry binds no digest of its own: the event's
			// published content is the material, so the archive must
			// actually hold it — an event that describes nothing is a gap.
			if item.Digest == "" {
				if err := verifyArchivedObject(adir, "artifact", event.To); err != nil {
					return fmt.Errorf("artifact anchored by event %s is not archived: %v", shortDigest(item.Event), Safe(err))
				}
			}
		}
	}
	switch item.Kind {
	case p.OriginalKind:
		m, err := openOriginalManifest(adir, item.Digest)
		if err != nil {
			return fmt.Errorf("original %s is not archived", shortDigest(item.Digest))
		}
		if err := confirmedOriginalSegments(adir, m); err != nil {
			return fmt.Errorf("original %s is not fully archived: %w", shortDigest(item.Digest), err)
		}
	case p.EvidenceKindArtifact:
		if item.Digest != "" {
			if err := verifyArchivedObject(adir, "artifact", item.Digest); err != nil {
				return fmt.Errorf("artifact %s is not archived", shortDigest(item.Digest))
			}
		}
	case p.EvidenceKindReview:
		if item.Digest != "" {
			if err := verifyArchivedObject(adir, "review", item.Digest); err != nil {
				return fmt.Errorf("review evidence %s is not archived", shortDigest(item.Digest))
			}
		}
	}
	return nil
}

// verifyRecovery accepts a ready submission that reuses the recorded
// approval the claim's Recovery block named. Everything is re-verified
// against the Server's current truth: the delivered round is byte-for-byte
// the recorded approval, its basis still matches the persisted plan, check
// list and readiness, every evidence item the recovery named is now
// confirmed in the archive, and no development progress saved after the
// claim carries work the approval never judged. A still-missing item is a
// named refusal that keeps the approval alive for the next recovery —
// never a re-review, and never a delivery over missing evidence.
func (s *Server) verifyRecovery(ctx context.Context, j p.Job, d decision, r p.Result) error {
	if j.Recovery == nil || j.Recovery.Head != r.Head {
		return errors.New("submission: this claim carries no recovery credential for the delivered candidate")
	}
	// A claim can only carry a recovery credential the dispatch issued; a
	// stale credential over a candidate that meanwhile failed hosted CI —
	// directly or through the queue derivation — is refused here too: the
	// repair is still owed to the Lead (#988).
	if d.Handoff.BindsCI(r.Head) {
		return errors.New("submission: hosted CI failed on this exact candidate and its repair is still owed; recovery cannot re-deliver it")
	}
	rec, missing, _, err := s.recoveryPlan(ctx, j, r.Head, d)
	if err != nil {
		return fmt.Errorf("submission: the recovered approval no longer verifies: %w", err)
	}
	// The named gaps are the recovery's own contract: every item the
	// dispatch named must be confirmed in the archive before the recorded
	// approval may deliver. Checking them first keeps the refusal specific
	// and avoids re-reading what recoveryPlan already verified.
	if len(missing) > 0 {
		return fmt.Errorf("submission: mandatory delivery evidence is still missing (%s); the approval stays valid but cannot deliver over named gaps",
			evidenceNames(missing))
	}
	// recoveryPlan has already confirmed every basis item against the
	// archive — including the review evidence verifyApprovalEvidence would
	// re-read — so the redundancy is dropped without weakening the gate.
	if rec.Round != r.Review.Round || !sameReview(rec, r.Review) {
		return errors.New("submission: the delivered review is not the recorded approval recovery named; history cannot be rewritten")
	}
	if err := validate(j, r); err != nil {
		return err
	}
	if (d.SpecDigest == j.Digest && r.Spec != d.Spec) || (d.SpecDigest != j.Digest && r.Spec != "") {
		return errors.New("submission: reviewed plan changed")
	}
	// Development progress is work the approval must have judged — the
	// claim's own saved progress as much as anything saved later. Progress
	// the approval already covers — contained in the delivered candidate —
	// is the recovery's own resumed work; anything beyond it refuses the
	// old credential, so no submission can fall back over unreviewed
	// progress that dispatch refused to cover (#820).
	now, err := readJobProgress(ctx, j.Project.Path, j.Issue.ID)
	if err != nil {
		return fmt.Errorf("submission: check development progress before resuming: %w", err)
	}
	if j.Progress != nil && j.Progress.Candidate != "" {
		contained, err := progressCandidateContained(ctx, j.Project, j.Progress.Candidate, r.Head)
		if err != nil {
			return fmt.Errorf("submission: check development progress before resuming: %w", err)
		}
		if !contained {
			return errors.New("submission: development progress holds work the recovered approval never judged")
		}
	}
	if now != nil && (j.Progress == nil || now.Version != j.Progress.Version) {
		contained, err := progressCandidateContained(ctx, j.Project, now.Candidate, r.Head)
		if err != nil {
			return fmt.Errorf("submission: check development progress before resuming: %w", err)
		}
		if !contained {
			return errors.New("submission: development progress was saved after the claim; the recovered approval cannot deliver it")
		}
	}
	return nil
}

// confirmedOriginalSegments checks, cheaply and without decompressing,
// that every segment a streamed original's manifest describes is actually
// present on disk: a regular file per index, holding exactly the stored
// byte count the manifest records. A manifest alone never proves the
// original survived — a missing or truncated segment is a corrupt
// original, a named gap, never a presumed preservation.
func confirmedOriginalSegments(adir string, m p.OriginalManifest) error {
	if len(m.Segments) == 0 {
		return errors.New("the manifest describes no segments")
	}
	for _, seg := range m.Segments {
		info, err := os.Lstat(filepath.Join(adir, p.OriginalsRoot, m.Digest, p.OriginalSegmentFile(seg.Index)))
		if err != nil {
			return fmt.Errorf("segment %d is missing", seg.Index)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("segment %d is not a regular file", seg.Index)
		}
		stored := seg.Stored
		if m.Compression != p.OriginalCompressionZstd && stored == 0 {
			stored = seg.Size
		}
		if info.Size() != stored {
			return fmt.Errorf("segment %d holds %d stored bytes, the manifest says %d", seg.Index, info.Size(), stored)
		}
	}
	return nil
}

// evidenceNames bounds a missing-evidence refusal to the entries' own
// anchors: kind, digest and the single-line note, no event hashes.
func evidenceNames(items []p.EvidenceItem) string {
	parts := make([]string, 0, len(items))
	for _, it := range items {
		parts = append(parts, strings.TrimSpace(it.Kind+" "+shortDigest(it.Digest)+" "+it.Note))
	}
	return strings.Join(parts, "; ")
}

// verifyApprovalEvidence re-checks the mandatory-evidence entries a
// recorded approval collected in its basis: a review entry is a
// deterministic journal summary whose Files originals must all be
// archived, an original or artifact entry must sit in the archive with
// its content actually present. Every path that delivers on that approval
// runs it: the recovery reuse, the complete receipt's resume and the
// fresh delivery of a newly recorded round. No entry kind is skipped — an
// approval whose own review session or whose named delivery material is
// not fully archived yet cannot deliver — the team waits for the spool
// drain, never a substitute proof.
func (s *Server) verifyApprovalEvidence(ctx context.Context, j p.Job, rec p.Review) error {
	if rec.Basis == nil {
		return nil
	}
	for _, item := range rec.Basis.Pending {
		if err := s.confirmedEvidence(ctx, j, item); err != nil {
			if item.Kind == p.EvidenceKindReview {
				return fmt.Errorf("submission: the approval's review evidence is not fully archived yet (%s); wait for the spool drain before delivering", Safe(err))
			}
			return fmt.Errorf("submission: the approval's evidence is not archived yet (%s)", Safe(err))
		}
	}
	return nil
}
