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

// The Runner drains its ordered spool through node.finish before submitting
// the Git result. A recorded vote alone can precede a failed archive (#628).
// Keep only a reference to the acknowledged ready event, never a claim key.
type readyReceipt struct {
	Event       string
	Fingerprint string
	Policy      string
	Human       string
}

// A resumeUnavailable error can be shown to the next Lead. Detailed review
// diagnostics can contain reviewer text and stay out of the dispatched Job.
type resumeUnavailable string

func (e resumeUnavailable) Error() string { return string(e) }

// A late spool drain may still archive evidence, but cannot change a newer
// claim's delivery basis. A resumed run never replaces the original proof.
func (s *Server) rememberReady(ctx context.Context, key string, event p.Event) {
	// Failure to save the optional recovery reference must not block
	// submission by the still-live Runner. The event is already durable.
	if err := s.saveReadyReceipt(ctx, key, event); err != nil {
		slog.Warn("cannot resume review after interruption", "session", p.RunSession(key), "err", Safe(err))
	}
}

func (s *Server) saveReadyReceipt(ctx context.Context, key string, event p.Event) error {
	var r p.Result
	if event.Session != p.RunSession(key) || json.Unmarshal([]byte(event.Text), &r) != nil || r.Status != "ready" || r.Review.Round <= 0 {
		return nil
	}
	j, unlock, err := s.locked(ctx, key)
	if errors.Is(err, ErrStale) || errors.Is(err, errLeaseExpired) {
		return nil
	}
	if err != nil {
		return err
	}
	defer unlock()
	if j.Queue != nil || r.Review.Round <= len(j.Rounds) {
		return nil
	}
	d, err := readDecision(ctx, j.Project, j.Issue.ID)
	if err != nil {
		return err
	}
	if s.deliveredRound(ctx, &d, j, r) != nil {
		return nil
	}
	receipt := readyReceipt{Event: hash(key, event.ID), Fingerprint: eventFingerprint(event), Policy: policy(j.Project), Human: j.FeedbackHuman}
	if d.Ready != nil && *d.Ready == receipt {
		return nil
	}
	d.Ready = &receipt
	return d.save(ctx, j.Project, j.Issue.ID)
}

// Called under the issue lock both at dispatch and before accepting the
// result. Only an interrupted delivery can resume. The active issue's
// immutable online archive is authoritative, not the log search index.
func (s *Server) archivedReady(ctx context.Context, j p.Job, d decision) (p.Result, error) {
	ref := d.Ready
	if ref == nil || !artifactDigest(ref.Event) || ref.Fingerprint == "" {
		return p.Result{}, errors.New("no archived ready receipt")
	}
	if ref.Policy != policy(j.Project) {
		return p.Result{}, resumeUnavailable("The delivery policy changed since the ready receipt was recorded.")
	}
	if ref.Human == "" {
		return p.Result{}, resumeUnavailable("The archived ready receipt has no verifiable human feedback basis.")
	}
	if ref.Human != j.FeedbackHuman {
		return p.Result{}, resumeUnavailable("The human feedback changed since the ready receipt was recorded.")
	}
	rec, why := p.DeliveryReadiness(d.Rounds, j.Head, j.Base, j.Digest)
	if len(why) > 0 {
		reason := resumeUnavailable("The recorded review does not establish delivery approval for the current candidate, baseline, and issue version.")
		return p.Result{}, fmt.Errorf("%w: %s", reason, strings.Join(why, ", "))
	}
	if rec.Validate() != nil || strings.TrimSpace(rec.Evidence) == "" {
		return p.Result{}, resumeUnavailable("The recorded approval has incomplete review evidence.")
	}
	b, err := os.ReadFile(filepath.Join(s.logdir(j.Project.Name, j.Issue.ID), ref.Event+".json"))
	if err != nil {
		return p.Result{}, errors.New("archived ready event unavailable")
	}
	var event p.Event
	var r p.Result
	if json.Unmarshal(b, &event) != nil || event.ID != ref.Event || event.Project != j.Project.Name ||
		event.Issue != j.Issue.ID || eventFingerprint(event) != ref.Fingerprint {
		return p.Result{}, errors.New("archived ready event does not match receipt")
	}
	if json.Unmarshal([]byte(event.Text), &r) != nil || r.Status != "ready" || r.Head != j.Head || !sameReview(rec, r.Review) || strings.TrimSpace(r.Evidence) == "" {
		return p.Result{}, errors.New("missing or inconsistent archived delivery evidence")
	}
	if err := validate(j, r); err != nil {
		return p.Result{}, err
	}
	// The approval's own review session must be fully archived too: a
	// complete receipt never bypasses the journal-evidence check (#820).
	if err := s.verifyApprovalEvidence(ctx, j, rec); err != nil {
		return p.Result{}, err
	}
	if _, err := reviewedVersion(j.Issue.ID, r); err != nil {
		return p.Result{}, err
	}
	if (d.SpecDigest == j.Digest && r.Spec != d.Spec) || (d.SpecDigest != j.Digest && r.Spec != "") {
		return p.Result{}, resumeUnavailable("The reviewed plan changed since the ready receipt was recorded.")
	}
	return r, nil
}

