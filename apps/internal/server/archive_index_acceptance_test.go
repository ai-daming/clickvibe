package server

// End-to-end acceptance fixtures for #639: one real Server over a mixed log
// history (online records, a legacy gzip archive, a new segmented archive and
// late/resent records) plus a second project for cross-scope checks. The
// tests in this file are deliberately self-contained and use their own fixture
// helpers so they do not collide with the implementation tests owned by the
// index/protocol workers.

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	acc639OldIssue  = "oldissue"
	acc639SegIssue  = "segissue"
	acc639Hidden    = "hidden"
	acc639LargeBody = 600 << 10 // >= segBodyMin (512 KiB)
)

type acc639History struct {
	s        *Server
	root     string
	fixtures map[string]*fixture
	claims   map[string]string // project/issue -> claim
}

func acc639NewServer(t *testing.T) *acc639History {
	t.Helper()
	projects := []p.Project{
		{Name: "demo", Kind: "local", Path: testRepo(t), Base: "main"},
		{Name: "seg", Kind: "local", Path: testRepo(t), Base: "main"},
		{Name: "other", Kind: "local", Path: testRepo(t), Base: "main"},
	}
	fixtures := map[string]*fixture{
		"demo": {issues: []p.Issue{
			{ID: acc639OldIssue, Title: "old issue", Body: "old goal"},
		}, base: seed.base},
		"seg": {issues: []p.Issue{
			{ID: acc639SegIssue, Title: "segmented issue", Body: "segmented goal"},
		}, base: seed.base},
		"other": {issues: []p.Issue{
			{ID: acc639Hidden, Title: "hidden issue", Body: "hidden goal"},
		}, base: seed.base},
	}
	root := t.TempDir()
	s, err := New(root, projects, map[string]p.Host{"demo": fixtures["demo"], "seg": fixtures["seg"], "other": fixtures["other"]}, true)
	if err != nil {
		t.Fatal(err)
	}
	return &acc639History{s: s, root: root, fixtures: fixtures, claims: map[string]string{}}
}

func (h *acc639History) claimFor(t *testing.T, project, issue string) string {
	t.Helper()
	if c, ok := h.claims[project+"/"+issue]; ok {
		return c
	}
	t.Fatalf("no claim recorded for %s/%s", project, issue)
	return ""
}

// acc639Log records one event under an already claimed issue. Time is always
// explicit so ordering across online and archived sources is deterministic.
func acc639Log(t *testing.T, s *Server, claim string, e p.Event) {
	t.Helper()
	if e.Agent == "" {
		e.Agent = "dev"
	}
	if e.Role == "" {
		e.Role = "worker"
	}
	if e.Time == "" {
		t.Fatal("acceptance fixture requires an explicit event time")
	}
	if err := s.Log(context.Background(), claim, e); err != nil {
		t.Fatalf("log %s/%s: %v", e.Kind, e.ID, err)
	}
}

