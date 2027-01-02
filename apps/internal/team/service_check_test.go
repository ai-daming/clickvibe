package team

// Formal container checks (issue #1221): the focused team-side red/green
// suite. A configured project check whose argv head is the protocol
// service marker opts out of the host sandbox path and runs inside the
// task's isolated formal container set through the trusted backend seam.
// These tests drive that route with a fake injected backend execution and
// assert the shared evidence contract: pre-start failures report the check
// as unexecuted, the engine — never the docker client's exit — is the
// source of the started and exit evidence, the committed tree travels as
// the only payload, the bounded phase and reason survive a timeout, and
// cleanup runs after the command wait on success and on every error path.

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/checkenv"
	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// serviceCheckFixture builds one claim directory with a real git checkout,
// a sink, the production durable evidence journal and the trusted service
// state directory the checks context carries.
func serviceCheckFixture(t *testing.T) (*team, *memSink, *durableJournal, string, string) {
	t.Helper()
	root := t.TempDir()
	repo := initRepoIn(t, root)
	sink := &memSink{repo: repo}
	sink.artifactRoot = t.TempDir()
	stateDir := filepath.Join(root, "service-state")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	tm := &team{
		dir: root, repo: repo, sink: sink, session: "sess-service",
		members: map[string]*member{"@checks": {id: "@checks", role: "system"}},
		inbox:   map[string][]msg{},
	}
	tm.job.Project.Base = "main"
	tm.base = headSHA(t, repo)
	tm.models = protocol.Models{TimeoutSeconds: 30}
	return tm, sink, &durableJournal{t: tm}, repo, stateDir
}

// recordingServiceRun is the fake prepared container run: Command is a real
// local process standing in for the trusted docker client, Result reports
// the configured engine truth, and the event log records the engine read
// and the cleanup order.
type recordingServiceRun struct {
	cmd           *exec.Cmd
	resultStarted bool
	resultExit    int
	resultErr     error
	closeErr      error

	mu     sync.Mutex
	events []string
}

func (r *recordingServiceRun) Command() *exec.Cmd { return r.cmd }

func (r *recordingServiceRun) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, "close")
	return r.closeErr
}

func (r *recordingServiceRun) Result(ctx context.Context) (bool, int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, "result")
	return r.resultStarted, r.resultExit, r.resultErr
}

func (r *recordingServiceRun) eventLog() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.events...)
}

// stubServicePrepare replaces the trusted backend seam: it records exactly
// what the team passed — state directory, declared services, marker-free
// argv and the exported source stream — and hands back the configured run
// or error.
type stubServicePrepare struct {
	mu       sync.Mutex
	prepares int
	stateDir string
	services map[string]protocol.Service
	argv     []string
	source   []byte
	run      *recordingServiceRun
	err      error
}

func (s *stubServicePrepare) prepare(ctx context.Context, stateDir string, services map[string]protocol.Service, argv []string, source io.Reader) (serviceRun, error) {
	s.mu.Lock()
	s.prepares++
	s.stateDir = stateDir
	s.services = services
	s.argv = append([]string(nil), argv...)
	s.mu.Unlock()
	if s.err != nil {
		return nil, s.err
	}
	if source != nil {
		b, _ := io.ReadAll(source)
		s.mu.Lock()
		s.source = b
		s.mu.Unlock()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.run, nil
}

func (s *stubServicePrepare) preparedSource() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.source
}

func stubServicePrepareFor(t *testing.T, s *stubServicePrepare) {
	t.Helper()
	prev := servicePrepare
	servicePrepare = s.prepare
	t.Cleanup(func() { servicePrepare = prev })
}

func serviceCheckMeta(index int, phase, base string, services map[string]protocol.Service) checkEvidenceRun {
	return checkEvidenceRun{Index: index, Phase: phase, Baseline: base, Services: services}
}

func serviceTarMembers(t *testing.T, raw []byte) map[string]string {
	t.Helper()
	if len(raw) == 0 {
		t.Fatalf("the backend received no source stream")
	}
	r := tar.NewReader(bytes.NewReader(raw))
	members := map[string]string{}
	for {
		h, err := r.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("source stream is not a tar archive: %v", err)
		}
		if h.Typeflag == tar.TypeReg {
			b, err := io.ReadAll(r)
			if err != nil {
				t.Fatalf("read %s: %v", h.Name, err)
			}
			members[h.Name] = string(b)
		}
	}
	if len(members) == 0 {
		t.Fatalf("source tar carries no regular files: %d bytes", len(raw))
	}
	return members
}

