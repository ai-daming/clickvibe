package team

// Wave-2 wiring tests (issue #1021): the configured-check entry derives a
// per-entry toolchain requirement through the shared contract, refuses a
// provably unsatisfiable entry before anything starts, records the actual
// selected tool facts in the evidence report, and runs the shared planner's
// locked-dependency restore as a preflight of the same check identity —
// never as a check result or an exemption.

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/checkenv"
	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv/provision"
)

// stubCheckRequirement replaces the shared requirement derivation seam.
func stubCheckRequirement(t *testing.T, fn func(ctx context.Context, wt string, entry checkenv.Entry) (execprep.Requirement, error)) {
	t.Helper()
	saved := checkEntryRequirement
	checkEntryRequirement = fn
	t.Cleanup(func() { checkEntryRequirement = saved })
}

// stubNPMPlanner replaces the shared locked-dependency planner seam.
func stubNPMPlanner(t *testing.T, fn func(ctx context.Context, wt string, entry checkenv.Entry) ([]string, string, error)) {
	t.Helper()
	saved := lockedNPMInstallPlanner
	lockedNPMInstallPlanner = fn
	t.Cleanup(func() { lockedNPMInstallPlanner = saved })
}

// recordingBuild records every argv/dir a check run constructs and always
// "runs" the given command name, so preparation wiring is observable without
// any real sandbox boundary.
type recordingBuild struct {
	calls []builtCall
	cmd   string
}

type builtCall struct {
	argv []string
	dir  string
}

func (b *recordingBuild) isolated(ctx context.Context, argv []string, dir string, writable, env []string, duplex bool) (*exec.Cmd, func() error, error) {
	// Version-snapshot bookkeeping also travels through the boundary; it is
	// not a construction of the check or its preflight, so it runs for real
	// and stays out of the recorded calls.
	if len(argv) > 0 && argv[0] == "git" {
		return exec.CommandContext(ctx, argv[0], argv[1:]...), func() error { return nil }, nil
	}
	b.calls = append(b.calls, builtCall{argv: append([]string(nil), argv...), dir: dir})
	return exec.CommandContext(ctx, b.cmd), func() error { return nil }, nil
}

// capturingJournal keeps the final report body of each evidence record so a
// test can assert the recorded tool and preflight facts.
type capturingJournal struct {
	EvidenceJournal
	reports []checkReport
}

func (capturingJournal) EvidenceBegin(EvidenceIdent) error                    { return nil }
func (capturingJournal) EvidenceDir(EvidenceIdent) string                     { return "" }
func (capturingJournal) EvidenceFragment(EvidenceIdent, string, []byte) error { return nil }

func (j *capturingJournal) EvidenceRecord(rec EvidenceRecord) {
	if b, ok := rec.Bodies["bodies/report.json"]; ok {
		var r checkReport
		if json.Unmarshal([]byte(b), &r) == nil {
			j.reports = append(j.reports, r)
		}
	}
}

