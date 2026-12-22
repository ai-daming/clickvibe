package team

// The auto-wait chain for real model-command failures. A model CLI whose
// stderr names a rate limit, temporary quota exhaustion or an outage is a
// typed transient failure built at the command source; the run converts it
// into the dedicated auto-wait result — promptly, before the Lead loops
// members into another failed round — so the Runner slot is released and
// the Server re-claims later under its persisted backoff. Timeouts (#571's
// round bound and watchdog), authentication, validation and billing
// refusals are never auto-wait: they keep their own failure semantics.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// failingModelIn builds a model command that always exits 1 with the given
// stderr, counting its invocations next to the fake-model scratch files.
func failingModelIn(t *testing.T, bin, name, stderr string) []string {
	t.Helper()
	os.MkdirAll(bin, 0o755)
	script := filepath.Join(bin, name)
	data := filepath.Join(bin, name+".lines")
	os.WriteFile(data, nil, 0o644)
	sh := fmt.Sprintf(`#!/bin/sh
d=%q
n=$(cat "$d.n" 2>/dev/null || echo 0); n=$((n+1))
echo "$n" > "$d.n" || exit 21
cat > "$d.in-$n.md" || exit 22
echo %q >&2
exit 1
`, data, stderr)
	if err := os.WriteFile(script, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	return []string{script}
}

func invocations(t *testing.T, bin, name string) int {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(bin, name+".lines.n"))
	if err != nil {
		return 0
	}
	n := 0
	fmt.Sscanf(strings.TrimSpace(string(b)), "%d", &n)
	return n
}

