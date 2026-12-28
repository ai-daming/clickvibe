package team

// #824 reviewer-handoff tests. The acceptance material the reviewer
// receives must let it tell apart a real host run from a cross-compile or
// a wrapper replacement, see the pre-exec version against the reviewed
// candidate, and see named gaps and conflicting sources as unresolved —
// with every fact coming from what the launching process itself recorded,
// never from a declared target, a dispatch host or a model claim.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func boolPtrExec(b bool) *bool { return &b }

// TestExecHandoffNotesDistinguishesPlatformFacts: same-version Linux host
// run, a Darwin build launched on Linux, and a wrapper that simulates a
// macOS launch stay three distinguishable records — each labeled by the
// launcher's own identity, with the command text carrying what it declared,
// and no record inheriting another's platform.
func TestExecHandoffNotesDistinguishesPlatformFacts(t *testing.T) {
	notes := execHandoffNotes([]ExecObservation{
		{Version: 1, Entry: "checks", Member: "w1", Role: "worker", Seq: 3,
			Session: "sess-abc", Delegation: 2,
			HostOS: "linux", HostArch: "amd64", Started: boolPtrExec(true), Outcome: CheckPassed,
			Command: "GOOS=darwin GOARCH=arm64 go build ./cmd/app", Commit: "aaaa1111", Dirty: boolPtrExec(false),
			StartedAt: "2026-01-01T00:00:00Z", EndedAt: "2026-01-01T00:00:02Z"},
		{Version: 1, Entry: "checks", Member: "w1", Role: "worker", Seq: 4,
			HostOS: "linux", HostArch: "amd64", Started: boolPtrExec(true), Outcome: CheckPassed,
			Command: "go test ./...", Commit: "aaaa1111", Dirty: boolPtrExec(false),
			StartedAt: "2026-01-01T00:01:00Z", EndedAt: "2026-01-01T00:01:05Z"},
		{Version: 1, Entry: "tool", Member: "w2", Role: "worker", Seq: 1,
			HostOS: "darwin", HostArch: "arm64", Started: boolPtrExec(true), Outcome: CheckPassed,
			Command: "sim-macos-wrapper run-tests", Commit: "aaaa1111", Dirty: boolPtrExec(true)},
	})
	for _, want := range []string{
		"launcher=linux/amd64",
		"launcher=darwin/arm64",
		"session=sess-abc",
		"deleg=2",
		"GOOS=darwin GOARCH=arm64 go build ./cmd/app",
		"go test ./...",
		"sim-macos-wrapper run-tests",
		"pre-exec aaaa1111 (clean)",
		"pre-exec aaaa1111 (dirty)",
		"outcome=passed",
		"3 of 3 kept",
		"never mark an unverified item as passed",
		"command and cause are the producer's free text shown quoted",
	} {
		if !strings.Contains(notes, want) {
			t.Errorf("handoff notes missing %q:\n%s", want, notes)
		}
	}
	// The Darwin-host record and the Linux cross-compile record must stay
	// two separate lines: the Linux record's darwin text is a declared
	// target inside its command, not a launcher claim.
	linuxLines, darwinLines := 0, 0
	for _, line := range strings.Split(notes, "\n") {
		if strings.Contains(line, "GOOS=darwin") && strings.Contains(line, "launcher=linux/amd64") {
			linuxLines++
		}
		if strings.Contains(line, "launcher=darwin/arm64") && !strings.Contains(line, "GOOS=darwin") {
			darwinLines++
		}
	}
	if linuxLines != 1 || darwinLines != 1 {
		t.Fatalf("cross-compile and host-run records mixed: linux=%d darwin=%d\n%s", linuxLines, darwinLines, notes)
	}
}

