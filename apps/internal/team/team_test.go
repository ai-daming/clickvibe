package team

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// ---- fixtures ----

// initRepo gives a serial test its own private GOCACHE and puts the repo
// under a separate temporary directory: the Team resolves this GOCACHE for
// its sandbox and refuses a cache that overlaps the repo, so the repo must
// never live inside the cache.
func initRepo(t *testing.T) string {
	t.Helper()
	t.Setenv("GOCACHE", t.TempDir())
	return initRepoIn(t, t.TempDir())
}

// initRepoIn creates the fixture repo under root without touching the
// process environment, so a parallel test passes its own private temporary
// directory and never shares repo paths with another test.
func initRepoIn(t *testing.T, root string) string {
	t.Helper()
	repo := filepath.Join(root, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
	}
	run("init", "-q", "-b", "main")
	// Keep Git maintenance from racing TempDir cleanup.
	run("config", "--local", "maintenance.autoDetach", "false")
	os.WriteFile(filepath.Join(repo, "base.txt"), []byte("base\n"), 0o644)
	run("add", ".")
	run("commit", "-qm", "base")
	return repo
}

func headSHA(t *testing.T, repo string) string {
	t.Helper()
	out, err := exec.Command("git", "-C", repo, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

// fakeModel writes a deterministic fake model executable. The n-th invocation
// runs pre, sends the chosen MCP tool call and prints a free-form log line.
// Every stdin payload is saved as in-<n>.md next to the script. The counter
// file is shared, so fakeModel models must only be used from serial phases.
func fakeModel(t *testing.T, dir, name, pre string, lines []string) []string {
	t.Helper()
	return fakeModelIn(t, filepath.Join(os.Getenv("GOCACHE"), "fakebin"), name, pre, lines)
}

// fakeModelIn writes the same fake model into an explicit bin directory.
// It never touches process state, so parallel tests pass a bin under the
// GOCACHE root the Team itself resolves and cannot overwrite each other's
// scripts or invocation counters. A counter or stdin write that fails makes
// the model exit non-zero instead of looping forever on invocation one.
func fakeModelIn(t *testing.T, bin, name, pre string, lines []string) []string {
	t.Helper()
	os.MkdirAll(bin, 0o755)
	script := filepath.Join(bin, name)
	data := filepath.Join(bin, name+".lines")
	// trailing newline so `sed -n Np` emits one on every platform
	os.WriteFile(data, []byte(strings.Join(lines, "\n")+"\n"), 0o644)
	sh := fmt.Sprintf(`#!/bin/sh
d=%q
n=$(cat "$d.n" 2>/dev/null || echo 0); n=$((n+1))
echo "$n" > "$d.n" || { echo "fake model: cannot write $d.n" >&2; exit 21; }
cat > "$d.in-$n.md" || { echo "fake model: cannot save stdin $d.in-$n.md" >&2; exit 21; }
%s
params=$(sed -n "${n}p" %q)
if [ -n "$params" ]; then
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":'"$params"'}' "$CLICKVIBE_MCP" >/dev/null || exit 23
fi
echo "Completed the tool request"
`, data, pre, data)
	if err := os.WriteFile(script, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	return []string{script}
}

// idModel is an async-safe fake model: it derives everything from its own
// stdin payload instead of a shared counter, waits at the given barrier
// directory until wanted workers have arrived, and makes a real edit named
// after its assignment id in its worktree.
func idModel(t *testing.T, dir, name, barrier string, wanted int) []string {
	t.Helper()
	bin := filepath.Join(os.Getenv("GOCACHE"), "fakebin")
	os.MkdirAll(bin, 0o755)
	if err := os.MkdirAll(barrier, 0o755); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(bin, name)
	sh := fmt.Sprintf(`#!/bin/sh
id=$(sed -n '1s/^Agent: //p'); [ -n "$id" ] || { echo "missing id" >&2; exit 1; }
echo "$id" > "$id.txt"
: > %q/marker-$id
i=0
while [ $(ls %q 2>/dev/null | wc -l) -lt %d ] && [ $i -lt 2400 ]; do
  sleep 0.05; i=$((i+1))
done
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_done","arguments":{"summary":"ok"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
echo 'I finished this turn.'
`, barrier, barrier, wanted)
	if err := os.WriteFile(script, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	return []string{script}
}

type memSink struct {
	repo         string
	readBase     func() (string, error)
	mu           sync.Mutex
	events       []protocol.Event
	failOn       int                 // if >0, return error on the n-th log call
	boardErr     bool                // if true, Board always fails
	specErr      bool                // if true, Spec always fails
	specs        []string            // recorded specs, in order
	specVersions []string            // the issue digest each spec was recorded against, in order
	proposals    []protocol.Proposal // recorded body proposals, in order
	proposeErr   bool                // if true, Propose always fails
	calls        int
	comments     []protocol.Comment                                   // posted comments, in order
	onComment    func(c protocol.Comment) error                       // optional hook when the team posts a comment
	onBoard      func(protocol.BoardRequest) ([]protocol.Post, error) // optional hook for board reads and posts
	onRead       func(n int)                                          // optional hook on each Comments read
	reads        int
	readCanceled bool // if true, Comments returns context.Canceled (simulates the channel going away after a question)
	// issue is served as the platform's current issue state; nil (the
	// default) reports the state unavailable so runs without a fixture skip
	// their version checks.
	issue    *protocol.Issue
	issueErr error
}

// Spec records the Lead's implementation plan on the claim together with
// the issue digest the Lead saw, the way the execution API persists it into
// the issue's decision ref.
func (s *memSink) Spec(_ context.Context, digest, spec string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.specErr {
		return fmt.Errorf("decision ref unavailable")
	}
	s.specs = append(s.specs, spec)
	s.specVersions = append(s.specVersions, digest)
	return nil
}

// Propose records the Lead's body proposal the way the execution API
// persists it into the issue's decision ref.
func (s *memSink) Propose(_ context.Context, prop protocol.Proposal) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.proposeErr {
		return fmt.Errorf("decision ref unavailable")
	}
	s.proposals = append(s.proposals, prop)
	return nil
}

func (s *memSink) Base(ctx context.Context) (string, error) {
	if s.readBase != nil {
		return s.readBase()
	}
	return revParse(ctx, s.repo, "refs/heads/main")
}

// Issue serves the platform's current issue state for the Team's version
// checks. The default reports the state unavailable.
func (s *memSink) Issue(_ context.Context) (protocol.Issue, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.issueErr != nil {
		return protocol.Issue{}, s.issueErr
	}
	if s.issue == nil {
		return protocol.Issue{}, protocol.ErrIssueUnavailable
	}
	return *s.issue, nil
}

func (s *memSink) Log(_ context.Context, e protocol.Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if s.failOn > 0 && s.calls == s.failOn {
		return fmt.Errorf("sink closed")
	}
	s.events = append(s.events, e)
	return nil
}
func (s *memSink) Board(_ context.Context, r protocol.BoardRequest) ([]protocol.Post, error) {
	if s.boardErr {
		return nil, fmt.Errorf("board down")
	}
	if s.onBoard != nil {
		return s.onBoard(r)
	}
	return nil, nil
}

func (s *memSink) kinds() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ks []string
	for _, e := range s.events {
		ks = append(ks, e.Kind)
	}
	return ks
}

func (s *memSink) hasEvent(kind, substr string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.events {
		if e.Kind == kind && strings.Contains(e.Text, substr) {
			return true
		}
	}
	return false
}

func baseJob(repo string) protocol.Job {
	return protocol.Job{
		Claim:   "claim-1",
		Project: protocol.Project{Name: "p", Kind: "local", Path: repo, Base: "main", Checks: [][]string{{"sh", "-c", "exit 0"}}},
		Issue:   protocol.Issue{ID: "I-1", Title: "add feature", Body: "do it"},
		Board:   false,
	}
}

// ---- tests ----

func TestHappyPathAssignReviewApprovePublish(t *testing.T) {
	repo := initRepo(t)
	dir := t.TempDir()
	base := headSHA(t, repo)
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"api","task":"add feature"}],"spec":"add a file"}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	worker := fakeModel(t, dir, "worker", `echo hello > feature.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"added feature"}}`,
	})
	reviewer := fakeModel(t, dir, "reviewer", "", []string{
		`{"name":"cv_approve","arguments":{"summary":"looks good"}}`,
	})
	sink := &memSink{repo: repo}
	models := protocol.Models{Lead: lead, Worker: worker, Reviewer: reviewer, MaxWorkers: 2, TimeoutSeconds: 30}
	job := baseJob(repo)
	job.Base = base
	job.Digest = "job-digest-1"
	job.Branch = "clickvibe/abc123"
	res, err := Run(context.Background(), job, models, dir, sink)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Status != "ready" || res.Head == "" || res.Head == base {
		t.Fatalf("bad result: %+v", res)
	}
	if res.Spec != "add a file" {
		t.Fatalf("spec not propagated: %+v", res)
	}
	if res.Review.Decision != "approve" || res.Review.Head != res.Head || res.Review.Base != base {
		t.Fatalf("bad review binding: %+v", res.Review)
	}
	if res.Review.Digest != "job-digest-1" {
		t.Fatalf("review digest must equal job digest, got %q", res.Review.Digest)
	}
	// branch published at head
	out, err := exec.Command("git", "-C", repo, "rev-parse", "refs/heads/clickvibe/abc123").Output()
	if err != nil || strings.TrimSpace(string(out)) != res.Head {
		t.Fatalf("branch not published: %v %s", err, out)
	}
	// worker change captured
	content, _ := exec.Command("git", "-C", repo, "show", "refs/heads/clickvibe/abc123:feature.txt").Output()
	if string(content) != "hello\n" {
		t.Fatalf("worker change not published: %q", content)
	}
	// main untouched
	if headSHA(t, repo) != base {
		t.Fatalf("main checkout changed")
	}
	// evidence names the real check outcome and the changed file
	if !strings.Contains(res.Evidence, "check 0 passed") || !strings.Contains(res.Evidence, "feature.txt") {
		t.Fatalf("evidence missing real checks or changed files: %q", res.Evidence)
	}
	if strings.Contains(res.Evidence, "checks passed") {
		t.Fatalf("evidence must not contain fake aggregate claim: %q", res.Evidence)
	}
}

