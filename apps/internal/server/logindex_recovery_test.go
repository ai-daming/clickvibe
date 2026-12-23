package server

// Failure/recovery around the cached inline log-index handle: an index
// file removed out-of-band must not swallow the first new event — the
// legacy inline behaviour recreated the file and wrote the event, and the
// cached-handle fast path must preserve that, including the legacy-gap
// diagnostic and the explicit rebuild.

import (
	"os"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestIdx639InlineWriteRecreatesDeletedIndex(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	claim := j.Claim
	project, issue := pr.Name, j.Issue.ID
	base := time.Date(2025, 6, 1, 9, 0, 0, 0, time.UTC)
	idx639Log(t, s, claim, p.Event{ID: "pre", Kind: "command", Text: "before deletion", Time: base.Format(time.RFC3339Nano)})
	if page := idx639MustPage(t, s, p.LogQuery{Project: project, Issue: issue, Agent: "idx", Page: 1, Limit: 10}); len(page.Events) != 1 {
		t.Fatalf("pre-deletion page: %+v", page)
	}
	// Warm the cached handle is already done by the pre write; now delete
	// only the index database out-of-band, the shape the stat liveness
	// check is meant to cover.
	if err := os.Remove(s.logIndexPath()); err != nil {
		t.Fatal(err)
	}
	// The first event after the deletion must recreate the index and be
	// written into it; skipping it with ErrLogIndexMissing loses a fact
	// the legacy per-write path recorded.
	idx639Log(t, s, claim, p.Event{ID: "post", Kind: "note", Text: "first after deletion", Time: base.Add(time.Second).Format(time.RFC3339Nano)})
	page := idx639MustPage(t, s, p.LogQuery{Project: project, Issue: issue, Agent: "idx", Page: 1, Limit: 10})
	if len(page.Events) != 1 || page.Events[0].Summary != "first after deletion" {
		t.Fatalf("first event after deletion must be written, got %+v", page.Events)
	}
	// The recreated index no longer covers pre-deletion history: the gap
	// must stay explicit, not silently complete.
	st0 := s.LogIndexStatus(t.Context())
	if st0.State != "stale" || len(st0.Diagnostic) == 0 {
		t.Fatalf("recreated index must report the legacy gap explicitly: %+v", st0)
	}
	foundGap := false
	for _, g := range page.Incomplete {
		if g.Scope == "*" && strings.Contains(g.Reason, "历史日志尚未回填索引") {
			foundGap = true
		}
	}
	if !foundGap {
		t.Fatalf("deleted-index history must be reported as a gap: %+v", page.Incomplete)
	}
	// Rebuild behaviour is unchanged: backfill restores the pre-deletion
	// event alongside the recreated one.
	st, err := s.RebuildLogIndex(t.Context())
	if err != nil || st.State != "ready" {
		t.Fatalf("rebuild after recovery: %+v err=%v", st, err)
	}
	if st := s.LogIndexStatus(t.Context()); st.State != "ready" {
		t.Fatalf("post-rebuild status: %+v", st)
	}
	after := idx639MustPage(t, s, p.LogQuery{Project: project, Issue: issue, Agent: "idx", Page: 1, Limit: 10})
	got := make([]string, 0, len(after.Events))
	for _, e := range after.Events {
		got = append(got, e.Summary)
	}
	if len(got) != 2 || got[0] != "before deletion" || got[1] != "first after deletion" {
		t.Fatalf("rebuild must restore pre-deletion history: %v", got)
	}
}
