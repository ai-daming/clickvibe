package team

// F14: a nonzero-exit command whose post-exit drain is cut off must not
// silently lose the already-written output. Go's exec.ErrWaitDelay sentinel
// is only returned for a successful exit, so the failed-exit branch never
// names the interruption. Both shared-mechanism entries regress the
// discriminating pair:
//   - failed exit + interrupted drain: the interruption is detected and
//     named in the cause and gaps, the real exit code is kept, and the
//     already-written stderr is preserved;
//   - failed exit + complete drain (control): no false drain gap, the own
//     exit status is reported, and the full stderr is archived.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// clearSink drops the sink's recorded events so each phase of the paired
// regression asserts exactly one fresh evidence record.
func clearSink(s *memSink) {
	s.mu.Lock()
	s.events = nil
	s.mu.Unlock()
}

// The check entry: a failed command with an interrupted drain names the gap
// and keeps exit 7; a cleanly drained failed command reports no drain gap.
func TestCheckEvidenceFailedExitDrainInterruptNamedAndCleanHasNoFalseGap(t *testing.T) {
	t.Parallel()
	tm, sink, journal, repo := checkEvidenceFixture(t)
	base := headSHA(t, repo)
	cj := newBatchCountingJournal(journal)
	// A slow archive write blocks the stdout drain past the bound, forcing
	// the post-exit interruption on both runs.
	cj.delay = drainDelayPastWaitDelay
	cj.delayRel = "bodies/stdout.raw"
	cj.delayOnce = true
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Interrupted drain on a failed exit: the interruption must be named.
	out, err := tm.runCheckEvidence(ctx, []string{"sh", "-c", batchStreamScript(1200, 7)}, repo, cj, checkEvidenceIdent(30), checkEvidenceMeta(0, "review", base))
	if err == nil {
		t.Fatal("failed exit with interrupted drain must fail")
	}
	if !strings.Contains(err.Error(), checkDrainReason) {
		t.Fatalf("F14 regression: failed exit + interrupted drain was not named: %.300q", tailCut(err.Error(), 300))
	}
	js, _ := checkEvidenceSummary(t, sink)
	if js.Outcome != CheckFailed {
		t.Fatalf("interrupted drain outcome must not be success: %+v", js)
	}
	requireGapText(t, js.Gaps, checkDrainReason)
	report := checkEvidenceReport(t, checkEvidenceBody(t, tm, js, "bodies/report.json"))
	if report.ExitCode == nil || *report.ExitCode != 7 || report.Signal != "" {
		t.Fatalf("interrupted drain must keep the real exit code 7: %+v", report)
	}
	if !strings.Contains(report.Cause, checkDrainReason) {
		t.Fatalf("report cause lost the drain reason: %q", report.Cause)
	}
	stderr := string(checkEvidenceBody(t, tm, js, "bodies/stderr.raw"))
	for _, marker := range []string{"ERR-HEAD", "ERR-TAIL-MARKER"} {
		if !strings.Contains(stderr, marker) {
			t.Fatalf("already-written stderr lost %q under interrupted drain: %d bytes", marker, len(stderr))
		}
	}
	requireRunsOnce(t, filepath.Join(repo, ".batch-runs"))
	if got := string(checkEvidenceBody(t, tm, js, "bodies/stdout.raw")); got != out {
		t.Fatalf("interrupted drain archived stdout differs from returned stdout: %d/%d", len(got), len(out))
	}

	// Control: the same failed command draining to completion reports its
	// own exit status with no false drain gap.
	clearSink(sink)
	if err := os.Remove(filepath.Join(repo, ".batch-runs")); err != nil {
		t.Fatalf("reset run counter: %v", err)
	}
	out2, err := tm.runCheckEvidence(ctx, []string{"sh", "-c", batchStreamScript(1200, 7)}, repo, cj, checkEvidenceIdent(31), checkEvidenceMeta(0, "review", base))
	if err == nil {
		t.Fatal("clean exit-7 must fail")
	}
	if strings.Contains(err.Error(), checkDrainReason) {
		t.Fatalf("complete drain must not name an interruption: %.300q", tailCut(err.Error(), 300))
	}
	js, _ = checkEvidenceSummary(t, sink)
	if js.Outcome != CheckFailed || len(js.Gaps) != 0 {
		t.Fatalf("clean failed exit must have no gaps: %+v", js)
	}
	if !strings.Contains(js.Cause, "exit 7") {
		t.Fatalf("clean failed exit cause must name exit 7: %q", js.Cause)
	}
	report = checkEvidenceReport(t, checkEvidenceBody(t, tm, js, "bodies/report.json"))
	if report.ExitCode == nil || *report.ExitCode != 7 || len(report.Gaps) != 0 {
		t.Fatalf("clean failed exit report wrong: %+v", report)
	}
	stderr = string(checkEvidenceBody(t, tm, js, "bodies/stderr.raw"))
	for _, marker := range []string{"ERR-HEAD", "ERR-MID-MARKER", "ERR-TAIL-MARKER"} {
		if !strings.Contains(stderr, marker) {
			t.Fatalf("clean drain stderr lost %q: %d bytes", marker, len(stderr))
		}
	}
	if got := string(checkEvidenceBody(t, tm, js, "bodies/stdout.raw")); got != out2 {
		t.Fatalf("archived stdout differs from returned stdout: %d/%d", len(got), len(out2))
	}
	requireRunsOnce(t, filepath.Join(repo, ".batch-runs"))
}

