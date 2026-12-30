package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/bootstrap"
)

// localGitRepo creates one real local Git repository with a seed commit and
// returns its path and the directory holding the real git executable.
func localGitRepo(t *testing.T) (string, string) {
	t.Helper()
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git unavailable in this environment")
	}
	dir := filepath.Join(t.TempDir(), "repo")
	steps := [][]string{
		{"init", "-b", "main", dir},
		{"-C", dir, "config", "user.name", "Init Test"},
		{"-C", dir, "config", "user.email", "init@example.invalid"},
		{"-C", dir, "commit", "--allow-empty", "-m", "seed"},
	}
	for _, args := range steps {
		if out, err := exec.Command(gitPath, args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return dir, filepath.Dir(gitPath)
}

func runIn(t *testing.T, dir, input string, hooks bootstrap.Hooks, args ...string) (int, string, string) {
	return runInPostReady(t, dir, input, hooks, bootstrap.PostReadyEntries{}, args...)
}

// runInPostReady runs the entry with an explicit post-ready composition, so
// fixtures test their own scope: components and authorization without the
// post-ready phase (zero composition), or with injected entries.
func runInPostReady(t *testing.T, dir, input string, hooks bootstrap.Hooks, postReady bootstrap.PostReadyEntries, args ...string) (int, string, string) {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(wd) }()
	var out, errOut strings.Builder
	code := runWithAuth(context.Background(), args, strings.NewReader(input), &out, &errOut, hooks, bootstrap.EntryAuthorization(), postReady)
	return code, out.String(), errOut.String()
}

func TestVersionAndHelpAndUsage(t *testing.T) {
	dir := t.TempDir()
	code, out, _ := runIn(t, dir, "", bootstrap.Hooks{}, "-h")
	if code != ExitReady || !strings.Contains(out, "clickvibe-init") {
		t.Fatalf("-h: code=%d out=%q", code, out)
	}
	code, _, errOut := runIn(t, dir, "", bootstrap.Hooks{}, "-root", "/tmp/x")
	if code != ExitUsage || !strings.Contains(errOut, "unexpected arguments") {
		t.Fatalf("flag: code=%d err=%q", code, errOut)
	}
	// No flag accepts a root: the current directory is the default.
	if _, statErr := os.Stat(filepath.Join(dir, bootstrap.StateFileName)); !os.IsNotExist(statErr) {
		t.Fatalf("usage error created state")
	}
}