func TestServiceCheckWithoutStateFailsClosed(t *testing.T) {
	tm, sink, journal, repo, _ := serviceCheckFixture(t)
	stub := &stubServicePrepare{err: errors.New("the backend must never be reached")}
	stubServicePrepareFor(t, stub)
	base := headSHA(t, repo)
	argv := []string{protocol.ServiceCheckMarker, "alpine:3", "sh", "-c", "echo hi"}

	// No team.WithServiceState on the context: the Runner has no trusted
	// service state, so the check has no execution route and must fail
	// closed before anything is prepared.
	out, err := tm.runCheckEvidence(context.Background(), argv, repo, journal, checkEvidenceIdent(1), serviceCheckMeta(0, "review", base, nil))
	if err == nil || !strings.Contains(err.Error(), "service state") {
		t.Fatalf("the check must fail closed without service state, got err=%v out=%q", err, out)
	}
	if stub.calls() != 0 {
		t.Fatalf("the backend must never be reached without service state, calls=%d", stub.calls())
	}
	js, _ := checkEvidenceSummary(t, sink)
	if js.Outcome != CheckStartFailed {
		t.Fatalf("summary outcome = %q, want %q", js.Outcome, CheckStartFailed)
	}
	report := checkEvidenceReport(t, checkEvidenceBody(t, tm, js, "bodies/report.json"))
	if report.Started == nil || *report.Started {
		t.Fatalf("a pre-start failure must report the check as unexecuted: %+v", report.Started)
	}
	if report.ExitCode != nil {
		t.Fatalf("a check that never ran has no exit status: %+v", report.ExitCode)
	}
	if !strings.Contains(report.Cause, "service state") {
		t.Fatalf("report cause must name the closed route: %q", report.Cause)
	}
}

func TestServiceCheckPreparationFailureIsUnexecuted(t *testing.T) {
	tm, sink, journal, repo, stateDir := serviceCheckFixture(t)
	stub := &stubServicePrepare{err: errors.New("runtime unavailable: daemon unreachable")}
	stubServicePrepareFor(t, stub)
	base := headSHA(t, repo)
	services := map[string]protocol.Service{"redis": {Image: "redis:7-alpine"}}
	argv := []string{protocol.ServiceCheckMarker, "alpine:3", "sh", "-c", "echo hi"}
	ctx := WithServiceState(context.Background(), stateDir)

	_, err := tm.runCheckEvidence(ctx, argv, repo, journal, checkEvidenceIdent(1), serviceCheckMeta(0, "review", base, services))
	if err == nil || !strings.Contains(err.Error(), "runtime unavailable") {
		t.Fatalf("preparation failure must travel, got %v", err)
	}
	js, _ := checkEvidenceSummary(t, sink)
	if js.Outcome != CheckStartFailed {
		t.Fatalf("summary outcome = %q, want %q", js.Outcome, CheckStartFailed)
	}
	report := checkEvidenceReport(t, checkEvidenceBody(t, tm, js, "bodies/report.json"))
	if report.Started == nil || *report.Started {
		t.Fatalf("a failed preparation is an unexecuted check: %+v", report.Started)
	}
	leftovers, _ := filepath.Glob(filepath.Join(stateDir, "service-source-*.tar"))
	if len(leftovers) != 0 {
		t.Fatalf("the private export must be cleaned up after a preparation failure: %v", leftovers)
	}
}