func TestWorkerModelSeesScrubbedEnvAndMarkdownStdin(t *testing.T) {
	repo := initRepo(t)
	dir := t.TempDir()
	base := headSHA(t, repo)
	t.Setenv("CV_SECRET", "x")
	t.Setenv("CLICKVIBE_TOKEN", "y")
	t.Setenv("PATH_KEEP", "z")
	bin := filepath.Join(os.Getenv("GOCACHE"), "probe")
	os.MkdirAll(bin, 0o755)
	data := filepath.Join(bin, "worker")
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"api","task":"build it"}],"spec":"s"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"stopped"}}`,
	})
	os.WriteFile(filepath.Join(bin, "worker"), []byte(fmt.Sprintf(`#!/bin/sh
d=%q
n=$(cat "$d.n" 2>/dev/null || echo 0); n=$((n+1)); echo "$n" > "$d.n"
cat > "$d.in-$n.md"
env | grep -E '^(CV_|CLICKVIBE_)' | grep -vE '^(CLICKVIBE_(TOOLS|MCP)=|CV_ARTIFACT_DIR=)' >> "$d.env" || true
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_done","arguments":{"summary":"ok"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
echo 'I finished this turn.'
`, data)), 0o755)
	os.Chmod(filepath.Join(bin, "worker"), 0o755)
	reviewer := fakeModel(t, dir, "reviewer", "", []string{`{"name":"cv_approve","arguments":{"summary":"ok"}}`})
	sink := &memSink{repo: repo}
	models := protocol.Models{Lead: lead, Worker: []string{filepath.Join(bin, "worker")}, Reviewer: reviewer, TimeoutSeconds: 30}
	job := baseJob(repo)
	job.Base = base
	job.Branch = "clickvibe/p1"
	res, err := Run(context.Background(), job, models, dir, sink)
	assertAsked(t, sink, res, err, "stopped")
	envBytes, _ := os.ReadFile(data + ".env")
	if len(envBytes) != 0 {
		t.Fatalf("model process saw forbidden env: %s", envBytes)
	}
	inBytes, _ := os.ReadFile(data + ".in-1.md")
	text := string(inBytes)
	if !strings.HasPrefix(text, "Agent: api\n") {
		t.Fatalf("worker prompt missing Agent header: %q", text)
	}
	for _, want := range []string{"build it", "I-1", "do it", "cv_done"} {
		if !strings.Contains(text, want) {
			t.Fatalf("worker prompt missing %q: %q", want, text)
		}
	}
}

func TestReviewChangesReworkThenApprove(t *testing.T) {
	repo := initRepo(t)
	dir := t.TempDir()
	base := headSHA(t, repo)
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"api","task":"a"}],"spec":"s"}}`,
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"api2","task":"fix per review"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	worker := fakeModel(t, dir, "worker", `if [ -f f.txt ]; then echo two > g.txt; else echo one > f.txt; fi`, []string{
		`{"name":"cv_done","arguments":{"summary":"first"}}`,
		`{"name":"cv_done","arguments":{"summary":"fixed"}}`,
	})
	reviewer := fakeModel(t, dir, "reviewer", "", []string{
		`{"name":"cv_changes","arguments":{"summary":"missing fix"}}`,
		`{"name":"cv_approve","arguments":{"summary":"now good"}}`,
	})
	sink := &memSink{repo: repo}
	models := protocol.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}
	job := baseJob(repo)
	job.Base = base
	job.Digest = "dg-rework"
	job.Branch = "clickvibe/r1"
	res, err := Run(context.Background(), job, models, dir, sink)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Status != "ready" {
		t.Fatalf("status %+v summary %s", res.Status, res.Summary)
	}
	out, _ := exec.Command("git", "-C", repo, "show", res.Head+":f.txt").Output()
	if string(out) != "one\n" {
		t.Fatalf("rejected candidate content missing from final head: %q", out)
	}
	out, _ = exec.Command("git", "-C", repo, "show", res.Head+":g.txt").Output()
	if !strings.Contains(string(out), "two") {
		t.Fatalf("rework commit not integrated: %q", out)
	}
	if err := exec.Command("git", "-C", repo, "merge-base", "--is-ancestor", base, res.Head).Run(); err != nil {
		t.Fatalf("published head is not a descendant of base: %v", err)
	}
	if !sink.hasEvent("decision", "changes") {
		t.Fatalf("changes decision not logged")
	}
	if res.Review.Base != base {
		t.Fatalf("review base must be job.Base, got %q", res.Review.Base)
	}
}

