package node

// Idle team-lock reclamation and pending interrupted-write reclamation.
// A team lock (runtime/<64hex>.team) is the runtime-side slot a claim
// holds via an inherited file descriptor; when the owning team died a
// long time ago and nothing holds the lock, the runner reclaims the file.
// runner.lock, spool.lock, the project-side .team.lock files and every
// other name are never touched. A lock held by a live team — whatever its
// age — is never removed, and the inode a reclaimer locked must still be
// the file at the path before anything is unlinked.

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/tempwrite"
)

const idleAge = 31 * 24 * time.Hour

func idleTeamLock(t *testing.T, runtime string, age time.Duration) string {
	return idleSeedTeamLock(t, runtime, age, 7)
}

func idleSeedTeamLock(t *testing.T, runtime string, age time.Duration, seed int64) string {
	t.Helper()
	path := filepath.Join(runtime, fmt.Sprintf("%064x.team", seed))
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-age)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestSweepReclaimsIdleTeamLocks: an idle team lock past 30 days whose
// flock is free is reclaimed and the reclaimed amount is reported on one
// bounded line; runner.lock, logs, foreign names and non-lock files stay,
// a directory named like a lock stays, and a young lock stays.
func TestSweepReclaimsIdleTeamLocks(t *testing.T) {
	runtime := t.TempDir()
	c := Config{Runtime: runtime}
	idle := idleTeamLock(t, runtime, idleAge)
	young := idleSeedTeamLock(t, runtime, 24*time.Hour, 11)
	for _, name := range []string{"runner.lock", "teams.log", "abc.team", "spool.lock", strings.Repeat("a", 64) + ".team.lock"} {
		if err := os.WriteFile(filepath.Join(runtime, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		ageDir(t, filepath.Join(runtime, name), idleAge)
	}
	dirNamed := filepath.Join(runtime, fmt.Sprintf("%064x.team", 9))
	if err := os.Mkdir(dirNamed, 0o700); err != nil {
		t.Fatal(err)
	}
	ageDir(t, dirNamed, idleAge)
	var notes []string
	sweepRuntime(c, time.Now(), func(msg string) { notes = append(notes, msg) })
	if _, err := os.Stat(idle); !os.IsNotExist(err) {
		t.Fatalf("an idle team lock must be reclaimed: %v", err)
	}
	for _, name := range []string{"runner.lock", "teams.log", "abc.team", "spool.lock", strings.Repeat("a", 64) + ".team.lock"} {
		if _, err := os.Stat(filepath.Join(runtime, name)); err != nil {
			t.Fatalf("%s must never be reclaimed: %v", name, err)
		}
	}
	if _, err := os.Stat(dirNamed); err != nil {
		t.Fatalf("a directory must never be reclaimed as a lock: %v", err)
	}
	if _, err := os.Stat(young); err != nil {
		t.Fatalf("a young lock must stay: %v", err)
	}
	joined := strings.Join(notes, "\n")
	if !strings.Contains(joined, "reclaimed 1 idle team lock") {
		t.Fatalf("the reclaimed amount must be reported: %v", notes)
	}
	if got := failNotes(notes); len(got) != 0 {
		t.Fatalf("a clean sweep must report no failures: %v", got)
	}
}

// TestSweepKeepsHeldTeamLock: a team lock whose flock is held — a live
// team's inherited descriptor — is never removed, whatever its age, and
// the inode never changes under the sweep.
func TestSweepKeepsHeldTeamLock(t *testing.T) {
	runtime := t.TempDir()
	c := Config{Runtime: runtime}
	path := idleTeamLock(t, runtime, idleAge)
	held, err := Lock(path)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		var notes []string
		sweepRuntime(c, time.Now(), func(msg string) { notes = append(notes, msg) })
		after, err := os.Stat(path)
		if err != nil {
			t.Fatalf("a held team lock must never be removed: %v", err)
		}
		if !os.SameFile(before, after) {
			t.Fatal("the held lock's inode changed under the sweep")
		}
	}
}

// TestActiveCountDoesNotRefreshTeamLock: probing activity never refreshes
// a lock's timestamps, so an idle lock stays reclaimable after probing.
func TestActiveCountDoesNotRefreshTeamLock(t *testing.T) {
	runtime := t.TempDir()
	path := idleTeamLock(t, runtime, idleAge)
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		n, err := activeCount(runtime)
		if err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Fatalf("a free lock must not count as active, got %d", n)
		}
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !before.ModTime().Equal(after.ModTime()) {
		t.Fatal("probing activity must not refresh the lock's mtime")
	}
	// Still reclaimable after all the probing.
	var notes []string
	sweepRuntime(Config{Runtime: runtime}, time.Now(), func(msg string) { notes = append(notes, msg) })
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("an idle lock must stay reclaimable after probing: %v", err)
	}
}