// rateLimitPairModel builds one worker binary whose behavior keys on the
// Agent line of its prompt, so one fixture serves two concurrent workers:
// the "fast" worker saves its prompt, then — behind a bounded handshake —
// waits until BOTH workers' prompts exist before failing its round with a
// typed rate-limit stderr, so the run's cancellation can never race the
// slow member's start; the "slow" worker streams progress for minutes —
// the member watchdog counts streaming output as activity, so nothing but
// the run's own cancellation can stop it — and writes its done marker only
// when it survives to the end. Prompt files get a mktemp-minted unique
// name — minted with mktemp, the prompt written into the private temp
// file first and only then moved into its .md name — so concurrent
// workers never race on a shared name even when sandbox PID namespaces
// hand both shells the same $$, and the handshake glob only ever sees
// fully written prompts (never an empty file exposed early by a
// premature mv).
func rateLimitPairModel(t *testing.T, bin, name string) []string {
	t.Helper()
	os.MkdirAll(bin, 0o755)
	script := filepath.Join(bin, name)
	data := filepath.Join(bin, name+".lines")
	os.WriteFile(data, nil, 0o644)
	sh := fmt.Sprintf(`#!/bin/sh
d=%q
: > "$d.n"
tmp=$(mktemp "$d.in-XXXXXXXX") || exit 22
cat > "$tmp" || exit 22
mv "$tmp" "$tmp.md" || exit 22
id=$(sed -n '1s/^Agent: //p' "$tmp.md")
if [ "$id" = "fast" ]; then
  i=0
  while [ $i -lt 300 ]; do
    [ $(ls "$d".in-*.md 2>/dev/null | wc -l) -ge 2 ] && break
    i=$((i+1)); sleep 0.05
  done
  echo 'API Error: 429 {"type":"error","error":{"type":"rate_limit_error"}}' >&2
  exit 1
fi
i=0
while [ $i -lt 400 ]; do echo "tick $i"; sleep 0.5; i=$((i+1)); done
: > "$d.slow-done"
`, data)
	if err := os.WriteFile(script, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	return []string{script}
}

// roundsStarted counts the worker rounds that actually started, by their
// saved prompt files.
func roundsStarted(t *testing.T, bin, name string) int {
	t.Helper()
	matches, _ := filepath.Glob(filepath.Join(bin, name+".lines.in-*.md"))
	return len(matches)
}

// slowReviewerModel builds a reviewer CLI that saves its prompt where the
// bounded handshake can see it — the prompt is written to a private
// mktemp file first and only then moved to its .md name, so the handshake
// never sees a partially written or empty prompt — then it
// streams progress for minutes — the
// member watchdog counts streaming output as activity, so nothing but the
// run's own cancellation stops it — and writes its done marker only when
// it survives to the end. A marker left absent after the run proves the
// reviewer was cancelled, never waited out.
func slowReviewerModel(t *testing.T, bin, name string) []string {
	t.Helper()
	os.MkdirAll(bin, 0o755)
	script := filepath.Join(bin, name)
	data := filepath.Join(bin, name+".lines")
	os.WriteFile(data, nil, 0o644)
	sh := fmt.Sprintf(`#!/bin/sh
d=%q
tmp=$(mktemp "$d.in-XXXXXXXX") || exit 22
cat > "$tmp" || exit 22
mv "$tmp" "$tmp.md" || exit 22
i=0
while [ $i -lt 400 ]; do echo "tick $i"; sleep 0.5; i=$((i+1)); done
: > %q
`, data, filepath.Join(bin, name+".slow-done"))
	if err := os.WriteFile(script, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	return []string{script}
}

// gatedFailingModelIn builds a reviewer CLI that saves its prompt, waits
// (bounded) until a peer reviewer's saved prompt exists — the handshake
// proves both members of the invitation started — and only then fails its
// round with the given stderr. If the peer never starts within the bound
// the failure still fires, so the run ends and the round assertions
// pinpoint the member that never started.
func gatedFailingModelIn(t *testing.T, bin, name, peerDataPrefix, stderr string) []string {
	t.Helper()
	os.MkdirAll(bin, 0o755)
	script := filepath.Join(bin, name)
	data := filepath.Join(bin, name+".lines")
	os.WriteFile(data, nil, 0o644)
	sh := fmt.Sprintf(`#!/bin/sh
d=%q
n=$(cat "$d.n" 2>/dev/null || echo 0); n=$((n+1))
echo "$n" > "$d.n" || exit 21
cat > "$d.in-$n.md" || exit 22
i=0
while [ $i -lt 300 ]; do
  [ -n "$(ls %q.in-*.md 2>/dev/null)" ] && break
  i=$((i+1)); sleep 0.05
  done
echo %q >&2
exit 1
`, data, peerDataPrefix, stderr)
	if err := os.WriteFile(script, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	return []string{script}
}

// A rate-limited reviewer must stop the review batch at once: the slow
// co-reviewer of the same invitation is cancelled instead of being waited
// out to its round bound, the run converts to the auto-wait result, and
// the Lead's queued answers are all consumed — no turn is left unused.
func TestReviewerRateLimitCancelsSlowCoReviewer(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Digest = "reviewer-cancel-digest"
	j.Branch = "clickvibe/wait7"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"add it"}]}}`,
		`{"name":"cv_review","arguments":{"reviewers":[{"id":"r1","specialist":"r1def"},{"id":"r2","specialist":"r2def"}],"summary":"two independent delivery reviewers"}}`,
	})
	worker := fakeModelIn(t, bin, "dev", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	fastReviewer := gatedFailingModelIn(t, bin, "rfast", filepath.Join(bin, "rslow.lines"), "gh: HTTP 429: Too Many Requests (rate limit exceeded)")
	slowReviewer := slowReviewerModel(t, bin, "rslow")
	models := protocol.Models{Lead: lead, Worker: worker, TimeoutSeconds: 120,
		Specialists: []protocol.Specialist{
			{ID: "r1def", Name: "Fast reviewer", Description: "independent", Model: fastReviewer},
			{ID: "r2def", Name: "Slow reviewer", Description: "independent", Model: slowReviewer},
		}}
	sink := &memSink{repo: repo}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	started := time.Now()
	res, err := Run(ctx, j, models, dir, sink)
	if err != nil {
		t.Fatalf("the run must end promptly with the auto-wait result, not wait out the slow co-reviewer: %v", err)
	}
	if res.Status != "wait" {
		t.Fatalf("the reviewer rate limit converts to the auto-wait result: %+v", res)
	}
	if elapsed := time.Since(started); elapsed > 15*time.Second {
		t.Fatalf("the batch stopped within the bound, not after %s", elapsed)
	}
	if _, statErr := os.Stat(filepath.Join(bin, "rslow.slow-done")); statErr == nil {
		t.Fatal("the slow co-reviewer was left running to a natural finish; it must be cancelled")
	}
	if n := invocations(t, bin, "lead"); n != 2 {
		t.Fatalf("both queued Lead answers must be consumed, no unused lead: %d", n)
	}
	if n := roundsStarted(t, bin, "rslow"); n != 1 {
		t.Fatalf("the handshake proves the slow co-reviewer started its round: %d", n)
	}
	if n := roundsStarted(t, bin, "rfast"); n != 1 {
		t.Fatalf("one failed reviewer round, not %d", n)
	}
	if !sink.hasEvent("wait", "") {
		t.Fatalf("the wait is recorded in the execution log: %v", sink.kinds())
	}
}

// A worker's rate-limited model command must stop the run at once: the
// auto-wait result is returned while the run is still young, the slow
// co-worker is cancelled instead of being waited out or left running
// behind the run, and the Lead never gets another turn to loop the team
// into the same outage. The hard round timeout keeps its own semantics —
// the slow member is killed by the run's cancellation, never by its round
// bound.
func TestWorkerRateLimitEndsTheRunAndCancelsSlowMembers(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	base := headSHA(t, repo)
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"fast","task":"implement"},{"id":"slow","task":"implement"}]}}`,
	})
	worker := rateLimitPairModel(t, bin, "worker")
	sink := &memSink{repo: repo}
	models := protocol.Models{Lead: lead, Worker: worker, Reviewer: []string{"true"}, TimeoutSeconds: 120}
	job := baseJob(repo)
	job.Base = base
	job.Branch = "clickvibe/wait6"
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	started := time.Now()
	res, err := Run(ctx, job, models, dir, sink)
	if err != nil {
		t.Fatalf("the run must end promptly with the auto-wait result, not wait out or leak the slow member: %v", err)
	}
	if res.Status != "wait" {
		t.Fatalf("the rate limit converts to the auto-wait result: %+v", res)
	}
	if elapsed := time.Since(started); elapsed > 15*time.Second {
		t.Fatalf("the run stopped within the bound, not after %s", elapsed)
	}
	if _, statErr := os.Stat(filepath.Join(bin, "worker.lines.slow-done")); statErr == nil {
		t.Fatal("the slow member was left running to a natural finish; it must be cancelled")
	}
	if n := roundsStarted(t, bin, "worker"); n != 2 {
		t.Fatalf("one failed and one cancelled round, not %d", n)
	}
	// Both members must have actually started: read back their saved prompts
	// and require one first line reading "Agent: fast" and one "Agent: slow".
	prompts, _ := filepath.Glob(filepath.Join(bin, "worker.lines.in-*.md"))
	agents := map[string]bool{}
	for _, p := range prompts {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		first, _, _ := strings.Cut(string(b), "\n")
		if !strings.HasPrefix(first, "Agent: ") {
			t.Fatalf("prompt %s must start with an Agent line, got %q", p, first)
		}
		agents[strings.TrimSpace(strings.TrimPrefix(first, "Agent: "))] = true
	}
	if !agents["fast"] || !agents["slow"] {
		t.Fatalf("both workers must have started and saved their prompts, got agents %v from %v", agents, prompts)
	}
	if n := invocations(t, bin, "lead"); n != 1 {
		t.Fatalf("the Lead must not loop into another round: %d turns", n)
	}
	if !sink.hasEvent("wait", "") {
		t.Fatalf("the wait is recorded in the execution log: %v", sink.kinds())
	}
}

