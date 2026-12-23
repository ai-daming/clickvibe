package server

// The delivery chain's ordinary reads wait and recover like the merge gate
// does: a typed transient failure of Finish's early Get, comment read,
// target fetch, eligibility or PR lookup arms the same persisted backoff
// and releases the claim — the run is safely re-taken when it is due, and
// no human to-do is manufactured. A queue re-verification that loses a
// read mid-acceptance returns its slot to the parked wait with the queue
// failure count unchanged.

import (
	"context"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// flakyComments fails the comment read with a typed transient cause.
type flakyComments struct {
	*fixture
	failNext int
}

func (f *flakyComments) Comments(ctx context.Context, id string) ([]p.Comment, error) {
	if f.failNext > 0 {
		f.failNext--
		return nil, waitErr("gh: HTTP 429: rate limit exceeded")
	}
	return f.fixture.Comments(ctx, id)
}

// flakyBase fails the target read with a typed transient cause.
type flakyBase struct {
	*fixture
	failNext int
}

func (f *flakyBase) Base(ctx context.Context) (string, error) {
	if f.failNext > 0 {
		f.failNext--
		return "", waitErr("gh: HTTP 503: Service Unavailable")
	}
	return f.fixture.Base(ctx)
}

// transientLookup fails the PR lookup with a typed transient cause.
type transientLookup struct {
	*fixture
	failNext int
}

func (t *transientLookup) Lookup(ctx context.Context, id, br string) (p.PR, error) {
	if t.failNext > 0 {
		t.failNext--
		return p.PR{}, waitErr("gh: HTTP 503: Service Unavailable")
	}
	return t.fixture.Lookup(ctx, id, br)
}

// blockersHost answers the eligibility probe.
type blockersHost struct {
	*fixture
	failNext int
}

func (b *blockersHost) Blockers(ctx context.Context, id string) ([]string, error) {
	if b.failNext > 0 {
		b.failNext--
		return nil, waitErr("gh: HTTP 500: Internal Server Error")
	}
	return nil, nil
}

// Each ordinary read of the ready delivery chain waits out a typed
// transient failure instead of losing the round or surfacing a raw error:
// the claim is released, the wait is queryable, and the due claim safely
// re-takes the issue.
func TestFinishOrdinaryReadTransientWaits(t *testing.T) {
	t.Parallel()
	newStage := func(t *testing.T) (*Server, *fixture, p.Project) {
		s, f, pr, _ := setup(t, false)
		return s, f, pr
	}
	run := func(t *testing.T, name string, arm func(h p.Host) p.Host, kind string) {
		t.Run(name, func(t *testing.T) {
			s, f, pr := newStage(t)
			j, r := ready(t, s)
			s.hosts[pr.Name] = arm(f)
			ctx := t.Context()
			if err := s.Finish(ctx, j.Claim, r); err != nil {
				t.Fatalf("a typed transient read waits instead of failing: %v", err)
			}
			d := readDecisionOr(t, ctx, pr, j.Issue.ID)
			if d.Wait == nil || d.Wait.Kind != kind {
				t.Fatalf("the transient read armed the persisted wait: %+v", d.Wait)
			}
			if f.merges != 0 || f.closes != 0 || f.records != 0 {
				t.Fatalf("no write preceded the failed read: %+v", f)
			}
			if d.Delivery != nil {
				t.Fatalf("no delivery record was persisted for an unstarted write: %+v", d.Delivery)
			}
			it, err := s.Item(ctx, pr.Name, j.Issue.ID)
			if err != nil || it.Status != "blocked" {
				t.Fatalf("the automatic wait is queryable and not a human to-do: %+v %v", it, err)
			}
			// The due claim safely re-takes the issue.
			advanceClock(t, s, waitBackoff(1, kind)+time.Minute)
			if j2, err := s.Claim(ctx); err != nil || j2.Claim == "" {
				t.Fatalf("the due claim re-takes the issue: %+v %v", j2, err)
			}
		})
	}
	run(t, "fresh issue read", func(h p.Host) p.Host {
		return &waitGet{fixture: h.(*fixture), failNext: 1}
	}, "remote")
	run(t, "comment read", func(h p.Host) p.Host {
		return &flakyComments{fixture: h.(*fixture), failNext: 1}
	}, "remote")
	run(t, "target read", func(h p.Host) p.Host {
		return &flakyBase{fixture: h.(*fixture), failNext: 1}
	}, "remote")
	run(t, "eligibility probe", func(h p.Host) p.Host {
		return &blockersHost{fixture: h.(*fixture), failNext: 1}
	}, "remote")
	run(t, "PR lookup", func(h p.Host) p.Host {
		return &transientLookup{fixture: h.(*fixture), failNext: 1}
	}, "remote")
}

// A queue re-verification that loses a typed-transient read during
// acceptance hands its slot back to the parked wait: no failure is counted
// for a read that never judged the candidate, the lease is released, and
// the due pass re-dispatches the synthesis.
func TestQueueFinishTransientReadRequeuesWithoutDrift(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	gate := &gated{fixture: f}
	s.hosts[pr.Name] = gate
	ctx := t.Context()
	j, r := parkReworkWithStandingPR(t, s, f, pr)
	standing := f.pr
	vj, err := s.Claim(ctx)
	if err != nil || vj.Queue == nil || vj.PriorPR != standing {
		t.Fatal(vj, err)
	}
	syn := synth(t, pr, vj.Base, r.Head, j.Branch)
	seedQueueFailures(t, pr, 2, vj.Base)
	// The acceptance read-back fails transiently before anything publishes.
	tl := &transientLookup{fixture: f, failNext: 1}
	s.hosts[pr.Name] = tl
	if err := s.Finish(ctx, vj.Claim, verifyResult(r, syn)); err != nil {
		t.Fatal(err)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Wait == nil {
		t.Fatalf("the lost acceptance read armed the wait: %+v", d)
	}
	if d.Drifts != 2 || d.DriftBase != vj.Base {
		t.Fatalf("a lost acceptance read must preserve the failure streak: %+v", d)
	}
	if slot := laneOf(t, pr, "opaque"); slot == nil || slot.Stage != laneWait || slot.Claim != "" {
		t.Fatalf("the slot returned to the parked wait: %+v", slot)
	}
	if f.pr != standing || f.merges != 0 || f.closes != 0 {
		t.Fatalf("no remote write after the lost read: PR %+v, merges %d, closes %d", f.pr, f.merges, f.closes)
	}
	// The due pass re-dispatches the synthesis after a long queue delay.
	advanceClock(t, s, 73*time.Minute)
	s.hosts[pr.Name] = gate
	vj2, err := s.Claim(ctx)
	if err != nil || vj2.Queue == nil || vj2.PriorPR != standing {
		t.Fatalf("the due pass re-dispatches the re-verification: %+v %v", vj2, err)
	}
	if err := s.Finish(ctx, vj2.Claim, verifyResult(r, syn)); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 || f.closes != 1 {
		t.Fatalf("the re-verified candidate delivered: %+v", f)
	}
}
