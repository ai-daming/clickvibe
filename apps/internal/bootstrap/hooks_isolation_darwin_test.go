//go:build darwin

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

func TestDarwinIsolationReusesTeamToolPath(t *testing.T) {
	if got, want := isolationToolPath(), team.SandboxToolPath(); got != want {
		t.Fatalf("isolationToolPath() = %q, want the shared team path %q", got, want)
	}
	if got := isolationToolPath(); got != "/usr/bin/sandbox-exec" {
		t.Fatalf("macOS isolation tool path = %q, want /usr/bin/sandbox-exec", got)
	}
}

func TestDarwinIsolationMissingSandboxExecNamesRecovery(t *testing.T) {
	tool := filepath.Join(t.TempDir(), "absent-sandbox-exec")
	withOverride(t, &isolationToolPath, func() string { return tool })
	withOverride(t, &sandboxArgvProbe, func([]string, string, []string) ([]string, error) {
		return nil, fmt.Errorf("sandbox unavailable: stat %s: no such file", tool)
	})
	res := checkIsolation(context.Background(), Request{Component: CompIsolation, Context: serverOnlyContext(t.TempDir())})
	if res.Status != StatusMissing || res.RecoveryHint == "" {
		t.Fatalf("missing sandbox-exec = %+v, want missing with hint", res)
	}
	if !strings.Contains(res.Detail, tool) {
		t.Fatalf("missing detail must name the tool path: %q", res.Detail)
	}
	for _, want := range []string{"xcode-select", "re-run", "never skipped"} {
		if !strings.Contains(res.RecoveryHint, want) {
			t.Fatalf("missing recovery hint lacks %q: %q", want, res.RecoveryHint)
		}
	}
}

func TestDarwinIsolationPresentButUnusableFailsWithRecovery(t *testing.T) {
	tool := filepath.Join(t.TempDir(), "sandbox-exec")
	if err := os.WriteFile(tool, []byte("#!/bin/sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	withOverride(t, &isolationToolPath, func() string { return tool })
	withOverride(t, &sandboxArgvProbe, func([]string, string, []string) ([]string, error) {
		return nil, fmt.Errorf("sandbox unavailable: %s is not executable", tool)
	})
	res := checkIsolation(context.Background(), Request{Component: CompIsolation, Context: serverOnlyContext(t.TempDir())})
	if res.Status != StatusFailed || res.RecoveryHint == "" {
		t.Fatalf("unusable sandbox-exec = %+v, want failed with hint", res)
	}
	if !strings.Contains(res.RecoveryHint, tool) || !strings.Contains(res.RecoveryHint, "never downgraded") {
		t.Fatalf("unusable hint must name the tool and forbid downgrade: %q", res.RecoveryHint)
	}
}

func TestDarwinIsolationRunFailureProfileRecovery(t *testing.T) {
	tool := filepath.Join(t.TempDir(), "sandbox-exec")
	if err := os.WriteFile(tool, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	withOverride(t, &isolationToolPath, func() string { return tool })
	withOverride(t, &sandboxArgvProbe, func([]string, string, []string) ([]string, error) {
		return []string{"/bin/sh", "-c", "echo 'sandbox-exec: sandbox_apply: Operation not permitted' >&2; exit 71"}, nil
	})
	res := checkIsolation(context.Background(), Request{Component: CompIsolation, Context: serverOnlyContext(t.TempDir())})
	if res.Status != StatusFailed || res.RecoveryHint == "" {
		t.Fatalf("profile failure = %+v, want failed with hint", res)
	}
	if !strings.Contains(res.Detail, "sandbox_apply") {
		t.Fatalf("detail must preserve the probe cause: %q", res.Detail)
	}
	for _, want := range []string{"deprecated", "exact host", "re-check", "never downgraded"} {
		if !strings.Contains(res.RecoveryHint, want) {
			t.Fatalf("profile recovery hint lacks %q: %q", want, res.RecoveryHint)
		}
	}
}

func TestDarwinIsolationReadyPathUsesSharedBoundaryArgs(t *testing.T) {
	root := t.TempDir()
	tool := filepath.Join(t.TempDir(), "sandbox-exec")
	if err := os.WriteFile(tool, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	withOverride(t, &isolationToolPath, func() string { return tool })
	var gotProbe []string
	var gotDir string
	withOverride(t, &sandboxArgvProbe, func(argv []string, dir string, writable []string) ([]string, error) {
		gotProbe = append([]string(nil), argv...)
		gotDir = dir
		return []string{"/usr/bin/true"}, nil
	})
	res := checkIsolation(context.Background(), Request{Component: CompIsolation, Context: serverOnlyContext(root)})
	if res.Status != StatusReady || res.RecoveryHint != "" {
		t.Fatalf("ready isolation = %+v, want ready", res)
	}
	if !strings.Contains(res.Detail, tool) || !strings.Contains(res.Detail, "sandbox-exec") || !strings.Contains(res.Detail, "real probe process") {
		t.Fatalf("ready detail must name the tool and real probe: %q", res.Detail)
	}
	if len(gotProbe) != 1 || gotProbe[0] != "/usr/bin/true" {
		t.Fatalf("probe argv = %v, want [/usr/bin/true]", gotProbe)
	}
	if gotDir != filepath.Clean(root) {
		t.Fatalf("probe dir = %q, want %q", gotDir, root)
	}
}

// TestDarwinIsolationRealProbeMatchesHost compares the hook with an
// independent launch through the shared team boundary on this host: ready
// only when the real sandboxed launch succeeds; failed with actionable
// recovery when sandbox-exec exists but refuses to apply the profile (for
// example inside another sandbox or on a macOS version where it is refused).
func TestDarwinIsolationRealProbeMatchesHost(t *testing.T) {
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
		return
	}
	refArgv, refErr := team.SandboxArgv([]string{"/usr/bin/true"}, root, []string{root})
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
			t.Fatalf("reference sandbox-exec launch succeeded but hook = %+v, want ready", res)
		}
		if !strings.Contains(res.Detail, "sandbox-exec") || !strings.Contains(res.Detail, tool) {
			t.Fatalf("ready detail must name sandbox-exec and tool path: %q", res.Detail)
		}
		return
	}
	if res.Status != StatusFailed {
		t.Fatalf("reference sandbox-exec launch failed (%v) but hook = %+v, want failed", refErr, res)
	}
	if res.RecoveryHint == "" || !strings.Contains(res.RecoveryHint, "never downgraded") {
		t.Fatalf("failed hook must carry actionable no-downgrade recovery: %+v", res)
	}
}
