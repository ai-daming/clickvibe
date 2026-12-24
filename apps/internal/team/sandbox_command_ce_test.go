package team

// Failure-path and boundary-contract tests for the Windows Runner stage-2
// unified sandbox launch (#904 C, #906 E). Private Git and project checks
// build their commands through the team-unified sandboxCommand boundary and
// must honor its waitStarted contract: an inner launch failure after a
// successful outer Start is cancelled, reaped, and reported as a launch
// failure — never as git's "not an ancestor" exit code 1, never as a passed
// check, and never left as a lingering process. Every fixture runs on
// Windows as an ordinary user: the only commands are git and this test
// binary itself.

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// stage2ProbeMarker marks a self-launched probe subprocess. A positional
// argument (never a flag) keeps the go-test flag parser untouched.
const stage2ProbeMarker = "stage2-inner-launch-probe"

// TestStage2InnerLaunchProbe is the self-launch target for inner-launch
// failure stubs: under the marker it stays alive until the owning entry
// cancels and reaps it; in the normal suite it returns immediately.
func TestStage2InnerLaunchProbe(t *testing.T) {
	for _, a := range os.Args {
		if a == stage2ProbeMarker {
			select {} // held alive until the owning test cancels it
		}
	}
}

// stage2GitEnv isolates the fixture git from the host's Git configuration:
// no global or system config file participates in any fixture command.
func stage2GitEnv(t *testing.T) []string {
	t.Helper()
	return append(os.Environ(),
		"GIT_CONFIG_GLOBAL="+filepath.Join(t.TempDir(), "git-config"),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
		"GIT_TERMINAL_PROMPT=0")
}

// stage2Git runs one host git command for fixture setup and fails the test
// on a nonzero exit.
func stage2Git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Dir = dir
	cmd.Env = stage2GitEnv(t)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

// stage2SelfCommand builds this test binary as an external command.
func stage2SelfCommand(t *testing.T, ctx context.Context, args ...string) *exec.Cmd {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return commandContext(ctx, exe, args...)
}

// stage2InstantCheckArgv is a portable check command: this test binary held
// to the probe test, which without the marker exits zero immediately.
func stage2InstantCheckArgv(t *testing.T) []string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return []string{exe, "-test.run=^TestStage2InnerLaunchProbe$"}
}