// TestTouchTeamLockRefreshesActivity: a real claim refreshes its team
// lock's activity time under the descriptor it holds, and never touches a
// file that was swapped at the path.
func TestTouchTeamLockRefreshesActivity(t *testing.T) {
	runtime := t.TempDir()
	path := idleTeamLock(t, runtime, idleAge)
	lock, err := Lock(path)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := touchTeamLock(path, lock); err != nil {
		t.Fatalf("a real claim must refresh its team lock: %v", err)
	}
	fresh, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(fresh.ModTime()) > time.Minute {
		t.Fatalf("a real claim must refresh the lock's activity time: %v", fresh.ModTime())
	}
	// A stale descriptor must never refresh a stranger's lock.
	stranger := foreignTeamLock(t, path)
	if err := touchTeamLock(stranger, lock); err == nil {
		t.Fatal("refreshing a swapped path must fail visibly")
	}
	si, err := os.Stat(stranger)
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(si.ModTime()) < idleAge-time.Minute {
		t.Fatal("a stranger's lock must never be refreshed")
	}
}

// TestTeamLockSweepRacesWithClaims: sweeps and real locking/probing run
// concurrently; a lock is never removed while held, a reclaiming sweep and
// a fresh claim can never both own the slot, and nothing panics. Every
// goroutine stops through the halt channel, wired into t.Cleanup so a
// Fatal in the main goroutine still ends them.
func TestTeamLockSweepRacesWithClaims(t *testing.T) {
	runtime := t.TempDir()
	c := Config{Runtime: runtime, SweepAfterSeconds: 3600}
	path := idleTeamLock(t, runtime, idleAge)
	stop := make(chan struct{})
	var haltOnce sync.Once
	halt := func() { haltOnce.Do(func() { close(stop) }) }
	var wg sync.WaitGroup
	t.Cleanup(wg.Wait) // registered first: halt runs before the final wait
	t.Cleanup(halt)
	// Holders: a live team's inherited descriptor comes and goes. A real
	// claim goes through lockTask and re-arms the idle clock under the
	// descriptor it holds.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			lock, err := lockTask(path)
			if err == nil {
				_ = touchTeamLock(path, lock)
				time.Sleep(time.Millisecond)
				lock.Close()
			}
			time.Sleep(time.Millisecond)
		}
	}()
	// Sweepers reclaim dead claims and idle locks.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			sweepRuntime(c, time.Now().Add(idleAge), func(string) {})
			time.Sleep(time.Millisecond)
		}
	}()
	// Probes count the active slots; a probe error is collected and
	// checked after the loops end, never raised from the goroutine.
	var probeErrs []string
	var errsMu sync.Mutex
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			if _, err := activeCount(runtime); err != nil {
				errsMu.Lock()
				probeErrs = append(probeErrs, err.Error())
				errsMu.Unlock()
			}
			time.Sleep(time.Millisecond)
		}
	}()
	time.Sleep(300 * time.Millisecond)
	// While a holder keeps the lock, the file must survive with the same
	// inode and stay locked: a claim goes through lockTask and may need a
	// few tries — a holder goroutine legitimately owns the slot too, and
	// a sweeper's unlink can cost one attempt.
	var held *os.File
	for limit := time.Now().Add(2 * time.Second); ; {
		f, err := lockTask(path)
		if err == nil {
			held = f
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !strings.Contains(err.Error(), "changed while locking") {
			t.Fatalf("a claim could not take its slot: %v", err)
		}
		if time.Now().After(limit) {
			t.Fatal("the slot never became free for a fresh claim")
		}
		time.Sleep(time.Millisecond)
	}
	inode, err := os.Stat(path)
	if err != nil {
		t.Fatalf("a held team lock must never be removed: %v", err)
	}
	// Mutual exclusion is real: the held descriptor is the file at the
	// path and a second claim is blocked while it is held.
	heldStat, err := held.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(heldStat, inode) {
		t.Fatal("the claim must hold exactly the file at its path")
	}
	if _, err := lockTask(path); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("a second claim on the held slot must be blocked: %v", err)
	}
	time.Sleep(200 * time.Millisecond)
	after, err := os.Stat(path)
	if err != nil {
		t.Fatalf("a held team lock must never be removed: %v", err)
	}
	if !os.SameFile(inode, after) {
		t.Fatal("the held lock's inode was replaced under contention")
	}
	// Halt first, then wait: waiting before halting deadlocks on the
	// still-running loops.
	halt()
	wg.Wait()
	if errs := func() []string {
		errsMu.Lock()
		defer errsMu.Unlock()
		return probeErrs
	}(); len(errs) != 0 {
		t.Fatalf("probing must never fail under contention: %v", errs)
	}
	held.Close()
	// The last holder re-armed the lock; age it back to idle.
	old := time.Now().Add(-idleAge)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	// After contention settles, the idle lock is reclaimed once and stays gone.
	var notes []string
	sweepRuntime(Config{Runtime: runtime}, time.Now(), func(msg string) { notes = append(notes, msg) })
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("an idle lock must be reclaimed after contention: %v", err)
	}
}