func (s *Server) offerResume(ctx context.Context, j *p.Job, d decision) {
	if j.Head == "" || liveProposal(&d, j.Issue) {
		return
	}
	// A hosted-CI failure bound to the receipt's candidate — directly or
	// through the handoff's queue derivation — is still owed its Lead
	// repair: the receipt predates the failure, and the Lead must start on
	// the diagnosis before any recorded delivery re-publishes the same
	// failing commit (#988).
	if d.Handoff.BindsCI(j.Head) {
		j.ResumeUnavailableReason = "The archived ready receipt cannot resume: hosted CI failed on this exact candidate and its repair is still owed to the Lead."
		return
	}
	if d.Ready == nil {
		for _, review := range d.Rounds {
			if review.Kind == "" && review.Object == "" && review.Decision == "approve" {
				j.ResumeUnavailableReason = "Historical approval is recorded, but no archived ready receipt is available."
				break
			}
		}
		return
	}
	ready, err := s.archivedReady(ctx, *j, d)
	if err != nil {
		var reason resumeUnavailable
		if !errors.As(err, &reason) {
			reason = "The archived delivery evidence could not be verified."
		}
		j.ResumeUnavailableReason = reason.Error()
		// A recorded receipt that cannot resume does not by itself condemn
		// the recorded approval: recovery re-verifies its basis next.
		slog.Info("archived ready receipt cannot resume", "project", j.Project.Name, "issue", j.Issue.ID, "reason", Safe(err))
		return
	}
	j.ResumeEvidence = ready.Evidence
}

func (s *Server) verifyResume(ctx context.Context, j p.Job, d decision, r p.Result) error {
	ready, err := s.archivedReady(ctx, j, d)
	if err != nil {
		return fmt.Errorf("submission: claim-time snapshot cannot resume: %w", err)
	}
	// A receipt recorded before a hosted-CI failure cannot deliver over
	// it — directly or through the queue derivation: the failure is bound
	// to this candidate and its repair is still owed (#988).
	if d.Handoff.BindsCI(r.Head) {
		return errors.New("submission: hosted CI failed on this exact candidate after the receipt was recorded; its repair is still owed to the Lead")
	}
	if j.ResumeEvidence != ready.Evidence || r.Evidence != ready.Evidence ||
		r.Head != ready.Head || r.Spec != ready.Spec || !sameReview(r.Review, ready.Review) {
		return errors.New("submission: claim-time snapshot or delivery evidence changed")
	}
	// A development progress saved after this claim is new work the
	// archived approval never judged. The old credential must not deliver
	// over it; a fresh review has to judge the new candidate.
	jp, err := readJobProgress(ctx, j.Project.Path, j.Issue.ID)
	if err != nil {
		return fmt.Errorf("submission: check development progress before resuming: %w", err)
	}
	if jp != nil {
		return errors.New("submission: development progress was saved after the claim; the archived approval cannot deliver it")
	}
	return nil
}