// stage2PrivateFixture builds the trusted repository and a private worker
// clone detached at the baseline, the way tm.worktree does in production,
// without starting any session.
func stage2PrivateFixture(t *testing.T) (repo, wt, base string) {
	t.Helper()
	repo = initRepoIn(t, t.TempDir())
	base = headSHA(t, repo)
	wt = filepath.Join(t.TempDir(), "wt")
	stage2Git(t, "", "clone", "--shared", "--no-checkout", "--", repo, wt)
	if err := preparePrivateRepo(t.Context(), repo, wt, base); err != nil {
		t.Fatalf("prepare private clone: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(wt) })
	return repo, wt, base
}

// stage2Commit records one commit in the trusted repository (outside the
// private clone), the way an advanced baseline or a second worker would.
func stage2Commit(t *testing.T, repo, name, content string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(repo, filepath.Dir(name)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	stage2Git(t, repo, "add", "-A")
	stage2Git(t, repo, "commit", "-qm", "stage2: "+name)
	return headSHA(t, repo)
}

// stage2SandboxBuildError makes the boundary refuse to build the command
// with the same filesystem isolation prefix the production boundary uses.
func stage2SandboxBuildError(cause string) isolatedCommand {
	return func(context.Context, []string, string, []string, []string, bool) (*exec.Cmd, func() error, error) {
		return nil, nil, errors.New("filesystem isolation: " + cause)
	}
}

// stage2SandboxInnerStartFailure returns a real, startable command (this
// test binary held alive under the probe marker) whose inner launch reports
// failure, and remembers the command so the test can observe that the entry
// cancelled and reaped it.
func stage2SandboxInnerStartFailure(t *testing.T, started **exec.Cmd) isolatedCommand {
	return func(ctx context.Context, _ []string, _ string, _ []string, _ []string, _ bool) (*exec.Cmd, func() error, error) {
		cmd := stage2SelfCommand(t, ctx, "-test.run=^TestStage2InnerLaunchProbe$", stage2ProbeMarker)
		configureProcessGroup(cmd)
		*started = cmd
		return cmd, func() error { return errors.New("inner command failed to start: injected") }, nil
	}
}

// stage2SandboxCapture passes the original argv, dir and env through to a
// plain command and records the boundary-level facts for assertions.
func stage2SandboxCapture(captured *[][]string, dirs *[]string, writables *[][]string, envs *[][]string, duplexes *[]bool) isolatedCommand {
	return func(ctx context.Context, argv []string, dir string, writable, env []string, duplex bool) (*exec.Cmd, func() error, error) {
		*captured = append(*captured, append([]string(nil), argv...))
		*dirs = append(*dirs, dir)
		*writables = append(*writables, append([]string(nil), writable...))
		*envs = append(*envs, append([]string(nil), env...))
		*duplexes = append(*duplexes, duplex)
		cmd := commandContext(ctx, argv[0], argv[1:]...)
		cmd.Dir = dir
		cmd.Env = env
		return cmd, func() error { return nil }, nil
	}
}

const stage2StderrProbeMarker = "stage2-inner-launch-stderr-probe"

// TestStage2InnerLaunchStderrProbe is the self-launch target for the
// inner-launch stderr evidence test.
func TestStage2InnerLaunchStderrProbe(t *testing.T) {
	for i, a := range os.Args {
		if a != stage2StderrProbeMarker || i+1 >= len(os.Args) {
			continue
		}
		os.Stderr.WriteString("team container: resolve the approved command: executable file not found in %PATH%\n")
		os.Stderr.WriteString("token=ghp_Stage2StderrSecret123456\n")
		if err := os.WriteFile(os.Args[i+1], []byte("ready\n"), 0o600); err != nil {
			os.Exit(3)
		}
		os.Exit(0)
	}
}

// stage2SandboxStderrStartFailure returns a startable command that writes
// stderr and exits while the inner-start confirmation waits for its marker.
func stage2SandboxStderrStartFailure(t *testing.T, started **exec.Cmd, readyDir string) isolatedCommand {
	calls := 0
	return func(ctx context.Context, _ []string, _ string, _ []string, _ []string, _ bool) (*exec.Cmd, func() error, error) {
		calls++
		ready := filepath.Join(readyDir, "ready-"+string(rune('a'+calls)))
		cmd := stage2SelfCommand(t, ctx, "-test.run=^TestStage2InnerLaunchStderrProbe$", stage2StderrProbeMarker, ready)
		configureProcessGroup(cmd)
		*started = cmd
		return cmd, func() error {
			deadline := time.Now().Add(10 * time.Second)
			for {
				if _, err := os.Stat(ready); err == nil {
					return errors.New("sandbox: inner start not confirmed: container exited without the start confirmation")
				}
				if time.Now().After(deadline) {
					return errors.New("inner start probe did not become ready")
				}
				time.Sleep(10 * time.Millisecond)
			}
		}, nil
	}
}

func stage2SandboxEnvHas(env []string, key string) (string, bool) {
	key = envKey(key)
	var val string
	found := false
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && envKey(k) == key {
			val, found = v, true
		}
	}
	// exec.Cmd keeps the LAST value of a duplicate key, so the last entry
	// is what the subprocess observes.
	return val, found
}

func TestStage2SandboxEnvHasMatchesPlatformEnvKeys(t *testing.T) {
	// Duplicate spellings that collapse to one key keep the last entry,
	// matching what exec.Cmd hands the subprocess.
	if got, ok := stage2SandboxEnvHas([]string{"Path=first", "PATH=second"}, "PATH"); !ok || got != "second" {
		t.Fatalf("last effective PATH = %q, %v; want %q, true", got, ok, "second")
	}
	if _, ok := stage2SandboxEnvHas([]string{"Path=host"}, "PATH"); ok != (runtime.GOOS == "windows") {
		t.Fatalf("Path matched PATH = %v on %s", ok, runtime.GOOS)
	}
	if runtime.GOOS == "windows" {
		if got, ok := stage2SandboxEnvHas([]string{"Path=first", "PATH=second"}, "pAtH"); !ok || got != "second" {
			t.Fatalf("case-insensitive last effective PATH = %q, %v; want %q, true", got, ok, "second")
		}
		// Credential names are matched case-insensitively too, so no
		// spelling of a filtered variable can be reported as absent.
		if _, ok := stage2SandboxEnvHas([]string{"cv_secret_unit=x"}, "CV_SECRET_UNIT"); !ok {
			t.Fatal("Windows helper missed a differently-cased credential key")
		}
	} else {
		if _, ok := stage2SandboxEnvHas([]string{"PATH=host"}, "Path"); ok {
			t.Fatal("Unix helper must keep case-sensitive variable names")
		}
		if _, ok := stage2SandboxEnvHas([]string{"cv_secret_unit=x"}, "CV_SECRET_UNIT"); ok {
			t.Fatal("Unix helper must keep exact name matching")
		}
	}
}

// stage2EnvKeys lists only the environment names, never the values, so no
// real host variable value can end up in a test failure message.
func stage2EnvKeys(env []string) []string {
	var keys []string
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		keys = append(keys, k)
	}
	return keys
}

func TestPrivateGitIsAncestorDistinguishesIsolationLaunchFailure(t *testing.T) {
	repo, wt, base := stage2PrivateFixture(t)
	next := stage2Commit(t, repo, "next.txt", "next\n")

	// Sanity through the real boundary: ancestry holds, and git's own
	// "not an ancestor" exit stays the observed false — not an error.
	if ok, err := privateGitIsAncestor(t.Context(), wt, base, next); err != nil || !ok {
		t.Fatalf("ancestry through the unified boundary failed: %v %v", ok, err)
	}
	if ok, err := privateGitIsAncestor(t.Context(), wt, next, base); err != nil || ok {
		t.Fatalf("git's own exit one must stay 'not an ancestor': %v %v", ok, err)
	}

	// A sandbox build failure is an error, never the false of exit code 1.
	stub := stage2SandboxBuildError("sandbox unsupported: injected build failure")
	if ok, err := stub.privateGitIsAncestor(t.Context(), wt, base, next); err == nil || ok {
		t.Fatalf("isolation build failure must not read as 'not an ancestor': %v %v", ok, err)
	}

	// An inner launch failure after a successful outer Start cancels and
	// reaps the outer process and is never an exit status — so no caller
	// can misread it as merge-base's exit one.
	var started *exec.Cmd
	stub = stage2SandboxInnerStartFailure(t, &started)
	ok, err := stub.privateGitIsAncestor(t.Context(), wt, base, next)
	if err == nil || ok {
		t.Fatalf("inner launch failure must not read as 'not an ancestor': %v %v", ok, err)
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		t.Fatalf("inner launch failure surfaced as a process exit: %v", err)
	}
	if started.ProcessState == nil {
		t.Fatal("outer process was not reaped after the inner launch failure")
	}
	if started.ProcessState.Success() {
		t.Fatal("outer process exited successfully despite the inner launch failure")
	}
}

func TestPrivateGitInnerLaunchFailureIsNotAGitExit(t *testing.T) {
	_, wt, _ := stage2PrivateFixture(t)

	var started *exec.Cmd
	stub := stage2SandboxInnerStartFailure(t, &started)
	out, err := stub.privateGit(t.Context(), wt, "", "rev-parse", "HEAD")
	if err == nil {
		t.Fatal("a git command whose inner launch failed must fail")
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		t.Fatalf("inner launch failure surfaced as a git exit status: %v", err)
	}
	if started.ProcessState == nil {
		t.Fatal("outer git process was not reaped after the inner launch failure")
	}
	if strings.TrimSpace(out) != "" {
		t.Fatalf("failed git command returned output: %q", out)
	}
}

func TestPrivateGitBoundaryCarriesFilteredEnvAndNoDuplex(t *testing.T) {
	t.Setenv("CV_SECRET_UNIT", "cv-unit-secret-value")
	t.Setenv("CLICKVIBE_TOKEN_UNIT", "clickvibe-unit-token-value")
	_, wt, base := stage2PrivateFixture(t)

	var captured [][]string
	var dirs []string
	var writables [][]string
	var envs [][]string
	var duplexes []bool
	stub := stage2SandboxCapture(&captured, &dirs, &writables, &envs, &duplexes)

	if _, err := stub.privateGit(t.Context(), wt, "", "rev-parse", "--verify", base); err != nil {
		t.Fatal(err)
	}
	if len(captured) != 1 {
		t.Fatalf("one boundary build expected, got %d", len(captured))
	}
	argv := captured[0]
	if len(argv) < 5 || argv[0] != "git" || argv[len(argv)-3] != "rev-parse" {
		t.Fatalf("boundary received an unexpected argv: %v", argv)
	}
	// The three private-clone safety overrides stay pinned per command, on
	// every platform, never as a global Git configuration change.
	joined := strings.Join(argv, " ")
	for _, want := range []string{"core.hooksPath=/dev/null", "core.fsmonitor=false", "commit.gpgsign=false"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("private git argv lost the %s override: %v", want, argv)
		}
	}
	if runtime.GOOS == "windows" {
		// The Windows checkout semantics are pinned here too (#904 C).
		for _, want := range []string{"core.autocrlf=false", "core.longpaths=true"} {
			if !strings.Contains(joined, want) {
				t.Fatalf("private git argv lost the %s override: %v", want, argv)
			}
		}
	}
	if dirs[0] != wt {
		t.Fatalf("boundary dir = %q, want the private clone %q", dirs[0], wt)
	}
	if len(writables[0]) != 0 {
		t.Fatalf("private git must not gain extra writable paths: %v", writables[0])
	}
	if duplexes[0] {
		t.Fatal("private git must run with duplex false")
	}
	if _, ok := stage2SandboxEnvHas(envs[0], "CV_SECRET_UNIT"); ok {
		t.Fatal("private git env kept a CV_ credential variable")
	}
	if _, ok := stage2SandboxEnvHas(envs[0], "CLICKVIBE_TOKEN_UNIT"); ok {
		t.Fatal("private git env kept a CLICKVIBE_ variable")
	}
	if _, ok := stage2SandboxEnvHas(envs[0], "PATH"); !ok {
		t.Fatal("private git env lost the host PATH")
	}
}