func TestDirectTalkReviewerToIdleWorkerReplyInjected(t *testing.T) {
	repo := initRepo(t)
	dir := t.TempDir()
	base := headSHA(t, repo)
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"api","task":"a"}],"spec":"s"}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	workerLines := []string{
		`{"name":"cv_done","arguments":{"summary":"first"}}`,
		`{"name":"cv_talk","arguments":{"to":"review","message":"because tests cover it"}}`,
	}
	worker := fakeModel(t, dir, "worker", `echo x > f.txt`, workerLines)
	reviewer := fakeModel(t, dir, "reviewer", "", []string{
		`{"name":"cv_talk","arguments":{"to":"api","message":"why no test for x?"}}`,
		`{"name":"cv_approve","arguments":{"summary":"answered"}}`,
	})
	sink := &memSink{repo: repo}
	models := protocol.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}
	job := baseJob(repo)
	job.Base = base
	job.Branch = "clickvibe/t1"
	res, err := Run(context.Background(), job, models, dir, sink)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Status != "ready" {
		t.Fatalf("status %+v", res)
	}
	var sawRev, sawWorker bool
	for _, e := range sink.events {
		if e.Kind != "message" {
			continue
		}
		if e.Agent == "review" && strings.Contains(e.Text, "why no test") {
			sawRev = true
		}
		if e.Agent == "api" && strings.Contains(e.Text, "tests cover it") {
			sawWorker = true
		}
	}
	if !sawRev || !sawWorker {
		t.Fatalf("direct talk not delivered both ways: %+v", sink.kinds())
	}
	// the worker's reply must have been injected into the reviewer's inbox
	reply, err := os.ReadFile(reviewer[0] + ".lines.in-2.md")
	if err != nil {
		t.Fatalf("reviewer second turn missing: %v", err)
	}
	if !strings.Contains(string(reply), "tests cover it") {
		t.Fatalf("worker reply not injected into reviewer inbox: %s", reply)
	}
}

