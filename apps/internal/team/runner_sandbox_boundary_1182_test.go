package team

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestRunnerSandboxBoundaryRendered verifies #1182: the Lead and Reviewer
// system bases — including the native handoff guidance and the default
// Reviewer professional spec — carry the two inherent Runner sandbox
// boundaries (no GitHub write access; no nested privileged isolation),
// with the honest-evidence rule intact.
func TestRunnerSandboxBoundaryRendered(t *testing.T) {
	// Full-statement facts (Lead/Reviewer system base).
	facts := []string{
		// No GitHub write access; Server-only PR delivery.
		"no GitHub write access",
		"only clickvibe-server updates the current Issue's PR through delivery",
		// Never ask for a writable GitHub session; deliver in-issue or new Issue.
		"never create an independent PR or temporary branch",
		"writable GitHub session",
		"recommend opening a separate Issue",
		// No nested privileged isolation; concrete platform facts.
		"cannot nest privileged isolation",
		"bwrap sandbox does not mount the host Docker daemon",
		"sandbox-exec sandbox cannot nest sandbox-exec (Operation not permitted)",
		// Environment-boundary disposition, not a blocking gap/wait.
		"not permission misconfiguration",
		"hosted-CI or local manual verification owner",
		"do not raise it as a blocking gap or cv_wait",
		"unsandboxed external remote entry",
		// Honest evidence invariants stay mandatory.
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
	// it must carry the facts but not embed the full system-base statement.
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
	} {
		if !strings.Contains(native, fact) {
			t.Errorf("native handoff guidance missing boundary fact %q", fact)
		}
	}

	// The default Reviewer professional spec restates the boundary so a
	// custom definition replacing it cannot silently drop the role prompt
	// either — but the role prompt itself must still carry the statement
	// (a custom spec replaces the spec text only).
	spec := defaultSection("reviewer")
	for _, fact := range []string{
		"no GitHub write access",
		"writable GitHub session",
		"cannot nest sandbox-exec",
		"hosted-CI or local manual owner",
	} {
		if !strings.Contains(spec, fact) {
			t.Errorf("default reviewer spec missing boundary fact %q", fact)
		}
	}

	// The embedded source file itself stays the single source for the
	// default spec: verify the on-disk file matches the embedded text.
	raw, err := os.ReadFile(filepath.Join("reviewer_default.md"))
	if err != nil {
		t.Fatalf("read reviewer_default.md: %v", err)
	}
	if strings.TrimSpace(string(raw)) != strings.TrimSpace(reviewerSpec) {
		t.Fatalf("embedded reviewerSpec differs from reviewer_default.md on disk")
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
