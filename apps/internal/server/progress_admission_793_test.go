package server

// #793 progress delivery regression: the async progress card for an armed
// auto-wait stays neutral — 受阻 with no action ask — whichever issue copy
// was enqueued (the admitting claim-time snapshot or a mid-backoff
// exclusion), because displayItem renders blocked for the wait either way.
// Delivery adds no platform read: sendProgress emits the already-computed
// progress only.

import (
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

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

// An armed auto-wait renders the neutral blocked card for either snapshot,
// and the delivery costs no host read.
func TestProgressArmedWaitCardStaysNeutral(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	next := progressCard(t, s)

	j := waitClaim(t, s)
	waitHandback(t, s, j)
	if drain := next(); drain.Stage == "" {
		t.Fatal(drain) // the release card of the handback itself
	}

	// The claim-time snapshot admits, yet the armed wait still reads blocked.
	before := f.gets.Load()
	s.progressChanged(pr.Name, j.Issue, false)
	card := next()
	if card.Stage != "受阻" || card.NeedsAction {
		t.Fatalf("an armed wait over an admitting snapshot stays neutral: %+v", card)
	}
	if f.gets.Load() != before {
		t.Fatalf("progress delivery must not read the host: gets %d→%d", before, f.gets.Load())
	}

	// A snapshot carrying the mid-backoff exclusion renders the same card.
	excluded := j.Issue
	excluded.Labels = []string{"clickvibe:ignore"}
	f.issues[0].Labels = []string{"clickvibe:ignore"}
	s.progressChanged(pr.Name, excluded, false)
	card = next()
	if card.Stage != "受阻" || card.NeedsAction {
		t.Fatalf("an armed wait over an excluded snapshot stays neutral: %+v", card)
	}
	if f.gets.Load() != before {
		t.Fatalf("progress delivery must not read the host: gets %d→%d", before, f.gets.Load())
	}
}
