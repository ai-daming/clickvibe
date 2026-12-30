package team

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var privateGitFullSHA = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

func privateGitTestRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func privateGitTestRefs(t *testing.T, repo string) string {
	t.Helper()
	return privateGitTestRun(t, repo, "show-ref")
}

func TestPrivateGitWorktreeMetadataIsolationAndBranchVisibility(t *testing.T) {
	t.Parallel()
	repo := initRepoIn(t, t.TempDir())
	base := headSHA(t, repo)
	privateGitTestRun(t, repo, "config", "--local", "user.name", "Project User")
	privateGitTestRun(t, repo, "config", "--local", "user.email", "project@example.org")
	privateGitTestRun(t, repo, "branch", "clickvibe/task", base)
	privateGitTestRun(t, repo, "branch", "dev", base)
	privateGitTestRun(t, repo, "tag", "baseline", base)
	beforeRefs := privateGitTestRefs(t, repo)

	dir := t.TempDir()
	tm := &team{repo: repo, dir: dir, branch: "clickvibe/task", base: base, oldRef: base}
	if _, err := tm.worktree(t.Context(), strings.Repeat("0", 40), "w"); err == nil {
		t.Fatal("checkout of a missing commit unexpectedly succeeded")
	}
	entries, err := os.ReadDir(filepath.Join(dir, "wt"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("failed worktree creation left partial copy: %v", entries)
	}
	if after := privateGitTestRefs(t, repo); !strings.Contains(after, base+" refs/heads/main") {
		t.Fatalf("source repository damaged after failed creation:\n%s", after)
	}
	unrelated := filepath.Join(dir, "wt", "unrelated")
	if err := os.MkdirAll(unrelated, 0o700); err != nil {
		t.Fatal(err)
	}

	wt, err := tm.worktree(t.Context(), base, "lead")
	if err != nil {
		t.Fatal(err)
	}
	cleaned := false
	defer func() {
		if !cleaned {
			tm.cleanup(context.Background())
		}
	}()

	// The member checkout owns a full, independent .git directory instead of
	// being a linked worktree whose metadata lives in the project repository.
	gitInfo, err := os.Stat(filepath.Join(wt, ".git"))
	if err != nil || !gitInfo.IsDir() {
		t.Fatalf("private checkout lacks independent .git directory: %v %v", gitInfo, err)
	}
	if entries, err := os.ReadDir(filepath.Join(repo, ".git", "worktrees")); err == nil && len(entries) != 0 {
		t.Fatalf("source repository gained worktree metadata: %v", entries)
	}
	alternates, err := os.ReadFile(filepath.Join(wt, ".git", "objects", "info", "alternates"))
	if err != nil {
		t.Fatalf("private checkout does not share source objects read-only: %q %v", alternates, err)
	}
	// Git for Windows records alternates entries with forward slashes while
	// filepath.Join produces native separators, so compare line by line after
	// normalizing each full path.
	wantObjects := filepath.Clean(filepath.Join(repo, ".git", "objects"))
	wantInfo, err := os.Stat(wantObjects)
	if err != nil {
		t.Fatal(err)
	}
	sharesObjects := false
	for _, line := range strings.Split(string(alternates), "\n") {
		entry := filepath.Clean(filepath.FromSlash(strings.TrimSpace(line)))
		if entry == "" || entry != wantObjects {
			continue
		}
		entryInfo, err := os.Stat(entry)
		if err != nil {
			t.Fatalf("alternates entry %q does not resolve: %v", line, err)
		}
		if !os.SameFile(wantInfo, entryInfo) {
			t.Fatalf("alternates entry %q is not the source objects directory %s", line, wantObjects)
		}
		sharesObjects = true
		break
	}
	if !sharesObjects {
		t.Fatalf("private checkout does not share source objects read-only: %q, want %s", alternates, wantObjects)
	}
	if head, err := revParse(t.Context(), wt, "HEAD"); err != nil || head != base {
		t.Fatalf("detached checkout HEAD = %q, want %s (%v)", head, base, err)
	}
	if raw, err := os.ReadFile(filepath.Join(wt, ".git", "HEAD")); err != nil || strings.HasPrefix(strings.TrimSpace(string(raw)), "ref:") {
		t.Fatalf("HEAD is not detached: %q %v", raw, err)
	}
	for _, ref := range []string{"refs/heads/main", "refs/heads/dev", "refs/tags/baseline", "refs/heads/clickvibe/task"} {
		want, err := revParse(t.Context(), repo, ref)
		if err != nil || want == "" {
			t.Fatalf("source ref %s missing: %v", ref, err)
		}
		got, err := revParse(t.Context(), wt, ref)
		if err != nil || got != want {
			t.Fatalf("private ref %s = %q, want %s (%v)", ref, got, want, err)
		}
	}
	if got, err := runCmd(t.Context(), []string{"git", "-C", wt, "config", "--local", "--get", "user.name"}, wt, ""); err != nil || strings.TrimSpace(got) != "Project User" {
		t.Fatalf("private user.name = %q, %v", got, err)
	}
	if got, err := runCmd(t.Context(), []string{"git", "-C", wt, "config", "--local", "--get", "user.email"}, wt, ""); err != nil || strings.TrimSpace(got) != "project@example.org" {
		t.Fatalf("private user.email = %q, %v", got, err)
	}
	if after := privateGitTestRefs(t, repo); after != beforeRefs {
		t.Fatalf("worktree creation moved source refs:\nbefore:\n%s\nafter:\n%s", beforeRefs, after)
	}

	// A commit made inside the copy uses the retained identity and never
	// moves any source branch.
	if err := os.WriteFile(filepath.Join(wt, "local.txt"), []byte("local\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	privateGitTestRun(t, wt, "add", "local.txt")
	privateGitTestRun(t, wt, "-c", "commit.gpgsign=false", "commit", "-qm", "local experiment")
	if after := privateGitTestRefs(t, repo); after != beforeRefs {
		t.Fatalf("private commit moved source refs:\nbefore:\n%s\nafter:\n%s", beforeRefs, after)
	}

	tm.cleanup(context.Background())
	cleaned = true
	if _, err := os.Stat(wt); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cleanup left private checkout: %v", err)
	}
	if _, err := os.Stat(unrelated); err != nil {
		t.Fatalf("cleanup removed unrelated path: %v", err)
	}
	if after := privateGitTestRefs(t, repo); after != beforeRefs {
		t.Fatalf("cleanup moved source refs:\nbefore:\n%s\nafter:\n%s", beforeRefs, after)
	}
	if got, err := os.ReadFile(filepath.Join(repo, "base.txt")); err != nil || string(got) != "base\n" {
		t.Fatalf("source checkout changed: %q %v", got, err)
	}
}

func TestPrivateGitCaptureImportsWorkerCommitAndDirtyChanges(t *testing.T) {
	t.Parallel()
	repo := initRepoIn(t, t.TempDir())
	base := headSHA(t, repo)
	privateGitTestRun(t, repo, "branch", "clickvibe/task", base)
	beforeRefs := privateGitTestRefs(t, repo)
	dir := t.TempDir()
	tm := &team{repo: repo, dir: dir, branch: "clickvibe/task", base: base, oldRef: base}
	wt, err := tm.worktree(t.Context(), base, "w")
	if err != nil {
		t.Fatal(err)
	}
	defer tm.cleanup(context.Background())

	// The Worker already committed one local change before handing off.
	if err := os.WriteFile(filepath.Join(wt, "committed.txt"), []byte("committed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	privateGitTestRun(t, wt, "add", "committed.txt")
	privateGitTestRun(t, wt, "-c", "commit.gpgsign=false", "commit", "-qm", "worker local commit")
	workerCommit, err := revParse(t.Context(), wt, "HEAD")
	if err != nil || workerCommit == "" || workerCommit == base {
		t.Fatalf("worker commit = %q %v", workerCommit, err)
	}

	// Capture must ignore private hooks and signing.
	hooks := filepath.Join(wt, ".git", "hooks")
	if err := os.MkdirAll(hooks, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hooks, "pre-commit"), []byte("#!/bin/sh\nexit 9\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	privateGitTestRun(t, wt, "config", "--local", "core.hooksPath", hooks)
	privateGitTestRun(t, wt, "config", "--local", "commit.gpgsign", "true")
	privateGitTestRun(t, wt, "config", "--local", "gpg.program", "/bin/false")
	// Plus an uncommitted edit and an untracked file.
	if err := os.WriteFile(filepath.Join(wt, "base.txt"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, "untracked.txt"), []byte("untracked\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := privateGit(t.Context(), wt, "", "rev-parse", "--is-inside-work-tree"); err != nil {
		t.Fatalf("privateGit failed: %v", err)
	}
	commits, err := captureCommits(t.Context(), repo, wt, base, "w1")
	if err != nil {
		t.Fatal(err)
	}
	if len(commits) != 1 || !privateGitFullSHA.MatchString(commits[0]) {
		t.Fatalf("captured commits = %v, want one full hex SHA", commits)
	}
	head := commits[0]
	if head == base || head == workerCommit {
		t.Fatalf("capture did not create a new commit for dirty work: %s", head)
	}
	if got := privateGitTestRun(t, repo, "show", head+":committed.txt"); got != "committed" {
		t.Fatalf("worker local commit missing from import: %q", got)
	}
	if got := privateGitTestRun(t, repo, "show", head+":base.txt"); got != "dirty" {
		t.Fatalf("dirty change missing from import: %q", got)
	}
	if got := privateGitTestRun(t, repo, "show", head+":untracked.txt"); got != "untracked" {
		t.Fatalf("untracked change missing from import: %q", got)
	}
	if parent := privateGitTestRun(t, repo, "rev-parse", head+"^"); parent != workerCommit {
		t.Fatalf("captured parent = %s, want worker commit %s", parent, workerCommit)
	}
	if out, err := exec.Command("git", "-C", repo, "merge-base", "--is-ancestor", base, head).CombinedOutput(); err != nil {
		t.Fatalf("trusted ancestry check failed: %v %s", err, out)
	}
	if after := privateGitTestRefs(t, repo); after != beforeRefs {
		t.Fatalf("capture moved source refs:\nbefore:\n%s\nafter:\n%s", beforeRefs, after)
	}
	if status := privateGitTestRun(t, wt, "status", "--porcelain"); status != "" {
		t.Fatalf("private checkout still dirty after capture: %q", status)
	}
}

func TestPrivateGitCaptureIdentityWithoutGlobalConfig(t *testing.T) {
	repo := initRepo(t)
	base := headSHA(t, repo)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	wt := filepath.Join(t.TempDir(), "private-clone")
	privateGitTestRun(t, repo, "clone", "--shared", "--", repo, wt)
	recordTrustedClone(repo, wt)
	if err := os.WriteFile(filepath.Join(wt, "base.txt"), []byte("legacy\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	commits, err := captureCommits(t.Context(), repo, wt, base, "legacy")
	if err != nil || len(commits) != 1 || !privateGitFullSHA.MatchString(commits[0]) {
		t.Fatalf("capture on private clone = %v, %v", commits, err)
	}
}
