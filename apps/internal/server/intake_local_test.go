package server

import (
	"errors"
	"slices"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/host"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestIntakeLocalProtectedSeries(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	pr := p.Project{Name: "demo", Kind: "local", Path: testRepo(t), Base: "main", RequiredLabel: "ready"}
	gitTest(t, pr.Path, "config", "user.name", "Test")
	gitTest(t, pr.Path, "config", "user.email", "test@example.org")
	h, err := host.Open(pr, root)
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(root, []p.Project{pr}, map[string]p.Host{"demo": h}, true)
	if err != nil {
		t.Fatal(err)
	}
	first, err := s.CreateIntakeIssue(ctx, "demo", "First", "goal", "initial")
	if err != nil {
		t.Fatal(err)
	}
	if !receiptOnDisk(t, root, "demo", "initial").IgnoreRemoved || hasTemporaryIgnore(first) {
		t.Fatalf("missing protected single release: %+v", first)
	}
	replay, err := s.CreateIntakeIssue(ctx, "demo", "First", "goal", "initial")
	if err != nil || replay.ID != first.ID {
		t.Fatalf("replay: %+v %v", replay, err)
	}
	for _, ref := range []string{"other#" + first.ID, "#deadbeefabcd"} {
		_, err := s.CreateIntakeIssue(ctx, "demo", "Invalid", "Depends-on: "+ref, "invalid-"+ref)
		if err == nil {
			t.Fatalf("accepted invalid reference %s", ref)
		}
		if items, e := h.List(ctx); e != nil || len(items) != 1 {
			t.Fatalf("unexpected writes for %s: %+v %v", ref, items, e)
		}
	}
	scope := p.DeskScope{Project: "demo", SeriesKey: "batch", Closure: "cl"}
	a := deskItem("A", "second", "Depends-on: #"+first.ID, "ra")
	a.KeepIgnored = true
	b := deskItem("B", "third", "goal", "rb", "A")
	_, err = s.DeskSubmit(ctx, p.DeskSubmitRequest{Scope: scope, Revision: 1, Items: []p.DeskItemIntent{a, b}})
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := s.DeskPrepare(ctx, scope, 1)
	if err != nil || len(prepared.Conflicts) > 0 {
		t.Fatalf("prepare: %+v %v", prepared, err)
	}
	ids := map[string]string{}
	for _, it := range prepared.Items {
		ids[it.Key] = it.IssueID
		i, err := h.Get(ctx, it.IssueID)
		if err != nil || !hasTemporaryIgnore(i) {
			t.Fatalf("unprotected: %+v %v", i, err)
		}
	}
	res, err := s.DeskRelease(ctx, p.DeskReleaseRequest{Scope: scope, Revision: 1, Keys: []string{"A", "B"}, Associations: ids})
	if err != nil || len(res.Receipts) != 1 || !deskFindResult(res.Items, "A").KeptIgnored {
		t.Fatalf("release: %+v %v", res, err)
	}
	for key, dep := range map[string]string{"A": first.ID, "B": ids["A"]} {
		i, err := h.Get(ctx, ids[key])
		if err != nil || hasTemporaryIgnore(i) != (key == "A") || !slices.Equal(i.Dependencies, []string{dep}) || !hasRequiredLabel(pr, i) {
			t.Fatalf("%s: %+v %v", key, i, err)
		}
	}
	dependent, err := h.Get(ctx, ids["B"])
	if err != nil {
		t.Fatal(err)
	}
	if err := s.eligible(ctx, pr, dependent); !errors.Is(err, errBlocked) {
		t.Fatalf("released dependent should remain blocked: %v", err)
	}
	if err := h.Close(ctx, ids["A"]); err != nil {
		t.Fatal(err)
	}
	if err := s.eligible(ctx, pr, dependent); err != nil {
		t.Fatalf("blocked after prerequisite closed: %v", err)
	}
}
