package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

func ageDir(t *testing.T, dir string, age time.Duration) {
	t.Helper()
	old := time.Now().Add(-age)
	if err := os.Chtimes(dir, old, old); err != nil {
		t.Fatal(err)
	}
}

func oldTime(age time.Duration) time.Time { return time.Now().Add(-age) }

func oldClaim(t *testing.T, runtime string, name string, age time.Duration) string {
	t.Helper()
	dir := filepath.Join(runtime, name)
	if err := os.MkdirAll(filepath.Join(dir, "wt"), 0o700); err != nil {
		t.Fatal(err)
	}
	// The lock is created and released: a dead claim's spool lock is free.
	lock, err := Lock(filepath.Join(dir, "spool.lock"))
	if err != nil {
		t.Fatal(err)
	}
	lock.Close()
	ageDir(t, dir, age)
	if err := os.Chtimes(filepath.Join(dir, "spool.lock"), oldTime(age), oldTime(age)); err != nil {
		t.Fatal(err)
	}
	return dir
}

// failNotes keeps only the notes that report a failure (everything except
// the success records), so tests assert degradation without coupling to
// success wording.
func failNotes(notes []string) []string {
	var out []string
	for _, n := range notes {
		if !strings.HasPrefix(n, "reclaimed") && !strings.HasPrefix(n, "terminated") {
			out = append(out, n)
		}
	}
	return out
}

