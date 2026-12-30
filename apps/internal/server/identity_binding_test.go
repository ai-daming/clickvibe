package server

// #1086 follow-up: unified member attribution over the frozen identity
// snapshot. The Team's profile event may name the member instance it acts
// under; the Server records that unified binding only when the named
// identity exists in the acting claim's own snapshot with the member's
// bound role and the snapshot's exact content version, and attribution
// (board posts, log events) resolves through it. Everything else keeps the
// legacy WorkerProfiles path byte-for-byte.

import (
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func profileEvent(agent, role, specialist, version string) p.Event {
	e := p.Event{Agent: agent, Role: role, Kind: "profile"}
	if specialist != "" {
		e.Member = &p.MemberInstance{Specialist: specialist, Version: version}
	}
	return e
}

func TestUnifiedAttributionValidatedBySnapshot1086(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	j, _ := ready(t, s)
	if j.IdentitySnapshot == nil {
		t.Fatal("claim carried no snapshot")
	}
	legacy := map[string]p.Profile{"api": {ID: "backend", Name: "小明"}}

	// The profile event names the snapshot's worker identity with the
	// snapshot's own content version: the unified binding records it and
	// attribution resolves through the frozen identity — the historical
	// attribution shape, keyed by the frozen ID.
	s.bindRegisteredMember(j.Claim, profileEvent("api", "worker", "worker", j.IdentitySnapshot.Version))
	l, err := s.currentLease(j.Claim, false)
	if err != nil {
		t.Fatal(err)
	}
	if l.Bound["api"] != "worker" || l.BoundID["api"] != "worker" {
		t.Fatalf("bindings %+v / %+v", l.Bound, l.BoundID)
	}
	pr := s.memberProfile(j.Claim, legacy, "worker", "api")
	if pr == nil || pr.ID != "worker" || pr.Name != "Worker" {
		t.Fatalf("unified attribution %+v, want the frozen worker identity", pr)
	}

	// A stale content version is a member-supplied guess: nothing binds and
	// the legacy profile stays authoritative.
	s.bindRegisteredMember(j.Claim, profileEvent("beta", "worker", "worker", "stale"))
	if l, _ = s.currentLease(j.Claim, false); l.BoundID["beta"] != "" {
		t.Fatalf("stale version must not bind: %+v", l.BoundID)
	}
	if pr := s.memberProfile(j.Claim, legacy, "worker", "beta"); pr != nil {
		t.Fatalf("unbound agent must keep the legacy path, got %+v", pr)
	}

	// An ID the snapshot never froze is refused outright.
	s.bindRegisteredMember(j.Claim, profileEvent("ghost", "worker", "ghost", j.IdentitySnapshot.Version))
	if l, _ = s.currentLease(j.Claim, false); l.BoundID["ghost"] != "" {
		t.Fatalf("unknown identity must not bind: %+v", l.BoundID)
	}

	// A role mismatch between the member binding and the named identity is
	// refused: the role set stays the ceiling of what a member may claim.
	s.bindRegisteredMember(j.Claim, profileEvent("lead2", "worker", "lead", j.IdentitySnapshot.Version))
	if l, _ = s.currentLease(j.Claim, false); l.BoundID["lead2"] != "" {
		t.Fatalf("role mismatch must not bind: %+v", l.BoundID)
	}

	// An event with no member instance binds the member but not a unified
	// identity — old Runners keep working unchanged.
	s.bindRegisteredMember(j.Claim, profileEvent("plain", "worker", "", ""))
	if l, _ = s.currentLease(j.Claim, false); l.BoundID["plain"] != "" || l.Bound["plain"] != "worker" {
		t.Fatalf("legacy profile event must bind role only: %+v / %+v", l.Bound, l.BoundID)
	}

	// The first validated instance is canonical: a later event for the same
	// agent never overwrites the bound identity, even a well-formed one.
	s.bindRegisteredMember(j.Claim, profileEvent("api", "worker", "worker", j.IdentitySnapshot.Version+"x"))
	s.bindRegisteredMember(j.Claim, profileEvent("api", "worker", "go-worker", j.IdentitySnapshot.Version))
	if l, _ = s.currentLease(j.Claim, false); l.BoundID["api"] != "worker" {
		t.Fatalf("binding must only grow: %+v", l.BoundID)
	}

	// Legacy attribution still resolves for an agent the snapshot never
	// bound, preserving the historical ID.
	if pr := s.memberProfile(j.Claim, legacy, "worker", "api"); pr == nil || pr.ID != "worker" {
		t.Fatalf("unified binding must win for the bound agent: %+v", pr)
	}
	other := map[string]p.Profile{"unbound": {ID: "backend", Name: "小明"}}
	if pr := s.memberProfile(j.Claim, other, "worker", "unbound"); pr == nil || pr.ID != "backend" {
		t.Fatalf("legacy fallback broken: %+v", pr)
	}

	// A released lease no longer attributes through the unified binding:
	// s.unifiedProfile reports no fact and the legacy map answers.
	s.leases.Lock()
	s.active[j.Claim].Released = true
	s.leases.Unlock()
	if pr := s.unifiedProfile(j.Claim, "worker", "api"); pr != nil {
		t.Fatalf("released lease must not attribute: %+v", pr)
	}
	if pr := s.memberProfile(j.Claim, legacy, "worker", "api"); pr == nil || pr.ID != "backend" {
		t.Fatalf("released lease must fall back to legacy: %+v", pr)
	}
}

func TestUnifiedAttributionLegacyJobUnchanged1086(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	j, _ := ready(t, s)
	// A job without a snapshot (the pre-#1086 shape) never produces a
	// unified fact, whatever the member asserts.
	j.IdentitySnapshot = nil
	s.leases.Lock()
	s.active[j.Claim].Job.IdentitySnapshot = nil
	s.leases.Unlock()
	s.bindRegisteredMember(j.Claim, profileEvent("api", "worker", "worker", "anything"))
	l, err := s.currentLease(j.Claim, false)
	if err != nil {
		t.Fatal(err)
	}
	if l.Bound["api"] != "worker" || len(l.BoundID) != 0 {
		t.Fatalf("snapshot-less claim must keep the legacy binding only: %+v / %+v", l.Bound, l.BoundID)
	}
	if pr := s.unifiedProfile(j.Claim, "worker", "api"); pr != nil {
		t.Fatalf("snapshot-less claim must not attribute: %+v", pr)
	}
}
