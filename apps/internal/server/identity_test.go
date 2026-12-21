package server

import (
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestProfilesBoundToClaimNotOtherAgents(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	pr.WorkerProfiles = map[string]p.Profile{"api": {ID: "backend", Name: "小明", Description: "Go 服务"}}
	s.projects[pr.Name] = pr
	ctx := t.Context()
	j, _ := ready(t, s)
	if e := s.Log(ctx, j.Claim, p.Event{Agent: "api", Role: "worker", ID: "w", Kind: "started", Profile: &p.Profile{ID: "fake"}}); e != nil {
		t.Fatal(e)
	}
	if e := s.Log(ctx, j.Claim, p.Event{Agent: "api", Role: "lead", ID: "l", Kind: "started", Profile: &p.Profile{ID: "fake"}}); e != nil {
		t.Fatal(e)
	}
	posts, e := s.Board(ctx, j.Claim, p.BoardRequest{Op: "post", Agent: "api", Role: "worker", ID: "p", Text: "hello"})
	if e != nil || len(posts) != 1 || posts[0].Profile == nil || posts[0].Profile.ID != "backend" {
		t.Fatal(posts, e)
	}
	rows, e := s.Logs(ctx, "", "")
	if e != nil || len(rows) != 2 || rows[0].Profile == nil || rows[0].Profile.Name != "小明" || rows[1].Profile != nil {
		t.Fatal(rows, e)
	}
}
func TestBlockReasonVisibleWithoutGithubReads(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	g := &blocking{fixture: f, refs: []string{"other#5"}}
	s.hosts["demo"] = g
	_, _ = s.Claim(t.Context())
	items, e := s.Items(t.Context(), "demo")
	if e != nil || items[0].Status != "blocked" || items[0].Detail == "" || g.calls != 1 {
		t.Fatal(items, e, g.calls)
	}
}