// TestSweepReclaimsOnlyDeadClaims: a claim directory whose spool lock is
// free and whose last write is past the grace bound is reclaimed. A held
// spool lock — the life sign of a live team, kept across hot upgrades —
// protects its workspace whatever its age, a fresh directory waits for its
// grace bound, and files, non-claim directories and foreign directory
// names are never touched.
func TestSweepReclaimsOnlyDeadClaims(t *testing.T) {
	runtime := t.TempDir()
	c := Config{Runtime: runtime, SweepAfterSeconds: 3600}
	dead := oldClaim(t, runtime, strings.Repeat("ab", 24), 2*time.Hour)
	live := filepath.Join(runtime, "live-claim")
	if err := os.MkdirAll(live, 0o700); err != nil {
		t.Fatal(err)
	}
	held, err := Lock(filepath.Join(live, "spool.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	ageDir(t, live, 2*time.Hour)
	fresh := oldClaim(t, runtime, "fresh-claim", 0)
	if _, err := Lock(filepath.Join(live, "spool.lock")); err == nil {
		t.Fatal("lock unexpectedly free")
	} else if !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatal(err)
	}
	for _, name := range []string{"runner.lock", "abc.team", "teams.log"} {
		if err := os.WriteFile(filepath.Join(runtime, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Foreign directories: a name that is not this system's claim format is
	// never swept, whatever it carries.
	foreign := filepath.Join(runtime, "unrelated")
	if err := os.MkdirAll(filepath.Join(foreign, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(foreign, "spool.lock"), 0o700); err != nil {
		t.Fatal(err)
	}
	notHex := filepath.Join(runtime, strings.Repeat("zz", 24))
	if err := os.MkdirAll(filepath.Join(notHex, "spool.lock"), 0o700); err != nil {
		t.Fatal(err)
	}
	ageDir(t, foreign, 2*time.Hour)
	ageDir(t, notHex, 2*time.Hour)
	var notes []string
	sweepRuntime(c, time.Now(), func(msg string) { notes = append(notes, msg) })
	if _, err := os.Stat(dead); !os.IsNotExist(err) {
		t.Fatalf("dead claim must be reclaimed: %v", err)
	}
	if _, err := os.Stat(live); err != nil {
		t.Fatalf("a team holding its spool lock must never be swept: %v", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("a directory inside the grace bound must never be swept: %v", err)
	}
	for _, name := range []string{"runner.lock", "abc.team", "teams.log", "unrelated", strings.Repeat("zz", 24)} {
		if _, err := os.Stat(filepath.Join(runtime, name)); err != nil {
			t.Fatalf("%s must be untouched: %v", name, err)
		}
	}
	if got := failNotes(notes); len(got) != 0 {
		t.Fatalf("clean sweep must report no failures: %v", got)
	}
	// The reclamation itself is queryable, without disclosing the claim.
	joined := strings.Join(notes, "\n")
	if !strings.Contains(joined, "reclaimed claim#") {
		t.Fatalf("a successful reclamation must be queryable: %v", notes)
	}
	if strings.Contains(joined, strings.Repeat("ab", 24)) {
		t.Fatalf("the claim itself is a credential and must never be logged: %v", notes)
	}
}

// startStrayGroup starts a real process group the way a member session
// does, records it the way the Team does, and returns the command for the
// test to wait on.
func startStrayGroup(t *testing.T, dir string, started string) *exec.Cmd {
	t.Helper()
	cmd := storageStrayCommand(t)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	marker := started
	if marker == "" {
		got, err := p.ProcessStart(cmd.Process.Pid)
		if err != nil {
			t.Fatal(err)
		}
		marker = got
	}
	path := filepath.Join(dir, p.SessionsFile)
	if err := os.WriteFile(path, []byte(p.FormatSessionRecord(cmd.Process.Pid, marker)), 0o600); err != nil {
		t.Fatal(err)
	}
	return cmd
}

// TestSweepSparesReusedPid: a record whose start marker no longer matches
// the live process is skipped — a reused pid is never mistaken for the
// stray session — while the directory itself is still reclaimed.
func TestSweepSparesReusedPid(t *testing.T) {
	runtime := t.TempDir()
	c := Config{Runtime: runtime, SweepAfterSeconds: 3600}
	dir := oldClaim(t, runtime, strings.Repeat("ef", 24), 2*time.Hour)
	cmd := startStrayGroup(t, dir, "Mon Jan  1 00:00:00 1990")
	ageDir(t, dir, 2*time.Hour)
	waiting := make(chan error, 1)
	go func() { waiting <- cmd.Wait() }()
	var notes []string
	sweepRuntime(c, time.Now(), func(msg string) { notes = append(notes, msg) })
	if got := failNotes(notes); len(got) != 0 {
		t.Fatalf("a spared pid is not a failure: %v", got)
	}
	select {
	case err := <-waiting:
		t.Fatalf("a mismatching start marker must spare the live process, got %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	stopStorageProcess(cmd)
	_, _ = cmd.Process.Wait()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("the claim itself is still reclaimed: %v", err)
	}
}

// TestSweepKeepsDirWithUnreadableSessionLog: when the session log cannot be
// read or is not a regular file, the stray processes cannot be checked, so
// the directory is kept and the failure is reported instead of silently
// deleting possible strays.
func TestSweepKeepsDirWithUnreadableSessionLog(t *testing.T) {
	for name, corrupt := range map[string]func(t *testing.T, dir string){
		"directory": func(t *testing.T, dir string) {
			if err := os.MkdirAll(filepath.Join(dir, p.SessionsFile), 0o700); err != nil {
				t.Fatal(err)
			}
		},
		"symlink": func(t *testing.T, dir string) {
			outside := filepath.Join(t.TempDir(), "outside")
			if err := os.WriteFile(outside, []byte(p.FormatSessionRecord(999999, "x")), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := storageTestLink(t, outside, filepath.Join(dir, p.SessionsFile)); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			runtime := t.TempDir()
			c := Config{Runtime: runtime, SweepAfterSeconds: 3600}
			dir := oldClaim(t, runtime, strings.Repeat("12", 24), 2*time.Hour)
			corrupt(t, dir)
			ageDir(t, dir, 2*time.Hour)
			var notes []string
			sweepRuntime(c, time.Now(), func(msg string) { notes = append(notes, msg) })
			if _, err := os.Stat(dir); err != nil {
				t.Fatalf("an unreadable session log must keep the directory: %v", err)
			}
			if got := failNotes(notes); len(got) != 1 || !strings.Contains(got[0], "keeping the directory") {
				t.Fatalf("the degradation must be reported once: %v", got)
			}
			if !strings.Contains(strings.Join(notes, "\n"), "claim#") || strings.Contains(strings.Join(notes, "\n"), strings.Repeat("12", 24)) {
				t.Fatalf("notes must use the redacted claim label: %v", notes)
			}
		})
	}
}

// TestSweepKeepsDirWhenKillFails: a recorded stray group that cannot be
// terminated keeps the directory — nothing may keep running inside a
// directory about to disappear.
func TestSweepKeepsDirWhenKillFails(t *testing.T) {
	runtime := t.TempDir()
	c := Config{Runtime: runtime, SweepAfterSeconds: 3600}
	dir := oldClaim(t, runtime, strings.Repeat("34", 24), 2*time.Hour)
	cmd := startStrayGroup(t, dir, "") // a real, live group whose marker matches
	ageDir(t, dir, 2*time.Hour)
	// The recorded group is alive and verified; the injected kill fails for
	// every group.
	var notes []string
	old := killGroup
	killGroup = func(pgid int) error { return syscall.EPERM }
	sweepRuntime(c, time.Now(), func(msg string) { notes = append(notes, msg) })
	killGroup = old
	// The injected kill never touched the real process; stop it here.
	stopStorageProcess(cmd)
	_, _ = cmd.Process.Wait()
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("a failed termination must keep the directory: %v", err)
	}
	got := failNotes(notes)
	if len(got) != 1 || !strings.Contains(got[0], "terminate stray session group") {
		t.Fatalf("the failed termination must be reported once: %v", got)
	}
}

// TestSweepKeepsUnarchivedPendingEvents: spooled pending-*.json events
// outlive their team — a restart or an upload failure leaves them behind
// and the drain archives them — so the sweep never deletes them, and once
// they are archived the directory becomes reclaimable again. The directory
// is aged before each sweep, so the first pass is gated on the pending
// check alone and really proves the pending events keep it.
func TestSweepKeepsUnarchivedPendingEvents(t *testing.T) {
	runtime := t.TempDir()
	c := Config{Runtime: runtime, SweepAfterSeconds: 3600}
	dir := oldClaim(t, runtime, strings.Repeat("56", 24), 2*time.Hour)
	pending := filepath.Join(dir, "pending-00000000000000000001.json")
	if err := os.WriteFile(pending, []byte(`{"id":"n1","kind":"talk"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ageDir(t, dir, 2*time.Hour)
	var notes []string
	sweepRuntime(c, time.Now(), func(msg string) { notes = append(notes, msg) })
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("unarchived pending events must keep the directory: %v", err)
	}
	if got := failNotes(notes); len(got) != 0 {
		t.Fatalf("keeping a directory for the drain is not a failure: %v", got)
	}
	// The drain archives the event (removes the pending file); the next
	// sweep reclaims the directory.
	if err := os.Remove(pending); err != nil {
		t.Fatal(err)
	}
	// Writing the pending file refreshed the directory's mtime; age it
	// again so the second sweep is gated on the pending check alone.
	ageDir(t, dir, 2*time.Hour)
	notes = nil
	sweepRuntime(c, time.Now(), func(msg string) { notes = append(notes, msg) })
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("once archived, the claim is reclaimed: %v (notes %v) (journal exists %v)", err, notes, func() bool { _, e := os.Stat(filepath.Join(dir, p.JournalRoot)); return e == nil }())
	}
	if !strings.Contains(strings.Join(notes, "\n"), "reclaimed") {
		t.Fatalf("the reclamation must be queryable: %v", notes)
	}
}

// TestSweepKeepsDirWithMalformedSessionLog: a torn or corrupted record line
// means a stray group may exist that cannot be checked, so the directory is
// kept and the corruption reported instead of silently treating every
// unparsable group as exited.
func TestSweepKeepsDirWithMalformedSessionLog(t *testing.T) {
	runtime := t.TempDir()
	c := Config{Runtime: runtime, SweepAfterSeconds: 3600}
	claim := strings.Repeat("5b", 24)
	dir := oldClaim(t, runtime, claim, 2*time.Hour)
	cmd := startStrayGroup(t, dir, "")
	defer func() {
		stopStorageProcess(cmd)
		_, _ = cmd.Process.Wait()
	}()
	f, err := os.OpenFile(filepath.Join(dir, p.SessionsFile), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("garbage\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	ageDir(t, dir, 2*time.Hour)
	var notes []string
	sweepRuntime(c, time.Now(), func(msg string) { notes = append(notes, msg) })
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("a malformed session log must keep the directory: %v", err)
	}
	got := failNotes(notes)
	if len(got) != 1 || !strings.Contains(got[0], "keeping the directory") {
		t.Fatalf("the corruption must be reported once: %v", got)
	}
	joined := strings.Join(notes, "\n")
	if !strings.Contains(joined, "claim#") || strings.Contains(joined, claim) {
		t.Fatalf("notes must use the redacted claim label: %v", notes)
	}
}

// TestSweepDoesNotBlockServeClaim: a sweep stuck on a hard cleanup runs
// beside the claim loop, never in front of it — the loop goes on claiming
// and running jobs while the reclamation finishes.
func TestSweepDoesNotBlockServeClaim(t *testing.T) {
	runtime := t.TempDir()
	c := Config{Runtime: runtime, SweepAfterSeconds: 3600}
	dir := oldClaim(t, runtime, strings.Repeat("5d", 24), 2*time.Hour)
	cmd := startStrayGroup(t, dir, "")
	defer func() {
		stopStorageProcess(cmd)
		_, _ = cmd.Process.Wait()
	}()
	blocked := make(chan struct{})
	release := make(chan struct{})
	var blockOnce, relOnce sync.Once
	old := killGroup
	t.Cleanup(func() { killGroup = old })
	killGroup = func(pgid int) error {
		blockOnce.Do(func() { close(blocked) })
		<-release
		return syscall.EPERM
	}
	doRelease := func() { relOnce.Do(func() { close(release) }) }
	defer doRelease()
	// The sessions write refreshed the directory's mtime; age it before the
	// sweep so the pass is gated on the stray-session check alone.
	ageDir(t, dir, 2*time.Hour)
	// Drive one sweep by hand and wait until it is stuck terminating the
	// recorded stray group.
	go sweepRuntime(c, time.Now(), func(string) {})
	select {
	case <-blocked:
	case <-time.After(5 * time.Second):
		t.Fatal("the sweep never reached the stray session")
	}
	j := p.Job{Claim: "queued", Project: p.Project{Name: "p", Path: t.TempDir()}, Issue: p.Issue{ID: "one"}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/exec/claim" {
			_ = json.NewEncoder(w).Encode(j)
			return
		}
		w.Write([]byte("{}"))
	}))
	defer srv.Close()
	cfg := Config{Server: srv.URL, Runtime: runtime, Capacity: 1, PollSeconds: 1, SweepAfterSeconds: 3600,
		Models: p.Models{Lead: []string{"x"}, Worker: []string{"x"}, Reviewer: []string{"x"}}}
	claimed := make(chan string, 1)
	run := func(_ context.Context, job p.Job, _ p.Models, _ string, _ p.Sink, _ ...team.RunOption) (p.Result, error) {
		claimed <- job.Claim
		return p.Result{Status: "needs_input", Summary: "halt"}, nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	serveErr := make(chan error, 1)
	go func() { serveErr <- Serve(ctx, cfg, "key", "", true, run) }()
	select {
	case got := <-claimed:
		if got != j.Claim {
			t.Fatalf("the queued job must be claimed, got %q", got)
		}
		// The claim arrived while release was still pending, so the sweep was
		// still stuck terminating the stray: the reclamation ran beside the
		// claim loop, never in front of it. A synchronous sweep would hold
		// the loop on the same kill until release and the claim would never
		// arrive in time.
	case err := <-serveErr:
		t.Fatalf("Serve ended without claiming while the sweep was stuck: %v", err)
	case <-time.After(8 * time.Second):
		t.Fatal("the claim loop blocked on the stuck sweep")
	}
	doRelease()
	if err := <-serveErr; err != nil {
		t.Fatal(err)
	}
}

// TestSweepSparesSymlinkedSpoolLock: a spool lock that is not a regular
// file is not this system's state; the directory is left untouched and the
// degradation is reported.
func TestSweepSparesSymlinkedSpoolLock(t *testing.T) {
	runtime := t.TempDir()
	c := Config{Runtime: runtime, SweepAfterSeconds: 3600}
	dir := filepath.Join(runtime, strings.Repeat("78", 24))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "real.lock")
	if err := os.WriteFile(outside, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := storageTestLink(t, outside, filepath.Join(dir, "spool.lock")); err != nil {
		t.Fatal(err)
	}
	ageDir(t, dir, 2*time.Hour)
	var notes []string
	sweepRuntime(c, time.Now(), func(msg string) { notes = append(notes, msg) })
	if _, err := os.Lstat(filepath.Join(dir, "spool.lock")); err != nil {
		t.Fatalf("a symlinked spool lock must never be touched: %v", err)
	}
	got := failNotes(notes)
	if len(got) != 1 || !strings.Contains(got[0], "not a regular file") {
		t.Fatalf("the degradation must be reported once: %v", got)
	}
}

// TestValidClaimNameMatchesDrainFormat: the sweep's claim format is exactly
// the drain's — 48 hex characters, nothing else.
func TestValidClaimNameMatchesDrainFormat(t *testing.T) {
	if !validClaimName(strings.Repeat("ab", 24)) {
		t.Fatal("a 48-hex claim must validate")
	}
	for _, bad := range []string{"", strings.Repeat("ab", 23), strings.Repeat("zz", 24), strings.Repeat("ab", 25)} {
		if validClaimName(bad) {
			t.Fatalf("%q must not validate as a claim", bad)
		}
	}
}

// TestSweepNoteRedactsClaimNameInAnyPathSpelling: an error may carry the
// claim directory under another equivalent prefix — macOS reports /var
// paths as /private/var across the symlink — so replacing the exact claim
// path alone would leak the claim name. The claim name itself is replaced
// too, so no spelling of the credential survives.
func TestSweepNoteRedactsClaimNameInAnyPathSpelling(t *testing.T) {
	claim := strings.Repeat("cd", 24)
	dir := filepath.Join(t.TempDir(), "private", "var", claim)
	label := claimLabel(claim)
	note := sweepNote(dir, label, "reclaim failed: %v",
		fmt.Errorf("open %s: permission denied", filepath.Join("/var", claim, p.SessionsFile)))
	if strings.Contains(note, claim) {
		t.Fatalf("the claim name must never appear in a note, whatever prefix the error used: %s", note)
	}
	if !strings.Contains(note, label) || !strings.Contains(note, "permission denied") {
		t.Fatalf("the note must keep the label and the bounded cause: %s", note)
	}
	if strings.ContainsAny(note, "\r\n") {
		t.Fatalf("the note must stay on one line: %s", note)
	}
}

// TestValidateSweepAfterSeconds: a negative grace bound is rejected at load.
func TestValidateSweepAfterSeconds(t *testing.T) {
	c := Config{Server: "http://127.0.0.1:8787", Runtime: t.TempDir(),
		Models:            p.Models{Lead: []string{"l"}, Worker: []string{"w"}, Reviewer: []string{"r"}},
		SweepAfterSeconds: -1}
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "sweep_after_seconds") {
		t.Fatalf("negative sweep_after_seconds must be rejected: %v", err)
	}
	c.SweepAfterSeconds = 0
	if err := c.Validate(); err != nil {
		t.Fatalf("unset sweep_after_seconds keeps the safe default: %v", err)
	}
}

func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	// Stdout only: on a managed host the shim /usr/bin/git can emit xcrun
	// cache warnings on stderr even when it succeeds, which must never enter
	// a consumed SHA or path. Failures keep stderr in the cause.
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %v: %s (%v)\nstderr: %s", args, out, err, stderr.Bytes())
	}
	return string(out)
}

func initGitRepo(t *testing.T, root string) string {
	t.Helper()
	repo := filepath.Join(root, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "f.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "add", ".")
	gitRun(t, repo, "commit", "-qm", "base")
	return repo
}

func headSHAOf(t *testing.T, repo string) string {
	t.Helper()
	return strings.TrimSpace(gitRun(t, repo, "rev-parse", "HEAD"))
}

func registeredWorktrees(t *testing.T, repo string) []string {
	t.Helper()
	var names []string
	for _, line := range strings.Split(gitRun(t, repo, "worktree", "list", "--porcelain"), "\n") {
		if path, ok := strings.CutPrefix(line, "worktree "); ok && strings.Contains(path, "/integrate-") {
			names = append(names, path)
		}
	}
	return names
}

// TestSweepReleasesIntegrateWorktreeRegistration: a team that crashed mid
// integration leaves an integrate scratch worktree in its claim directory,
// registered in the project repo's .git/worktrees. The sweep removes the
// registration together with the directory — never a repo-wide prune — so
// no residue points at a deleted path.
func TestSweepReleasesIntegrateWorktreeRegistration(t *testing.T) {
	runtime := t.TempDir()
	repo := initGitRepo(t, t.TempDir())
	c := Config{Runtime: runtime, SweepAfterSeconds: 3600}
	dir := oldClaim(t, runtime, strings.Repeat("9a", 24), 2*time.Hour)
	head := strings.TrimSpace(gitRun(t, repo, "rev-parse", "HEAD"))
	gitRun(t, repo, "worktree", "add", "--detach", filepath.Join(dir, "integrate-abc"), head)
	if got := registeredWorktrees(t, repo); len(got) != 1 {
		t.Fatalf("the fixture must hold one registered integrate worktree: %v", got)
	}
	ageDir(t, dir, 2*time.Hour)
	var notes []string
	sweepRuntime(c, time.Now(), func(msg string) { notes = append(notes, msg) })
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("the claim must be reclaimed: %v", err)
	}
	if got := registeredWorktrees(t, repo); len(got) != 0 {
		t.Fatalf("no integrate registration may survive the sweep: %v", got)
	}
	if got := failNotes(notes); len(got) != 0 {
		t.Fatalf("clean release must stay silent: %v", got)
	}
}

// TestSweepKeepsDirOnUnverifiableWorktree: an integrate directory whose
// registration cannot be confirmed — a .git file pointing elsewhere, a
// missing .git file from a crash between registration and checkout, or a
// git that cannot remove the worktree (a locked worktree refuses even a
// forced removal) — keeps the whole claim directory and reports the
// degradation instead of leaving residue or deleting blindly. The reports
// carry the redacted claim label, never the claim itself.
func TestSweepKeepsDirOnUnverifiableWorktree(t *testing.T) {
	for name, corrupt := range map[string]func(t *testing.T, repo, dir string){
		"foreign-registration": func(t *testing.T, repo, dir string) {
			wt := filepath.Join(dir, "integrate-foreign")
			gitRun(t, repo, "worktree", "add", "--detach", wt, headSHAOf(t, repo))
			if err := os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: /nowhere/worktrees/xyz\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"missing-git-file": func(t *testing.T, repo, dir string) {
			wt := filepath.Join(dir, "integrate-missing")
			gitRun(t, repo, "worktree", "add", "--detach", wt, headSHAOf(t, repo))
			if err := os.Remove(filepath.Join(wt, ".git")); err != nil {
				t.Fatal(err)
			}
		},
		"removal-refused": func(t *testing.T, repo, dir string) {
			wt := filepath.Join(dir, "integrate-refused")
			gitRun(t, repo, "worktree", "add", "--detach", wt, headSHAOf(t, repo))
			gitRun(t, repo, "worktree", "lock", wt)
		},
	} {
		t.Run(name, func(t *testing.T) {
			runtime := t.TempDir()
			repo := initGitRepo(t, t.TempDir())
			c := Config{Runtime: runtime, SweepAfterSeconds: 3600}
			claim := strings.Repeat("bc", 24)
			claim = fmt.Sprintf("%02d", len(name)) + claim[2:]
			dir := oldClaim(t, runtime, claim, 2*time.Hour)
			corrupt(t, repo, dir)
			ageDir(t, dir, 2*time.Hour)
			var notes []string
			sweepRuntime(c, time.Now(), func(msg string) { notes = append(notes, msg) })
			if _, err := os.Stat(dir); err != nil {
				t.Fatalf("an unverifiable worktree must keep the directory: %v", err)
			}
			got := failNotes(notes)
			if len(got) != 1 || !strings.Contains(got[0], "keeping the directory") {
				t.Fatalf("the degradation must be reported once: %v", got)
			}
			// The claim itself is a credential: every report names the claim
			// by its redacted label only, however deep the failing path sat.
			joined := strings.Join(notes, "\n")
			if !strings.Contains(joined, "claim#") || strings.Contains(joined, claim) {
				t.Fatalf("notes must use the redacted claim label: %v", notes)
			}
		})
	}
}

// TestSweepReleasesHeavyExecutionDirsWhilePendingKeepsClaim: a dead claim
// with a retryable pending event must release its heavy execution-only
// scratch (tmp/, wt/, home/, cli-*) immediately — after the orphan reap and
// the scene preservation — while the pending evidence itself stays for the
// drain, and the final reclamation follows once the event is archived.
func TestSweepReleasesHeavyExecutionDirsWhilePendingKeepsClaim(t *testing.T) {
	runtime := t.TempDir()
	c := Config{Runtime: runtime, SweepAfterSeconds: 3600}
	dir := oldClaim(t, runtime, strings.Repeat("61", 24), 2*time.Hour)
	pending := filepath.Join(dir, "pending-00000000000000000009.json")
	if err := os.WriteFile(pending, []byte(`{"id":"n9","kind":"talk"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	heavy := []string{"tmp/lead/cache", "wt/repo/.git", "home/lead/.claude", "cli-abc123/state"}
	for _, sub := range heavy {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// Evidence that must never be released with the scratch: a salvage
	// artifact under the journal root and the session record file.
	journal := filepath.Join(dir, p.JournalRoot, "launch-1")
	if err := os.MkdirAll(journal, 0o700); err != nil {
		t.Fatal(err)
	}
	salvage := filepath.Join(journal, "scene.diff")
	if err := os.WriteFile(salvage, []byte("unarchived scene"), 0o600); err != nil {
		t.Fatal(err)
	}
	ageDir(t, dir, 2*time.Hour)
	var notes []string
	sweepRuntime(c, time.Now(), func(msg string) { notes = append(notes, msg) })

	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("unarchived pending evidence must keep the claim directory: %v", err)
	}
	if _, err := os.Stat(pending); err != nil {
		t.Fatalf("the pending event must stay for the drain: %v", err)
	}
	if _, err := os.Stat(salvage); err != nil {
		t.Fatalf("journal evidence must stay for the handoff: %v", err)
	}
	for _, sub := range heavy {
		if _, err := os.Stat(filepath.Join(dir, sub)); !os.IsNotExist(err) {
			t.Fatalf("heavy execution dir %s must be released with pending present: %v", sub, err)
		}
	}
	for _, n := range notes {
		if strings.Contains(n, "release ") {
			t.Fatalf("releasing the scratch is not a failure: %v", notes)
		}
	}

	// The drain archives the events — the original one and the recovery
	// events the handoff spooled for the preserved scene — and the
	// confirmed journal handoff removes its spool; the next sweep reclaims
	// the rest.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, de := range entries {
		if pendingEntry(de.Name()) {
			if err := os.RemoveAll(filepath.Join(dir, de.Name())); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := os.RemoveAll(filepath.Join(dir, p.JournalRoot)); err != nil {
		t.Fatal(err)
	}
	ageDir(t, dir, 2*time.Hour)
	notes = nil
	sweepRuntime(c, time.Now(), func(msg string) { notes = append(notes, msg) })
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("once archived, the claim is reclaimed: %v (notes %v) (journal exists %v)", err, notes, func() bool { _, e := os.Stat(filepath.Join(dir, p.JournalRoot)); return e == nil }())
	}
}

// TestSweepBestEffortPartialChildRemoval: one undeletable child must not
// block the removal of the other children or of another dead claim — the
// failing claim keeps its spool lock for the next sweep, and the failure is
// reported as one bounded redacted line.
func TestSweepBestEffortPartialChildRemoval(t *testing.T) {
	runtime := t.TempDir()
	c := Config{Runtime: runtime, SweepAfterSeconds: 3600}
	dir := oldClaim(t, runtime, strings.Repeat("62", 24), 2*time.Hour)
	removable := filepath.Join(dir, "wt")
	if err := os.MkdirAll(removable, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(removable, "f"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "unremovable"), []byte("keep failing"), 0o600); err != nil {
		t.Fatal(err)
	}
	healthy := oldClaim(t, runtime, strings.Repeat("63", 24), 2*time.Hour)
	live := oldClaim(t, runtime, strings.Repeat("64", 24), 2*time.Hour)
	held, err := Lock(filepath.Join(live, "spool.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	ageDir(t, dir, 2*time.Hour)
	var notes []string
	var calls atomic.Int32
	sweepRuntimeWith(c, time.Now(), func(msg string) { notes = append(notes, msg) }, func(path string) error {
		if strings.HasSuffix(path, "unremovable") {
			calls.Add(1)
			return os.ErrPermission
		}
		return os.RemoveAll(path)
	})
	if calls.Load() == 0 {
		t.Fatal("the injected removal failure was never exercised")
	}
	if _, err := os.Stat(removable); !os.IsNotExist(err) {
		t.Fatalf("the removable child must be released despite the failing one: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "spool.lock")); err != nil {
		t.Fatalf("a failed child removal must keep the spool lock for the next sweep: %v", err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("a failed child removal must keep the directory: %v", err)
	}
	if _, err := os.Stat(healthy); !os.IsNotExist(err) {
		t.Fatalf("one failing claim must not block another dead claim's reclamation: %v", err)
	}
	if _, err := os.Stat(live); err != nil {
		t.Fatalf("a live claim holding its spool lock must stay untouched: %v", err)
	}
	got := failNotes(notes)
	if len(got) != 1 {
		t.Fatalf("want exactly one bounded failure note, got %v", got)
	}
	claim := strings.Repeat("62", 24)
	if strings.Contains(got[0], dir) || strings.Contains(got[0], claim) || !strings.Contains(got[0], "claim#") {
		t.Fatalf("failure note must be redacted to the claim label: %s", got[0])
	}
	if strings.ContainsAny(got[0], "\r\n") || len([]rune(got[0])) > 400 || !strings.Contains(got[0], "permission denied") {
		t.Fatalf("failure note must stay one bounded line with its cause: %q", got[0])
	}
}

// TestSweepPendingScratchReleaseIsBestEffort: while pending evidence keeps
// the claim, one scratch entry that cannot be removed is reported bounded and
// redacted, and the other scratch entries are still released.
func TestSweepPendingScratchReleaseIsBestEffort(t *testing.T) {
	runtime := t.TempDir()
	c := Config{Runtime: runtime, SweepAfterSeconds: 3600}
	dir := oldClaim(t, runtime, strings.Repeat("65", 24), 2*time.Hour)
	pending := filepath.Join(dir, "pending-00000000000000000001.json")
	if err := os.WriteFile(pending, []byte(`{"id":"n1","kind":"talk"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{"tmp/lead/cache", "home/lead/.claude"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	ageDir(t, dir, 2*time.Hour)
	var notes []string
	sweepRuntimeWith(c, time.Now(), func(msg string) { notes = append(notes, msg) }, func(path string) error {
		if filepath.Base(path) == "tmp" {
			return &os.PathError{Op: "remove", Path: path, Err: os.ErrPermission}
		}
		return os.RemoveAll(path)
	})
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("pending evidence must keep the claim: %v", err)
	}
	if _, err := os.Stat(pending); err != nil {
		t.Fatalf("pending evidence must stay: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "home")); !os.IsNotExist(err) {
		t.Fatalf("the other scratch entry must still be released: %v", err)
	}
	got := failNotes(notes)
	if len(got) != 1 {
		t.Fatalf("want exactly one bounded failure note, got %v", got)
	}
	claim := strings.Repeat("65", 24)
	if strings.Contains(got[0], dir) || strings.Contains(got[0], claim) || !strings.Contains(got[0], "claim#") || !strings.Contains(got[0], "release tmp") {
		t.Fatalf("failure note must be redacted and name the scratch entry: %s", got[0])
	}
	if strings.ContainsAny(got[0], "\r\n") || len([]rune(got[0])) > 400 {
		t.Fatalf("failure note must stay one bounded line: %q", got[0])
	}
}

// TestSweepJournalHandoffBesidePendingKeepsNativeSource: a dead claim can
// hold retryable pending events and a stale open journal spool at the same
// time. The sweep must drive the handoff even with pending present — the
// salvage harvests the native session source the spool records before the
// scratch release could take it — and a cli-* generation an unarchived
// spool still names stays until its meta no longer does.
func TestSweepJournalHandoffBesidePendingKeepsNativeSource(t *testing.T) {
	runtime := t.TempDir()
	dir := oldClaim(t, runtime, strings.Repeat("71", 24), 2*time.Hour)
	pending := filepath.Join(dir, "pending-00000000000000000011.json")
	if err := os.WriteFile(pending, []byte(`{"id":"n11","kind":"talk"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// The private CLI state generation and the native session file inside
	// it: the only copy of the evidence until the harvest spools it.
	cliDir := filepath.Join(dir, "cli-deadbeef", "state")
	nativeRel := filepath.Join("sessions", "2026", "rollout-pending.jsonl")
	nativeSrc := filepath.Join(cliDir, nativeRel)
	if err := os.MkdirAll(filepath.Dir(nativeSrc), 0o700); err != nil {
		t.Fatal(err)
	}
	source := []byte("native session facts of the killed launch")
	if err := os.WriteFile(nativeSrc, source, 0o600); err != nil {
		t.Fatal(err)
	}
	// The stale open spool: killed before its record completed, its meta
	// still naming the private CLI state directory.
	spool := filepath.Join(dir, p.JournalRoot, "launch-x")
	if err := os.MkdirAll(filepath.Join(spool, "bodies"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(spool, p.JournalOpenName), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	meta := map[string]string{
		"member":        "lead",
		"role":          "worker",
		"cli":           "codex",
		"native_source": cliDir,
		"instance":      "inst-1",
	}
	b, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(spool, p.JournalMetaName), b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(spool, "bodies", "input.txt"), []byte("prompt"), 0o600); err != nil {
		t.Fatal(err)
	}
	heavy := []string{"tmp/lead/cache", "wt/repo/.git", "home/lead/.claude"}
	for _, sub := range heavy {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	ageDir(t, dir, 2*time.Hour)
	before := pendings(t, dir)

	// The archive refuses every upload: the handoff fails after the
	// harvest, exactly the failed-handoff boundary. The native bytes must
	// already be captured inside the spool, the spool must stay, and —
	// its meta rewritten into the archive form without native_source —
	// the cli-* generation is safe to release while tmp/, wt/ and home/
	// release regardless. The pending evidence stays for the drain.
	var notes []string
	sweepRuntime(Config{Runtime: runtime, SweepAfterSeconds: 3600,
		journalPublisher: func(context.Context, p.Event, io.Reader, string) (string, error) {
			return "", syscall.EIO
		}}, time.Now(), func(n string) { notes = append(notes, n) })

	if _, err := os.Stat(filepath.Join(spool, p.JournalArchivedName)); !os.IsNotExist(err) {
		t.Fatalf("a refused handoff must not write the archived marker: %v", err)
	}
	if !spoolHoldsBytes(t, spool, source) {
		t.Fatal("the failed handoff must still have captured the native session source into the spool")
	}
	var scrubbed map[string]any
	if err := json.Unmarshal(mustRead(t, filepath.Join(spool, p.JournalMetaName)), &scrubbed); err != nil {
		t.Fatal(err)
	}
	if _, ok := scrubbed["native_source"]; ok {
		t.Fatalf("the harvested spool's meta must drop the private source path: %v", scrubbed)
	}
	if _, err := os.Stat(pending); err != nil {
		t.Fatalf("the original pending event must stay for the drain: %v", err)
	}
	if after := pendings(t, dir); after <= before {
		t.Fatalf("the handoff's recovery events must be spooled into the pending store: %d -> %d", before, after)
	}
	for _, sub := range append(heavy, filepath.Join("cli-deadbeef", "state")) {
		if _, err := os.Stat(filepath.Join(dir, sub)); !os.IsNotExist(err) {
			t.Fatalf("captured evidence releases the scratch %s: %v", sub, err)
		}
	}

	// A spool the salvage cannot attribute — no recorded identity — stays
	// with its meta intact, so the cli-* generation it names is evidence
	// and stays for a later handoff attempt.
	spool2 := filepath.Join(dir, p.JournalRoot, "launch-y")
	if err := os.MkdirAll(spool2, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(spool2, p.JournalOpenName), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(spool2, p.JournalMetaName), []byte(`{"cli":"codex","native_source":"`+cliDir+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// Recreate the scratch the first round released, so the keep is
	// observable against the second spool.
	if err := os.MkdirAll(filepath.Dir(nativeSrc), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nativeSrc, source, 0o600); err != nil {
		t.Fatal(err)
	}
	ageDir(t, dir, 2*time.Hour)
	notes = nil
	sweepRuntime(Config{Runtime: runtime, SweepAfterSeconds: 3600,
		journalPublisher: func(context.Context, p.Event, io.Reader, string) (string, error) {
			return "", syscall.EIO
		}}, time.Now(), func(n string) { notes = append(notes, n) })
	if _, err := os.Stat(nativeSrc); err != nil {
		t.Fatalf("an unattributed spool keeps the cli generation it names for the retry: %v", err)
	}
	if _, err := os.Stat(spool2); err != nil {
		t.Fatalf("the unattributed spool must stay: %v", err)
	}
	kept := false
	for _, n := range notes {
		if strings.Contains(n, "kept cli scratch") {
			kept = true
		}
	}
	if !kept {
		t.Fatalf("the kept native scratch must be queryable: %v", notes)
	}
}

// TestSweepUnreadableJournalKeepsNativeScratch: when the journal listing
// cannot be read the sweep cannot prove any spool's native source is no
// longer needed, so with pending events present the claim stays for the
// drain, the cli scratch stays, and the round reports the failure.
func TestSweepUnreadableJournalKeepsNativeScratch(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads through permission bits")
	}
	runtime := t.TempDir()
	c := Config{Runtime: runtime, SweepAfterSeconds: 3600}
	dir := oldClaim(t, runtime, strings.Repeat("72", 24), 2*time.Hour)
	if err := os.WriteFile(filepath.Join(dir, "pending-00000000000000000012.json"), []byte(`{"id":"n12","kind":"talk"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	journal := filepath.Join(dir, p.JournalRoot)
	if err := os.MkdirAll(journal, 0o700); err != nil {
		t.Fatal(err)
	}
	cliDir := filepath.Join(dir, "cli-unreadable", "state")
	if err := os.MkdirAll(cliDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(journal, 0o000); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(journal, 0o700)
	ageDir(t, dir, 2*time.Hour)
	var notes []string
	sweepRuntime(c, time.Now(), func(n string) { notes = append(notes, n) })

	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("pending evidence must keep the claim: %v", err)
	}
	if _, err := os.Stat(cliDir); err != nil {
		t.Fatalf("an unverifiable journal keeps the cli scratch: %v", err)
	}
	got := failNotes(notes)
	if len(got) == 0 || !strings.Contains(strings.Join(got, "\n"), "journal") {
		t.Fatalf("the unreadable journal must be reported: %v", notes)
	}
}

// TestSweepFailedHarvestKeepsCliScratchThenRecoveryReleases: a dead claim's
// stale spool names a private CLI state generation whose native session
// files are one readable and one unreadable — a partial real I/O failure,
// not a genuine gap. The salvage must keep the spool with its recorded
// native_source, so the sweep keeps only the cli-* generation the meta
// names while releasing unrelated cli-* scratch and tmp/, wt/ and home/.
// After the read failure clears, the next sweep's recovery captures both
// original files byte-exact, ends the spool, releases the cli generation,
// and — with the pending evidence drained — fully reclaims the claim.
func TestSweepFailedHarvestKeepsCliScratchThenRecoveryReleases(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads through permission bits")
	}
	runtime := t.TempDir()
	dir := oldClaim(t, runtime, strings.Repeat("74", 24), 2*time.Hour)
	pending := filepath.Join(dir, "pending-00000000000000000013.json")
	if err := os.WriteFile(pending, []byte(`{"id":"n13","kind":"talk"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cliDir := filepath.Join(dir, "cli-fail", "state")
	otherCli := filepath.Join(dir, "cli-other", "state")
	for _, sub := range []string{otherCli, filepath.Join(dir, "tmp/lead/cache"), filepath.Join(dir, "wt/repo/.git"), filepath.Join(dir, "home/lead/.claude")} {
		if err := os.MkdirAll(sub, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sub, "scratch"), []byte("scratch"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	readableRel := filepath.Join("sessions", "2026", "rollout-ok.jsonl")
	blockedRel := filepath.Join("sessions", "2026", "rollout-fail.jsonl")
	readableSrc := filepath.Join(cliDir, readableRel)
	nativeSrc := filepath.Join(cliDir, blockedRel)
	readableBody := []byte("{\"type\":\"ok\",\"seq\":1}\n")
	source := []byte("{\"type\":\"blocked\",\"seq\":2}\n")
	for _, f := range []struct {
		path string
		body []byte
	}{{readableSrc, readableBody}, {nativeSrc, source}} {
		if err := os.MkdirAll(filepath.Dir(f.path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f.path, f.body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	spool := filepath.Join(dir, p.JournalRoot, "launch-fail")
	if err := os.MkdirAll(filepath.Join(spool, "bodies"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(spool, p.JournalOpenName), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	meta := map[string]string{
		"member":        "lead",
		"role":          "worker",
		"cli":           "codex",
		"native_source": cliDir,
		"instance":      "inst-fail",
	}
	b, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(spool, p.JournalMetaName), b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(spool, "bodies", "input.txt"), []byte("prompt"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The real partial I/O failure: one allowlisted native file is readable
	// and the other is unreadable.
	if err := os.Chmod(nativeSrc, 0o000); err != nil {
		t.Fatal(err)
	}
	ageDir(t, dir, 2*time.Hour)
	okPublisher := func(context.Context, p.Event, io.Reader, string) (string, error) { return "", nil }
	var notes []string
	sweepRuntime(Config{Runtime: runtime, SweepAfterSeconds: 3600, journalPublisher: okPublisher}, time.Now(), func(n string) { notes = append(notes, n) })

	// The partial failure keeps the evidence source: the spool stays open
	// with its recorded native_source, the named cli generation stays, and
	// every unrelated cli-* generation plus heavy execution scratch releases.
	if _, err := os.Stat(filepath.Join(spool, p.JournalArchivedName)); !os.IsNotExist(err) {
		t.Fatalf("a partial capture failure must not end the spool: %v", err)
	}
	var kept map[string]any
	if err := json.Unmarshal(mustRead(t, filepath.Join(spool, p.JournalMetaName)), &kept); err != nil {
		t.Fatal(err)
	}
	if kept["native_source"] != cliDir {
		t.Fatalf("a failed capture keeps the recorded source for the retry: %v", kept["native_source"])
	}
	if _, err := os.Stat(nativeSrc); err != nil {
		t.Fatalf("the original native source must survive a failed capture: %v", err)
	}
	if got := mustRead(t, readableSrc); string(got) != string(readableBody) {
		t.Fatalf("the readable original must survive untouched: %q", got)
	}
	if _, err := os.Stat(cliDir); err != nil {
		t.Fatalf("a failed capture keeps the cli generation it may yet harvest: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "cli-other")); !os.IsNotExist(err) {
		t.Fatalf("the metadata names exactly one generation; the unrelated cli-* releases: %v", err)
	}
	for _, sub := range []string{"tmp", "wt", "home"} {
		if _, err := os.Stat(filepath.Join(dir, sub)); !os.IsNotExist(err) {
			t.Fatalf("proven scratch releases even on a failed capture: %s: %v", sub, err)
		}
	}
	if _, err := os.Stat(pending); err != nil {
		t.Fatalf("the pending evidence stays for the drain: %v", err)
	}

	// Both original files — the one that was readable all along and the one
	// whose read failure cleared — travel byte-exact into the pending
	// upload queue through the real spoolArtifact publisher: the recovery
	// hands the same bytes to the store the drain will upload.
	if err := os.Remove(pending); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(nativeSrc, 0o600); err != nil {
		t.Fatal(err)
	}
	ageDir(t, dir, 2*time.Hour)
	notes = nil
	sweepRuntime(Config{Runtime: runtime, SweepAfterSeconds: 3600}, time.Now(), func(n string) { notes = append(notes, n) })
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("the recovery's own events keep the claim for the drain: %v", err)
	}
	if _, err := os.Stat(cliDir); !os.IsNotExist(err) {
		t.Fatalf("a recovered capture releases the cli generation: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, p.JournalRoot, "launch-fail")); !os.IsNotExist(err) {
		t.Fatalf("the ended spool is removed with its capture complete: %v", err)
	}
	if after := pendings(t, dir); after < 2 {
		t.Fatalf("the recovery's summary and original events are spooled for the drain: %d", after)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var recovered [][]byte
	for _, e := range entries {
		if !pendingEntry(e.Name()) || !strings.HasSuffix(e.Name(), pendingArtifactSuffix) {
			continue
		}
		var ev p.Event
		if err := load(filepath.Join(dir, e.Name(), "event.json"), &ev); err != nil {
			t.Fatal(err)
		}
		if ev.Kind != p.OriginalKind {
			continue
		}
		recovered = append(recovered, mustRead(t, filepath.Join(dir, e.Name(), "content")))
	}
	seen := map[string]bool{}
	for _, body := range recovered {
		seen[string(body)] = true
	}
	if !seen[string(readableBody)] || !seen[string(source)] {
		t.Fatalf("both original byte contents must be recovered byte-exact: got %q", recovered)
	}
	if _, err := os.Stat(readableSrc); !os.IsNotExist(err) {
		t.Fatalf("the recovered cli generation is released after capture: %v", err)
	}
	// The drain succeeded: its pending entries are gone, and the next sweep
	// fully reclaims the claim directory.
	for _, e := range entries {
		if pendingEntry(e.Name()) {
			if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
				t.Fatal(err)
			}
		}
	}
	ageDir(t, dir, 2*time.Hour)
	notes = nil
	sweepRuntime(Config{Runtime: runtime, SweepAfterSeconds: 3600, journalPublisher: okPublisher}, time.Now(), func(n string) { notes = append(notes, n) })
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		entries, _ := os.ReadDir(dir)
		names := []string{}
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("a drained recovered capture must release the claim directory: %v; left: %v; notes: %v", err, names, notes)
	}
}

// TestJournalNativeSourcesKeptUnknownMetadataSafety: only proven absence
// releases the cli scratch, and only the positively identified generation.
// A corrupt (unparseable) or unreadable spool meta, or a source whose
// existence cannot be proven, is unknown — never treated as absent, and it
// keeps every cli-* as plausible scratch. A meta that positively names one
// existing generation keeps exactly that entry and releases the unrelated
// ones.
func TestJournalNativeSourcesKeptUnknownMetadataSafety(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads through permission bits")
	}
	build := func(t *testing.T) (dir, cliDir string) {
		t.Helper()
		dir = t.TempDir()
		cliDir = filepath.Join(dir, "cli-gen")
		if err := os.MkdirAll(filepath.Join(dir, p.JournalRoot, "launch-u"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(cliDir, 0o700); err != nil {
			t.Fatal(err)
		}
		return dir, cliDir
	}
	writeMeta := func(t *testing.T, dir, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, p.JournalRoot, "launch-u", p.JournalMetaName), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("present source is kept", func(t *testing.T) {
		dir, cliDir := build(t)
		writeMeta(t, dir, `{"cli":"codex","native_source":"`+cliDir+`"}`)
		kept, keepAll := journalNativeSourcesKept(dir)
		if keepAll || !kept["cli-gen"] {
			t.Fatalf("a present source is evidence and stays: kept=%v keepAll=%v", kept, keepAll)
		}
	})
	t.Run("proven absent source releases", func(t *testing.T) {
		dir, _ := build(t)
		writeMeta(t, dir, `{"cli":"codex","native_source":"`+filepath.Join(t.TempDir(), "gone")+`"}`)
		kept, keepAll := journalNativeSourcesKept(dir)
		if keepAll || len(kept) != 0 {
			t.Fatalf("a proven absent source is a genuine gap and releases: kept=%v keepAll=%v", kept, keepAll)
		}
	})
	t.Run("missing meta releases", func(t *testing.T) {
		dir, _ := build(t)
		kept, keepAll := journalNativeSourcesKept(dir)
		if keepAll || len(kept) != 0 {
			t.Fatalf("no recorded identity names no source: kept=%v keepAll=%v", kept, keepAll)
		}
	})
	t.Run("no journal root releases", func(t *testing.T) {
		kept, keepAll := journalNativeSourcesKept(t.TempDir())
		if keepAll || len(kept) != 0 {
			t.Fatalf("no journal at all releases: kept=%v keepAll=%v", kept, keepAll)
		}
	})
	t.Run("corrupt meta keeps every generation", func(t *testing.T) {
		dir, _ := build(t)
		writeMeta(t, dir, `{"cli":`) // unknown metadata: it may name any generation
		kept, keepAll := journalNativeSourcesKept(dir)
		if !keepAll {
			t.Fatalf("unknown metadata keeps the scratch it may name: kept=%v keepAll=%v", kept, keepAll)
		}
	})
	t.Run("unreadable meta keeps every generation", func(t *testing.T) {
		dir, cliDir := build(t)
		writeMeta(t, dir, `{"cli":"codex","native_source":"`+cliDir+`"}`)
		if err := os.Chmod(filepath.Join(dir, p.JournalRoot, "launch-u"), 0o000); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(filepath.Join(dir, p.JournalRoot, "launch-u"), 0o700)
		if _, keepAll := journalNativeSourcesKept(dir); !keepAll {
			t.Fatal("an unreadable meta is unknown, not absent")
		}
	})
	t.Run("unreadable source keeps its identified generation", func(t *testing.T) {
		dir, cliDir := build(t)
		writeMeta(t, dir, `{"cli":"codex","native_source":"`+cliDir+`"}`)
		if err := os.Chmod(cliDir, 0o000); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(cliDir, 0o700)
		// The source's identity is positively known even while its bytes
		// are unreadable: that generation stays, nothing else is pinned.
		kept, keepAll := journalNativeSourcesKept(dir)
		if keepAll || !kept["cli-gen"] {
			t.Fatalf("an identified but unreadable source stays by name: kept=%v keepAll=%v", kept, keepAll)
		}
	})
	t.Run("outside source does not pin a same-named generation", func(t *testing.T) {
		// A source outside the claim that merely shares a top-level entry's
		// basename cannot be that entry: it names no claim scratch at all.
		dir, _ := build(t)
		outside := filepath.Join(t.TempDir(), "cli-gen", "state")
		if err := os.MkdirAll(outside, 0o700); err != nil {
			t.Fatal(err)
		}
		writeMeta(t, dir, `{"cli":"codex","native_source":"`+outside+`"}`)
		kept, keepAll := journalNativeSourcesKept(dir)
		if keepAll || len(kept) != 0 {
			t.Fatalf("an outside source pins no claim entry: kept=%v keepAll=%v", kept, keepAll)
		}
	})
	t.Run("mixed generations release the unnamed one", func(t *testing.T) {
		// Two cli-* scratch generations; the only unarchived spool's meta
		// positively identifies exactly one. That generation stays, the
		// unrelated one releases.
		dir, cliDir := build(t)
		other := filepath.Join(dir, "cli-scratch")
		if err := os.MkdirAll(other, 0o700); err != nil {
			t.Fatal(err)
		}
		writeMeta(t, dir, `{"cli":"codex","native_source":"`+cliDir+`"}`)
		kept, keepAll := journalNativeSourcesKept(dir)
		if keepAll || !kept["cli-gen"] || kept["cli-scratch"] {
			t.Fatalf("the identified generation stays and the unrelated one releases: kept=%v keepAll=%v", kept, keepAll)
		}
	})
}

// TestSweepUnknownMetaKeepsCliReleasesScratch exercises the unknown-
// metadata blanket keep through an actual sweep: a corrupt spool meta may
// name any generation, so every cli-* stays — but tmp/, wt/ and home/
// serve the archive in no case and must release even then.
func TestSweepUnknownMetaKeepsCliReleasesScratch(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads through permission bits")
	}
	runtime := t.TempDir()
	c := Config{Runtime: runtime, SweepAfterSeconds: 3600}
	dir := oldClaim(t, runtime, strings.Repeat("73", 24), 2*time.Hour)
	pending := filepath.Join(dir, "pending-00000000000000000013.json")
	if err := os.WriteFile(pending, []byte(`{"id":"n13","kind":"talk"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	spool := filepath.Join(dir, p.JournalRoot, "launch-z")
	if err := os.MkdirAll(spool, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(spool, p.JournalOpenName), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(spool, p.JournalMetaName), []byte(`{"cli":`), 0o600); err != nil {
		t.Fatal(err)
	}
	cliDir := filepath.Join(dir, "cli-named")
	if err := os.MkdirAll(cliDir, 0o700); err != nil {
		t.Fatal(err)
	}
	heavy := []string{"tmp/cache", "wt/repo/.git", "home/lead/.claude"}
	for _, sub := range heavy {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	ageDir(t, dir, 2*time.Hour)
	var notes []string
	sweepRuntime(c, time.Now(), func(n string) { notes = append(notes, n) })

	if _, err := os.Stat(pending); err != nil {
		t.Fatalf("pending evidence must keep the claim: %v", err)
	}
	if _, err := os.Stat(cliDir); err != nil {
		t.Fatalf("unknown metadata keeps every cli generation: %v", err)
	}
	for _, sub := range heavy {
		if _, err := os.Stat(filepath.Join(dir, sub)); !os.IsNotExist(err) {
			t.Fatalf("unknown metadata never pins %s: %v", sub, err)
		}
	}
	kept := false
	for _, n := range notes {
		if strings.Contains(n, "kept cli scratch") {
			kept = true
		}
	}
	if !kept {
		t.Fatalf("the kept cli scratch must be queryable: %v", notes)
	}
	for _, n := range notes {
		if strings.Contains(n, "cli-named") {
			t.Fatalf("the keep note must not carry the raw cli basename: %v", notes)
		}
	}
}

// TestSweepOutsideSourceReleasesSameNamedCli exercises the outside-source
// fallback through an actual sweep: a spool meta naming an existing path
// outside the claim that merely shares a claim entry's basename must not
// pin that entry — it releases with the rest of the scratch, and the
// outside source itself is never touched.
func TestSweepOutsideSourceReleasesSameNamedCli(t *testing.T) {
	runtime := t.TempDir()
	c := Config{Runtime: runtime, SweepAfterSeconds: 3600}
	dir := oldClaim(t, runtime, strings.Repeat("74", 24), 2*time.Hour)
	pending := filepath.Join(dir, "pending-00000000000000000014.json")
	if err := os.WriteFile(pending, []byte(`{"id":"n14","kind":"talk"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "cli-twin", "state")
	if err := os.MkdirAll(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "rollout.jsonl"), []byte("outside facts"), 0o600); err != nil {
		t.Fatal(err)
	}
	spool := filepath.Join(dir, p.JournalRoot, "launch-out")
	if err := os.MkdirAll(spool, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(spool, p.JournalOpenName), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(spool, p.JournalMetaName), []byte(`{"cli":"codex","native_source":"`+outside+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	twin := filepath.Join(dir, "cli-twin")
	if err := os.MkdirAll(twin, 0o700); err != nil {
		t.Fatal(err)
	}
	ageDir(t, dir, 2*time.Hour)
	var notes []string
	sweepRuntime(c, time.Now(), func(n string) { notes = append(notes, n) })

	if _, err := os.Stat(pending); err != nil {
		t.Fatalf("pending evidence must keep the claim: %v", err)
	}
	if _, err := os.Stat(twin); !os.IsNotExist(err) {
		t.Fatalf("an outside source must not pin the same-named claim entry: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outside, "rollout.jsonl")); err != nil {
		t.Fatalf("the sweep must never touch a source outside the claim: %v", err)
	}
}

// pendings counts the pending event files a claim directory holds.
func pendings(t *testing.T, dir string) int {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range entries {
		if pendingEntry(e.Name()) {
			n++
		}
	}
	return n
}

// spoolHoldsBytes reports whether some regular file under the spool holds
// exactly the given bytes — the harvest's captured copy.
func spoolHoldsBytes(t *testing.T, spool string, want []byte) bool {
	t.Helper()
	found := false
	err := filepath.WalkDir(spool, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		b, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		if bytes.Equal(b, want) {
			found = true
		}
		return nil
	})
	if err != nil {
		t.Fatalf("spool walk: %v", err)
	}
	return found
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
