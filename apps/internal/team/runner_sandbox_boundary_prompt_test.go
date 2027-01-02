package team

import (
	"strings"
	"testing"
)

// TestRunnerSandboxBoundaryPrompt verifies #1182: the Lead and Reviewer
// system bases — including the native handoff guidance and the default
// Reviewer professional spec — carry the two inherent Runner sandbox
// boundaries, the explicit pre-merge local/manual/real-device acceptance
// gate exception, and the routing the rule prescribes, while honest-evidence
// invariants stay intact.
func TestRunnerSandboxBoundaryPrompt(t *testing.T) {
	facts := []string{
		// No GitHub write access; Server-only PR delivery.
		"no GitHub write access",
		"only clickvibe-server updates the current Issue's PR through delivery",
		// Never ask for a writable GitHub session; deliver in-issue or new Issue.
		"never create an independent PR or temporary branch",
		"writable GitHub session",
		// No nested privileged isolation; concrete platform facts.
		"cannot nest privileged isolation",
		"bwrap sandbox does not mount the host Docker daemon",
		"sandbox-exec sandbox cannot nest sandbox-exec (Operation not permitted)",
		// Environment-boundary disposition, not a blocking gap/wait — for
		// capabilities that are genuinely unavailable and have no declared
		// formal container route.
		"not permission misconfiguration",
		"hosted-CI or local manual verification owner",
		"do not raise it as a blocking gap or cv_wait",
		// Declared container coverage routes through the formal container
		// checks (#1221), outside the member sandbox, and stays mandatory.
		"never runs containers ad hoc",
		"formal container checks (the @services entries)",
		"isolated task containers outside the member sandbox",
		"those checks stay mandatory like every check",
		// Explicit acceptance gate is never excused as a sandbox limitation.
		"when the user explicitly required pre-merge local, manual, or real-device verification, that gate stays",
		"follows the normal gap and cv_wait rules",
		// Lead routing: the declared container route first, then in-scope CI,
		// arranged manual evidence, separate Issue.
		"a declared formal container check runs through the task's isolated container route",
		"other in-scope checks go through the current Issue's PR and hosted CI when applicable",
		"arrange and report the required manual verification, and resume when the evidence is supplied",
		// Honest evidence invariants stay mandatory.
		"checks the sandbox can run stay mandatory",
		"unexecuted items are never reported as passed",
	}

	check := func(name, text string, maxOnce int) {
		t.Helper()
		if n := strings.Count(text, runnerSandboxBoundary); n != maxOnce {
			t.Fatalf("%s: boundary statement rendered %d times, want %d", name, n, maxOnce)
		}
		for _, fact := range facts {
			if !strings.Contains(text, fact) {
				t.Errorf("%s: rendered prompt missing boundary fact %q", name, fact)
			}
		}
	}

	check("lead", instructions("lead", map[string]bool{"cv_reset": true}), 1)
	check("reviewer", instructions("reviewer", nil), 1)

	// The native-handoff guidance restates the boundary in its own words;
	// it must carry the facts, the explicit-gate exception and the routing,
	// but not embed the full system-base statement.
	native := nativeOptions([]string{"linux/amd64"})
	if strings.Contains(native, runnerSandboxBoundary) {
		t.Fatalf("native handoff guidance unexpectedly embeds the full system-base statement")
	}
	for _, fact := range []string{
		"no GitHub write access",
		"writable GitHub session",
		"cannot nest sandbox-exec",
		"hosted-CI or local manual owner",
		"never a blocking gap or wait",
		"unless the user explicitly required pre-merge local, manual, or real-device verification",
		"that acceptance gate stays",
		// Declared container coverage routes through the formal container
		// checks (#1221); other in-scope work keeps the ordinary routing.
		"never runs containers ad hoc",
		"formal container checks (the @services entries)",
		"current Issue's PR and hosted CI when applicable",
		"arranged and reported, resuming when its evidence is supplied",
		"recommended as a separate Issue",
	} {
		if !strings.Contains(native, fact) {
			t.Errorf("native handoff guidance missing boundary fact %q", fact)
		}
	}

	// The default Reviewer professional spec must refer to the same rule —
	// including the explicit-gate exception and its routing pointer — rather
	// than restating a contradictory or self-contained policy.
	spec := defaultSection("reviewer")
	for _, fact := range []string{
		"no GitHub write access",
		"writable GitHub session",
		"cannot nest sandbox-exec",
		"hosted-CI or local manual owner",
		"unless the user explicitly required pre-merge local, manual, or real-device verification",
		"normal gap and cv_wait rules stated in your role instructions",
		// Declared container coverage routes through the formal container
		// checks (#1221); the reviewer judges them like any mandatory check.
		"never runs containers ad hoc",
		"formal container checks (the @services entries)",
		"isolated task containers",
		"those checks stay mandatory",
	} {
		if !strings.Contains(spec, fact) {
			t.Errorf("default reviewer spec missing boundary fact %q", fact)
		}
	}
}

// TestRunnerSandboxBoundaryNotForWorker verifies the boundary statement is a
// Lead/Reviewer system-base fact: the Worker base relies on the common layer
// and does not duplicate the full statement.
func TestRunnerSandboxBoundaryNotForWorker(t *testing.T) {
	if strings.Contains(instructions("worker", nil), runnerSandboxBoundary) {
		t.Fatalf("worker prompt unexpectedly contains the full Runner sandbox boundary statement")
	}
}
