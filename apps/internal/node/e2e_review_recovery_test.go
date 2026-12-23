package node_test

// End-to-end regression for #820 / #643: a formal approval was persisted and
// the reviewed candidate was saved as development progress, but the delivery
// was interrupted before any ready receipt existed. The same Runner machine
// and a fresh replacement machine must both continue the original approval:
// no second Reviewer invocation, no new formal review round, and no repeated
// project check, yet the Server must accept the delivery and close the issue.
//
// The whole flow uses the production entry points: a real Server on a real
// local Git project, the real Node Serve loop, the real Team run path and
// deterministic model CLIs. The interruption point is the comments read after
// the formal approval was recorded: the Server already holds the approval and
// the project already holds the progress snapshot, while the target branch
// was never published and no ready receipt exists.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/host"
	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/server"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

func TestE2EReviewRecoveryReusesFormalApproval(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cross bool
	}{
		{name: "same-machine"},
		{name: "cross-machine", cross: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runReviewRecovery(t, tc.cross)
		})
	}
}

func runReviewRecovery(t *testing.T, cross bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()

	pr := rrRepo(t)
	archive := t.TempDir()
	desk, _ := rrOpen(t, pr, archive)
	issue, err := desk.Create(ctx, pr.Name, "recover reviewed delivery", "implement feature.txt", "review-recovery-643")
	if err != nil {
		t.Fatal(err)
	}
	baseHandler := desk.Handler("secret", "admin", "test", http.NotFoundHandler())

	// ---- First Runner: reach formal approval + saved progress, then
	// interrupt the delivery before publish/ready receipt. ----
	reviewReq := make(chan p.Review, 1)
	allowReview := make(chan struct{})
	var allowReviewOnce sync.Once
	allowReviewFn := func() { allowReviewOnce.Do(func() { close(allowReview) }) }
	defer allowReviewFn()

	interrupted := make(chan struct{})
	releaseInterrupt := make(chan struct{})
	var releaseInterruptOnce sync.Once
	releaseInterruptFn := func() { releaseInterruptOnce.Do(func() { close(releaseInterrupt) }) }
	defer releaseInterruptFn()

	var reviewOnce sync.Once
	var armed atomic.Bool
	var interruptedOnce atomic.Bool
	proxy := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/exec/review" {
			body, _ := io.ReadAll(r.Body)
			r.Body.Close()
			r.Body = io.NopCloser(bytes.NewReader(body))
			var rv p.Review
			if err := json.Unmarshal(body, &rv); err == nil {
				reviewOnce.Do(func() { reviewReq <- rv })
			}
			select {
			case <-allowReview:
			case <-r.Context().Done():
				return
			}
			armed.Store(true)
			baseHandler.ServeHTTP(w, r)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/exec/comments" && armed.Load() {
			if interruptedOnce.CompareAndSwap(false, true) {
				close(interrupted)
				select {
				case <-r.Context().Done():
				case <-releaseInterrupt:
				}
			}
			return
		}
		baseHandler.ServeHTTP(w, r)
	})
	httpd := httptest.NewServer(proxy)

	oldRuntime := t.TempDir()
	oldModels := rrModels(t, t.TempDir())
	oldCap := &rrCapture{}
	oldCtx, cancelOld := context.WithCancel(ctx)
	defer cancelOld()
	oldCfg := node.Config{
		Name: "review-recovery-old", Server: httpd.URL, Runtime: oldRuntime,
		Capacity: 1, PollSeconds: 1, Models: oldModels,
	}
	oldDone := make(chan error, 1)
	go func() {
		oldDone <- node.Serve(oldCtx, oldCfg, "secret", "", true, oldCap.run)
	}()

	var requested p.Review
	select {
	case requested = <-reviewReq:
	case err := <-oldDone:
		t.Fatalf("old runner ended before requesting formal review: %v", err)
	case <-time.After(60 * time.Second):
		t.Fatal("old runner never requested formal review")
	}
	if requested.Head == "" || requested.Decision != "approve" || requested.Round != 1 {
		t.Fatalf("unexpected formal review request: %+v", requested)
	}

	// The reviewed candidate must already be saved as development progress
	// before the formal approval is persisted.
	deadline := time.Now().Add(20 * time.Second)
	var progressTip, progressCandidate string
	for {
		tip, cand, err := rrProgressCandidate(pr.Path, issue.ID)
		if err == nil && cand == requested.Head {
			progressTip, progressCandidate = tip, cand
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("saved progress never reached the reviewed candidate %s: tip=%q candidate=%q err=%v",
				requested.Head, tip, cand, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if progressCandidate != requested.Head {
		t.Fatalf("progress candidate = %s, want %s", progressCandidate, requested.Head)
	}

	allowReviewFn()
	select {
	case <-interrupted:
	case err := <-oldDone:
		t.Fatalf("old runner ended before delivery interruption point: %v", err)
	case <-time.After(60 * time.Second):
		t.Fatal("old runner never reached the post-review interruption point")
	}

	// The formal approval is durable and no ready receipt exists yet.
	history := rrReviewHistory(t, httpd.URL, pr.Name, issue.ID)
	if len(history) != 1 {
		t.Fatalf("review history before interruption = %d rounds, want 1: %+v", len(history), history)
	}
	approval := history[0]
	if approval.Round != 1 || approval.Decision != "approve" || approval.Head != requested.Head ||
		approval.Base != requested.Base || approval.Digest != requested.Digest || approval.Member != "review" ||
		approval.Message != "verified feature.txt" {
		t.Fatalf("unexpected persisted approval: %+v", approval)
	}

	cancelOld()
	releaseInterruptFn()
	select {
	case err := <-oldDone:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("old runner cancellation: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("old runner did not stop after interruption")
	}
	httpd.Close()

	jobs, _ := oldCap.snapshot()
	if len(jobs) != 1 || jobs[0].Claim == "" {
		t.Fatalf("old runner claims = %+v, want exactly one", jobs)
	}
	oldJob := jobs[0]
	if _, err := rrGitOut(pr.Path, "show", "main:feature.txt"); err == nil {
		t.Fatal("interrupted old runner must not publish feature.txt to the target branch")
	}
	if out, err := rrGitOut(pr.Path, "rev-parse", "--verify", "refs/heads/"+oldJob.Branch); err == nil && strings.TrimSpace(out) == approval.Head {
		t.Fatal("reviewed candidate must exist only in saved progress, not the formal task branch")
	}
	if tip, cand, err := rrProgressCandidate(pr.Path, issue.ID); err != nil || tip != progressTip || cand != approval.Head {
		t.Fatalf("saved progress lost or changed at interruption: tip=%q cand=%q err=%v", tip, cand, err)
	}
	if n := rrMarkerLines(t, oldRuntime, "reviewer-calls"); n != 1 {
		t.Fatalf("old runner Reviewer calls = %d, want 1", n)
	}
	if n := rrMarkerLines(t, oldRuntime, "check-runs"); n != 1 {
		t.Fatalf("old runner project check runs = %d, want 1", n)
	}
	oldReviewerCalls := rrMarkerLines(t, oldRuntime, "reviewer-calls")
	oldCheckRuns := rrMarkerLines(t, oldRuntime, "check-runs")

	// ---- Reclaim: expire the dead lease and remove old local state for the
	// cross-machine path. ----
	rrExpireLease(t, archive, oldJob.Claim)
	newRuntime := oldRuntime
	if cross {
		newRuntime = t.TempDir()
		if err := os.RemoveAll(oldRuntime); err != nil {
			t.Fatal(err)
		}
	}
	desk2, host2 := rrOpen(t, pr, archive)
	httpd2 := httptest.NewServer(desk2.Handler("secret", "admin", "test", http.NotFoundHandler()))
	defer httpd2.Close()
	if got := rrReviewHistory(t, httpd2.URL, pr.Name, issue.ID); len(got) != 1 || !reflect.DeepEqual(got[0], approval) {
		t.Fatalf("reopened Server lost the durable approval: %+v", got)
	}

	newCap := &rrCapture{}
	newCfg := node.Config{
		Name: "review-recovery-new", Server: httpd2.URL, Runtime: newRuntime,
		Capacity: 1, PollSeconds: 1, Models: rrModels(t, t.TempDir()),
	}
	if err := node.Serve(ctx, newCfg, "secret", "", true, newCap.run); err != nil {
		t.Fatalf("reclaiming runner failed: %v", err)
	}

	jobs, results := newCap.snapshot()
	if len(jobs) != 1 || jobs[0].Claim == "" || jobs[0].Claim == oldJob.Claim {
		t.Fatalf("reclaiming claims = %+v, want one fresh claim", jobs)
	}
	job := jobs[0]
	if job.Progress == nil || job.Progress.Candidate != approval.Head {
		t.Fatalf("reclaimed job did not carry the reviewed progress candidate %s: %+v", approval.Head, job.Progress)
	}
	if len(results) != 1 {
		t.Fatalf("reclaiming Team results = %d, want 1", len(results))
	}
	result := results[0]
	if result.Status != "ready" || result.Head != approval.Head || result.Review.Round != 1 ||
		result.Review.Head != approval.Head || result.Review.Decision != "approve" {
		t.Fatalf("reclaimed result did not reuse the original approval round: %+v", result)
	}

	var totalReviewerCalls, totalCheckRuns int
	if cross {
		totalReviewerCalls = oldReviewerCalls + rrMarkerLines(t, newRuntime, "reviewer-calls")
		totalCheckRuns = oldCheckRuns + rrMarkerLines(t, newRuntime, "check-runs")
	} else {
		totalReviewerCalls = rrMarkerLines(t, newRuntime, "reviewer-calls")
		totalCheckRuns = rrMarkerLines(t, newRuntime, "check-runs")
	}
	if totalReviewerCalls != 1 {
		t.Fatalf("Reviewer invoked %d times across interruption and reclaim, want 1 (no duplicate review)", totalReviewerCalls)
	}
	if totalCheckRuns != 1 {
		t.Fatalf("project check ran %d times across interruption and reclaim, want 1 (reuse verified checks)", totalCheckRuns)
	}
	if got := rrReviewHistory(t, httpd2.URL, pr.Name, issue.ID); len(got) != 1 || !reflect.DeepEqual(got[0], approval) {
		t.Fatalf("review history after reclaim delivery = %+v, want unchanged original approval %+v", got, approval)
	}

	// Server accepted the original approval: the candidate is merged and the
	// issue closed on the real project host.
	closed, err := host2.Get(ctx, issue.ID)
	if err != nil || !closed.Closed {
		t.Fatalf("issue not closed after Server accepted the recovered delivery: %+v err=%v", closed, err)
	}
	if got, err := rrGitOut(pr.Path, "show", "main:feature.txt"); err != nil || strings.TrimSpace(got) != "complete" {
		t.Fatalf("target branch does not hold the recovered candidate: %q err=%v", got, err)
	}
	items, err := desk2.Items(ctx, pr.Name)
	if err != nil || len(items) != 1 || !items[0].PR.Merged || items[0].PR.Head != approval.Head {
		t.Fatalf("project items after delivery = %+v err=%v", items, err)
	}
}

// rrCapture records each claimed Job and the Team result through the public
// node.RunTeam boundary.
type rrCapture struct {
	mu      sync.Mutex
	jobs    []p.Job
	results []p.Result
}

func (c *rrCapture) run(ctx context.Context, j p.Job, m p.Models, dir string, sink p.Sink, opts ...team.RunOption) (p.Result, error) {
	c.mu.Lock()
	c.jobs = append(c.jobs, j)
	c.mu.Unlock()
	res, err := team.Run(ctx, j, m, dir, sink, opts...)
	c.mu.Lock()
	c.results = append(c.results, res)
	c.mu.Unlock()
	return res, err
}

func (c *rrCapture) snapshot() ([]p.Job, []p.Result) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]p.Job(nil), c.jobs...), append([]p.Result(nil), c.results...)
}

