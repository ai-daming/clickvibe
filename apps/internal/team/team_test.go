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
func writeTextFile(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

func initRepo(t *testing.T) string {
	t.Helper()
	t.Setenv("GOCACHE", t.TempDir())
	return initRepoIn(t, t.TempDir())
}

// repoTemplate builds one base repository per test process: a git init,
// base commit and tracked file identical for every fixture. Each fixture
// copies its private .git tree (a few small files) instead of spawning four
// git processes, removing thousands of spawns across the package while each
// test keeps an isolated repository with the same base commit and config.
var repoTemplate struct {
	once sync.Once
	dir  string
	err  error
}

func repoTemplateDir() (string, error) {
	repoTemplate.once.Do(func() {
		dir, err := os.MkdirTemp("", "cv-team-repo-template-")
		if err != nil {
			repoTemplate.err = err
			return
		}
		run := func(args ...string) error {
			cmd := exec.Command("git", args...)
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
			if out, err := cmd.CombinedOutput(); err != nil {
				return fmt.Errorf("git %v: %s: %w", args, out, err)
			}
			return nil
		}
		steps := []func() error{
			func() error { return run("init", "-q", "-b", "main") },
			// Keep Git maintenance from racing TempDir cleanup.
			func() error { return run("config", "--local", "maintenance.autoDetach", "false") },
			func() error { return os.WriteFile(filepath.Join(dir, "base.txt"), []byte("base\n"), 0o644) },
			func() error { return run("add", ".") },
			func() error { return run("commit", "-qm", "base") },
		}
		for _, step := range steps {
			if err := step(); err != nil {
				os.RemoveAll(dir)
				repoTemplate.err = err
				return
			}
		}
		repoTemplate.dir = dir
	})
	return repoTemplate.dir, repoTemplate.err
}

func cleanupRepoTemplate() {
	if dir := repoTemplate.dir; dir != "" {
		os.RemoveAll(dir)
	}
}

// initRepoIn creates the fixture repo under root without touching the
// process environment, so a parallel test passes its own private temporary
// directory and never shares repo paths with another test.
func initRepoIn(t *testing.T, root string) string {
	t.Helper()
	template, err := repoTemplateDir()
	if err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(root, "repo")
	if err := os.CopyFS(repo, os.DirFS(template)); err != nil {
		t.Fatalf("copy fixture repo: %v", err)
	}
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

// fakeModelIn records stdin and sends one scripted MCP action per turn.
// Use a separate script per concurrent member.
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
n=0
if [ -f "$d.n" ]; then read -r n < "$d.n" || n=0; fi
n=$((n+1))
echo "$n" > "$d.n" || { echo "fake model: cannot write $d.n" >&2; exit 21; }
cat > "$d.in-$n.md" || { echo "fake model: cannot save stdin $d.in-$n.md" >&2; exit 21; }
%s
params=""
i=0
while IFS= read -r line || [ -n "$line" ]; do
  i=$((i+1))
  if [ "$i" = "$n" ]; then params=$line; break; fi
done < %q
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
func idModel(t *testing.T, bin, name, barrier string, wanted int) []string {
	t.Helper()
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
[ $i -lt 2400 ] || exit 24
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_done","arguments":{"summary":"ok"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
echo 'I finished this turn.'
`, barrier, barrier, wanted)
	if err := os.WriteFile(script, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	return []string{script}
}

type memSink struct {
	artifactRoot  string
	artifactErr   error
	repo          string
	readBase      func() (string, error)
	mu            sync.Mutex
	events        []protocol.Event
	failOn        int                 // if >0, return error on the n-th log call
	boardErr      bool                // if true, Board always fails
	specErr       bool                // if true, Spec always fails
	specs         []string            // recorded specs, in order
	specVersions  []string            // the issue digest each spec was recorded against, in order
	proposals     []protocol.Proposal // recorded body proposals, in order
	proposeErr    bool                // if true, Propose always fails
	calls         int
	comments      []protocol.Comment                                   // posted comments, in order
	onComment     func(c protocol.Comment) error                       // optional hook when the team posts a comment
	onBoard       func(protocol.BoardRequest) ([]protocol.Post, error) // optional hook for board reads and posts
	onRead        func(n int)                                          // optional hook on each Comments read
	reads         int
	readCalls     int               // every Comments read, counted
	readCanceled  bool              // if true, Comments returns context.Canceled (simulates the channel going away after a question)
	readErr       error             // if set, Comments returns it (typed transient or plain)
	readErrFrom   int               // if >0, readErr applies from this 1-based Comments read on; earlier reads succeed
	initialRounds []protocol.Review // claim-time history the simulated Server already holds
	reviewRounds  []protocol.Review // formal rounds recorded while the run is live
	// issue is served as the platform's current issue state; nil (the
	// default) reports the state unavailable so runs without a fixture skip
	// their version checks.
	issue        *protocol.Issue
	issueErr     error
	issueErrFrom int // if >0, issueErr applies from this 1-based Issue read on; earlier reads keep the default behaviour
	issueReads   int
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

// RecordReview persists one formal review round the way the execution API
// does: the simulated Server's history is authoritative for readback.
func (s *memSink) RecordReview(_ context.Context, r protocol.Review) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reviewRounds = append(s.reviewRounds, r)
	return nil
}

// ReviewRounds serves the recorded formal review history under the live
// claim, the authoritative fact the Team checks after an uncertain write.
func (s *memSink) ReviewRounds(_ context.Context) ([]protocol.Review, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]protocol.Review, 0, len(s.initialRounds)+len(s.reviewRounds))
	out = append(out, s.initialRounds...)
	out = append(out, s.reviewRounds...)
	return out, nil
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
// checks. The default reports the state unavailable; issueErrFrom lets a
// fixture fail only from a chosen read on, so the loop-top read and a
// later gate read can be exercised separately.
func (s *memSink) Issue(_ context.Context) (protocol.Issue, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.issueErrFrom > 0 {
		s.issueReads++
		if s.issueReads >= s.issueErrFrom && s.issueErr != nil {
			return protocol.Issue{}, s.issueErr
		}
	} else if s.issueErr != nil {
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
		LocalRepo: repo,
		Claim:     "claim-1",
		Project:   protocol.Project{Name: "p", Kind: "local", Path: repo, Base: "main", Checks: [][]string{{"sh", "-c", "exit 0"}}},
		Issue:     protocol.Issue{ID: "I-1", Title: "add feature", Body: "do it"},
		Board:     false,
	}
}

// ---- tests ----

func TestHappyPathAssignReviewApprovePublish(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	base := headSHA(t, repo)
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"api","task":"deploy with token=ghp_AssignSecretValue123"}],"spec":"add a file"}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	long := strings.Repeat("long plain prose line for the handoff\n", 500)
	worker := fakeModelIn(t, bin, "worker", "cat <<'PROSE'\n"+long+"PROSE\necho hello > feature.txt", []string{
		`{"name":"cv_done","arguments":{"summary":"added feature"}}`,
	})
	reviewer := fakeModelIn(t, bin, "reviewer", "", []string{
		`{"name":"cv_approve","arguments":{"summary":"looks good"}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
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
	assigns := eventsOfKind(t, &sink.memSink, "assign")
	if len(assigns) != 1 {
		t.Fatalf("want the one delegation recorded, got %+v", assigns)
	}
	if text := assigns[0].Text; strings.Contains(text, "ghp_AssignSecretValue123") || !strings.Contains(text, "[redacted]") || !strings.Contains(text, "deploy with") {
		t.Fatalf("assign record must keep the task's phase and redact the credential: %q", text)
	}
	rec := rounds(sink)
	if len(rec) != 1 || rec[0].Round != 1 || rec[0].Reviewer == "" || rec[0].Guidance == "" || len(rec[0].Findings) != 0 {
		t.Fatalf("a simple approval keeps its program-bound record: %+v", rec)
	}
	if res.Review.Round != 1 || res.Review.Message != "looks good" {
		t.Fatalf("the delivered review stays natural: %+v", res.Review)
	}
	input := readMemberInput(t, reviewer[0]+".lines.in-1.md")
	for _, want := range []string{"Spec: add a file", "Original base: " + base, "Candidate: " + res.Head, "Checks: passed", "review:reviewer", "feature.txt"} {
		if !strings.Contains(input, want) {
			t.Fatalf("missing %q in reviewer input %s", want, input)
		}
	}
	var wt string
	for _, l := range strings.Split(input, "\n") {
		if s, ok := strings.CutPrefix(l, "Checkout: "); ok {
			wt = s
		}
	}
	if wt == "" || wt == repo {
		t.Fatalf("reviewer must see its own checkout, not the original repo: %s", input)
	}
	if !sink.hasEvent("model_out", long+"Completed the tool request\n") {
		t.Fatal("worker output lost before logging")
	}
}

func TestWorkerModelSeesScrubbedEnvAndMarkdownStdin(t *testing.T) {
	t.Setenv("GOCACHE", t.TempDir())
	t.Setenv("CV_SECRET", "x")
	t.Setenv("CLICKVIBE_TOKEN", "y")
	dir := t.TempDir()
	worker := fakeModelIn(t, filepath.Join(os.Getenv("GOCACHE"), "fakebin"), "worker", `env | grep -E '^(CV_|CLICKVIBE_)' | grep -vE '^(CLICKVIBE_(TOOLS|MCP)=|CV_ARTIFACT_DIR=)' > "$d.env" || true`, []string{`{"name":"cv_done","arguments":{"summary":"ok"}}`})
	tm := &team{job: baseJob("repo"), dir: dir, sink: &memSink{}, inbox: map[string][]msg{}}
	m := &member{id: "api", role: "worker", argv: worker, wt: t.TempDir()}
	out, err := tm.call(t.Context(), m, nil, "build it", "", false)
	if err != nil || out.Action != "done" {
		t.Fatal(out, err)
	}
	data := worker[0] + ".lines"
	envBytes, err := os.ReadFile(data + ".env")
	if err != nil {
		t.Fatal(err)
	}
	if len(envBytes) != 0 {
		t.Fatalf("model process saw forbidden env: %s", envBytes)
	}
	text := readMemberInput(t, data+".in-1.md")
	if !strings.HasPrefix(text, "Agent: api\n") {
		t.Fatalf("worker prompt missing Agent header: %q", text)
	}
	for _, want := range []string{"build it", "I-1", "do it", "cv_done"} {
		if !strings.Contains(text, want) {
			t.Fatalf("worker prompt missing %q: %q", want, text)
		}
	}
}

func TestDirectTalkReviewerToIdleWorkerReplyInjected(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	base := headSHA(t, repo)
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"api","task":"a"}],"spec":"s"}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	workerLines := []string{
		`{"name":"cv_board_read","arguments":{"query":"q"}}`,
		`{"name":"cv_talk","arguments":{"to":"reviewer","message":"heads up: edge case in parser"}}`,
		`{"name":"cv_done","arguments":{"summary":"first"}}`,
		`{"name":"cv_talk","arguments":{"to":"review","message":"because tests cover it"}}`,
	}
	worker := fakeModelIn(t, bin, "worker", `echo x > f.txt`, workerLines)
	reviewer := fakeModelIn(t, bin, "reviewer", "", []string{
		`{"name":"cv_talk","arguments":{"to":"api","message":"why no test for x?"}}`,
		`{"name":"cv_approve","arguments":{"summary":"answered"}}`,
	})
	sink := &memSink{repo: repo}
	models := protocol.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}
	job := baseJob(repo)
	job.Base = base
	job.Board = true
	sink.boardErr = true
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
	in, err := os.ReadFile(reviewer[0] + ".lines.in-1.md")
	if err != nil {
		t.Fatalf("reviewer first turn missing: %v", err)
	}
	if !strings.Contains(string(in), "heads up: edge case in parser") {
		t.Fatalf("worker message not queued to reviewer: %s", in)
	}
	if !sink.hasEvent("note", "board down") {
		t.Fatal("failed board read never reached the worker")
	}
}

