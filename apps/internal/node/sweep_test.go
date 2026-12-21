package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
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
	cmd := exec.Command("sh", "-c", "sleep 30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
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

func waitKilled(t *testing.T, cmd *exec.Cmd, waiting <-chan error) {
	t.Helper()
	select {
	case err := <-waiting:
		if err == nil || !strings.Contains(err.Error(), "killed") {
			t.Fatalf("the stray session must die by SIGKILL, got %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the stray session was not reaped")
	}
}

// TestSweepReapsStraySessionAndDir: after a team crash, the recorded
// process group of a still-running member session is terminated with its
// whole group, and the claim directory is reclaimed afterwards.
func TestSweepReapsStraySessionAndDir(t *testing.T) {
	runtime := t.TempDir()
	c := Config{Runtime: runtime, SweepAfterSeconds: 3600}
	dir := oldClaim(t, runtime, strings.Repeat("cd", 24), 2*time.Hour)
	cmd := startStrayGroup(t, dir, "")
	ageDir(t, dir, 2*time.Hour)
	waiting := make(chan error, 1)
	go func() { waiting <- cmd.Wait() }()
	time.Sleep(200 * time.Millisecond) // let the group settle
	var notes []string
	sweepRuntime(c, time.Now(), func(msg string) { notes = append(notes, msg) })
	waitKilled(t, cmd, waiting)
	if got := failNotes(notes); len(got) != 0 {
		t.Fatalf("clean reaping must stay silent: %v", got)
	}
	if !strings.Contains(strings.Join(notes, "\n"), "terminated stray session group") {
		t.Fatalf("the termination must be queryable: %v", notes)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("the crashed claim must be reclaimed: %v", err)
	}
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
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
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
			if err := os.Symlink(outside, filepath.Join(dir, p.SessionsFile)); err != nil {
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
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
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
		t.Fatalf("once archived, the claim is reclaimed: %v", err)
	}
	if !strings.Contains(strings.Join(notes, "\n"), "reclaimed") {
		t.Fatalf("the reclamation must be queryable: %v", notes)
	}
}

// TestSweepReapsStrayDespitePendingEvents: the recorded stray sessions are
// reclaimed independently of the drain's pending events — a claim kept for
// its unarchived events must not keep a member process running inside it.
func TestSweepReapsStrayDespitePendingEvents(t *testing.T) {
	runtime := t.TempDir()
	c := Config{Runtime: runtime, SweepAfterSeconds: 3600}
	dir := oldClaim(t, runtime, strings.Repeat("5a", 24), 2*time.Hour)
	cmd := startStrayGroup(t, dir, "")
	waiting := make(chan error, 1)
	go func() { waiting <- cmd.Wait() }()
	pending := filepath.Join(dir, "pending-00000000000000000001.json")
	if err := os.WriteFile(pending, []byte(`{"id":"n1","kind":"talk"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ageDir(t, dir, 2*time.Hour)
	var notes []string
	sweepRuntime(c, time.Now(), func(msg string) { notes = append(notes, msg) })
	// The stray group is gone within a bound; nothing reaps it silently.
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		if err := syscall.Kill(-cmd.Process.Pid, 0); err != nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	select {
	case err := <-waiting:
		if err == nil || !strings.Contains(err.Error(), "killed") {
			t.Fatalf("the stray session must die by SIGKILL, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a claim kept for pending events must not keep a stray session running")
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("the unarchived events must still keep the directory: %v", err)
	}
	if got := failNotes(notes); len(got) != 0 {
		t.Fatalf("reaping a stray is not a failure: %v", got)
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	_, _ = cmd.Process.Wait()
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
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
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

// TestSweepKeepsDirWhenGroupUnverifiable: a recorded group that is alive
// but whose start marker cannot be read — the recorded leader exited while
// group members still run — must never pass for an exited one: the
// directory is kept and the fact reported.
func TestSweepKeepsDirWhenGroupUnverifiable(t *testing.T) {
	runtime := t.TempDir()
	c := Config{Runtime: runtime, SweepAfterSeconds: 3600}
	claim := strings.Repeat("5c", 24)
	dir := oldClaim(t, runtime, claim, 2*time.Hour)
	// A group whose leader exits while a member keeps running: the wrapper
	// is reaped, so its recorded pid is gone while the group still holds
	// the orphaned sleep.
	cmd := exec.Command("sh", "-c", "sleep 30 &")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pgid := cmd.Process.Pid
	_, _ = cmd.Process.Wait() // reap the leader wrapper; the group member stays
	defer func() {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		leaderGone := syscall.Kill(pgid, 0) != nil
		groupAlive := syscall.Kill(-pgid, 0) == nil
		if leaderGone && groupAlive {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the fixture never reached leader-gone, group-alive")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := os.WriteFile(filepath.Join(dir, p.SessionsFile), []byte(p.FormatSessionRecord(pgid, "Mon Jan  1 00:00:00 1990")), 0o600); err != nil {
		t.Fatal(err)
	}
	ageDir(t, dir, 2*time.Hour)
	var notes []string
	sweepRuntime(c, time.Now(), func(msg string) { notes = append(notes, msg) })
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("a live group whose marker cannot be checked must keep the directory: %v", err)
	}
	got := failNotes(notes)
	if len(got) != 1 || !strings.Contains(got[0], "unverifiable") {
		t.Fatalf("the unverifiable group must be reported once: %v", got)
	}
	joined := strings.Join(notes, "\n")
	if !strings.Contains(joined, "claim#") || strings.Contains(joined, claim) {
		t.Fatalf("notes must use the redacted claim label: %v", notes)
	}
	if alive := syscall.Kill(-pgid, 0) == nil; !alive {
		t.Fatal("the live group member must survive the kept directory")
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
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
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
	if err := os.Symlink(outside, filepath.Join(dir, "spool.lock")); err != nil {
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
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %s (%v)", args, out, err)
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