func TestServiceCheckPassedCarriesEngineEvidenceAndCleansUp(t *testing.T) {
	tm, sink, journal, repo, stateDir := serviceCheckFixture(t)
	base := headSHA(t, repo)
	// The committed tree is the payload; an uncommitted file must never
	// travel to the container.
	if err := os.WriteFile(filepath.Join(repo, "uncommitted.txt"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "shipped.txt"), []byte("shipped body\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", repo, "add", "shipped.txt").CombinedOutput(); err != nil {
		t.Fatalf("git add: %v\n%s", err, out)
	}
	if out, err := exec.Command("git", "-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "ship").CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v\n%s", err, out)
	}
	base = headSHA(t, repo)

	run := &recordingServiceRun{cmd: exec.Command("sh", "-c", "echo formal-container-ok; echo container-noise >&2"), resultStarted: true, resultExit: 0}
	stub := &stubServicePrepare{run: run}
	stubServicePrepareFor(t, stub)
	services := map[string]protocol.Service{"redis": {Image: "redis:7-alpine"}}
	argv := []string{protocol.ServiceCheckMarker, "alpine:3", "sh", "-c", "echo formal-container-ok"}
	ctx, cancel := context.WithTimeout(WithServiceState(context.Background(), stateDir), 15*time.Second)
	defer cancel()

	out, err := tm.runCheckEvidence(ctx, argv, repo, journal, checkEvidenceIdent(1), serviceCheckMeta(2, "review", base, services))
	if err != nil {
		t.Fatalf("the container check must pass: %v", err)
	}
	if !strings.Contains(out, "formal-container-ok") {
		t.Fatalf("the container stdout must be the returned output: %q", out)
	}
	// The backend received the marker-free argv, the untouched declared
	// service set and the trusted state directory.
	if got := stub.argvSnapshot(); got == nil || strings.Join(got, " ") != strings.Join(argv[1:], " ") {
		t.Fatalf("backend argv = %v, want the marker-free %v", got, argv[1:])
	}
	if len(stub.services) != 1 || stub.services["redis"].Image != "redis:7-alpine" {
		t.Fatalf("declared services must pass through untouched: %+v", stub.services)
	}
	if stub.stateDir != stateDir {
		t.Fatalf("backend state dir = %q, want %q", stub.stateDir, stateDir)
	}
	// The exported payload is the committed tree: the committed file
	// travels, the uncommitted one never does, and no absolute host path
	// leaks into the archive.
	members := serviceTarMembers(t, stub.preparedSource())
	if body, ok := members["shipped.txt"]; !ok || body != "shipped body\n" {
		t.Fatalf("committed file must travel in the export: %v", members)
	}
	if _, ok := members["uncommitted.txt"]; ok {
		t.Fatalf("an uncommitted file must never travel: %v", members)
	}
	for name := range members {
		if filepath.IsAbs(name) || strings.Contains(name, stateDir) || strings.Contains(name, repo) {
			t.Fatalf("host paths must never leak into the export: %q", name)
		}
	}
	// Engine evidence, not the client's exit, is what the record claims.
	js, _ := checkEvidenceSummary(t, sink)
	if js.Outcome != CheckPassed {
		t.Fatalf("summary outcome = %q, want passed", js.Outcome)
	}
	report := checkEvidenceReport(t, checkEvidenceBody(t, tm, js, "bodies/report.json"))
	if report.Started == nil || !*report.Started || report.ExitCode == nil || *report.ExitCode != 0 {
		t.Fatalf("engine evidence wrong: started=%v exit=%v", report.Started, report.ExitCode)
	}
	if report.Commit != base || report.Dirty == nil || !*report.Dirty {
		t.Fatalf("version facts wrong: commit=%q dirty=%v", report.Commit, report.Dirty)
	}
	if len(report.Argv) == 0 || report.Argv[0] != protocol.ServiceCheckMarker {
		t.Fatalf("the record must keep the configured marker argv: %v", report.Argv)
	}
	// The engine state was read before the bounded cleanup released the
	// container group.
	events := run.eventLog()
	if len(events) != 2 || events[0] != "result" || events[1] != "close" {
		t.Fatalf("engine read must precede cleanup, events=%v", events)
	}
	leftovers, _ := filepath.Glob(filepath.Join(stateDir, "service-source-*.tar"))
	if len(leftovers) != 0 {
		t.Fatalf("the private export must be removed after the run: %v", leftovers)
	}
}

// argvSnapshot returns the marker-free argv the fake backend received.
func (s *stubServicePrepare) argvSnapshot() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.argv...)
}

// calls reports how often the team routed a check to the backend seam.
func (s *stubServicePrepare) calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.prepares
}

