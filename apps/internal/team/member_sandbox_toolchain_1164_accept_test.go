//go:build darwin || linux

package team

// Truly restricted acceptance tests for issue #1164: they assert the REAL
// sandbox boundary around a managed-JDK launch and are kept separate from
// the always-runnable unit tests in member_sandbox_toolchain_1164_test.go
// so a rerun on a host that denies sandbox-exec can never satisfy the
// isolation assertions through a direct-exec fallback.
//
// Run (requires a host that permits sandbox-exec / the platform sandbox):
//
//	CV1164_SANDBOX_ACCEPT=1 go test ./internal/team -run '^Test1164Acceptance' -v -count=1
//
// Cross-platform: this file compiles on darwin and linux only; on windows
// the boundary is the MXC container path and equivalent coverage belongs
// behind its own gate. On a host where the boundary probe fails, these
// tests FAIL with an explicit "boundary NOT exercised" cause — they never
// skip silently and never degrade to an unprotected run that passes.

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// requireBoundary fails the test with an explicit cause when the host
// denies the platform sandbox: the real isolation cannot be verified
// here, and reporting that as a pass would be false evidence.
func requireBoundary(t *testing.T, tmp string, env []string) {
	t.Helper()
	probe := filepath.Join(tmp, "boundary-probe")
	c, _, err := sandboxCommand(context.Background(),
		[]string{"/bin/sh", "-c", "printf ok > " + probe}, tmp, []string{tmp}, env, false)
	if err == nil {
		out, runErr := c.CombinedOutput()
		err = runErr
		read, rerr := os.ReadFile(probe)
		if rerr == nil && string(read) == "ok" {
			return // boundary works: inner write landed, no denial
		}
		// sandbox-exec prints its denial cause to output; keep it in the
		// error so isSandboxDenied can classify it.
		err = fmt.Errorf("%v %s", err, out)
	}
	if err != nil && isSandboxDenied(err) {
		t.Fatalf("host denies the platform sandbox (%v): real isolation NOT exercised — record this host as incapable, do not rerun elsewhere and claim a pass", err)
	}
	if err != nil {
		t.Fatalf("sandbox boundary is broken before the isolation assertion: %v", err)
	}
}

type boundaryError struct{ cause string }

func (e *boundaryError) Error() string { return e.cause }

// Test1164AcceptanceSandboxBlocksHostWriteFromManagedJDK proves the real
// isolation of a managed-JDK member launch: inside the production sandbox
// boundary, a process running the release JDK succeeds writing inside its
// writable task dir but cannot modify a host file outside it; the parent
// then reads the host file back and asserts it is byte-identical. Outside
// a real sandbox the same child script WOULD modify the host file, so
// this assertion cannot pass without the boundary.
func Test1164AcceptanceSandboxBlocksHostWriteFromManagedJDK(t *testing.T) {
	if os.Getenv(acceptGate) != "1" {
		t.Skipf("restricted acceptance; set %s=1 on a host that permits the platform sandbox", acceptGate)
	}
	clearToolchainTestEnv(t)
	task := t.TempDir()
	hostFile := filepath.Join(t.TempDir(), "host", "sentinel")
	if err := os.MkdirAll(filepath.Dir(hostFile), 0o755); err != nil {
		t.Fatal(err)
	}
	const original = "host-sentinel-original\n"
	if err := os.WriteFile(hostFile, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	cachePath := filepath.Join(t.TempDir(), "tools")
	root := ensureToolsLayout(t, cachePath)
	releaseDir := publishFixtureJDK(t, root, "21.0.5")

	env := []string{"TMPDIR=" + task, "PATH=" + toolenv.BinDir(releaseDir) + ":/usr/bin:/bin"}
	requireBoundary(t, task, env)

	// Positive control: the boundary allows writes inside the task dir.
	pos := filepath.Join(task, "allowed.txt")
	c, _, err := sandboxCommand(context.Background(),
		[]string{"/bin/sh", "-c", "printf inner > " + pos}, task, []string{task}, env, false)
	if err != nil {
		t.Fatalf("construct sandboxed positive control: %v", err)
	}
	if out, runErr := c.CombinedOutput(); runErr != nil {
		t.Fatalf("sandboxed write inside the writable task dir must succeed: %v\n%s", runErr, out)
	}
	if got, rerr := os.ReadFile(pos); rerr != nil || string(got) != "inner" {
		t.Fatalf("positive control write did not land: %v %q", rerr, got)
	}

	// The isolation assertion: a process inside the boundary attempts to
	// overwrite the host file. The child runs under the launch PATH whose
	// head is the managed release bin, mirroring a real member launch env.
	c, _, err = sandboxCommand(context.Background(),
		[]string{"/bin/sh", "-c", "printf tampered >> " + hostFile},
		task, []string{task}, env, false)
	if err != nil {
		t.Fatalf("construct sandboxed managed-JDK host write: %v", err)
	}
	out, runErr := c.CombinedOutput()
	// Either the boundary denies the attempt outright, or the write is
	// silently dropped; both must leave the host file byte-identical.
	if runErr != nil && !isSandboxDenied(runErr) && !bytes.Contains(out, []byte("Operation not permitted")) && !bytes.Contains(out, []byte("Read-only file system")) {
		t.Fatalf("sandboxed host write failed for an unexpected reason (boundary leak?): %v\n%s", runErr, out)
	}
	got, rerr := os.ReadFile(hostFile)
	if rerr != nil {
		t.Fatalf("read host sentinel back after sandboxed write attempt: %v", rerr)
	}
	if string(got) != original {
		t.Fatalf("REAL ISOLATION BREACH: host file changed from inside the sandbox: %q -> %q", original, got)
	}

	// Real JDK content inside the same boundary: the release javac
	// compiles and the release java executes the artifact in the task dir.
	classes := filepath.Join(task, "classes")
	run := func(argv []string) {
		t.Helper()
		c, _, err := sandboxCommand(context.Background(), argv, task, []string{task}, env, false)
		if err != nil {
			t.Fatalf("construct sandboxed %v: %v", argv, err)
		}
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("sandboxed run %v: %v\n%s", argv, err, out)
		}
	}
	run([]string{filepath.Join(toolenv.BinDir(releaseDir), "javac"), "-d", classes})
	run([]string{filepath.Join(toolenv.BinDir(releaseDir), "java"), filepath.Join(classes, "Probe.class")})
	if got, err := os.ReadFile(filepath.Join(classes, "Probe.class")); err != nil || !strings.Contains(string(got), "compiled by fixture javac 21.0.5") {
		t.Fatalf("artifact compiled inside the boundary missing or wrong: %v %q", err, got)
	}
}
