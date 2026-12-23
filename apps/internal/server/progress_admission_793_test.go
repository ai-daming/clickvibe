package server

// #793 progress delivery: the async progress card must read the issue's
// current admission through a live bounded context — a cancelled context
// fails every read and silently freezes the claim-time snapshot. The live
// read runs only where the render consults admission; lease-priority cards
// cost no platform read; a failed read renders uncertainty without an
// automatic promise or a stale exclusion.

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// ctxAwareHost wraps the fixture host and fails every Get whose context is
// already cancelled or expired, recording how often a live context arrived.
type ctxAwareHost struct {
	p.Host
	mu      sync.Mutex
	lastErr error
	live    int
}

func (h *ctxAwareHost) Get(ctx context.Context, id string) (p.Issue, error) {
	if err := ctx.Err(); err != nil {
		h.mu.Lock()
		h.lastErr = err
		h.mu.Unlock()
		return p.Issue{}, err
	}
	h.mu.Lock()
	h.live++
	h.mu.Unlock()
	return h.Host.Get(ctx, id)
}

func (h *ctxAwareHost) liveGets() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.live
}

func (h *ctxAwareHost) contextFailure() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.lastErr
}

// progressCard registers one progress sink and returns a reader that waits
// for the next summary the async delivery publishes.
func progressCard(t *testing.T, s *Server) func() p.ProgressSummary {
	t.Helper()
	cards := make(chan p.ProgressSummary, 16)
	s.OnProgress(func(_, _ string, summary p.ProgressSummary, _ bool) {
		cards <- summary
	})
	return func() p.ProgressSummary {
		t.Helper()
		timeout := time.After(5 * time.Second)
		select {
		case c := <-cards:
			return c
		case <-timeout:
			t.Fatal("no progress card arrived")
			return p.ProgressSummary{}
		}
	}
}

// The card reads the live labels through a live context (#793): the
// enqueued claim-time copy admits, but the current labels exclude — the
// card must follow the live read, and the read's context must not already
// be cancelled. Removing the exclusion again restores the claimable card
// over the stale excluded snapshot.
func TestProgressCardTracksCurrentLabelsWithLiveContext(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	h := &ctxAwareHost{Host: f}
	s.hosts[pr.Name] = h
	next := progressCard(t, s)

	// No wait, no hold: the card's stage turns purely on admission.
	// The enqueued copy is a stale snapshot carrying the exclusion; the
	// live issue has it removed, so the card must read claimable.
	stale := p.Issue{ID: "opaque", Title: "t", Labels: []string{"draft"}}
	f.issues[0].Labels = nil
	s.progressChanged(pr.Name, stale, false)
	card := next()
	if card.Stage != "待领取" || card.NeedsAction {
		t.Fatalf("the live read restores the claimable card over a stale exclusion: %+v", card)
	}
	if h.liveGets() == 0 {
		t.Fatal("the admission-dependent card never read the platform")
	}
	if err := h.contextFailure(); err != nil {
		t.Fatalf("the fresh read ran on a cancelled context: %v", err)
	}

	// An armed auto-wait follows the labels both ways: over the stale
	// claim-time copy a mid-backoff exclusion must never turn the card
	// claimable, and the card's read ran on a live context.
	j := waitClaim(t, s)
	waitHandback(t, s, j)
	drain := next() // the release card of the handback itself
	if drain.Stage == "" {
		t.Fatal(drain)
	}
	f.issues[0].Labels = []string{"clickvibe:ignore"}
	s.progressChanged(pr.Name, j.Issue, false) // the claim-time snapshot admits
	card = next()
	if card.Stage != "受阻" || card.NeedsAction {
		t.Fatalf("the live read honors the mid-backoff exclusion: %+v", card)
	}
	if err := h.contextFailure(); err != nil {
		t.Fatalf("the fresh read ran on a cancelled context: %v", err)
	}
}

// A failed fresh read under an armed auto-wait renders uncertainty: the
// stale claim-time copy still arms the wait, so the summary must not turn
// the card into a claimable promise, and the item's detail degrades to the
// bounded redacted uncertainty line instead of either a stale exclusion or
// a guaranteed continuation.
func TestProgressCardReadFailureStaysUncertain(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	h := &ctxAwareHost{Host: f}
	s.hosts[pr.Name] = h
	next := progressCard(t, s)

	j := waitClaim(t, s)
	waitHandback(t, s, j) // drains its own release card below
	drain := next()
	if drain.Stage == "" {
		t.Fatal(drain)
	}
	f.failGet = 1 // the card's fresh admission read fails
	s.progressChanged(pr.Name, j.Issue, false)
	card := next()
	if card.Stage != "受阻" || card.NeedsAction {
		t.Fatalf("a failed read renders uncertain, neither claimable nor resolved: %+v", card)
	}
	if err := h.contextFailure(); err != nil {
		t.Fatalf("the fresh read ran on a cancelled context: %v", err)
	}

	// The uncertainty line states the unknown up front, keeps the redacted
	// cause and stays within the wait budget.
	line := waitUnreadableLine(errors.New("read lost"))
	if !strings.HasPrefix(line, "工单状态暂时读取失败") || !strings.Contains(line, "无法确认") ||
		strings.Contains(line, "将于") || strings.Contains(line, "不会自动重新领取") {
		t.Fatalf("the uncertainty line promises nothing either way: %q", line)
	}
	if r := []rune(line); len(r) > waitBudget {
		t.Fatalf("the uncertainty line stays within the budget: %d runes", len(r))
	}
}

// Lease priority: a running card is decided by the lease before admission
// is ever consulted, so it costs no platform read even when the current
// labels would exclude the issue — and the running stage is untouched.
func TestProgressRunningCardCostsNoPlatformRead(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	h := &ctxAwareHost{Host: f}
	s.hosts[pr.Name] = h
	next := progressCard(t, s)

	j := waitClaim(t, s)
	if err := s.started(j.Claim); err != nil {
		t.Fatal(err)
	}
	drain := func() p.ProgressSummary {
		s.progressChanged(pr.Name, j.Issue, true)
		return next()
	}
	if c := drain(); c.Stage != "方案与开发验证" {
		t.Fatalf("the running card keeps its stage: %+v", c)
	}
	before, liveBefore := f.gets.Load(), h.liveGets()
	f.issues[0].Labels = []string{"clickvibe:ignore"}
	if c := drain(); c.Stage != "方案与开发验证" {
		t.Fatalf("the running card ignores admission: %+v", c)
	}
	if f.gets.Load() != before || h.liveGets() != liveBefore {
		t.Fatalf("a running card must not read the platform: gets %d→%d live %d", before, f.gets.Load(), h.liveGets())
	}
}