func TestPipePackInnerLaunchFailureFailsImportWithoutSideEffects(t *testing.T) {
	repo, wt, base := stage2PrivateFixture(t)
	next := stage2Commit(t, repo, "feature.txt", "feature\n")
	beforeRefs := stage2Git(t, repo, "show-ref")
	beforeCount := stage2Git(t, repo, "rev-list", "--objects", "--all", "--count")

	var started *exec.Cmd
	stub := stage2SandboxInnerStartFailure(t, &started)
	err := stub.importPrivateCommits(t.Context(), repo, wt, base, next)
	if err == nil {
		t.Fatal("an import whose private side never launched must fail")
	}
	if !strings.Contains(err.Error(), "pack-objects start") {
		t.Fatalf("failure must name the direction and phase: %v", err)
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		t.Fatalf("inner launch failure surfaced as a git exit status: %v", err)
	}
	if started.ProcessState == nil {
		t.Fatal("outer pack process was not reaped after the inner launch failure")
	}
	if afterRefs := stage2Git(t, repo, "show-ref"); afterRefs != beforeRefs {
		t.Fatalf("failed import moved repository refs:\n%s\n%s", beforeRefs, afterRefs)
	}
	if afterCount := stage2Git(t, repo, "rev-list", "--objects", "--all", "--count"); afterCount != beforeCount {
		t.Fatalf("failed import left objects behind: %s -> %s", beforeCount, afterCount)
	}
}

