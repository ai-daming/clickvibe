package team

// #642 round-11 regression: the shared streaming tap batches redacted bytes
// per stream instead of turning every redactor emission into one spool file
// open/append, and a failed capture or interrupted post-exit drain stays a
// readable named gap without conflating the process exit status. These tests
// drive both formal project checks and cv_exec with a controllable slow
// archive and large dual streams.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type batchCountingJournal struct {
	*durableJournal
	delay     time.Duration
	delayRel  string
	delayOnce bool
	failRel   string
	failErr   error

	mu        sync.Mutex
	calls     map[string]int
	fragBytes map[string]int64
	maxChunk  map[string]int
	delayed   map[string]bool
}

func newBatchCountingJournal(j *durableJournal) *batchCountingJournal {
	return &batchCountingJournal{
		durableJournal: j,
		calls:          map[string]int{},
		fragBytes:      map[string]int64{},
		maxChunk:       map[string]int{},
		delayed:        map[string]bool{},
	}
}

func (j *batchCountingJournal) EvidenceFragment(id EvidenceIdent, rel string, p []byte) error {
	j.mu.Lock()
	j.calls[rel]++
	j.fragBytes[rel] += int64(len(p))
	if len(p) > j.maxChunk[rel] {
		j.maxChunk[rel] = len(p)
	}
	delay := j.delay
	if j.delayRel != "" && rel != j.delayRel {
		delay = 0
	}
	if delay > 0 && j.delayOnce {
		if j.delayed[rel] {
			delay = 0
		} else {
			j.delayed[rel] = true
		}
	}
	fail := j.failRel != "" && rel == j.failRel
	failErr := j.failErr
	j.mu.Unlock()
	if delay > 0 {
		time.Sleep(delay)
	}
	if fail {
		return failErr
	}
	return j.durableJournal.EvidenceFragment(id, rel, p)
}

func (j *batchCountingJournal) snapshot(rel string) (calls int, bytes int64, maxChunk int) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.calls[rel], j.fragBytes[rel], j.maxChunk[rel]
}

// drainDelayPastWaitDelay keeps the post-exit drain blocked past the command's
// 2s WaitDelay with margin for the remaining output writes before exit, so
// the drain interruption is forced deterministically without a longer wait.
const drainDelayPastWaitDelay = 2500 * time.Millisecond

// batchStreamScript prints head/middle/tail markers on both streams with
// enough volume to cross the spool batch threshold several times.
func batchStreamScript(lines, exitCode int) string {
	half := lines / 2
	return fmt.Sprintf(`echo run >> .batch-runs
printf 'OUT-HEAD\n'
i=0
while [ $i -lt %d ]; do printf 'stdout filler %%04d: 0123456789abcdefghijklmnopqrstuvwxyz0123456789\n' "$i"; i=$((i+1)); done
printf 'OUT-MID-MARKER\n'
while [ $i -lt %d ]; do printf 'stdout filler %%04d: 0123456789abcdefghijklmnopqrstuvwxyz0123456789\n' "$i"; i=$((i+1)); done
printf 'OUT-TAIL-MARKER\n'
printf 'ERR-HEAD\n' >&2
j=0
while [ $j -lt %d ]; do printf 'stderr filler %%04d: 0123456789abcdefghijklmnopqrstuvwxyz0123456789\n' "$j" >&2; j=$((j+1)); done
printf 'ERR-MID-MARKER\n' >&2
while [ $j -lt %d ]; do printf 'stderr filler %%04d: 0123456789abcdefghijklmnopqrstuvwxyz0123456789\n' "$j" >&2; j=$((j+1)); done
printf 'ERR-TAIL-MARKER\n' >&2
exit %d`, half, lines, half, lines, exitCode)
}