func TestNoArgsNewInstallFromArtifactDirAndRerun(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{bootstrap.EntryName(), "clickvibe-server", "clickvibe-runner"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// No hooks registered (core build): the run ends with reads-unknown, never
	// with a false "ready". The isolated artifact directory is named first.
	input := "\n" + "\n" + "y\nn\nn\n" + "\n" + "\n"
	code, out, errOut := runIn(t, dir, input, bootstrap.Hooks{})
	if code != ExitUnknown {
		t.Fatalf("code = %d, want %d (unknown). err=%q\n%s", code, ExitUnknown, errOut, out)
	}
	if !strings.Contains(out, "downloaded artifact directory itself") {
		t.Fatalf("artifact dir prompt missing:\n%s", out)
	}
	if !strings.Contains(out, "readiness is unknown") {
		t.Fatalf("report must not claim readiness:\n%s", out)
	}
	if strings.Contains(out, "All required components are ready") {
		t.Fatalf("core build reported ready:\n%s", out)
	}
	choices, state, err := bootstrap.LoadChoices(dir)
	if err != nil || state != bootstrap.RecordPresent || choices.Mode != bootstrap.ModeNew || !choices.Services.Server || choices.Hosting != bootstrap.HostingLocal {
		t.Fatalf("choices = %+v state=%s err=%v", choices, state, err)
	}

	// Re-run: recognizes the saved installation and re-checks live.
	code, out, _ = runIn(t, dir, "\n\n", bootstrap.Hooks{})
	if code != ExitUnknown {
		t.Fatalf("re-run code = %d, want %d\n%s", code, ExitUnknown, out)
	}
	for _, want := range []string{"Recognized here: " + bootstrap.StateFileName, "An earlier run in " + dir + " recorded:", "Re-check with these choices? [Y/n]"} {
		if !strings.Contains(out, want) {
			t.Fatalf("re-run output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "What is this machine doing?") {
		t.Fatalf("re-run re-asked the choices:\n%s", out)
	}
}

func TestExitCodesForReadyNeedsActionAndInterrupt(t *testing.T) {
	root := t.TempDir()
	repo, gitDir := localGitRepo(t)
	if err := bootstrap.SaveChoices(root, bootstrap.Choices{Mode: bootstrap.ModeNew, Services: bootstrap.ServiceSet{Server: true}, Hosting: bootstrap.HostingLocal}); err != nil {
		t.Fatal(err)
	}
	ready := bootstrap.Hooks{
		bootstrap.CompPlatform: {Check: func(context.Context, bootstrap.Request) bootstrap.CheckResult {
			return bootstrap.CheckResult{Status: bootstrap.StatusReady, Detail: "darwin/arm64"}
		}},
		bootstrap.CompRoot: {Check: func(context.Context, bootstrap.Request) bootstrap.CheckResult {
			return bootstrap.CheckResult{Status: bootstrap.StatusReady, Detail: root}
		}},
		bootstrap.CompSpace: {Check: func(context.Context, bootstrap.Request) bootstrap.CheckResult {
			return bootstrap.CheckResult{Status: bootstrap.StatusReady, Detail: "ok"}
		}},
		bootstrap.CompGit: {Check: func(context.Context, bootstrap.Request) bootstrap.CheckResult {
			return bootstrap.CheckResult{Status: bootstrap.StatusReady, Detail: "git", Resolved: gitDir}
		}},
	}
	// Default entry + default authorization: the first repository is verified
	// with the real Git, the zero-project server.json is prepared with its
	// import prerequisite, and the Server start command is withheld.
	readyCode, readyOut, _ := runIn(t, root, "\n\n"+repo+"\n\n", ready)
	if readyCode != ExitReady {
		t.Fatalf("ready code = %d\n%s", readyCode, readyOut)
	}
	if !strings.Contains(readyOut, "import the first repository") || strings.Contains(readyOut, "exec ./bin/clickvibe-server") {
		t.Fatalf("zero-project server readiness/startup command wrong:\n%s", readyOut)
	}

	needs := bootstrap.Hooks{
		bootstrap.CompPlatform: ready[bootstrap.CompPlatform],
		bootstrap.CompRoot:     ready[bootstrap.CompRoot],
		bootstrap.CompSpace:    ready[bootstrap.CompSpace],
		bootstrap.CompGit: {Check: func(context.Context, bootstrap.Request) bootstrap.CheckResult {
			return bootstrap.CheckResult{Status: bootstrap.StatusMissing, Detail: "no git", RecoveryHint: "install git with your package manager"}
		}},
	}
	// Decline prepare: the missing hint is shown and the entry names the re-run path.
	code, out, _ := runIn(t, root, "\n\nn\n", needs)
	if code != ExitNeedsAction {
		t.Fatalf("needs-action code = %d, want %d\n%s", code, ExitNeedsAction, out)
	}
	if !strings.Contains(out, "install git with your package manager") || !strings.Contains(out, "re-run clickvibe-init") {
		t.Fatalf("recovery hint or re-run entry missing:\n%s", out)
	}

	// Interrupt (EOF with no input): exit 3, choices kept, re-run recognizes them.
	code, _, errOut := runIn(t, root, "", ready)
	if code != ExitInterrupted {
		t.Fatalf("interrupt code = %d, want %d err=%q", code, ExitInterrupted, errOut)
	}
	if _, state, err := bootstrap.LoadChoices(root); state != bootstrap.RecordPresent || err != nil {
		t.Fatalf("interrupted run lost the choices: state=%s err=%v", state, err)
	}
}

// An in-process run of the default entry (run + component hooks) accepts
// the first repository through a symlinked path alias — a symlinked final
// component and a symlinked intermediate ancestor with the real repository
// directory behind it: the ready proof and the repo-local commit identity
// must recognize the physical repository root.
func TestDefaultEntryAcceptsSymlinkedRepoAlias(t *testing.T) {
	root := t.TempDir()
	repo, gitDir := localGitRepo(t)
	// Intermediate component: an ancestor is the symlink; the repository
	// directory behind it is a real directory.
	via := filepath.Join(filepath.Dir(repo), "via")
	if err := os.Symlink(filepath.Dir(repo), via); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink creation unavailable on this Windows account: %v", err)
		}
		t.Fatalf("fixture symlink failed: %v", err)
	}
	mid := filepath.Join(via, "repo")
	if err := bootstrap.SaveChoices(root, bootstrap.Choices{Mode: bootstrap.ModeNew, Services: bootstrap.ServiceSet{Server: true}, Hosting: bootstrap.HostingLocal}); err != nil {
		t.Fatal(err)
	}
	hooks := bootstrap.Hooks{
		bootstrap.CompPlatform: {Check: func(context.Context, bootstrap.Request) bootstrap.CheckResult {
			return bootstrap.CheckResult{Status: bootstrap.StatusReady, Detail: "test"}
		}},
		bootstrap.CompRoot: {Check: func(context.Context, bootstrap.Request) bootstrap.CheckResult {
			return bootstrap.CheckResult{Status: bootstrap.StatusReady, Detail: root}
		}},
		bootstrap.CompSpace: {Check: func(context.Context, bootstrap.Request) bootstrap.CheckResult {
			return bootstrap.CheckResult{Status: bootstrap.StatusReady, Detail: "ok"}
		}},
		bootstrap.CompGit: {Check: func(context.Context, bootstrap.Request) bootstrap.CheckResult {
			return bootstrap.CheckResult{Status: bootstrap.StatusReady, Detail: "git", Resolved: gitDir}
		}},
	}
	code, out, _ := runIn(t, root, "\n\n"+mid+"\n\n", hooks)
	if code != ExitReady {
		t.Fatalf("ready code = %d for the symlinked alias\n%s", code, out)
	}
}

func TestCoreBuildNeverReportsReadyWithoutHooks(t *testing.T) {
	dir := t.TempDir()
	input := "\n" + "2\n" + "1\n" + "\n"
	code, out, _ := runIn(t, dir, input, bootstrap.Hooks{})
	if code != ExitUnknown {
		t.Fatalf("core build code = %d, want %d\n%s", code, ExitUnknown, out)
	}
	if strings.Contains(out, "All required components are ready") {
		t.Fatalf("core build claimed readiness:\n%s", out)
	}
	choices, state, err := bootstrap.LoadChoices(dir)
	if err != nil || state != bootstrap.RecordPresent || choices.Mode != bootstrap.ModeJoin || choices.Services != bootstrap.JoinServices || choices.ModelCLI == "" {
		t.Fatalf("join choices = %+v state=%s err=%v", choices, state, err)
	}
	if strings.Contains(out, "Where are the project repositories hosted?") {
		t.Fatalf("join asked hosting:\n%s", out)
	}
}

// A signal (Ctrl+C, closed console) arriving during the checks is an exit,
// not a component failure: it must not turn the cancelled probes into a
// needs-action report, and it must keep the recorded choices for the re-run.
func TestSignalDuringChecksIsInterruptedNotNeedsAction(t *testing.T) {
	root := t.TempDir()
	if err := bootstrap.SaveChoices(root, bootstrap.Choices{Mode: bootstrap.ModeNew, Services: bootstrap.ServiceSet{Server: true}, Hosting: bootstrap.HostingLocal}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var out, errOut strings.Builder
	code := runWithAuth(ctx, nil, strings.NewReader("\n\n"), &out, &errOut, bootstrap.Hooks{
		bootstrap.CompPlatform: {Check: func(context.Context, bootstrap.Request) bootstrap.CheckResult {
			cancel() // the customer pressed Ctrl+C while the checks ran
			return bootstrap.CheckResult{Status: bootstrap.StatusReady, Detail: "checked before the signal"}
		}},
		bootstrap.CompRoot: {Check: func(context.Context, bootstrap.Request) bootstrap.CheckResult {
			return bootstrap.CheckResult{Status: bootstrap.StatusReady, Detail: root}
		}},
		bootstrap.CompSpace: {Check: func(context.Context, bootstrap.Request) bootstrap.CheckResult {
			return bootstrap.CheckResult{Status: bootstrap.StatusReady, Detail: "ok"}
		}},
		bootstrap.CompGit: {Check: func(context.Context, bootstrap.Request) bootstrap.CheckResult {
			return bootstrap.CheckResult{Status: bootstrap.StatusReady, Detail: "git"}
		}},
	}, bootstrap.EntryAuthorization(), bootstrap.PostReadyEntries{})
	if code != ExitInterrupted {
		t.Fatalf("code = %d, want %d. errOut=%q\n%s", code, ExitInterrupted, errOut.String(), out.String())
	}
	if !strings.Contains(errOut.String(), "re-run this entry") {
		t.Fatalf("resume note missing: %q", errOut.String())
	}
	if _, state, err := bootstrap.LoadChoices(root); state != bootstrap.RecordPresent || err != nil {
		t.Fatalf("interrupted run lost the choices: state=%s err=%v", state, err)
	}
	// Re-run without a signal completes normally and stays ready.
	repo, _ := localGitRepo(t)
	code, _, _ = runIn(t, root, "\n\n"+repo+"\n\n", allReadyHooks())
	if code != ExitReady {
		t.Fatalf("re-run code = %d, want %d", code, ExitReady)
	}
}

func allReadyHooks() bootstrap.Hooks {
	gitPath, err := exec.LookPath("git")
	gitDir := ""
	if err == nil {
		gitDir = filepath.Dir(gitPath)
	}
	ready := func(_ context.Context, req bootstrap.Request) bootstrap.CheckResult {
		res := bootstrap.CheckResult{Status: bootstrap.StatusReady, Detail: string(req.Component)}
		if req.Component == bootstrap.CompGit {
			res.Resolved = gitDir
		}
		return res
	}
	h := bootstrap.Hooks{}
	for _, comp := range bootstrap.OrderedComponents {
		h[comp] = bootstrap.Hook{Check: ready}
	}
	return h
}

// The real defaults must be what actually runs: a blank answer at every step
// records Server+Runner with local hosting and the first model CLI, the
// prepare question defaults to yes, and every hook receives the resolved
// install root and the manual <root>/bin program directory — the same paths
// the services and the tool-supply wave consume.
func TestRealDefaultsCalledWithResolvedPaths(t *testing.T) {
	root := t.TempDir()
	var mu sync.Mutex
	seen := map[bootstrap.Component]bootstrap.Context{}
	var prepared []bootstrap.Component
	hooks := bootstrap.Hooks{}
	for _, comp := range bootstrap.OrderedComponents {
		comp := comp
		hooks[comp] = bootstrap.Hook{
			Check: func(_ context.Context, req bootstrap.Request) bootstrap.CheckResult {
				mu.Lock()
				seen[comp] = *req.Context
				mu.Unlock()
				return bootstrap.CheckResult{Status: bootstrap.StatusMissing, Detail: "absent", RecoveryHint: "prepare it"}
			},
			Prepare: func(_ context.Context, req bootstrap.Request) bootstrap.CheckResult {
				mu.Lock()
				seen[comp] = *req.Context
				prepared = append(prepared, comp)
				mu.Unlock()
				return bootstrap.CheckResult{Status: bootstrap.StatusReady, Detail: "prepared"}
			},
		}
	}
	// Blank answers throughout the choice steps: mode default (new),
	// services defaults (server+runner, intake off), hosting default (local),
	// model CLI default (first entry), install dir default. Prepare requires
	// an explicit yes: the final answer is "y", since a blank must never
	// authorize the installation.
	input := "\n\n\n\n\n\n\ny\n"
	// Component-phase behavior only: the default authorization phase is
	// exercised by TestDefaultEntryAuthorizationPreparedPath and the
	// integration default-entry tests, so this test isolates the #1023 hook
	// wiring it was written to verify.
	code, out, errOut := runAuthIn(t, root, input, hooks, bootstrap.Authorization{}, bootstrap.PostReadyEntries{})
	if code != ExitReady {
		t.Fatalf("code = %d, want %d. err=%q\n%s", code, ExitReady, errOut, out)
	}
	choices, state, err := bootstrap.LoadChoices(root)
	if err != nil || state != bootstrap.RecordPresent {
		t.Fatalf("choices not recorded: state=%s err=%v", state, err)
	}
	if choices.Mode != bootstrap.ModeNew || !choices.Services.Server || !choices.Services.Runner || choices.Services.Intake {
		t.Fatalf("default services = %+v", choices.Services)
	}
	if choices.Hosting != bootstrap.HostingLocal || choices.ModelCLI != bootstrap.ModelCLIs[0] {
		t.Fatalf("default hosting/CLI = %s/%s", choices.Hosting, choices.ModelCLI)
	}
	// Every hook ran with the resolved root and the manual bin layout, and
	// only applicable components were probed. Server+Runner needs the model
	// CLI, its runtime, the Runner's isolation, and no GitHub hosting client.
	wantApplicable := map[bootstrap.Component]bool{
		bootstrap.CompPlatform: true, bootstrap.CompRoot: true, bootstrap.CompSpace: true,
		bootstrap.CompGit: true, bootstrap.CompCLIRuntime: true, bootstrap.CompModelCLI: true,
		bootstrap.CompIsolation: true, bootstrap.CompHostingTool: false,
	}
	resolvedRoot := filepath.Clean(root)
	for comp, applicable := range wantApplicable {
		ctx, ok := seen[comp]
		if applicable {
			if !ok {
				t.Fatalf("%s was never checked", comp)
			}
			if ctx.Root != resolvedRoot || ctx.BinDir != filepath.Join(resolvedRoot, "bin") {
				t.Fatalf("%s got Root=%q BinDir=%q", comp, ctx.Root, ctx.BinDir)
			}
			if ctx.Choices != choices {
				t.Fatalf("%s got choices %+v, want %+v", comp, ctx.Choices, choices)
			}
		} else if ok {
			t.Fatalf("%s was checked although the selections do not need it", comp)
		}
	}
	// The prepare step (accepted by its default) ran for every missing probe.
	if len(prepared) != len(wantApplicable)-1 {
		t.Fatalf("prepared = %v", prepared)
	}
}

// A verified-ready run emits ready-to-copy startup commands for the selected
// services with the chosen model launcher listed before its Node runtime;
// unselected services get no command and no service is started or written.
func TestReadyEntryPrintsStartupCommandsForSelectedServices(t *testing.T) {
	root := t.TempDir()
	if err := bootstrap.SaveChoices(root, bootstrap.Choices{
		Mode: bootstrap.ModeNew, Services: bootstrap.ServiceSet{Server: true, Runner: true},
		Hosting: bootstrap.HostingLocal, ModelCLI: "codex",
	}); err != nil {
		t.Fatal(err)
	}
	modelDir := filepath.Join(root, "tools", "model bin")
	runtimeDir := filepath.Join(root, "tools", "node bin")
	gitDir := filepath.Join(root, "tools", "git bin")
	hooks := bootstrap.Hooks{}
	ready := func(comp bootstrap.Component) bootstrap.Hook {
		return bootstrap.Hook{Check: func(context.Context, bootstrap.Request) bootstrap.CheckResult {
			res := bootstrap.CheckResult{Status: bootstrap.StatusReady, Detail: string(comp)}
			switch comp {
			case bootstrap.CompModelCLI:
				res.Resolved = modelDir
			case bootstrap.CompCLIRuntime:
				res.Resolved = runtimeDir
			case bootstrap.CompGit:
				res.Resolved = gitDir
			}
			return res
		}}
	}
	for _, comp := range bootstrap.OrderedComponents {
		hooks[comp] = ready(comp)
	}
	// This test isolates #1023 component-only startup rendering; the default
	// authorization phase is covered by the default-entry tests and the
	// integration suite.
	code, out, errOut := runAuthIn(t, root, "\n\n", hooks, bootstrap.Authorization{}, bootstrap.PostReadyEntries{})
	if code != ExitReady {
		t.Fatalf("code = %d, want %d. err=%q\n%s", code, ExitReady, errOut, out)
	}
	for _, want := range []string{
		"Start the selected services",
		"Server:",
		"Runner:",
		"exec ./bin/clickvibe-server -config server.json",
		"exec ./bin/clickvibe-runner -config runner.json",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("startup output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Intake:") {
		t.Fatalf("unselected Intake got a startup command:\n%s", out)
	}
	for _, title := range []string{"Server:\n", "Runner:\n"} {
		i := strings.Index(out, title)
		if i < 0 {
			t.Fatalf("missing %q in output:\n%s", title, out)
		}
		line := out[i+len(title):]
		if j := strings.IndexByte(line, '\n'); j >= 0 {
			line = line[:j]
		}
		modelIndex := strings.Index(line, modelDir)
		runtimeIndex := strings.Index(line, runtimeDir)
		gitIndex := strings.Index(line, gitDir)
		if modelIndex < 0 || runtimeIndex < 0 || gitIndex < 0 || !(modelIndex < runtimeIndex && runtimeIndex < gitIndex) {
			t.Fatalf("PATH order model=%d runtime=%d git=%d wrong in %q: %s", modelIndex, runtimeIndex, gitIndex, title, line)
		}
	}
	// Only the choice record exists: startup output writes nothing.
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != bootstrap.StateFileName {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("ready run wrote extra files: %v", names)
	}
}