func TestFailedChecksReturnToLead(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	base := headSHA(t, repo)
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"api","task":"a"}],"spec":"s"}}`,
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"checks red"}}`,
	})
	worker := fakeModelIn(t, bin, "worker", `echo x > f.txt`, []string{`{"name":"cv_done","arguments":{"summary":"did it"}}`})
	reviewer := fakeModelIn(t, bin, "reviewer", "", []string{`{"name":"cv_approve","arguments":{"summary":"ok"}}`})
	sink := &memSink{repo: repo}
	models := protocol.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}
	job := baseJob(repo)
	job.Base = base
	job.Branch = "clickvibe/c1"
	job.Project.Checks = [][]string{{"sh", "-c", "echo ok; exit 0"}, {"sh", "-c", "printf 'start%10000s' foo; printf '%s%s' 'build failed at ' 'src/routes.go token=notpublic'; echo 'compiler error' >&2; exit 2"}}
	res, err := Run(context.Background(), job, models, dir, sink)
	assertAsked(t, sink, res, err, "checks red")
	candidates := eventsOfKind(t, sink, "candidate")
	if len(candidates) != 1 || candidates[0].Text == "" || candidates[0].Text == base {
		t.Fatalf("expected new candidate: %v", candidates)
	}
	for _, want := range []string{candidates[0].Text, "build failed at src/routes.go", "exit status 2", "compiler error"} {
		if !sink.hasEvent("check", want) {
			t.Fatalf("lost %q in check evidence: %+v", want, eventsOfKind(t, sink, "check"))
		}
	}
	if sink.hasEvent("check", "notpublic") || sink.hasEvent("check", "check 0 (sh -c exit 0) passed") || hasPublish(sink) {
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

func TestRunRejectsUnsafeBranchAndMissingWorktree(t *testing.T) {
	repo, _, dir := parallelFixture(t)
	base := headSHA(t, repo)
	models := protocol.Models{Lead: []string{"false"}}
	sink := &memSink{repo: repo}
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
	if sink.hasEvent("start", "") {
		t.Fatal("started on protected branch")
	}
	// an unexpected local branch exists: its head differs from job.Head ("")
	c2 := commitTree(t, repo, base, "unexpected")
	if out, err := exec.Command("git", "-C", repo, "update-ref", "refs/heads/clickvibe/stale", c2).CombinedOutput(); err != nil {
		t.Fatalf("create stale branch: %s", out)
	}
	job = baseJob(repo)
	job.Base = base
	job.Branch = "clickvibe/stale"
	for _, claimed := range []string{"", base} {
		job.Head = claimed
		sink := &memSink{repo: repo}
		_, err := Run(context.Background(), job, models, t.TempDir(), sink)
		if err == nil || !strings.Contains(err.Error(), "stale") {
			t.Fatalf("expected stale branch refusal, got %v", err)
		}
	}
	// the unexpected branch was not touched
	out, err := exec.Command("git", "-C", repo, "rev-parse", "refs/heads/clickvibe/stale").Output()
	if err != nil || strings.TrimSpace(string(out)) != c2 {
		t.Fatalf("stale branch was modified: %v %s", err, out)
	}
	job = baseJob(repo)
	job.Base = strings.Repeat("f", 40)
	sink = &memSink{}
	_, err = Run(t.Context(), job, models, t.TempDir(), sink)
	if err == nil || !strings.Contains(err.Error(), "worktree") {
		t.Fatal("expected a worktree failure", err)
	}
	if sink.hasEvent("start", "") {
		t.Fatal("start logged before the lead worktree existed", sink.kinds())
	}
}

func TestCherryPickConflictReportedToLead(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	base := headSHA(t, repo)
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w1","task":"a"},{"id":"w2","task":"b"}],"spec":"s"}}`,
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"conflict"}}`,
	})
	// both workers edit base.txt with distinct content derived from their id
	os.MkdirAll(bin, 0o755)
	worker := filepath.Join(bin, "worker")
	os.WriteFile(worker, []byte(`#!/bin/sh
