package runner

import (
	"context"
	"errors"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newManagedWorktrees(t *testing.T) *Worktrees {
	t.Helper()
	state, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	origin := newOriginRepo(t)
	return &Worktrees{
		StateDir: state, Root: filepath.Join(state, "worktrees"),
		resolveURL: func(config.Repo) string { return origin },
	}
}

func prepareManagedReview(t *testing.T, w *Worktrees, task Workspace) Workspace {
	t.Helper()
	review, err := w.PrepareReview(t.Context(), task, gitT(t, task.Dir, "rev-parse", "HEAD"))
	if err != nil {
		t.Fatal(err)
	}
	return review
}

func TestManagedPathsCanonicalStateAndFreshness(t *testing.T) {
	w := newManagedWorktrees(t)
	lead := mustPrepare(t, w, 31)
	t.Chdir(t.TempDir())
	if err := os.Symlink(w.StateDir, "state-link"); err != nil {
		t.Fatal(err)
	}
	cli := CLI{StateDir: "state-link"}
	alias := filepath.Join("state-link", "worktrees", "octo__demo", "worktrees", "issue-31")
	paths, dir, err := cli.prepareManagedPaths(t.Context(), alias)
	if err != nil {
		t.Fatal(err)
	}
	if dir != lead.Dir || paths.goCache != filepath.Join(w.StateDir, "cache", "go-build") ||
		paths.tempDir != filepath.Join(w.StateDir, "agent-tmp", "octo__demo", "issue-31", "task") {
		t.Fatalf("checkout or managed paths are noncanonical: %s, %+v", dir, paths)
	}
	issue := filepath.Dir(paths.tempDir)
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(issue, old, old); err != nil {
		t.Fatal(err)
	}
	reopened, _, err := cli.prepareManagedPaths(t.Context(), lead.Dir)
	if err != nil || reopened != paths {
		t.Fatalf("Lead resume paths %+v, error %v", reopened, err)
	}
	info, err := os.Stat(issue)
	if err != nil || !info.ModTime().After(old) {
		t.Fatalf("freshness was not updated: %v, %v", info, err)
	}
	w.StateDir = "state-link"
	if err := w.Cleanup(t.Context(), testRepo(""), 31); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(issue); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cleanup through relative state symlink: %v", err)
	}
}

func TestManagedPathsRejectInvalidCheckoutIdentity(t *testing.T) {
	w := newManagedWorktrees(t)
	base := filepath.Join(w.Root, "octo__demo", "worktrees")
	cli := CLI{StateDir: w.StateDir}
	for _, dir := range []string{
		"", t.TempDir(), filepath.Join(base, "issue-0"), filepath.Join(base, "issue-01"),
		filepath.Join(base, "issue-99999999999999999999999"), filepath.Join(base, "issue-4-sub-w"),
		filepath.Join(base, ".reviews", "issue-3-unmanaged"), filepath.Join(w.Root, "octo", "worktrees", "issue-4"),
		filepath.Join(w.Root, "octo_bad__demo", "worktrees", "issue-4"),
	} {
		if _, _, err := cli.prepareManagedPaths(t.Context(), dir); err == nil || !strings.Contains(err.Error(), "checkout identity") {
			t.Errorf("invalid checkout %q: %v", dir, err)
		}
	}
	outside := t.TempDir()
	if err := os.MkdirAll(base, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "issue-4")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if _, _, err := cli.prepareManagedPaths(t.Context(), link); err == nil || !strings.Contains(err.Error(), "reject symlink") {
		t.Fatalf("redirected checkout: %v", err)
	}
	if _, err := os.Stat(filepath.Join(w.StateDir, "agent-tmp")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invalid checkouts prepared temp state: %v", err)
	}
}

