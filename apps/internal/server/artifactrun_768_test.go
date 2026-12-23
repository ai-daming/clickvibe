package server

// The manual artifact cleanup under the shared terminal gate (#768): the
// one bounded host read runs with no project or issue lock held, so the
// same project's business writes and claims complete while A verifies;
// and a stale cycle, a decision that turned non-terminal, a re-claim or a
// new formal reference landing during the read, or a failing host, keeps
// every record of A — nothing is reclaimed against a newer local fact.

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// setupTwoIssues binds one project with two ordinary issues, finishes the
// first ("opaque") so it carries a timed end mark, and leaves the second
// ("beta") claimable.
func setupTwoIssues(t *testing.T) (*Server, *fixture, p.Job, endMark, string) {
	t.Helper()
	d := testRepo(t)
	project := p.Project{Name: "demo", Kind: "local", Path: d, Base: "main"}
	f := &fixture{issues: []p.Issue{{ID: "opaque", Title: "work", Body: "goal"}}, base: seed.base}
	root := t.TempDir()
	s, err := New(root, []p.Project{project}, map[string]p.Host{"demo": f}, false)
	if err != nil {
		t.Fatal(err)
	}
	j, _ := finishIssue(t, s, f)
	// Drop the fixture's merged PR memory: otherwise B's claim would read
	// A's merged PR as its own closed prior work and park needs_input.
	f.pr = p.PR{}
	// The second issue joins after enrollment, so its CreatedAt sits past
	// the watermark and a fresh claim can admit it while A verifies.
	f.issues = append(f.issues, p.Issue{ID: "beta", Title: "next", Body: "goal", CreatedAt: s.now().UTC()})
	m, ok := s.readIssueEnd("demo", j.Issue.ID)
	if !ok || m.EndedAt.IsZero() {
		t.Fatal("finished issue carries no timed end mark")
	}
	return s, f, j, m, root
}

// cleanupGateHost gates only the ended issue's host read, so the claim
// scan for the other issue passes through while A verifies.
type cleanupGateHost struct {
	*fixture
	issue   string
	gate    chan struct{}
	entered atomic.Int64
	once    sync.Once
}

func newCleanupGateHost(f *fixture, issue string) *cleanupGateHost {
	return &cleanupGateHost{fixture: f, issue: issue, gate: make(chan struct{})}
}

func (h *cleanupGateHost) releaseGate() {
	h.once.Do(func() { close(h.gate) })
}

func (h *cleanupGateHost) Get(ctx context.Context, id string) (p.Issue, error) {
	if id != h.issue {
		return h.fixture.Get(ctx, id)
	}
	h.entered.Add(1)
	<-h.gate
	return h.fixture.Get(ctx, id)
}

// cleanupAtGate runs ExecuteArtifactCleanup for the ended issue in a
// second goroutine, waits until its host read is parked at the gate, and
// releases it when the test finishes: the test mutates durable state
// while A verifies, then the deferred release unblocks the round.
func cleanupAtGate(t *testing.T, s *Server, gh *cleanupGateHost, issue string) {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		_, err := s.ExecuteArtifactCleanup(context.Background(), "demo", issue)
		done <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for gh.entered.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if gh.entered.Load() == 0 {
		t.Fatal("cleanup never reached the host read")
	}
	t.Cleanup(func() {
		gh.releaseGate()
		if err := <-done; err != nil {
			t.Errorf("cleanup after confirm: %v", err)
		}
	})
}

// cleanup768ExpiredArtifact stores a temporary artifact old enough to be
// reclaimable and returns its digest.
func cleanup768ExpiredArtifact(t *testing.T, s *Server, j p.Job) (string, string) {
	t.Helper()
	body := strings.Repeat("cleanup768-", 40)
	digest := putArtifact(t, s, "demo", j.Issue.ID, "temporary/concurrent.log", body)
	if err := s.Log(t.Context(), j.Claim, pEventArtifact(digest, "temporary/concurrent.log")); err != nil {
		t.Fatal(err)
	}
	// Capture the base eagerly: the shared terminal gate may withdraw the
	// mark mid-round, and a lazy re-read would fail inside server code.
	base := ret640Base(t, s)
	s.now = func() time.Time { return base.Add(31 * day) }
	return digest, body
}

