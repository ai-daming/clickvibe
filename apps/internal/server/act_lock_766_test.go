package server

import (
	"context"
	"sync"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Issue #766: Act holds its issue's keyed lock, not the project merge guard.
// A Host call that blocks one issue's Act must not delay another issue's
// independent Act, while the boundaries that touch the shared merge lane,
// the target branch and the delivery drive stay serialized by the merge
// guard.

// gatingHost wraps a Host and can park specific entry points until a test
// releases them, simulating a slow remote.
type gatingHost struct {
	p.Host
	mu         sync.Mutex
	getGate    map[string]chan struct{}
	enteredGet map[string]int
	mergeMu    sync.Mutex
	mergeHeads []string
	mergeGate  map[string]chan struct{}
	prs        map[string]p.PR // per-branch PR snapshot; the inner fixture keeps one slot
}

func (h *gatingHost) blockGet(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.getGate == nil {
		h.getGate = map[string]chan struct{}{}
	}
	h.getGate[id] = make(chan struct{})
}

func (h *gatingHost) releaseGet(id string) {
	h.mu.Lock()
	ch := h.getGate[id]
	delete(h.getGate, id)
	h.mu.Unlock()
	if ch != nil {
		close(ch)
	}
}

func (h *gatingHost) entered(id string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.enteredGet[id]
}

func (h *gatingHost) Get(ctx context.Context, id string) (p.Issue, error) {
	h.mu.Lock()
	if h.enteredGet == nil {
		h.enteredGet = map[string]int{}
	}
	h.enteredGet[id]++
	ch := h.getGate[id]
	h.mu.Unlock()
	if ch != nil {
		<-ch
	}
	return h.Host.Get(ctx, id)
}

// Publish and Lookup keep a per-branch PR snapshot: the inner fixture holds
// a single PR slot, which a second issue's publication would overwrite.
func (h *gatingHost) Publish(ctx context.Context, i p.Issue, b, head, base, sum string) (p.PR, error) {
	pr, err := h.Host.Publish(ctx, i, b, head, base, sum)
	if err == nil {
		h.mu.Lock()
		if h.prs == nil {
			h.prs = map[string]p.PR{}
		}
		h.prs[pr.Branch] = pr
		h.mu.Unlock()
	}
	return pr, err
}

func (h *gatingHost) Lookup(ctx context.Context, id, branch string) (p.PR, error) {
	h.mu.Lock()
	pr, ok := h.prs[branch]
	h.mu.Unlock()
	if ok {
		return pr, nil
	}
	// Uncached branches (e.g. pre-creation probes) fall through to the
	// wrapped host.
	return h.Host.Lookup(ctx, id, branch)
}

func (h *gatingHost) blockMerge(head string) {
	h.mergeMu.Lock()
	defer h.mergeMu.Unlock()
	if h.mergeGate == nil {
		h.mergeGate = map[string]chan struct{}{}
	}
	h.mergeGate[head] = make(chan struct{})
}

func (h *gatingHost) releaseMerge(head string) {
	h.mergeMu.Lock()
	ch := h.mergeGate[head]
	delete(h.mergeGate, head)
	h.mergeMu.Unlock()
	if ch != nil {
		close(ch)
	}
}

func (h *gatingHost) Merge(ctx context.Context, pr p.PR) error {
	h.mergeMu.Lock()
	h.mergeHeads = append(h.mergeHeads, pr.Head)
	ch := h.mergeGate[pr.Head]
	h.mergeMu.Unlock()
	if ch != nil {
		<-ch
	}
	if err := h.Host.Merge(ctx, pr); err != nil {
		return err
	}
	h.mu.Lock()
	if cached, ok := h.prs[pr.Branch]; ok {
		cached.Merged = true
		h.prs[pr.Branch] = cached
	}
	h.mu.Unlock()
	return nil
}

func (h *gatingHost) reachedHeads() []string {
	h.mergeMu.Lock()
	defer h.mergeMu.Unlock()
	return append([]string(nil), h.mergeHeads...)
}

// mergeWaiters reports how many goroutines are currently parked on the
// project's merge guard. It reads the guard's own waiter queue, so a test
// can confirm a waiter truly sits on the guard instead of guessing from
// wall-clock timing.
func mergeWaiters(s *Server, project string) int {
	l := s.pl(project)
	l.merge.mu.Lock()
	defer l.merge.mu.Unlock()
	return len(l.merge.waiters)
}

// TestActIndependentIssuesHostWait: while issue A's Act waits inside a
// blocked Host.Get, issue B's human reply — and read-only queries — must
// complete independently.
func TestActIndependentIssuesHostWait(t *testing.T) {
	s, f, pr, _ := setup(t, true)
	ctx := t.Context()
	f.issues = append(f.issues, p.Issue{ID: "2", Title: "second", Body: "goal two"})
	g := &gatingHost{Host: f}
	g.blockGet("opaque")
	s.hosts[pr.Name] = g

	aDone := make(chan error, 1)
	go func() {
		aDone <- s.Act(ctx, p.Action{Action: "pause", Project: pr.Name, Issue: "opaque",
			Source: "web", Actor: "web:basic:alice", RequestID: "req-a"})
	}()
	waitFor(t, "condition", func() bool {
		return g.entered("opaque") > 0
	})

	// Read-only queries keep working while A waits on the Host. (Item for
	// A itself reads through the same blocked Host call; the query on B
	// shows the read path takes no Act lock.)
	if _, err := s.Item(ctx, pr.Name, "2"); err != nil {
		t.Fatalf("read-only Item must not wait behind Act's Host call: %v", err)
	}

	bDone := make(chan error, 1)
	go func() {
		bDone <- s.Act(ctx, p.Action{Action: "reply", Project: pr.Name, Issue: "2", Text: "请补充测试",
			Source: "web", Actor: "web:basic:alice", RequestID: "req-b"})
	}()
	select {
	case err := <-bDone:
		if err != nil {
			t.Fatalf("independent issue reply must not wait behind A's Host call: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("issue B's reply was delayed by issue A's blocked Host.Get")
	}
	if len(f.comments["2"]) == 0 {
		t.Fatalf("issue B's reply comment must be recorded: %+v", f.comments)
	}

	g.releaseGet("opaque")
	select {
	case err := <-aDone:
		if err != nil {
			t.Fatalf("issue A pause failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("issue A's Act did not finish after the Host.Get was released")
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "paused" {
		t.Fatalf("issue A must end paused: %+v", d)
	}
}

// TestActSameIssueSerializes: a second human decision on the same issue
// queues behind the first one's Host wait and applies in order — the
// cancelled hold wins, never the reverse.
func TestActSameIssueSerializes(t *testing.T) {
	s, f, pr, _ := setup(t, true)
	ctx := t.Context()
	g := &gatingHost{Host: f}
	g.blockGet("opaque")
	s.hosts[pr.Name] = g

	aDone := make(chan error, 1)
	go func() {
		aDone <- s.Act(ctx, p.Action{Action: "pause", Project: pr.Name, Issue: "opaque",
			Source: "web", Actor: "web:basic:alice", RequestID: "req-a"})
	}()
	waitFor(t, "condition", func() bool {
		return g.entered("opaque") > 0
	})
	bDone := make(chan error, 1)
	go func() {
		bDone <- s.Act(ctx, p.Action{Action: "cancel", Project: pr.Name, Issue: "opaque", Text: "不做了",
			Source: "web", Actor: "web:basic:alice", RequestID: "req-b"})
	}()
	// The waiter must be parked on the same key object, not bypass it.
	waitFor(t, "B to queue on the issue key", func() bool {
		return s.keyLocks.refs(lockKey{project: pr.Name, kind: lockKindIssue, id: "opaque"}) == 2
	})
	select {
	case err := <-bDone:
		t.Fatalf("cancel must wait behind the paused decision: %v", err)
	case <-time.After(150 * time.Millisecond):
	}

	g.releaseGet("opaque")
	for _, ch := range []chan error{aDone, bDone} {
		select {
		case err := <-ch:
			if err != nil {
				t.Fatalf("serialized decisions failed: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("queued decision did not finish after release")
		}
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "cancelled" {
		t.Fatalf("the later cancel must win: %+v", d)
	}
}

// TestActApproveHoldsMergeGuard: while issue A's approval is inside the
// merge write, issue B's approval — a delivery-entering boundary — must wait
// on the project merge guard, so the lane and target branch stay serialized.
func TestActApproveHoldsMergeGuard(t *testing.T) {
	s, f, pr, _ := setup(t, true)
	ctx := t.Context()
	// Install the gating host from the start: its Publish/Lookup keep the
	// per-branch PR snapshots the two deliveries need (the inner fixture
	// holds a single PR slot).
	g := &gatingHost{Host: f}
	s.hosts[pr.Name] = g
	j1, r1 := readyFor(t, s, "opaque", "one.txt")
	if err := s.Finish(ctx, j1.Claim, r1); err != nil {
		t.Fatal(err)
	}
	f.issues = append(f.issues, p.Issue{ID: "2", Title: "second", Body: "goal two"})
	j2, r2 := readyFor(t, s, "2", "two.txt")
	if err := s.Finish(ctx, j2.Claim, r2); err != nil {
		t.Fatal(err)
	}
	g.blockMerge(r1.Head)
	// Merge parks unconditionally on its gate, so any test failure before
	// the explicit release would otherwise leave A blocked forever (and
	// leak a goroutine into later subtests with -count>1). Make the release
	// idempotent-safe: if the test already released, this is a no-op.
	defer g.releaseMerge(r1.Head)
	// One bounded timer covers the whole concurrent phase — both approvals
	// running, the pre-release observations, the release, and the final
	// collection — measured from the moment it starts, not from the
	// release. Every path, including a failing assertion, unblocks through
	// the result channels or the deferred release; the timer only fires on
	// an actual hang beyond that budget.
	dead := time.NewTimer(30 * time.Second)
	defer dead.Stop()
	// waitDead polls an observable condition under the same 30s budget,
	// instead of stacking short waitFor deadlines on top of it.
	waitDead := func(desc string, ok func() bool) {
		if ok() {
			return
		}
		for {
			select {
			case <-dead.C:
				t.Fatalf("%s was not observed within the 30s budget", desc)
			case <-time.After(10 * time.Millisecond):
			}
			if ok() {
				return
			}
		}
	}

	aDone := make(chan error, 1)
	go func() {
		aDone <- s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: "opaque", Head: r1.Head,
			Source: "web", Actor: "web:basic:alice", RequestID: "req-a"})
	}()
	waitDead("A reaching the merge write with head "+r1.Head, func() bool {
		heads := g.reachedHeads()
		return g.entered("opaque") > 0 && len(heads) == 1 && heads[0] == r1.Head
	})

	bDone := make(chan error, 1)
	go func() {
		bDone <- s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: "2", Head: r2.Head,
			Source: "web", Actor: "web:basic:alice", RequestID: "req-b"})
	}()
	select {
	case err := <-bDone:
		t.Fatalf("second approval must wait on the merge guard while A is inside the merge write: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	// The guard's waiter queue proves B is parked exactly on the merge
	// guard; the heads snapshot proves B has not written ahead of A.
	waitDead("B parking on the merge guard", func() bool {
		return mergeWaiters(s, pr.Name) == 1
	})
	if heads := g.reachedHeads(); len(heads) != 1 {
		t.Fatalf("issue B must not reach the merge write before A leaves the guard: %+v", heads)
	}

	g.releaseMerge(r1.Head)
	// The guard hands the permit to B, the queue's head waiter. Collect both
	// approval results directly — no wall-clock guess on intermediate I/O —
	// then assert the observed merge order below.
	for i, ch := range []chan error{aDone, bDone} {
		select {
		case err := <-ch:
			if err != nil {
				t.Fatalf("approval %d failed: %v", i+1, err)
			}
		case <-dead.C:
			t.Fatal("concurrent approval phase did not finish within its 30s budget")
		}
	}
	heads := g.reachedHeads()
	if len(heads) != 2 || heads[0] != r1.Head || heads[1] != r2.Head {
		t.Fatalf("merges must land as A then B: %+v", heads)
	}
	if f.merges != 2 {
		t.Fatalf("both candidates must land in order: %+v", f)
	}
}
