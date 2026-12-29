package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/bootstrap"
)

func runIn(t *testing.T, dir, input string, hooks bootstrap.Hooks, args ...string) (int, string, string) {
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
	code := run(context.Background(), args, strings.NewReader(input), &out, &errOut, hooks)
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
			return bootstrap.CheckResult{Status: bootstrap.StatusReady, Detail: "git"}
		}},
	}
	if code, out, _ := runIn(t, root, "\n\n", ready); code != ExitReady {
		t.Fatalf("ready code = %d\n%s", code, out)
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
