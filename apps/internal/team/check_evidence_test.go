package team

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// checkEvidenceFixture builds one claim directory holding a real git
// checkout, a sink and the production durable evidence journal.
func checkEvidenceFixture(t *testing.T) (*team, *memSink, *durableJournal, string) {
	t.Helper()
	root := t.TempDir()
	repo := initRepoIn(t, root)
	sink := &memSink{repo: repo}
	tm := &team{
		dir: root, repo: repo, sink: sink, session: "sess-check",
		members: map[string]*member{"@checks": {id: "@checks", role: "system"}},
		inbox:   map[string][]msg{},
	}
	sink.artifactRoot = t.TempDir()
	tm.job.Project.Base = "main"
	tm.models = protocol.Models{TimeoutSeconds: 30}
	return tm, sink, &durableJournal{t: tm}, repo
}

func checkEvidenceIdent(seq int) EvidenceIdent {
	return EvidenceIdent{Kind: EvidenceCheck, Session: "sess-check", Member: "dev", Role: "worker", Deleg: 2, Seq: seq, Inst: "inst-check"}
}

func checkEvidenceMeta(index int, phase, base string) checkEvidenceRun {
	return checkEvidenceRun{Index: index, Phase: phase, Baseline: base}
}

func checkEvidenceSummary(t *testing.T, sink *memSink) (protocol.JournalSummary, int) {
	t.Helper()
	summaries, originals := journalKinds(sink)
	if len(summaries) != 1 {
		t.Fatalf("one check evidence summary expected, got %d (%v)", len(summaries), sink.kinds())
	}
	var js protocol.JournalSummary
	if err := json.Unmarshal([]byte(summaries[0].Text), &js); err != nil {
		t.Fatalf("summary json: %v", err)
	}
	return js, originals
}

func checkEvidenceBody(t *testing.T, tm *team, js protocol.JournalSummary, rel string) []byte {
	t.Helper()
	for _, en := range js.Files {
		if en.Rel != rel {
			continue
		}
		got, _ := readPublishedOriginal(t, sinkArtifactRoot(t, tm), en.Digest)
		if int64(len(got)) != en.Size {
			t.Fatalf("%s: read %d bytes, recorded %d", rel, len(got), en.Size)
		}
		return got
	}
	t.Fatalf("evidence body %q missing from %+v", rel, js.Files)
	return nil
}

func checkEvidenceReport(t *testing.T, body []byte) checkReport {
	t.Helper()
	var rep checkReport
	if err := json.Unmarshal(body, &rep); err != nil {
		t.Fatalf("report json: %v (%s)", err, body)
	}
	return rep
}