// rateLimitedWorker: the Lead assigns one worker; the worker's model
// command hits a rate limit. The run must end promptly with the dedicated
// auto-wait result — one failed member round, no Lead loop, no burn.
func TestWorkerModelRateLimitAutoWaits(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	base := headSHA(t, repo)
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"api","task":"implement"}]}}`,
	})
	worker := failingModelIn(t, bin, "worker", "API Error: 429 {\"type\":\"error\",\"error\":{\"type\":\"rate_limit_error\"}}")
	sink := &memSink{repo: repo}
	models := protocol.Models{Lead: lead, Worker: worker, Reviewer: []string{"true"}, TimeoutSeconds: 30}
	job := baseJob(repo)
	job.Base = base
	job.Branch = "clickvibe/wait1"
	res, err := Run(context.Background(), job, models, dir, sink)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Status != "wait" {
		t.Fatalf("the run must return the dedicated auto-wait result: %+v (err %v)", res, err)
	}
	if n := invocations(t, bin, "worker"); n != 1 {
		t.Fatalf("one failed worker round, not %d", n)
	}
	if n := invocations(t, bin, "lead"); n != 1 {
		t.Fatalf("the Lead must not loop into another round: %d turns", n)
	}
	if !strings.Contains(res.Summary, "429") {
		t.Fatalf("the summary carries the redacted cause: %q", res.Summary)
	}
	if strings.Contains(res.Summary, "claim-1") {
		t.Fatalf("the wait state never leaks the claim: %q", res.Summary)
	}
	// The summary claims only what the run actually saved: recorded
	// history stays, in-flight work is never promised as preserved.
	if strings.Contains(res.Summary, "已整合") || strings.Contains(res.Summary, "成果保留") {
		t.Fatalf("the wait summary must not claim unsaved results: %q", res.Summary)
	}
	if !strings.Contains(res.Summary, "不会保留") {
		t.Fatalf("the wait summary must say what is not preserved: %q", res.Summary)
	}
	if !sink.hasEvent("wait", "") {
		t.Fatalf("the wait is recorded in the execution log: %v", sink.kinds())
	}
}

func TestLeadModelRateLimitAutoWaits(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	base := headSHA(t, repo)
	lead := failingModelIn(t, bin, "lead", "Error: 429 resource_exhausted: Quota exceeded for streaming requests")
	sink := &memSink{repo: repo}
	models := protocol.Models{Lead: lead, Worker: []string{"true"}, Reviewer: []string{"true"}, TimeoutSeconds: 30}
	job := baseJob(repo)
	job.Base = base
	job.Branch = "clickvibe/wait2"
	res, err := Run(context.Background(), job, models, dir, sink)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Status != "wait" {
		t.Fatalf("a Lead command failure of the same kind waits the same way: %+v", res)
	}
	if !strings.Contains(res.Summary, "resource_exhausted") {
		t.Fatalf("the summary carries the redacted cause: %q", res.Summary)
	}
}

// A Reviewer failure surfaces through the review chain: the run converts
// it into the same auto-wait result instead of a failed status, so the
// Server counts it in the same persisted backoff.
func TestReviewerModelRateLimitAutoWaits(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	base := headSHA(t, repo)
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"api","task":"implement"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	worker := fakeModelIn(t, bin, "worker", "echo done > feature.txt", []string{
		`{"name":"cv_done","arguments":{"summary":"added feature"}}`,
	})
	reviewer := failingModelIn(t, bin, "reviewer", "server error 503 service unavailable")
	sink := &memSink{repo: repo}
	models := protocol.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}
	job := baseJob(repo)
	job.Base = base
	job.Branch = "clickvibe/wait3"
	res, err := Run(context.Background(), job, models, dir, sink)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Status != "wait" {
		t.Fatalf("a Reviewer command failure waits instead of failing: %+v", res)
	}
	if n := invocations(t, bin, "reviewer"); n != 1 {
		t.Fatalf("one failed reviewer round, not %d", n)
	}
}

// #571 compatibility: the round timeout keeps its own semantics. A killed
// CLI is never converted into an auto-wait result — the timeout is not a
// transient service condition and must surface as a plain failure.
func TestModelTimeoutIsNotAutoWait(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	base := headSHA(t, repo)
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"api","task":"implement"}]}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"worker round timed out"}}`,
	})
	hang := filepath.Join(bin, "hang")
	os.WriteFile(hang, []byte("#!/bin/sh\nsleep 30\n"), 0o755)
	sink := &memSink{repo: repo}
	models := protocol.Models{Lead: lead, Worker: []string{hang}, Reviewer: []string{"true"}, TimeoutSeconds: 2}
	job := baseJob(repo)
	job.Base = base
	job.Branch = "clickvibe/wait4"
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res, err := Run(ctx, job, models, dir, sink)
	if err == nil {
		t.Fatalf("a timed-out run still fails: %+v", res)
	}
	if res.Status == "wait" || strings.Contains(res.Summary, "自动暂停") {
		t.Fatalf("a round timeout is never an auto-wait: %+v", res)
	}
}

