package server

// #640 Runner diagnostics retention proof: a Team failure fact is written
// through the confirmed durable event archive; Runner-side temporary
// diagnostics for the same run expire independently at their own 30-day
// boundary (covered by node's diagnostics tests), while the durable failure
// event stays readable before and after that boundary.

import (
	"context"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestArchivedFailureFactReadableBeforeAndAfterRunnerDiagnosticsExpiry(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	const fact = "key failure fact: checksum mismatch on delivered candidate"
	e := p.Event{ID: "failure-fact-1", Agent: "worker", Role: "worker", Kind: "failure", Text: fact, Commits: []string{seed.head}}
	if err := s.Log(context.Background(), j.Claim, e); err != nil {
		t.Fatal(err)
	}
	readback := func() p.Event {
		t.Helper()
		logs, err := s.Logs(context.Background(), "demo", "opaque")
		if err != nil {
			t.Fatal(err)
		}
		for _, got := range logs {
			if got.Kind == "failure" && got.Text == fact {
				return got
			}
		}
		t.Fatalf("archived failure fact missing from %d events: %+v", len(logs), logs)
		return p.Event{}
	}
	// Before the 30-day archive boundary the online event holds the fact.
	base := s.now()
	readback()
	// Day 29: still the same online record.
	s.now = func() time.Time { return base.Add(29 * 24 * time.Hour) }
	readback()
	// Day 31: Runner temporary diagnostics expiry boundary; the Server
	// packs the online record into its verified archive and the fact is
	// still readable from that durable record.
	s.now = func() time.Time { return base.Add(31 * 24 * time.Hour) }
	s.sweepIssueArchives(context.Background())
	if n := onlineEventCount(t, s, "demo", "opaque"); n != 0 {
		t.Fatalf("online sources should be packed by day 31: %d", n)
	}
	got := readback()
	if got.Kind != "failure" || got.Agent != "worker" {
		t.Fatalf("readback lost event identity: %+v", got)
	}
	// A later read still returns it (no online residue or duplicate).
	s.now = func() time.Time { return base.Add(32 * 24 * time.Hour) }
	readback()
}
