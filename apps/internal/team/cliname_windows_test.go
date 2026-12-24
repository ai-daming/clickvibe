//go:build windows

package team

import (
	"slices"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// TestTeamCLINamesWindowsForm covers the recognition of the actual Windows
// executable forms through every shared predicate: bare names, path-qualified
// names, case variants and the .exe/.cmd entry suffixes; ordinary wrappers
// stay unrecognized.
func TestTeamCLINamesWindowsForm(t *testing.T) {
	t.Parallel()
	if !isCodexCLI([]string{`C:\npm\codex.cmd`, "exec"}) {
		t.Fatal("codex.cmd not recognized")
	}
	if !isCodexCLI([]string{`CODEX.EXE`}) {
		t.Fatal("CODEX.EXE not recognized")
	}
	if isCodexCLI([]string{`codex-wrapper.cmd`}) || isCodexCLI([]string{`MyCodex.exe`}) || isCodexCLI(nil) {
		t.Fatal("wrapper recognized as codex")
	}
	// At most one entry suffix is removed: a double-suffixed name stays a
	// distinct entry.
	if isCodexCLI([]string{`codex.cmd.exe`, "exec"}) || isCodexCLI([]string{`codex.exe.cmd`}) {
		t.Fatal("double-suffixed name recognized as codex")
	}
	if !isClaudeCLI([]string{`C:\bin\CLAUDE.EXE`, "-p"}) {
		t.Fatal("CLAUDE.EXE not recognized")
	}
	if !isClaudeCLI([]string{`claude.cmd`}) {
		t.Fatal("claude.cmd not recognized")
	}
	if got := nativeCLIFor([]string{`C:\tools\PI.CMD`}); got != "pi" {
		t.Fatalf("nativeCLIFor(PI.CMD) = %q", got)
	}
	if got := nativeCLIFor([]string{`pi2.exe`}); got != "" {
		t.Fatalf("nativeCLIFor(pi2.exe) = %q, want empty", got)
	}
}

// TestWindowsFormCallSites checks that each consumer of the shared
// recognition handles the Windows entry forms like the bare Unix names:
// the session adapters, private-state key selection, the Codex sandbox
// tail rewrite, workspace-write detection, App Server mapping and native
// capture all key on the same identity.
func TestWindowsFormCallSites(t *testing.T) {
	t.Parallel()
	codexArgv := []string{`C:\npm\codex.cmd`, "exec", "--sandbox", "runner", "-"}
	boxed := append([]string{"wrap"}, codexArgv...)
	managedCodex(boxed, codexArgv)
	if got := boxed[len(boxed)-2]; got != "danger-full-access" {
		t.Fatalf("managedCodex(codex.cmd) left %q", got)
	}
	original := []string{`CODEX.EXE`, "exec", "--sandbox", "read-only", "-"}
	managedCodex(append([]string{"wrap"}, original...), original)
	if original[3] != "read-only" {
		t.Fatalf("managedCodex(CODEX.EXE) changed read-only to %q", original[3])
	}

	env := []string{`TMPDIR=C:\t\w`, `CV_ARTIFACT_DIR=C:\t\art\w`, `GOCACHE=C:\t\gocache`}
	writable := []string{`codex.cmd`, "exec", "--sandbox", "workspace-write", "-"}
	got := writableArgv(writable, env)
	if !slices.Contains(got, "--add-dir") {
		t.Fatalf("writableArgv(codex.cmd) untouched: %v", got)
	}
	if ro := []string{`CODEX.EXE`, "exec", "--sandbox", "read-only", "-"}; slices.Contains(writableArgv(ro, env), "--add-dir") {
		t.Fatal("read-only CODEX.EXE escalated")
	}

	app, ok := mapCodexAppArgs([]string{`codex.cmd`, "exec", "--sandbox", "runner", "-"})
	if !ok || app == nil {
		t.Fatal("codex.cmd App Server mapping rejected")
	}

	stream, streaming := claudeStreamArgv([]string{`claude.cmd`, "-p", "hi"})
	if !streaming || !slices.Equal(stream, []string{`claude.cmd`, "--output-format", "stream-json", "--verbose", "-p", "hi"}) {
		t.Fatalf("claudeStreamArgv(claude.cmd) = %v %v", stream, streaming)
	}
	if !claudeExplicitFormat([]string{`CLAUDE.EXE`, "-p", "--output-format", "stream-json"}) {
		t.Fatal("claudeExplicitFormat(CLAUDE.EXE) false")
	}
	if argv, changed := claudeStreamArgv([]string{`run-tool.cmd`, "-p", "hi"}); changed {
		t.Fatalf("wrapper streamed as claude: %v %v", argv, changed)
	}

	if roots := CLIJournalRoots([]string{`C:\x\claude.EXE`}); len(roots) != 1 || roots[0] != "projects" {
		t.Fatalf("CLIJournalRoots(CLAUDE.EXE) = %v", roots)
	}
	if roots := CLIJournalRoots([]string{`pi.cmd`}); len(roots) != 1 || roots[0] != "sessions" {
		t.Fatalf("CLIJournalRoots(pi.cmd) = %v", roots)
	}
	if flags := nativeDisabledFlags([]string{`PI.CMD`, "--no-session"}); len(flags) != 1 || flags[0] != "--no-session" {
		t.Fatalf("nativeDisabledFlags(PI.CMD) = %v", flags)
	}
	if note := codexAuthFailureNote([]string{`codex.cmd`, "exec"}, "ERROR: refresh token was already used."); note == "" {
		t.Fatal("codexAuthFailureNote(codex.cmd) empty")
	}
}

// TestWindowsFormShellFallbackSelection checks tool selection: a configured
// wrapper stays eligible for cv_exec while the recognized native CLIs never
// get it, under their Windows entry names too.
func TestWindowsFormShellFallbackSelection(t *testing.T) {
	t.Parallel()
	fallback := `C:\npm\claude.cmd`
	tm := &team{job: protocol.Job{Board: true}, models: protocol.Models{ShellFallback: []string{fallback}}}
	shell := func(defs []modeltools.Definition) bool {
		for _, d := range defs {
			if d.Name == "cv_exec" {
				return true
			}
		}
		return false
	}
	if shell(memberToolsForArgv(tm, &member{id: "m", role: "worker"}, []string{fallback}, true)) {
		t.Fatal("native claude.cmd offered cv_exec")
	}
	wrapper := `C:\opt\bin\run.cmd`
	tm.models = protocol.Models{ShellFallback: []string{wrapper}}
	if !shell(memberToolsForArgv(tm, &member{id: "m", role: "worker"}, []string{wrapper}, true)) {
		t.Fatal("configured wrapper missing cv_exec")
	}
}