// TestTeamLockClaimConfirmsInode: the deterministic stale-descriptor
// window. The injected opener hands the claim a descriptor whose open
// landed before the sweep's unlink — the unlink itself happens inside the
// injected open, so the descriptor the claim receives is already the
// detached inode. lockTask must notice the detached descriptor, retry, and
// come back holding exactly the file it (re)created at the path — with a
// second claim blocked on it.
func TestTeamLockClaimConfirmsInode(t *testing.T) {
	runtime := t.TempDir()
	path := filepath.Join(runtime, fmt.Sprintf("%064x.team", 3))
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// The injected first opener allows unlinking an open file on both
	// platforms. Every retry uses the same opener as a real claim.
	root, err := os.OpenRoot(runtime)
	must(t, err)
	defer root.Close()
	stale, err := root.Open(filepath.Base(path))
	if err != nil {
		t.Fatal(err)
	}
	// Hold the old inode open for the whole test: between the stat below
	// and the claim's retry, the sweeper may unlink and the system may
	// recycle the inode, which would make the SameFile checks meaningless.
	defer stale.Close()
	staleInfo, err := stale.Stat()
	if err != nil {
		t.Fatal(err)
	}
	first := true
	open := func(name string, flag int, perm os.FileMode) (*os.File, error) {
		if !first {
			return openSlotFile(name, flag, perm)
		}
		f, err := root.OpenFile(filepath.Base(name), flag, perm)
		if err == nil {
			first = false
			// The sweeper's unlink lands between this open and the
			// flock: the returned descriptor guards a detached inode.
			if e := root.Remove(filepath.Base(name)); e != nil {
				f.Close()
				return nil, e
			}
		}
		return f, err
	}
	// A naive flock succeeds on the detached inode; the claim must not
	// keep it: it retries and holds the fresh file at the path.
	held, err := claimLock(path, open)
	if err != nil {
		t.Fatalf("a claim must recover from losing the unlink race: %v", err)
	}
	defer held.Close()
	heldStat, err := held.Stat()
	if err != nil {
		t.Fatal(err)
	}
	cur, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(heldStat, cur) {
		t.Fatal("a claim must hold the file that is at its path")
	}
	if os.SameFile(heldStat, staleInfo) {
		t.Fatal("a claim must never keep the detached inode")
	}
	// Mutual exclusion holds on the fresh file: a second claim blocks.
	if _, err := lockTask(path); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("a second claim on the held slot must be blocked: %v", err)
	}
}

