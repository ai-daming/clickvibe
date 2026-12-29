package bootstrap

import (
	"strings"
	"testing"
)

func TestClassifyWindowsLogonSession(t *testing.T) {
	cases := []struct {
		name    string
		session uint32
		known   bool
		console uint32
		want    string
	}{
		{"desktop matches active console", 1, true, 1, "logged-on desktop session 1"},
		{"service session is background", 0, true, 1, "background session 0 (active console session is 1)"},
		{"ssh or scheduled session is background", 3, true, 1, "background session 3 (active console session is 1)"},
		{"no active console is background", 2, true, windowsNoActiveConsoleSession, "background session 2 (no active console session)"},
		{"unknown session is never guessed", 0, false, 1, "unknown logon session (process session could not be determined)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyWindowsLogonSession(tc.session, tc.known, tc.console); got != tc.want {
				t.Fatalf("classifyWindowsLogonSession(%d, %v, %d) = %q, want %q", tc.session, tc.known, tc.console, got, tc.want)
			}
		})
	}
}

func TestWindowsSessionGuidanceDistinguishesSessionKinds(t *testing.T) {
	cases := []struct {
		session string
		want    []string
	}{
		{"logged-on desktop session 1", []string{"logged-on desktop session 1", "verify the container", "re-check"}},
		{"background session 0 (active console session is 1)", []string{"background session 0", "sign in", "desktop", "not supported"}},
		{"unknown logon session (process session could not be determined)", []string{"could not be determined", "logged-on desktop", "re-check"}},
	}
	for _, tc := range cases {
		got := windowsSessionGuidance(tc.session)
		for _, want := range tc.want {
			if !strings.Contains(got, want) {
				t.Errorf("guidance for %q missing %q: %q", tc.session, want, got)
			}
		}
		if !strings.Contains(got, "never downgraded") {
			t.Errorf("guidance for %q must forbid downgrading isolation: %q", tc.session, got)
		}
	}
}
