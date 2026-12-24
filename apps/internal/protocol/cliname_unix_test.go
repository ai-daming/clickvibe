//go:build !windows

package protocol

import "testing"

// TestCommandNameUnixForm pins the non-Windows recognition: the exact
// basename with case preserved and no suffix stripping. The Windows forms
// are covered by cliname_windows_test.go.
func TestCommandNameUnixForm(t *testing.T) {
	t.Parallel()
	cases := []struct {
		argv []string
		want string
	}{
		{[]string{"Codex"}, "Codex"},
		{[]string{"/x/CODEX"}, "CODEX"},
		{[]string{"codex.cmd"}, "codex.cmd"},
		{[]string{"claude.EXE"}, "claude.EXE"},
		{[]string{"Pi"}, "Pi"},
	}
	for _, tc := range cases {
		if got := CommandName(tc.argv); got != tc.want {
			t.Fatalf("CommandName(%v) = %q, want %q", tc.argv, got, tc.want)
		}
	}
}

// TestDetectProviderUnixForm pins the unchanged Unix classification: an
// unusual suffix in the command basename is not a provider match, while the
// bare command matches case-insensitively as before — "Codex" and "CODEX"
// have always classified as the openai provider and must keep doing so.
func TestDetectProviderUnixForm(t *testing.T) {
	t.Parallel()
	cases := []struct {
		argv []string
		want string
	}{
		{[]string{"codex.cmd", "exec"}, "generic"},
		{[]string{"CLAUDE.EXE", "-p"}, "generic"},
		{[]string{"Codex", "exec"}, "openai"},
		{[]string{"/opt/bin/CODEX", "exec"}, "openai"},
	}
	for _, tc := range cases {
		if got := DetectProvider(tc.argv); got != tc.want {
			t.Fatalf("DetectProvider(%v) = %q, want %q", tc.argv, got, tc.want)
		}
	}
}