func TestCheckEvidenceFailedLongStreamsExitDurationReport(t *testing.T) {
	t.Parallel()
	tm, sink, journal, repo := checkEvidenceFixture(t)
	base := headSHA(t, repo)
	if err := os.WriteFile(filepath.Join(repo, "dirty.txt"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	script := `printf 'OUT-HEAD\n'
i=0
while [ $i -lt 200 ]; do printf 'stdout filler %04d: 0123456789abcdefghijklmnopqrstuvwxyz\n' "$i"; i=$((i+1)); done
printf 'OUT-MIDDLE-MARKER\n'
while [ $i -lt 400 ]; do printf 'stdout filler %04d: 0123456789abcdefghijklmnopqrstuvwxyz\n' "$i"; i=$((i+1)); done
printf 'OUT-TAIL\n'
printf 'ERR-HEAD\n' >&2
j=0
while [ $j -lt 200 ]; do printf 'stderr filler %04d: 0123456789abcdefghijklmnopqrstuvwxyz\n' "$j" >&2; j=$((j+1)); done
printf 'ERR-MIDDLE-MARKER\n' >&2
while [ $j -lt 400 ]; do printf 'stderr filler %04d: 0123456789abcdefghijklmnopqrstuvwxyz\n' "$j" >&2; j=$((j+1)); done
printf 'ERR-TAIL\n' >&2
exit 7`
	argv := []string{"sh", "-c", script, "check", "token=ghp_CheckSecretValue123"}
	ident := checkEvidenceIdent(1)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	out, err := tm.runCheckEvidence(ctx, argv, repo, journal, ident, checkEvidenceMeta(2, "review", base))
	if err == nil {
		t.Fatal("a nonzero check must still fail")
	}
	if !strings.Contains(err.Error(), "ERR-TAIL") {
		t.Fatalf("the existing error wording must keep the failure tail: %v", err)
	}
	if !strings.Contains(out, "OUT-MIDDLE-MARKER") || !strings.HasSuffix(out, "OUT-TAIL\n") {
		t.Fatalf("returned stdout is not the complete stream: %d bytes", len(out))
	}

	js, originals := checkEvidenceSummary(t, sink)
	if js.Kind != EvidenceCheck || js.Member != "dev" || js.Role != "worker" || js.Delegation != 2 || js.Launch != 1 || js.Instance != "inst-check" {
		t.Fatalf("summary identity wrong: %+v", js)
	}
	if js.Outcome != CheckFailed || js.StartedAt == "" || js.EndedAt == "" || js.Cause == "" || len(js.Gaps) != 0 {
		t.Fatalf("summary outcome/timing/gaps wrong: %+v", js)
	}
	if !strings.Contains(js.Cause, "[exit 7]") || !strings.Contains(js.Cause, "ERR-TAIL") {
		t.Fatalf("summary cause must keep both the exit fact and the tail: %q", js.Cause)
	}
	if originals != len(js.Files) {
		t.Fatalf("originals=%d files=%d", originals, len(js.Files))
	}
	if got := checkEvidenceBody(t, tm, js, "bodies/stdout.raw"); string(got) != out {
		t.Fatalf("stdout original is not byte-exact: got %d bytes want %d", len(got), len(out))
	}
	stderr := checkEvidenceBody(t, tm, js, "bodies/stderr.raw")
	if len(stderr) <= textBound || !strings.Contains(string(stderr), "ERR-MIDDLE-MARKER") || !strings.Contains(string(stderr), "ERR-TAIL") {
		t.Fatalf("stderr original must keep the complete long stream: %d bytes", len(stderr))
	}
	report := checkEvidenceReport(t, checkEvidenceBody(t, tm, js, "bodies/report.json"))
	if report.Status != "complete" || report.Outcome != CheckFailed {
		t.Fatalf("report status/outcome: %+v", report)
	}
	if report.Started == nil || !*report.Started || report.ExitCode == nil || *report.ExitCode != 7 || report.Signal != "" {
		t.Fatalf("report exit facts wrong: %+v", report)
	}
	if report.DurationMS == nil || *report.DurationMS <= 0 || report.StartedAt == "" || report.EndedAt == "" {
		t.Fatalf("report timing missing: %+v", report)
	}
	if report.Commit != base || report.Dirty == nil || !*report.Dirty {
		t.Fatalf("report version facts wrong: commit=%q dirty=%v base=%q", report.Commit, report.Dirty, base)
	}
	if report.Phase != "review" || report.Baseline != base || report.CheckIndex != 2 || report.Member != "dev" || report.Delegation != 2 {
		t.Fatalf("report correlation wrong: %+v", report)
	}
	if report.StdoutBytes != int64(len(out)) || report.StderrBytes != int64(len(stderr)) {
		t.Fatalf("report byte counts wrong: stdout=%d/%d stderr=%d/%d", report.StdoutBytes, len(out), report.StderrBytes, len(stderr))
	}
	if report.Workdir != "[claim]/repo" {
		t.Fatalf("workdir must stay attributable without the raw claim path: %q", report.Workdir)
	}
	rawReport := string(checkEvidenceBody(t, tm, js, "bodies/report.json"))
	if strings.Contains(rawReport, "ghp_CheckSecretValue123") || strings.Contains(report.Command, "ghp_CheckSecretValue123") {
		t.Fatalf("report metadata leaked a credential: %s", rawReport)
	}
	if !strings.Contains(report.Command, "[redacted]") {
		t.Fatalf("credential-shaped command argument was not marked redacted: %q", report.Command)
	}
	if _, err := os.Stat(journal.EvidenceDir(ident)); !os.IsNotExist(err) {
		t.Fatalf("confirmed check spool must be removed: %v", err)
	}
}

func TestCheckEvidenceSuccessfulLongStderrPreserved(t *testing.T) {
	t.Parallel()
	tm, sink, journal, repo := checkEvidenceFixture(t)
	base := headSHA(t, repo)
	script := `printf 'OK-HEAD\n'
i=0
while [ $i -lt 200 ]; do printf 'ok stdout %04d 0123456789abcdefghijklmnopqrstuvwxyz\n' "$i"; i=$((i+1)); done
printf 'OUT-MIDDLE\n'
printf 'STDERR-HEAD\n' >&2
j=0
while [ $j -lt 200 ]; do printf 'ok stderr %04d 0123456789abcdefghijklmnopqrstuvwxyz\n' "$j" >&2; j=$((j+1)); done
printf 'STDERR-MIDDLE\n' >&2
while [ $j -lt 400 ]; do printf 'ok stderr %04d 0123456789abcdefghijklmnopqrstuvwxyz\n' "$j" >&2; j=$((j+1)); done
exit 0`
	ident := checkEvidenceIdent(3)
	out, err := tm.runCheckEvidence(context.Background(), []string{"sh", "-c", script}, repo, journal, ident, checkEvidenceMeta(0, "checks", base))
	if err != nil {
		t.Fatalf("passing check failed: %v", err)
	}
	if !strings.Contains(out, "OUT-MIDDLE") {
		t.Fatalf("stdout incomplete: %d bytes", len(out))
	}
	js, _ := checkEvidenceSummary(t, sink)
	if js.Outcome != CheckPassed || js.Cause != "" || len(js.Gaps) != 0 {
		t.Fatalf("successful check summary wrong: %+v", js)
	}
	if got := checkEvidenceBody(t, tm, js, "bodies/stdout.raw"); string(got) != out {
		t.Fatal("stdout original differs from returned stdout")
	}
	stderr := checkEvidenceBody(t, tm, js, "bodies/stderr.raw")
	if len(stderr) <= textBound || !strings.Contains(string(stderr), "STDERR-MIDDLE") {
		t.Fatalf("successful command stderr must be fully kept: %d bytes", len(stderr))
	}
	report := checkEvidenceReport(t, checkEvidenceBody(t, tm, js, "bodies/report.json"))
	if report.Status != "complete" || report.Outcome != CheckPassed || report.Started == nil || !*report.Started {
		t.Fatalf("report success facts wrong: %+v", report)
	}
	if report.ExitCode == nil || *report.ExitCode != 0 || report.Signal != "" || report.Cause != "" || len(report.Gaps) != 0 {
		t.Fatalf("report success exit facts wrong: %+v", report)
	}
	if report.StderrBytes != int64(len(stderr)) {
		t.Fatalf("stderr bytes recorded %d, actual %d", report.StderrBytes, len(stderr))
	}
	if _, err := os.Stat(journal.EvidenceDir(ident)); !os.IsNotExist(err) {
		t.Fatalf("confirmed check spool must be removed: %v", err)
	}
}

type checkRunResult struct {
	out string
	err error
}

// checkDeadlineContext keeps sandbox startup outside the check's timeout
// window. Before arm it reports no deadline and never cancels, so the launch
// snapshot and bwrap startup cannot exhaust the check budget; arm then closes
// Done with context.DeadlineExceeded so runCheckEvidence still exercises its
// real deadline path.
type checkDeadlineContext struct {
	context.Context
	mu    sync.Mutex
	done  chan struct{}
	err   error
	timer *time.Timer
}

func newCheckDeadlineContext() *checkDeadlineContext {
	return &checkDeadlineContext{Context: context.Background(), done: make(chan struct{})}
}

func (c *checkDeadlineContext) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c *checkDeadlineContext) Done() <-chan struct{}       { return c.done }

func (c *checkDeadlineContext) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

func (c *checkDeadlineContext) arm(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.timer != nil {
		c.timer.Stop()
	}
	c.timer = time.AfterFunc(d, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.err == nil {
			c.err = context.DeadlineExceeded
			close(c.done)
		}
	})
}