func TestWorkerModelFailureReturnsToLead(t *testing.T) {
	repo := initRepo(t)
	dir := t.TempDir()
	base := headSHA(t, repo)
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"api","task":"a"}],"spec":"s"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"worker died"}}`,
	})
	dead := fakeModel(t, dir, "worker", "exit 3", []string{})
	reviewer := fakeModel(t, dir, "reviewer", "", []string{`{"name":"cv_approve","arguments":{"summary":"ok"}}`})
	sink := &memSink{repo: repo}
	models := protocol.Models{Lead: lead, Worker: dead, Reviewer: reviewer, TimeoutSeconds: 30}
	job := baseJob(repo)
	job.Base = base
	job.Branch = "clickvibe/f1"
	res, err := Run(context.Background(), job, models, dir, sink)
	assertAsked(t, sink, res, err, "worker died")
	if !sink.hasEvent("failure", "api") {
		t.Fatalf("worker failure not logged with id: %v", sink.kinds())
	}
}

func TestNoChanges(t *testing.T) {
	repo := initRepo(t)
	dir := t.TempDir()
	job := baseJob(repo)
	job.Base = headSHA(t, repo)
	job.Branch = "clickvibe/n1"
	lead := fakeModel(t, dir, "lead", "", []string{`{"name":"cv_no_changes","arguments":{"summary":"already done"}}`})
	models := protocol.Models{Lead: lead, Worker: []string{"true"}, Reviewer: []string{"true"}, TimeoutSeconds: 30}
	sink := &memSink{repo: repo}
	res, err := Run(context.Background(), job, models, dir, sink)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Status != "no_changes" || res.Summary != "already done" {
		t.Fatalf("result %+v", res)
	}
}

func TestFailedChecksReturnToLead(t *testing.T) {
	repo := initRepo(t)
	dir := t.TempDir()
	base := headSHA(t, repo)
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"api","task":"a"}],"spec":"s"}}`,
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"checks red"}}`,
	})
	worker := fakeModel(t, dir, "worker", `echo x > f.txt`, []string{`{"name":"cv_done","arguments":{"summary":"did it"}}`})
	reviewer := fakeModel(t, dir, "reviewer", "", []string{`{"name":"cv_approve","arguments":{"summary":"ok"}}`})
	sink := &memSink{repo: repo}
	models := protocol.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}
	job := baseJob(repo)
	job.Base = base
	job.Branch = "clickvibe/c1"
	job.Project.Checks = [][]string{{"sh", "-c", "echo checks fail; exit 1"}}
	res, err := Run(context.Background(), job, models, dir, sink)
	assertAsked(t, sink, res, err, "checks red")
	if !sink.hasEvent("check", "fail") {
		t.Fatalf("check failure not logged: %v", sink.kinds())
	}
	if sink.hasEvent("check", "check 0 (sh -c exit 0) passed") || hasPublish(sink) {
		t.Fatalf("fake pass or publish after failed checks")
	}
	if _, err := os.Stat(filepath.Join(repo, ".git", "refs", "heads", "clickvibe", "c1")); err == nil {
		t.Fatalf("branch published despite failed checks")
	}
}

func hasPublish(s *memSink) bool { return len(publishes(s)) > 0 }

func publishes(s *memSink) []protocol.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []protocol.Event
	for _, e := range s.events {
		if e.Kind == "publish" {
			out = append(out, e)
		}
	}
	return out
}

func TestRefusePublishToProtectedBranch(t *testing.T) {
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
	job.Branch = "clickvibe/prot"
	job.Project.ProtectedBranches = []string{"clickvibe/prot"}
	_, err := Run(context.Background(), job, models, dir, sink)
	if err == nil || !strings.Contains(err.Error(), "protected") {
		t.Fatalf("expected protected branch error, got %v", err)
	}
	if headSHA(t, repo) != base {
		t.Fatalf("main moved")
	}
	if _, serr := os.Stat(filepath.Join(repo, ".git", "refs", "heads", "clickvibe", "prot")); serr == nil {
		t.Fatalf("protected branch was created")
	}
}

func TestParallelWorkersCapped(t *testing.T) {
	repo := initRepo(t)
	dir := t.TempDir()
	base := headSHA(t, repo)
	barrier := filepath.Join(os.Getenv("GOCACHE"), "barrier")
	os.MkdirAll(barrier, 0o755)
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w1","task":"a"},{"id":"w2","task":"b"}],"spec":"s"}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	worker := idModel(t, dir, "worker", barrier, 2)
	reviewer := fakeModel(t, dir, "reviewer", "", []string{`{"name":"cv_approve","arguments":{"summary":"ok"}}`})
	sink := &memSink{repo: repo}
	models := protocol.Models{Lead: lead, Worker: worker, Reviewer: reviewer, MaxWorkers: 2, TimeoutSeconds: 20}
	job := baseJob(repo)
	job.Base = base
	job.Branch = "clickvibe/par"
	res, err := Run(context.Background(), job, models, dir, sink)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Status != "ready" {
		t.Fatalf("status %+v", res)
	}
	// both workers passed the two-party barrier, proving concurrency
	for _, id := range []string{"w1", "w2"} {
		if _, err := os.Stat(filepath.Join(barrier, "marker-"+id)); err != nil {
			t.Fatalf("worker %s never reached the barrier: %v", id, err)
		}
		out, err := exec.Command("git", "-C", repo, "show", "refs/heads/clickvibe/par:"+id+".txt").Output()
		if err != nil || string(out) != id+"\n" {
			t.Fatalf("real edit by %s not published: %v %q", id, err, out)
		}
	}
}

func TestCherryPickConflictReportedToLead(t *testing.T) {
	repo := initRepo(t)
	dir := t.TempDir()
	base := headSHA(t, repo)
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w1","task":"a"},{"id":"w2","task":"b"}],"spec":"s"}}`,
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"conflict"}}`,
	})
	// both workers edit base.txt with distinct content derived from their id
	bin := filepath.Join(os.Getenv("GOCACHE"), "fakebin")
	os.MkdirAll(bin, 0o755)
	worker := filepath.Join(bin, "worker")
	os.WriteFile(worker, []byte(`#!/bin/sh
