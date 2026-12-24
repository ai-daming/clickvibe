package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func archivedApproval(t *testing.T, s *Server, omit string) (p.Job, p.Result, string) {
	t.Helper()
	j, r := ready(t, s)
	if j.ResumeUnavailableReason != "" {
		t.Fatalf("first claim has a recovery explanation: %q", j.ResumeUnavailableReason)
	}
	r.Review.Reviewer, r.Review.Guidance, r.Review.Round = "builtin", "aa110001", 1
	r.Review.Evidence = "confirmed feature.txt contents"
	r.Evidence = "candidate, changed files and check results"
	if omit == "review evidence" {
		r.Review.Evidence = " "
	}
	if omit == "delivery evidence" {
		r.Evidence = ""
	}
	if err := s.recordRound(t.Context(), j.Claim, r.Review); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	ev := p.Event{Agent: "runner", Role: "runner", Kind: "decision", ID: "node.finish", Text: string(data), Session: p.RunSession(j.Claim)}
	if omit != "archive" {
		if err := s.Log(t.Context(), j.Claim, ev); err != nil {
			t.Fatal(err)
		}
	}
	s.now = func() time.Time { return time.Now().Add(time.Hour) }
	return j, r, filepath.Join(s.logdir(j.Project.Name, j.Issue.ID), hash(j.Claim, ev.ID)+".json")
}

func TestReclaimReviewEligibility(t *testing.T) {
	t.Parallel()
	for name, reason := range map[string]string{
		"intact":            "",
		"archive":           "no archived ready receipt",
		"review evidence":   "review evidence",
		"delivery evidence": "archived delivery evidence could not be verified",
		"missing file":      "archived delivery evidence could not be verified",
		"damaged":           "archived delivery evidence could not be verified",
		"head":              "current candidate, baseline, and issue version",
		"base":              "current candidate, baseline, and issue version",
		"requirement":       "current candidate, baseline, and issue version",
		"policy":            "delivery policy changed",
		"feedback":          "human feedback changed",
		"veto":              "current candidate, baseline, and issue version",
		"open blocker":      "current candidate, baseline, and issue version",
		"new plan":          "reviewed plan changed",
	} {
		t.Run(name, func(t *testing.T) {
			s, f, pr, _ := setup(t, false)
			ctx := t.Context()
			j, r, file := archivedApproval(t, s, name)
			switch name {
			case "missing file":
				if err := os.Remove(file); err != nil {
					t.Fatal(err)
				}
			case "damaged":
				if err := os.WriteFile(file, []byte("{}"), 0600); err != nil {
					t.Fatal(err)
				}
			case "head":
				gitTest(t, pr.Path, "update-ref", "refs/heads/"+j.Branch, j.Base)
			case "base":
				f.base = r.Head
			case "requirement":
				f.issues[0].Body += " updated"
			case "policy":
				pr.Checks = [][]string{{"test", "-f", "more"}}
				s.projects[pr.Name] = pr
			case "feedback":
				f.comments = map[string][]p.Comment{j.Issue.ID: {{Role: "user", Text: "change this"}}}
			case "veto", "open blocker", "new plan":
				d, err := readDecision(ctx, pr, j.Issue.ID)
				if err != nil {
					t.Fatal(err)
				}
				if name == "new plan" {
					d.Spec, d.SpecDigest = "revised", j.Digest
				} else {
					v := r.Review
					v.Round, v.Decision = 2, "changes"
					if name == "open blocker" {
						v.Kind = p.KindSpecialist
						v.Findings = []p.Finding{{ID: "F1", Severity: p.SeverityBlocker, Title: "regression", Status: p.StatusOpen}}
					}
					d.Rounds = append(d.Rounds, v)
				}
				if err := d.save(ctx, pr, j.Issue.ID); err != nil {
					t.Fatal(err)
				}
			}
			next, err := s.Claim(ctx)
			if err != nil || next.Claim == "" || next.Claim == j.Claim {
				t.Fatal("reclaim", err)
			}
			if len(next.Rounds) == 0 || !sameReview(next.Rounds[0], r.Review) {
				t.Fatal("reclaim dropped the historical review")
			}
			if !strings.Contains(next.ResumeUnavailableReason, reason) ||
				strings.Contains(next.ResumeUnavailableReason, "regression") ||
				strings.Contains(next.ResumeUnavailableReason, file) {
				t.Errorf("recovery explanation = %q, want safe wording containing %q", next.ResumeUnavailableReason, reason)
			}
			if name == "intact" {
				if next.ResumeEvidence != r.Evidence || next.ResumeUnavailableReason != "" {
					t.Fatal("verified recovery must carry proof and leave the explanation empty")
				}
				if err := s.Finish(ctx, next.Claim, r); err != nil {
					t.Fatal(err)
				}
				d, err := readDecision(ctx, pr, j.Issue.ID)
				if err != nil || d.Ready != nil || len(d.Rounds) != 1 || f.merges != 1 || f.records != 1 {
					t.Fatalf("delivery: %+v, %v", d, err)
				}
				return
			}
			if next.ResumeEvidence != "" {
				t.Fatal("unexpected reuse")
			}
			if err := s.Finish(ctx, next.Claim, r); err == nil || f.records != 0 || f.merges != 0 {
				t.Fatalf("old approval accepted: %v", err)
			}
			if name == "archive" {
				if next.Head != r.Head {
					t.Fatalf("reclaim lost the saved candidate: %q", next.Head)
				}
				r.Review.Round = 2
				if err := s.recordRound(ctx, next.Claim, r.Review); err != nil {
					t.Fatal(err)
				}
				if err := s.Finish(ctx, next.Claim, r); err != nil || f.merges != 1 {
					t.Fatalf("fresh approval failed: %v", err)
				}
			}
		})
	}
}