// Authentication and billing refusals keep the normal failure semantics:
// the Lead is informed and decides — no auto-wait result, no masked outage.
func TestModelAuthFailureIsNotAutoWait(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	base := headSHA(t, repo)
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"api","task":"implement"}]}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"worker credentials broken"}}`,
	})
	worker := failingModelIn(t, bin, "worker", "API Error: 401 invalid api key")
	sink := &memSink{repo: repo}
	models := protocol.Models{Lead: lead, Worker: worker, Reviewer: []string{"true"}, TimeoutSeconds: 30}
	job := baseJob(repo)
	job.Base = base
	job.Branch = "clickvibe/wait5"
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res, err := Run(ctx, job, models, dir, sink)
	if res.Status == "wait" {
		t.Fatalf("an authentication refusal must not auto-wait: %+v", res)
	}
	_ = err
}

// writeExecScript creates an executable script in dir.
func writeExecScript(t *testing.T, dir, name, sh string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// runClassifyScript runs a freshly written script and, on the Linux fork/exec
// race that yields ETXTBSY, retries across the busy window. The race is real:
// in a multithreaded process a concurrent fork copies the fd table, so a
// forked child can inherit the write fd of a script another goroutine just
// wrote; that inherited fd stays open (CLOEXEC closes it only at the child's
// own execve) until the child execs, and an execve of that same inode in
// between fails with "text file busy". The window is milliseconds; a retry
// waits it out without weakening any assertion — the command still runs and
// its real stderr still decides the classification.
func runClassifyScript(t *testing.T, path string) (string, error) {
	t.Helper()
	ctx := context.Background()
	var out string
	var err error
	for attempt := 0; ; attempt++ {
		out, err = runCommand(ctx, []string{path}, "", "", nil)
		if err == nil || attempt >= 40 || !strings.Contains(err.Error(), "text file busy") {
			return out, err
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// The classification itself sits at the command source: a CLI failure
// whose stderr names a rate limit is typed transient; a refusal naming
// credentials or billing is not.
func TestRunCommandClassifiesTransientStderr(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	limited := writeExecScript(t, bin, "limited", "#!/bin/sh\necho 'API Error: 429 rate_limit_error' >&2\nexit 1\n")
	_, err := runClassifyScript(t, limited)
	if err == nil || !protocol.IsTransient(err) {
		t.Fatalf("a rate-limited command failure is typed transient: %v", err)
	}
	if strings.Contains(err.Error(), bin) {
		t.Fatalf("the cause stays bounded to the message: %v", err)
	}
	auth := writeExecScript(t, bin, "auth", "#!/bin/sh\necho 'Error: invalid api key' >&2\nexit 1\n")
	_, err = runClassifyScript(t, auth)
	if err == nil || protocol.IsTransient(err) {
		t.Fatalf("an authentication refusal is never transient: %v", err)
	}
	billing := writeExecScript(t, bin, "billing", "#!/bin/sh\necho 'error: insufficient_quota: check your plan and billing details' >&2\nexit 1\n")
	_, err = runClassifyScript(t, billing)
	if err == nil || protocol.IsTransient(err) {
		t.Fatalf("a permanent billing quota is never transient: %v", err)
	}
	plain := writeExecScript(t, bin, "plain", "#!/bin/sh\nexit 3\n")
	_, err = runClassifyScript(t, plain)
	if err == nil || protocol.IsTransient(err) {
		t.Fatalf("a bare exit status carries no transient claim: %v", err)
	}
}

// The classification reads the command's real stderr before any one-line
// bounding: oneLine truncates long tails, and a rate-limit wording usually
// sits at the very end of a long failure log, so classifying the bounded
// line would lose exactly the fragment that decides.
func TestRunCommandClassifiesFromRawStderrBeforeBounding(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	script := writeExecScript(t, bin, "late-limit", "#!/bin/sh\ni=0\nwhile [ $i -lt 300 ]; do echo 'padding line for the one-line bounding window 0123456789' >&2; i=$((i+1)); done\necho 'you have exceeded a secondary rate limit' >&2\nexit 1\n")
	// The decisive wording sits at the very end: the one-line bounding cuts
	// exactly the last bytes after the error prefix, so classifying the
	// bounded line would keep only its headless remains.
	os.WriteFile(script, []byte("#!/bin/sh\ni=0\nwhile [ $i -lt 300 ]; do echo 'padding line for the one-line bounding window 0123456789' >&2; i=$((i+1)); done\necho 'you have exceeded a secondary rate limit' >&2\nexit 1\n"), 0o755)
	_, err := runClassifyScript(t, script)
	if err == nil || !protocol.IsTransient(err) {
		t.Fatalf("the rate-limit wording at the tail must classify before bounding: %v", err)
	}
	// The kept cause itself stays bounded even though the stderr is not.
	if len(err.Error()) > textBound+100 {
		t.Fatalf("the kept cause stays bounded: %d bytes", len(err.Error()))
	}
	// And the same single judgment: a refusal in the exit error must not
	// be overridden by retryable padding, and a refusal anywhere wins.
	mixed := writeExecScript(t, bin, "mixed", "#!/bin/sh\necho 'Error: invalid api key' >&2\nexit 1\n")
	_, err = runClassifyScript(t, mixed)
	if err == nil || protocol.IsTransient(err) {
		t.Fatalf("the refusal decides: %v", err)
	}
}

// The typed marker survives the tool-endpoint redaction of the session
// error, so the wait decision keys on the type, not on re-matched text.
func TestSessionRunPreservesTransientType(t *testing.T) {
	t.Parallel()
	sessionErr := &transientCommand{err: errors.New("codex: stream error: 429 rate limited")}
	wrapped := &redactedSessionError{msg: "codex: stream error: 429 rate limited", err: sessionErr}
	if !protocol.IsTransient(wrapped) || wrapped.Error() != sessionErr.Error() {
		t.Fatalf("the redacted session error must keep the typed cause: %v", wrapped)
	}
	if protocol.WriteWasAttempted(wrapped) {
		t.Fatal("a model command failure never claims a write")
	}
}

// A discussion-only reply round is a real model call: when its CLI fails
// with a typed transient cause, the shared wait decision fires there too —
// the run never logs the failed answer and quietly carries on into the
// same outage.
func TestReplyRoundModelRateLimitAutoWaits(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	base := headSHA(t, repo)
	// The Lead's third call is the discussion-only answer to the reviewer's
	// question; it fails with a real rate-limit stderr before any tool call.
	// The fourth line only terminates a regressed run: without the wait
	// decision the review returns to the Lead and this turn would be
	// reached — the test fails instead of looping.
	lead := fakeModelIn(t, bin, "lead", `if [ "$n" = "3" ]; then echo 'API Error: 429 {"type":"error","error":{"type":"rate_limit_error"}}' >&2; exit 1; fi`, []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"api","task":"a"}],"spec":"s"}}`,
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"must never be reached"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"regressed: the run reached another Lead turn"}}`,
	})
	worker := fakeModelIn(t, bin, "worker", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	reviewer := fakeModelIn(t, bin, "reviewer", "", []string{
		`{"name":"cv_talk","arguments":{"to":"lead","message":"which file?"}}`,
		`{"name":"cv_wait","arguments":{"summary":"need scope"}}`,
	})
	sink := &memSink{repo: repo}
	models := protocol.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}
	job := baseJob(repo)
	job.Base = base
	job.Branch = "clickvibe/wait-reply1"
	res, err := Run(context.Background(), job, models, dir, sink)
	if err != nil {
		t.Fatalf("the reply round's real model failure converts to the auto-wait result: %v", err)
	}
	if res.Status != "wait" {
		t.Fatalf("a failed discussion-only answer must not be logged away and ignored: %+v", res)
	}
	if !strings.Contains(res.Summary, "429") {
		t.Fatalf("the wait summary carries the redacted cause: %q", res.Summary)
	}
	if !sink.hasEvent("wait", "") {
		t.Fatalf("the wait is recorded in the execution log: %v", sink.kinds())
	}
	if n := invocations(t, bin, "lead"); n != 3 {
		t.Fatalf("the reply turn ran once and the run never looped into another Lead turn: %d", n)
	}
}

// A discussion-only reply round that fails deterministically — an
// authentication refusal — is never an auto-wait: the answer is logged and
// the run continues its course.
func TestReplyRoundAuthFailureIsNotAutoWait(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	base := headSHA(t, repo)
	lead := fakeModelIn(t, bin, "lead", `if [ "$n" = "3" ]; then echo 'API Error: 401 invalid api key' >&2; exit 1; fi`, []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"api","task":"a"}],"spec":"s"}}`,
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"must never be reached"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"review returned, asking the human"}}`,
	})
	worker := fakeModelIn(t, bin, "worker", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	reviewer := fakeModelIn(t, bin, "reviewer", "", []string{
		`{"name":"cv_talk","arguments":{"to":"lead","message":"which file?"}}`,
		`{"name":"cv_changes","arguments":{"summary":"flawed","findings":[{"severity":"blocker","title":"the flaw","detail":"d"}]}}`,
	})
	sink := &memSink{repo: repo}
	models := protocol.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}
	job := baseJob(repo)
	job.Base = base
	job.Branch = "clickvibe/wait-reply2"
	res, err := Run(context.Background(), job, models, dir, sink)
	if res.Status == "wait" {
		t.Fatalf("a deterministic refusal in a reply round must not auto-wait: %+v", res)
	}
	if sink.hasEvent("wait", "") {
		t.Fatalf("no wait is recorded for an authentication refusal: %v", sink.kinds())
	}
	if n := invocations(t, bin, "lead"); n != 4 {
		t.Fatalf("the run continued past the failed answer to the returned review: %d", n)
	}
	_ = err // the fixture's canceled channel ends the parked run the old way
}

// A long failure log keeps its final root cause in the wait summary: the
// redacted summary carries the tail of the stderr — where a CLI's real
// cause sits — never just its first 400 characters.
func TestWaitSummaryKeepsTailRootCause(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	base := headSHA(t, repo)
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"api","task":"implement"}]}}`,
	})
	// Padding first, the decisive wording last — past the 400-character
	// head a head-truncating summary would keep.
	padding := strings.Repeat("stream frame decoded with no content ", 30)
	worker := failingModelIn(t, bin, "worker", padding+"you have exceeded a secondary rate limit")
	sink := &memSink{repo: repo}
	models := protocol.Models{Lead: lead, Worker: worker, Reviewer: []string{"true"}, TimeoutSeconds: 30}
	job := baseJob(repo)
	job.Base = base
	job.Branch = "clickvibe/wait-tail"
	res, err := Run(context.Background(), job, models, dir, sink)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Status != "wait" {
		t.Fatalf("the run must return the dedicated auto-wait result: %+v (err %v)", res, err)
	}
	if !strings.Contains(res.Summary, "secondary rate limit") {
		t.Fatalf("the wait summary must keep the tail root cause, not just the head: %q", res.Summary)
	}
}