func TestServiceCheckEngineExitIsTheEvidence(t *testing.T) {
	tm, sink, journal, repo, stateDir := serviceCheckFixture(t)
	base := headSHA(t, repo)
	// The trusted client exits zero — attaching succeeded — while the
	// container's own program failed. Only the engine's exit is evidence.
	run := &recordingServiceRun{cmd: exec.Command("sh", "-c", "exit 0"), resultStarted: true, resultExit: 3}
	stub := &stubServicePrepare{run: run}
	stubServicePrepareFor(t, stub)
	argv := []string{protocol.ServiceCheckMarker, "alpine:3", "sh", "-c", "exit 3"}
	ctx := WithServiceState(context.Background(), stateDir)

	_, err := tm.runCheckEvidence(ctx, argv, repo, journal, checkEvidenceIdent(1), serviceCheckMeta(0, "review", base, nil))
	if err == nil || !strings.Contains(err.Error(), "exit 3") {
		t.Fatalf("the engine exit must fail the check: %v", err)
	}
	js, _ := checkEvidenceSummary(t, sink)
	if js.Outcome != CheckFailed {
		t.Fatalf("summary outcome = %q, want failed", js.Outcome)
	}
	report := checkEvidenceReport(t, checkEvidenceBody(t, tm, js, "bodies/report.json"))
	if report.ExitCode == nil || *report.ExitCode != 3 {
		t.Fatalf("the engine exit code is the evidence: %+v", report.ExitCode)
	}
}

func TestServiceCheckEngineNeverStartedIsUnexecuted(t *testing.T) {
	tm, sink, journal, repo, stateDir := serviceCheckFixture(t)
	base := headSHA(t, repo)
	// The docker client exited zero, but the engine says the container
	// never started: the client's exit must never stand in for execution.
	run := &recordingServiceRun{cmd: exec.Command("sh", "-c", "exit 0"), resultStarted: false, resultExit: 0}
	stub := &stubServicePrepare{run: run}
	stubServicePrepareFor(t, stub)
	argv := []string{protocol.ServiceCheckMarker, "alpine:3", "true"}
	ctx := WithServiceState(context.Background(), stateDir)

	out, err := tm.runCheckEvidence(ctx, argv, repo, journal, checkEvidenceIdent(1), serviceCheckMeta(0, "review", base, nil))
	if err == nil || !strings.Contains(err.Error(), "never started") {
		t.Fatalf("an unstarted container must not pass: err=%v out=%q", err, out)
	}
	js, _ := checkEvidenceSummary(t, sink)
	if js.Outcome != CheckStartFailed {
		t.Fatalf("summary outcome = %q, want %q", js.Outcome, CheckStartFailed)
	}
	report := checkEvidenceReport(t, checkEvidenceBody(t, tm, js, "bodies/report.json"))
	if report.Started == nil || *report.Started {
		t.Fatalf("the engine's not-started fact is the record: %+v", report.Started)
	}
}

func TestServiceCheckTimeoutKeepsBoundedPhaseAndCleansUp(t *testing.T) {
	tm, sink, journal, repo, stateDir := serviceCheckFixture(t)
	tm.launch = journal
	base := headSHA(t, repo)
	ctx, cancel := context.WithTimeout(WithServiceState(t.Context(), stateDir), 4*time.Second)
	defer cancel()
	run := &recordingServiceRun{cmd: exec.CommandContext(ctx, "sleep", "30"), resultStarted: true, resultExit: 0}
	stub := &stubServicePrepare{run: run}
	stubServicePrepareFor(t, stub)
	argv := []string{protocol.ServiceCheckMarker, "alpine:3", "sleep", "5"}
	tm.job.Project.Checks = [][]string{argv}
	tm.job.Project.Services = map[string]protocol.Service{"cache": {Image: "redis:7-alpine"}}

	snapshotRead := false
	build := func(ctx context.Context, argv []string, dir string, writable, env []string, duplex bool) (*exec.Cmd, func() error, error) {
		if len(argv) >= 2 && argv[len(argv)-2] == "rev-parse" && argv[len(argv)-1] == "HEAD" {
			snapshotRead = true
		}
		return sandboxCommand(ctx, argv, dir, writable, env, duplex)
	}
	err := tm.checksWith(build, ctx, repo, "review")
	const timeoutCause = "task services check execution: timeout"
	if err == nil || !strings.Contains(err.Error(), timeoutCause) {
		t.Fatalf("a timed-out container check must keep its execution phase: %v", err)
	}
	if !snapshotRead || !sink.hasEvent("check", timeoutCause) {
		t.Fatalf("the batch must use the supplied snapshot builder and emit the phased failure")
	}
	js, _ := checkEvidenceSummary(t, sink)
	if js.Outcome != CheckTimeout {
		t.Fatalf("summary outcome = %q, want timeout", js.Outcome)
	}
	if !strings.Contains(js.Cause, "timeout") {
		t.Fatalf("the bounded cause must keep the timeout reason: %q", js.Cause)
	}
	report := checkEvidenceReport(t, checkEvidenceBody(t, tm, js, "bodies/report.json"))
	if report.Commit != base || report.TimeoutMS == nil || *report.TimeoutMS <= 0 {
		t.Fatalf("the observed commit and bounded timeout budget must be recorded: %+v", report)
	}
	events := run.eventLog()
	if len(events) == 0 || events[len(events)-1] != "close" {
		t.Fatalf("the container group must still be released after a timeout, events=%v", events)
	}
	leftovers, _ := filepath.Glob(filepath.Join(stateDir, "service-source-*.tar"))
	if len(leftovers) != 0 {
		t.Fatalf("the private export must be cleaned up on timeout: %v", leftovers)
	}
}

