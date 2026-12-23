package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func checkpointBundle(t *testing.T, pr p.Project, j p.Job) (string, []byte) {
	t.Helper()
	clone := t.TempDir()
	gitTest(t, clone, "clone", "--", pr.Path, ".")
	if err := os.WriteFile(filepath.Join(clone, "integrated.txt"), []byte("integrated work\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, clone, "add", "integrated.txt")
	gitTest(t, clone, "commit", "-m", "integrated work")
	head := gitTest(t, clone, "rev-parse", "HEAD")
	path := filepath.Join(clone, "candidate.bundle")
	gitTest(t, clone, "bundle", "create", path, "HEAD", "^"+j.Base)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return head, data
}

func TestExecGitCheckpointReclaim(t *testing.T) {
	for _, tc := range []struct {
		status   string
		returned bool
	}{
		{"wait", false},
		{"failed", true},
		{"needs_input", false},
	} {
		t.Run(tc.status, func(t *testing.T) {
			ctx := t.Context()
			s, f, pr, root := setup(t, true)
			j, err := s.Claim(ctx)
			if err != nil || j.Claim == "" {
				t.Fatalf("claim: %v", err)
			}
			head, bundle := checkpointBundle(t, pr, j)
			res := p.Result{Status: tc.status, Head: head, CheckpointBase: j.Base, Summary: "model stopped", Review: p.Review{Decision: "approve", Head: head, Base: j.Base, Digest: j.Digest}}
			if tc.returned {
				if err := s.recordRound(ctx, j.Claim, p.Review{Round: 1, Decision: "changes", Head: head, Base: j.Base, Digest: j.Digest, Reviewer: "review", Guidance: "guidance", Message: "fix regression"}); err != nil {
					t.Fatal(err)
				}
				f.base = gitTest(t, pr.Path, "commit-tree", j.Base+"^{tree}", "-p", j.Base, "-m", "target advances")
			}
			w := httptest.NewRecorder()
			acc639Handler(t, s).ServeHTTP(w, gitBundleRequest(t, j.Claim, res, bundle))
			if w.Code != http.StatusOK {
				t.Fatalf("upload: HTTP %d %s", w.Code, w.Body)
			}
			d := readDecisionOr(t, ctx, pr, j.Issue.ID)
			if d.Handoff == nil || d.Handoff.Head != head || d.Handoff.Base != j.Base || d.Handoff.Decision == "approve" || d.Delivery != nil ||
				f.pr.ID != "" || f.merges != 0 || f.records != 0 || s.owner(pr.Name, j.Issue.ID) != "" {
				t.Fatalf("unexpected outcome: %+v, handoff %+v, PR %+v", d, d.Handoff, f.pr)
			}
			if got := gitTest(t, pr.Path, "show", "refs/heads/"+j.Branch+":integrated.txt"); got != "integrated work" {
				t.Fatalf("task branch contents: %q", got)
			}
			restarted, err := New(root, []p.Project{pr}, map[string]p.Host{pr.Name: f}, true)
			if err != nil {
				t.Fatal(err)
			}
			if tc.status == "wait" {
				restarted.now = func() time.Time { return d.Wait.Next.Add(time.Second) }
			} else if err := restarted.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "resume"}); err != nil {
				t.Fatal(err)
			}
			next, err := restarted.Claim(ctx)
			if err != nil || next.Claim == "" || next.Head != head || next.Branch != j.Branch || next.Base != f.base ||
				next.Handoff == nil || next.Handoff.Head != head || next.Handoff.Base != j.Base || next.ResumeEvidence != "" {
				t.Fatalf("reclaim: %+v, %v", next, err)
			}
			if tc.returned {
				if len(next.Rounds) != 1 || next.Rounds[0].Decision != "changes" || next.Rounds[0].Message != "fix regression" {
					t.Fatalf("formal review history: %+v", next.Rounds)
				}
				ready := res
				ready.Status, ready.Review = "ready", next.Rounds[0]
				ready.Review.Decision = "approve"
				if err := restarted.Finish(ctx, next.Claim, ready); err == nil || f.pr.ID != "" {
					t.Fatalf("historical review authorized publishing: %v, PR %+v", err, f.pr)
				}
			}
		})
	}
}

