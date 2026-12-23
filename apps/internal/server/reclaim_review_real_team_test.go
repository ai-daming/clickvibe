package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

// Seed the older claim's Git and formal review records, then use the ordinary
// HTTP claim and real Runner/Team for recovery. Only the host and model turns
// are fixtures.
func TestReclaimReviewRealTeamDelivery(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		directResume, lostPublish bool
	}{
		{name: "historical approval without a ready receipt"},
		{name: "verified receipt resumes without model turns", directResume: true},
		{name: "changed feedback then unknown publication reconciles without a repeat write", lostPublish: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f, project, _ := setup(t, false)
			host := &publishLostAfterWrite{gated: &gated{fixture: f}}
			if tc.lostPublish {
				host.down, host.lookupDown = 1, 1
			}
			s.hosts[project.Name] = host
			project.Checks = [][]string{{"test", "-f", "feature.txt"}}
			s.projects[project.Name] = project
			f.issues[0].Body = "Add feature.txt containing the saved feature."
			httpd := httptest.NewServer(acc639Handler(t, s))
			defer httpd.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			defer cancel()
			const token = "exec-secret"
			client := node.NewClient(httpd.URL, token, "", t.TempDir())
			first, err := client.Claim(ctx, p.ClaimWork, true)
			if err != nil || first.Claim == "" {
				t.Fatalf("first ordinary claim: %v", err)
			}
			t.Cleanup(func() {
				// Reconciliation can return while the deferred finish notice still
				// has a Git write to make. Its pending marker outlives that write.
				key := project.Name + "/" + first.Issue.ID
				deadline := time.NewTimer(25 * time.Second)
				defer deadline.Stop()
				tick := time.NewTicker(10 * time.Millisecond)
				defer tick.Stop()
				for pendingMarked(s, key) {
					select {
					case <-tick.C:
					case <-deadline.C:
						t.Fatalf("finish notice did not settle for %s before repository cleanup", key)
					}
				}
			})
			if first.ResumeUnavailableReason != "" || first.ResumeEvidence != "" {
				t.Fatalf("first claim received recovery context: %q / %q", first.ResumeUnavailableReason, first.ResumeEvidence)
			}
			old := seedReclaimReviewCandidate(t, s, project.Path, first, tc.directResume || tc.lostPublish)
			feedback := ""
			if tc.lostPublish {
				// The current request needs a fresh check of the saved commit.
				f.issues[0].Body = "Keep the delivered feature.txt and verify its contents."
				feedback = "Retain the original feature commit."
				f.comments = map[string][]p.Comment{first.Issue.ID: {{Role: "user", Text: feedback}}}
			}

			job, err := client.Claim(ctx, p.ClaimWork, true)
			if err != nil || job.Claim == "" || job.Claim == first.Claim || job.Issue.ID != first.Issue.ID {
				t.Fatalf("reclaim did not issue a fresh lease for the same issue: %v", err)
			}
			if job.Head != old.Head || job.Base != first.Base || len(job.Rounds) != 1 || !sameReview(job.Rounds[0], old.Review) {
				t.Fatalf("reclaim lost the candidate or review: head=%s base=%s rounds=%+v", job.Head, job.Base, job.Rounds)
			}
			if tc.directResume {
				if job.ResumeEvidence != old.Evidence || job.ResumeUnavailableReason != "" {
					t.Fatalf("verified receipt: evidence=%q unavailability=%q", job.ResumeEvidence, job.ResumeUnavailableReason)
				}
			} else {
				if job.ResumeEvidence != "" || job.PriorPR.ID != "" || (job.Digest != old.Review.Digest) != tc.lostPublish {
					t.Fatal("reclaim advertised unexpected delivery evidence or an unexpected issue version")
				}
				wantReason := "receipt"
				if tc.lostPublish {
					wantReason = "feedback"
				}
				if !strings.Contains(strings.ToLower(job.ResumeUnavailableReason), wantReason) {
					t.Errorf("Server recovery reason = %q, want it to explain the %s", job.ResumeUnavailableReason, wantReason)
				}
			}

			cache := t.TempDir()
			t.Setenv("GOCACHE", cache)
			bin := filepath.Join(cache, "bin")
			lead := writeProgressTeamModel(t, bin, "lead", fmt.Sprintf(`
cat > "$counter.prompt" || exit 31
[ "$n" = 1 ] || exit 32
[ "$(git rev-parse HEAD)" = %s ] || exit 33
call '{"name":"cv_review","arguments":{}}'
`, old.Head))
			reviewer := writeProgressTeamModel(t, bin, "reviewer", fmt.Sprintf(`
cat > "$counter.prompt" || exit 41
[ "$n" = 1 ] || exit 42
[ "$(git rev-parse HEAD)" = %s ] || exit 43
[ "$(cat feature.txt)" = "saved feature" ] || exit 44
call '{"name":"cv_approve","arguments":{"summary":"verified saved feature against current issue"}}'
`, old.Head))
			cfg := node.Config{Server: httpd.URL, Runtime: t.TempDir(), Models: p.Models{
				Lead: []string{lead}, Reviewer: []string{reviewer}, TimeoutSeconds: 15,
			}}
			err = node.Execute(ctx, cfg, token, job, team.Dispatch)
			events, logErr := s.Logs(ctx, project.Name, job.Issue.ID)
			if err != nil || logErr != nil {
				t.Fatalf("real Runner delivery: %v, logs: %v (%s)", err, logErr, progressEventTail(events, 16))
			}
			if tc.directResume {
				for _, model := range []string{lead, reviewer} {
					if _, err := os.Stat(model + ".n"); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("verified receipt started %s or its launch could not be verified: %v", filepath.Base(model), err)
					}
				}
			} else {
				assertReclaimReviewLeadInput(t, lead+".prompt", job, old.Review, feedback)
				reviewerInput, err := os.ReadFile(reviewer + ".prompt")
				if err != nil || !strings.Contains(string(reviewerInput), job.Digest) {
					t.Fatalf("Reviewer did not receive the current issue version: %v", err)
				}
				checked := false
				for _, event := range events {
					if event.Session != p.RunSession(job.Claim) {
						continue
					}
					if event.Kind == "assign" {
						t.Fatal("saved candidate was sent back for implementation")
					}
					checked = checked || (event.Kind == "check" && strings.Contains(event.Text, "passed"))
				}
				if !checked {
					t.Fatal("no passing check archived for the claimed review")
				}
			}

			if tc.lostPublish {
				d := readDecisionOr(t, ctx, project, job.Issue.ID)
				if d.Delivery == nil || d.Delivery.Pending != "publish" || d.Wait == nil || d.Wait.Kind != "publish" ||
					host.publishes != 1 || f.records != 0 || f.merges != 0 {
					t.Fatalf("unknown publish did not keep its phase for reconciliation: publishes=%d records=%d merges=%d decision=%+v",
						host.publishes, f.records, f.merges, d)
				}
				advanceClock(t, s, waitBackoff(1, "publish")+time.Minute)
				next, err := client.Claim(ctx, p.ClaimWork, true)
				if err != nil || next.Claim != "" {
					t.Fatalf("reconciliation opened another Team instead of confirming the PR: %v", err)
				}
			}

			d := readDecisionOr(t, ctx, project, job.Issue.ID)
			if d.Hold != "closed" || d.Wait != nil || d.Ready != nil || d.Delivery == nil ||
				d.Delivery.Pending != "" || d.Delivery.PR.Head != old.Head || !d.Delivery.PR.Merged ||
				host.publishes != 1 || f.records != 1 || f.merges != 1 || f.closes != 1 {
				t.Fatalf("Server did not record exactly one completed delivery of %s: publishes=%d reviews=%d merges=%d closes=%d decision=%+v",
					old.Head, host.publishes, f.records, f.merges, f.closes, d)
			}
			if tc.directResume {
				if len(d.Rounds) != 1 || !sameReview(d.Delivery.Review, old.Review) {
					t.Fatalf("verified receipt changed the approving review: %+v", d.Rounds)
				}
			} else if review := d.Delivery.Review; len(d.Rounds) <= 1 || !sameReview(d.Rounds[0], old.Review) ||
				review.Round <= old.Review.Round || review.Decision != "approve" ||
				review.Head != old.Head || review.Base != job.Base || review.Digest != job.Digest ||
				!sameReview(review, d.Rounds[len(d.Rounds)-1]) {
				t.Fatalf("delivery did not use the fresh recorded review on the original head and current basis: %+v", d.Rounds)
			}
		})
	}
}