func rrRepo(t *testing.T) p.Project {
	t.Helper()
	dir := t.TempDir()
	rrGit(t, dir, "init", "-b", "main")
	rrGit(t, dir, "config", "user.name", "ClickVibe Fixture")
	rrGit(t, dir, "config", "user.email", "fixture@example.org")
	rrGit(t, dir, "config", "commit.gpgsign", "false")
	rrGit(t, dir, "commit", "--allow-empty", "-m", "base")
	return p.Project{
		Name: "example", Path: dir, Base: "main", Kind: "local",
		Checks: [][]string{{"sh", "-c", `echo ran >> "$TMPDIR/check-runs"; test -f feature.txt`}},
	}
}

func rrOpen(t *testing.T, pr p.Project, archive string) (*server.Server, p.Host) {
	t.Helper()
	h, err := host.Open(pr, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s, err := server.New(archive, []p.Project{pr}, map[string]p.Host{pr.Name: h}, true)
	if err != nil {
		t.Fatal(err)
	}
	return s, h
}

func rrFake(t *testing.T, dir, name, script string) []string {
	t.Helper()
	file := filepath.Join(dir, name)
	if err := os.WriteFile(file, []byte("#!/bin/sh\nset -eu\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}
	return []string{file}
}

func rrModels(t *testing.T, bin string) p.Models {
	t.Helper()
	lead := rrFake(t, bin, "lead", `
in=$(mktemp "$TMPDIR/lead-in-XXXXXXXX")
cat > "$in"
call() { curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data "$1" "$CLICKVIBE_MCP" >/dev/null || exit 23; }
if [ -f "$TMPDIR/assigned" ] || [ -f feature.txt ]; then
  echo review >> "$TMPDIR/lead-calls"
  call '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"cv_review","arguments":{"summary":"review the feature"}}}'
else
  echo assign >> "$TMPDIR/lead-calls"
  touch "$TMPDIR/assigned"
  call '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_assign","arguments":{"assignments":[{"id":"worker","task":"make the feature"}],"spec":"one feature"}}}'
fi
`)
	worker := rrFake(t, bin, "worker", `
cat >/dev/null
echo call >> "$TMPDIR/worker-calls"
echo complete > feature.txt
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_done","arguments":{"summary":"implemented feature.txt"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
`)
	reviewer := rrFake(t, bin, "reviewer", `
cat >/dev/null
echo call >> "$TMPDIR/reviewer-calls"
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_approve","arguments":{"summary":"verified feature.txt","evidence":"feature.txt content is complete"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
`)
	return p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, MaxWorkers: 2, TimeoutSeconds: 30}
}

func rrGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := rrGitOut(dir, args...)
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(out)
}

func rrGitOut(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func rrProgressCandidate(repo, issueID string) (tip, candidate string, err error) {
	ref, err := p.ProgressRef(issueID)
	if err != nil {
		return "", "", err
	}
	out, err := rrGitOut(repo, "rev-parse", "--verify", ref)
	if err != nil {
		return "", "", err
	}
	tip = strings.TrimSpace(out)
	msg, err := rrGitOut(repo, "log", "-1", "--format=%B", tip)
	if err != nil {
		return tip, "", err
	}
	meta, ok := p.ParseProgressCommitMessage(strings.TrimSpace(msg))
	if !ok {
		return tip, "", fmt.Errorf("progress commit %s has no parseable metadata", tip)
	}
	if err := p.ProgressCommitMetaValid(meta); err != nil {
		return tip, "", err
	}
	return tip, meta.Candidate, nil
}

func rrMarkerLines(t *testing.T, root, name string) int {
	t.Helper()
	total := 0
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if d.IsDir() || d.Name() != name {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, line := range strings.Split(string(b), "\n") {
			if strings.TrimSpace(line) != "" {
				total++
			}
		}
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("count %s under %s: %v", name, root, err)
	}
	return total
}

func rrReviewHistory(t *testing.T, baseURL, project, issue string) []p.Review {
	t.Helper()
	u := baseURL + "/api/logs/review?project=" + url.QueryEscape(project) + "&issue=" + url.QueryEscape(issue)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, u, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth("admin", "test")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		t.Fatalf("review history read: HTTP %d %s", resp.StatusCode, b)
	}
	var out []p.Review
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func rrExpireLease(t *testing.T, archive, claim string) {
	t.Helper()
	path := filepath.Join(archive, "leases", claim+".json")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read lease: %v", err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatal(err)
	}
	until, _ := json.Marshal(time.Now().Add(-time.Hour).UTC())
	raw["Until"] = until
	b, err = json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatalf("expire lease: %v", err)
	}
}
