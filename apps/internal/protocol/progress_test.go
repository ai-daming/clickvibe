package protocol

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestSafeLinkVerbatimOrNothing: a valid https link passes through exactly
// as recorded — never stripped, truncated or otherwise rewritten — while
// anything that could forge markdown structure, carry a foreign scheme or
// hide control characters renders no link at all.
func TestSafeLinkVerbatimOrNothing(t *testing.T) {
	valid := "https://github.com/ai-daming/clickvibe/issues/617"
	if got := SafeLink(valid); got != valid {
		t.Fatalf("a valid link must pass through verbatim, got %q", got)
	}
	if got := SafeLink("https://github.com/a/repo/pull/1?x=1&y=%28ok%29"); got == "" {
		t.Fatal("encoded delimiters stay part of a verbatim destination")
	}
	for _, bad := range []string{
		"",
		"http://github.com/a/repo",
		"https://evil.example.com/a(b)",
		"https://evil.example.com/a[b]",
		"https://evil.example.com/a\nb",
		"https://evil.example.com/a b",
		"https://good.example.com/a\x00b",
		"https://good.example.com/`x`",
		"https://good.example.com/\"x\"",
		"https://evil.example.com/redirect?to=http://x",
		"https://evil.example.com/second://scheme",
		// Userinfo credentials: the trusted GitHub producers never emit
		// them, so an authority carrying "@" renders no link rather than
		// leaking an embedded credential into the card.
		"https://user:ghp_secrettoken@github.com/a/repo/issues/1",
		"https://user@github.com/a/repo",
		"https://user:pass@host",
		"https://" + string(make([]byte, 2049)),
	} {
		if got := SafeLink(bad); got != "" {
			t.Fatalf("an unsafe destination must render no link, %q gave %q", bad, got)
		}
	}
}

// TestProgressSummaryEqualNilEmpty: the authoritative equivalence treats an
// absent and an empty member list as the same content, so a caller that
// switches representation never re-renders an identical card.
func TestProgressSummaryEqualNilEmpty(t *testing.T) {
	base := ProgressSummary{Stage: "s", Pulse: "p", ActiveAt: "14:52",
		IssueURL: "https://example.com/a", PRURL: "https://example.com/b"}
	nilMembers := base
	emptyMembers := base
	emptyMembers.Members = []MemberProgress{}
	if !nilMembers.Equal(emptyMembers) || !emptyMembers.Equal(nilMembers) {
		t.Fatal("nil and empty member lists are the same content")
	}
	a := base
	a.Members = []MemberProgress{{Role: "worker", ID: "worker_1", State: "running"}}
	if !a.Equal(a) {
		t.Fatal("identical content compares equal")
	}
	b := ProgressSummary{Stage: a.Stage, Pulse: a.Pulse, ActiveAt: a.ActiveAt,
		IssueURL: a.IssueURL, PRURL: a.PRURL,
		Members: []MemberProgress{{Role: "worker", ID: "worker1", State: "running"}}}
	if a.Equal(b) {
		t.Fatal("distinct ids must compare distinct")
	}
	b = a
	b.ActiveAt = ""
	if a.Equal(b) {
		t.Fatal("an activity-time change is a content change")
	}
	b = a
	b.Members = append(b.Members, MemberProgress{Role: "reviewer", ID: "rev", State: "idle"})
	if a.Equal(b) || b.Equal(a) {
		t.Fatal("a member added or removed is a content change")
	}
}

// TestProgressMilestoneContract: the milestone slice is a bounded,
// display-only projection — its JSON shape is part of the protocol
// contract, an absent and an empty list are the same content, and any
// content difference re-renders the card.
func TestProgressMilestoneContract(t *testing.T) {
	if MaxProgressMilestones != 8 {
		t.Fatalf("the milestone budget is fixed at 8, got %d", MaxProgressMilestones)
	}
	m := ProgressMilestone{At: "14:52", Actor: "Lead", Summary: "领取任务，开始执行"}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"at":"14:52","actor":"Lead","summary":"领取任务，开始执行"}`
	if string(b) != want {
		t.Fatalf("milestone json shape changed, got %s", b)
	}
	s := ProgressSummary{Stage: "s", Milestones: []ProgressMilestone{m}}
	b, _ = json.Marshal(ProgressSummary{})
	if strings.Contains(string(b), "milestones") {
		t.Fatal("an absent milestone stream must stay off the wire")
	}
	if !s.Equal(s) {
		t.Fatal("identical content compares equal")
	}
	nilMilestones := s
	nilMilestones.Milestones = nil
	empty := s
	empty.Milestones = []ProgressMilestone{}
	if !nilMilestones.Equal(empty) || !empty.Equal(nilMilestones) {
		t.Fatal("nil and empty milestone lists are the same content")
	}
	o := s
	o.Milestones = []ProgressMilestone{{At: "14:53", Actor: m.Actor, Summary: m.Summary}}
	if s.Equal(o) || o.Equal(s) {
		t.Fatal("a different milestone time is a content change")
	}
	o = s
	o.Milestones = append(o.Milestones, m)
	if s.Equal(o) || o.Equal(s) {
		t.Fatal("a milestone added or removed is a content change")
	}
	o = s
	o.Milestones = nil
	o.Members = []MemberProgress{{Role: "worker", ID: "w", State: "running"}}
	if s.Equal(o) {
		t.Fatal("the member slice stays part of the comparison")
	}
}