func (c *checkDeadlineContext) cancel() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	if c.err == nil {
		c.err = context.Canceled
		close(c.done)
	}
}

func TestCheckEvidenceTimeoutStreamsLiveAndNeverReruns(t *testing.T) {
	if !useSandboxStandinIfNestedDenied(t) {
		t.Parallel()
	}
	tm, sink, journal, repo := checkEvidenceFixture(t)
	base := headSHA(t, repo)
	ident := checkEvidenceIdent(4)
	script := `echo run >> .check-runs
printf 'LIVE-OUT\n'
printf 'LIVE-ERR\n' >&2
: > ready
sleep 30`
	ctx := newCheckDeadlineContext()
	defer ctx.cancel()
	done := make(chan checkRunResult, 1)
	go func() {
		out, err := tm.runCheckEvidence(ctx, []string{"sh", "-c", script}, repo, journal, ident, checkEvidenceMeta(1, "review", base))
		done <- checkRunResult{out, err}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(repo, "ready")); err == nil {
			break
		}
		select {
		case res := <-done:
			t.Fatalf("check returned before starting the script: out=%q err=%v", res.out, res.err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("check never started writing")
		}
		time.Sleep(10 * time.Millisecond)
	}
	spool := journal.EvidenceDir(ident)
	liveDeadline := time.Now().Add(2 * time.Second)
	for {
		outRaw, _ := os.ReadFile(filepath.Join(spool, "bodies", "stdout.raw"))
		errRaw, _ := os.ReadFile(filepath.Join(spool, "bodies", "stderr.raw"))
		if strings.Contains(string(outRaw), "LIVE-OUT") && strings.Contains(string(errRaw), "LIVE-ERR") {
			break
		}
		select {
		case res := <-done:
			t.Fatalf("check returned before live fragments were spooled: out=%q err=%v stdout=%q stderr=%q", res.out, res.err, outRaw, errRaw)
		default:
		}
		if time.Now().After(liveDeadline) {
			t.Fatalf("live fragments not spooled while the check was still running: stdout=%q stderr=%q", outRaw, errRaw)
		}
		time.Sleep(10 * time.Millisecond)
	}
	// The script is running and its live output is already spooled; only now
	// start the real timeout window and require genuine DeadlineExceeded.
	ctx.arm(900 * time.Millisecond)
	var res checkRunResult
	select {
	case res = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed-out check did not return promptly")
	}
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatalf("timeout context must end in DeadlineExceeded, got %v", ctx.Err())
	}
	if res.err == nil {
		t.Fatal("a timed-out check must fail")
	}
	if res.out != "LIVE-OUT\n" {
		t.Fatalf("partial stdout lost: %q", res.out)
	}
	runs, err := os.ReadFile(filepath.Join(repo, ".check-runs"))
	if err != nil || strings.Count(string(runs), "run\n") != 1 {
		t.Fatalf("a timed-out check must never be re-run to fill evidence: %q %v", runs, err)
	}
	js, _ := checkEvidenceSummary(t, sink)
	if js.Outcome != CheckTimeout || js.Cause == "" || len(js.Gaps) == 0 {
		t.Fatalf("timeout summary must name the interruption and gap: %+v", js)
	}
	if !strings.Contains(js.Cause, "context deadline exceeded") {
		t.Fatalf("timeout cause lost: %q", js.Cause)
	}
	if got := string(checkEvidenceBody(t, tm, js, "bodies/stdout.raw")); got != "LIVE-OUT\n" {
		t.Fatalf("timeout stdout body wrong: %q", got)
	}
	if got := string(checkEvidenceBody(t, tm, js, "bodies/stderr.raw")); got != "LIVE-ERR\n" {
		t.Fatalf("timeout stderr body wrong: %q", got)
	}
	report := checkEvidenceReport(t, checkEvidenceBody(t, tm, js, "bodies/report.json"))
	if report.Outcome != CheckTimeout || report.Status != "complete" || report.Started == nil || !*report.Started {
		t.Fatalf("timeout report wrong: %+v", report)
	}
	if !strings.Contains(report.Cause, "context deadline exceeded") {
		t.Fatalf("timeout report cause lost: %q", report.Cause)
	}
	if report.ExitCode != nil || report.Signal == "" || report.SignalNumber == nil || *report.SignalNumber != 9 {
		t.Fatalf("timed-out process signal not recorded: %+v", report)
	}
	if report.DurationMS == nil || *report.DurationMS < 500 {
		t.Fatalf("timeout duration missing or too short: %+v", report.DurationMS)
	}
	if !strings.Contains(strings.Join(js.Gaps, "; "), "did not finish") {
		t.Fatalf("incomplete result gap missing: %v", js.Gaps)
	}
	if _, err := os.Stat(spool); !os.IsNotExist(err) {
		t.Fatalf("confirmed check spool must be removed: %v", err)
	}
}