// The cv_exec entry: the same discriminating pair through the member tool.
func TestExecEvidenceFailedExitDrainInterruptNamedAndCleanHasNoFalseGap(t *testing.T) {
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

	reply := sess.call("x1", "cv_exec", json.RawMessage(fmt.Sprintf(`{"command":%q}`, batchStreamScript(1200, 7))))
	if !reply.IsError {
		t.Fatal("failed exit with interrupted drain must not report tool success")
	}
	text := fmt.Sprint(reply.Content[0]["text"])
	if !strings.Contains(text, checkDrainReason) {
		t.Fatalf("F14 regression: cv_exec reply lost the drain reason on a failed exit: %.500s", text)
	}
	tools := evidenceSummaries(t, sink, EvidenceTool)
	if len(tools) != 1 || tools[0].Outcome != "error" {
		t.Fatalf("cv_exec drain record wrong: %+v", tools)
	}
	requireGapText(t, tools[0].Gaps, checkDrainReason)
	report := checkEvidenceReport(t, []byte(summaryBody(t, tm, tools[0], "bodies/report.json")))
	if report.ExitCode == nil || *report.ExitCode != 7 || report.Signal != "" {
		t.Fatalf("cv_exec interrupted drain must keep the real exit code 7: %+v", report)
	}
	requireRunsOnce(t, filepath.Join(repo, ".batch-runs"))

	clearSink(sink)
	if err := os.Remove(filepath.Join(repo, ".batch-runs")); err != nil {
		t.Fatalf("reset run counter: %v", err)
	}
	reply = sess.call("x2", "cv_exec", json.RawMessage(fmt.Sprintf(`{"command":%q}`, batchStreamScript(1200, 7))))
	if !reply.IsError {
		t.Fatal("a nonzero exit must stay a failed tool call")
	}
	text = fmt.Sprint(reply.Content[0]["text"])
	if strings.Contains(text, checkDrainReason) {
		t.Fatalf("cv_exec complete drain must not name an interruption: %.500s", text)
	}
	tools = evidenceSummaries(t, sink, EvidenceTool)
	if len(tools) != 1 || tools[0].Outcome != "error" {
		t.Fatalf("cv_exec clean exit-7 record wrong: %+v", tools)
	}
	report = checkEvidenceReport(t, []byte(summaryBody(t, tm, tools[0], "bodies/report.json")))
	if report.ExitCode == nil || *report.ExitCode != 7 || len(report.Gaps) != 0 {
		t.Fatalf("cv_exec clean failed exit must have no drain gap: %+v", report)
	}
	stderr := string(summaryBody(t, tm, tools[0], "bodies/stderr.raw"))
	for _, marker := range []string{"ERR-HEAD", "ERR-MID-MARKER", "ERR-TAIL-MARKER"} {
		if !strings.Contains(stderr, marker) {
			t.Fatalf("cv_exec clean drain stderr lost %q: %d bytes", marker, len(stderr))
		}
	}
	requireRunsOnce(t, filepath.Join(repo, ".batch-runs"))
}