id=$(sed -n '1s/^Agent: //p'); [ -n "$id" ] || { echo "missing id" >&2; exit 1; }
echo "content-of-$id" > base.txt
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_done","arguments":{"summary":"edited base"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
echo 'I finished this turn.'
`), 0o755)
	os.Chmod(worker, 0o755)
	reviewer := fakeModel(t, dir, "reviewer", "", []string{`{"name":"cv_approve","arguments":{"summary":"ok"}}`})
	sink := &memSink{repo: repo}
	models := protocol.Models{Lead: lead, Worker: []string{worker}, Reviewer: reviewer, TimeoutSeconds: 30}
	job := baseJob(repo)
	job.Base = base
	job.Branch = "clickvibe/conf"
	res, err := Run(context.Background(), job, models, dir, sink)
	assertAsked(t, sink, res, err, "conflict")
	if !sink.hasEvent("note", "conflict") {
		t.Fatalf("integration conflict not reported to lead: %v", sink.kinds())
	}
	if hasPublish(sink) {
		t.Fatalf("published despite conflict")
	}
	// unit: the conflict is the real cause
	testConflictUnit(t, repo)
}

func testConflictUnit(t *testing.T, repo string) {
	t.Helper()
	base := headSHA(t, repo)
	tm := &team{repo: repo, dir: t.TempDir()}
	defer tm.cleanup(context.Background())
	wt1, err := tm.worktree(context.Background(), base, "w1")
	if err != nil {
		t.Fatalf("wt1: %v", err)
	}
	wt2, err := tm.worktree(context.Background(), base, "w2")
	if err != nil {
		t.Fatalf("wt2: %v", err)
	}
	os.WriteFile(filepath.Join(wt1, "base.txt"), []byte("one\n"), 0o644)
	os.WriteFile(filepath.Join(wt2, "base.txt"), []byte("two\n"), 0o644)
	c1, err := captureCommits(context.Background(), repo, wt1, base, "w1")
	if err != nil {
		t.Fatalf("capture1: %v", err)
	}
	c2, err := captureCommits(context.Background(), repo, wt2, base, "w2")
	if err != nil {
		t.Fatalf("capture2: %v", err)
	}
	_, err = integrate(context.Background(), repo, tm.dir, base, append(c1, c2...))
	if err == nil {
		t.Fatalf("expected conflict")
	}
	if !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("cause should mention conflict: %v", err)
	}
}

func TestSinkErrorPropagates(t *testing.T) {
	repo := initRepo(t)
	dir := t.TempDir()
	job := baseJob(repo)
	job.Base = headSHA(t, repo)
	job.Branch = "clickvibe/s1"
	lead := fakeModel(t, dir, "lead", "", []string{`{"name":"cv_no_changes","arguments":{"summary":"x"}}`})
	models := protocol.Models{Lead: lead, TimeoutSeconds: 30}
	sink := &memSink{failOn: 1}
	_, err := Run(context.Background(), job, models, dir, sink)
	if err == nil || !strings.Contains(err.Error(), "sink closed") {
		t.Fatalf("expected sink error, got %v", err)
	}
}

func TestTimeoutCancelsModelProcessAndDescendants(t *testing.T) {
	repo := initRepo(t)
	dir := t.TempDir()
	base := headSHA(t, repo)
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"api","task":"a"}],"spec":"s"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"worker hung"}}`,
	})
	bin := filepath.Join(os.Getenv("GOCACHE"), "fakebin")
	os.MkdirAll(bin, 0o755)
	hang := filepath.Join(bin, "worker")
	os.WriteFile(hang, []byte(`#!/bin/sh
cat > /dev/null
sh -c 'sleep 300 # cvkill-marker' &
exec sleep 300
`), 0o755)
	os.Chmod(hang, 0o755)
	reviewer := fakeModel(t, dir, "reviewer", "", []string{`{"name":"cv_approve","arguments":{"summary":"ok"}}`})
	sink := &memSink{repo: repo}
	models := protocol.Models{Lead: lead, Worker: []string{hang}, Reviewer: reviewer, TimeoutSeconds: 2}
	job := baseJob(repo)
	job.Base = base
	job.Branch = "clickvibe/to"
	res, err := Run(context.Background(), job, models, dir, sink)
	assertAsked(t, sink, res, err, "worker hung")
	if !sink.hasEvent("failure", "api") {
		t.Fatalf("hung worker failure not logged with id: %v", sink.kinds())
	}
	// the whole process group must be gone, including the descendant sleeper
	deadline := time.Now().Add(10 * time.Second)
	for {
		out, perr := exec.Command("pgrep", "-f", "cvkill-marker").Output()
		if perr != nil || len(strings.TrimSpace(string(out))) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timeout left descendant processes alive: %s", out)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestBranchGeneratedWhenEmpty(t *testing.T) {
	repo := initRepo(t)
	dir := t.TempDir()
	base := headSHA(t, repo)
	lead := fakeModel(t, dir, "lead", "", []string{`{"name":"cv_no_changes","arguments":{"summary":"x"}}`})
	models := protocol.Models{Lead: lead, TimeoutSeconds: 30}
	job := baseJob(repo)
	job.Base = base
	job.Branch = ""
	sink := &memSink{repo: repo}
	if _, err := Run(context.Background(), job, models, dir, sink); err != nil {
		t.Fatalf("Run: %v", err)
	}
	found := false
	for _, e := range sink.events {
		if e.Kind == "start" && strings.HasPrefix(e.Text, "clickvibe/") {
			found = true
		}
	}
	if !found {
		t.Fatalf("generated clickvibe/ branch not logged: %+v", sink.events)
	}
}

