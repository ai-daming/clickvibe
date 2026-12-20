package team

import (
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Collaboration-fact helpers: the structured fields the Team records for
// the Server (session marker, delegation rounds, member instances, commit
// and candidate bindings), read from the memSink under its lock. Each
// helper fails loudly when a fact is missing or malformed, so a later
// Server-side projection reading these fields cannot silently break.

// eventsOfKind copies the sink's events of one kind, oldest first.
func eventsOfKind(t *testing.T, sink *memSink, kind string) []p.Event {
	t.Helper()
	sink.mu.Lock()
	defer sink.mu.Unlock()
	var out []p.Event
	for _, e := range sink.events {
		if e.Kind == kind {
			out = append(out, e)
		}
	}
	return out
}

// profileInstance returns one member's structured professional identity
// from its profile event.
func profileInstance(t *testing.T, sink *memSink, agent string) p.MemberInstance {
	t.Helper()
	for _, e := range eventsOfKind(t, sink, "profile") {
		if e.Agent == agent {
			if e.Member == nil || e.Member.Specialist == "" || e.Member.Version == "" {
				t.Fatalf("profile event of %s carries no structured identity: %+v", agent, e)
			}
			return *e.Member
		}
	}
	t.Fatalf("agent %s has no profile event: %v", agent, sink.kinds())
	return p.MemberInstance{}
}

// assertSessionMarker checks every recorded event carries one identical,
// non-empty session marker that never contains the claim credential, and
// returns the marker.
func assertSessionMarker(t *testing.T, sink *memSink, claim string) string {
	t.Helper()
	sink.mu.Lock()
	defer sink.mu.Unlock()
	session := ""
	for _, e := range sink.events {
		if e.Session == "" {
			t.Fatalf("event %s/%s carries no session marker: %+v", e.Kind, e.Agent, e)
		}
		if session == "" {
			session = e.Session
		}
		if e.Session != session {
			t.Fatalf("one run mixes session markers: %q vs %q", session, e.Session)
		}
		if claim != "" && strings.Contains(e.Session, claim) {
			t.Fatalf("session marker %q leaks the claim credential", e.Session)
		}
	}
	if session == "" {
		t.Fatal("run recorded no events at all")
	}
	return session
}
