//go:build linux

package intake

// Composition and fail-closed behavior of the sandboxed production model
// entry (#1017): the launch argv is wrapped in the shared fsbox bubblewrap
// invocation with exactly the shared procenv grants — exact executable
// entries plus verified companion roots from the controlled tool PATH,
// never a wholesale PATH directory — and an unusable isolation refuses the
// launch instead of starting unprotected.

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/fsbox"
)

// requireModelSandboxHost skips only when the host cannot run the isolation
// primitive at all; a host where bubblewrap launches but the kernel ignores
// the mount flags (fsbox.ErrNotEnforced, seen on a restricted CI runner,
// Issue #1017) fails, not skips: the entry refuses launches there, so that
// fact must surface as a failure, never as a quiet green.
func requireModelSandboxHost(t *testing.T) {
	t.Helper()
	err := fsbox.Available()
	if err == nil {
		return
	}
	if errors.Is(err, fsbox.ErrNotEnforced) {
		t.Fatalf("host accepts the sandbox but does not enforce read-only mounts; live isolation fails, not skips: %v", err)
	}
	t.Skipf("fsbox unavailable on this host, live isolation unverified: %v", err)
}

func TestModelSandboxArgvComposesExplicitGrants(t *testing.T) {
	requireModelSandboxHost(t)
	root := t.TempDir()
	dir := filepath.Join(root, "work")
	call := filepath.Join(root, "spool", "call-1")
	state := filepath.Join(call, "cli-state", "cli-x")
	tools := filepath.Join(root, "tools")
	exe := filepath.Join(tools, "toolctl")
	for _, d := range []string{dir, state, tools} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(exe, []byte("#!/bin/sh\necho ok\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	sb := modelSandbox{
		dir:      dir,
		workDir:  dir,
		callDir:  call,
		stateDir: state,
		tools:    []string{tools},
		exe:      exe,
	}
	args, err := sb.argv([]string{exe, "-c", "echo"}, []string{"SSL_CERT_FILE=" + filepath.Join(root, "ca.pem")})
	if err != nil {
		t.Fatalf("argv: %v", err)
	}
	joined := joinArgs(args)
	w := "bind " + dir + " " + dir
	if strings.Count(joined, w) != 1 {
		t.Fatalf("work dir must be bound exactly once: %v", args)
	}
	for _, want := range []string{
		"/usr/bin/bwrap --die-with-parent --unshare-pid --tmpfs /",
		"--chdir " + dir,
		"--bind " + dir + " " + dir,
		"--bind " + call + " " + call,
		"--bind " + state + " " + state,
		// The controlled tool PATH is never granted wholesale: only the
		// exact selected executable entry from the shared resolver.
		"--ro-bind " + exe + " " + exe,
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("sandbox argv missing %q: %v", want, args)
		}
	}
	// No wholesale tool-directory grant and no sibling entry: the trusted
	// PATH directory itself and an unrelated executable beside the selected
	// one stay outside the mount set.
	for _, banned := range []string{
		"--ro-bind " + tools + " " + tools,
		"--ro-bind /usr/local/bin /usr/local/bin",
		"--ro-bind /usr/bin /usr/bin",
	} {
		if strings.Contains(joined, banned) {
			t.Fatalf("sandbox argv carries a wholesale grant %q: %v", banned, args)
		}
	}
	sibling := filepath.Join(tools, "unrelated")
	if strings.Contains(joined, sibling) {
		t.Fatalf("an unrelated tool-path sibling entered the grants: %v", args)
	}
	// The sandbox root is synthetic: unrelated host directories are not
	// bound anywhere in the argv.
	if strings.Contains(joined, "--ro-bind / /") || strings.Contains(joined, "--bind / /") {
		t.Fatalf("sandbox must not expose the host root: %v", args)
	}
	// A configured TLS trust path that does not exist grants nothing; the
	// managed environment value never appears as a mount.
	if strings.Contains(joined, "ca.pem") {
		t.Fatalf("a missing configured TLS path must not enter the grants: %v", args)
	}
}

func TestModelSandboxRefusesUnusableGrants(t *testing.T) {
	requireModelSandboxHost(t)
	// A writable path that does not exist must fail the launch closed.
	sb := modelSandbox{dir: t.TempDir(), workDir: t.TempDir(), callDir: "/absent/spool", exe: "/bin/true"}
	if _, err := sb.argv([]string{"/bin/true"}, nil); err == nil {
		t.Fatal("a missing writable grant must refuse the launch")
	}
	// A grant covering the home directory is refused by the shared
	// primitive, never silently accepted.
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home directory")
	}
	if _, err := (modelSandbox{dir: t.TempDir(), workDir: t.TempDir(), tempRoot: home, exe: "/bin/true"}).argv([]string{"/bin/true"}, nil); err == nil || !strings.Contains(err.Error(), "home") {
		t.Fatalf("a grant covering the home directory must be refused, got %v", err)
	}
}

func joinArgs(args []string) string {
	return strings.Join(args, " ")
}
