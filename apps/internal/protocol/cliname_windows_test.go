//go:build windows

package protocol

import "testing"

// TestCommandNameWindowsForm covers the actual Windows executable forms:
// case-insensitive basenames with the .exe and .cmd entry suffixes ignored,
// ordinary wrappers and near-misses still unrecognized.
func TestCommandNameWindowsForm(t *testing.T) {
	t.Parallel()
	cases := []struct {
		argv []string
		want string
	}{
		{[]string{`C:\npm\codex.cmd`, "exec"}, "codex"},
		{[]string{`C:\npm\CODEX.CMD`}, "codex"},
		{[]string{`C:\Program Files\Codex\Codex.EXE`}, "codex"},
		{[]string{`codex`}, "codex"},
		{[]string{`Claude`}, "claude"},
		{[]string{`C:\bin\CLAUDE.exe`, "-p"}, "claude"},
		{[]string{`pi.cmd`}, "pi"},
		{[]string{`C:\tools\PI.CMD`}, "pi"},
		// Wrappers and near-misses stay unrecognized.
		{[]string{`codex-wrapper.cmd`}, "codex-wrapper"},
		{[]string{`MyCodex.exe`}, "mycodex"},
		{[]string{`codex.bak`}, "codex.bak"},
		{[]string{`codex.exe.exe`}, "codex.exe"},
		{[]string{`claude.sh`}, "claude.sh"},
		// At most one entry suffix is removed: a double-suffixed name is a
		// distinct entry, never a bare native CLI.
		{[]string{`codex.cmd.exe`, "exec"}, "codex.cmd"},
		{[]string{`codex.exe.cmd`}, "codex.exe"},
		{[]string{`C:\bin\CODEX.CMD.EXE`}, "codex.cmd"},
	}
	for _, tc := range cases {
		if got := CommandName(tc.argv); got != tc.want {
			t.Fatalf("CommandName(%v) = %q, want %q", tc.argv, got, tc.want)
		}
	}
}

// TestDetectProviderWindowsForm checks provider classification for the
// Windows entry forms of the CLIs.
func TestDetectProviderWindowsForm(t *testing.T) {
	t.Parallel()
	cases := []struct {
		argv []string
		want string
	}{
		{[]string{`C:\npm\codex.cmd`, "exec"}, "openai"},
		{[]string{`Codex.EXE`, "exec"}, "openai"},
		{[]string{`C:\bin\CLAUDE.EXE`, "-p", "--model", "claude-sonnet-4"}, "anthropic"},
		{[]string{`my-wrapper.cmd`, "--foo"}, "generic"},
		// Double-suffix counterexamples stay unrecognized providers.
		{[]string{`codex.cmd.exe`, "exec"}, "generic"},
		{[]string{`codex.exe.cmd`}, "generic"},
	}
	for _, tc := range cases {
		if got := DetectProvider(tc.argv); got != tc.want {
			t.Fatalf("DetectProvider(%v) = %q, want %q", tc.argv, got, tc.want)
		}
	}
}

// TestSelectModelFailureEvidenceWindowsForm checks that the Codex exit
// evidence selection applies to the Windows entry forms too and stays off
// for every other command.
func TestSelectModelFailureEvidenceWindowsForm(t *testing.T) {
	t.Parallel()
	text := "echo of the task prompt\nERROR: terminal cause\n"
	if got := SelectModelFailureEvidence([]string{`C:\npm\codex.cmd`}, text); got != "ERROR: terminal cause" {
		t.Fatalf("codex.cmd evidence = %q", got)
	}
	if got := SelectModelFailureEvidence([]string{`CODEX.EXE`}, text); got != "ERROR: terminal cause" {
		t.Fatalf("CODEX.EXE evidence = %q", got)
	}
	if got := SelectModelFailureEvidence([]string{`codex-wrapper.cmd`}, text); got != text {
		t.Fatalf("wrapper evidence must stay unchanged, got %q", got)
	}
	// A double-suffixed name is not the Codex CLI.
	if got := SelectModelFailureEvidence([]string{`codex.cmd.exe`}, text); got != text {
		t.Fatalf("codex.cmd.exe evidence must stay unchanged, got %q", got)
	}
}