func TestImportBaselineInnerLaunchFailureKeepsPrivateClone(t *testing.T) {
	repo, wt, base := stage2PrivateFixture(t)
	next := stage2Commit(t, repo, "advanced.txt", "advanced\n")

	var started *exec.Cmd
	stub := stage2SandboxInnerStartFailure(t, &started)
	err := stub.importBaselineCommits(t.Context(), repo, wt, base, next)
	if err == nil {
		t.Fatal("a baseline import whose private side never launched must fail")
	}
	if !strings.Contains(err.Error(), "index-pack start") {
		t.Fatalf("failure must name the direction and phase: %v", err)
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		t.Fatalf("inner launch failure surfaced as a git exit status: %v", err)
	}
	if started.ProcessState == nil {
		t.Fatal("outer index process was not reaped after the inner launch failure")
	}
	// The clone reads the trusted repository through alternates, so the
	// imported objects must be judged in its own object store: a fresh
	// shared clone holds none, and a successful index-pack would have
	// deposited the baseline's loose objects there. objects/info holds
	// the alternates pointer, not objects.
	loose := 0
	_ = filepath.WalkDir(filepath.Join(wt, ".git", "objects"), func(path string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() && filepath.Base(filepath.Dir(path)) != "info" && filepath.Base(filepath.Dir(path)) != "pack" {
			loose++
		}
		return nil
	})
	if loose != 0 {
		t.Fatalf("private clone gained %d objects despite the failed launch", loose)
	}
}

