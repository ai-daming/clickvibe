package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// leaseServer builds the smallest Server a lease persists under: the
// leases/tmp/artifacts roots plus live claims on the frozen fakeClock, so
// expiry only moves when a test moves it.
func leaseServer(t *testing.T) (*Server, *fakeClock, string) {
	t.Helper()
	root := t.TempDir()
	clock := newClock()
	s := &Server{root: root, now: clock.Now, active: map[string]*lease{}}
	for _, dir := range []string{"leases", "tmp", "artifacts"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return s, clock, root
}

// demoLease mints one live claim: its own token, its own issue, expiry one
// ttl past the frozen clock.
func demoLease(clock *fakeClock, claim, issue string) *lease {
	return &lease{
		Job: p.Job{
			Claim:   claim,
			Project: p.Project{Name: "demo"},
			Issue:   p.Issue{ID: issue},
		},
		Until: clock.Now().Add(ttl).UTC(),
	}
}

func persistInitial(t *testing.T, s *Server, ls ...*lease) {
	t.Helper()
	for _, l := range ls {
		if err := s.persist(l); err != nil {
			t.Fatalf("initial persist of %s: %v", l.Job.Claim, err)
		}
	}
}

func leaseBytes(t *testing.T, root, claim string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, "leases", claim+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func persistedLease(t *testing.T, root, claim string) lease {
	t.Helper()
	var l lease
	if err := json.Unmarshal(leaseBytes(t, root, claim), &l); err != nil {
		t.Fatal(err)
	}
	return l
}

func leaseJSON(t *testing.T, l lease) []byte {
	t.Helper()
	data, err := json.Marshal(l)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// TestLeasePersistenceIsolatesClaims: a slow durable write behind claim A
// must never delay claim B's heartbeat or the in-memory state reads, and A
// still completes once its disk answers.
func TestLeasePersistenceIsolatesClaims(t *testing.T) {
	s, clock, _ := leaseServer(t)
	a := demoLease(clock, "claim-aaaa", "ISSUE-A")
	b := demoLease(clock, "claim-bbbb", "ISSUE-B")
	s.active[a.Job.Claim] = a
	s.active[b.Job.Claim] = b
	persistInitial(t, s, a, b)
	h := execH(s)

	entered := make(chan struct{})
	s.beforePersistLease = func(l *lease) error {
		if l.Job.Claim != a.Job.Claim {
			return nil
		}
		close(entered)
		// Exactly one second: long enough that a shared write path must
		// push B's tick past any reasonable deadline, short enough that a
		// RED run cannot hang the suite.
		time.Sleep(time.Second)
		return nil
	}

	done := make(chan error, 1)
	go func() { done <- s.tick(t.Context(), a.Job.Claim, runnerIdentity{}) }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("claim A tick never reached its persist")
	}

	start := time.Now()
	if _, ok := s.leaseSnapshot(b.Job.Claim); !ok {
		t.Fatal("claim B state read missed its live lease")
	}
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Errorf("claim B state read took %v while claim A's write was pending; want <500ms", d)
	}
	if w := tickPost(h, "private", b.Job.Claim, ""); w.Code != http.StatusOK {
		t.Errorf("claim B tick status = %d, want 200", w.Code)
	}
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Errorf("claim B state read and tick took %v while claim A's write was pending; want <500ms", d)
	} else {
		t.Logf("claim B state read and HTTP tick took %s during A's one-second write delay", d)
	}

	select {
	case err := <-done:
		t.Errorf("claim A completed before B's read and tick could be observed during the delay: %v", err)
	default:
		if err := <-done; err != nil {
			t.Errorf("claim A tick eventually failed: %v", err)
		}
	}
}