// While A's manual cleanup waits at its remote verification, the same
// project's other business flows keep working: beta can be claimed and
// its team can write events. After the host answers, A's own cleanup
// completes normally.
func TestCleanup768HostReadPermitsSameProjectClaimAndWrite(t *testing.T) {
	t.Parallel()
	s, f, j, _, _ := setupTwoIssues(t)
	digest, body := cleanup768ExpiredArtifact(t, s, j)
	gh := newCleanupGateHost(f, j.Issue.ID)
	s.hosts["demo"] = gh
	cleanupAtGate(t, s, gh, j.Issue.ID)

	// B claims the second issue and writes an event while A verifies.
	b, err := s.Claim(t.Context())
	if err != nil || b.Claim == "" || b.Issue.ID != "beta" {
		t.Fatalf("same-project claim blocked by A's verification: %+v %v", b, err)
	}
	if err := s.Log(t.Context(), b.Claim, p.Event{ID: "b1", Agent: "w", Role: "worker", Kind: "note", Text: "write during verify"}); err != nil {
		t.Fatalf("same-project write blocked by A's verification: %v", err)
	}

	gh.releaseGate()
	run := <-waitCleanupRecord(t, s, j.Issue.ID)
	if run.State != "completed" {
		t.Fatalf("cleanup record: %+v", run)
	}
	if e := ret640Entry(t, run, digest); e.ReleasedBytes != int64(len(body)) {
		t.Fatalf("expired artifact not reclaimed: %+v", e)
	}
}