func TestCheckEvidenceInnerLaunchFailureIsStartFailed(t *testing.T) {
	tm, sink, journal, repo := checkEvidenceFixture(t)
	base := headSHA(t, repo)

	var started *exec.Cmd
	stub := stage2SandboxInnerStartFailure(t, &started)
	ident := checkEvidenceIdent(21)
	out, err := tm.runCheckEvidenceWith(stub, context.Background(), stage2InstantCheckArgv(t), repo, journal, ident, checkEvidenceMeta(0, "checks", base))
	if err == nil || out != "" {
		t.Fatalf("a check whose inner command never started must fail: %q %v", out, err)
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		t.Fatalf("inner launch failure surfaced as a check exit status: %v", err)
	}
	if !strings.Contains(err.Error(), "inner command failed to start") {
		t.Fatalf("failure must name the launch phase: %v", err)
	}
	js, _ := checkEvidenceSummary(t, sink)
	if js.Outcome != CheckStartFailed {
		t.Fatalf("inner launch failure outcome wrong: %+v", js)
	}
	report := checkEvidenceReport(t, checkEvidenceBody(t, tm, js, "bodies/report.json"))
	if report.Outcome != CheckStartFailed || report.Started == nil || *report.Started {
		t.Fatalf("report must say the check process never started: %+v", report)
	}
	if report.ExitCode != nil || report.Signal != "" || report.SignalNumber != nil {
		t.Fatalf("a fabricated exit status appeared: %+v", report)
	}
	gaps := strings.Join(report.Gaps, "; ")
	if !strings.Contains(gaps, "no exit status") || !strings.Contains(gaps, "process did not start") {
		t.Fatalf("start failure gap missing: %v", report.Gaps)
	}
	if started.ProcessState == nil {
		t.Fatal("outer check process was not reaped after the inner launch failure")
	}
}

func TestCheckEvidenceIsolationBuildFailureIsStartFailed(t *testing.T) {
	tm, sink, journal, repo := checkEvidenceFixture(t)
	base := headSHA(t, repo)

	stub := stage2SandboxBuildError("sandbox unsupported: injected build failure")
	out, err := tm.runCheckEvidenceWith(stub, context.Background(), stage2InstantCheckArgv(t), repo, journal, checkEvidenceIdent(22), checkEvidenceMeta(0, "checks", base))
	if err == nil || !strings.Contains(err.Error(), "filesystem isolation") || out != "" {
		t.Fatalf("isolation build failure return changed: out=%q err=%v", out, err)
	}
	js, _ := checkEvidenceSummary(t, sink)
	if js.Outcome != CheckStartFailed {
		t.Fatalf("isolation build failure outcome wrong: %+v", js)
	}
}