func TestReclaimReviewSubmission(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"changed result", "changed review", "lost archive", "late veto", "late feedback", "changed evidence on disk", "forged spec"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			s, f, _, _ := setup(t, false)
			j, r, file := archivedApproval(t, s, "")
			next, err := s.Claim(ctx)
			if err != nil || next.ResumeEvidence == "" {
				t.Fatal("missing resume", err)
			}
			switch name {
			case "changed result":
				r.Evidence += " forged"
			case "forged spec":
				r.Spec = "not reviewed"
			case "changed review":
				r.Review.Message += " forged"
			case "lost archive":
				if err := os.Remove(file); err != nil {
					t.Fatal(err)
				}
			case "changed evidence on disk":
				data, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(file, []byte(strings.ReplaceAll(string(data), "changed files", "forged files")), 0600); err != nil {
					t.Fatal(err)
				}
			case "late veto":
				v := r.Review
				v.Decision, v.Round = "changes", 2
				if err := s.recordRound(ctx, next.Claim, v); err != nil {
					t.Fatal(err)
				}
			case "late feedback":
				cs := []p.Comment{{Role: "user", Text: "new requirement"}}
				f.comments = map[string][]p.Comment{j.Issue.ID: cs}
				r.FeedbackDigest = p.FeedbackDigest(p.Transcript(cs))
			}
			err = s.Finish(ctx, next.Claim, r)
			if name == "late feedback" {
				if err != nil {
					t.Fatal(err)
				}
				if again, e := s.Claim(ctx); e != nil || again.Claim == "" || again.ResumeEvidence != "" {
					t.Fatalf("should return to Lead: %+v %v", again, e)
				}
			} else if err == nil {
				t.Fatal("unexpectedly accepted")
			}
			if f.pr.ID != "" || f.records != 0 || f.merges != 0 {
				t.Fatal("published stale approval")
			}
		})
	}
}

// The second Runner may itself stop after archiving the recovered result.
// It cannot overwrite the first receipt or turn it into a new approval.
func TestReclaimReviewInterruptedTwice(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	ctx := t.Context()
	j, r, _ := archivedApproval(t, s, "")
	d, err := readDecision(ctx, pr, j.Issue.ID)
	if err != nil || d.Ready == nil {
		t.Fatal("missing original receipt", err)
	}
	next, err := s.Claim(ctx)
	if err != nil || next.ResumeEvidence != r.Evidence {
		t.Fatal("first recovery", err)
	}
	data, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{next.Claim, j.Claim} {
		ev := p.Event{Agent: "runner", Role: "runner", Kind: "decision", ID: "node.finish", Text: string(data), Session: p.RunSession(key)}
		if err := s.Log(ctx, key, ev); err != nil {
			t.Fatal(err)
		}
	}
	again, err := readDecision(ctx, pr, j.Issue.ID)
	if err != nil || again.Ready == nil || *again.Ready != *d.Ready {
		t.Fatal("receipt changed", err)
	}
	s.now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	third, err := s.Claim(ctx)
	if err != nil || third.ResumeEvidence != r.Evidence {
		t.Fatal("second recovery", err)
	}
	if err := s.Finish(ctx, third.Claim, r); err != nil {
		t.Fatal(err)
	}
	d, err = readDecision(ctx, pr, j.Issue.ID)
	if err != nil || len(d.Rounds) != 1 || d.Ready != nil || d.Hold != "approval" || f.merges != 0 || f.records != 1 {
		t.Fatalf("manual approval gate: %+v %v", d, err)
	}
}