// TestLeasePersistenceSerializesClaim: everything one claim serves
// concurrently — heartbeats and issued requirement versions — must end up
// on disk exactly as memory holds it, every version present, one shared
// expiry, and never two persists of the same claim in flight at once.
func TestLeasePersistenceSerializesClaim(t *testing.T) {
	s, clock, root := leaseServer(t)
	l := demoLease(clock, "claim-cccc", "ISSUE-C")
	base := p.Issue{ID: l.Job.Issue.ID, Title: "requirement", Body: "base"}
	l.Job.Digest = p.Digest(base)
	s.active[l.Job.Claim] = l
	persistInitial(t, s, l)
	clock.Add(time.Second)
	h := execH(s)

	var cur, peak atomic.Int32
	s.beforePersistLease = func(hooked *lease) error {
		if hooked.Job.Claim != l.Job.Claim {
			return nil
		}
		n := cur.Add(1)
		for {
			old := peak.Load()
			if n <= old || peak.CompareAndSwap(old, n) {
				break
			}
		}
		time.Sleep(2 * time.Millisecond) // widen every entry's overlap window
		cur.Add(-1)
		return nil
	}

	const n = 12
	digests := make([]string, 0, n)
	for i := range n {
		edited := p.Issue{ID: base.ID, Title: base.Title, Body: fmt.Sprintf("edit-%02d", i)}
		d := p.Digest(edited)
		if d == l.Job.Digest || slices.Contains(digests, d) {
			t.Fatalf("edited issue %d did not produce a fresh distinct digest", i)
		}
		digests = append(digests, d)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 2*n)
	for i := range n {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			if w := tickPost(h, "private", l.Job.Claim, ""); w.Code != http.StatusOK {
				errs <- fmt.Errorf("tick %d: status %d, want 200", i, w.Code)
			}
		}(i)
		go func(i int) {
			defer wg.Done()
			edited := p.Issue{ID: base.ID, Title: base.Title, Body: fmt.Sprintf("edit-%02d", i)}
			if err := s.recordIssuedVersion(l.Job.Claim, l.Job, edited); err != nil {
				errs <- fmt.Errorf("version %d: %w", i, err)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}

	if overlapping := peak.Load(); overlapping != 1 {
		t.Errorf("claim's persist hook overlapped %d entries at peak; want serialized entry (max 1)", overlapping)
	}

	mem, ok := s.leaseSnapshot(l.Job.Claim)
	if !ok {
		t.Fatal("claim lease missing after concurrent traffic")
	}
	if !mem.Until.Equal(clock.Now().Add(ttl).UTC()) {
		t.Errorf("claim expiry = %v, want the frozen-clock ttl %v", mem.Until, clock.Now().Add(ttl).UTC())
	}
	sorted := slices.Clone(mem.IssuedDigests)
	slices.Sort(sorted)
	want := slices.Clone(digests)
	slices.Sort(want)
	if !slices.Equal(sorted, want) {
		t.Errorf("memory issued versions = %v, want exactly the 12 edited digests %v", sorted, want)
	}

	disk := persistedLease(t, root, l.Job.Claim)
	if !disk.Until.Equal(mem.Until) {
		t.Errorf("persisted expiry = %v, memory expiry = %v; disk must match memory", disk.Until, mem.Until)
	}
	sortedDisk := slices.Clone(disk.IssuedDigests)
	slices.Sort(sortedDisk)
	if !slices.Equal(sortedDisk, want) {
		t.Errorf("persisted issued versions = %v, want exactly the 12 edited digests %v", sortedDisk, want)
	}
	if !bytes.Equal(leaseJSON(t, disk), leaseJSON(t, mem)) {
		t.Error("persisted lease diverges from memory")
	}
}

// TestLeasePersistenceFailure: a claim whose durable write fails must keep
// its disk and committed memory unchanged after a failed renewal or
// member registration, report the cause on tick, and leave B operational.
func TestLeasePersistenceFailure(t *testing.T) {
	s, clock, root := leaseServer(t)
	a := demoLease(clock, "claim-dddd", "ISSUE-A")
	a.Bound = map[string]string{"existing": "worker"}
	b := demoLease(clock, "claim-eeee", "ISSUE-B")
	s.active[a.Job.Claim] = a
	s.active[b.Job.Claim] = b
	persistInitial(t, s, a, b)
	h := execH(s)

	beforeBytes := leaseBytes(t, root, a.Job.Claim)
	beforeMem, ok := s.leaseSnapshot(a.Job.Claim)
	if !ok {
		t.Fatal("claim A lease missing before the failing writes")
	}

	fail := errors.New("injected lease persist failure")
	s.beforePersistLease = func(l *lease) error {
		if l.Job.Claim == a.Job.Claim {
			return fail
		}
		return nil
	}

	beforeJSON := leaseJSON(t, beforeMem)
	clock.Add(time.Second)
	// Failed tick: refused with a diagnostic, and nothing moved.
	w := tickPost(h, "private", a.Job.Claim, "")
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("claim A tick status = %d, want 422", w.Code)
	}
	if !strings.Contains(w.Body.String(), fail.Error()) {
		t.Errorf("claim A tick diagnostic %q does not carry the persist failure cause %q", w.Body.String(), fail.Error())
	}
	afterTick, ok := s.leaseSnapshot(a.Job.Claim)
	if !ok {
		t.Fatal("claim A lease vanished after its failed tick")
	}
	if !bytes.Equal(beforeJSON, leaseJSON(t, afterTick)) {
		t.Error("claim A memory moved after its tick's persist failed; the failed write must not publish")
	}
	if !bytes.Equal(beforeBytes, leaseBytes(t, root, a.Job.Claim)) {
		t.Error("claim A disk bytes changed after its tick's persist failed")
	}

	// The candidate updates an existing map, so a shallow copy would
	// leak this member into the committed state even if publication fails.
	s.bindRegisteredMember(a.Job.Claim, p.Event{Agent: "new-member", Role: "worker"})
	afterBinding, ok := s.leaseSnapshot(a.Job.Claim)
	if !ok || !bytes.Equal(beforeJSON, leaseJSON(t, afterBinding)) {
		t.Error("claim A memory moved after the failed member registration")
	}
	if !bytes.Equal(beforeBytes, leaseBytes(t, root, a.Job.Claim)) {
		t.Error("claim A disk bytes changed after the failed member registration")
	}

	// Claim B keeps ticking through A's persistent write failure.
	if w := tickPost(h, "private", b.Job.Claim, ""); w.Code != http.StatusOK {
		t.Fatalf("claim B tick status = %d while claim A's writes fail; want 200", w.Code)
	}
	if !bytes.Equal(beforeBytes, leaseBytes(t, root, a.Job.Claim)) {
		t.Error("claim A disk bytes changed although only claim B ticked successfully")
	}
}