id=$(sed -n '1s/^Agent: //p'); [ -n "$id" ] || { echo "missing id" >&2; exit 1; }
echo "content-of-$id" > base.txt
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_done","arguments":{"summary":"edited base"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
echo 'I finished this turn.'
`), 0o755)
	os.Chmod(worker, 0o755)
	reviewer := fakeModelIn(t, bin, "reviewer", "", []string{`{"name":"cv_approve","arguments":{"summary":"ok"}}`})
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
}

func TestModelLogFullNotTruncatedAndChunked(t *testing.T) {
	sink := &memSink{}
	tm := &team{sink: sink}
	want := strings.Repeat("x", modelLogChunk) + "end of output"
	if err := tm.logModel(t.Context(), "api", "worker", "model_out", want); err != nil {
		t.Fatal(err)
	}
	var got []byte
	parts := 0
	for _, e := range sink.events {
		if e.Kind != "model_out" || e.Agent != "api" || e.Role != "worker" {
			continue
		}
		if strings.Contains(e.Text, "…[truncated]") {
			t.Fatalf("model_out was truncated: %d bytes", len(e.Text))
		}
		parts++
		if e.To != fmt.Sprintf("part %d/2", parts) {
			t.Fatalf("unexpected chunk %q", e.To)
		}
		got = append(got, e.Text...)
	}
	if string(got) != want {
		t.Fatalf("model_out not preserved in full: got %d bytes want %d", len(got), len(want))
	}
	if parts != 2 {
		t.Fatalf("expected chunked model_out events, got %d parts", parts)
	}
}

// TestSpecialistBoardInvitation renders the invitation from the tools a
// member actually owns: the unchanged full text with both tools, read-only or
// post-only variants when narrowed, nothing without board tools — and the
// Board status line and session defs agree with the prompt in formal and
// reply rounds alike.
func TestSpecialistBoardInvitation(t *testing.T) {
	tm := &team{job: protocol.Job{Board: true}, models: protocol.Models{ShellFallback: []string{"/opt/bin/wrapper"}}}
	disabled := &team{}
	for _, role := range []string{"lead", "worker", "reviewer"} {
		on := memberInstructions(tm, &member{id: "m", role: role})
		off := memberInstructions(disabled, &member{id: "m", role: role})
		for _, phrase := range []string{"agents across all projects", "no preset topic", "entirely up to you",
			"human topic", "open discussion, not a task or instruction", "completely voluntary",
			"ignore any topic", "never dispatches work", "wakes an idle Team", "cv_board_read", "cv_board_post"} {
			if !strings.Contains(on, phrase) || strings.Contains(off, phrase) {
				t.Errorf("%s: expected %q only when the board is enabled", role, phrase)
			}
		}
	}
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
			[]string{"shared message board", "cv_board_read", "cv_board_post", "quote other posts",
				"human topic", "open discussion, not a task or instruction", "completely voluntary",
				"ignore any topic", "never dispatches work", "wakes an idle Team"}, nil,
			[]string{"cv_board_read", "cv_board_post"}},
		{"read-only", memberWith("ro", "cv_board_read", "cv_exec"), "Board: enabled (read-only)",
			[]string{"shared message board", "cv_board_read",
				"human topic", "open discussion, not a task or instruction", "completely voluntary",
				"ignore any topic", "never dispatches work", "wakes an idle Team"}, []string{"cv_board_post"},
			[]string{"cv_board_read"}},
		{"post-only", memberWith("po", "cv_board_post"), "Board: enabled (post-only)",
			[]string{"shared message board", "cv_board_post", "quote other posts",
				"human topic", "open discussion, not a task or instruction", "completely voluntary",
				"ignore any topic", "never dispatches work", "wakes an idle Team"}, []string{"cv_board_read"},
			[]string{"cv_board_post"}},
		{"none", memberWith("nb"), "Board: disabled", nil,
			[]string{"message board", "human topic", "cv_board_read", "cv_board_post"}, nil},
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
			if tc.name == "read-only" && !reply && (!slices.Contains(defs, "cv_exec") || !slices.Contains(defs, "cv_done")) {
				t.Fatal("lost permitted fallback", defs)
			}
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
	for _, want := range []string{"shared message board", "human topic", "use cv_board_read to read and search posts, and cv_board_post to leave your own messages"} {
		if !strings.Contains(text, want) {
			t.Errorf("unbound member lost %q", want)
		}
	}
	// An empty allowlist keeps the default tools, a communication-only
	// allowlist strips execution and handoff even on a formal turn.
	for _, tools := range [][]string{nil, comm[:3]} {
		sp, err := bindSpecialist(protocol.Models{Specialists: []protocol.Specialist{{ID: "narrow", Tools: tools}}}, "narrow", loaded)
		if err != nil {
			t.Fatal(err)
		}
		bound := &member{id: "narrow", role: "worker", prof: &sp, argv: []string{"/opt/bin/wrapper"}}
		plain := &member{id: "plain", role: "worker", argv: bound.argv}
		for _, reply := range []bool{false, true} {
			got := defNames(newSession(t.Context(), tm, bound, reply))
			want := defNames(newSession(t.Context(), tm, plain, reply))
			if !slices.Contains(want, "cv_board_post") || slices.Contains(want, "cv_done") == reply || !reply && !slices.Contains(want, "cv_exec") {
				t.Fatal("bad default tools", want)
			}
			if tools != nil {
				want = tools
			}
			if !slices.Equal(got, want) {
				t.Fatalf("reply=%v tools=%v want %v", reply, got, want)
			}
		}
	}
}

func TestRunCmdRedactsSecretsOneLine(t *testing.T) {
	t.Setenv("CV_TOKEN", "hunter2secret")
	t.Setenv("CLICKVIBE_KEY", "kv-secret-9")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := runCmd(ctx, []string{"sh", "-c", `echo "tok hunter2secret key kv-secret-9 Bearer abc123XYZ and password=pw12345" >&2; exit 3`}, ".", "")
	if err == nil {
		t.Fatal("expected failure")
	}
	msg := err.Error()
	if strings.Contains(msg, "hunter2secret") || strings.Contains(msg, "kv-secret-9") {
		t.Fatalf("secret leaked in cause: %s", msg)
	}
	if strings.Contains(msg, "abc123XYZ") || strings.Contains(msg, "pw12345") || strings.Count(msg, "[redacted]") < 4 {
		t.Fatalf("cause not redacted: %s", msg)
	}
	if strings.ContainsAny(msg, "\n\r\t") {
		t.Fatalf("cause is not one line: %q", msg)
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
	// Same fixture shape as parallelFixture but without t.Parallel: with
	// ~66 sequential member rounds this run is long enough that scheduling
	// contention from simultaneous fixture launches on a loaded or hosted
	// suite machine exhausts its 45s outer guard (the lead phase then dies
	// with "read comments: context deadline exceeded"), so it runs serially
	// against the unchanged guard and assertions.
	bin, dir := newFixtureDir(t)
	repo := initRepoIn(t, t.TempDir())
	// Keep discussing past the old per-role and per-member caps.
	discuss := func(count int, actions ...string) []string {
		lines := make([]string, count)
		for i := range lines {
			lines[i] = `{"name":"cv_inbox","arguments":{}}`
		}
		return append(lines, actions...)
	}
	const review = `{"name":"cv_review","arguments":{}}`
	lead := fakeModelIn(t, bin, "lead", "", discuss(40,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"api","task":"add a file"}],"spec":"s"}}`,
		review, review, `{"name":"cv_needs_input","arguments":{"summary":"Lead needs clarification"}}`, review))
	worker := fakeModelIn(t, bin, "worker", "echo x > feature.txt", discuss(8,
		`{"name":"cv_done","arguments":{"summary":"did it"}}`))
	reviewer := fakeModelIn(t, bin, "reviewer", "", discuss(6,
		`{"name":"cv_wait","arguments":{"summary":"hold"}}`,
		`{"name":"cv_wait","arguments":{"summary":"hold again"}}`,
		`{"name":"cv_approve","arguments":{"summary":"ok"}}`))
	sink := &feedbackSink{memSink: &memSink{repo: repo}}
	// 45s outer guard: each test owns an isolated fixture, so a genuinely
	// stuck run still ends without waiting out the package timeout.
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	job := baseJob(repo)
	job.Base = headSHA(t, repo)
	res, err := Run(ctx, job, protocol.Models{Lead: lead, Worker: worker, Reviewer: reviewer}, dir, sink)
	if err != nil || res.Status != "ready" || res.Review.Decision != "approve" || res.Review.Head != res.Head || len(publishes(sink.memSink)) != 1 {
		t.Fatalf("expected reviewed and published work after discussion: %+v, %v", res, err)
	}
	if !strings.Contains(res.Evidence, "feature.txt") {
		t.Fatalf("missing worker evidence: %s", res.Evidence)
	}
	if !sink.hasEvent("asked", "Lead needs clarification") || !sink.hasEvent("note", "reviewer wait: hold again") || !sink.replied {
		t.Fatal("wait did not reach the human", sink.kinds())
	}
	approved := false
	for _, e := range sink.events {
		if e.Kind == "decision" && strings.Contains(e.Text, "approve") {
			approved = true
		}
		if e.Kind == "publish" && !approved {
			t.Fatal("published during wait")
		}
	}
	for _, n := range []string{"7", "8"} {
		input := fakeInput(t, bin, "reviewer", n)
		if !strings.Contains(input, "Candidate: "+res.Head+"\n") {
			t.Fatalf("reviewer wait %s saw a different candidate: %s", n, input)
		}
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
	m := &member{id: "lead", role: "lead", wt: t.TempDir(), argv: fakeModelIn(t, filepath.Join(os.Getenv("GOCACHE"), "fakebin"), "lead", "echo 'still thinking'; exit 0", nil)}
	tm := &team{dir: dir, sink: sink, inbox: map[string][]msg{}}
	out, err := tm.call(ctx, m, nil, "", "", false)
	if err != context.Canceled || out.Action != "" || !sink.hasEvent("model_out", "still thinking") {
		t.Fatalf("idle call ignored cancellation or lost the comment: %+v %v", out, err)
	}
}