// drainInterruptScript writes enough stdout to reach the batch threshold and
// enough stderr to fill the bounded diagnostic tail, then exits 0 so only
// the post-exit drain interruption can make the command return an error.
func drainInterruptScript() string {
	return `echo run >> .drain-runs
i=0
while [ $i -lt 1300 ]; do printf 'drain stdout filler %04d: 0123456789abcdefghijklmnopqrstuvwxyz0123456789\n' "$i"; i=$((i+1)); done
printf 'OUT-TAIL\n'
j=0
while [ $j -lt 400 ]; do printf 'drain stderr filler %04d: 0123456789abcdefghijklmnopqrstuvwxyz0123456789\n' "$j" >&2; j=$((j+1)); done
printf 'ERR-TAIL\n' >&2
exit 0`
}

func requireRunsOnce(t *testing.T, path string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("run counter missing: %v", err)
	}
	if n := strings.Count(string(b), "run\n"); n != 1 {
		t.Fatalf("command must run exactly once, got %d: %q", n, b)
	}
}

func requireGapText(t *testing.T, gaps []string, want ...string) {
	t.Helper()
	joined := strings.Join(gaps, "; ")
	for _, w := range want {
		if !strings.Contains(joined, w) {
			t.Fatalf("gap missing %q: %v", w, gaps)
		}
	}
}

// The check entry keeps its complete returned stdout and observed exit code
// under a slow archive and large dual streams; the batched tap turns the
// output into a bounded number of spool fragments instead of one per byte.
func TestCheckEvidenceSlowArchiveKeepsCompleteReturnAndExit(t *testing.T) {
	t.Parallel()
	tm, sink, journal, repo := checkEvidenceFixture(t)
	base := headSHA(t, repo)
	cj := newBatchCountingJournal(journal)
	// Per-byte emission at 2ms per fragment would need minutes here and trip
	// the inherited 2s WaitDelay; a batched stream needs a handful of calls.
	cj.delay = 2 * time.Millisecond
	ident := checkEvidenceIdent(21)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	start := time.Now()
	out, err := tm.runCheckEvidence(ctx, []string{"sh", "-c", batchStreamScript(1200, 7)}, repo, cj, ident, checkEvidenceMeta(0, "review", base))
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("nonzero check must still fail")
	}
	if !strings.Contains(err.Error(), "ERR-TAIL-MARKER") {
		t.Fatalf("failure tail lost under slow archive: %v", err)
	}
	if !strings.Contains(out, "OUT-HEAD") || !strings.Contains(out, "OUT-MID-MARKER") || !strings.HasSuffix(out, "OUT-TAIL-MARKER\n") {
		t.Fatalf("returned stdout incomplete under slow archive: %d bytes", len(out))
	}
	if elapsed > 5*time.Second {
		t.Fatalf("slow archive made the check observe wall-clock amplification: %v", elapsed)
	}
	js, _ := checkEvidenceSummary(t, sink)
	if js.Outcome != CheckFailed || len(js.Gaps) != 0 {
		t.Fatalf("check summary wrong under slow archive: %+v", js)
	}
	if !strings.Contains(js.Cause, "exit 7") || !strings.Contains(js.Cause, "ERR-TAIL-MARKER") {
		t.Fatalf("check cause lost exit fact or tail: %q", js.Cause)
	}
	if got := string(checkEvidenceBody(t, tm, js, "bodies/stdout.raw")); got != out {
		t.Fatalf("archived stdout differs from returned stdout: %d/%d", len(got), len(out))
	}
	stderr := string(checkEvidenceBody(t, tm, js, "bodies/stderr.raw"))
	for _, marker := range []string{"ERR-HEAD", "ERR-MID-MARKER", "ERR-TAIL-MARKER"} {
		if !strings.Contains(stderr, marker) {
			t.Fatalf("archived stderr lost %q: %d bytes", marker, len(stderr))
		}
	}
	report := checkEvidenceReport(t, checkEvidenceBody(t, tm, js, "bodies/report.json"))
	if report.Status != "complete" || report.Outcome != CheckFailed || report.Started == nil || !*report.Started {
		t.Fatalf("check report wrong under slow archive: %+v", report)
	}
	if report.ExitCode == nil || *report.ExitCode != 7 || report.Signal != "" || len(report.Gaps) != 0 {
		t.Fatalf("check exit facts wrong under slow archive: %+v", report)
	}
	if report.StdoutBytes != int64(len(out)) || report.StderrBytes != int64(len(stderr)) {
		t.Fatalf("check byte counts wrong: stdout=%d/%d stderr=%d/%d", report.StdoutBytes, len(out), report.StderrBytes, len(stderr))
	}
	outCalls, outBytes, outMax := cj.snapshot("bodies/stdout.raw")
	errCalls, errBytes, errMax := cj.snapshot("bodies/stderr.raw")
	if outCalls == 0 || errCalls == 0 {
		t.Fatalf("streams were not spooled: stdout=%d stderr=%d", outCalls, errCalls)
	}
	if outCalls > 200 || errCalls > 200 {
		t.Fatalf("fragment amplification returned: stdoutCalls=%d/%d bytes stderrCalls=%d/%d bytes", outCalls, outBytes, errCalls, errBytes)
	}
	if outBytes < int64(len(out)) || errBytes < int64(len(stderr)) {
		t.Fatalf("fragment bytes below stream length: stdout=%d/%d stderr=%d/%d", outBytes, len(out), errBytes, len(stderr))
	}
	requireRunsOnce(t, filepath.Join(repo, ".batch-runs"))
	t.Logf("check slow archive: elapsed=%v outcome=%s exit=7 stdoutBytes=%d stderrBytes=%d stdoutFrags=%d/%d max=%d stderrFrags=%d/%d max=%d gaps=%v",
		elapsed, js.Outcome, len(out), len(stderr), outCalls, outBytes, outMax, errCalls, errBytes, errMax, js.Gaps)
}

