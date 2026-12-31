//go:build darwin || linux

package team

// Real sandbox isolation acceptance for issue #1164, driven through the
// real product entry (*toolSession).run — the same start path that calls
// assembleMemberToolchains and hands the selections to the launch boundary
// as explicit read grants (withToolReadGrants inside run). The earlier
// draft drove a hand-constructed sandboxCommand with a test-composed PATH;
// that construction never carried the launch's own read grants and is not
// evidence of the production boundary, so it was removed: only the
// authorized launch itself proves grant composition.
//
// A locally controlled shell subprocess stands in for the model CLI (the
// real model needs the model network); the product startup, the member
// environment and the sandbox boundary are real. The fixture release only
// validates assembly and isolation — real JDK compile evidence must come
// from the official binaries.
//
// On a host that denies the boundary the test FAILS with the recorded
// cause, the same premise as requireFSBoxTool: unverified isolation is
// never reported as a pass or a silent skip. Run logs for such hosts are
// kept in $CV_ARTIFACT_DIR/acceptance/ outside the checkout.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// Test1164SandboxedMemberLaunchKeepsManagedReleaseReadOnly launches a
// member through the real entry in the git-only-checks repository and
// proves inside the same authorized boundary:
//
//  1. the fixture release is writable on the host (positive control, so
//     the denial asserted below can only come from the boundary);
//  2. the release sentinel is readable from inside the authorized launch
//     through the release's own read grant — the grant composition inside
//     run, not a test-composed PATH;
//  3. writing that same path from inside the launch fails;
//  4. the parent reads the sentinel back byte-identical.
//
// A rerun outside the sandbox cannot pass: step 3 would succeed and step 4
// would observe the tampered content.
func Test1164SandboxedMemberLaunchKeepsManagedReleaseReadOnly(t *testing.T) {
	wt := t.TempDir()
	writeGitOnlyChecksWorktree(t, wt)
	cachePath := filepath.Join(t.TempDir(), "tools")
	root := ensureToolsLayout(t, cachePath)
	releaseDir := publishFixtureJDK(t, root, "21.0.5")
	calls := countAcquire(t)
	tm, _ := cv1164Team(t, cachePath)

	// Positive control on the host: the fixture release is writable here.
	sentinel := filepath.Join(releaseDir, "sentinel.txt")
	const original = "host-sentinel-original\n"
	if err := os.WriteFile(sentinel, []byte(original), 0o644); err != nil {
		t.Fatalf("host must be able to write the release fixture sentinel: %v", err)
	}

	// The fixture CLI observes the boundary from inside the authorized
	// launch: it resolves the sentinel through the release read grant and
	// attempts the very same write.
	bin := cv1164ModelCLI(t,
		`echo "path0=${PATH%%:*}"`+"\n"+
			"if [ -f \""+sentinel+"\" ]; then echo \"read=$(cat "+sentinel+")\"; else echo \"read=MISSING\"; fi\n"+
			"if { printf tampered > \""+sentinel+"\"; } 2> \"$CV_ARTIFACT_DIR/cv1164-write-err.txt\"; then echo \"write=OK\"; else echo \"write=DENIED\"; fi\n")
	if err := cv1164Run(t, tm, "w1", bin, wt); err != nil {
		if isSandboxDenied(err) {
			t.Fatalf("host denies the platform sandbox (%v): real isolation NOT exercised here — project premise: hard failure, never a pass or a skip; keep the run log in $CV_ARTIFACT_DIR/acceptance", err)
		}
		t.Fatalf("real member launch: %v", err)
	}

	report := cv1164Report(t, tm, "w1")
	if !strings.HasPrefix(fieldValue(report, "path0"), toolenv.BinDir(releaseDir)) {
		t.Fatalf("launch PATH must lead with the release bin, report:\n%s", report)
	}
	// Positive read through the authorized launch's grants.
	if got := fieldValue(report, "read"); got != strings.TrimSpace(original) {
		t.Fatalf("the authorized launch must read the release sentinel through its grant, got %q, report:\n%s", got, report)
	}
	// Isolation: the same write from inside the launch fails.
	if got := fieldValue(report, "write"); got != "DENIED" {
		t.Fatalf("REAL ISOLATION BREACH: writing the managed release from inside the authorized launch reported %q, report:\n%s", got, report)
	}
	if errBody, err := os.ReadFile(filepath.Join(tm.dir, "artifacts", "w1", "cv1164-write-err.txt")); err != nil {
		t.Fatalf("the denied write must leave its failure evidence in the write-error log: %v", err)
	} else {
		msg := string(errBody)
		if !strings.Contains(msg, "Operation not permitted") && !strings.Contains(msg, "Read-only file system") {
			t.Fatalf("release write failed for an unexpected cause (boundary leak?): %s", msg)
		}
	}
	// The parent reads the sentinel back: byte-identical.
	got, rerr := os.ReadFile(sentinel)
	if rerr != nil {
		t.Fatalf("read release sentinel back after the sandboxed write attempt: %v", rerr)
	}
	if string(got) != original {
		t.Fatalf("REAL ISOLATION BREACH: release sentinel changed from inside the authorized launch: %q -> %q", original, got)
	}
	if *calls != 1 {
		t.Fatalf("supply entry calls = %d, want 1 for the one task launch", *calls)
	}
}

// isSandboxDenied reports whether the platform sandbox boundary itself is
// denied by the host (as in restricted macOS runners), as opposed to the
// launch construction being wrong.
func isSandboxDenied(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "sandbox_apply") || strings.Contains(msg, "Operation not permitted")
}
