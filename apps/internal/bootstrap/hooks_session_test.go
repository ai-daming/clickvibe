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
		{"service session is background", 0, true, 1, "background session 0 (Windows services never run interactive desktops)"},
		{"non-console nonzero session is unverified, not background", 3, true, 1, "session 3 of unverified kind (not the active console session 1; could be a remote-desktop or other interactive desktop)"},
		{"nonzero session with no active console is unverified", 2, true, windowsNoActiveConsoleSession, "session 2 of unverified kind (no active console session; could still be an interactive remote-desktop session)"},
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
		{"background session 0 (Windows services never run interactive desktops)", []string{"background session 0", "sign in", "desktop", "not supported"}},
		{"session 3 of unverified kind (not the active console session 1; could be a remote-desktop or other interactive desktop)", []string{"could not be verified", "logged-on desktop", "remote-desktop", "re-check"}},
		{"unknown logon session (process session could not be determined)", []string{"could not be verified", "logged-on desktop", "re-check"}},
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