// TestExecHandoffNotesReplacedWrapperScope: the #805 shape — a temporary
// test wrapper replaced the original verification for part of the run.
// The handoff shows which commands actually ran, so the replaced scope and
// the untested remainder are readable from the records plus the named gaps.
func TestExecHandoffNotesReplacedWrapperScope(t *testing.T) {
	notes := execHandoffNotes([]ExecObservation{
		{Version: 1, Entry: "checks", Member: "w1", Role: "worker", Seq: 1,
			HostOS: runtime.GOOS, HostArch: runtime.GOARCH, Started: boolPtrExec(true), Outcome: CheckPassed,
			Command: "go test ./internal/original/...", Commit: "bbbb2222", Dirty: boolPtrExec(false)},
		{Version: 1, Entry: "checks", Member: "w1", Role: "worker", Seq: 2,
			HostOS: runtime.GOOS, HostArch: runtime.GOARCH, Started: boolPtrExec(true), Outcome: CheckPassed,
			Command: "tmp-test-wrapper stand-in-for:./internal/replaced/...", Commit: "bbbb2222", Dirty: boolPtrExec(false),
			Gaps: []string{"temporary wrapper stood in for the full replaced suite; original path not executed"}},
		{Version: 1, Entry: "checks", Member: "w1", Role: "worker", Seq: 3,
			HostOS: runtime.GOOS, HostArch: runtime.GOARCH, Started: boolPtrExec(true), Outcome: CheckFailed,
			Command: "go test ./internal/replaced/...", Commit: "cccc3333", Dirty: boolPtrExec(false),
			Cause: "exit 1: 3 tests failed"},
	})
	for _, want := range []string{
		"go test ./internal/original/...",
		"tmp-test-wrapper stand-in-for:./internal/replaced/...",
		"temporary wrapper stood in for the full replaced suite",
		"entry=checks member=w1/worker run#3",
		"exit 1: 3 tests failed",
		"pre-exec bbbb2222",
		"pre-exec cccc3333",
		"covers only what it actually ran",
		"the pre-exec snapshot taken at launch, not the reviewed candidate",
	} {
		if !strings.Contains(notes, want) {
			t.Errorf("handoff notes missing %q:\n%s", want, notes)
		}
	}
	// The replacement record itself, not the reviewer guidance, must carry
	// the gap wording: the handoff separates the record's own facts from the
	// fixed closing rule.
	if strings.Count(notes, "capture gaps:") != 1 {
		t.Fatalf("exactly one record carries named gaps:\n%s", notes)
	}
}

// TestExecHandoffNotesUnknownLegacyConflict: a record with no launcher
// platform fact (a remote or legacy report) says so instead of inheriting
// the caller's platform; a minimal legacy record with only entry and
// outcome stays readable; two conflicting records for the same entry are
// both listed verbatim; an empty window renders no section.
func TestExecHandoffNotesUnknownLegacyConflict(t *testing.T) {
	found := false
	notes := execHandoffNotes([]ExecObservation{
		{Version: 1, Entry: "tool", Started: boolPtrExec(false), Outcome: CheckStartFailed,
			Cause: "start failed: no such file"},
		{Version: 1, Entry: "checks", Outcome: CheckPassed},
		{Version: 1, Entry: "checks", Member: "wA", HostOS: "linux", HostArch: "amd64", Outcome: CheckPassed, Command: "same cmd"},
		{Version: 1, Entry: "checks", Member: "wB", HostOS: "darwin", HostArch: "arm64", Outcome: CheckPassed, Command: "same cmd"},
	})
	if !strings.Contains(notes, "launcher unknown (no platform fact from the launching process; it may have run nested or remotely)") {
		t.Errorf("unknown launcher must be stated, not inherited:\n%s", notes)
	}
	if !strings.Contains(notes, "did not start") || !strings.Contains(notes, CheckStartFailed) {
		t.Errorf("start failure facts missing:\n%s", notes)
	}
	for _, line := range strings.Split(notes, "\n") {
		if strings.HasPrefix(line, "- entry=checks ") && strings.Contains(line, "outcome=passed") {
			found = true
		}
	}
	if !found {
		t.Errorf("minimal legacy record must stay readable:\n%s", notes)
	}
	linux := strings.Contains(notes, "member=wA") && strings.Contains(notes, "launcher=linux/amd64")
	darwin := strings.Contains(notes, "member=wB") && strings.Contains(notes, "launcher=darwin/arm64")
	if !linux || !darwin {
		t.Fatalf("conflicting records must both be listed verbatim:\n%s", notes)
	}
	if strings.Contains(notes, "launcher resolved") || strings.Contains(notes, "launcher=resolved") {
		t.Errorf("handoff must not resolve a conflict it cannot verify:\n%s", notes)
	}
	if got := execHandoffNotes(nil); got != "" {
		t.Errorf("empty window must render no section: %q", got)
	}
}