// TestTeamLockClaimNeverFollowsSymlink: creating a claim through a
// dangling symlink must fail instead of materializing a file behind the
// link — outside the runtime root or into someone else's name.
func TestTeamLockClaimNeverFollowsSymlink(t *testing.T) {
	runtime := t.TempDir()
	path := filepath.Join(runtime, fmt.Sprintf("%064x.team", 4))
	if err := storageTestLink(t, filepath.Join(runtime, "nowhere"), path); err != nil {
		t.Fatal(err)
	}
	if _, err := lockTask(path); err == nil {
		t.Fatal("claiming through a symlink must fail, not follow it")
	}
	if _, err := os.Lstat(filepath.Join(runtime, "nowhere")); !os.IsNotExist(err) {
		t.Fatalf("no file may be created behind the link: %v", err)
	}
}

// TestReclaimIdleTeamLockRejectsFreshlyTouchedLock: the age snapshot from
// the directory listing can go stale — between listing and the flock, a
// team may have re-claimed the lock and returned it, refreshing the mtime.
// The reclaim must re-check the age under the flock and keep a freshly
// touched lock, while the same lock aged past the bound is reclaimed.
func TestReclaimIdleTeamLockRejectsFreshlyTouchedLock(t *testing.T) {
	runtime := t.TempDir()
	path := idleTeamLock(t, runtime, idleAge)
	// The re-claim that lands after the listing snapshot refreshes the
	// lock's activity time; the returned lock is idle-shaped again.
	fresh := time.Now()
	if err := os.Chtimes(path, fresh, fresh); err != nil {
		t.Fatal(err)
	}
	now := fresh.Add(time.Minute)
	var notes []string
	if reclaimIdleTeamLock(path, now, func(msg string) { notes = append(notes, msg) }, openSlotFile) {
		t.Fatal("a lock touched after the listing snapshot must be kept")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("a freshly touched lock must survive the reclaim: %v", err)
	}
	if got := failNotes(notes); len(got) != 1 {
		t.Fatalf("the refusal must be reported: %v", notes)
	}
	// The same lock, genuinely idle past the bound, is reclaimed.
	old := time.Now().Add(-idleAge)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	notes = nil
	if !reclaimIdleTeamLock(path, time.Now(), func(msg string) { notes = append(notes, msg) }, openSlotFile) {
		t.Fatal("an idle lock past the bound must be reclaimed")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("an idle lock must be gone: %v", err)
	}
}

// TestTeamLockIdleBoundaryIsStrict: a lock aged exactly 30 days still
// waits; one second past the bound it is reclaimed and the amount
// reported.
func TestTeamLockIdleBoundaryIsStrict(t *testing.T) {
	runtime := t.TempDir()
	c := Config{Runtime: runtime}
	// NTFS stores timestamps in 100 ns ticks. Use an exactly representable boundary.
	now := time.Now().Truncate(100 * time.Nanosecond)
	path := filepath.Join(runtime, fmt.Sprintf("%064x.team", 13))
	edge := now.Add(-teamLockIdleAfter)
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, edge, edge); err != nil {
		t.Fatal(err)
	}
	sweepRuntime(c, now, func(string) {})
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("a lock aged exactly 30 days must stay: %v", err)
	}
	past := edge.Add(-time.Second)
	if err := os.Chtimes(path, past, past); err != nil {
		t.Fatal(err)
	}
	var notes []string
	sweepRuntime(c, now, func(msg string) { notes = append(notes, msg) })
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("a lock one second past 30 days must be reclaimed: %v", err)
	}
	if !strings.Contains(strings.Join(notes, "\n"), "reclaimed 1 idle team lock") {
		t.Fatalf("the reclaimed amount must be reported: %v", notes)
	}
}