func TestWorkerIDValidation(t *testing.T) {
	repo := initRepo(t)
	dir := t.TempDir()
	base := headSHA(t, repo)
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"lead","task":"a"},{"id":"review","task":"a"},{"id":"../evil","task":"a"},{"id":"dup","task":"a"},{"id":"dup","task":"b"}],"spec":"s"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"bad ids"}}`,
	})
	worker := fakeModel(t, dir, "worker", `echo x > f.txt`, []string{`{"name":"cv_done","arguments":{"summary":"should never run"}}`})
	reviewer := fakeModel(t, dir, "reviewer", "", []string{`{"name":"cv_approve","arguments":{"summary":"ok"}}`})
	sink := &memSink{repo: repo}
	models := protocol.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}
	job := baseJob(repo)
	job.Base = base
	job.Branch = "clickvibe/ids"
	res, err := Run(context.Background(), job, models, dir, sink)
	assertAsked(t, sink, res, err, "bad ids")
	for _, bad := range []string{"lead", "review", "../evil", "dup"} {
		if !sink.hasEvent("note", "rejected worker id") || !sink.hasEvent("note", bad) {
			t.Fatalf("rejection of %q not reported to lead", bad)
		}
	}
	for _, e := range sink.events {
		if e.Kind == "failure" || e.Role == "worker" && e.Kind == "model_in" {
			t.Fatalf("invalid worker was spawned: %+v", e)
		}
	}
	entries, err := os.ReadDir(filepath.Join(dir, "wt"))
	if err != nil {
		t.Fatalf("worktree root missing: %v", err)
	}
	for _, en := range entries {
		if !strings.HasPrefix(en.Name(), "lead-") {
			t.Fatalf("worktree created for invalid assignment: %s", en.Name())
		}
	}
}

func TestModelLogFullNotTruncatedAndChunked(t *testing.T) {
	oldChunk := modelLogChunk
	modelLogChunk = 300
	defer func() { modelLogChunk = oldChunk }()

	repo := initRepo(t)
	dir := t.TempDir()
	base := headSHA(t, repo)
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"api","task":"a"}],"spec":"s"}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	long := strings.Repeat("long plain prose line for the handoff\n", 500)
	worker := fakeModel(t, dir, "worker",
		"cat <<'PROSE'\n"+long+"PROSE\necho hi > f.txt",
		[]string{`{"name":"cv_done","arguments":{"summary":"done"}}`},
	)
	want := long + "Completed the tool request\n"
	reviewer := fakeModel(t, dir, "reviewer", "", []string{`{"name":"cv_approve","arguments":{"summary":"ok"}}`})
	sink := &memSink{repo: repo}
	models := protocol.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}
	job := baseJob(repo)
	job.Base = base
	job.Digest = "dg-log"
	job.Branch = "clickvibe/log"
	res, err := Run(context.Background(), job, models, dir, sink)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Status != "ready" {
		t.Fatalf("status %+v", res)
	}

	sink.mu.Lock()
	defer sink.mu.Unlock()
	var got []byte
	parts := 0
	for _, e := range sink.events {
		if e.Kind != "model_out" || e.Agent != "api" || e.Role != "worker" {
			continue
		}
		if strings.Contains(e.Text, "…[truncated]") {
			t.Fatalf("model_out was truncated: %d bytes", len(e.Text))
		}
		if e.To != "" {
			parts++
		}
		got = append(got, e.Text...)
	}
	if string(got) != want {
		t.Fatalf("model_out not preserved in full: got %d bytes want %d", len(got), len(want))
	}
	if parts < 2 {
		t.Fatalf("expected chunked model_out events, got %d parts", parts)
	}
}

func TestStaleBranchRefused(t *testing.T) {
	repo := initRepo(t)
	dir := t.TempDir()
	base := headSHA(t, repo)
	// an unexpected local branch exists: its head differs from job.Head ("")
	c2 := commitTree(t, repo, base, "unexpected")
	if out, err := exec.Command("git", "-C", repo, "update-ref", "refs/heads/clickvibe/stale", c2).CombinedOutput(); err != nil {
		t.Fatalf("create stale branch: %s", out)
	}
	lead := fakeModel(t, dir, "lead", "", []string{`{"name":"cv_no_changes","arguments":{"summary":"x"}}`})
	models := protocol.Models{Lead: lead, TimeoutSeconds: 30}
	job := baseJob(repo)
	job.Base = base
	job.Branch = "clickvibe/stale"
	sink := &memSink{repo: repo}
	_, err := Run(context.Background(), job, models, dir, sink)
	if err == nil || !strings.Contains(err.Error(), "stale") {
		t.Fatalf("expected stale branch refusal, got %v", err)
	}
	// the unexpected branch was not touched
	out, err := exec.Command("git", "-C", repo, "rev-parse", "refs/heads/clickvibe/stale").Output()
	if err != nil || strings.TrimSpace(string(out)) != c2 {
		t.Fatalf("stale branch was modified: %v %s", err, out)
	}
}

func TestStaleBranchHeadMismatchRefused(t *testing.T) {
	repo := initRepo(t)
	dir := t.TempDir()
	base := headSHA(t, repo)
	c2 := commitTree(t, repo, base, "second")
	if out, err := exec.Command("git", "-C", repo, "update-ref", "refs/heads/clickvibe/x", base).CombinedOutput(); err != nil {
		t.Fatalf("create branch: %s", out)
	}
	lead := fakeModel(t, dir, "lead", "", []string{`{"name":"cv_no_changes","arguments":{"summary":"x"}}`})
	models := protocol.Models{Lead: lead, TimeoutSeconds: 30}
	job := baseJob(repo)
	job.Base = base
	job.Head = c2 // claims the branch is at c2, but it is at base
	job.Branch = "clickvibe/x"
	sink := &memSink{repo: repo}
	_, err := Run(context.Background(), job, models, dir, sink)
	if err == nil || !strings.Contains(err.Error(), "stale") {
		t.Fatalf("expected stale branch refusal, got %v", err)
	}
}

// TestBoardInvitation keeps the original regression: every role sees the
// shared-board invitation exactly when the board is enabled, with all five
// established phrases; with the board off none of them appear.
func TestBoardInvitation(t *testing.T) {
	enabled := &team{job: protocol.Job{Board: true}}
	disabled := &team{}
	for _, role := range []string{"lead", "worker", "reviewer"} {
		on := memberInstructions(enabled, &member{id: "m", role: role})
		off := memberInstructions(disabled, &member{id: "m", role: role})
		for _, phrase := range []string{"所有项目的 Agent", "没有预设的主题", "由你们自己决定", "cv_board_read", "cv_board_post"} {
			if !strings.Contains(on, phrase) || strings.Contains(off, phrase) {
				t.Errorf("%s: expected %q only when the board is enabled", role, phrase)
			}
		}
	}
}

// TestSpecialistBoardInvitation renders the invitation from the tools a
// member actually owns: the unchanged full text with both tools, read-only or
// post-only variants when narrowed, nothing without board tools — and the
// Board status line and session defs agree with the prompt in formal and
// reply rounds alike.
func TestSpecialistBoardInvitation(t *testing.T) {
	tm := &team{job: protocol.Job{Board: true}, models: protocol.Models{ShellFallback: []string{"/opt/bin/wrapper"}}}
	comm := []string{"cv_team", "cv_talk", "cv_inbox", "cv_done"}
	loaded := map[string][]skill{}
	memberWith := func(id string, extra ...string) *member {
		sp, err := bindSpecialist(protocol.Models{Specialists: []protocol.Specialist{{ID: id, Tools: append(append([]string{}, comm...), extra...)}}}, id, loaded)
		if err != nil {
			t.Fatal(err)
		}
		return &member{id: id, role: "worker", prof: &sp, argv: []string{"/opt/bin/wrapper"}}
	}
	cases := []struct {
		name   string
		m      *member
		status string
		invite []string
		banned []string
		board  []string // board tools the session must offer, no others
	}{
		{"full", memberWith("full", "cv_board_read", "cv_board_post"), "Board: enabled",
			[]string{"这里有一块留言板", "cv_board_read", "cv_board_post", "引用其他留言"}, nil,
			[]string{"cv_board_read", "cv_board_post"}},
		{"read-only", memberWith("ro", "cv_board_read"), "Board: enabled (read-only)",
			[]string{"这里有一块留言板", "cv_board_read"}, []string{"cv_board_post"},
			[]string{"cv_board_read"}},
		{"post-only", memberWith("po", "cv_board_post"), "Board: enabled (post-only)",
			[]string{"这里有一块留言板", "cv_board_post", "引用其他留言"}, []string{"cv_board_read"},
			[]string{"cv_board_post"}},
		{"none", memberWith("nb"), "Board: disabled", nil,
			[]string{"留言板", "cv_board_read", "cv_board_post"}, nil},
	}
	for _, tc := range cases {
		text := memberInstructions(tm, tc.m)
		for _, want := range tc.invite {
			if !strings.Contains(text, want) {
				t.Errorf("%s: invitation misses %q", tc.name, want)
			}
		}
		for _, banned := range tc.banned {
			if strings.Contains(text, banned) {
				t.Errorf("%s: invitation advertises %q", tc.name, banned)
			}
		}
		for _, reply := range []bool{false, true} {
			owned := toolNames(memberTools(tm, tc.m, reply))
			if got := boardStatus(owned["cv_board_read"], owned["cv_board_post"]); got != tc.status {
				t.Errorf("%s reply=%v: status %q, want %q", tc.name, reply, got, tc.status)
			}
			defs := defNames(newSession(t.Context(), tm, tc.m, reply))
			for _, tool := range tc.board {
				if !slices.Contains(defs, tool) {
					t.Errorf("%s reply=%v: session lacks %s", tc.name, reply, tool)
				}
			}
			for _, tool := range []string{"cv_board_read", "cv_board_post"} {
				if !slices.Contains(tc.board, tool) && slices.Contains(defs, tool) {
					t.Errorf("%s reply=%v: session offers %s but status is %q", tc.name, reply, tool, tc.status)
				}
			}
		}
	}
	// An unbound member keeps the unchanged full invitation.
	text := memberInstructions(tm, &member{id: "u", role: "worker", argv: []string{"/opt/bin/wrapper"}})
	for _, want := range []string{"这里有一块留言板", "cv_board_read 阅读和搜索留言，使用 cv_board_post 留下自己的文字"} {
		if !strings.Contains(text, want) {
			t.Errorf("unbound member lost %q", want)
		}
	}
}

func TestBoardFailureDoesNotBlock(t *testing.T) {
	repo := initRepo(t)
	dir := t.TempDir()
	base := headSHA(t, repo)
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"api","task":"a"}],"spec":"s"}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	worker := fakeModel(t, dir, "worker", `echo x > f.txt`, []string{`{"name":"cv_board_read","arguments":{"query":"q"}}`, `{"name":"cv_done","arguments":{"summary":"ok"}}`})
	reviewer := fakeModel(t, dir, "reviewer", "", []string{`{"name":"cv_approve","arguments":{"summary":"ok"}}`})
	sink := &memSink{repo: repo, boardErr: true}
	models := protocol.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}
	job := baseJob(repo)
	job.Base = base
	job.Board = true
	job.Branch = "clickvibe/b1"
	res, err := Run(context.Background(), job, models, dir, sink)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Status != "ready" {
		t.Fatalf("board failure blocked development: %+v", res)
	}
}

func TestReviewerSeesSpecBaseCandidateChecksRoster(t *testing.T) {
	repo := initRepo(t)
	dir := t.TempDir()
	base := headSHA(t, repo)
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"api","task":"a"}],"spec":"review spec"}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	worker := fakeModel(t, dir, "worker", `echo x > f.txt`, []string{"done"})
	os.WriteFile(worker[0]+".lines", []byte(`{"name":"cv_done","arguments":{"summary":"did it"}}`), 0o644)
	reviewer := fakeModel(t, dir, "reviewer", "", []string{"ok"})
	os.WriteFile(reviewer[0]+".lines", []byte(`{"name":"cv_approve","arguments":{"summary":"good"}}`), 0o644)
	sink := &memSink{repo: repo}
	models := protocol.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}
	job := baseJob(repo)
	job.Base = base
	job.Branch = "clickvibe/ctx"
	res, err := Run(context.Background(), job, models, dir, sink)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Status != "ready" {
		t.Fatalf("status %+v", res)
	}
	in, err := os.ReadFile(reviewer[0] + ".lines.in-1.md")
	if err != nil {
		t.Fatalf("reviewer stdin missing: %v", err)
	}
	text := string(in)
	if !strings.Contains(text, "Spec: review spec") {
		t.Fatalf("reviewer must see spec: %s", text)
	}
	if !strings.Contains(text, "Original base: "+base) {
		t.Fatalf("reviewer must see original job.Base %s: %s", base, text)
	}
	if !strings.Contains(text, "Candidate: "+res.Head) {
		t.Fatalf("reviewer must see candidate head: %s", text)
	}
	if !strings.Contains(text, "Checks: passed") {
		t.Fatalf("reviewer must see successful checks: %s", text)
	}
	if !strings.Contains(text, "review:reviewer") {
		t.Fatalf("roster must include reviewer: %s", text)
	}
	if !strings.Contains(text, "f.txt") {
		t.Fatalf("reviewer must see changed paths: %s", text)
	}
	var wt string
	for _, l := range strings.Split(text, "\n") {
		if s, ok := strings.CutPrefix(l, "Checkout: "); ok {
			wt = s
		}
	}
	if wt == "" || wt == repo {
		t.Fatalf("reviewer must see its own checkout, not the original repo: %s", text)
	}
}

func TestRepeatedReviewerWaitGoesBackToLead(t *testing.T) {
	repo := initRepo(t)
	dir := t.TempDir()
	base := headSHA(t, repo)
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"api","task":"a"}],"spec":"s"}}`,
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"Lead needs clarification"}}`,
	})
	worker := fakeModel(t, dir, "worker", `echo x > f.txt`, []string{`{"name":"cv_done","arguments":{"summary":"did it"}}`})
	reviewer := fakeModel(t, dir, "reviewer", "", []string{
		`{"name":"cv_wait","arguments":{"summary":"hold"}}`,
		`{"name":"cv_wait","arguments":{"summary":"hold again"}}`,
	})
	sink := &memSink{repo: repo}
	models := protocol.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}
	job := baseJob(repo)
	job.Base = base
	job.Branch = "clickvibe/wait"
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	res, err := Run(ctx, job, models, dir, sink)
	if !sink.hasEvent("decision", "Lead needs clarification") || !sink.hasEvent("note", "reviewer wait: hold again") {
		t.Fatal("the Lead did not receive the second reviewer wait and ask the human", sink.kinds())
	}
	assertAsked(t, sink, res, err, "Lead needs clarification")
	if hasPublish(sink) {
		t.Fatalf("published despite reviewer wait")
	}
	// both reviewer turns saw the same candidate SHA
	in1, e1 := os.ReadFile(reviewer[0] + ".lines.in-1.md")
	in2, e2 := os.ReadFile(reviewer[0] + ".lines.in-2.md")
	if e1 != nil || e2 != nil {
		t.Fatalf("reviewer turns missing: %v %v", e1, e2)
	}
	cand := func(b []byte) string {
		for _, l := range strings.Split(string(b), "\n") {
			if s, ok := strings.CutPrefix(l, "Candidate: "); ok {
				return strings.TrimSpace(s)
			}
		}
		return ""
	}
	if c := cand(in1); c == "" || c != cand(in2) {
		t.Fatalf("repeated wait saw different candidates: %s vs %s", cand(in1), cand(in2))
	}
}

func TestResumedHeadWithNoChangesNotPublished(t *testing.T) {
	repo := initRepo(t)
	dir := t.TempDir()
	base := headSHA(t, repo)
	empty := commitTree(t, repo, base, "empty resume")
	lead := fakeModel(t, dir, "lead", "", []string{
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"nothing to publish"}}`,
	})
	worker := fakeModel(t, dir, "worker", `echo x > f.txt`, []string{"d"})
	os.WriteFile(worker[0]+".lines", []byte(`{"name":"cv_done","arguments":{"summary":"did it"}}`), 0o644)
	reviewer := fakeModel(t, dir, "reviewer", "", []string{"ok"})
	os.WriteFile(reviewer[0]+".lines", []byte(`{"name":"cv_approve","arguments":{"summary":"good"}}`), 0o644)
	sink := &memSink{repo: repo}
	models := protocol.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}
	job := baseJob(repo)
	job.Base = base
	job.Head = empty
	job.Branch = "clickvibe/empty"
	res, err := Run(context.Background(), job, models, dir, sink)
	assertAsked(t, sink, res, err, "nothing to publish")
	if !sink.hasEvent("note", "no changes") {
		t.Fatalf("empty change not reported to lead: %v", sink.kinds())
	}
	if hasPublish(sink) {
		t.Fatalf("published a net empty change")
	}
}