// TestExecHandoffNotesWindowBound: only the most recent records are shown
// and the header states the trimming, so limited recent coverage stays
// visible rather than implied full coverage.
func TestExecHandoffNotesWindowBound(t *testing.T) {
	obs := make([]ExecObservation, 0, execHandoffKeep+3)
	for i := 0; i < execHandoffKeep+3; i++ {
		obs = append(obs, ExecObservation{Version: 1, Entry: "checks", Seq: i + 1,
			HostOS: runtime.GOOS, HostArch: runtime.GOARCH, Outcome: CheckPassed})
	}
	notes := execHandoffNotes(obs)
	if !strings.Contains(notes, fmt.Sprintf("%d of %d kept", execHandoffKeep, execHandoffKeep+3)) {
		t.Errorf("header must name the trimming:\n%s", notes)
	}
	if strings.Contains(notes, "run#1 ") {
		t.Errorf("oldest record must be dropped, not shown:\n%s", notes)
	}
	if !strings.Contains(notes, fmt.Sprintf("run#%d ", execHandoffKeep+3)) {
		t.Errorf("newest record must be kept:\n%s", notes)
	}
}

// TestReviewerBriefCarriesExecutionFacts: the actual material the reviewer
// receives. A full run where a worker executes a real command through
// cv_exec and the Lead then requests review: the reviewer's captured prompt
// must contain the execution record with the launching process's own
// platform identity (this test host), the redacted command line, the
// started flag and the passed outcome — and it must appear once per review
// turn with the same frozen window.
func TestReviewerBriefCarriesExecutionFacts(t *testing.T) {
	parallelUnlessStandin(t)
	repo, bin, dir := launchFixture(t)
	job := baseJob(repo)
	job.Base = headSHA(t, repo)
	job.Branch = "clickvibe/exec-facts"
	cmd := "echo exec-facts-proof > proof.txt"
	models := p.Models{MaxWorkers: 1,
		Lead: fakeModelIn(t, bin, "lead", "", []string{
			`{"name":"cv_assign","arguments":{"assignments":[{"id":"w1","task":"run the proof command"}]}}`,
			`{"name":"cv_review","arguments":{}}`,
		}),
		Worker: fakeModelIn(t, bin, "dev", "", []string{
			fmt.Sprintf(`{"name":"cv_exec","arguments":{"command":%q}}`, cmd),
			`{"name":"cv_done","arguments":{"summary":"proof command ran"}}`,
		}),
		Reviewer: fakeModelIn(t, bin, "review", "", []string{
			`{"name":"cv_approve","arguments":{"summary":"ok"}}`,
		}),
	}
	models.ShellFallback = models.Worker
	sink := newExecFactsSink(t, repo)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	res, err := Run(ctx, job, models, dir, sink)
	if err != nil || res.Status != "ready" {
		t.Fatalf("run failed: %v status=%s", err, res.Status)
	}
	in, err := os.ReadFile(models.Reviewer[0] + ".lines.in-1.md")
	if err != nil {
		t.Fatal(err)
	}
	prompt := string(in)
	for _, want := range []string{
		"Recent execution records",
		"program-observed",
		"a declared build target, the dispatching machine or a model's self-description is not an execution fact",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("reviewer prompt missing %q:\n%s", want, prompt)
		}
	}
	// The archived report.json of the very execution that produced the
	// proof — the same record the handoff rendered — must be asserted on
	// the single observed line for w1 carrying that quoted command, so an
	// unrelated record elsewhere in the prompt cannot satisfy the check.
	reps := readToolReports(t, sink)
	var rep *checkReport
	for i := range reps {
		if reps[i].Member == "w1" && strings.Contains(reps[i].Command, cmd) {
			rep = &reps[i]
		}
	}
	if rep == nil {
		t.Fatalf("no archived tool report for member w1 carrying %q in %v", cmd, reps)
	}
	line := observedToolLine(t, prompt, *rep)
	if rep.Commit == "" {
		t.Fatal("archived tool report has an empty commit")
	}
	for _, want := range []string{
		"entry=" + rep.Phase,
		fmt.Sprintf("member=%s/%s", rep.Member, rep.Role),
		"session=" + rep.Session,
		fmt.Sprintf("deleg=%d", rep.Delegation),
		fmt.Sprintf("run#%d", rep.Seq),
		fmt.Sprintf("launcher=%s/%s", rep.HostOS, rep.HostArch),
		fmt.Sprintf("launcher=%s/%s", runtime.GOOS, runtime.GOARCH),
		"started",
		"outcome=" + rep.Outcome,
		"command: " + strconv.Quote(rep.Command),
		"pre-exec " + rep.Commit,
	} {
		if !strings.Contains(line, want) {
			t.Errorf("observed w1 record line missing archived fact %q (report session=%s seq=%d):\n%s", want, rep.Session, rep.Seq, line)
		}
	}
	if rep.HostOS != runtime.GOOS || rep.HostArch != runtime.GOARCH {
		t.Errorf("archived launcher %s/%s does not match this test host %s/%s", rep.HostOS, rep.HostArch, runtime.GOOS, runtime.GOARCH)
	}
}

