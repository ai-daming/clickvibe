//go:build linux

package intake

// Composition and fail-closed behavior of the sandboxed production model
// entry (#1017): the launch argv is wrapped in the shared fsbox bubblewrap
// invocation with exactly the explicit grants, and an unusable isolation
// refuses the launch instead of starting unprotected.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestModelSandboxArgvComposesExplicitGrants(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "work")
	call := filepath.Join(root, "spool", "call-1")
	state := filepath.Join(call, "cli-state", "cli-x")
	for _, d := range []string{dir, state} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	sb := modelSandbox{
		dir:      dir,
		workDir:  dir,
		callDir:  call,
		stateDir: state,
		tools:    []string{"/usr/bin", "/usr/local/bin"},
		exe:      "/bin/sh",
	}
	args, err := sb.argv([]string{"/bin/sh", "-c", "echo"})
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
		"--ro-bind /usr/bin /usr/bin",
		"--ro-bind /usr/local/bin /usr/local/bin",
		"--bind " + dir + " " + dir,
		"--bind " + call + " " + call,
		"--bind " + state + " " + state,
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("sandbox argv missing %q: %v", want, args)
		}
	}
	// The symlinked shell is granted at its real target, not /bin/sh.
	if !strings.Contains(joined, "/usr/bin/dash") || strings.Contains(joined, "--ro-bind /bin/sh /bin/sh") {
		t.Fatalf("selected executable not granted at its resolved target: %v", args)
	}
	// The sandbox root is synthetic: unrelated host directories are not
	// bound anywhere in the argv.
	if strings.Contains(joined, "--ro-bind / /") || strings.Contains(joined, "--bind / /") {
		t.Fatalf("sandbox must not expose the host root: %v", args)
	}
}

func TestModelSandboxRefusesUnusableGrants(t *testing.T) {
	// A writable path that does not exist must fail the launch closed.
	sb := modelSandbox{dir: t.TempDir(), workDir: t.TempDir(), callDir: "/absent/spool"}
	if _, err := sb.argv([]string{"/bin/true"}); err == nil {
		t.Fatal("a missing writable grant must refuse the launch")
	}
	// A grant covering the home directory is refused by the shared
	// primitive, never silently accepted.
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home directory")
	}
	if _, err := (modelSandbox{dir: t.TempDir(), workDir: t.TempDir(), tempRoot: home}).argv([]string{"/bin/true"}); err == nil || !strings.Contains(err.Error(), "home") {
		t.Fatalf("a grant covering the home directory must be refused, got %v", err)
	}
}

func joinArgs(args []string) string {
	return strings.Join(args, " ")
}
