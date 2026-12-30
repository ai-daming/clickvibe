package main

import (
	"context"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/bootstrap"
)

// The default hooks are the real platform and tool probes: with
// bootstrap.EntryHooks() the no-arg entry reports live facts (host
// platform, writable root, real free space) and never claims
// not-implemented for a component this build implements. No prepare runs:
// the gate needs an explicit yes, and this input is all blanks.
func TestRunWithDefaultHooksExecutesRealChecks(t *testing.T) {
	dir := t.TempDir()
	// Blank answers through the choices, then the default authorization
	// collection (role defaults, blank first repository) or the prepare gate
	// when components are not ready; either outcome stays needs-action or
	// ready without starting a service or a billable call.
	input := "\n\n\n\n\n\n\n\n\n"
	code, out, errOut := runIn(t, dir, input, bootstrap.EntryHooks())
	if code != ExitReady && code != ExitNeedsAction {
		t.Fatalf("code = %d (want %d or %d). err=%q\n%s", code, ExitReady, ExitNeedsAction, errOut, out)
	}
	if !strings.Contains(out, "host is "+bootstrap.HostOSArch()) {
		t.Fatalf("real platform probe missing from report:\n%s", out)
	}
	if !strings.Contains(out, "exists and is writable by this user") {
		t.Fatalf("real root probe missing from report:\n%s", out)
	}
	if !strings.Contains(out, "free on the volume of") {
		t.Fatalf("real space probe missing from report:\n%s", out)
	}
	if strings.Contains(out, "unimplemented") {
		t.Fatalf("a component this build implements was reported unimplemented under the default hooks:\n%s", out)
	}
	if strings.Contains(out, "prepare") && strings.Contains(out, "Installing") {
		t.Fatalf("prepare ran without an explicit yes:\n%s", out)
	}
}

// A verified ready run whose required tool directory carries the target
// shell's path-list separator cannot be represented on the service PATH:
// the run reports the recovery note and exits needs-action, never ready,
// because a ready exit would present an unusable outcome as done.
func TestRunNeedsActionWhenStartupPathDirUnrepresentable(t *testing.T) {
	dir := t.TempDir()
	sep := ":"
	if runtime.GOOS == "windows" {
		sep = ";"
	}
	hooks := bootstrap.Hooks{}
	for _, comp := range bootstrap.OrderedComponents {
		comp := comp
		resolved := filepath.Join(dir, strings.ToLower(string(comp)), "bin")
		if comp == bootstrap.CompModelCLI {
			resolved = filepath.Join(dir, "model"+sep+"broken", "bin")
		}
		hooks[comp] = bootstrap.Hook{
			Check: func(_ context.Context, _ bootstrap.Request) bootstrap.CheckResult {
				return bootstrap.CheckResult{Status: bootstrap.StatusReady, Detail: "ready", Resolved: resolved}
			},
		}
	}
	// Explicit component-only path: with no authorization hooks configured
	// the component report and startup-command withholding are isolated, so
	// this #1023 PATH test fails only for the unrepresentable directory and
	// is not masked by unrelated new-flow input.
	input := "\n\n\n\n\n\n\n\n"
	code, out, errOut := runAuthIn(t, dir, input, hooks, bootstrap.Authorization{}, bootstrap.PostReadyEntries{})
	if code != ExitNeedsAction {
		t.Fatalf("code = %d, want %d. err=%q\n%s", code, ExitNeedsAction, errOut, out)
	}
	if !strings.Contains(out, "Startup commands are withheld") || !strings.Contains(out, "path-list separator") {
		t.Fatalf("recovery note for the unrepresentable directory missing:\n%s", out)
	}
	if strings.Contains(out, "Start the selected services") {
		t.Fatalf("startup commands emitted despite the unrepresentable directory:\n%s", out)
	}
	if !strings.Contains(errOut, "startup commands are withheld") {
		t.Fatalf("stderr does not name the withheld condition: %q", errOut)
	}
}
