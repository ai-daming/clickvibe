//go:build linux

package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/team"
)

func TestLinuxIsolationReusesTeamToolPath(t *testing.T) {
	if got, want := isolationToolPath(), team.SandboxToolPath(); got != want {
		t.Fatalf("isolationToolPath() = %q, want the shared team path %q", got, want)
	}
	if got := isolationToolPath(); got != "/usr/bin/bwrap" {
		t.Fatalf("Linux isolation tool path = %q, want /usr/bin/bwrap", got)
	}
}

func TestLinuxIsolationMissingBubblewrapNamesInstallAction(t *testing.T) {
	tool := filepath.Join(t.TempDir(), "absent-bwrap")
	withOverride(t, &isolationToolPath, func() string { return tool })
	withOverride(t, &sandboxArgvProbe, func([]string, string, []string) ([]string, error) {
		return nil, fmt.Errorf("sandbox unavailable: stat %s: no such file", tool)
	})
	res := checkIsolation(context.Background(), Request{Component: CompIsolation, Context: serverOnlyContext(t.TempDir())})
	if res.Status != StatusMissing {
		t.Fatalf("missing bwrap = %+v, want missing", res)
	}
	if !strings.Contains(res.Detail, tool) {
		t.Fatalf("missing detail must name the tool path %q: %q", tool, res.Detail)
	}
	for _, want := range []string{"bubblewrap", "install", "apt-get", "re-run", "never skipped"} {
		if !strings.Contains(res.RecoveryHint, want) {
			t.Fatalf("missing recovery hint lacks %q: %q", want, res.RecoveryHint)
		}
	}
	if res.RecoveryHint == "" {
		t.Fatal("missing bwrap must carry a recovery hint")
	}
}