// The formal checks entry (t.checks) uses the same shared tap: a slow archive
// and large dual streams still pass with complete archived output and exit 0.
func TestCheckEvidenceFormalSlowArchiveKeepsCompleteOutputAndExit(t *testing.T) {
	t.Parallel()
	tm, sink, journal, repo := checkEvidenceFixture(t)
	base := headSHA(t, repo)
	tm.base = base
	cj := newBatchCountingJournal(journal)
	cj.delay = 2 * time.Millisecond
	tm.launch = cj
	tm.job.Project.Checks = [][]string{{"sh", "-c", batchStreamScript(1200, 0)}}

	start := time.Now()
	if err := tm.checks(context.Background(), repo, "review"); err != nil {
		t.Fatalf("formal check failed under slow archive: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed > 5*time.Second {
		t.Fatalf("formal check observed wall-clock amplification: %v", elapsed)
	}
	js, _ := checkEvidenceSummary(t, sink)
	if js.Kind != EvidenceCheck || js.Member != "@checks" || js.Outcome != CheckPassed || js.Cause != "" || len(js.Gaps) != 0 {
		t.Fatalf("formal check summary wrong: %+v", js)
	}
	out := string(checkEvidenceBody(t, tm, js, "bodies/stdout.raw"))
	stderr := string(checkEvidenceBody(t, tm, js, "bodies/stderr.raw"))
	for _, marker := range []string{"OUT-HEAD", "OUT-MID-MARKER", "OUT-TAIL-MARKER"} {
		if !strings.Contains(out, marker) {
			t.Fatalf("formal check stdout lost %q: %d bytes", marker, len(out))
		}
	}
	for _, marker := range []string{"ERR-HEAD", "ERR-MID-MARKER", "ERR-TAIL-MARKER"} {
		if !strings.Contains(stderr, marker) {
			t.Fatalf("formal check stderr lost %q: %d bytes", marker, len(stderr))
		}
	}
	report := checkEvidenceReport(t, checkEvidenceBody(t, tm, js, "bodies/report.json"))
	if report.Status != "complete" || report.Outcome != CheckPassed || report.Started == nil || !*report.Started {
		t.Fatalf("formal check report wrong: %+v", report)
	}
	if report.ExitCode == nil || *report.ExitCode != 0 || report.Signal != "" || len(report.Gaps) != 0 {
		t.Fatalf("formal check exit facts wrong: %+v", report)
	}
	if report.StdoutBytes != int64(len(out)) || report.StderrBytes != int64(len(stderr)) {
		t.Fatalf("formal check byte counts wrong: stdout=%d/%d stderr=%d/%d", report.StdoutBytes, len(out), report.StderrBytes, len(stderr))
	}
	outCalls, outBytes, outMax := cj.snapshot("bodies/stdout.raw")
	errCalls, errBytes, errMax := cj.snapshot("bodies/stderr.raw")
	if outCalls == 0 || errCalls == 0 || outCalls > 200 || errCalls > 200 {
		t.Fatalf("formal check fragment amplification: stdout=%d/%d stderr=%d/%d", outCalls, outBytes, errCalls, errBytes)
	}
	requireRunsOnce(t, filepath.Join(repo, ".batch-runs"))
	t.Logf("formal check slow archive: elapsed=%v outcome=%s exit=0 stdoutBytes=%d stderrBytes=%d stdoutFrags=%d/%d max=%d stderrFrags=%d/%d max=%d",
		elapsed, js.Outcome, len(out), len(stderr), outCalls, outBytes, outMax, errCalls, errBytes, errMax)
}

// cv_exec shares the tap through runExecEvidence: a slow archive with large
// dual output must not flip a successful command or truncate its returned
// tail, and the archived report keeps the observed exit 0.
func TestExecEvidenceSlowArchiveKeepsCompleteOutputAndExit(t *testing.T) {
	t.Parallel()
	tm, sink, journal, repo := checkEvidenceFixture(t)
	headSHA(t, repo)
	tm.wake = make(chan struct{}, 1)
	tm.models.ShellFallback = []string{"bash"}
	me := &member{id: "api", role: "worker", wt: repo, argv: []string{"bash"}}
	tm.members["api"] = me
	cj := newBatchCountingJournal(journal)
	cj.delay = 2 * time.Millisecond
	tm.launch = cj
	sess := newSession(context.Background(), tm, me, false)

	start := time.Now()
	reply := sess.call("x1", "cv_exec", json.RawMessage(fmt.Sprintf(`{"command":%q}`, batchStreamScript(1200, 0))))
	elapsed := time.Since(start)
	if reply.IsError {
		t.Fatalf("cv_exec failed under slow archive: %s", reply.Content[0]["text"])
	}
	if elapsed > 5*time.Second {
		t.Fatalf("cv_exec observed wall-clock amplification: %v", elapsed)
	}
	tools := evidenceSummaries(t, sink, EvidenceTool)
	if len(tools) != 1 || tools[0].Outcome != "ok" || len(tools[0].Gaps) != 0 {
		t.Fatalf("cv_exec summary wrong under slow archive: %+v", tools)
	}
	out := summaryBody(t, tm, tools[0], "bodies/stdout.raw")
	stderr := summaryBody(t, tm, tools[0], "bodies/stderr.raw")
	for _, marker := range []string{"OUT-HEAD", "OUT-MID-MARKER", "OUT-TAIL-MARKER"} {
		if !strings.Contains(out, marker) {
			t.Fatalf("cv_exec stdout lost %q: %d bytes", marker, len(out))
		}
	}
	for _, marker := range []string{"ERR-HEAD", "ERR-MID-MARKER", "ERR-TAIL-MARKER"} {
		if !strings.Contains(stderr, marker) {
			t.Fatalf("cv_exec stderr lost %q: %d bytes", marker, len(stderr))
		}
	}
	report := checkEvidenceReport(t, []byte(summaryBody(t, tm, tools[0], "bodies/report.json")))
	if report.Status != "complete" || report.Outcome != CheckPassed || report.Started == nil || !*report.Started {
		t.Fatalf("cv_exec report wrong under slow archive: %+v", report)
	}
	if report.ExitCode == nil || *report.ExitCode != 0 || report.Signal != "" || len(report.Gaps) != 0 {
		t.Fatalf("cv_exec exit facts wrong under slow archive: %+v", report)
	}
	if report.StdoutBytes != int64(len(out)) || report.StderrBytes != int64(len(stderr)) {
		t.Fatalf("cv_exec byte counts wrong: stdout=%d/%d stderr=%d/%d", report.StdoutBytes, len(out), report.StderrBytes, len(stderr))
	}
	outCalls, outBytes, outMax := cj.snapshot("bodies/stdout.raw")
	errCalls, errBytes, errMax := cj.snapshot("bodies/stderr.raw")
	if outCalls == 0 || errCalls == 0 || outCalls > 200 || errCalls > 200 {
		t.Fatalf("cv_exec fragment amplification: stdout=%d/%d stderr=%d/%d", outCalls, outBytes, errCalls, errBytes)
	}
	requireRunsOnce(t, filepath.Join(repo, ".batch-runs"))
	t.Logf("cv_exec slow archive: elapsed=%v outcome=%s exit=0 stdoutBytes=%d stderrBytes=%d stdoutFrags=%d/%d max=%d stderrFrags=%d/%d max=%d",
		elapsed, tools[0].Outcome, len(out), len(stderr), outCalls, outBytes, outMax, errCalls, errBytes, errMax)
}

// An interrupted post-exit drain is a named gap with a readable WaitDelay
// cause; the process exit status stays exit 0 and the command is not re-run.
func TestCheckEvidenceDrainInterruptKeepsReadableCauseAndExitStatus(t *testing.T) {
	t.Parallel()
	tm, sink, journal, repo := checkEvidenceFixture(t)
	base := headSHA(t, repo)
	cj := newBatchCountingJournal(journal)
	cj.delay = drainDelayPastWaitDelay
	cj.delayRel = "bodies/stdout.raw"
	cj.delayOnce = true
	ident := checkEvidenceIdent(22)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	start := time.Now()
	out, err := tm.runCheckEvidence(ctx, []string{"sh", "-c", drainInterruptScript()}, repo, cj, ident, checkEvidenceMeta(0, "review", base))
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("interrupted drain must not report success")
	}
	if !strings.Contains(err.Error(), checkDrainReason) || !strings.Contains(err.Error(), "WaitDelay") {
		t.Fatalf("returned error lost the readable drain cause: %v", err)
	}
	js, _ := checkEvidenceSummary(t, sink)
	if js.Outcome != CheckFailed {
		t.Fatalf("drain interruption outcome must not be success: %+v", js)
	}
	if !strings.Contains(js.Cause, checkDrainReason) || !strings.Contains(js.Cause, "exit 0") {
		t.Fatalf("summary cause must name the drain interruption and exit 0: %q", js.Cause)
	}
	requireGapText(t, js.Gaps, checkDrainReason, "WaitDelay")
	report := checkEvidenceReport(t, checkEvidenceBody(t, tm, js, "bodies/report.json"))
	if report.Status != "complete" || report.Outcome != CheckFailed || report.Started == nil || !*report.Started {
		t.Fatalf("drain report wrong: %+v", report)
	}
	if report.ExitCode == nil || *report.ExitCode != 0 || report.Signal != "" || report.SignalNumber != nil {
		t.Fatalf("drain interruption must keep the process exit status 0: %+v", report)
	}
	if !strings.Contains(report.Cause, checkDrainReason) || !strings.Contains(report.Cause, "exit 0") {
		t.Fatalf("report cause lost the drain reason or exit fact: %q", report.Cause)
	}
	requireGapText(t, report.Gaps, checkDrainReason, "WaitDelay")
	if got := string(checkEvidenceBody(t, tm, js, "bodies/stdout.raw")); got != out {
		t.Fatalf("archived stdout differs from returned stdout: %d/%d", len(got), len(out))
	}
	requireRunsOnce(t, filepath.Join(repo, ".drain-runs"))
	outCalls, outBytes, _ := cj.snapshot("bodies/stdout.raw")
	errCalls, errBytes, _ := cj.snapshot("bodies/stderr.raw")
	t.Logf("check drain interrupt: elapsed=%v outcome=%s exit=0 returnedOut=%d summaryCause=%q gaps=%v stdoutFrags=%d/%d stderrFrags=%d/%d",
		elapsed, js.Outcome, len(out), js.Cause, js.Gaps, outCalls, outBytes, errCalls, errBytes)
}

