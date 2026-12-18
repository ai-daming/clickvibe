package server

import (
	"errors"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/standalone/internal/protocol"
)

func TestRevocationStopsCommandsButDrainsHistory(t *testing.T) {
	s, f, _, _ := setup(t, false)
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Act(ctx, p.Action{Project: j.Project.Name, Issue: j.Issue.ID, Action: "pause", Text: "wait"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Finish(ctx, j.Claim, r); !errors.Is(err, ErrStale) {
		t.Fatal(err)
	}
	if _, err := s.Board(ctx, j.Claim, p.BoardRequest{Op: "post", Agent: "w", Role: "worker", Text: "later", ID: "post"}); !errors.Is(err, ErrStale) {
		t.Fatal(err)
	}
	if e := s.Log(ctx, j.Claim, p.Event{ID: "last", Kind: "cancelled", Role: "worker", Agent: "w", Text: strings.Repeat("字", 9000)}); e != nil {
		t.Fatal(e)
	}
	if e := s.Log(ctx, "unknown", p.Event{ID: "last", Kind: "cancelled"}); !errors.Is(e, ErrStale) {
		t.Fatal(e)
	}
	es, err := s.Logs(ctx, j.Project.Name, j.Issue.ID)
	if err != nil || len(es) == 0 || len(es[len(es)-1].Text) != 27000 {
		t.Fatal(err, len(es))
	}
	if f.merges != 0 {
		t.Fatal("old owner published")
	}
}
func TestPauseWhileWaitingForCI(t *testing.T) {
	s, f, _, _ := setup(t, false)
	gate := &gated{fixture: f, state: "pending"}
	s.hosts["demo"] = gate
	j, r := ready(t, s)
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatal(err)
	}
	if err := s.Act(t.Context(), p.Action{Project: "demo", Issue: j.Issue.ID, Action: "pause"}); err != nil {
		t.Fatal(err)
	}
	gate.state = ""
	next, e := s.Claim(t.Context())
	if next.Claim != "" || e != nil || f.merges != 0 {
		t.Fatal("pause lost", e, next, f.merges)
	}
}
func TestStaleManualReviewFailsOnNewIssue(t *testing.T) {
	s, f, _, _ := setup(t, true)
	j, r := ready(t, s)
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatal(err)
	}
	f.issues[0].Body += " revised"
	e := s.Act(t.Context(), p.Action{Project: "demo", Issue: j.Issue.ID, Action: "approve", Head: r.Head})
	if e == nil || f.merges != 0 {
		t.Fatal(e)
	}
}
func TestClaimChecksNativeBlocks(t *testing.T) {
	s, f, _, _ := setup(t, false)
	f.issues[0].Dependencies = []string{"two"}
	f.issues = append(f.issues, p.Issue{ID: "two", Title: "needs work", Labels: []string{"draft"}})
	if j, e := s.Claim(t.Context()); e != nil || j.Claim != "" {
		t.Fatal(j, e)
	}
	f.issues[1].Closed = true
	if j, e := s.Claim(t.Context()); e != nil || j.Claim == "" {
		t.Fatal(j, e)
	}
}
