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

// newManagedWorktreesIn is a managed workspace set whose state directory is
// state, resolving every configured repository to one local origin.
func newManagedWorktreesIn(t *testing.T, state string) *Worktrees {
	t.Helper()
	origin := newOriginRepo(t)
	return &Worktrees{
		StateDir: state, Root: filepath.Join(state, "worktrees"),
		resolveURL: func(config.Repo) string { return origin },
	}
}

func newManagedWorktrees(t *testing.T) *Worktrees {
	t.Helper()
	state, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return newManagedWorktreesIn(t, state)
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

func TestManagedPathsWorkRootAlias(t *testing.T) {
	w := newManagedWorktrees(t)
	moved, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(moved, w.Root); err != nil {
		t.Fatal(err)
	}
	cli := CLI{StateDir: w.StateDir}
	if err := os.MkdirAll(filepath.Join(w.Root, "octo__demo", "worktrees"), 0700); err != nil {
		t.Fatal(err)
	}
	// Identity still applies beneath the resolved work root alias; only the
	// alias itself is resolved, never candidate checkout components.
	base := filepath.Join(moved, "octo__demo", "worktrees")
	for _, dir := range []string{
		filepath.Join(base, "issue-0"),
		filepath.Join(moved, "octo__demo", "repo.git"),
		filepath.Join(moved, "issue-7"),
		filepath.Join(moved, "octo__demo", "issue-7"),
		filepath.Join(moved, "octo_bad__demo", "worktrees", "issue-7"),
	} {
		if _, _, err := cli.prepareManagedPaths(t.Context(), dir); err == nil || !strings.Contains(err.Error(), "checkout identity") {
			t.Errorf("invalid alias checkout %q: %v", dir, err)
		}
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(base, "issue-8")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := cli.prepareManagedPaths(t.Context(), filepath.Join(base, "issue-8")); err == nil || !strings.Contains(err.Error(), "reject symlink") {
		t.Fatalf("redirected alias checkout: %v", err)
	}
	if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
		t.Fatalf("opened through the checkout symlink: %v, %v", entries, err)
	}
	if _, err := os.Stat(filepath.Join(w.StateDir, "agent-tmp")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invalid checkouts prepared temp state: %v", err)
	}
	// A real checkout that Prepare returned under the canonical work root
	// launches with storage confined to the canonical state directory.
	lead := mustPrepare(t, w, 7)
	if !within(moved, lead.Dir) {
		t.Fatalf("Prepare did not use the canonical Git work root: %s", lead.Dir)
	}
	paths, dir, err := cli.prepareManagedPaths(t.Context(), lead.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if dir != lead.Dir || paths.goCache != filepath.Join(w.StateDir, "cache", "go-build") ||
		paths.tempDir != filepath.Join(w.StateDir, "agent-tmp", "octo__demo", "issue-7", "task") {
		t.Fatalf("checkout or managed paths are noncanonical: %s, %+v", dir, paths)
	}
	if got := gitT(t, lead.Dir, "status", "--porcelain"); got != "" {
		t.Fatalf("managed temp changed Git status: %q", got)
	}
}

func TestManagedPathsAliasSpellingsShareTemp(t *testing.T) {
	w := newManagedWorktrees(t)
	moved, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(moved, w.Root); err != nil {
		t.Fatal(err)
	}
	lead := mustPrepare(t, w, 7)
	t.Chdir(t.TempDir())
	if err := os.Symlink(w.StateDir, "state-link"); err != nil {
		t.Fatal(err)
	}
	cli := CLI{StateDir: "state-link"}
	spellings := []string{
		lead.Dir,
		filepath.Join("state-link", "worktrees", "octo__demo", "worktrees", "issue-7"),
		filepath.Join(w.StateDir, "worktrees", "octo__demo", "worktrees", "issue-7"),
	}
	var want managedPaths
	for i, dir := range spellings {
		paths, checked, err := cli.prepareManagedPaths(t.Context(), dir)
		if err != nil {
			t.Fatalf("spelling %d %q: %v", i, dir, err)
		}
		if checked != lead.Dir {
			t.Fatalf("spelling %d identified %q, want %q", i, checked, lead.Dir)
		}
		if i == 0 {
			want = paths
			if want.tempDir != filepath.Join(w.StateDir, "agent-tmp", "octo__demo", "issue-7", "task") {
				t.Fatalf("temp left the canonical state directory: %+v", want)
			}
			continue
		}
		if paths != want {
			t.Fatalf("spelling %d %q moved managed paths: %+v, want %+v", i, dir, paths, want)
		}
	}
}

func TestManagedPathsMissingReviewUnderAlias(t *testing.T) {
	w := newManagedWorktrees(t)
	moved, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(moved, w.Root); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(moved, "octo__demo", "worktrees", ".reviews"), 0700); err != nil {
		t.Fatal(err)
	}
	review := filepath.Join(moved, "octo__demo", "worktrees", ".reviews", "issue-9-123")
	state, err := openManagedState(w.StateDir, config.Proxy{})
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	checkout, dir, err := identifyManagedCheckout(state, w.StateDir, review)
	if err != nil {
		t.Fatalf("valid missing review did not identify: %v", err)
	}
	if checkout.repoKey != "octo__demo" || checkout.issue != "issue-9" || checkout.temp != "issue-9-123" || dir != review {
		t.Fatalf("unexpected missing review identity: %+v at %s", checkout, dir)
	}
	if _, _, err := (CLI{StateDir: w.StateDir}).prepareManagedPaths(t.Context(), review); err == nil ||
		!strings.Contains(err.Error(), "open agent checkout") || !strings.Contains(err.Error(), "file does not exist") {
		t.Fatalf("missing review was not rejected: %v", err)
	}
	for _, stored := range []string{"agent-tmp", "cache"} {
		if _, err := os.Stat(filepath.Join(w.StateDir, stored)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("rejected review prepared %s storage: %v", stored, err)
		}
	}
}

func TestManagedPathsWorkRootResolutionFailures(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause string
		link  bool
	}{
		{"dangling alias", "no such file or directory", true},
		{"alias link loop", "too many links", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newManagedWorktrees(t)
			if tc.link {
				if err := os.Symlink(filepath.Join(t.TempDir(), "gone"), w.Root); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.Symlink(w.Root, w.Root); err != nil {
					t.Fatal(err)
				}
			}
			cli := CLI{StateDir: w.StateDir}
			alias := filepath.Join(w.Root, "octo__demo", "worktrees", "issue-7")
			if _, _, err := cli.prepareManagedPaths(t.Context(), alias); err == nil ||
				!strings.Contains(err.Error(), "resolve managed worktrees root") ||
				!strings.Contains(err.Error(), tc.cause) {
				t.Fatalf("expected resolved alias failure, got %v", err)
			}
			for _, stored := range []string{"agent-tmp", "cache"} {
				if _, err := os.Stat(filepath.Join(w.StateDir, stored)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("failed resolution prepared %s storage: %v", stored, err)
				}
			}
		})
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
			// The diagnostic names the offending directory — whole, or by
			// its head and leaf once it exceeds the target budget — and
			// keeps the cause that follows it.
			if err == nil || !namesBoundedTarget(err.Error(), target) || !strings.Contains(err.Error(), cause) {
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

// namesBoundedTarget reports whether a diagnostic names target the way an
// operator needs: a target inside the budget is spelled out whole, and a
// longer one keeps its head and its leaf. It does not call the bounding
// function, so the assertions that use it cannot follow that function into a
// regression.
func namesBoundedTarget(diagnostic, target string) bool {
	runes := []rune(target)
	if len(runes) <= 120 {
		return strings.Contains(diagnostic, target)
	}
	return strings.Contains(diagnostic, string(runes[:40])) &&
		strings.Contains(diagnostic, string(runes[len(runes)-20:]))
}

// TestManagedPathErrorKeepsCausePastLongTargets pins the failure path the
// hold reason and sweep reports share: the absolute managed temp target
// fills a whole summary budget at production path lengths, so the middle is
// elided — the state root head and the issue leaf stay visible — while the
// cause that follows keeps its share of the line.
func TestManagedPathErrorKeepsCausePastLongTargets(t *testing.T) {
	leaf := "issue-431-1738014756"
	root := "/var/lib/clickvibe/state"
	shortTarget := filepath.Join(root, "agent-tmp", "octo__demo", "issue-12")
	if got := boundDiagnosticTarget(shortTarget); got != shortTarget {
		t.Fatalf("short target changed: %q", got)
	}
	longTarget := filepath.Join(root, strings.Repeat("segment", 30), "agent-tmp", "octo__demo", "issue-431", leaf)
	bounded := boundDiagnosticTarget(longTarget)
	if len([]rune(bounded)) > diagnosticTargetBudget {
		t.Fatalf("bounded target has %d runes, over the %d budget", len([]rune(bounded)), diagnosticTargetBudget)
	}
	if !strings.HasPrefix(bounded, root) || !strings.HasSuffix(bounded, leaf) {
		t.Fatalf("bounded target lost its head or issue leaf: %q", bounded)
	}
	err := managedPathError(config.Proxy{}, "inspect managed agent temp", longTarget,
		&os.PathError{Op: "remove", Path: "ignored", Err: errors.New("not a directory")})
	msg := err.Error()
	if want := "runner: inspect managed agent temp " + bounded + ": not a directory"; msg != want {
		t.Fatalf("diagnostic = %q, want %q", msg, want)
	}
	if strings.ContainsAny(msg, "\r\n") {
		t.Fatalf("diagnostic kept raw line breaks: %q", msg)
	}
	// A credential inside the target is redacted whole before anything is
	// elided, whatever the path's length.
	embedded := filepath.Join(root, "ghp_dontdisclosethistoken000000", strings.Repeat("segment", 30), leaf)
	msg = managedPathError(config.Proxy{}, "inspect managed agent temp", embedded,
		&os.PathError{Op: "remove", Path: "ignored", Err: errors.New("not a directory")}).Error()
	if strings.Contains(msg, "dontdisclose") {
		t.Fatalf("diagnostic kept a credential: %q", msg)
	}
	if !strings.HasSuffix(msg, ": not a directory") {
		t.Fatalf("diagnostic lost its cause: %q", msg)
	}
}