// The same interrupted drain through cv_exec keeps the process exit status,
// returns the drain reason, and propagates its named gap into the tool record.
func TestExecEvidenceDrainInterruptKeepsReadableCauseAndExitStatus(t *testing.T) {
	t.Parallel()
	tm, sink, journal, repo := checkEvidenceFixture(t)
	headSHA(t, repo)
	tm.wake = make(chan struct{}, 1)
	tm.models.ShellFallback = []string{"bash"}
	me := &member{id: "api", role: "worker", wt: repo, argv: []string{"bash"}}
	tm.members["api"] = me
	cj := newBatchCountingJournal(journal)
	cj.delay = drainDelayPastWaitDelay
	cj.delayRel = "bodies/stdout.raw"
	cj.delayOnce = true
	tm.launch = cj
	sess := newSession(context.Background(), tm, me, false)

	start := time.Now()
	reply := sess.call("x1", "cv_exec", json.RawMessage(fmt.Sprintf(`{"command":%q}`, drainInterruptScript())))
	elapsed := time.Since(start)
	if !reply.IsError {
		t.Fatal("interrupted drain must not report tool success")
	}
	text := fmt.Sprint(reply.Content[0]["text"])
	if !strings.Contains(text, checkDrainReason) || !strings.Contains(text, "WaitDelay") {
		t.Fatalf("cv_exec reply lost the readable drain cause: %.500s", text)
	}
	tools := evidenceSummaries(t, sink, EvidenceTool)
	if len(tools) != 1 || tools[0].Outcome != "error" {
		t.Fatalf("cv_exec drain record wrong: %+v", tools)
	}
	if !strings.Contains(tools[0].Cause, checkDrainReason) {
		t.Fatalf("cv_exec summary cause lost the drain reason: %q", tools[0].Cause)
	}
	requireGapText(t, tools[0].Gaps, checkDrainReason, "WaitDelay")
	report := checkEvidenceReport(t, []byte(summaryBody(t, tm, tools[0], "bodies/report.json")))
	if report.Status != "complete" || report.Outcome != CheckFailed || report.Started == nil || !*report.Started {
		t.Fatalf("cv_exec drain report wrong: %+v", report)
	}
	if report.ExitCode == nil || *report.ExitCode != 0 || report.Signal != "" || report.SignalNumber != nil {
		t.Fatalf("cv_exec drain must keep exit status 0: %+v", report)
	}
	if !strings.Contains(report.Cause, checkDrainReason) || !strings.Contains(report.Cause, "exit 0") {
		t.Fatalf("cv_exec report cause lost drain reason or exit fact: %q", report.Cause)
	}
	requireGapText(t, report.Gaps, checkDrainReason, "WaitDelay")
	requireRunsOnce(t, filepath.Join(repo, ".drain-runs"))
	outCalls, outBytes, _ := cj.snapshot("bodies/stdout.raw")
	errCalls, errBytes, _ := cj.snapshot("bodies/stderr.raw")
	t.Logf("cv_exec drain interrupt: elapsed=%v outcome=%s exit=0 summaryCause=%q gaps=%v stdoutFrags=%d/%d stderrFrags=%d/%d",
		elapsed, tools[0].Outcome, tools[0].Cause, tools[0].Gaps, outCalls, outBytes, errCalls, errBytes)
}

