package server

// The #768 adoption of the shared terminal gate by the periodic sweep
// (archiveIssue) and the one-shot legacy import (importLegacyEnds): the
// bounded host read runs with no project or issue lock held, so a blocked
// Host A never stalls another issue's claim or business write, and every
// stale mark, decision, claim or reference change that lands during the
// read keeps A's data exactly as it is.

import (
	"context"
	"os"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// branchPRHost serves one open PR per branch: the shared fixture PR slot
// must not make issue B read issue A's closed delivery as its own prior
// PR.
type branchPRHost struct {
	*terminalGateHost
	prs map[string]p.PR
}

func (h *branchPRHost) Lookup(_ context.Context, _, branch string) (p.PR, error) {
	if pr, ok := h.prs[branch]; ok {
		return pr, nil
	}
	return h.fixture.pr, nil
}

// parkArchiveHost runs archiveIssue for one due issue in a goroutine and
// returns once its host read is parked at the gate, together with a
// channel the round closes when it finishes.
func parkArchiveHost(t *testing.T, s *Server, gh *terminalGateHost, m endMark) chan struct{} {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.archiveIssue(context.Background(), m)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for gh.entered.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if gh.entered.Load() == 0 {
		t.Fatal("host read never reached the gate")
	}
	return done
}

// waitDone waits until the parked round finished.
func waitDone(t *testing.T, done chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the parked round never finished")
	}
}

// A sweep round parked on issue A's host read never stalls the same
// project's other issue: B's business write and its next claim admission
// both complete while A waits, and once the host answers, A packs
// normally.
func TestArchiveSweepBlockedHostLeavesOtherIssueLive(t *testing.T) {
	t.Parallel()
	// The manual fixture keeps both issues claimable: B is claimed while
	// A's PR slot is still open, before A's delivery closes it.
	s, f, _, _ := setup(t, true)
	ja, ra := readyFor(t, s, "opaque", "one.txt")
	f.issues = append(f.issues, p.Issue{ID: "2", Title: "second", Body: "goal two"})
	jb, rb := readyFor(t, s, "2", "two.txt")
	if err := s.Finish(t.Context(), ja.Claim, ra); err != nil {
		t.Fatal(err)
	}
	if err := s.Act(t.Context(), p.Action{Project: "demo", Issue: ja.Issue.ID, Action: "approve", Head: ra.Head}); err != nil {
		t.Fatal(err)
	}
	logEvent(t, s, ja.Claim, "e1", "done", "final result", seed.head)
	// Due is reached by backdating the mark itself, never the server's
	// clock: the claim path judges waits and leases against real now.
	back := s.now().Add(-31 * 24 * time.Hour)
	s.markIssueEnd("demo", ja.Issue.ID, back)
	// The gated host parks only issue A's Get: List and every other
	// issue's read stay live, so the park proves A alone is blocked.
	gh := newTerminalGateHost(f)
	gh.onlyID = ja.Issue.ID
	host := &branchPRHost{terminalGateHost: gh, prs: map[string]p.PR{
		jb.Branch: {ID: "pr-b", Branch: jb.Branch, Head: rb.Head, Base: jb.Base},
	}}
	s.hosts["demo"] = host
	m, ok := s.readIssueEnd("demo", ja.Issue.ID)
	if !ok || !m.EndedAt.Equal(back) {
		t.Fatal("finished issue carries no backdated end mark")
	}

	done := parkArchiveHost(t, s, gh, m)

	// B's business write completes while A's host read is parked.
	if err := s.Log(t.Context(), jb.Claim, p.Event{ID: "b1", Agent: "w", Role: "worker", Kind: "talk", Text: "alive"}); err != nil {
		t.Fatal(err)
	}
	// And B is claimable in the same window: past its lease's expiry the
	// next Claim re-admits B under its own issue key while A still waits.
	s.now = func() time.Time { return time.Now().Add(ttl + 5*time.Second) }
	vj, err := s.Claim(t.Context())
	if err != nil || vj.Claim == "" || vj.Issue.ID != jb.Issue.ID {
		t.Fatalf("issue B never re-claimed behind A's parked host read: %+v %v", vj, err)
	}
	s.now = func() time.Time { return time.Now() }

	gh.releaseGate()
	waitDone(t, done)
	if onlineEventCount(t, s, "demo", ja.Issue.ID) != 0 {
		t.Fatal("issue A never packed after its host answered")
	}
	if _, ok := s.readIssueEnd("demo", ja.Issue.ID); !ok {
		t.Fatal("confirmed round withdrew the end mark")
	}
	_ = rb
	_ = jb
	_ = vj
}

// The host reports A reopened while the read is parked: the stale closed
// round withdraws the mark under the held authority and keeps every
// online record; nothing is packed against the reopened issue.
func TestArchiveSweepReopenDuringHostReadKeepsData(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	logEvent(t, s, j.Claim, "e1", "done", "final result", seed.head)
	// Due is reached by backdating the mark itself, never the server's
	// clock: the claim path judges waits and leases against real now.
	back := s.now().Add(-31 * 24 * time.Hour)
	s.markIssueEnd("demo", j.Issue.ID, back)
	// The gated host parks only issue A's Get: List and every other
	// issue's read stay live, so the park proves A alone is blocked.
	gh := newTerminalGateHost(f)
	gh.onlyID = j.Issue.ID
	s.hosts["demo"] = gh
	m, ok := s.readIssueEnd("demo", j.Issue.ID)
	if !ok || !m.EndedAt.Equal(back) {
		t.Fatal("finished issue carries no backdated end mark")
	}

	done := parkArchiveHost(t, s, gh, m)
	f.issues[0].Closed = false
	gh.releaseGate()
	waitDone(t, done)
	if _, ok := s.readIssueEnd("demo", j.Issue.ID); ok {
		t.Fatal("reopened issue kept its end mark")
	}
	if n := onlineEventCount(t, s, "demo", j.Issue.ID); n == 0 {
		t.Fatal("reopened issue lost its online events")
	}
}

