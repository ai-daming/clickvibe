package team

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/standalone/internal/protocol"
)

// slowFastWorker derives its id from stdin (no scratch files in the
// worktree), optionally waits for a marker file, and makes a real edit named
// after its assignment id.
func slowFastWorker(t *testing.T, dir, marker string) []string {
	t.Helper()
	bin := filepath.Join(dir, "fakebin")
	os.MkdirAll(bin, 0o755)
	script := filepath.Join(bin, "worker")
	sh := fmt.Sprintf(`#!/bin/sh
id=$(sed -n '1s/^Agent: //p'); [ -n "$id" ] || { echo "missing id" >&2; exit 1; }
echo "$id" > "$id.txt"
if [ "$id" = slow ]; then
  i=0
  before=$(git rev-parse HEAD)
  while [ ! -f %q ] && [ $i -lt 2400 ]; do sleep 0.05; i=$((i+1)); done
  [ "$before" = "$(git rev-parse HEAD)" ] || exit 11
fi
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_done","arguments":{"summary":"ok"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
echo 'I finished this turn.'
`, marker)
	if err := os.WriteFile(script, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	return []string{script}
}

// TestEarlyLeadPartialIntegration: the Lead sees the fast worker complete
// without waiting for the slow one, integrates only fast via the integrate
// action, and the final review (after wait-all) publishes both workers' work.
func TestEarlyLeadPartialIntegration(t *testing.T) {
	repo := initRepo(t)
	dir := t.TempDir()
	base := headSHA(t, repo)
	marker := filepath.Join(dir, "lead-marker")
	first := commitTree(t, repo, base, "upstream during work")
	second := commitTree(t, repo, first, "upstream before review")
	lead := fakeModel(t, dir, "lead", fmt.Sprintf(`if [ "$n" = 3 ]; then
  touch %q
  git merge-base --is-ancestor %q HEAD && test -f fast.txt || exit 10
fi`, marker, first), []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"slow","task":"s"},{"id":"fast","task":"f"}]}}`,
		`{"name":"cv_integrate","arguments":{"integrate":["fast"]}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	worker := slowFastWorker(t, dir, marker)
	reviewer := fakeModel(t, dir, "reviewer", "", []string{`{"name":"cv_approve","arguments":{"summary":"ok"}}`})
	calls := 0
	sink := &memSink{readBase: func() (string, error) {
		calls++
		if calls == 1 {
			return first, nil
		}
		return second, nil
	}}
	models := protocol.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}
	job := baseJob(repo)
	job.Base = base
	job.Branch = "clickvibe/flow"
	res, err := Run(context.Background(), job, models, dir, sink)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Status != "ready" {
		t.Fatalf("status %+v", res)
	}
	if calls != 2 || res.Review.Base != second {
		t.Fatalf("expected one sync per Lead integration, calls=%d review=%+v", calls, res.Review)
	}
	if ok, err := gitIsAncestor(t.Context(), repo, second, res.Head); err != nil || !ok {
		t.Fatal("reviewed candidate lacks updated target", err)
	}
	// the fast completion must have reached the Lead before the slow one
	if !sink.hasEvent("note", "worker fast done") {
		t.Fatalf("fast completion not noted to lead: %v", sink.kinds())
	}
	for _, id := range []string{"slow", "fast"} {
		out, err := exec.Command("git", "-C", repo, "show", "refs/heads/clickvibe/flow:"+id+".txt").Output()
		if err != nil || string(out) != id+"\n" {
			t.Fatalf("work by %s not in published branch: %v %q", id, err, out)
		}
	}
}

