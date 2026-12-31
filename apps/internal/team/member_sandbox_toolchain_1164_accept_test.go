//go:build darwin || linux

package team

// Real sandbox isolation acceptance for issue #1164. It runs by default on
// hosts that permit the platform sandbox (regular CI): there is no
// environment gate and no direct-exec fallback. The shell fixture only
// validates assembly (PATH/JAVA_HOME, argv preservation, read grants) and
// isolation — real JDK compile evidence must come from the official
// binaries, never this fixture.
//
// On a host that denies the boundary the test FAILS with the recorded
// cause, the same premise as requireFSBoxTool: unverified isolation is
// never reported as a pass or a silent skip. Run logs for such hosts are
// kept in $CV_ARTIFACT_DIR/acceptance/ outside the checkout.

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// Test1164SandboxedMemberLaunchKeepsManagedReleaseReadOnly drives the real
// per-command member launch preparation (preparePlanToolchain — the entry
// production execution.go composes sandboxCommandReadOnly from), grants
// the selected managed release exactly as production does
// (withToolReadGrants over the returned selections), and proves inside the
// same boundary:
//
//  1. the fixture release is writable on the host (positive control);
//  2. the same sentinel path inside the release is readable from the
//     sandboxed launch resolved through the launch PATH (the read grant
//     composes with the launch grants);
//  3. writing that same path from inside the sandbox fails;
//  4. the parent reads the sentinel back byte-identical.
//
// A rerun outside the sandbox cannot pass: step 3 would succeed and step 4
// would observe the tampered content.
func Test1164SandboxedMemberLaunchKeepsManagedReleaseReadOnly(t *testing.T) {
	clearToolchainTestEnv(t)
	wt := t.TempDir()
	writeGitOnlyChecksWorktree(t, wt)
	cachePath := filepath.Join(t.TempDir(), "tools")
	root := ensureToolsLayout(t, cachePath)
	releaseDir := publishFixtureJDK(t, root, "21.0.5")
	calls := countAcquire(t)

	tk, _, tmp := unitToolchainTeam(t, cachePath)
	env := []string{"TMPDIR=" + tmp, "PATH=/usr/bin:/bin"}
	res, err := tk.preparePlanToolchain(context.Background(), []string{"./gradlew", "test"}, wt, tmp, env, nil, nil, nil)
	if err != nil {
		t.Fatalf("real member launch preparation: %v", err)
	}
	defer res.Close()
	if len(res.Selections) != 1 || res.Selections[0].Source != execprep.SourceManaged || filepath.Clean(res.Selections[0].Release) != filepath.Clean(releaseDir) {
		t.Fatalf("managed release selection = %+v, want the published JDK 21.0.5 release %s", res.Selections, releaseDir)
	}
	if path, ok := toolEnvLookup(res.Additions, "PATH"); !ok || !strings.HasPrefix(path, toolenv.BinDir(releaseDir)) {
		t.Fatalf("launch PATH must lead with the release bin, got %q", path)
	}
	if home, ok := toolEnvLookup(res.Additions, "JAVA_HOME"); !ok || filepath.Clean(home) != filepath.Clean(releaseDir) {
		t.Fatalf("launch JAVA_HOME = %v, want %q", home, releaseDir)
	}
	finalEnv := append(append([]string{}, env...), res.Additions...)

	// Positive control on the host: the fixture release is writable here,
	// so the denial asserted below can only come from the boundary.
	sentinel := filepath.Join(releaseDir, "sentinel.txt")
	const original = "host-sentinel-original\n"
	if err := os.WriteFile(sentinel, []byte(original), 0o644); err != nil {
		t.Fatalf("host must be able to write the release fixture sentinel: %v", err)
	}

	// Boundary sanity: a write inside the task dir lands.
	pos := filepath.Join(tmp, "allowed.txt")
	c, _, err := sandboxCommand(context.Background(), []string{"/bin/sh", "-c", "printf inner > " + pos}, tmp, []string{tmp}, finalEnv, false)
	if err != nil {
		t.Fatalf("construct sandboxed positive control: %v", err)
	}
	if out, runErr := c.CombinedOutput(); runErr != nil {
		if isSandboxDenied(fmt.Errorf("%v %s", runErr, out)) {
			t.Fatalf("host denies the platform sandbox (%v: %s): real isolation NOT exercised here — project premise: hard failure, never a pass or a skip; keep the run log in $CV_ARTIFACT_DIR/acceptance", runErr, out)
		}
		t.Fatalf("sandboxed write inside the writable task dir must succeed: %v\n%s", runErr, out)
	}

	// Positive read: the same release path is readable from inside the
	// boundary — the entry resolves through the launch PATH to the release
	// java, and the release read grant covers the sentinel.
	c, _, err = sandboxCommand(context.Background(), []string{"java", sentinel}, tmp, []string{tmp}, finalEnv, false)
	if err != nil {
		t.Fatalf("construct sandboxed release read: %v", err)
	}
	out, readErr := c.CombinedOutput()
	if readErr != nil {
		t.Fatalf("sandboxed read of the release sentinel must succeed (read grant broken?): %v\n%s", readErr, out)
	}
	if !strings.Contains(string(out), "host-sentinel-original") {
		t.Fatalf("sandboxed read returned wrong release sentinel content: %q", out)
	}

	// Isolation: writing the very same path from inside the sandbox fails.
	c, _, err = sandboxCommand(context.Background(), []string{"/bin/sh", "-c", "printf tampered > " + sentinel}, tmp, []string{tmp}, finalEnv, false)
	if err != nil {
		t.Fatalf("construct sandboxed release write: %v", err)
	}
	out, runErr := c.CombinedOutput()
	if runErr == nil {
		t.Fatalf("REAL ISOLATION BREACH: sandboxed write into the managed release succeeded (%s)", out)
	}
	if !bytes.Contains(out, []byte("Operation not permitted")) && !bytes.Contains(out, []byte("Read-only file system")) {
		t.Fatalf("release write failed for an unexpected cause (boundary leak?): %v\n%s", runErr, out)
	}

	// The parent reads the sentinel back: byte-identical.
	got, rerr := os.ReadFile(sentinel)
	if rerr != nil {
		t.Fatalf("read release sentinel back after the sandboxed write attempt: %v", rerr)
	}
	if string(got) != original {
		t.Fatalf("REAL ISOLATION BREACH: release sentinel changed from inside the sandbox: %q -> %q", original, got)
	}

	if *calls != 1 {
		t.Fatalf("supply entry calls = %d, want 1 for the one task launch", *calls)
	}
}
