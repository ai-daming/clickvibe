//go:build linux

package team

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Issue #1017 Team acceptance: the default Linux boundary exposes only the
// work copy, the trusted #1015 grants and the system runtime; unrelated
// directories are unreadable and unwritable from direct paths, symlinks and
// child processes, while shell tools, Git, project checks, queue
// re-verification, read-only roles and failure recovery keep working.

func teamLinux1017Fixture(t *testing.T) (*team, string, string) {
	t.Helper()
	repo := initRepoIn(t, t.TempDir())
	base := headSHA(t, repo)
	tm := &team{
		repo: repo, dir: t.TempDir(), job: baseJob(repo), base: base,
		branch: "clickvibe/linux1017", session: "linux1017",
		sink: &memSink{repo: repo}, members: map[string]*member{},
		inbox: map[string][]msg{}, busy: map[string]bool{},
	}
	t.Cleanup(func() {
		tm.cleanup(context.Background())
		tm.releaseCacheLease()
	})
	return tm, repo, base
}

func TestTeamLinuxShellEntryGoNpmAndPrivateDenial(t *testing.T) {
	tm, _, base := teamLinux1017Fixture(t)
	ctx := t.Context()
	wt, err := tm.worktree(ctx, base, "worker")
	if err != nil {
		t.Fatalf("worktree: %v", err)
	}
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secret, []byte("team-private-sample\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(wt, "leak")); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf(`set -eu
test -f base.txt
printf ok > "$TMPDIR/tmp-probe"
if cat %q >/dev/null 2>&1; then echo secret-direct; exit 21; fi
if cat leak >/dev/null 2>&1; then echo secret-link; exit 22; fi
if sh -ec 'cat "$1"' sh %q >/dev/null 2>&1; then echo secret-child; exit 23; fi
if ls %q >/dev/null 2>&1; then echo private-listed; exit 24; fi
if touch %q 2>/dev/null; then echo private-written; exit 25; fi
echo shell-ok`, secret, secret, outside, filepath.Join(outside, "new"))
	if _, err := exec.LookPath("go"); err == nil {
		script += "\ntest \"$(go version)\" != ''"
	}
	if _, err := exec.LookPath("npm"); err == nil {
		script += "\ntest \"$(npm --version)\" != ''"
	}
	m := &member{id: "worker", role: "worker", wt: wt, argv: []string{"sh"}}
	tm.members[m.id] = m
	tm.models.ShellFallback = []string{"sh"}
	args, err := json.Marshal(map[string]string{"command": script})
	if err != nil {
		t.Fatal(err)
	}
	out, err := newSession(ctx, tm, m, false).invoke("cv_exec", args)
	if err != nil || !strings.Contains(out, "shell-ok") {
		t.Fatalf("cv_exec shell entry failed: out=%q err=%v", out, err)
	}
	if data, err := os.ReadFile(secret); err != nil || string(data) != "team-private-sample\n" {
		t.Fatalf("private sample changed: %q %v", data, err)
	}
}

func TestTeamLinuxProjectCheckEntryAndPrivateDenial(t *testing.T) {
	tm, _, base := teamLinux1017Fixture(t)
	ctx := t.Context()
	wt, err := tm.worktree(ctx, base, "worker")
	if err != nil {
		t.Fatalf("worktree: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wt, "project-change.txt"), []byte("candidate\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	stage2Git(t, wt, "add", "project-change.txt")
	stage2Git(t, wt, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "project change")
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secret, []byte("team-private-sample\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf(`set -eu
test -f project-change.txt
printf ok > "$CV_ARTIFACT_DIR/artifact-probe"
if cat %q >/dev/null 2>&1; then echo secret-direct; exit 21; fi
if sh -ec 'cat "$1"' sh %q >/dev/null 2>&1; then echo secret-child; exit 22; fi
if touch %q 2>/dev/null; then echo private-written; exit 23; fi
test "$(git rev-parse HEAD)" = %q
echo check-ok`, secret, secret, filepath.Join(outside, "new"), headSHA(t, wt))
	tm.job.Project.Checks = [][]string{
		{"git", "diff", "--check", "HEAD^", "HEAD"},
		{"sh", "-ec", script},
	}
	if err := tm.checks(ctx, wt, "review"); err != nil {
		t.Fatalf("project check entry failed: %v", err)
	}
	if data, err := os.ReadFile(secret); err != nil || string(data) != "team-private-sample\n" {
		t.Fatalf("private sample changed: %q %v", data, err)
	}
}

func TestTeamLinuxGitSharedCloneAndAlternatesNeverGrant(t *testing.T) {
	tm, repo, base := teamLinux1017Fixture(t)
	ctx := t.Context()
	wt, err := tm.worktree(ctx, base, "worker")
	if err != nil {
		t.Fatalf("worktree: %v", err)
	}
	if out, err := privateGit(ctx, wt, "", "log", "-1", "--format=%s"); err != nil || !strings.Contains(out, "base") {
		t.Fatalf("shared private clone log: out=%q err=%v", out, err)
	}
	// A repository-controlled alternates entry pointing at another
	// repository's objects must never become a read grant.
	secretRepo := initRepoIn(t, t.TempDir())
	if err := os.WriteFile(filepath.Join(secretRepo, "secret.txt"), []byte("SECRET_ALTERNATE_BLOB\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stage2Git(t, secretRepo, "add", "secret.txt")
	stage2Git(t, secretRepo, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "secret")
	secretCommit := headSHA(t, secretRepo)
	altPath := filepath.Join(wt, ".git", "objects", "info", "alternates")
	originalAlt, err := os.ReadFile(altPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(altPath, []byte(filepath.Join(secretRepo, ".git", "objects")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := privateGit(ctx, wt, "", "cat-file", "-p", secretCommit)
	if err == nil || strings.Contains(out, "SECRET_ALTERNATE_BLOB") {
		t.Fatalf("repository-controlled alternates granted secret object: out=%q err=%v", out, err)
	}
	// Restoring the trusted shared link keeps the clone functional, and a
	// worker commit imports into the trusted project repository.
	if err := os.WriteFile(altPath, originalAlt, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, "worker.txt"), []byte("worker change\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	commits, err := captureCommits(ctx, repo, wt, base, "worker")
	if err != nil || len(commits) != 1 {
		t.Fatalf("capture commits in shared clone: commits=%v err=%v", commits, err)
	}
	if _, err := runCmd(ctx, []string{"git", "-C", repo, "show", commits[0] + ":worker.txt"}, repo, ""); err != nil {
		t.Fatalf("imported commit missing: %v", err)
	}
}

func TestTeamLinuxReadOnlyRoleAndIsolationRecovery(t *testing.T) {
	tm, _, base := teamLinux1017Fixture(t)
	ctx := t.Context()
	workDir := filepath.Join(tm.dir, "readonly-work")
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "work.txt"), []byte("readable\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env, err := tm.memberEnv(&member{id: "reviewer"})
	if err != nil {
		t.Fatal(err)
	}
	scriptDir := t.TempDir()
	probe := filepath.Join(scriptDir, "readonly-probe")
	if err := os.WriteFile(probe, []byte(fmt.Sprintf(`#!/bin/sh
set -eu
cat %q >/dev/null
if printf bad > %q 2>/dev/null; then echo worktree-writable; exit 21; fi
printf ok > "$TMPDIR/tmp-ok"
echo ok
`, filepath.Join(workDir, "work.txt"), filepath.Join(workDir, "work.txt"))), 0o755); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, err := runModelIsolatedMode(ctx, []string{probe}, []string{probe}, workDir, "", env, nil, &out, nil, nil, nil, nil, true); err != nil {
		t.Fatalf("read-only role launch: %v (out=%q)", err, out.String())
	}
	if strings.TrimSpace(out.String()) != "ok" {
		t.Fatalf("read-only role output = %q", out.String())
	}

	// Failure path: missing isolation executable refuses before running the
	// command, names the component and re-check path, and recovery through
	// the same normal entry works.
	oldTool := fsboxToolPath
	defer func() { fsboxToolPath = oldTool }()
	fsboxToolPath = filepath.Join(t.TempDir(), "missing-bwrap")
	wt, err := tm.worktree(ctx, base, "check")
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(wt, "ran")
	tm.job.Project.Checks = [][]string{{"sh", "-c", "echo ran > ran"}}
	err = tm.checks(ctx, wt, "review")
	if err == nil {
		t.Fatal("missing isolation executable must refuse the check")
	}
	if !strings.Contains(err.Error(), "sandbox unavailable") || !strings.Contains(err.Error(), "bubblewrap") || !strings.Contains(err.Error(), "re-run") {
		t.Fatalf("failure diagnostic lacks component/recheck: %v", err)
	}
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatalf("check ran despite unavailable isolation: %v", statErr)
	}
	fsboxToolPath = oldTool
	if err := tm.checks(ctx, wt, "review"); err != nil {
		t.Fatalf("same entry did not recover after isolation restored: %v", err)
	}
	if _, statErr := os.Stat(marker); statErr != nil {
		t.Fatalf("recovered check did not run: %v", statErr)
	}
}

// A trusted PATH directory is updated in place by atomic build installs
// (build.sh writes <name>.new then renames). The transient staging entry
// must never make an unrelated launch fail if it disappears between grant
// discovery and bubblewrap startup.
func TestTeamLinuxTransientToolDirectoryUpdateDoesNotFailLaunch(t *testing.T) {
	requireFSBoxTool(t)
	base := t.TempDir()
	work := mustMkdir(t, filepath.Join(base, "work"))
	toolDir := mustMkdir(t, filepath.Join(base, "bin"))
	transient := filepath.Join(toolDir, "clickvibe-server.new")
	if err := os.WriteFile(transient, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := []string{"PATH=" + toolDir + ":/usr/bin:/bin"}
	boxed, _, _, err := sandboxArgvCommandReadOnly(t.Context(), []string{"/bin/sh", "-ec", "printf ok"}, work, nil, env, false)
	if err != nil {
		t.Fatalf("compose sandbox during tool directory update: %v", err)
	}
	// Simulate the install finishing after argv composition: the staging
	// path named by the grant no longer exists when bubblewrap starts.
	if err := os.Remove(transient); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(boxed[0], boxed[1:]...)
	cmd.Dir = work
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil || string(out) != "ok" {
		t.Fatalf("unrelated transient PATH entry failed launch: out=%q err=%v argv=%v", out, err, boxed)
	}
	// The selected executable itself still fails closed when it vanishes:
	// required grants are not turned into optional ones.
	missingSelected := filepath.Join(toolDir, "selected-gone")
	if err := os.WriteFile(missingSelected, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	selectedArgs, _, _, err := sandboxArgvCommandReadOnly(t.Context(), []string{missingSelected}, work, nil, env, false)
	if err != nil {
		t.Fatalf("compose selected tool launch: %v", err)
	}
	if err := os.Remove(missingSelected); err != nil {
		t.Fatal(err)
	}
	if err := exec.Command(selectedArgs[0], selectedArgs[1:]...).Run(); err == nil {
		t.Fatal("launch with vanished selected executable unexpectedly succeeded")
	}
}

func TestTeamLinuxTrustedProfileLinksOnly(t *testing.T) {
	hostState := sandboxBoundaryTempDir(t)
	auth := filepath.Join(hostState, "auth.json")
	if err := os.WriteFile(auth, []byte(`{"OPENAI_API_KEY":"fixture"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(hostState, "secret.txt")
	if err := os.WriteFile(secret, []byte("PRIVATE_PROFILE_ADJACENT\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", hostState)
	tm := &team{dir: t.TempDir(), sink: &memSink{}}
	t.Cleanup(tm.releaseCacheLease)
	env, err := tm.memberEnv(&member{id: "lead"})
	if err != nil {
		t.Fatal(err)
	}
	key, state, _, err := privateCLI(tm.dir, []string{"codex", "exec"})
	if err != nil {
		t.Fatal(err)
	}
	env = append(env, key+"="+state)
	if err := os.Symlink(secret, filepath.Join(state, "state-leak")); err != nil {
		t.Fatal(err)
	}
	workDir := filepath.Join(tm.dir, "work")
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		t.Fatal(err)
	}
	outPath := filepath.Join(envValue(env, "TMPDIR"), "probe-out")
	probe := filepath.Join(t.TempDir(), "profile-probe")
	script := fmt.Sprintf(`#!/bin/sh
set -eu
d="$1"
test -r "$d/auth.json"
if cat "$d/state-leak" >/dev/null 2>&1; then echo state-link-granted; exit 22; fi
if cat %q >/dev/null 2>&1; then echo adjacent-secret-granted; exit 23; fi
if touch %q 2>/dev/null; then echo adjacent-written; exit 24; fi
echo ok > %q
`, secret, filepath.Join(hostState, "adjacent-new"), outPath)
	if err := os.WriteFile(probe, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, err := runModelIsolatedMode(t.Context(), []string{probe, state}, []string{probe, state}, workDir, "", env, nil, &out, nil, nil, nil, nil, false); err != nil {
		t.Fatalf("profile probe launch: %v (out=%q)", err, out.String())
	}
	if data, err := os.ReadFile(outPath); err != nil || strings.TrimSpace(string(data)) != "ok" {
		t.Fatalf("profile probe output = %q err=%v", data, err)
	}
	if data, err := os.ReadFile(auth); err != nil || !strings.Contains(string(data), "fixture") {
		t.Fatalf("host profile source changed: %q %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(hostState, "adjacent-new")); !os.IsNotExist(err) {
		t.Fatalf("host profile directory accepted a write: %v", err)
	}
}

func TestTeamLinuxQueueVerifyRealSandboxDeniesPrivateSample(t *testing.T) {
	repo := initRepoIn(t, t.TempDir())
	candBase := headSHA(t, repo)
	newCandidateBranch(t, repo, "clickvibe/q1017")
	cand := commitFile(t, repo, "clickvibe/q1017", "cand.txt", "candidate\n", "candidate")
	main := commitFile(t, repo, "main", "par.txt", "parallel\n", "parallel")
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secret, []byte("QUEUE_PRIVATE\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	j := queueJob(t, repo, "clickvibe/q1017", cand, candBase, main)
	j.Project.Checks = [][]string{{"sh", "-ec", fmt.Sprintf(`test -f cand.txt
test -f par.txt
if cat %q >/dev/null 2>&1; then echo private-readable; exit 31; fi
if sh -ec 'cat "$1"' sh %q >/dev/null 2>&1; then echo private-child-readable; exit 32; fi
git rev-parse HEAD >/dev/null
echo ok`, secret, secret)}}
	res, err := QueueVerify(t.Context(), j, protocol.Models{}, t.TempDir(), &memSink{repo: repo})
	if err != nil || res.Status != "ready" {
		t.Fatalf("queue verify: %+v err=%v", res, err)
	}
	if strings.TrimSpace(res.Head) == "" || res.Head == cand {
		t.Fatalf("queue verify did not synthesize a candidate: %+v", res)
	}
}