func TestExecGitCheckpointRefusalLeavesOriginalFinishAvailable(t *testing.T) {
	for _, name := range []string{"truncated bundle", "wrong baseline", "missing bundle", "branch changed", "decision ref locked"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			s, f, pr, _ := setup(t, false)
			j, err := s.Claim(ctx)
			if err != nil || j.Claim == "" {
				t.Fatalf("claim: %v", err)
			}
			head, bundle := checkpointBundle(t, pr, j)
			res := p.Result{Status: "failed", Head: head, CheckpointBase: j.Base, Summary: "original model timeout"}
			var lockFile string
			switch name {
			case "truncated bundle":
				bundle = bundle[:len(bundle)-8]
			case "wrong baseline":
				res.CheckpointBase = gitTest(t, pr.Path, "commit-tree", j.Base+"^{tree}", "-p", j.Base, "-m", "unrelated target")
			case "missing bundle":
				bundle = nil
			case "branch changed":
				gitTest(t, pr.Path, "update-ref", "refs/heads/"+j.Branch, j.Base)
			case "decision ref locked":
				lockFile = gitTest(t, pr.Path, "rev-parse", "--path-format=absolute", "--git-path", decisionRef(j.Issue.ID)) + ".lock"
				if err := os.MkdirAll(filepath.Dir(lockFile), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(lockFile, nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			before := gitTest(t, pr.Path, "show-ref")
			w := httptest.NewRecorder()
			acc639Handler(t, s).ServeHTTP(w, gitBundleRequest(t, j.Claim, res, bundle))
			cause := strings.TrimSpace(w.Body.String())
			if lockFile != "" {
				if err := os.Remove(lockFile); err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(cause, "update task ref and handoff") {
					t.Fatalf("expected the decision ref transaction to fail: %q", cause)
				}
			}
			if w.Code != http.StatusUnprocessableEntity || !strings.Contains(strings.ToLower(cause), "checkpoint") ||
				strings.Contains(cause, pr.Path) || strings.Contains(cause, j.Claim) || strings.Contains(cause, "\n") ||
				gitTest(t, pr.Path, "show-ref") != before {
				t.Fatalf("checkpoint refusal: HTTP %d %q", w.Code, cause)
			}
			d := readDecisionOr(t, ctx, pr, j.Issue.ID)
			if d.Handoff != nil || d.Hold != "" || s.owner(pr.Name, j.Issue.ID) != j.Claim {
				t.Fatalf("rejection changed finish state: %+v", d)
			}
			res.Head, res.CheckpointBase = "", ""
			res.Summary += "\n" + cause
			if err := s.Finish(ctx, j.Claim, res); err != nil {
				t.Fatal(err)
			}
			d = readDecisionOr(t, ctx, pr, j.Issue.ID)
			if d.Handoff != nil || d.Hold != "needs_input" || !strings.Contains(d.Detail, "original model timeout") || !strings.Contains(d.Detail, cause) ||
				f.pr.ID != "" || s.owner(pr.Name, j.Issue.ID) != "" {
				t.Fatalf("fallback did not preserve the original result: %+v", d)
			}
			if name != "branch changed" {
				f.base = gitTest(t, pr.Path, "commit-tree", j.Base+"^{tree}", "-p", j.Base, "-m", "updated target")
				if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "resume"}); err != nil {
					t.Fatal(err)
				}
				next, err := s.Claim(ctx)
				if err != nil || next.Claim == "" || next.Head != "" || next.Base != f.base || next.Handoff != nil {
					t.Fatalf("no checkpoint should claim fresh target: %+v, %v", next, err)
				}
			}
		})
	}
}

func TestExecGitCheckpointDoesNotResumeArchivedApproval(t *testing.T) {
	ctx := t.Context()
	s, f, pr, _ := setup(t, true)
	_, approved, _ := archivedApproval(t, s, "")
	resumed, err := s.Claim(ctx)
	if err != nil || resumed.ResumeEvidence == "" || resumed.Head != approved.Head {
		t.Fatalf("test requires an applicable archived approval: %+v, %v", resumed, err)
	}
	res := p.Result{Status: "wait", Head: resumed.Head, CheckpointBase: resumed.Base, Summary: "model timeout"}
	w := httptest.NewRecorder()
	acc639Handler(t, s).ServeHTTP(w, gitBundleRequest(t, resumed.Claim, res, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("checkpoint: HTTP %d %s", w.Code, w.Body)
	}
	d := readDecisionOr(t, ctx, pr, resumed.Issue.ID)
	if d.Ready != nil || d.Wait == nil || d.Handoff == nil || d.Handoff.Head != resumed.Head {
		t.Fatalf("checkpoint decision: %+v", d)
	}
	s.now = func() time.Time { return d.Wait.Next.Add(time.Second) }
	next, err := s.Claim(ctx)
	if err != nil || next.Claim == "" || next.ResumeEvidence != "" || next.Head != approved.Head ||
		len(next.Rounds) != 1 || !sameReview(next.Rounds[0], approved.Review) {
		t.Fatalf("checkpoint re-claim did not preserve history independently of approval: %+v, %v", next, err)
	}
	if err := s.Finish(ctx, next.Claim, approved); err == nil || !strings.Contains(err.Error(), "no archived ready receipt") || f.pr.ID != "" {
		t.Fatalf("old approval published checkpoint: %v, PR %+v", err, f.pr)
	}
}

func TestExecGitCheckpointSurvivesFinishIssueReadFailure(t *testing.T) {
	for _, transient := range []bool{false, true} {
		name := "permanent"
		if transient {
			name = "transient"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			s, f, pr, _ := setup(t, false)
			j, err := s.Claim(ctx)
			if err != nil || j.Claim == "" {
				t.Fatalf("claim: %v", err)
			}
			head, bundle := checkpointBundle(t, pr, j)
			wantHTTP := http.StatusInternalServerError
			if transient {
				s.hosts[pr.Name] = &waitGet{fixture: f, failNext: 1}
				wantHTTP = http.StatusOK
			} else {
				f.failGet = 1
			}
			w := httptest.NewRecorder()
			res := p.Result{Status: "failed", Head: head, CheckpointBase: j.Base, Summary: "original timeout"}
			acc639Handler(t, s).ServeHTTP(w, gitBundleRequest(t, j.Claim, res, bundle))
			if w.Code != wantHTTP {
				t.Fatalf("Finish: HTTP %d want %d, %s", w.Code, wantHTTP, w.Body)
			}
			d := readDecisionOr(t, ctx, pr, j.Issue.ID)
			if d.Handoff == nil || d.Handoff.Head != head || d.Handoff.Summary != res.Summary || d.Delivery != nil || f.pr.ID != "" {
				t.Fatalf("checkpoint lost after failed issue read: %+v", d)
			}
			if transient && (d.Wait == nil || d.Wait.Kind != "remote" || d.Wait.Cand != "" || s.owner(pr.Name, j.Issue.ID) != "") {
				t.Fatalf("checkpoint must wait without creating a delivery: %+v", d)
			}
		})
	}
}
