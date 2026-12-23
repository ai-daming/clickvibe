package team

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestRunCheckpoint(t *testing.T) {
	withoutNamespaceSandbox(t)
	const assign = `{"name":"cv_assign","arguments":{"assignments":[{"id":"api","task":"implement"}]}}`
	const wait = `{"name":"cv_wait","arguments":{}}`
	const integrate = `{"name":"cv_integrate","arguments":{"integrate":["api"]}}`
	const refresh = `{"name":"cv_integrate","arguments":{"integrate":[]}}`
	const review = `{"name":"cv_review","arguments":{}}`
	const changes = `{"name":"cv_changes","arguments":{"summary":"revise","findings":[{"severity":"blocker","title":"revise feature","detail":"required"}]}}`
	const done = `{"name":"cv_done","arguments":{"summary":"added feature"}}`
	const leadFailure = "original lead failure"
	for _, tc := range []struct {
		name, leadEdit, reviewScript, status, reason string
		turns, reviewTurns                           []string
		budget                                       int
		checkpoint                                   string // expected feature content in the checkpoint
		resumed                                      bool
	}{
		{name: "returned review then error", turns: []string{assign, review}, reviewTurns: []string{changes},
			status: "failed", reason: leadFailure, checkpoint: "done-1"},
		{name: "integrated before any review", turns: []string{assign, wait, integrate}, status: "failed", reason: leadFailure, checkpoint: "done-1"},
		{name: "checkpoint follows subsequent integration", turns: []string{assign, review, assign, wait, integrate}, reviewTurns: []string{changes},
			status: "failed", reason: leadFailure, checkpoint: "done-2"},
		{name: "review service interruption", turns: []string{assign, review},
			reviewScript: "echo '503 service unavailable' >&2; exit 1", status: "wait", reason: "503", checkpoint: "done-1"},
		{name: "active budget expires in review", turns: []string{assign, review},
			reviewScript: "sleep 30", budget: 5, status: "needs_input", reason: "时长", checkpoint: "done-1"},
		{name: "empty failure", reason: leadFailure},
		{name: "worker handoff without integration", turns: []string{assign, wait}, reason: leadFailure},
		{name: "target refresh only", turns: []string{refresh}, reason: leadFailure},
		{name: "only refresh a resumed candidate", turns: []string{refresh}, reason: leadFailure, resumed: true},
		{name: "dirty lead", turns: []string{assign, review}, reviewTurns: []string{changes},
			leadEdit: "echo draft > draft.txt || exit 42", status: "failed", reason: leadFailure, checkpoint: "done-1"},
		{name: "lead head advances", turns: []string{assign, review}, reviewTurns: []string{changes},
			leadEdit: "echo draft > draft.txt && git add draft.txt && git -c user.name=test -c user.email=test@example.com commit -m draft || exit 42",
			status:   "failed", reason: leadFailure, checkpoint: "done-1"},
		{name: "normal delivery", turns: []string{assign, review}, reviewTurns: []string{`{"name":"cv_approve","arguments":{"summary":"looks good"}}`},
			status: "ready", reason: "looks good"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, bin, dir := launchFixture(t)
			job := baseJob(repo)
			job.Base = headSHA(t, repo)
			job.Branch = "clickvibe/checkpoint"
			// An advanced target must become the actual integration base.
			privateGitTestRun(t, repo, "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "advance target")
			target := headSHA(t, repo)
			if tc.resumed {
				privateGitTestRun(t, repo, "checkout", "--detach", job.Base)
				if err := os.WriteFile(filepath.Join(repo, "previous.txt"), []byte("previous candidate\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				privateGitTestRun(t, repo, "add", "previous.txt")
				privateGitTestRun(t, repo, "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "-m", "previous candidate")
				job.Head = headSHA(t, repo)
			}
			leadScript := fmt.Sprintf("if [ \"$n\" -gt %d ]; then\n%s\necho '%s' >&2; exit 1\nfi", len(tc.turns), tc.leadEdit, leadFailure)
			models := protocol.Models{
				Lead:          fakeModelIn(t, bin, "lead", leadScript, tc.turns),
				Worker:        fakeModelIn(t, bin, "worker", `echo "done-$n" > feature.txt`, []string{done, done}),
				Reviewer:      fakeModelIn(t, bin, "reviewer", tc.reviewScript, tc.reviewTurns),
				MaxRunSeconds: tc.budget, TimeoutSeconds: 15,
			}
			sink := &memSink{repo: repo}
			res, err := Run(context.Background(), job, models, dir, sink)
			reason := res.Summary
			if tc.status == "failed" || tc.status == "" {
				if err == nil {
					t.Fatalf("expected original failure, got %+v", res)
				}
				reason = err.Error()
			} else if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if res.Status != tc.status || !strings.Contains(reason, tc.reason) {
				t.Fatalf("result status/reason = %q / %q, want %q / %q", res.Status, reason, tc.status, tc.reason)
			}
			if slices.Contains(tc.turns, assign) && !sink.hasEvent("note", "worker api done: added feature") {
				t.Fatalf("worker did not hand back its commit: %v", sink.kinds())
			}
			if tc.status == "ready" {
				if res.CheckpointBase != "" || res.Review.Decision != "approve" || res.Head == "" ||
					privateGitTestRun(t, repo, "rev-parse", "refs/heads/"+job.Branch) != res.Head {
					t.Fatalf("normal delivery did not publish its approved candidate: %+v", res)
				}
				return
			}
			if tc.checkpoint == "" {
				if res.Head != "" || res.CheckpointBase != "" {
					t.Fatalf("unexpected checkpoint: %+v", res)
				}
				return
			}
			if !res.HasCheckpoint() || res.CheckpointBase != target || res.Head == target || res.Review.Decision != "" {
				t.Fatalf("invalid checkpoint for target %s: %+v", target, res)
			}
			if got := privateGitTestRun(t, repo, "show", res.Head+":feature.txt"); got != tc.checkpoint {
				t.Fatalf("checkpoint feature in source repository: %q, want %q", got, tc.checkpoint)
			}
			if got := privateGitTestRun(t, repo, "diff", "--name-only", target, res.Head); got != "feature.txt" {
				t.Fatalf("checkpoint contains unexpected changes: %q", got)
			}
			privateGitTestRun(t, repo, "merge-base", "--is-ancestor", target, res.Head)
			if got := privateGitTestRun(t, repo, "for-each-ref", "refs/heads/"+job.Branch); got != "" {
				t.Fatalf("interrupted candidate entered the ready publication ref: %s", got)
			}
			if len(tc.reviewTurns) > 0 && len(sink.reviewRounds) != 1 {
				t.Fatalf("review did not record changes before the failure: %+v", sink.reviewRounds)
			}
			if tc.leadEdit != "" && res.Head != sink.reviewRounds[0].Head {
				t.Fatalf("checkpoint head = %s, want integrated head %s", res.Head, sink.reviewRounds[0].Head)
			}
			if slices.Contains(tc.turns, review) && invocations(t, bin, "reviewer") != 1 {
				t.Fatalf("review did not start before the interruption: %v", sink.kinds())
			}
		})
	}
}