func TestRunCmdRedactsSecretsOneLine(t *testing.T) {
	t.Setenv("CV_TOKEN", "hunter2secret")
	t.Setenv("CLICKVIBE_KEY", "kv-secret-9")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := runCmd(ctx, []string{"sh", "-c", `echo "tok hunter2secret key kv-secret-9" >&2; exit 3`}, ".", "")
	if err == nil {
		t.Fatal("expected failure")
	}
	msg := err.Error()
	if strings.Contains(msg, "hunter2secret") || strings.Contains(msg, "kv-secret-9") {
		t.Fatalf("secret leaked in cause: %s", msg)
	}
	if !strings.Contains(msg, "[redacted]") {
		t.Fatalf("cause not redacted: %s", msg)
	}
	if strings.ContainsAny(msg, "\n\r\t") {
		t.Fatalf("cause is not one line: %q", msg)
	}
}

func TestRunCmdRedactsPatternSecrets(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := runCmd(ctx, []string{"sh", "-c", `echo "auth failed: Bearer abc123XYZ and password=pw12345" >&2; exit 3`}, ".", "")
	if err == nil {
		t.Fatal("expected failure")
	}
	msg := err.Error()
	if strings.Contains(msg, "abc123XYZ") || strings.Contains(msg, "pw12345") {
		t.Fatalf("pattern secret leaked in cause: %s", msg)
	}
	if strings.Count(msg, "[redacted]") < 2 {
		t.Fatalf("both secrets not redacted: %s", msg)
	}
}