func TestManagedPathsRejectInvalidParents(t *testing.T) {
	for _, tc := range []struct {
		path string
		link bool
	}{
		{"cache", true}, {"cache/go-build", false}, {"agent-tmp", false},
		{"agent-tmp/octo__demo", true}, {"agent-tmp/octo__demo/issue-3", true},
		{"agent-tmp/octo__demo/issue-3", false}, {"agent-tmp/octo__demo/issue-3/task", true},
	} {
		t.Run(tc.path, func(t *testing.T) {
			w := newManagedWorktrees(t)
			lead := mustPrepare(t, w, 3)
			target := filepath.Join(w.StateDir, filepath.FromSlash(tc.path))
			if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
				t.Fatal(err)
			}
			outside := t.TempDir()
			var err error
			cause := "not a directory"
			if tc.link {
				err = os.Symlink(outside, target)
				cause = "too many levels of symbolic links"
			} else {
				err = os.WriteFile(target, nil, 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			_, _, err = (CLI{StateDir: w.StateDir}).prepareManagedPaths(t.Context(), lead.Dir)
			if err == nil || !strings.Contains(err.Error(), target) || !strings.Contains(err.Error(), cause) {
				t.Fatalf("expected contextual directory error, got %v", err)
			}
			entries, err := os.ReadDir(outside)
			if err != nil || len(entries) != 0 {
				t.Fatalf("wrote through symlink: %v, %v", entries, err)
			}
		})
	}
}

func TestManagedPathsMkdirFailureIsRedacted(t *testing.T) {
	state := filepath.Join(t.TempDir(), "ghp_dontdisclosethistoken\nstate")
	if err := os.Mkdir(state, 0700); err != nil {
		t.Fatal(err)
	}
	root, err := openManagedState(state, config.Proxy{})
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	_, err = openManagedDir(root, strings.Repeat("n", 256), true, config.Proxy{})
	if err == nil {
		t.Fatal("oversized mkdir unexpectedly succeeded")
	}
	got := err.Error()
	if !strings.Contains(got, "mkdir managed directory") || !strings.Contains(got, "file name too long") ||
		strings.ContainsAny(got, "\r\n") || strings.Contains(got, "dontdisclose") || len([]rune(got)) > 440 {
		t.Fatalf("unsafe or incomplete mkdir error: %q", got)
	}
}

func TestCleanupStaleIssueTempRechecksUnderLaunchLock(t *testing.T) {
	w := newManagedWorktrees(t)
	lead := mustPrepare(t, w, 17)
	cli := CLI{StateDir: w.StateDir}
	paths, _, err := cli.prepareManagedPaths(t.Context(), lead.Dir)
	if err != nil {
		t.Fatal(err)
	}
	issue := filepath.Dir(paths.tempDir)
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(issue, old, old); err != nil {
		t.Fatal(err)
	}

	cutoff := time.Now()
	removed, err := w.CleanupStaleIssueTemp(t.Context(), testRepo(""), 17, cutoff, func(context.Context) (bool, error) {
		return false, nil
	})
	if removed || err != nil {
		t.Fatalf("sweep removed an active issue: removed=%v err=%v", removed, err)
	}
	guardErr := errors.New("active state unavailable")
	removed, err = w.CleanupStaleIssueTemp(t.Context(), testRepo(""), 17, cutoff, func(context.Context) (bool, error) {
		return false, guardErr
	})
	if removed || !errors.Is(err, guardErr) {
		t.Fatalf("sweep lost lifecycle lookup failure: removed=%v err=%v", removed, err)
	}

	guarded := make(chan struct{})
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	sweepDone := make(chan error, 1)
	go func() {
		_, err := w.CleanupStaleIssueTemp(t.Context(), testRepo(""), 17, cutoff, func(context.Context) (bool, error) {
			close(guarded)
			<-release
			return true, nil
		})
		sweepDone <- err
	}()
	select {
	case <-guarded:
	case err := <-sweepDone:
		t.Fatalf("sweep did not enter the inactivity guard: %v", err)
	}
	launchCtx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
	defer cancel()
	if _, _, err := cli.prepareManagedPaths(launchCtx, lead.Dir); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("launch bypassed the sweep lock: %v", err)
	}
	close(release)
	if err := <-sweepDone; err != nil {
		t.Fatal(err)
	}
	if _, _, err := cli.prepareManagedPaths(t.Context(), lead.Dir); err != nil {
		t.Fatal(err)
	}
	var checked bool
	removed, err = w.CleanupStaleIssueTemp(t.Context(), testRepo(""), 17, cutoff, func(context.Context) (bool, error) {
		checked = true
		return true, nil
	})
	if removed || checked || err != nil {
		t.Fatalf("fresh scope reached the sweep guard: removed=%v checked=%v err=%v", removed, checked, err)
	}
}