// acc639Finish claims and delivers every open issue in the fixture, recording
// the claim so late/resent events can still be logged after archiving.
func (h *acc639History) finishClaims(t *testing.T, logBefore func(project, issue, claim string)) {
	t.Helper()
	for range 8 {
		j, err := h.s.Claim(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if j.Claim == "" {
			return
		}
		h.claims[j.Project.Name+"/"+j.Issue.ID] = j.Claim
		if logBefore != nil {
			logBefore(j.Project.Name, j.Issue.ID, j.Claim)
		}
		head := seed.head
		if j.Base != seed.base {
			head = gitTest(t, j.Project.Path, "commit-tree", "HEAD^{tree}", "-p", j.Base, "-m", "candidate")
		}
		gitTest(t, j.Project.Path, "update-ref", "refs/heads/"+j.Branch, head)
		r := p.Result{Status: "ready", Summary: "done", Head: head,
			Review: p.Review{Decision: "approve", Message: "ok", Head: head, Base: j.Base, Digest: j.Digest}}
		if err := h.s.Finish(context.Background(), j.Claim, r); err != nil {
			t.Fatalf("finish %s/%s: %v", j.Project.Name, j.Issue.ID, err)
		}
	}
	t.Fatal("claim loop did not drain")
}

// acc639Mixed builds the complete mixed-source history:
//   - demo/oldissue: legacy inline events packed into the gzip archive;
//   - demo/segissue: large bodies packed into zstd segment files;
//   - other/hidden: a separate project's private records;
//   - after the archive sweep, late online ("resent") events in both demo
//     issues, including one sharing a timestamp with archived records.
func acc639Mixed(t *testing.T) *acc639History {
	t.Helper()
	// Shrink the segment roll bound so the fixture really creates several
	// segment files; restore it before returning.
	oldMax := segMaxOriginal
	segMaxOriginal = 300 << 10
	defer func() { segMaxOriginal = oldMax }()

	h := acc639NewServer(t)
	tSame := time.Date(2025, 5, 1, 12, 0, 0, 0, time.UTC)
	t0 := tSame.Add(-2 * time.Second)
	t1 := tSame.Add(-1 * time.Second)
	t2 := tSame.Add(2 * time.Second)
	t3 := tSame.Add(3 * time.Second)
	t4 := tSame.Add(4 * time.Second)

	h.finishClaims(t, func(project, issue, claim string) {
		switch project + "/" + issue {
		case "demo/" + acc639OldIssue:
			acc639Log(t, h.s, claim, p.Event{ID: "old-a", Time: t0.Format(time.RFC3339Nano), Kind: "command", Text: "old inline alpha"})
			acc639Log(t, h.s, claim, p.Event{ID: "old-b", Time: tSame.Format(time.RFC3339Nano), Kind: "note", Text: "old inline same timestamp"})
			acc639Log(t, h.s, claim, p.Event{ID: "old-c", Time: t1.Format(time.RFC3339Nano), Kind: "done", Text: "old inline omega"})
		case "seg/" + acc639SegIssue:
			for i := 0; i < 3; i++ {
				body := fmt.Sprintf("large-segment-%d:", i) + strings.Repeat(string(rune('a'+i)), acc639LargeBody)
				at := tSame
				if i == 2 {
					at = t1
				}
				acc639Log(t, h.s, claim, p.Event{
					ID: fmt.Sprintf("seg-%d", i), Time: at.Format(time.RFC3339Nano),
					Kind: "model_in", Text: body,
				})
			}
		case "other/" + acc639Hidden:
			acc639Log(t, h.s, claim, p.Event{ID: "hidden-a", Time: t0.Format(time.RFC3339Nano), Kind: "note", Text: "secret other project body"})
		}
	})

	// Advance past the online window and pack both demo issues plus the
	// other project: oldissue gets a legacy gzip-only archive, segissue a
	// segmented archive.
	base := h.s.now()
	h.s.now = func() time.Time { return base.Add(31 * 24 * time.Hour) }
	h.s.sweepIssueArchives(context.Background())

	// Late online records after the archive switch (as if re-delivered).
	// old-late shares the archived t2 timestamp; seg-late is a new online
	// record in the segmented issue.
	oldClaim := h.claimFor(t, "demo", acc639OldIssue)
	segClaim := h.claimFor(t, "seg", acc639SegIssue)
	acc639Log(t, h.s, oldClaim, p.Event{ID: "old-late", Time: t2.Format(time.RFC3339Nano), Kind: "note", Text: "late online delivery"})
	acc639Log(t, h.s, segClaim, p.Event{ID: "seg-late", Time: t3.Format(time.RFC3339Nano), Kind: "note", Text: "segmented issue late online"})

	_ = t4
	return h
}

// Baseline fixture check: the legacy full read sees every source once with
// its original body reattached from the segment files.
func TestAcc639FixtureMixedSourcesBaseline(t *testing.T) {
	h := acc639Mixed(t)
	es, err := h.s.LogsQuery(context.Background(), p.LogQuery{})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]p.Event{}
	for _, e := range es {
		got[e.ID] = e
	}
	for _, id := range []string{"old-a", "old-b", "old-c", "old-late", "seg-late"} {
		if _, ok := got[archived(h.claimFor(t, "demo", acc639OldIssue), id)]; !ok {
			if _, ok := got[archived(h.claimFor(t, "seg", acc639SegIssue), id)]; !ok {
				t.Fatalf("missing %s in %d events", id, len(es))
			}
		}
	}
	segClaim := h.claimFor(t, "seg", acc639SegIssue)
	for i := 0; i < 3; i++ {
		e, ok := got[archived(segClaim, fmt.Sprintf("seg-%d", i))]
		if !ok {
			t.Fatalf("segmented event seg-%d missing", i)
		}
		if !strings.HasPrefix(e.Text, fmt.Sprintf("large-segment-%d:", i)) || len(e.Text) < acc639LargeBody {
			t.Fatalf("segmented event seg-%d body not reattached: len=%d", i, len(e.Text))
		}
	}
}