func seedReclaimReviewCandidate(t *testing.T, s *Server, repo string, j p.Job, archived bool) p.Result {
	t.Helper()
	if err := os.WriteFile(filepath.Join(repo, "feature.txt"), []byte("saved feature\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "add", "feature.txt")
	tree := gitTest(t, repo, "write-tree")
	head := gitTest(t, repo, "commit-tree", tree, "-p", j.Base, "-m", "saved candidate")
	gitTest(t, repo, "update-ref", "refs/heads/"+j.Branch, head)
	r := p.Result{Status: "ready", Head: head, Summary: "original delivery", Evidence: "original candidate and check results",
		Review: p.Review{Decision: "approve", Message: "approved the original implementation",
			Head: head, Base: j.Base, Digest: j.Digest, Reviewer: "builtin", Guidance: "aa110001",
			Round: 1, Evidence: "confirmed feature.txt contents"}}
	if err := s.recordRound(t.Context(), j.Claim, r.Review); err != nil {
		t.Fatal(err)
	}
	if archived {
		data, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		event := p.Event{Agent: "runner", Role: "runner", Kind: "decision", ID: "node.finish", Text: string(data), Session: p.RunSession(j.Claim)}
		if err := s.Log(t.Context(), j.Claim, event); err != nil {
			t.Fatal(err)
		}
	}
	d := readDecisionOr(t, t.Context(), s.projects[j.Project.Name], j.Issue.ID)
	if (d.Ready != nil) != archived || d.Delivery != nil {
		t.Fatal("old claim did not stop at the intended archive boundary")
	}
	advanceClock(t, s, time.Hour)
	return r
}

func assertReclaimReviewLeadInput(t *testing.T, promptPath string, job p.Job, historical p.Review, feedback string) {
	t.Helper()
	prompt, err := os.ReadFile(promptPath)
	if err != nil {
		t.Fatal(err)
	}
	input := string(prompt)
	facts := []string{"# Review history", historical.Message, job.Issue.Body}
	if feedback != "" {
		facts = append(facts, feedback)
	}
	for _, fact := range facts {
		if !strings.Contains(input, fact) {
			t.Errorf("Lead's first input is missing %q", fact)
		}
	}
	_, handoff, _ := strings.Cut(input, "# Reclaim handoff\n")
	handoff, _, _ = strings.Cut(handoff, "\n# ")
	for _, fact := range []string{job.Head, job.Base, job.Digest, "cv_review", "no basis to assume publishing is underway"} {
		if !strings.Contains(handoff, fact) {
			t.Errorf("Lead's reclaim handoff is missing %q", fact)
		}
	}
	if job.ResumeUnavailableReason == "" || !strings.Contains(handoff, job.ResumeUnavailableReason) {
		t.Error("Lead's reclaim handoff did not surface the recovery reason supplied by Server")
	}
}
