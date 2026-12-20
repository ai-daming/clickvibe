package server

import (
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestDescriptionEditDoesNotRevokeWork(t *testing.T) {
	t.Parallel()
	for _, when := range []string{"working", "approval"} {
		t.Run(when, func(t *testing.T) {
			s, f, pr, root := setup(t, true)
			j, r := ready(t, s)
			if when == "approval" {
				if err := s.Finish(t.Context(), j.Claim, r); err != nil {
					t.Fatal(err)
				}
			}
			pr.WorkerProfiles = map[string]p.Profile{"ui": {ID: "ui", Description: "new introduction"}}
			restarted, err := New(root, []p.Project{pr}, map[string]p.Host{pr.Name: f}, true)
			if err != nil {
				t.Fatal(err)
			}
			if when == "working" {
				if err := restarted.Finish(t.Context(), j.Claim, r); err != nil {
					t.Fatal(err)
				}
			}
			if err := restarted.Act(t.Context(), p.Action{Action: "approve", Project: pr.Name, Issue: j.Issue.ID, Head: r.Head}); err != nil || f.merges != 1 {
				t.Fatal(err, f.merges)
			}
		})
	}
}

func TestIssueEditsReturnSavedWorkToLead(t *testing.T) {
	t.Parallel()
	for _, when := range []string{"working", "approval", "awaiting approval", "checks"} {
		t.Run(when, func(t *testing.T) {
			s, f, pr, _ := setup(t, when != "checks")
			if when == "checks" {
				s.hosts[pr.Name] = &gated{fixture: f, state: "pending"}
			}
			j, r := ready(t, s)
			if when != "working" {
				if err := s.Finish(t.Context(), j.Claim, r); err != nil {
					t.Fatal(err)
				}
			}
			f.issues[0].Title = "updated request"
			f.issues[0].Body = "same goal, clarified"
			switch when {
			case "working":
				if err := s.Finish(t.Context(), j.Claim, r); err != nil {
					t.Fatal(err)
				}
			case "approval":
				if err := s.Act(t.Context(), p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "approve", Head: r.Head}); err == nil {
					t.Fatal("stale approval succeeded")
				}
			case "checks", "awaiting approval":
				if when == "checks" {
					// The pending wait's first retry backs off a positive
					// interval; the simulated clock moves to it.
					advanceClock(t, s, waitBackoff(1, "checks")+time.Minute)
				}
				if _, err := s.Claim(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			next, err := s.Claim(t.Context())
			if err != nil || next.Claim == "" || next.Head != r.Head || next.Issue.Body != f.issues[0].Body || next.Digest == j.Digest || !strings.Contains(next.Feedback, "Issue") || f.merges != 0 || f.closes != 0 {
				t.Fatal(err, next, f)
			}
		})
	}
}