// hermeticHostPath leads PATH with a controlled fake host bin dir whose
// node reports the built-in default release, so the host-selection path is
// deterministic: an incompatible or absent host node (as on a hosted CI
// runner) must never turn these boundary fixtures into a provisioning
// attempt. Existing system entries stay on PATH so the stub boundary's
// placeholders (true/false) still resolve.
func hermeticHostPath(t *testing.T) string {
	t.Helper()
	binDir := filepath.Join(t.TempDir(), "host-bin")
	fakeHostBin(t, binDir, "node", "v"+execprep.DefaultNodeVersion)
	if err := os.WriteFile(filepath.Join(binDir, "npm"), []byte("#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo 11.20.0; fi\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return binDir
}

// hermeticHostRequirement pins each managed family to the host's probed
// actual, so the real-run restore fixtures exercise the true planner and
// the true npm restore with whatever compatible host node is present —
// without depending on the host matching the built-in default release.
func hermeticHostRequirement(t *testing.T) {
	t.Helper()
	// Keep the selected runtime on PATH without inheriting unrelated host
	// launchers. On macOS a denied PATH entry can stop libuv's shell lookup.
	if node, err := exec.LookPath("node"); err == nil {
		t.Setenv("PATH", strings.Join([]string{filepath.Dir(node), "/usr/bin", "/bin"}, string(os.PathListSeparator)))
	}
	stubCheckRequirement(t, func(ctx context.Context, wt string, entry checkenv.Entry) (execprep.Requirement, error) {
		return func(tool toolenv.Tool, actual string) (execprep.Constraint, bool) {
			if tool == toolenv.Node && actual != "" {
				return execprep.Constraint{Version: actual, Exact: true}, true
			}
			return execprep.Constraint{}, false
		}, nil
	})
}

func npmFixtureContext(t *testing.T, npm string) context.Context {
	t.Helper()
	if runtime.GOOS != "darwin" {
		return context.Background()
	}
	// A distribution's npm launcher loads its adjacent package payload.
	// Authorize that fixture dependency through the real read-grant path.
	entry, err := filepath.EvalSymlinks(npm)
	if err != nil {
		t.Fatal(err)
	}
	return withToolReadGrants(context.Background(), nil, filepath.Dir(filepath.Dir(entry)))
}

func wave2Team(base string) (*team, string) {
	tk := &team{dir: filepath.Join(base, "claim"), cachePath: "", sink: &memSink{}}
	tk.job.Project.Checks = [][]string{{"npm", "test"}}
	return tk, filepath.Join(base, "work")
}

// TestCheckEntryRequirementPinsManagedRelease: a hard exact pin from the
// copy's declared facts selects that exact release through the shared
// preparation — driven through the production checks loop, the shared phase
// also used by merge-queue verification and formal reviews — and the actual
// selection is recorded as the check's tool evidence.
func TestCheckEntryRequirementPinsManagedRelease(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("this fixture drives the Unix sandbox boundary helpers")
	}
	clearToolchainTestEnv(t)
	t.Setenv("PATH", "")
	base := t.TempDir()
	cachePath := filepath.Join(base, "go-build")
	root := ensureToolsLayout(t, cachePath)
	spec := toolenv.Spec{Tool: toolenv.Node, Version: "26.9.9"}
	release := writeFakeRelease(t, root, spec, "#!/bin/sh\necho pinned-release-marker\n")
	stubProvision(t, func(ctx context.Context, layout gocache.Layout, got toolenv.Spec) (*provision.Installation, error) {
		if got != spec {
			t.Fatalf("Acquire spec = %+v, want the pinned %+v", got, spec)
		}
		return &provision.Installation{Dir: release}, nil
	})
	stubCheckRequirement(t, func(ctx context.Context, wt string, entry checkenv.Entry) (execprep.Requirement, error) {
		if entry.Index != 0 || len(entry.Argv) != 2 || entry.Argv[0] != "node" {
			t.Fatalf("requirement derivation entry = %+v", entry)
		}
		return func(tool toolenv.Tool, actual string) (execprep.Constraint, bool) {
			if tool == toolenv.Node {
				return execprep.Constraint{Version: "26.9.9", Exact: true}, true
			}
			return execprep.Constraint{}, false
		}, nil
	})
	tk, wt := wave2Team(base)
	tk.job.Project.Checks = [][]string{{"node", "check.js"}}
	if err := os.MkdirAll(tk.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wt, 0o700); err != nil {
		t.Fatal(err)
	}
	tk.cachePath = cachePath
	tk.models.TimeoutSeconds = 30
	defer tk.releaseCacheLease()
	if err := tk.checks(context.Background(), wt, "queue-verify"); err != nil {
		t.Fatalf("configured check phase failed: %v", err)
	}
	if !strings.Contains(tk.checksDesc, "pinned-release-marker") {
		t.Fatalf("checks phase did not run the pinned managed release: %q", tk.checksDesc)
	}
}

// TestCheckRequirementConflictRefusesStart: a provably unsatisfiable entry
// (typed derivation error) fails before anything starts — the boundary is
// never constructed and the record is a pre-start failure, never an exit.
func TestCheckRequirementConflictRefusesStart(t *testing.T) {
	clearToolchainTestEnv(t)
	base := t.TempDir()
	conflict := errors.New("checkenv: two hard exact pins for node have an empty intersection (.node-version: 26.0.0, package.json engines: 26.27.0)")
	stubCheckRequirement(t, func(ctx context.Context, wt string, entry checkenv.Entry) (execprep.Requirement, error) {
		return nil, conflict
	})
	tk, wt := wave2Team(base)
	if err := os.MkdirAll(tk.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wt, 0o700); err != nil {
		t.Fatal(err)
	}
	// Unit level: the run carries the typed refusal and the boundary is
	// never constructed.
	build := &recordingBuild{cmd: "true"}
	journal := &capturingJournal{}
	ident := EvidenceIdent{Kind: EvidenceCheck, Session: "s", Member: "@checks", Seq: 1}
	meta := checkEvidenceRun{Index: 0, Phase: "review", RequirementErr: conflict}
	_, err := tk.runCheckEvidenceWith(build.isolated, context.Background(), []string{"npm", "test"}, wt, journal, ident, meta)
	if err == nil || !strings.Contains(err.Error(), "toolchain requirement") {
		t.Fatalf("conflicting requirement must refuse the start with its cause, got %v", err)
	}
	if len(build.calls) != 0 {
		t.Fatalf("the boundary must never be constructed for a refused entry: %+v", build.calls)
	}
	if len(journal.reports) != 1 || journal.reports[0].Outcome != CheckStartFailed {
		t.Fatalf("refused start must be a start_failed record: %+v", journal.reports)
	}
	if r := journal.reports[0]; r.Started == nil || *r.Started || r.ExitCode != nil {
		t.Fatalf("refused start must carry no exit status: %+v", r)
	}
	// Loop level: the production checks phase derives the requirement per
	// entry from the current copy and refuses there too.
	tk.models.TimeoutSeconds = 30
	if err := tk.checks(context.Background(), wt, "review"); err == nil || !strings.Contains(err.Error(), "toolchain requirement") {
		t.Fatalf("checks loop must refuse a conflicting entry, got %v", err)
	}
}

// TestCheckMissingToolchainIsStartFailure: with no host binary and no
// managed cache the missing prerequisite is a typed pre-start failure —
// distinct from any real command exit and never an environment pass.
func TestCheckMissingToolchainIsStartFailure(t *testing.T) {
	clearToolchainTestEnv(t)
	t.Setenv("PATH", "")
	base := t.TempDir()
	tk, wt := wave2Team(base)
	build := &recordingBuild{cmd: "true"}
	journal := &capturingJournal{}
	ident := EvidenceIdent{Kind: EvidenceCheck, Session: "s", Member: "@checks", Seq: 1}
	meta := checkEvidenceRun{Index: 0, Phase: "review"}
	_, err := tk.runCheckEvidenceWith(build.isolated, context.Background(), []string{"npm", "test"}, wt, journal, ident, meta)
	if err == nil {
		t.Fatalf("missing toolchain must fail the check start")
	}
	var missing *execprep.MissingError
	if !errors.As(err, &missing) {
		t.Fatalf("missing prerequisite must stay typed, got %T: %v", err, err)
	}
	if missing.Stage != execprep.StageCache {
		t.Fatalf("missing stage = %s, want %s", missing.Stage, execprep.StageCache)
	}
	if len(build.calls) != 0 {
		t.Fatalf("nothing may start for a missing prerequisite: %+v", build.calls)
	}
	if len(journal.reports) != 1 || journal.reports[0].Outcome != CheckStartFailed {
		t.Fatalf("missing prerequisite must be a start_failed record: %+v", journal.reports)
	}
}

// TestCheckPreflightRunsRestoreFirst: the planner's locked restore runs as
// the first boundary construction of the same check identity, in the entry's
// directory, and its real outcome is recorded before the configured check
// itself runs.
func TestCheckPreflightRunsRestoreFirst(t *testing.T) {
	clearToolchainTestEnv(t)
	hermeticHostPath(t)
	base := t.TempDir()
	tk, wt := wave2Team(base)
	tk.cachePath = ""
	defer tk.releaseCacheLease()
	stubNPMPlanner(t, func(ctx context.Context, wt string, entry checkenv.Entry) ([]string, string, error) {
		if entry.Index != 0 || entry.Dir != "." {
			t.Fatalf("planner entry = %+v", entry)
		}
		return []string{"npm", "ci", "--ignore-scripts"}, wt, nil
	})
	build := &recordingBuild{cmd: "true"}
	journal := &capturingJournal{}
	ident := EvidenceIdent{Kind: EvidenceCheck, Session: "s", Member: "@checks", Seq: 1}
	meta := checkEvidenceRun{Index: 0, Phase: "review"}
	if _, err := tk.runCheckEvidenceWith(build.isolated, context.Background(), []string{"npm", "test"}, wt, journal, ident, meta); err != nil {
		t.Fatalf("check after restore failed: %v", err)
	}
	if len(build.calls) != 2 {
		t.Fatalf("build calls = %d, want restore then check", len(build.calls))
	}
	if !sameArgv(build.calls[0].argv[1:], []string{"ci", "--ignore-scripts"}) || filepath.Base(build.calls[0].argv[0]) != "npm" || build.calls[0].dir != wt {
		t.Fatalf("first construction must be the restore in the entry dir: %+v", build.calls[0])
	}
	if !sameArgv(build.calls[1].argv[1:], []string{"test"}) || filepath.Base(build.calls[1].argv[0]) != "npm" {
		t.Fatalf("second construction must be the configured check: %+v", build.calls[1])
	}
	if len(journal.reports) != 1 {
		t.Fatalf("evidence records = %d, want 1", len(journal.reports))
	}
	pf := journal.reports[0].Preflight
	if pf == nil || pf.Outcome != CheckPassed || pf.ExitCode == nil || *pf.ExitCode != 0 {
		t.Fatalf("restore outcome not recorded as passed: %+v", pf)
	}
	if !strings.Contains(pf.Command, "npm ci --ignore-scripts") {
		t.Fatalf("restore command not recorded: %+v", pf)
	}
	// The actual tool facts are recorded: the host npm served both the
	// restore and the check, and the evidence names the absolute entry.
	tools := journal.reports[0].Tools
	if len(tools) == 0 || tools[0].Tool != "node" || tools[0].Source != execprep.SourceHost || !filepath.IsAbs(tools[0].Entry) {
		t.Fatalf("recorded tool facts wrong: %+v", tools)
	}
}

// TestCheckPreflightPlannedEntrySkipsRestore: when the planner proves the
// current lock installed it returns the entry unchanged, and no extra
// construction happens.
func TestCheckPreflightPlannedEntrySkipsRestore(t *testing.T) {
	clearToolchainTestEnv(t)
	hermeticHostPath(t)
	base := t.TempDir()
	tk, wt := wave2Team(base)
	defer tk.releaseCacheLease()
	stubNPMPlanner(t, func(ctx context.Context, wt string, entry checkenv.Entry) ([]string, string, error) {
		return append([]string(nil), entry.Argv...), "", nil
	})
	build := &recordingBuild{cmd: "true"}
	journal := &capturingJournal{}
	ident := EvidenceIdent{Kind: EvidenceCheck, Session: "s", Member: "@checks", Seq: 1}
	meta := checkEvidenceRun{Index: 0, Phase: "review"}
	if _, err := tk.runCheckEvidenceWith(build.isolated, context.Background(), []string{"npm", "test"}, wt, journal, ident, meta); err != nil {
		t.Fatalf("check failed: %v", err)
	}
	if len(build.calls) != 1 || journal.reports[0].Preflight != nil {
		t.Fatalf("a proved copy must not run a restore: calls=%+v report=%+v", build.calls, journal.reports[0].Preflight)
	}
}

// TestCheckPreflightFailureFailsCheck: a real restore exit failure fails the
// check before it starts, is recorded with its real exit code and command,
// and never masks into an environment success or a check pass.
func TestCheckPreflightFailureFailsCheck(t *testing.T) {
	clearToolchainTestEnv(t)
	hermeticHostPath(t)
	base := t.TempDir()
	tk, wt := wave2Team(base)
	defer tk.releaseCacheLease()
	stubNPMPlanner(t, func(ctx context.Context, wt string, entry checkenv.Entry) ([]string, string, error) {
		return []string{"npm", "ci", "--ignore-scripts"}, wt, nil
	})
	build := &recordingBuild{cmd: "false"}
	journal := &capturingJournal{}
	ident := EvidenceIdent{Kind: EvidenceCheck, Session: "s", Member: "@checks", Seq: 1}
	meta := checkEvidenceRun{Index: 0, Phase: "review"}
	_, err := tk.runCheckEvidenceWith(build.isolated, context.Background(), []string{"npm", "test"}, wt, journal, ident, meta)
	if err == nil || !strings.Contains(err.Error(), "preflight") {
		t.Fatalf("restore failure must fail the check naming the preflight, got %v", err)
	}
	if len(build.calls) != 1 {
		t.Fatalf("the configured check must not start after a failed restore: %+v", build.calls)
	}
	pf := journal.reports[0].Preflight
	if pf == nil || pf.Outcome != CheckFailed || pf.ExitCode == nil || *pf.ExitCode != 1 {
		t.Fatalf("restore failure not recorded with its real exit: %+v", pf)
	}
	if journal.reports[0].Outcome != CheckFailed {
		t.Fatalf("run outcome must stay failed: %+v", journal.reports[0])
	}
}

// TestCheckPreflightUnexpectedCommandRefused: the planner's automatic
// preflight may only be the locked npm restore form; anything else is a
// bounded refusal before anything starts.
func TestCheckPreflightUnexpectedCommandRefused(t *testing.T) {
	clearToolchainTestEnv(t)
	hermeticHostPath(t)
	base := t.TempDir()
	tk, wt := wave2Team(base)
	defer tk.releaseCacheLease()
	stubNPMPlanner(t, func(ctx context.Context, wt string, entry checkenv.Entry) ([]string, string, error) {
		return []string{"curl", "http://example.invalid/setup.sh"}, wt, nil
	})
	build := &recordingBuild{cmd: "true"}
	journal := &capturingJournal{}
	ident := EvidenceIdent{Kind: EvidenceCheck, Session: "s", Member: "@checks", Seq: 1}
	meta := checkEvidenceRun{Index: 0, Phase: "review"}
	_, err := tk.runCheckEvidenceWith(build.isolated, context.Background(), []string{"npm", "test"}, wt, journal, ident, meta)
	if err == nil || !strings.Contains(err.Error(), "unexpected command") {
		t.Fatalf("a non-restore preflight must be refused, got %v", err)
	}
	if len(build.calls) != 0 {
		t.Fatalf("nothing may start for a refused preflight: %+v", build.calls)
	}
}

// TestCheckPreflightDirOutsideCheckoutRefused: a planner directory outside
// the copy never widens the sandbox boundary.
func TestCheckPreflightDirOutsideCheckoutRefused(t *testing.T) {
	clearToolchainTestEnv(t)
	hermeticHostPath(t)
	base := t.TempDir()
	tk, wt := wave2Team(base)
	defer tk.releaseCacheLease()
	outside := filepath.Join(base, "elsewhere")
	stubNPMPlanner(t, func(ctx context.Context, wt string, entry checkenv.Entry) ([]string, string, error) {
		return []string{"npm", "ci", "--ignore-scripts"}, outside, nil
	})
	build := &recordingBuild{cmd: "true"}
	journal := &capturingJournal{}
	ident := EvidenceIdent{Kind: EvidenceCheck, Session: "s", Member: "@checks", Seq: 1}
	meta := checkEvidenceRun{Index: 0, Phase: "review"}
	_, err := tk.runCheckEvidenceWith(build.isolated, context.Background(), []string{"npm", "test"}, wt, journal, ident, meta)
	if err == nil || !strings.Contains(err.Error(), "outside the checkout") {
		t.Fatalf("a preflight outside the copy must be refused, got %v", err)
	}
	if len(build.calls) != 0 {
		t.Fatalf("nothing may start for a refused preflight: %+v", build.calls)
	}
}

// TestExecShellRequirementSeesFreshDeclaration: a member shell command
// (cv_exec) derives its toolchain requirement fresh from the current copy on
// every invocation. One invocation writes the marker; the declaration then
// changes; the later invocation runs the newly selected release while the
// marker proves each command actually executed exactly once — no replay of
// the first run and no stale selection.
func TestExecShellRequirementSeesFreshDeclaration(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("this fixture drives the Unix sandbox boundary helpers")
	}
	clearToolchainTestEnv(t)
	t.Setenv("PATH", "")
	base := t.TempDir()
	cachePath := filepath.Join(base, "go-build")
	root := ensureToolsLayout(t, cachePath)
	v1 := toolenv.Spec{Tool: toolenv.Node, Version: "26.9.9"}
	v2 := toolenv.Spec{Tool: toolenv.Node, Version: "26.8.8"}
	r1 := writeFakeRelease(t, root, v1, "#!/bin/sh\nexec /bin/sh \"$@\"\n")
	r2 := writeFakeRelease(t, root, v2, "#!/bin/sh\nexec /bin/sh \"$@\"\n")
	stubProvision(t, func(ctx context.Context, layout gocache.Layout, got toolenv.Spec) (*provision.Installation, error) {
		switch got {
		case v1:
			return &provision.Installation{Dir: r1}, nil
		case v2:
			return &provision.Installation{Dir: r2}, nil
		}
		t.Fatalf("Acquire spec = %+v, want one of the declared pins", got)
		return nil, nil
	})
	tk := &team{dir: filepath.Join(base, "claim"), cachePath: cachePath, sink: &memSink{}}
	wt := filepath.Join(base, "work")
	if err := os.MkdirAll(tk.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wt, 0o700); err != nil {
		t.Fatal(err)
	}
	defer tk.releaseCacheLease()
	// The requirement is derived from the copy's live .node-version on every
	// invocation — the shared contract stubbed at its seam; the file is the
	// declaration the real derivation reads.
	pin := "26.9.9"
	stubCheckRequirement(t, func(ctx context.Context, wt string, entry checkenv.Entry) (execprep.Requirement, error) {
		data, err := os.ReadFile(filepath.Join(wt, ".node-version"))
		if err != nil {
			t.Fatalf("read .node-version: %v", err)
		}
		v := strings.TrimSpace(string(data))
		return func(tool toolenv.Tool, actual string) (execprep.Constraint, bool) {
			if tool == toolenv.Node {
				return execprep.Constraint{Version: v, Exact: true}, true
			}
			return execprep.Constraint{}, false
		}, nil
	})
	env, err := tk.memberEnv(&member{id: "dev"})
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(wt, "marker.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho run >> marker\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, ".node-version"), []byte(pin+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	argv := []string{"node", "marker.sh"}
	// Invocation 1: creates the marker under the first pin's release.
	if _, _, _, err := tk.runExecEvidence(context.Background(), argv, wt, env, nil, EvidenceIdent{Member: "dev"}, strings.Join(argv, " "), nil, nil); err != nil {
		t.Fatalf("first shell invocation failed: %v", err)
	}
	marker := filepath.Join(wt, "marker")
	data, err := os.ReadFile(marker)
	if err != nil || strings.Count(string(data), "run\n") != 1 {
		t.Fatalf("first invocation must create the marker exactly once: %q %v", data, err)
	}
	// Intervening declaration change: the copy now pins the other release.
	pin = "26.8.8"
	if err := os.WriteFile(filepath.Join(wt, ".node-version"), []byte(pin+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Invocation 2: the fresh derivation must select the new release; the
	// marker gains its own single line — the first run was not replayed.
	if _, _, _, err := tk.runExecEvidence(context.Background(), argv, wt, env, nil, EvidenceIdent{Member: "dev"}, strings.Join(argv, " "), nil, nil); err != nil {
		t.Fatalf("second shell invocation failed: %v", err)
	}
	data, err = os.ReadFile(marker)
	if err != nil || strings.Count(string(data), "run\n") != 2 {
		t.Fatalf("marker must record exactly the two real executions: %q %v", data, err)
	}
}

// TestChecksPhaseFreshCopyZeroDepRunsCheck drives the production checks
// loop (the shared phase of reviewer and queue synthesized copies) on a
// fresh copy with no node_modules: a dependency-free lockfile is trivially
// proven, so the planner returns the entry unchanged, no restore runs, and
// the configured npm test runs directly.
func TestChecksPhaseFreshCopyZeroDepRunsCheck(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("this fixture drives the Unix sandbox boundary helpers")
	}
	// Hermetic on an incompatible host (hosted CI): the real restore and
	// check run with the host's own node/npm, pinned at the shared
	// requirement seam to the probed actual — version selection itself is
	// covered by the dedicated toolchain tests above.
	clearToolchainTestEnv(t)
	hermeticHostRequirement(t)
	npm, err := exec.LookPath("npm")
	if err != nil {
		t.Skip("no host npm for the real restore run")
	}
	ctx := npmFixtureContext(t, npm)
	base := t.TempDir()
	tk := &team{dir: filepath.Join(base, "claim"), sink: &memSink{}}
	wt := filepath.Join(base, "work")
	if err := os.MkdirAll(wt, 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(wt, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// A dependency-free lockfile v3 project: the planner proves the state
	// trivially and returns the entry unchanged, so the check runs without
	// any automatic restore.
	write("package.json", `{"name":"cv-restore-fixture","version":"1.0.0","lockfileVersion":3,"scripts":{"test":"echo restored-check-marker"},"dependencies":{}}`)
	write("package-lock.json", `{"name":"cv-restore-fixture","version":"1.0.0","lockfileVersion":3,"requires":true,"packages":{"":{"name":"cv-restore-fixture","version":"1.0.0","dependencies":{}}}}`)
	// Use the sandbox's system shell directly. npm's default searches
	// parent node_modules bins that sit outside this fixture's read grants.
	tk.job.Project.Checks = [][]string{{"npm", "test", "--script-shell=/bin/sh"}}
	tk.models.TimeoutSeconds = 120
	defer tk.releaseCacheLease()
	if err := tk.checks(ctx, wt, "queue-verify"); err != nil {
		t.Fatalf("fresh-copy checks phase failed: %v", err)
	}
	if !strings.Contains(tk.checksDesc, "restored-check-marker") {
		t.Fatalf("configured check did not run after the restore: %q", tk.checksDesc)
	}
	// No automatic restore ran for the trivially proven copy.
	if _, err := os.Stat(filepath.Join(wt, "node_modules")); !os.IsNotExist(err) {
		t.Fatalf("a trivially proven copy must not gain an automatic install: %v", err)
	}
	// Running the phase again keeps running the check unchanged.
	if err := tk.checks(ctx, wt, "queue-verify"); err != nil {
		t.Fatalf("second checks phase failed: %v", err)
	}
	if !strings.Contains(tk.checksDesc, "restored-check-marker") {
		t.Fatalf("second run lost the check: %q", tk.checksDesc)
	}
}

// Controlled local npm registry for the real team-side restore end-to-end
// (mirrors the execprep planner fixture: no live registry access).
func writeFakeNPMPackage(t *testing.T, name, version string) ([]byte, string) {
	t.Helper()
	manifest := []byte(fmt.Sprintf(`{"name":%q,"version":%q,"main":"index.js"}`, name, version))
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	add := func(name string, data []byte) {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(data))}); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write(data)
	}
	add("package/package.json", manifest)
	add("package/index.js", []byte("module.exports = 1;\n"))
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha512.Sum512(buf.Bytes())
	return buf.Bytes(), "sha512-" + base64.StdEncoding.EncodeToString(sum[:])
}

// TestChecksPhaseFreshCopyLockedRestoreRealRegistry drives the production
// checks loop on a fresh synthesized copy with one locked registry package:
// the real planner plans the restore, real npm ci --ignore-scripts runs as
// the preflight of the same check identity against the controlled local
// registry, and the configured npm test then runs against the restored tree.
func TestChecksPhaseFreshCopyLockedRestoreRealRegistry(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("this fixture drives the Unix sandbox boundary helpers")
	}
	// The real planner, the controlled local registry and the real npm
	// restore stay untouched; only the release requirement is pinned to the
	// host's probed actual so an incompatible host node (hosted CI) cannot
	// divert the fixture into managed provisioning before npm runs.
	clearToolchainTestEnv(t)
	hermeticHostRequirement(t)
	npm, err := exec.LookPath("npm")
	if err != nil {
		t.Skip("no host npm: real restore path unverified here")
	}
	ctx := npmFixtureContext(t, npm)
	files := map[string][]byte{}
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()
	tgz, integrity := writeFakeNPMPackage(t, "cv-fixture-dep", "1.2.3")
	files["/registry/cv-fixture-dep/-/cv-fixture-dep-1.2.3.tgz"] = tgz
	mux.HandleFunc("/", func(w http.ResponseWriter, req *http.Request) {
		data, ok := files[req.URL.Path]
		if !ok {
			http.NotFound(w, req)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(data)
	})
	base := t.TempDir()
	tk := &team{dir: filepath.Join(base, "claim"), sink: &memSink{}}
	wt := filepath.Join(base, "work")
	if err := os.MkdirAll(wt, 0o700); err != nil {
		t.Fatal(err)
	}
	depMeta := map[string]any{
		"version":   "1.2.3",
		"resolved":  srv.URL + "/registry/cv-fixture-dep/-/cv-fixture-dep-1.2.3.tgz",
		"integrity": integrity,
	}
	lock := map[string]any{
		"name": "cv-restore-real", "version": "1.0.0", "lockfileVersion": 3, "requires": true,
		"packages": map[string]any{
			"":                            map[string]any{"name": "cv-restore-real", "version": "1.0.0", "dependencies": map[string]any{"cv-fixture-dep": "1.2.3"}},
			"node_modules/cv-fixture-dep": depMeta,
		},
	}
	pkg := map[string]any{
		"name": "cv-restore-real", "version": "1.0.0",
		"dependencies": map[string]any{"cv-fixture-dep": "1.2.3"},
		"scripts":      map[string]any{"test": "node -e \"require('cv-fixture-dep'); console.log('restored-real-marker')\""},
	}
	for name, content := range map[string]any{"package.json": pkg, "package-lock.json": lock} {
		b, err := json.Marshal(content)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wt, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Use the sandbox's system shell directly. npm's default searches
	// parent node_modules bins that sit outside this fixture's read grants.
	tk.job.Project.Checks = [][]string{{"npm", "test", "--script-shell=/bin/sh"}}
	tk.models.TimeoutSeconds = 300
	defer tk.releaseCacheLease()
	if err := tk.checks(ctx, wt, "queue-verify"); err != nil {
		t.Fatalf("fresh-copy checks phase failed: %v", err)
	}
	if !strings.Contains(tk.checksDesc, "restored-real-marker") {
		t.Fatalf("check did not run against the restored tree: %q", tk.checksDesc)
	}
	if _, err := os.Stat(filepath.Join(wt, "node_modules", ".package-lock.json")); err != nil {
		t.Fatalf("restore did not materialize the install record: %v", err)
	}
}