// A claim lands on A while the read is parked: the phase-two lease
// re-validation refuses the stale closed result, the mark and every
// record stay, and nothing is packed under a live claim.
func TestArchiveSweepClaimDuringHostReadKeepsData(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	logEvent(t, s, j.Claim, "e1", "done", "final result", seed.head)
	// Due is reached by backdating the mark itself, never the server's
	// clock: the claim path judges waits and leases against real now.
	back := s.now().Add(-31 * 24 * time.Hour)
	s.markIssueEnd("demo", j.Issue.ID, back)
	// The gated host parks only issue A's Get: List and every other
	// issue's read stay live, so the park proves A alone is blocked.
	gh := newTerminalGateHost(f)
	gh.onlyID = j.Issue.ID
	s.hosts["demo"] = gh
	m, ok := s.readIssueEnd("demo", j.Issue.ID)
	if !ok || !m.EndedAt.Equal(back) {
		t.Fatal("finished issue carries no backdated end mark")
	}

	done := parkArchiveHost(t, s, gh, m)
	s.leases.Lock()
	s.active["sweep-claim"] = &lease{Job: p.Job{Claim: "sweep-claim",
		Project: p.Project{Name: "demo"}, Issue: p.Issue{ID: j.Issue.ID}},
		Until: s.now().Add(time.Hour)}
	s.leases.Unlock()
	gh.releaseGate()
	waitDone(t, done)
	if _, ok := s.readIssueEnd("demo", j.Issue.ID); !ok {
		t.Fatal("a stale result over a live claim withdrew the end mark")
	}
	if n := onlineEventCount(t, s, "demo", j.Issue.ID); n == 0 {
		t.Fatal("issue packed under a live claim")
	}
}

// The legacy import parked on the host read: a mark or a claim that
// arrives during the read never loses to the stale result — the round
// leaves the newer local fact exactly as it is. A still-unmarked issue is
// stamped once, under the re-validated authority.
func TestLegacyImportInterleavesKeepNewerFact(t *testing.T) {
	t.Parallel()
	t.Run("mark arrived during the read", func(t *testing.T) {
		s, f, _, _ := setup(t, false)
		j, _ := finishIssue(t, s, f)
		logEvent(t, s, j.Claim, "old1", "done", "legacy online record", seed.head)
		if err := os.Remove(s.endmarkPath("demo", j.Issue.ID)); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(s.iaDir("demo", j.Issue.ID)); err != nil {
			t.Fatal(err)
		}
		gh := newTerminalGateHost(f)
		s.hosts["demo"] = gh

		done := make(chan struct{})
		go func() {
			defer close(done)
			s.importLegacyEnds(t.Context())
		}()
		deadline := time.Now().Add(5 * time.Second)
		for gh.entered.Load() == 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if gh.entered.Load() == 0 {
			t.Fatal("legacy import never reached the host read")
		}
		// A timed mark appears while the read is parked: the unbound
		// phase two reports mark_changed and never stamps over it.
		later := s.now().Add(time.Minute)
		s.markIssueEnd("demo", j.Issue.ID, later)
		gh.releaseGate()
		waitDone(t, done)
		cur, ok := s.readIssueEnd("demo", j.Issue.ID)
		if !ok || !cur.EndedAt.Equal(later) {
			t.Fatalf("import disturbed a mark that arrived mid-read: %+v ok=%v", cur, ok)
		}
	})

	t.Run("claim arrived during the read", func(t *testing.T) {
		s, f, _, _ := setup(t, false)
		j, _ := finishIssue(t, s, f)
		logEvent(t, s, j.Claim, "old1", "done", "legacy online record", seed.head)
		if err := os.Remove(s.endmarkPath("demo", j.Issue.ID)); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(s.iaDir("demo", j.Issue.ID)); err != nil {
			t.Fatal(err)
		}
		gh := newTerminalGateHost(f)
		s.hosts["demo"] = gh

		done := make(chan struct{})
		go func() {
			defer close(done)
			s.importLegacyEnds(t.Context())
		}()
		deadline := time.Now().Add(5 * time.Second)
		for gh.entered.Load() == 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if gh.entered.Load() == 0 {
			t.Fatal("legacy import never reached the host read")
		}
		// The issue is claimed again while the read is parked: the stale
		// closed result must not stamp a mark over live ownership.
		s.leases.Lock()
		s.active["import-claim"] = &lease{Job: p.Job{Claim: "import-claim",
			Project: p.Project{Name: "demo"}, Issue: p.Issue{ID: j.Issue.ID}},
			Until: s.now().Add(time.Hour)}
		s.leases.Unlock()
		gh.releaseGate()
		waitDone(t, done)
		if _, ok := s.readIssueEnd("demo", j.Issue.ID); ok {
			t.Fatal("import stamped a mark over a live claim")
		}
	})

	t.Run("quiet read stamps once", func(t *testing.T) {
		s, f, _, _ := setup(t, false)
		j, _ := finishIssue(t, s, f)
		logEvent(t, s, j.Claim, "old1", "done", "legacy online record", seed.head)
		if err := os.Remove(s.endmarkPath("demo", j.Issue.ID)); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(s.iaDir("demo", j.Issue.ID)); err != nil {
			t.Fatal(err)
		}
		s.importLegacyEnds(t.Context())
		m, ok := s.readIssueEnd("demo", j.Issue.ID)
		if !ok || m.EndedAt.IsZero() {
			t.Fatalf("legacy closed decision not imported: %+v ok=%v", m, ok)
		}
	})
}