// TestSweepKeepsImpureTeamLocks: a non-empty lock, a hard-linked lock and
// an uppercase-spelled name are not lock files this system mints; all stay
// and the impure ones are reported.
func TestSweepKeepsImpureTeamLocks(t *testing.T) {
	runtime := t.TempDir()
	c := Config{Runtime: runtime}
	nonEmpty := idleSeedTeamLock(t, runtime, idleAge, 14)
	if err := os.WriteFile(nonEmpty, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Writing the content refreshed the mtime; the idle clock must run
	// from the final content, so the lock is aged after it.
	ageDir(t, nonEmpty, idleAge)
	linked := idleSeedTeamLock(t, runtime, idleAge, 15)
	if err := os.Link(linked, linked+".hardlink"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(linked + ".hardlink") })
	upper := filepath.Join(runtime, "ABCDEF"+strings.Repeat("0", 58)+".team")
	if err := os.WriteFile(upper, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ageDir(t, upper, idleAge)
	var notes []string
	sweepRuntime(c, time.Now(), func(msg string) { notes = append(notes, msg) })
	for _, name := range []string{nonEmpty, linked, upper} {
		if _, err := os.Stat(name); err != nil {
			t.Fatalf("%s must never be reclaimed: %v", filepath.Base(name), err)
		}
	}
	got := failNotes(notes)
	if len(got) != 2 {
		t.Fatalf("the non-empty and hard-linked locks must be reported: %v", notes)
	}
}

// TestTeamLockPermissionFailureVisibleKeepsClaiming: a lock whose open
// fails is kept and reported once, claiming is untouched. A permission
// unknown is never read as zero activity — the probe surfaces the error —
// and once the fault is removed the sweep reclaims the lock on retry. The
// fault is injected instead of chmod-based so the test does not depend on
// running as a non-root user.
func TestTeamLockPermissionFailureVisibleKeepsClaiming(t *testing.T) {
	runtime := t.TempDir()
	bad := idleTeamLock(t, runtime, idleAge)
	denied := func(name string, flag int, perm os.FileMode) (*os.File, error) {
		if name == bad {
			return nil, &os.PathError{Op: "open", Path: name, Err: syscall.EACCES}
		}
		return openSlotFile(name, flag, perm)
	}
	entries, err := os.ReadDir(runtime)
	if err != nil {
		t.Fatal(err)
	}
	var notes []string
	sweepIdleTeamLocks(runtime, entries, time.Now(), func(msg string) { notes = append(notes, msg) }, denied)
	if _, err := os.Stat(bad); err != nil {
		t.Fatalf("an unreadable lock must be kept: %v", err)
	}
	if got := failNotes(notes); len(got) != 1 {
		t.Fatalf("the failure must be reported exactly once: %v", notes)
	}
	// The probe reports an unknown-permission lock instead of silently
	// counting zero activity — original contract.
	if _, err := countActive(runtime, denied); err == nil {
		t.Fatal("a probe must surface an unreadable lock instead of reading zero activity")
	}
	// Claiming is untouched: a fresh claim takes its own slot.
	lock, err := lockTask(filepath.Join(runtime, fmt.Sprintf("%064x.team", 22)))
	if err != nil {
		t.Fatalf("claiming must survive unreadable residue: %v", err)
	}
	lock.Close()
	// Once the fault is cleared, the retry reclaims the idle lock.
	notes = nil
	entries, err = os.ReadDir(runtime)
	if err != nil {
		t.Fatal(err)
	}
	if n := sweepIdleTeamLocks(runtime, entries, time.Now(), func(msg string) { notes = append(notes, msg) }, openSlotFile); n != 1 {
		t.Fatalf("the idle lock must be reclaimed once the fault clears, reclaimed %d", n)
	}
	if _, err := os.Stat(bad); !os.IsNotExist(err) {
		t.Fatalf("the lock must be gone after the retry: %v", err)
	}
}

// TestSweepReclaimsInterruptedPendingWrites: a claim kept alive by
// unarchived pending events still loses its provable interrupted tempwrite
// residue — marked, past 24h, no writer — under its own spool lock; fresh
// residue and anything without ownership evidence stay.
func TestSweepReclaimsInterruptedPendingWrites(t *testing.T) {
	runtime := t.TempDir()
	c := Config{Runtime: runtime, SweepAfterSeconds: 3600}
	dir := oldClaim(t, runtime, strings.Repeat("5b", 24), 2*time.Hour)
	if err := os.WriteFile(filepath.Join(dir, "pending-00000000000000000001.json"), []byte(`{"id":"n1","kind":"talk"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(dir, tempwrite.DirPrefix+"stale")
	if err := os.Mkdir(stale, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stale, tempwrite.MarkerName), []byte(tempwrite.DirPrefix+"stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stale, tempwrite.PayloadName), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	ageDir(t, stale, 25*time.Hour)
	fresh := filepath.Join(dir, tempwrite.DirPrefix+"fresh")
	if err := os.Mkdir(fresh, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fresh, tempwrite.MarkerName), []byte(tempwrite.DirPrefix+"fresh"), 0o600); err != nil {
		t.Fatal(err)
	}
	ageDir(t, dir, 2*time.Hour)
	var notes []string
	sweepRuntime(c, time.Now(), func(msg string) { notes = append(notes, msg) })
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("provably interrupted 24h-old residue must be reclaimed: %v", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("fresh residue may still belong to a writer: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "pending-00000000000000000001.json")); err != nil {
		t.Fatalf("pending events must survive the residue reclaim: %v", err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("the claim stays for the drain: %v", err)
	}
	// Foreign look-alikes: a directory named like residue without the
	// mechanism's marker is never touched.
	foreign := filepath.Join(dir, tempwrite.DirPrefix+"liar")
	if err := os.Mkdir(foreign, 0o700); err != nil {
		t.Fatal(err)
	}
	ageDir(t, foreign, 25*time.Hour)
	notes = nil
	sweepRuntime(c, time.Now(), func(msg string) { notes = append(notes, msg) })
	if _, err := os.Stat(foreign); err != nil {
		t.Fatalf("unowned look-alikes must stay: %v", err)
	}
}

// TestPendingWritesLeaveReclaimableShape: a pending event is written
// through the shared atomic-save mechanism and survives for the drain —
// a failing upload keeps the event on disk, a later flush archives it and
// removes the pending file — and a simulated crash leaves residue the
// sweep can prove and reclaim.
func TestPendingWritesLeaveReclaimableShape(t *testing.T) {
	dir := t.TempDir()
	fail := true
	var events []p.Event
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var e p.Event
		_ = json.NewDecoder(r.Body).Decode(&e)
		if r.URL.Path == "/api/v1/exec/event" && fail {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		events = append(events, e)
		w.Write([]byte("{}"))
	}))
	defer srv.Close()
	client := NewClient(srv.URL, "tok", "claim", dir)
	if err := client.Log(t.Context(), p.Event{ID: "n1", Kind: "talk"}); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var pending []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "pending-") {
			pending = append(pending, e.Name())
		}
	}
	if len(pending) != 1 {
		t.Fatalf("one pending event must be on disk, got %v", pending)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), tempwrite.DirPrefix) {
			t.Fatalf("a completed save must leave no temp directory: %v", e.Name())
		}
	}
	fail = false // the drain recovers
	if err := client.flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].ID != "n1" {
		t.Fatalf("the event must drain unchanged: %v", events)
	}
	if files, _ := os.ReadDir(dir); len(files) != 0 {
		names := make([]string, 0, len(files))
		for _, f := range files {
			names = append(names, f.Name())
		}
		t.Fatalf("archiving must remove the pending file, left %v", names)
	}
	// A crash mid-save leaves a marked directory with the payload inside;
	// the spool lock is free, so Reclaim can prove and reclaim it.
	lock, tmp, err := tempwrite.Create(dir, tempwrite.DirPrefix)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, tempwrite.PayloadName), []byte(`{"id":"crash"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	tempwrite.Unlock(lock) // simulate the crash: the writer is gone
	if n := tempwrite.Reclaim(dir, time.Now().Add(25*time.Hour), func(string) {}); n != 1 {
		t.Fatalf("the crash residue must be reclaimable after 24h, reclaimed %d", n)
	}
}