func TestCheckEvidenceBoundaryComposesFilteredEnvFirst(t *testing.T) {
	t.Setenv("CV_SECRET_UNIT", "cv-unit-secret-value")
	tm, _, journal, repo := checkEvidenceFixture(t)
	base := headSHA(t, repo)

	var captured [][]string
	var dirs []string
	var writables [][]string
	var envs [][]string
	var duplexes []bool
	stub := stage2SandboxCapture(&captured, &dirs, &writables, &envs, &duplexes)

	if _, err := tm.runCheckEvidenceWith(stub, context.Background(), stage2InstantCheckArgv(t), repo, journal, checkEvidenceIdent(23), checkEvidenceMeta(0, "checks", base)); err != nil {
		t.Fatalf("check through the captured boundary failed: %v", err)
	}
	if len(captured) == 0 {
		t.Fatal("the boundary was never built")
	}
	// checkVersionSnapshot's git reads go through the same boundary; the
	// check command itself is the capture whose argv is the check argv.
	at := -1
	for i := range captured {
		if captured[i][0] != "git" {
			at = i
		}
	}
	if at < 0 {
		t.Fatalf("no check-command capture found among %d builds", len(captured))
	}
	argv, dir, writable, env, duplex := captured[at], dirs[at], writables[at], envs[at], duplexes[at]
	if len(argv) < 1 || argv[0] == "git" {
		t.Fatalf("captured check argv is not the check command: %v", argv)
	}
	if dir != repo {
		t.Fatalf("boundary dir = %q, want the fixed check copy %q", dir, repo)
	}
	if duplex {
		t.Fatal("project checks must run with duplex false")
	}
	if _, ok := stage2SandboxEnvHas(env, "CV_SECRET_UNIT"); ok {
		t.Fatal("check env kept a CV_ credential variable")
	}
	if cache, ok := stage2SandboxEnvHas(env, "GOCACHE"); !ok || cache == "" {
		t.Fatal("check env lost the build cache addition")
	}
	tmp, ok := stage2SandboxEnvHas(env, "TMPDIR")
	if !ok || tmp == "" {
		t.Fatal("check env lost the temporary directory addition")
	}
	found := false
	for _, w := range writable {
		if w == tmp {
			found = true
		}
	}
	if !found {
		t.Fatalf("check boundary must grant the check temporary directory %q writable", tmp)
	}
	// The captured environment is never printed whole: only its key names.
	if keys := stage2EnvKeys(env); len(keys) == 0 {
		t.Fatal("check env captured empty")
	}
}

func TestCheckEvidenceInnerLaunchFailureCarriesRedactedStderr(t *testing.T) {
	tm, sink, journal, repo := checkEvidenceFixture(t)
	base := headSHA(t, repo)
	readyDir := t.TempDir()

	var started *exec.Cmd
	stub := stage2SandboxStderrStartFailure(t, &started, readyDir)
	ident := checkEvidenceIdent(24)
	out, err := tm.runCheckEvidenceWith(stub, context.Background(), stage2InstantCheckArgv(t), repo, journal, ident, checkEvidenceMeta(0, "checks", base))
	if err == nil || out != "" {
		t.Fatalf("a check whose inner command never confirmed start must fail: %q %v", out, err)
	}
	msg := err.Error()
	if !strings.Contains(msg, "inner start not confirmed") {
		t.Fatalf("returned failure dropped the raw inner-launch cause: %v", err)
	}
	if !strings.Contains(msg, "executable file not found in %PATH%") {
		t.Fatalf("returned failure dropped the bounded stderr cause: %v", err)
	}
	if strings.Contains(msg, "ghp_Stage2StderrSecret123456") || !strings.Contains(msg, "[redacted]") {
		t.Fatalf("returned failure did not redact stderr: %v", err)
	}
	if started.ProcessState == nil {
		t.Fatal("outer check process was not reaped after the inner launch failure")
	}

	js, _ := checkEvidenceSummary(t, sink)
	if js.Outcome != CheckStartFailed {
		t.Fatalf("inner launch failure outcome wrong: %+v", js)
	}
	report := checkEvidenceReport(t, checkEvidenceBody(t, tm, js, "bodies/report.json"))
	if report.Outcome != CheckStartFailed || report.Started == nil || *report.Started {
		t.Fatalf("report must say the check process never started: %+v", report)
	}
	if strings.Contains(report.Cause, "ghp_Stage2StderrSecret123456") {
		t.Fatalf("report cause leaked the stderr credential: %q", report.Cause)
	}
	if !strings.Contains(report.Cause, "executable file not found in %PATH%") {
		t.Fatalf("report cause dropped the stderr diagnostic: %q", report.Cause)
	}
}