// observedToolLine returns the single execution-record line for an
// archived tool report, identified by its member and its quoted command,
// so field assertions cannot be satisfied by an unrelated record
// elsewhere in the prompt.
func observedToolLine(t *testing.T, prompt string, rep checkReport) string {
	t.Helper()
	needle := "command: " + strconv.Quote(rep.Command)
	var lines []string
	for _, ln := range strings.Split(prompt, "\n") {
		if strings.Contains(ln, "member="+rep.Member) && strings.Contains(ln, needle) {
			lines = append(lines, ln)
		}
	}
	if len(lines) != 1 {
		t.Fatalf("expected exactly one observed record line for member=%s with %s, got %d:\n%s", rep.Member, needle, len(lines), strings.Join(lines, "\n"))
	}
	return lines[0]
}

// execFactsSink archives evidence originals on disk the way the Server's
// artifact store does, so the run's journal completes its handoff and the
// archived bodies stay readable by digest.
type execFactsSink struct {
	recSink
	artifactRoot string
}

func newExecFactsSink(t *testing.T, repo string) *execFactsSink {
	t.Helper()
	return &execFactsSink{recSink: recSink{memSink: memSink{repo: repo}}, artifactRoot: t.TempDir()}
}

func (s *execFactsSink) ArchiveArtifact(ctx context.Context, ev p.Event, src io.Reader, known string) (string, error) {
	return publishTestArtifact(s.artifactRoot, ev, src, known, func(e p.Event) error { return s.memSink.Log(ctx, e) })
}

func (s *execFactsSink) FetchArtifact(context.Context, string, string, io.Writer) error {
	return os.ErrNotExist
}

// readToolReports returns every archived bodies/report.json the run's
// journal handed off, in event order, read back through the artifact store.
func readToolReports(t *testing.T, sink *execFactsSink) []checkReport {
	t.Helper()
	sink.mu.Lock()
	events := append([]p.Event(nil), sink.events...)
	sink.mu.Unlock()
	var out []checkReport
	for _, e := range events {
		if e.Kind != p.JournalKind {
			continue
		}
		var js p.JournalSummary
		if err := json.Unmarshal([]byte(e.Text), &js); err != nil {
			continue
		}
		for _, en := range js.Files {
			if en.Rel != "bodies/report.json" {
				continue
			}
			b, _ := readPublishedOriginal(t, sink.artifactRoot, en.Digest)
			var rep checkReport
			if err := json.Unmarshal(b, &rep); err != nil {
				t.Fatalf("report json: %v (%s)", err, b)
			}
			out = append(out, rep)
		}
	}
	if len(out) == 0 {
		t.Fatal("no archived tool reports in the journal")
	}
	return out
}