func TestCheckEvidenceCancellationStreamsAndClassifiesCancelled(t *testing.T) {
	t.Parallel()
	tm, sink, journal, repo := checkEvidenceFixture(t)
	base := headSHA(t, repo)
	ident := checkEvidenceIdent(5)
	script := `echo run >> .check-cancel
printf 'CANCEL-OUT\n'
printf 'CANCEL-ERR\n' >&2
: > cancel-ready
sleep 30`
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan checkRunResult, 1)
	go func() {
		out, err := tm.runCheckEvidence(ctx, []string{"sh", "-c", script}, repo, journal, ident, checkEvidenceMeta(2, "review", base))
		done <- checkRunResult{out, err}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(repo, "cancel-ready")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("check never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	var res checkRunResult
	select {
	case res = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled check did not stop promptly")
	}
	if res.err == nil {
		t.Fatal("a revoked check must not report success")
	}
	if res.out != "CANCEL-OUT\n" {
		t.Fatalf("partial stdout lost: %q", res.out)
	}
	runs, err := os.ReadFile(filepath.Join(repo, ".check-cancel"))
	if err != nil || strings.Count(string(runs), "run\n") != 1 {
		t.Fatalf("a cancelled check must never be re-run: %q %v", runs, err)
	}
	js, _ := checkEvidenceSummary(t, sink)
	if js.Outcome != CheckCancelled || len(js.Gaps) == 0 {
		t.Fatalf("cancelled summary wrong: %+v", js)
	}
	report := checkEvidenceReport(t, checkEvidenceBody(t, tm, js, "bodies/report.json"))
	if report.Outcome != CheckCancelled || report.Signal == "" || report.ExitCode != nil {
		t.Fatalf("cancelled report wrong: %+v", report)
	}
	if got := string(checkEvidenceBody(t, tm, js, "bodies/stderr.raw")); got != "CANCEL-ERR\n" {
		t.Fatalf("cancelled stderr body wrong: %q", got)
	}
}

func TestCheckEvidenceStartFailureHasNoExitStatus(t *testing.T) {
	t.Parallel()
	tm, sink, journal, _ := checkEvidenceFixture(t)
	missingWT := filepath.Join(tm.dir, "missing-wt")
	ident := checkEvidenceIdent(6)
	out, err := tm.runCheckEvidence(context.Background(), []string{"true"}, missingWT, journal, ident, checkEvidenceMeta(1, "checks", ""))
	if err == nil {
		t.Fatal("a check that never started must fail")
	}
	if !strings.Contains(err.Error(), "filesystem isolation") || out != "" {
		t.Fatalf("start failure return changed: out=%q err=%v", out, err)
	}
	js, _ := checkEvidenceSummary(t, sink)
	if js.Outcome != CheckStartFailed {
		t.Fatalf("start failure outcome wrong: %+v", js)
	}
	report := checkEvidenceReport(t, checkEvidenceBody(t, tm, js, "bodies/report.json"))
	if report.Status != "complete" || report.Outcome != CheckStartFailed || report.Started == nil || *report.Started {
		t.Fatalf("start failure report must say the process never started: %+v", report)
	}
	if report.ExitCode != nil || report.Signal != "" || report.SignalNumber != nil {
		t.Fatalf("start failure must carry no exit status: %+v", report)
	}
	gaps := strings.Join(report.Gaps, "; ")
	if !strings.Contains(gaps, "no exit status") || !strings.Contains(gaps, "process did not start") {
		t.Fatalf("start failure gap missing: %v", report.Gaps)
	}
	if report.StartedAt == "" || report.EndedAt == "" || report.DurationMS == nil {
		t.Fatalf("start failure timing missing: %+v", report)
	}
	for _, g := range append(append([]string(nil), js.Gaps...), report.Gaps...) {
		if strings.Contains(g, tm.dir) {
			t.Fatalf("gap leaked raw claim path: %q", g)
		}
	}
}

// A dropped final record simulates a strong kill between live capture and
// close: recovery salvages only what is on disk, names the interruption, and
// never re-runs the command; the report stays honestly "running".
type checkDropRecordJournal struct{ EvidenceJournal }

func (checkDropRecordJournal) EvidenceRecord(EvidenceRecord) {}

func TestCheckEvidenceCrashSalvageWithoutRerun(t *testing.T) {
	t.Parallel()
	tm, sink, journal, repo := checkEvidenceFixture(t)
	base := headSHA(t, repo)
	ident := checkEvidenceIdent(7)
	script := `echo run >> .check-crash
printf 'CRASH-OUT\n'
printf 'CRASH-ERR\n' >&2`
	j := checkDropRecordJournal{EvidenceJournal: journal}
	out, err := tm.runCheckEvidence(context.Background(), []string{"sh", "-c", script}, repo, j, ident, checkEvidenceMeta(1, "review", base))
	if err != nil || out != "CRASH-OUT\n" {
		t.Fatalf("check result must not change: out=%q err=%v", out, err)
	}
	spool := journal.EvidenceDir(ident)
	if _, err := os.Stat(filepath.Join(spool, protocol.JournalOpenName)); err != nil {
		t.Fatalf("simulated crash must leave the open spool: %v", err)
	}
	// The pre-exec report fragment exists while the record is still open.
	initReport := checkEvidenceReport(t, mustReadFile(t, filepath.Join(spool, "bodies", "report.json")))
	if initReport.Status != "running" || initReport.Outcome != "" || initReport.Started != nil || initReport.ExitCode != nil {
		t.Fatalf("incomplete record must not look complete or successful: %+v", initReport)
	}
	recoverClaimSpools(context.Background(), &journalCore{
		claimDir: tm.dir, publish: testPublisher(tm.sink.(*memSink)), session: tm.session,
		sink: tm.sink.Log, note: func(string, string) {},
	})
	js, originals := checkEvidenceSummary(t, sink)
	if js.Kind != EvidenceCheck || js.Member != "dev" || js.Outcome != LaunchInterrupted || js.EndedAt != "" {
		t.Fatalf("salvaged summary wrong: %+v", js)
	}
	if !strings.Contains(strings.Join(js.Gaps, "; "), "interrupted") {
		t.Fatalf("interruption gap missing: %v", js.Gaps)
	}
	if originals != len(js.Files) {
		t.Fatalf("originals=%d files=%d", originals, len(js.Files))
	}
	if got := string(checkEvidenceBody(t, tm, js, "bodies/stdout.raw")); got != "CRASH-OUT\n" {
		t.Fatalf("salvaged stdout wrong: %q", got)
	}
	if got := string(checkEvidenceBody(t, tm, js, "bodies/stderr.raw")); got != "CRASH-ERR\n" {
		t.Fatalf("salvaged stderr wrong: %q", got)
	}
	salvagedReport := checkEvidenceReport(t, checkEvidenceBody(t, tm, js, "bodies/report.json"))
	if salvagedReport.Status != "running" || salvagedReport.Outcome != "" {
		t.Fatalf("salvaged report must stay incomplete: %+v", salvagedReport)
	}
	if salvagedReport.Command == "" || salvagedReport.Workdir != "[claim]/repo" || salvagedReport.Commit != base {
		t.Fatalf("salvaged report lost command/workdir/version: %+v", salvagedReport)
	}
	runs, rerr := os.ReadFile(filepath.Join(repo, ".check-crash"))
	if rerr != nil || strings.Count(string(runs), "run\n") != 1 {
		t.Fatalf("recovery must never re-run the check: %q %v", runs, rerr)
	}
	if _, err := os.Stat(spool); !os.IsNotExist(err) {
		t.Fatalf("salvaged spool must be removed: %v", err)
	}
	before := len(sink.kinds())
	recoverClaimSpools(context.Background(), &journalCore{
		claimDir: tm.dir, publish: testPublisher(tm.sink.(*memSink)), session: tm.session,
		sink: tm.sink.Log, note: func(string, string) {},
	})
	if len(sink.kinds()) != before {
		t.Fatalf("replayed recovery must be a no-op")
	}
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The new candidate path must return exactly what the existing runCheck
// path returns for both success and failure: capture is observation only.

// A failing live fragment is fail-open: the check's return and gate do not
// change, the missing capture is a named gap with the claim path redacted,
// and the final stdout body still travels whole.
type checkFailFragmentJournal struct {
	EvidenceJournal
	rel string
	err error
}

func (j checkFailFragmentJournal) EvidenceFragment(id EvidenceIdent, rel string, p []byte) error {
	if rel == j.rel {
		return j.err
	}
	return j.EvidenceJournal.EvidenceFragment(id, rel, p)
}

func TestCheckEvidenceFragmentFailureIsNamedGapNotResultChange(t *testing.T) {
	t.Parallel()
	tm, sink, journal, repo := checkEvidenceFixture(t)
	base := headSHA(t, repo)
	ident := checkEvidenceIdent(8)
	script := `printf 'OUT-KEEP\n'
printf 'ERR-KEEP\n' >&2
exit 0`
	failing := checkFailFragmentJournal{
		EvidenceJournal: journal,
		rel:             "bodies/stdout.raw",
		err:             fmt.Errorf("write %s: disk full", filepath.Join(tm.dir, "journal", "evd-check", "bodies", "stdout.raw")),
	}
	out, err := tm.runCheckEvidence(context.Background(), []string{"sh", "-c", script}, repo, failing, ident, checkEvidenceMeta(1, "checks", base))
	if err != nil || out != "OUT-KEEP\n" {
		t.Fatalf("capture failure changed the check result: out=%q err=%v", out, err)
	}
	js, _ := checkEvidenceSummary(t, sink)
	if js.Outcome != CheckPassed || len(js.Gaps) == 0 {
		t.Fatalf("fragment failure must be a named gap on success: %+v", js)
	}
	if gap := strings.Join(js.Gaps, "; "); !strings.Contains(gap, "capture bodies/stdout.raw") || !strings.Contains(gap, "[claim]") || strings.Contains(gap, tm.dir) {
		t.Fatalf("fragment gap missing or leaked the raw claim path: %v", js.Gaps)
	}
	if got := string(checkEvidenceBody(t, tm, js, "bodies/stdout.raw")); got != "OUT-KEEP\n" {
		t.Fatalf("final stdout body must still be complete: %q", got)
	}
	if got := string(checkEvidenceBody(t, tm, js, "bodies/stderr.raw")); got != "ERR-KEEP\n" {
		t.Fatalf("stderr body wrong: %q", got)
	}
	report := checkEvidenceReport(t, checkEvidenceBody(t, tm, js, "bodies/report.json"))
	if report.Outcome != CheckPassed || len(report.Gaps) == 0 {
		t.Fatalf("report must carry the same named gap: %+v", report)
	}
}

func TestCheckEvidenceMatchesRunCheckReturn(t *testing.T) {
	t.Parallel()
	tm, _, _, repo := checkEvidenceFixture(t)
	for _, argv := range [][]string{
		{"sh", "-c", "printf 'parity out\n'; exit 0"},
		{"sh", "-c", "printf 'parity out\n'; printf 'parity err\n' >&2; exit 3"},
	} {
		oldOut, oldErr := tm.runCheck(context.Background(), argv, repo)
		newOut, newErr := tm.runCheckEvidence(context.Background(), argv, repo, nil, EvidenceIdent{}, checkEvidenceRun{})
		if oldOut != newOut {
			t.Fatalf("stdout changed: old=%q new=%q", oldOut, newOut)
		}
		if (oldErr == nil) != (newErr == nil) {
			t.Fatalf("error presence changed: old=%v new=%v", oldErr, newErr)
		}
		if oldErr != nil && oldErr.Error() != newErr.Error() {
			t.Fatalf("error wording changed: old=%q new=%q", oldErr, newErr)
		}
	}
}

// The formal check entry archives its evidence: t.checks — the entry the
// review and queue-verify phases call — runs every configured check through
// the shared evidence contract with the real phase and pinned baseline, the
// run's own journal, one per-check sequence, and returns and failure wording
// exactly as before.
func TestCheckEvidenceFormalEntryArchives(t *testing.T) {
	t.Parallel()
	tm, sink, _, repo := checkEvidenceFixture(t)
	base := headSHA(t, repo)
	tm.base = base
	tm.launch = &durableJournal{t: tm}
	tm.job.Project.Checks = [][]string{
		{"sh", "-c", "echo WIRED-OUT\nprintf 'WIRED-ERR\\n' >&2"},
		{"sh", "-c", "echo about-to-fail >&2\nexit 3"},
	}
	err := tm.checks(context.Background(), repo, "review")
	if err == nil {
		t.Fatal("the failing check must fail the phase")
	}
	if !strings.Contains(err.Error(), "exit 3") || !strings.Contains(err.Error(), "about-to-fail") {
		t.Fatalf("failure wording changed: %v", err)
	}
	summaries, originals := journalKinds(sink)
	var bodies []checkReport
	for _, e := range summaries {
		var js protocol.JournalSummary
		if err := json.Unmarshal([]byte(e.Text), &js); err != nil || js.Kind != EvidenceCheck {
			continue
		}
		if js.Member != "@checks" || js.Role != "system" || js.Delegation != 0 || js.Session != tm.session {
			t.Fatalf("check record must attribute the system initiator: %+v", js)
		}
		if js.Outcome != CheckPassed && js.Outcome != CheckFailed {
			t.Fatalf("outcome wrong: %+v", js)
		}
		bodies = append(bodies, checkEvidenceReport(t, checkEvidenceBody(t, tm, js, "bodies/report.json")))
	}
	if len(bodies) != 2 || originals == 0 {
		t.Fatalf("two archived check records expected: reports=%d originals=%d kinds=%v", len(bodies), originals, sink.kinds())
	}
	if bodies[0].Seq < 1 || bodies[1].Seq != bodies[0].Seq+1 {
		t.Fatalf("per-check sequences must pair one-to-one and advance: %d, %d", bodies[0].Seq, bodies[1].Seq)
	}
	p, f := bodies[0], bodies[1]
	if p.Outcome != CheckPassed || f.Outcome != CheckFailed {
		t.Fatalf("outcomes wrong: %+v %+v", p, f)
	}
	for i, rep := range bodies {
		if rep.Phase != "review" || rep.Baseline != base || rep.Member != "@checks" || rep.CheckIndex != i ||
			rep.Status != "complete" || rep.ExitCode == nil {
			t.Fatalf("check %d report wrong: %+v", i, rep)
		}
	}
	if *p.ExitCode != 0 {
		t.Fatalf("passed check exit wrong: %+v", p)
	}
	if got := string(checkEvidenceBody(t, tm, mustSummary(t, tm, sink, p), "bodies/stdout.raw")); got != "WIRED-OUT\n" {
		t.Fatalf("archived stdout wrong: %q", got)
	}
	if got := string(checkEvidenceBody(t, tm, mustSummary(t, tm, sink, p), "bodies/stderr.raw")); got != "WIRED-ERR\n" {
		t.Fatalf("successful command's stderr must be archived: %q", got)
	}
	if *f.ExitCode != 3 || !strings.Contains(f.Cause, "about-to-fail") || !strings.Contains(f.Cause, "exit 3") {
		t.Fatalf("failed check report wrong: %+v", f)
	}
}

// mustSummary finds the archived summary whose report carries rep's sequence.
func mustSummary(t *testing.T, tm *team, sink *memSink, rep checkReport) protocol.JournalSummary {
	t.Helper()
	summaries, _ := journalKinds(sink)
	for _, e := range summaries {
		var js protocol.JournalSummary
		if json.Unmarshal([]byte(e.Text), &js) != nil || js.Kind != EvidenceCheck {
			continue
		}
		r := checkEvidenceReport(t, checkEvidenceBody(t, tm, js, "bodies/report.json"))
		if r.Seq == rep.Seq {
			return js
		}
	}
	t.Fatalf("summary for seq %d not found", rep.Seq)
	return protocol.JournalSummary{}
}