// TestReviewerLeadTalkReply: a reviewer question to the Lead gets an
// immediate read-only talk reply even though the reviewer session has ended.
func TestReviewerLeadTalkReply(t *testing.T) {
	repo := initRepo(t)
	dir := t.TempDir()
	base := headSHA(t, repo)
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"api","task":"a"}],"spec":"s"}}`,
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_talk","arguments":{"to":"reviewer","message":"it is the helper module"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"done answering"}}`,
	})
	worker := fakeModel(t, dir, "worker", `echo x > f.txt`, []string{`{"name":"cv_done","arguments":{"summary":"did it"}}`})
	reviewer := fakeModel(t, dir, "reviewer", "", []string{
		`{"name":"cv_wait","arguments":{"summary":"need scope"}}`,
		`{"name":"cv_talk","arguments":{"to":"lead","message":"thanks, that explains it"}}`,
	})
	sink := &memSink{repo: repo}
	models := protocol.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}
	job := baseJob(repo)
	job.Base = base
	job.Branch = "clickvibe/revq"
	res, err := Run(context.Background(), job, models, dir, sink)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Status != "needs_input" {
		t.Fatalf("status %+v", res)
	}
	if !sink.hasEvent("message", "it is the helper module") || !sink.hasEvent("message", "thanks, that explains it") {
		t.Fatalf("reviewer-lead talk not delivered both ways: %v", sink.kinds())
	}
	// the reviewer's reply must appear in the Lead's next-turn inbox
	in, err := os.ReadFile(lead[0] + ".lines.in-4.md")
	if err != nil {
		t.Fatalf("lead fourth turn missing: %v", err)
	}
	if !strings.Contains(string(in), "thanks, that explains it") {
		t.Fatalf("reviewer reply not in lead inbox: %s", in)
	}
}

// TestWorkerToReviewerQueuedBeforeReview: a worker message addressed to the
// reviewer (alias) is queued even before the review session exists and is in
// the reviewer's first-turn inbox.
func TestWorkerToReviewerQueuedBeforeReview(t *testing.T) {
	repo := initRepo(t)
	dir := t.TempDir()
	base := headSHA(t, repo)
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"api","task":"a"}],"spec":"s"}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	worker := fakeModel(t, dir, "worker", `echo x > f.txt`, []string{
		`{"name":"cv_talk","arguments":{"to":"reviewer","message":"heads up: edge case in parser"}}`,
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	reviewer := fakeModel(t, dir, "reviewer", "", []string{`{"name":"cv_approve","arguments":{"summary":"ok"}}`})
	sink := &memSink{repo: repo}
	models := protocol.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}
	job := baseJob(repo)
	job.Base = base
	job.Branch = "clickvibe/w2r"
	res, err := Run(context.Background(), job, models, dir, sink)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Status != "ready" {
		t.Fatalf("status %+v", res)
	}
	in, err := os.ReadFile(reviewer[0] + ".lines.in-1.md")
	if err != nil {
		t.Fatalf("reviewer first turn missing: %v", err)
	}
	if !strings.Contains(string(in), "heads up: edge case in parser") {
		t.Fatalf("worker message not queued to reviewer: %s", in)
	}
}

func TestChecksFieldNoneWhenUnconfigured(t *testing.T) {
	repo := initRepo(t)
	dir := t.TempDir()
	base := headSHA(t, repo)
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"api","task":"a"}],"spec":"s"}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	worker := fakeModel(t, dir, "worker", `echo x > f.txt`, []string{`{"name":"cv_done","arguments":{"summary":"did it"}}`})
	reviewer := fakeModel(t, dir, "reviewer", "", []string{`{"name":"cv_approve","arguments":{"summary":"ok"}}`})
	sink := &memSink{repo: repo}
	models := protocol.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}
	job := baseJob(repo)
	job.Base = base
	job.Branch = "clickvibe/nochk"
	job.Project.Checks = nil
	res, err := Run(context.Background(), job, models, dir, sink)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Status != "ready" {
		t.Fatalf("status %+v", res)
	}
	in, err := os.ReadFile(worker[0] + ".lines.in-1.md")
	if err != nil {
		t.Fatalf("worker stdin missing: %v", err)
	}
	text := string(in)
	if !strings.Contains(text, "Checks: none") ||
		!strings.Contains(text, "Original base: "+base) ||
		!strings.Contains(text, "Spec: s") {
		t.Fatalf("worker stdin missing shared context: %s", text)
	}
}