func TestServiceChecksRouteSkipsHostDerivation(t *testing.T) {
	tm, _, _, _, stateDir := serviceCheckFixture(t)
	// The host toolchain derivation is a legacy-check fact: a formal
	// container check resolves nothing on the host and its sibling legacy
	// entry keeps deriving.
	var derived []int
	prev := checkEntryRequirement
	checkEntryRequirement = func(ctx context.Context, wt string, entry checkenv.Entry) (execprep.Requirement, error) {
		derived = append(derived, entry.Index)
		return nil, nil
	}
	t.Cleanup(func() { checkEntryRequirement = prev })
	tm.job.Project.Checks = [][]string{
		{protocol.ServiceCheckMarker, "alpine:3", "true"},
		{"true"},
	}
	tm.job.Project.Services = map[string]protocol.Service{"cache": {Image: "redis:7-alpine"}}
	stub := &stubServicePrepare{run: &recordingServiceRun{cmd: exec.Command("sh", "-c", "exit 0"), resultStarted: true, resultExit: 0}}
	stubServicePrepareFor(t, stub)
	ctx := WithServiceState(context.Background(), stateDir)

	if err := tm.checks(ctx, tm.repo, "review"); err != nil {
		t.Fatalf("checks: %v", err)
	}
	if len(derived) != 1 || derived[0] != 1 {
		t.Fatalf("host derivation must stay with the legacy entry only, derived=%v", derived)
	}
	if stub.calls() != 1 {
		t.Fatalf("the service entry must route through the backend once, calls=%d", stub.calls())
	}
}

func TestServiceChecksNeverStartCheckHome(t *testing.T) {
	tm, _, _, _, stateDir := serviceCheckFixture(t)
	// A service-only batch must never prepare a host HOME: pointing tm.dir
	// at a regular file makes startCheckHome fail loudly if it is reached.
	blocked := filepath.Join(tm.dir, "not-a-directory")
	if err := os.WriteFile(blocked, []byte("blocked"), 0o600); err != nil {
		t.Fatal(err)
	}
	tm.dir = blocked
	tm.job.Project.Checks = [][]string{{protocol.ServiceCheckMarker, "alpine:3", "true"}}
	tm.job.Project.Services = map[string]protocol.Service{"cache": {Image: "redis:7-alpine"}}
	stub := &stubServicePrepare{run: &recordingServiceRun{cmd: exec.Command("sh", "-c", "exit 0"), resultStarted: true, resultExit: 0}}
	stubServicePrepareFor(t, stub)
	ctx := WithServiceState(context.Background(), stateDir)

	if err := tm.checks(ctx, tm.repo, "review"); err != nil {
		t.Fatalf("checks: %v", err)
	}
	if stub.calls() != 1 {
		t.Fatalf("the single service entry must route through the backend once, calls=%d", stub.calls())
	}
}

func TestServiceCheckValidateServicesGatesBeforeExecuting(t *testing.T) {
	tm, sink, _, _, stateDir := serviceCheckFixture(t)
	// The marker entry without any declared service is refused by the
	// project's own validation before any check executes.
	tm.job.Project.Checks = [][]string{{protocol.ServiceCheckMarker, "alpine:3", "true"}}
	stub := &stubServicePrepare{err: errors.New("the backend must never be reached")}
	stubServicePrepareFor(t, stub)
	ctx := WithServiceState(context.Background(), stateDir)

	err := tm.checks(ctx, tm.repo, "review")
	if err == nil || !strings.Contains(err.Error(), "services") {
		t.Fatalf("the service declaration gate must refuse the run: %v", err)
	}
	if stub.calls() != 0 {
		t.Fatalf("nothing may execute past a refused declaration, calls=%d", stub.calls())
	}
	for _, kind := range sink.kinds() {
		if kind == "check" {
			t.Fatalf("no check event may exist when the declaration is refused")
		}
	}
}
