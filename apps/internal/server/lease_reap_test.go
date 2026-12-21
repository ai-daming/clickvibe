package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// writeLeaseFile persists l as the lease file the server would create.
func writeLeaseFile(t *testing.T, root string, l *lease) string {
	t.Helper()
	data, err := json.Marshal(l)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "leases", l.Job.Claim+".json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestExpiredLeaseReclaimedOnRestart(t *testing.T) {
	t.Parallel()
	s, _, pr, dir := setup(t, false)
	j, _ := ready(t, s)
	// A trusted but already expired lease from an earlier run: valid claim
	// token matching the file name, identified project and issue, an Until
	// in the past, old policy shape and Started set.
	expired := &lease{
		Job:     p.Job{Claim: token(), Project: pr, Issue: p.Issue{ID: "opaque"}},
		Until:   time.Now().Add(-time.Minute),
		Started: true,
	}
	expired.Job.Project.Manual = !pr.Manual // policy shape from an older run
	path := writeLeaseFile(t, dir, expired)

	second, err := New(dir, []p.Project{pr}, map[string]p.Host{"demo": s.hosts["demo"]}, false)
	if err != nil {
		t.Fatal(err)
	}
	// The still-valid lease must be restored.
	if owner, e := second.current(j.Claim, true); e != nil || owner.Issue.ID != j.Issue.ID {
		t.Fatal(e, owner)
	}
	// The expired residue must be gone from disk.
	if _, e := os.Lstat(path); !errors.Is(e, os.ErrNotExist) {
		t.Fatalf("expired lease file survived restart: %v", e)
	}
	// A repeated startup on the now-clean directory stays healthy.
	third, err := New(dir, []p.Project{pr}, map[string]p.Host{"demo": s.hosts["demo"]}, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, e := third.current(j.Claim, true); e != nil {
		t.Fatal(e)
	}
}

func TestExpiredLeaseStartupKeepsUntrustedFiles(t *testing.T) {
	t.Parallel()
	_, f, pr, dir := setup(t, false)
	untrusted := []lease{
		// Zero Until: expiry is not provable.
		{Job: p.Job{Claim: token(), Project: pr, Issue: p.Issue{ID: "opaque"}}},
		// Claim is not a 48-character lowercase hex token.
		{Job: p.Job{Claim: strings.Repeat("A", 48), Project: pr, Issue: p.Issue{ID: "opaque"}}, Until: time.Now().Add(-time.Minute)},
		// Missing issue identity.
		{Job: p.Job{Claim: token(), Project: pr}, Until: time.Now().Add(-time.Minute)},
	}
	var paths []string
	for i := range untrusted {
		paths = append(paths, writeLeaseFile(t, dir, &untrusted[i]))
	}
	// Claim does not match the file name.
	mismatch := lease{Job: p.Job{Claim: token(), Project: pr, Issue: p.Issue{ID: "opaque"}}, Until: time.Now().Add(-time.Minute)}
	data, err := json.Marshal(&mismatch)
	if err != nil {
		t.Fatal(err)
	}
	mismatchPath := filepath.Join(dir, "leases", token()+".json")
	if err := os.WriteFile(mismatchPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	paths = append(paths, mismatchPath)
	if _, err := New(dir, []p.Project{pr}, map[string]p.Host{"demo": f}, false); err != nil {
		t.Fatal(err)
	}
	for i, path := range paths {
		if _, e := os.Lstat(path); e != nil {
			t.Fatalf("untrusted lease %d was removed: %v", i, e)
		}
	}
}

func TestExpiredLeaseReapFailureKeepsFileAndRetries(t *testing.T) {
	_, _, pr, dir := setup(t, false)
	expired := &lease{
		Job:   p.Job{Claim: token(), Project: pr, Issue: p.Issue{ID: "opaque"}},
		Until: time.Now().Add(-time.Minute),
	}
	path := writeLeaseFile(t, dir, expired)
	pre, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	eacc := &os.PathError{Op: "remove", Path: path, Err: syscall.EACCES}
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(prev)
	removes := 0
	reapExpiredLease(filepath.Join(dir, "leases"), expired.Job.Claim+".json", pre, expired, expired.Until, func(string) error {
		removes++
		return eacc
	})
	if removes != 1 {
		t.Fatalf("remove calls: %d", removes)
	}
	// The failed removal keeps the file: the next start retries.
	if _, e := os.Lstat(path); e != nil {
		t.Fatalf("file lost after failed removal: %v", e)
	}
	// The diagnostic carries the permission reason but never the file,
	// the path or the claim.
	logged := buf.String()
	if !strings.Contains(logged, "expired lease removal failed") || !strings.Contains(logged, "permission denied") {
		t.Fatalf("diagnostic lost the cause: %q", logged)
	}
	if strings.Contains(logged, dir) || strings.Contains(logged, expired.Job.Claim) || strings.Contains(logged, ".json") {
		t.Fatalf("diagnostic leaked the path or claim: %q", logged)
	}
	reapExpiredLease(filepath.Join(dir, "leases"), expired.Job.Claim+".json", pre, expired, expired.Until, os.Remove)
	if _, e := os.Lstat(path); !errors.Is(e, os.ErrNotExist) {
		t.Fatalf("retry did not remove the file: %v", e)
	}
}

func TestExpiredLeaseReapSkipsReplacedFile(t *testing.T) {
	t.Parallel()
	_, _, pr, dir := setup(t, false)
	expired := &lease{
		Job:   p.Job{Claim: token(), Project: pr, Issue: p.Issue{ID: "opaque"}},
		Until: time.Now().Add(-time.Minute),
	}
	path := writeLeaseFile(t, dir, expired)
	pre, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	// The identity changed since it was read: do not delete. Replace the
	// file atomically via rename from a sibling so a new inode sits at the
	// old path.
	freshFile := path + ".fresh"
	if err := os.WriteFile(freshFile, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(freshFile, path); err != nil {
		t.Fatal(err)
	}
	removed := false
	reapExpiredLease(filepath.Join(dir, "leases"), expired.Job.Claim+".json", pre, expired, expired.Until, func(string) error {
		removed = true
		return nil
	})
	if removed {
		t.Fatal("removed a file whose identity was replaced since read")
	}
}

func TestExpiredLeaseReapSkipsSymlinks(t *testing.T) {
	t.Parallel()
	_, _, pr, dir := setup(t, false)
	leasesDir := filepath.Join(dir, "leases")
	expired := &lease{
		Job:   p.Job{Claim: token(), Project: pr, Issue: p.Issue{ID: "opaque"}},
		Until: time.Now().Add(-time.Minute),
	}
	path := writeLeaseFile(t, dir, expired)
	pre, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	// The leases directory itself is a symlink: nothing is removed.
	other := t.TempDir()
	symlinkDir := filepath.Join(other, "leases")
	if err := os.Symlink(leasesDir, symlinkDir); err != nil {
		t.Fatal(err)
	}
	removed := false
	reapExpiredLease(symlinkDir, expired.Job.Claim+".json", pre, expired, expired.Until, func(string) error {
		removed = true
		return nil
	})
	if removed {
		t.Fatal("removed through a symlinked leases directory")
	}
	// The entry at the real matching claim path is a symlink to a readable
	// valid file: nothing is removed, and target and link both survive.
	target := filepath.Join(other, "elsewhere.json")
	data, err := json.Marshal(expired)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(leasesDir, expired.Job.Claim+".json")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(link)
	if err != nil {
		t.Fatal(err)
	}
	removed = false
	reapExpiredLease(leasesDir, expired.Job.Claim+".json", fi, expired, time.Now(), func(string) error {
		removed = true
		return nil
	})
	if removed {
		t.Fatal("removed a symlinked lease entry")
	}
	for _, p := range []string{target, link} {
		if _, e := os.Lstat(p); e != nil {
			t.Fatalf("symlink target or link lost: %v", e)
		}
	}
}

func TestExpiredLeaseStartupPolicyMismatchKeptAndBoundaryRemoved(t *testing.T) {
	t.Parallel()
	s, _, pr, dir := setup(t, false)
	// A trusted but unexpired lease written under a different policy shape:
	// kept on disk but never activated by the new start.
	stalePolicy := pr
	stalePolicy.Manual = !pr.Manual
	stale := &lease{
		Job:     p.Job{Claim: token(), Project: stalePolicy, Issue: p.Issue{ID: "opaque"}},
		Until:   time.Now().Add(time.Hour),
		Started: true,
	}
	keptPath := writeLeaseFile(t, dir, stale)
	second, err := New(dir, []p.Project{pr}, map[string]p.Host{"demo": s.hosts["demo"]}, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, e := os.Lstat(keptPath); e != nil {
		t.Fatalf("policy-mismatch lease was removed: %v", e)
	}
	second.leases.Lock()
	_, activated := second.active[stale.Job.Claim]
	second.leases.Unlock()
	if activated {
		t.Fatal("policy-mismatch lease was activated")
	}
	// Until exactly equal to now: expiry is provable and the file goes.
	boundary := &lease{
		Job:   p.Job{Claim: token(), Project: pr, Issue: p.Issue{ID: "opaque"}},
		Until: time.Now(),
	}
	boundaryPath := writeLeaseFile(t, dir, boundary)
	pre, err := os.Lstat(boundaryPath)
	if err != nil {
		t.Fatal(err)
	}
	reapExpiredLease(filepath.Join(dir, "leases"), boundary.Job.Claim+".json", pre, boundary, boundary.Until, os.Remove)
	if _, e := os.Lstat(boundaryPath); !errors.Is(e, os.ErrNotExist) {
		t.Fatalf("Until == now lease survived: %v", e)
	}
}
