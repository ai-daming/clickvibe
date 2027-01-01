package server

import (
	"context"
	"errors"
	"slices"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

type dependencyHost struct {
	*tempIgnoreRemote
	verified map[string][]string
	fail     string
}

func (h *dependencyHost) SyncIssueDependencies(_ context.Context, id string, refs []string, request string, add bool) error {
	if id == h.fail && !add {
		return errors.New("blocked_by unavailable")
	}
	if add {
		h.verified[id] = refs
	}
	if !slices.Equal(h.verified[id], refs) {
		return errors.New("missing edge")
	}
	return nil
}

func TestDeskNativeWholeBatch(t *testing.T) {
	s, remote, _ := withTempIgnoreServer(t, "ready")
	h := &dependencyHost{tempIgnoreRemote: remote, verified: map[string][]string{}}
	s.hosts["demo"] = h
	pr := s.projects["demo"]
	pr.Repo = "acme/demo"
	s.projects["demo"] = pr
	a := deskItem("A", "one", "do A", "rA")
	b := deskItem("B", "two", "do B", "rB", "A")
	c := deskItem("C", "three", "do C", "rC")
	c.KeepIgnored = true
	scope := deskSeedSeries(t, s, "cl", 1, []p.DeskItemIntent{a, b, c}, nil)
	ctx := t.Context()
	prep, err := s.DeskPrepare(ctx, scope, 1)
	if err != nil || len(prep.Conflicts) > 0 {
		t.Fatalf("%+v %v", prep, err)
	}
	aid := deskFindResult(prep.Items, "A").IssueID
	bid := deskFindResult(prep.Items, "B").IssueID
	cid := deskFindResult(prep.Items, "C").IssueID
	h.fail = cid
	req := p.DeskReleaseRequest{Scope: scope, Revision: 1, Keys: []string{"A", "B", "C"}}
	res, err := s.DeskRelease(ctx, req)
	if err != nil || h.removeCount() != 0 || len(res.Receipts) != 0 {
		t.Fatalf("released before independent item verified: %+v %v", res, err)
	}
	h.fail = ""
	res, err = s.DeskRelease(ctx, req)
	if err != nil || len(res.Receipts) != 2 || !deskFindResult(res.Items, "C").KeptIgnored || !slices.Equal(h.verified[bid], []string{"acme/demo#" + aid}) {
		t.Fatalf("release %+v %v edges %+v", res, err, h.verified)
	}
	held, _ := h.Get(ctx, cid)
	if !hasTemporaryIgnore(held) {
		t.Fatal("removed requested hold")
	}
}

func TestDeskStopAfterUnconfirmedRemoval(t *testing.T) {
	s, h, _ := withTempIgnoreServer(t, "ready")
	items := []p.DeskItemIntent{deskItem("A", "first", "one", "rA"), deskItem("B", "second", "two", "rB")}
	scope := deskSeedSeries(t, s, "cl", 1, items, nil)
	ctx := t.Context()
	prep, err := s.DeskPrepare(ctx, scope, 1)
	if err != nil || len(prep.Conflicts) > 0 {
		t.Fatalf("%+v %v", prep, err)
	}
	h.failRemove = errors.New("ambiguous")
	req := p.DeskReleaseRequest{Scope: scope, Revision: 1, Keys: []string{"A", "B"}}
	res, err := s.DeskRelease(ctx, req)
	if err != nil || len(res.Receipts) != 0 || h.removeCount() != 0 {
		t.Fatalf("continued past failed removal: %+v %v", res, err)
	}
	// The earlier removal becomes visible after the failed readback.
	id := deskFindResult(prep.Items, "A").IssueID
	h.mu.Lock()
	i := h.remote[id]
	i.Labels = slices.DeleteFunc(slices.Clone(i.Labels), func(v string) bool { return v == p.TemporaryIgnoreLabel })
	h.remote[id] = i
	h.mu.Unlock()
	res, err = s.DeskRelease(ctx, req)
	if err != nil || len(res.Receipts) != 2 || h.removeCount() != 1 {
		t.Fatalf("pending removal not reconciled: %+v %v", res, err)
	}
}
