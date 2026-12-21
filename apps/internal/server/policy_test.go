package server

import (
	"context"
	"errors"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

type blocking struct {
	*fixture
	calls int
	err   error
	refs  []string
}

func (b *blocking) Blockers(ctx context.Context, id string) ([]string, error) {
	b.calls++
	return b.refs, b.err
}
func TestReadBlockersAtClaimAndDeliveryOnly(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	g := &blocking{fixture: f, refs: []string{"other/repo#4"}}
	s.hosts["demo"] = g
	ctx := t.Context()
	if _, err := s.Items(ctx, ""); err != nil || g.calls != 0 {
		t.Fatal(err, g.calls)
	}
	if j, e := s.Claim(ctx); j.Claim != "" || e != nil || g.calls != 1 {
		t.Fatal(j, e, g.calls)
	}
	g.refs = nil
	g.err = errors.New("temporarily unavailable")
	if j, e := s.Claim(ctx); j.Claim != "" || e == nil {
		t.Fatal(j, e)
	}
	g.err = nil
	j, r := ready(t, s)
	g.refs = []string{"other/repo#4"}
	if err := s.Finish(ctx, j.Claim, r); err == nil || f.records > 0 {
		t.Fatal(err, f.records)
	}
}
func TestEnrollmentAndAggregateLogs(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	ctx := t.Context()
	if err := s.Enroll(ctx); err != nil {
		t.Fatal(err)
	}
	if j, e := s.Claim(ctx); j.Claim != "" || e != nil {
		t.Fatal(j, e)
	}
	f.issues = append(f.issues, p.Issue{ID: "fresh", Title: "fresh", CreatedAt: s.now().Add(time.Second)})
	s, err := New(root, []p.Project{pr}, map[string]p.Host{"demo": f}, true)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Enroll(ctx); err != nil {
		t.Fatal(err)
	}
	j, err := s.Claim(ctx)
	if err != nil || j.Issue.ID != "fresh" {
		t.Fatal(j, err)
	}
	if err = s.Log(ctx, j.Claim, p.Event{ID: "hello", Kind: "talk", Text: "hi"}); err != nil {
		t.Fatal(err)
	}
	if err = s.Act(ctx, p.Action{Project: "demo", Issue: "fresh", Action: "pause", Text: "checking"}); err != nil {
		t.Fatal(err)
	}
	for _, q := range [][2]string{{"", ""}, {"demo", ""}, {"", "fresh"}, {"demo", "fresh"}} {
		es, e := s.Logs(ctx, q[0], q[1])
		if e != nil || len(es) != 2 || es[0].Text != "hi" || es[1].Kind != "pause" || es[1].Project != "demo" || es[1].Issue != "fresh" {
			t.Fatal(q, es, e)
		}
	}
	if err = s.Act(ctx, p.Action{Project: "demo", Issue: "opaque", Action: "resume"}); err != nil {
		t.Fatal(err)
	}
	if j, e := s.Claim(ctx); j.Issue.ID != "opaque" || e != nil {
		t.Fatal(j, e)
	}
}
func TestConfigChangeDisallowsOldChecks(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	j, r := ready(t, s)
	pr.Checks = [][]string{{"test", "-f", "new"}}
	next, err := New(root, []p.Project{pr}, map[string]p.Host{"demo": f}, true)
	if err != nil {
		t.Fatal(err)
	}
	if err = next.Finish(t.Context(), j.Claim, r); !errors.Is(err, ErrStale) || f.merges != 0 {
		t.Fatal(err, f.merges)
	}
}