// TestReviewerBriefCarriesLeadDeclarationOnly: the #805 shape — the Lead's
// cv_review summary declares an original/replaced/untested split plus a
// contradictory platform claim (macOS on Linux, Linux on macOS — the
// opposite of this test host's observed launcher). The summary must reach the reviewer as the Lead's
// declaration, kept separate from the program-observed execution records,
// which still carry the actual launcher identity — the declaration is never
// rendered as an execution fact.
func TestReviewerBriefCarriesLeadDeclarationOnly(t *testing.T) {
	parallelUnlessStandin(t)
	repo, bin, dir := launchFixture(t)
	job := baseJob(repo)
	job.Base = headSHA(t, repo)
	job.Branch = "clickvibe/declaration-only"
	cmd := "echo declaration-proof > proof.txt"
	// Mirror the #805 shape: the material claimed a platform the run was
	// not observed on. Pick the claim that contradicts this test host's
	// actual launcher — macOS on Linux, Linux on macOS — so the test holds
	// on either platform.
	declared := "macOS"
	contradictory := "launcher=darwin"
	if runtime.GOOS == "darwin" {
		declared = "Linux"
		contradictory = "launcher=linux"
	}
	declaration := fmt.Sprintf("w1 reports the original CLI ran the checks on %s, the temporary sandbox launcher wrapper replaced the sandbox launcher, and the sandbox itself is untested", declared)
	models := p.Models{MaxWorkers: 1,
		Lead: fakeModelIn(t, bin, "lead", "", []string{
			`{"name":"cv_assign","arguments":{"assignments":[{"id":"w1","task":"run the proof command"}]}}`,
			fmt.Sprintf(`{"name":"cv_review","arguments":{"summary":%q}}`, declaration),
		}),
		Worker: fakeModelIn(t, bin, "dev", "", []string{
			fmt.Sprintf(`{"name":"cv_exec","arguments":{"command":%q}}`, cmd),
			`{"name":"cv_done","arguments":{"summary":"proof command ran"}}`,
		}),
		Reviewer: fakeModelIn(t, bin, "review", "", []string{
			`{"name":"cv_approve","arguments":{"summary":"ok"}}`,
		}),
	}
	models.ShellFallback = models.Worker
	sink := newExecFactsSink(t, repo)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	res, err := Run(ctx, job, models, dir, sink)
	if err != nil || res.Status != "ready" {
		t.Fatalf("run failed: %v status=%s", err, res.Status)
	}
	in, err := os.ReadFile(models.Reviewer[0] + ".lines.in-1.md")
	if err != nil {
		t.Fatal(err)
	}
	prompt := string(in)
	section := strings.Index(prompt, "Recent execution records")
	if section < 0 {
		t.Fatalf("reviewer prompt missing the execution-facts section:\n%s", prompt)
	}
	// The declaration reaches the reviewer — as the Lead's brief, outside
	// the observed records.
	if !strings.Contains(prompt, declaration) {
		t.Errorf("reviewer prompt missing the Lead's declaration:\n%s", prompt)
	}
	if strings.Contains(prompt[section:], declaration) {
		t.Errorf("the Lead's declaration must not be rendered inside the execution-facts section:\n%s", prompt)
	}
	// The observed records keep the actual launcher identity; the
	// contradictory claim never becomes a launcher fact. Only the
	// launcher that contradicts this host is banned — on macOS the actual
	// launcher itself is darwin and must stay required.
	observed := prompt[section:]
	actual := fmt.Sprintf("launcher=%s/%s", runtime.GOOS, runtime.GOARCH)
	if !strings.Contains(observed, actual) {
		t.Errorf("observed records must carry the actual launcher %s:\n%s", actual, observed)
	}
	if strings.Contains(observed, contradictory) {
		t.Errorf("the declared platform must not appear as an observed launcher (%s):\n%s", contradictory, observed)
	}
	// And the declaration's scope wording stays a claim: the observed
	// record is exactly the command that ran, quoted from the archive.
	reps := readToolReports(t, sink)
	command := ""
	for i := range reps {
		if reps[i].Member == "w1" {
			command = reps[i].Command
		}
	}
	if command == "" || !strings.Contains(command, cmd) {
		t.Fatalf("archived command %q does not carry %q", command, cmd)
	}
	if !strings.Contains(observed, "command: "+strconv.Quote(command)) {
		t.Errorf("observed record must show the archived command:\n%s", observed)
	}
}