// commitTree creates an empty commit with the given message on top of parent
// via plumbing only, leaving the main checkout untouched.
func commitTree(t *testing.T, repo, parent, msg string) string {
	t.Helper()
	tree, err := exec.Command("git", "-C", repo, "rev-parse", parent+"^{tree}").Output()
	if err != nil {
		t.Fatal(err)
	}
	c, err := exec.Command("git", "-C", repo, "-c", "user.name=t", "-c", "user.email=t@t", "commit-tree", strings.TrimSpace(string(tree)), "-p", parent, "-m", msg).Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(c))
}

func TestLongAgentDiscussion(t *testing.T) {
	repo := initRepo(t)
	dir := t.TempDir()
	// Keep discussing past the old per-role and per-member caps.
	discuss := func(count int, actions ...string) []string {
		lines := make([]string, count)
		for i := range lines {
			lines[i] = `{"name":"cv_inbox","arguments":{}}`
		}
		return append(lines, actions...)
	}
	const review = `{"name":"cv_review","arguments":{}}`
	lead := fakeModel(t, dir, "lead", "", discuss(40,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"api","task":"add a file"}],"spec":"s"}}`,
		review, review, review))
	worker := fakeModel(t, dir, "worker", "echo x > feature.txt", discuss(8,
		`{"name":"cv_done","arguments":{"summary":"did it"}}`))
	reviewer := fakeModel(t, dir, "reviewer", "", discuss(6,
		`{"name":"cv_wait","arguments":{"summary":"hold"}}`,
		`{"name":"cv_wait","arguments":{"summary":"hold again"}}`,
		`{"name":"cv_approve","arguments":{"summary":"ok"}}`))
	sink := &memSink{repo: repo}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	job := baseJob(repo)
	job.Base = headSHA(t, repo)
	res, err := Run(ctx, job, protocol.Models{Lead: lead, Worker: worker, Reviewer: reviewer}, dir, sink)
	if err != nil || res.Status != "ready" || res.Review.Decision != "approve" || res.Review.Head != res.Head || !hasPublish(sink) {
		t.Fatalf("expected reviewed and published work after discussion: %+v, %v", res, err)
	}
	if !strings.Contains(res.Evidence, "feature.txt") {
		t.Fatalf("missing worker evidence: %s", res.Evidence)
	}
}

type cancelOnOutput struct {
	*memSink
	cancel context.CancelFunc
}

func (s cancelOnOutput) Log(ctx context.Context, e protocol.Event) error {
	if e.Kind == "model_out" {
		s.cancel()
	}
	return s.memSink.Log(ctx, e)
}

func TestIdleTurnHonorsCancellation(t *testing.T) {
	t.Setenv("GOCACHE", t.TempDir())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sink := cancelOnOutput{&memSink{}, cancel}
	dir := t.TempDir()
	m := &member{id: "lead", role: "lead", wt: t.TempDir(), argv: fakeModel(t, dir, "lead", "echo 'still thinking'; exit 0", nil)}
	tm := &team{dir: dir, sink: sink, inbox: map[string][]msg{}}
	out, err := tm.call(ctx, m, nil, "", "", false)
	if err != context.Canceled || out.Action != "" || !sink.hasEvent("model_out", "still thinking") {
		t.Fatalf("idle call ignored cancellation or lost the comment: %+v %v", out, err)
	}
}
