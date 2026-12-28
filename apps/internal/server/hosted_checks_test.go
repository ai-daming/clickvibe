package server

import (
	"context"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

type observingHost struct {
	*fixture
	reads       []bool
	interrupted bool
	verdict     string
}

func (h *observingHost) CIVerdict(_ context.Context, pr p.PR) error {
	h.reads = append(h.reads, pr.CIRecheck)
	if h.verdict != "" {
		return checkError(h.verdict)
	}
	if h.interrupted {
		return checkError("interrupted")
	}
	if !pr.CIRecheck {
		return checkError("pending")
	}
	return nil
}
func (h *observingHost) Merge(ctx context.Context, pr p.PR) error {
	if err := h.CIVerdict(ctx, pr); err != nil {
		return err
	}
	return h.fixture.Merge(ctx, pr)
}

func TestHostedChecksEmptyObservationSurvivesRestart(t *testing.T) {
	t.Parallel()
	for _, manual := range []bool{false, true} {
		s, f, pr, root := setup(t, manual)
		h := &observingHost{fixture: f}
		s.hosts[pr.Name] = h
		ctx := t.Context()
		j, r := ready(t, s)
		if err := s.Finish(ctx, j.Claim, r); err != nil {
			t.Fatal(err)
		}
		d := readDecisionOr(t, ctx, pr, j.Issue.ID)
		if len(h.reads) != 1 || h.reads[0] || f.merges != 0 || d.Wait == nil || d.Wait.Next.Sub(d.Wait.First) != 30*time.Second || d.Hold != "blocked" {
			t.Fatalf("manual %v: expected 30s before confirming absence: %+v %v", manual, d.Wait, h.reads)
		}
		s2, err := New(root, []p.Project{pr}, map[string]p.Host{pr.Name: h}, true)
		if err != nil {
			t.Fatal(err)
		}
		s2.now = func() time.Time { return d.Wait.Next.Add(time.Second) }
		if job, err := s2.Claim(ctx); err != nil || job.Claim != "" {
			t.Fatal(job, err)
		}
		if len(h.reads) != 2 || !h.reads[1] {
			t.Fatalf("manual %v: second check not recognized: %v", manual, h.reads)
		}
		if manual {
			if f.merges != 0 {
				t.Fatal("merged before approval")
			}
			if err := s2.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: j.Issue.ID, Head: r.Head}); err != nil {
				t.Fatal(err)
			}
			if len(h.reads) != 3 || !h.reads[2] {
				t.Fatalf("approved head must be checked again: %v", h.reads)
			}
		}
		if f.merges != 1 || !f.issues[0].Closed {
			t.Fatalf("manual %v: expected exactly one delivery: %v", manual, h.reads)
		}
	}
}

func TestHostedChecksInterruptionRecoversWithoutResume(t *testing.T) {
	t.Parallel()
	for _, manual := range []bool{false, true} {
		s, f, pr, _ := setup(t, manual)
		h := &observingHost{fixture: f, interrupted: true}
		s.hosts[pr.Name] = h
		ctx := t.Context()
		j, r := ready(t, s)
		if err := s.Finish(ctx, j.Claim, r); err != nil {
			t.Fatal(err)
		}
		d := readDecisionOr(t, ctx, pr, j.Issue.ID)
		wantStage := "gate"
		if !manual {
			wantStage = "checks"
		}
		if d.Hold != "blocked" || d.Delivery.Pending != wantStage || d.Lane != nil || d.Wait == nil || d.CIFixes != 0 || f.merges != 0 || !strings.Contains(d.Detail, "interrupted") {
			t.Fatalf("manual %v: %+v", manual, d)
		}
		if it := s.item(pr.Name, j.Issue, d); it.Progress.NeedsAction || it.WaitKind == "" || it.Result != nil || it.QuestionID != "" {
			t.Fatal(it)
		}
		if _, err := s.Claim(ctx); err != nil || len(h.reads) != 1 {
			t.Fatalf("read before backoff: %v %v", h.reads, err)
		}
		h.interrupted = false
		h.verdict = "pending"
		s.now = func() time.Time { return d.Wait.Next.Add(time.Second) }
		if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
			t.Fatal(job, err)
		}
		d = readDecisionOr(t, ctx, pr, j.Issue.ID)
		if d.Hold != "blocked" || d.Delivery.Pending != wantStage || d.Wait == nil || !d.Wait.isCI() || f.merges != 0 || d.CIFixes != 0 {
			t.Fatalf("a rerun must still pass CI: %+v", d)
		}
		h.verdict = ""
		s.now = func() time.Time { return d.Wait.Next.Add(time.Second) }
		if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
			t.Fatal(job, err)
		}
		if manual {
			if err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: j.Issue.ID, Head: r.Head}); err != nil {
				t.Fatal(err)
			}
		}
		if f.merges != 1 || !f.issues[0].Closed {
			t.Fatal("delivery did not recover", h.reads)
		}
	}
}

func TestHostedChecksInterruptionBounded(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	h := &observingHost{fixture: f, interrupted: true}
	s.hosts[pr.Name] = h
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	for range maxWaitCount {
		d := readDecisionOr(t, ctx, pr, j.Issue.ID)
		if d.Wait == nil || d.Hold != "blocked" || d.Lane != nil {
			t.Fatal(d)
		}
		s.now = func() time.Time { return d.Wait.Next }
		if _, err := s.Claim(ctx); err != nil {
			t.Fatal(err)
		}
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Hold != "paused" || d.CIFixes != 0 || f.merges != 0 || len(h.reads) != maxWaitCount+1 || !strings.Contains(d.Detail, "interrupted") {
		t.Fatalf("unresolved interruption must stop: %+v %v", d, h.reads)
	}
}