// A stale closed result can never act on a cycle that moved on: a new end
// time written while the host read is in flight makes both passes
// disagree and the whole round is refused with every record kept.
func TestCleanup768StaleCycleKeepsRecords(t *testing.T) {
	t.Parallel()
	s, f, j, m, _ := setupTwoIssues(t)
	_ = m
	digest, _ := cleanup768ExpiredArtifact(t, s, j)
	gh := newCleanupGateHost(f, j.Issue.ID)
	s.hosts["demo"] = gh
	done := make(chan error, 1)
	go func() { _, err := s.ExecuteArtifactCleanup(context.Background(), "demo", j.Issue.ID); done <- err }()
	deadline := time.Now().Add(5 * time.Second)
	for gh.entered.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if gh.entered.Load() == 0 {
		t.Fatal("cleanup never reached the host read")
	}
	// A re-delivery opened a new cycle: the end mark moved.
	if err := s.atomicWrite(s.endmarkPath("demo", j.Issue.ID), endMark{"demo", j.Issue.ID, m.EndedAt.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	gh.releaseGate()
	if err := <-done; err == nil {
		t.Fatal("stale cycle cleanup succeeded")
	}
	if _, err := os.Stat(filepath.Join(s.artifactDir("demo", j.Issue.ID), digest)); err != nil {
		t.Fatalf("stale cycle round reclaimed the artifact: %v", err)
	}
	cur, ok := s.readIssueEnd("demo", j.Issue.ID)
	if !ok || !cur.EndedAt.Equal(m.EndedAt.Add(time.Hour)) {
		t.Fatalf("new cycle end mark disturbed: %+v ok=%v", cur, ok)
	}
}

// A decision that turned non-terminal during the host read withdraws the
// mark under the held authority and refuses the round without touching
// any artifact.
func TestCleanup768DecisionTurnedNonTerminalKeepsRecords(t *testing.T) {
	t.Parallel()
	s, f, j, _, _ := setupTwoIssues(t)
	digest, _ := cleanup768ExpiredArtifact(t, s, j)
	gh := newCleanupGateHost(f, j.Issue.ID)
	s.hosts["demo"] = gh
	done := make(chan error, 1)
	go func() {
		_, err := s.ExecuteArtifactCleanup(context.Background(), "demo", j.Issue.ID)
		done <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for gh.entered.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if gh.entered.Load() == 0 {
		t.Fatal("cleanup never reached the host read")
	}
	// The decision goes on hold while A verifies.
	ret640SaveDecision(t, s, func(d *decision) { d.Hold = "paused" })
	gh.releaseGate()
	if err := <-done; err == nil || !strings.Contains(err.Error(), "not terminal") {
		t.Fatalf("cleanup succeeded over a paused decision: %v", err)
	}
	if _, err := os.Stat(filepath.Join(s.artifactDir("demo", j.Issue.ID), digest)); err != nil {
		t.Fatalf("non-terminal round reclaimed the artifact: %v", err)
	}
	if _, ok := s.readIssueEnd("demo", j.Issue.ID); ok {
		t.Fatal("end mark not withdrawn for the non-terminal decision")
	}
}

// A claim that arrived while the host read was in flight makes the issue
// active again: the round is refused and nothing is reclaimed.
func TestCleanup768LeaseArrivedDuringReadKeepsRecords(t *testing.T) {
	t.Parallel()
	s, f, j, _, _ := setupTwoIssues(t)
	digest, _ := cleanup768ExpiredArtifact(t, s, j)
	gh := newCleanupGateHost(f, j.Issue.ID)
	s.hosts["demo"] = gh
	done := make(chan error, 1)
	go func() { _, err := s.ExecuteArtifactCleanup(context.Background(), "demo", j.Issue.ID); done <- err }()
	deadline := time.Now().Add(5 * time.Second)
	for gh.entered.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	// The issue is re-claimed during the read.
	s.leases.Lock()
	s.active["ghost"] = &lease{Job: p.Job{Project: p.Project{Name: "demo"}, Issue: p.Issue{ID: j.Issue.ID}, Claim: "ghost"}, Until: s.now().Add(ttl)}
	s.leases.Unlock()
	gh.releaseGate()
	if err := <-done; err == nil {
		t.Fatal("cleanup succeeded over a re-claimed issue")
	}
	if _, err := os.Stat(filepath.Join(s.artifactDir("demo", j.Issue.ID), digest)); err != nil {
		t.Fatalf("re-claimed issue lost its artifact: %v", err)
	}
	s.leases.Lock()
	delete(s.active, "ghost")
	s.leases.Unlock()
}

// A formal reference that arrived during the host read makes the durable
// decision's revision move while A verifies: the gate refuses the round
// conservatively — the referenced content survives untouched, and the
// next round re-plans against the newer authority.
func TestCleanup768NewReferenceDuringReadBlocksReclaim(t *testing.T) {
	t.Parallel()
	s, f, j, _, _ := setupTwoIssues(t)
	digest, body := cleanup768ExpiredArtifact(t, s, j)
	gh := newCleanupGateHost(f, j.Issue.ID)
	s.hosts["demo"] = gh
	done := make(chan error, 1)
	go func() { _, err := s.ExecuteArtifactCleanup(t.Context(), "demo", j.Issue.ID); done <- err }()
	deadline := time.Now().Add(5 * time.Second)
	for gh.entered.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if gh.entered.Load() == 0 {
		t.Fatal("cleanup never reached the host read")
	}
	ret640SaveDecision(t, s, func(d *decision) {
		d.Rounds = append(d.Rounds, p.Review{Round: 1, Decision: "approve", Message: "late", Object: "x", ObjectDigest: digest})
	})
	gh.releaseGate()
	if err := <-done; err == nil || !strings.Contains(err.Error(), "changed while verifying") {
		t.Fatalf("reference round not refused: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(s.artifactDir("demo", j.Issue.ID), digest))
	if err != nil || string(got) != body {
		t.Fatalf("referenced artifact lost or altered: %v", err)
	}
}

// A failing host keeps every record: the round is refused with a
// redactable diagnostic and nothing is reclaimed.
func TestCleanup768HostFailureKeepsRecords(t *testing.T) {
	t.Parallel()
	s, f, j, _, _ := setupTwoIssues(t)
	digest, _ := cleanup768ExpiredArtifact(t, s, j)
	// A host whose Get always fails: the round must refuse with a
	// redactable diagnostic and keep every record.
	s.hosts["demo"] = hostGetFails{fixture: f}
	runsBefore := len(s.ArtifactRetentionRuns("demo", j.Issue.ID))
	_, err := s.ExecuteArtifactCleanup(context.Background(), "demo", j.Issue.ID)
	if err == nil || !strings.Contains(err.Error(), "verify issue state") {
		t.Fatalf("host failure diagnostic: %v", err)
	}
	if _, err := os.Stat(filepath.Join(s.artifactDir("demo", j.Issue.ID), digest)); err != nil {
		t.Fatalf("failed verification round reclaimed the artifact: %v", err)
	}
	if got := len(s.ArtifactRetentionRuns("demo", j.Issue.ID)); got != runsBefore {
		t.Fatalf("failed round wrote an execution record: %d -> %d", runsBefore, got)
	}
}

// hostGetFails always fails the bounded host read; the fixture methods
// stay live for the rest of the round.
type hostGetFails struct{ *fixture }

func (h hostGetFails) Get(context.Context, string) (p.Issue, error) {
	return p.Issue{}, context.DeadlineExceeded
}

// waitCleanupRecord polls until the issue's newest execution record is
// terminal (completed or failed) and returns it, so the goroutine's save
// is visible without sleeping a fixed amount.
func waitCleanupRecord(t *testing.T, s *Server, issue string) <-chan p.CleanupBatch {
	t.Helper()
	ch := make(chan p.CleanupBatch, 1)
	go func() {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			runs := s.ArtifactRetentionRuns("demo", issue)
			if n := len(runs); n > 0 {
				last := runs[n-1]
				if last.State == "completed" || last.State == "failed" {
					ch <- last
					return
				}
			}
			time.Sleep(time.Millisecond)
		}
		ch <- p.CleanupBatch{}
	}()
	return ch
}

// An end mark that exists but cannot be read is never collapsed into an
// absent one: the manual entry refuses up front with the bounded cause
// and keeps every artifact and record.
func TestCleanup768CorruptMarkBeforeVerificationKeepsRecords(t *testing.T) {
	t.Parallel()
	s, _, j, _, _ := setupTwoIssues(t)
	digest, _ := cleanup768ExpiredArtifact(t, s, j)
	if err := os.WriteFile(s.endmarkPath("demo", j.Issue.ID), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	runsBefore := len(s.ArtifactRetentionRuns("demo", j.Issue.ID))
	_, err := s.ExecuteArtifactCleanup(t.Context(), "demo", j.Issue.ID)
	if err == nil || !strings.Contains(err.Error(), "decode end mark") {
		t.Fatalf("corrupt mark diagnostic: %v", err)
	}
	if _, err := os.Stat(filepath.Join(s.artifactDir("demo", j.Issue.ID), digest)); err != nil {
		t.Fatalf("corrupt-mark round reclaimed the artifact: %v", err)
	}
	if got := len(s.ArtifactRetentionRuns("demo", j.Issue.ID)); got != runsBefore {
		t.Fatalf("corrupt-mark round wrote an execution record: %d -> %d", runsBefore, got)
	}
}

// A mark that turns unreadable while the host read is in flight makes the
// gate's second pass refuse instead of collapsing into "changed": the
// round reports the cause and keeps every record.
func TestCleanup768CorruptMarkDuringHostReadKeepsRecords(t *testing.T) {
	t.Parallel()
	s, f, j, _, _ := setupTwoIssues(t)
	digest, _ := cleanup768ExpiredArtifact(t, s, j)
	gh := newCleanupGateHost(f, j.Issue.ID)
	s.hosts["demo"] = gh
	done := make(chan error, 1)
	go func() { _, err := s.ExecuteArtifactCleanup(t.Context(), "demo", j.Issue.ID); done <- err }()
	deadline := time.Now().Add(5 * time.Second)
	for gh.entered.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if gh.entered.Load() == 0 {
		t.Fatal("cleanup never reached the host read")
	}
	// The mark's document is corrupted while A verifies the remote.
	if err := os.WriteFile(s.endmarkPath("demo", j.Issue.ID), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	gh.releaseGate()
	if err := <-done; err == nil || !strings.Contains(err.Error(), "decode end mark") {
		t.Fatalf("unreadable-mark round diagnostic: %v", err)
	}
	if _, err := os.Stat(filepath.Join(s.artifactDir("demo", j.Issue.ID), digest)); err != nil {
		t.Fatalf("unreadable-mark round reclaimed the artifact: %v", err)
	}
	if runs := s.ArtifactRetentionRuns("demo", j.Issue.ID); len(runs) > 0 && runs[len(runs)-1].State == "failed" {
		t.Fatalf("unreadable-mark round wrote an execution record: %+v", runs[len(runs)-1])
	}
}
