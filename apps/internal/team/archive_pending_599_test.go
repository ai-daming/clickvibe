package team

// #599: storeOutput protects every publish with a pending flag bound to
// that actual publish — digest, relative path, the run's session marker
// and the pre-allocated artifact event ID — set and the digest rename
// committed under one held reflock, so the Server's reclaimer never sees
// a half-protected rename and a late replay can never clear another
// round's protection. The same path republished with the same digest it
// already logged (known) needs no second flag and no rewrite at all; a
// different path, another round or another team needs its own flag.

import (
	"bytes"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func pendingCount(t *testing.T, dir string) int {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dir, ".pending"))
	if err != nil {
		t.Fatal(err)
	}
	return len(entries)
}

func TestStoreOutputPendingFlag(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ab")
	body := []byte("output body")
	sess := "sess-team-a"
	d1, err := storeOutput(dir, "temporary/first.png", bytes.NewReader(body), "", sess, "ev-a-0001")
	if err != nil {
		t.Fatal(err)
	}
	if n := pendingCount(t, dir); n != 1 {
		t.Fatalf("pending flag missing: %d flags", n)
	}
	if _, err := os.Stat(filepath.Join(dir, ".pending", protocol.ArtifactPendingName(d1, "temporary/first.png", sess, "ev-a-0001"))); err != nil {
		t.Fatalf("pending flag not bound to its publish identity: %v", err)
	}
	// Same path republished with the same digest it already logged: no
	// rewrite, no second flag.
	d2, err := storeOutput(dir, "temporary/first.png", bytes.NewReader(body), d1, sess, "ev-a-0002")
	if err != nil || d1 != d2 {
		t.Fatalf("same path republished: %q %q %v", d1, d2, err)
	}
	if n := pendingCount(t, dir); n != 1 {
		t.Fatalf("same path duplicated its flag: %d flags", n)
	}
	// Another round of the same team publishing the same path and digest
	// without its log yet gets its own identity-bound flag.
	if _, err := storeOutput(dir, "temporary/first.png", bytes.NewReader(body), "", sess, "ev-a-0003"); err != nil {
		t.Fatal(err)
	}
	if n := pendingCount(t, dir); n != 2 {
		t.Fatalf("another round needs its own identity-bound flag: %d flags", n)
	}
	// A different team — a different session marker — can never share or
	// replay another team's flag for the same digest and path.
	if _, err := storeOutput(dir, "temporary/first.png", bytes.NewReader(body), "", "sess-team-b", "ev-b-0001"); err != nil {
		t.Fatal(err)
	}
	if n := pendingCount(t, dir); n != 3 {
		t.Fatalf("another team needs its own flag: %d flags", n)
	}
	// A different path needs its own flag.
	if _, err := storeOutput(dir, "tests/second.log", bytes.NewReader(body), "", sess, "ev-a-0004"); err != nil {
		t.Fatal(err)
	}
	if n := pendingCount(t, dir); n != 4 {
		t.Fatalf("a second path needs its own flag: %d flags", n)
	}
	// The same path with different content flags the new digest.
	other := []byte("other body")
	d3, err := storeOutput(dir, "temporary/first.png", bytes.NewReader(other), "", sess, "ev-a-0005")
	if err != nil {
		t.Fatal(err)
	}
	if d3 == d1 {
		t.Fatal("different content produced the same digest")
	}
	if n := pendingCount(t, dir); n != 5 {
		t.Fatalf("a same-path different digest needs its own flag: %d flags", n)
	}
	// The digest files themselves landed under their content names.
	for _, d := range []string{d1, d3} {
		if _, err := os.Stat(filepath.Join(dir, d)); err != nil {
			t.Fatalf("digest file missing: %v", err)
		}
	}
}

// The artifact event archiveOutputs logs carries the pre-allocated
// publish ID: the pending flag storeOutput wrote and the logged event's
// ID are one identity, so the Server lifts the flag exactly when this
// publish's event is durably archived. A re-allocated ID would strand
// the flag pending forever.
func TestArchiveOutputsEventIDMatchesPendingFlag(t *testing.T) {
	repo, dir := t.TempDir(), t.TempDir()
	sink := &memSink{repo: repo}
	tm := &team{repo: repo, dir: dir, job: baseJob(repo), sink: sink}
	tm.job.ArtifactDir = t.TempDir()
	m := &member{id: "dev", role: "worker"}
	path := filepath.Join(dir, "artifacts", m.id, "temporary", "shot.png")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("shot"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := tm.archiveOutputs(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	if len(sink.events) != 1 {
		t.Fatalf("one artifact event expected: %+v", sink.events)
	}
	ev := sink.events[0]
	if _, err := os.Stat(filepath.Join(tm.job.ArtifactDir, ".pending",
		protocol.ArtifactPendingName(ev.To, "temporary/shot.png", ev.Session, ev.ID))); err != nil {
		t.Fatalf("pending flag not bound to the logged event identity: %v", err)
	}
}

// The pending flag and the digest rename are one critical section on the
// shared reflock: while a reclaimer holds it, a publishing writer waits,
// and once it releases, the flag and the rename are both durably there.
func TestStoreOutputWaitsForReflock(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cd")
	lockPath := filepath.Join(dir, ".reflock")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	hold, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(hold.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := storeOutput(dir, "temporary/locked.bin", bytes.NewReader([]byte("locked body")), "", "sess", "ev-1")
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("storeOutput ran while a reclaimer held the reflock: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	hold.Close()
	if err := <-done; err != nil {
		t.Fatalf("storeOutput after release: %v", err)
	}
	if pendingCount(t, dir) != 1 {
		t.Fatal("pending flag missing after the contested store")
	}
}