// A failed live fragment is fail-open and its readable, redacted reason is a
// real gap on both the cv_exec summary record and the structured report; the
// final stdout body still holds the complete stream.
func TestExecEvidenceFragmentFailureGapReachesRecord(t *testing.T) {
	t.Parallel()
	tm, sink, journal, repo := checkEvidenceFixture(t)
	headSHA(t, repo)
	tm.wake = make(chan struct{}, 1)
	tm.models.ShellFallback = []string{"bash"}
	me := &member{id: "api", role: "worker", wt: repo, argv: []string{"bash"}}
	tm.members["api"] = me
	cj := newBatchCountingJournal(journal)
	cj.failRel = "bodies/stdout.raw"
	cj.failErr = fmt.Errorf("write %s: disk full", filepath.Join(tm.dir, "journal", "evd-tool", "bodies", "stdout.raw"))
	tm.launch = cj
	sess := newSession(context.Background(), tm, me, false)

	reply := sess.call("x1", "cv_exec", json.RawMessage(`{"command":"printf 'OUT-KEEP\\n'; printf 'ERR-KEEP\\n' >&2; exit 0"}`))
	if reply.IsError {
		t.Fatalf("capture failure changed the command result: %s", reply.Content[0]["text"])
	}
	tools := evidenceSummaries(t, sink, EvidenceTool)
	if len(tools) != 1 || tools[0].Outcome != "ok" {
		t.Fatalf("cv_exec fragment failure record wrong: %+v", tools)
	}
	requireGapText(t, tools[0].Gaps, "capture bodies/stdout.raw", "disk full", "[claim]")
	if strings.Contains(strings.Join(tools[0].Gaps, "; "), tm.dir) {
		t.Fatalf("gap leaked the raw claim path: %v", tools[0].Gaps)
	}
	if got := summaryBody(t, tm, tools[0], "bodies/stdout.raw"); got != "OUT-KEEP\n" {
		t.Fatalf("final stdout body must still be complete: %q", got)
	}
	report := checkEvidenceReport(t, []byte(summaryBody(t, tm, tools[0], "bodies/report.json")))
	if report.Outcome != CheckPassed || len(report.Gaps) == 0 {
		t.Fatalf("report must carry the same named gap: %+v", report)
	}
	requireGapText(t, report.Gaps, "capture bodies/stdout.raw", "disk full", "[claim]")
	calls, _, _ := cj.snapshot("bodies/stdout.raw")
	t.Logf("cv_exec fragment failure: outcome=%s gaps=%v calls=%d", tools[0].Outcome, tools[0].Gaps, calls)
}

