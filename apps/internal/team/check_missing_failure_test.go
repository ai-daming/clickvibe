package team

// Regression (issue #1025 wave 2 readback): the checks phase must keep its
// historical failure line — check description, observed commit, location —
// for a typed pre-start missing-tool error, and the typed fact must ride
// alongside without changing that text. The queue producer consumes the
// typed fact; every text-reading caller keeps the exact former line.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/execprep"
)

func TestCheckMissingErrorKeepsFailureLineWithDescriptionLocationAndCommit(t *testing.T) {
	clearToolchainTestEnv(t)
	_ = hermeticHostPath(t)
	pinNodeRequirement(t)
	base := t.TempDir()
	tk, wt := wave2Team(base)
	tk.job.Project.Checks = [][]string{{"node", "--version"}}
	if err := os.MkdirAll(tk.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// A real worktree so the failure line carries the actually observed
	// commit, exactly as it always has.
	if err := os.MkdirAll(wt, 0o700); err != nil {
		t.Fatal(err)
	}
	gitOut2(t, wt, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(wt, "f.txt"), []byte("f\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitOut2(t, wt, "add", "f.txt")
	gitOut2(t, wt, "commit", "-q", "-m", "base")
	observed := gitOut2(t, wt, "rev-parse", "HEAD")
	tk.models.TimeoutSeconds = 30
	defer tk.releaseCacheLease()

	// No managed cache is configured: the exact-pinned entry provably has
	// no satisfying toolchain, so the check fails before anything starts.
	err := tk.checksWith(fixtureSnapshotGit(t, wt), t.Context(), wt, "review")
	if err == nil {
		t.Fatal("an unsatisfiable pinned entry must fail the checks phase")
	}
	cm, ok := errorsAsCheckMissing(err)
	if !ok {
		t.Fatalf("the failure must keep the typed pre-start fact, got %T: %v", err, err)
	}
	if cm.index != 0 || cm.missing.Stage != execprep.StageCache {
		t.Fatalf("typed fact not bound to the exact check: index=%d stage=%s", cm.index, cm.missing.Stage)
	}
	// The text is the phase's historical failure line: description, the
	// observed commit and the location, then the typed error's own line.
	desc := fmt.Sprintf("check %d (%s) at ", 0, checkCommand([]string{"node", "--version"}))
	if !strings.HasPrefix(cm.Error(), desc) {
		t.Fatalf("failure line lost the check description: %q", cm.Error())
	}
	if !strings.Contains(cm.Error(), observed+" in ") || !strings.Contains(cm.Error(), " failed: ") {
		t.Fatalf("failure line lost the observed commit %s: %q", observed, cm.Error())
	}
	var missing *execprep.MissingError
	if !errors.As(err, &missing) || missing != cm.missing {
		t.Fatalf("unwrap must still reach the typed missing error: %v", err)
	}
}

// fixtureSnapshotGit runs the real version reads in test-owned directories.
// The evidence tests can exercise Git and the readback without requiring a
// nested sandbox. Any other launch is a test failure.
func fixtureSnapshotGit(t *testing.T, dirs ...string) isolatedCommand {
	t.Helper()
	readHead := append(append([]string{"git"}, privateGitOverrides...), "rev-parse", "HEAD")
	readStatus := append(append([]string{"git"}, privateGitOverrides...), "status", "--porcelain")
	return func(ctx context.Context, argv []string, dir string, _ []string, env []string, _ bool) (*exec.Cmd, func() error, error) {
		t.Helper()
		if !slices.Contains(dirs, dir) || !(slices.Equal(argv, readHead) || slices.Equal(argv, readStatus)) {
			t.Fatalf("unexpected snapshot launch: %v in %s", argv, dir)
		}
		cmd := newCommand(ctx, argv, dir, env)
		cmd.Env = env
		return cmd, func() error { return nil }, nil
	}
}