func TestReviewerProjectTestEvidenceNamesSelectionAndGaps(t *testing.T) {
	clean := false
	current := ExecObservation{
		Member: "@checks", Entry: "review", Commit: "candidate", Baseline: "base", Dirty: &clean, Seq: 3,
		TestEvidence: &p.CheckTestEvidence{
			Plan: &p.CheckTestPlan{
				Reason:  "shared protocol changed",
				Items:   []p.CheckTestPlanItem{{ID: "caller-a/sync", Reason: "shared protocol consumer"}},
				Unknown: []string{"migration consumers"},
			},
			Results: &p.CheckTestResults{Items: []p.CheckTestResultItem{{ID: "caller-a/sync", Status: "passed", Source: "a-report.json"}}},
			Gaps:    []string{"no execution evidence for required-probe"},
		},
	}
	stale := current
	stale.Baseline = "stale-base"
	stale.Seq = 2
	stale.TestEvidence = &p.CheckTestEvidence{Plan: &p.CheckTestPlan{Reason: "obsolete basis"}}
	oldRun := current
	oldRun.Seq = 1
	oldRun.TestEvidence = &p.CheckTestEvidence{Plan: &p.CheckTestPlan{Reason: "superseded run"}}
	tool := current
	tool.Member = "worker"
	tool.TestEvidence = &p.CheckTestEvidence{Plan: &p.CheckTestPlan{Reason: "outside the project check"}}
	got := projectTestHandoffNotes([]ExecObservation{oldRun, stale, current, tool}, "candidate", "base")
	for _, want := range []string{"local Runner", "shared protocol changed", "shared protocol consumer", "caller-a/sync", "passed", "a-report.json", "migration consumers", "no execution evidence for required-probe", "affected callers", "cv_wait", "Reuse"} {
		if !strings.Contains(got, want) {
			t.Errorf("current test evidence handoff lacks %q:\n%s", want, got)
		}
	}
	for _, invalid := range []string{"obsolete basis", "superseded run", "outside the project check"} {
		if strings.Contains(got, invalid) {
			t.Errorf("stale or unrelated test evidence %q shown:\n%s", invalid, got)
		}
	}
}

func TestReviewerKeepsProjectChecksAcrossUnrelatedCommands(t *testing.T) {
	clean := false
	tm := &team{}
	obs := ExecObservation{Member: "@checks", Entry: "review", Commit: "candidate", Baseline: "base", Dirty: &clean,
		TestEvidence: &p.CheckTestEvidence{Plan: &p.CheckTestPlan{Reason: "the selected caller"}}}
	tm.recordExecObservation(obs)
	for range execObservationKeep + 1 {
		tm.recordExecObservation(ExecObservation{Member: "worker", Entry: "tool", Outcome: "passed"})
	}
	if len(tm.execObservations()) != execObservationKeep {
		t.Fatal("fixture must fill the generic execution observation window")
	}
	if got := projectTestHandoffNotes(tm.projectCheckObservations(), "candidate", "base"); !strings.Contains(got, "the selected caller") {
		t.Fatalf("unchanged review lost its valid check report after unrelated commands: %s", got)
	}
	obs.Commit = "other-candidate"
	tm.recordExecObservation(obs)
	if got := projectTestHandoffNotes(tm.projectCheckObservations(), "candidate", "base"); got != "" {
		t.Fatalf("next candidate's batch must replace the old project check reports: %s", got)
	}
}
