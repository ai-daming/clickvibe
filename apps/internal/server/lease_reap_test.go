package server

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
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

func TestExpiredLeaseReacquiresAfterRestart(t *testing.T) {
	t.Parallel()
	s, f, pr, dir := setup(t, false)
	job, err := s.Claim(t.Context())
	if err != nil || job.Claim == "" {
		t.Fatal(job, err)
	}
	first := s.active[job.Claim]
	first.Until = time.Now().Add(-time.Minute)
	path := writeLeaseFile(t, dir, first)
	second, err := New(dir, []p.Project{pr}, map[string]p.Host{"demo": f}, false)
	if err != nil {
		t.Fatal(err)
	}
	if second.active[job.Claim] == nil {
		t.Fatal("restart lost the retained lease")
	}
	if _, ok := second.activeLease(pr.Name, job.Issue.ID); ok {
		t.Fatal("an expired lease must not appear live")
	}
	if w := tickPost(execH(second), "private", job.Claim, snapFixture); w.Code != 200 {
		t.Fatalf("tick after restart: %d %s", w.Code, w.Body.String())
	}
	var saved lease
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &saved); err != nil || !saved.Until.After(time.Now()) {
		t.Fatalf("renewed lease was not persisted: %+v, %v", saved, err)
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

func TestLeaseStartupIgnoresSymlinks(t *testing.T) {
	t.Parallel()
	_, f, pr, dir := setup(t, false)
	l := &lease{
		Job:   p.Job{Claim: token(), Project: pr, Issue: p.Issue{ID: "opaque"}},
		Until: time.Now().Add(time.Minute),
	}
	target := writeLeaseFile(t, dir, l)
	moved := filepath.Join(t.TempDir(), "outside.json")
	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(moved, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(moved, target); err != nil {
		t.Fatal(err)
	}
	second, err := New(dir, []p.Project{pr}, map[string]p.Host{"demo": f}, false)
	if err != nil {
		t.Fatal(err)
	}
	if second.active[l.Job.Claim] != nil {
		t.Fatal("a symlink granted a lease")
	}
	for _, path := range []string{target, moved} {
		if _, err := os.Lstat(path); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLeaseStartupPolicyMismatchCannotReacquire(t *testing.T) {
	t.Parallel()
	s, f, pr, dir := setup(t, false)
	job, err := s.Claim(t.Context())
	if err != nil || job.Claim == "" {
		t.Fatal(job, err)
	}
	current := pr
	current.Manual = !pr.Manual
	next, err := New(dir, []p.Project{current}, map[string]p.Host{"demo": f}, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := next.current(job.Claim, false); !errors.Is(err, ErrStale) {
		t.Fatalf("old policy still allows writes: %v", err)
	}
	if w := tickPost(execH(next), "private", job.Claim, snapFixture); w.Code != 409 {
		t.Fatalf("old policy was renewed: %d %s", w.Code, w.Body.String())
	}
	if next.active[job.Claim] == nil {
		t.Fatal("startup removed the old lease before a claim scan")
	}
}