func TestLinuxIsolationPresentButUnusableFailsWithRecovery(t *testing.T) {
	tool := filepath.Join(t.TempDir(), "bwrap")
	if err := os.WriteFile(tool, []byte("#!/bin/sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	withOverride(t, &isolationToolPath, func() string { return tool })
	withOverride(t, &sandboxArgvProbe, func([]string, string, []string) ([]string, error) {
		return nil, fmt.Errorf("sandbox unavailable: %s is not executable", tool)
	})
	res := checkIsolation(context.Background(), Request{Component: CompIsolation, Context: serverOnlyContext(t.TempDir())})
	if res.Status != StatusFailed || res.RecoveryHint == "" {
		t.Fatalf("unusable bwrap = %+v, want failed with hint", res)
	}
	if !strings.Contains(res.Detail, "not executable") || !strings.Contains(res.RecoveryHint, tool) || !strings.Contains(res.RecoveryHint, "executable") {
		t.Fatalf("unusable bwrap detail/hint must name the tool and executable condition: %+v", res)
	}
	if !strings.Contains(res.RecoveryHint, "never downgraded") {
		t.Fatalf("hint must forbid downgrading isolation: %q", res.RecoveryHint)
	}
}

func TestLinuxIsolationRunFailureNamespaceRecovery(t *testing.T) {
	tool := filepath.Join(t.TempDir(), "bwrap")
	if err := os.WriteFile(tool, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	withOverride(t, &isolationToolPath, func() string { return tool })
	withOverride(t, &sandboxArgvProbe, func([]string, string, []string) ([]string, error) {
		return []string{"/bin/sh", "-c", "echo 'bwrap: Creating new namespace failed: Operation not permitted' >&2; exit 1"}, nil
	})
	res := checkIsolation(context.Background(), Request{Component: CompIsolation, Context: serverOnlyContext(t.TempDir())})
	if res.Status != StatusFailed || res.RecoveryHint == "" {
		t.Fatalf("namespace failure = %+v, want failed with hint", res)
	}
	if !strings.Contains(res.Detail, "namespace failed") {
		t.Fatalf("detail must preserve the probe cause: %q", res.Detail)
	}
	for _, want := range []string{"user namespaces", "kernel.unprivileged_userns_clone", "re-run", "never downgraded"} {
		if !strings.Contains(res.RecoveryHint, want) {
			t.Fatalf("namespace recovery hint lacks %q: %q", want, res.RecoveryHint)
		}
	}
}

func TestLinuxIsolationGenericRunFailureKeepsCauseAndRecheck(t *testing.T) {
	tool := filepath.Join(t.TempDir(), "bwrap")
	if err := os.WriteFile(tool, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	withOverride(t, &isolationToolPath, func() string { return tool })
	withOverride(t, &sandboxArgvProbe, func([]string, string, []string) ([]string, error) {
		return []string{"/bin/sh", "-c", "echo 'bwrap: bind /missing failed' >&2; exit 1"}, nil
	})
	res := checkIsolation(context.Background(), Request{Component: CompIsolation, Context: serverOnlyContext(t.TempDir())})
	if res.Status != StatusFailed || res.RecoveryHint == "" {
		t.Fatalf("generic failure = %+v, want failed with hint", res)
	}
	if !strings.Contains(res.Detail, "bind /missing failed") || !strings.Contains(res.RecoveryHint, "read the probe failure") {
		t.Fatalf("generic failure must keep cause and re-check action: %+v", res)
	}
}

func TestLinuxIsolationReadyPathUsesSharedBoundaryArgs(t *testing.T) {
	root := t.TempDir()
	tool := filepath.Join(t.TempDir(), "bwrap")
	if err := os.WriteFile(tool, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	withOverride(t, &isolationToolPath, func() string { return tool })
	var gotProbe []string
	var gotDir string
	var gotWritable []string
	withOverride(t, &sandboxArgvProbe, func(argv []string, dir string, writable []string) ([]string, error) {
		gotProbe = append([]string(nil), argv...)
		gotDir = dir
		gotWritable = append([]string(nil), writable...)
		return []string{"/bin/true"}, nil
	})
	res := checkIsolation(context.Background(), Request{Component: CompIsolation, Context: serverOnlyContext(root)})
	if res.Status != StatusReady || res.RecoveryHint != "" {
		t.Fatalf("ready isolation = %+v, want ready", res)
	}
	if !strings.Contains(res.Detail, tool) || !strings.Contains(res.Detail, "bubblewrap") || !strings.Contains(res.Detail, "real probe process") {
		t.Fatalf("ready detail must name the tool and real probe: %q", res.Detail)
	}
	if len(gotProbe) != 1 || gotProbe[0] != "/bin/true" {
		t.Fatalf("probe argv = %v, want [/bin/true]", gotProbe)
	}
	if gotDir != filepath.Clean(root) {
		t.Fatalf("probe dir = %q, want %q", gotDir, root)
	}
	if len(gotWritable) != 1 || gotWritable[0] != filepath.Clean(root) {
		t.Fatalf("probe writable = %v, want [%s]", gotWritable, root)
	}
}

// TestLinuxIsolationRealProbeMatchesHost compares the hook with an
// independent launch through the shared team boundary on this host: ready
// only when the real launch succeeds; missing when the tool is absent; failed
// with an actionable hint when the tool exists but the launch is refused.
func TestLinuxIsolationRealProbeMatchesHost(t *testing.T) {
	root := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout+5*time.Second)
	defer cancel()
	res := checkIsolation(ctx, Request{Component: CompIsolation, Context: serverOnlyContext(root)})
	t.Logf("real isolation check on %s: %+v", HostOSArch(), res)
	tool := team.SandboxToolPath()
	if _, statErr := os.Stat(tool); errors.Is(statErr, os.ErrNotExist) {
		if res.Status != StatusMissing {
			t.Fatalf("tool %s absent but check = %+v, want missing", tool, res)
		}
		if !strings.Contains(res.RecoveryHint, "bubblewrap") {
			t.Fatalf("missing recovery hint must name bubblewrap: %q", res.RecoveryHint)
		}
		return
	}
	refArgv, refErr := team.SandboxArgv([]string{"/bin/true"}, root, []string{root})
	if refErr == nil {
		rctx, rcancel := context.WithTimeout(context.Background(), probeTimeout)
		defer rcancel()
		cmd := exec.CommandContext(rctx, refArgv[0], refArgv[1:]...)
		cmd.Dir = root
		cmd.Env = []string{}
		refErr = cmd.Run()
	}
	if refErr == nil {
		if res.Status != StatusReady {
			t.Fatalf("reference bwrap launch succeeded but hook = %+v, want ready", res)
		}
		if !strings.Contains(res.Detail, "bubblewrap") || !strings.Contains(res.Detail, tool) {
			t.Fatalf("ready detail must name bubblewrap and tool path: %q", res.Detail)
		}
		return
	}
	if res.Status != StatusFailed {
		t.Fatalf("reference bwrap launch failed (%v) but hook = %+v, want failed", refErr, res)
	}
	if res.RecoveryHint == "" || !strings.Contains(res.RecoveryHint, "never downgraded") {
		t.Fatalf("failed hook must carry actionable no-downgrade recovery: %+v", res)
	}
}