// Batched output is not deferred until exit: once a stream crosses the batch
// threshold the spool holds the live bytes while the check is still running.
func TestCheckEvidenceLargeOutputSpoolsLiveBeforeExit(t *testing.T) {
	t.Parallel()
	tm, _, journal, repo := checkEvidenceFixture(t)
	base := headSHA(t, repo)
	ident := checkEvidenceIdent(23)
	script := `i=0
while [ $i -lt 900 ]; do printf 'live large filler %04d: 0123456789abcdefghijklmnopqrstuvwxyz0123456789\n' "$i"; i=$((i+1)); done
: > large-ready
sleep 30`
	// Cancel explicitly after the live spool evidence has been observed,
	// not on a fixed short timeout: under full-suite load the fixed window
	// could expire before the command reached its ready point (same root
	// cause as the cv_exec live-spool regression below).
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan checkRunResult, 1)
	go func() {
		out, err := tm.runCheckEvidence(ctx, []string{"sh", "-c", script}, repo, journal, ident, checkEvidenceMeta(0, "review", base))
		done <- checkRunResult{out, err}
	}()
	readyDeadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(repo, "large-ready")); err == nil {
			break
		}
		if time.Now().After(readyDeadline) {
			t.Fatal("check never reached the live ready point")
		}
		time.Sleep(10 * time.Millisecond)
	}
	spool := journal.EvidenceDir(ident)
	liveDeadline := time.Now().Add(2 * time.Second)
	liveBytes := 0
	for {
		raw, _ := os.ReadFile(filepath.Join(spool, "bodies", "stdout.raw"))
		liveBytes = len(raw)
		if liveBytes >= 60000 {
			break
		}
		if time.Now().After(liveDeadline) {
			t.Fatalf("large output was not spooled while the check was still running: %d bytes", liveBytes)
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case res := <-done:
		if res.err == nil {
			t.Fatal("cancelled check must fail")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled check did not return promptly")
	}
	t.Logf("check live large output: spooled=%d bytes before exit", liveBytes)
}

// Short cv_exec output becomes recoverable while the command is still
// running, before the bounded-delay batch timer would defer it to exit.
func TestExecEvidenceLiveSpoolVisibleWhileRunning(t *testing.T) {
	t.Parallel()
	tm, _, journal, repo := checkEvidenceFixture(t)
	headSHA(t, repo)
	tm.wake = make(chan struct{}, 1)
	tm.models.ShellFallback = []string{"bash"}
	me := &member{id: "api", role: "worker", wt: repo, argv: []string{"bash"}}
	tm.members["api"] = me
	tm.launch = journal
	// Cancel explicitly after the live spool evidence has been observed,
	// not on a fixed short timeout: under full-suite load the fixed window
	// could expire before the command reached its ready point, making the
	// ready/spool observation a race with the cancellation instead of a
	// synchronized sequence (ready -> live fragments -> cancel -> failure).
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sess := newSession(ctx, tm, me, false)
	script := `echo run >> .live-runs
printf 'LIVE-OUT\n'
printf 'LIVE-ERR\n' >&2
: > live-ready
sleep 30`
	type liveResult struct {
		isErr bool
		text  string
	}
	done := make(chan liveResult, 1)
	go func() {
		reply := sess.call("x1", "cv_exec", json.RawMessage(fmt.Sprintf(`{"command":%q}`, script)))
		done <- liveResult{reply.IsError, fmt.Sprint(reply.Content[0]["text"])}
	}()
	readyDeadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(repo, "live-ready")); err == nil {
			break
		}
		if time.Now().After(readyDeadline) {
			t.Fatal("cv_exec never reached the live ready point")
		}
		time.Sleep(10 * time.Millisecond)
	}
	spool := journal.EvidenceDir(EvidenceIdent{Kind: EvidenceTool, Member: "api", Seq: 1})
	liveDeadline := time.Now().Add(2 * time.Second)
	for {
		outRaw, _ := os.ReadFile(filepath.Join(spool, "bodies", "stdout.raw"))
		errRaw, _ := os.ReadFile(filepath.Join(spool, "bodies", "stderr.raw"))
		if strings.Contains(string(outRaw), "LIVE-OUT") && strings.Contains(string(errRaw), "LIVE-ERR") {
			break
		}
		if time.Now().After(liveDeadline) {
			t.Fatalf("cv_exec live fragments not spooled while running: stdout=%q stderr=%q", outRaw, errRaw)
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case res := <-done:
		if !res.isErr {
			t.Fatal("cancelled cv_exec must fail")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled cv_exec did not return promptly")
	}
	requireRunsOnce(t, filepath.Join(repo, ".live-runs"))
	t.Logf("cv_exec live short output: spooled while running")
}
