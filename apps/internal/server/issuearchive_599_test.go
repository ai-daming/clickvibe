package server

// #599 event-layer fixes: the pack must never delete a source before the
// replacement archive verified (conflict sources stay, failures are
// retryable and idempotent), the merge follows the online filename order,
// LogsQuery dedupes identical residue and refuses conflicting residue, the
// 210-day compaction emits one queryable kind=summary evidence event and
// keeps #589's model_in/model_out collaboration metadata while stripping
// bodies, the legacy no-marks versions get one startup import from the
// closed decisions, a slow host no longer stalls other projects' sweeps,
// and a manual approval really ends the issue.

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// saveArchive failing at the ".new" staging handoff must leave every
// online source untouched and any existing good archive byte-identical;
// a first pack and an incremental pack alike recover by plain retry, and
// a ".new" path occupied by a non-empty directory fails the same way.
func TestArchiveSaveFailureKeepsSources(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	logEvent(t, s, j.Claim, "e1", "done", "first result", seed.head)

	base := s.now()
	s.now = func() time.Time { return base.Add(31 * 24 * time.Hour) }
	s.sweepIssueArchives(context.Background())
	if n := onlineEventCount(t, s, "demo", "opaque"); n != 0 {
		t.Fatalf("first pack incomplete: %d", n)
	}
	good, _, err := loadArchive(filepath.Join(s.iaDir("demo", "opaque"), issueArchiveFile))
	if err != nil {
		t.Fatal(err)
	}
	pack := filepath.Join(s.iaDir("demo", "opaque"), issueArchiveFile)
	first, err := os.ReadFile(pack)
	if err != nil {
		t.Fatal(err)
	}

	// Incremental pack with the ".new" path occupied by a non-empty
	// directory — the same failure the production rename hits — the late
	// source must survive and the good archive must not change.
	logEvent(t, s, j.Claim, "e2", "done", "late result", seed.head)
	stage := filepath.Join(s.iaDir("demo", "opaque"), issueArchiveFile+".new")
	if err := os.MkdirAll(stage, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stage, "payload"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	s.sweepIssueArchives(context.Background())
	if n := onlineEventCount(t, s, "demo", "opaque"); n != 1 {
		t.Fatalf("staged failure lost the online source: %d", n)
	}
	after, err := os.ReadFile(pack)
	if err != nil || string(after) != string(first) {
		t.Fatalf("good archive changed on staging failure: %v", err)
	}

	// The same occupied directory still blocks: the sweep again keeps
	// the source and the archive exactly as it was.
	if err := os.MkdirAll(stage, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stage, "payload"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	s.sweepIssueArchives(context.Background())
	if n := onlineEventCount(t, s, "demo", "opaque"); n != 1 {
		t.Fatalf("occupied stage lost the online source: %d", n)
	}
	if st := s.IssueArchiveStatus("demo", "opaque"); st.Phase != "compressed" || st.Archived != len(good.Events) {
		t.Fatalf("status after failed stages: %+v", st)
	}

	// Plain retry after removing the obstruction: everything lands, and a
	// further sweep is idempotent.
	if err := os.RemoveAll(stage); err != nil {
		t.Fatal(err)
	}
	s.sweepIssueArchives(context.Background())
	if n := onlineEventCount(t, s, "demo", "opaque"); n != 0 {
		t.Fatalf("retry did not pack: %d", n)
	}
	now, _, err := loadArchive(pack)
	if err != nil || len(authoredEvents(now.Events)) != 2 {
		t.Fatalf("retry archive: %d %v", len(now.Events), err)
	}
	firstSweep, err := os.ReadFile(pack)
	if err != nil {
		t.Fatal(err)
	}
	s.sweepIssueArchives(context.Background())
	again, err := os.ReadFile(pack)
	if err != nil || string(again) != string(firstSweep) {
		t.Fatalf("retry sweep is not idempotent: %v", err)
	}
	_ = good
}

// The pack follows the online filename order — the events of one wall
// time keep their original relative order — and a source whose ID the
// archive already carries with different content is a conflict: nothing
// is deleted and nothing is overwritten. An identical residue is
// reclaimed without any archive write.
func TestPackOrderAndConflictSource(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	at := s.now().UTC().Format(time.RFC3339Nano)
	for i := 1; i <= 4; i++ {
		e := p.Event{ID: fmt.Sprintf("e%d", i), Agent: "w", Role: "worker", Kind: "done", Text: fmt.Sprintf("r%d", i), Commits: []string{seed.head}, Session: p.RunSession(j.Claim)}
		if err := s.Log(context.Background(), j.Claim, e); err != nil {
			t.Fatal(err)
		}
	}
	// Force all four onto one recorded instant to expose any map-order
	// dependency in the merge.
	dir := s.logdir("demo", "opaque")
	names, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range names {
		if f.IsDir() {
			continue
		}
		path := filepath.Join(dir, f.Name())
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var e p.Event
		if err := json.Unmarshal(b, &e); err != nil {
			t.Fatal(err)
		}
		e.Time = at
		if b, err = json.Marshal(e); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, b, 0600); err != nil {
			t.Fatal(err)
		}
	}

	// The expected order is read back from the filenames themselves BEFORE
	// the sweep: the sweep reclaims every source, so reading afterwards
	// would walk an empty directory and make any order assertion pass
	// vacuously. The count is asserted explicitly.
	names, err = os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	online := 0
	for _, f := range names {
		if !f.IsDir() {
			online++
		}
	}
	if n := authoredOnlineCount(t, s, "demo", "opaque"); n != 4 {
		t.Fatalf("expected 4 authored online sources before the sweep, got %d", n)
	}
	byName := map[string]string{} // filename -> text
	order := make([]string, 0, len(names))
	for _, f := range authoredOnline(t, s, "demo", "opaque") {
		byName[f.name] = f.event.Text
		order = append(order, f.name)
	}

	base := s.now()
	s.now = func() time.Time { return base.Add(31 * 24 * time.Hour) }
	s.sweepIssueArchives(context.Background())

	// The archive event order is exactly the pre-sweep online filename
	// order — the original relative order of the merged round, never a
	// map iteration.
	a, _, err := loadArchive(filepath.Join(s.iaDir("demo", "opaque"), issueArchiveFile))
	if err != nil {
		t.Fatal(err)
	}
	authored := authoredEvents(a.Events)
	if len(authored) != 4 {
		t.Fatalf("archive: %d authored events", len(authored))
	}
	for i, name := range order {
		if authored[i].Text != byName[name] {
			t.Fatalf("merge order broken at %d: %q != filename order %q", i, authored[i].Text, byName[name])
		}
	}

	// Same ID, different content still online: a conflict stops the sweep
	// for the issue, deletes nothing and overwrites nothing. The residue
	// carries the archived event's own authored fields except the text.
	pack := filepath.Join(s.iaDir("demo", "opaque"), issueArchiveFile)
	before, err := os.ReadFile(pack)
	if err != nil {
		t.Fatal(err)
	}
	conflict := authored[0]
	conflict.Text = "rewritten"
	writeOnline(t, s, "demo", "opaque", conflict)
	s.sweepIssueArchives(context.Background())
	if n := onlineEventCount(t, s, "demo", "opaque"); n != 1 {
		t.Fatalf("conflicting source was deleted: %d", n)
	}
	after, err := os.ReadFile(pack)
	if err != nil || string(after) != string(before) {
		t.Fatalf("conflicting source overwrote the archive: %v", err)
	}

	// An identical residue is reclaimed without any archive write.
	writeOnline(t, s, "demo", "opaque", authored[0])
	s.sweepIssueArchives(context.Background())
	if n := onlineEventCount(t, s, "demo", "opaque"); n != 0 {
		t.Fatalf("identical residue not reclaimed: %d", n)
	}
	after, err = os.ReadFile(pack)
	if err != nil || string(after) != string(before) {
		t.Fatalf("dedupe-only round rewrote the archive: %v", err)
	}
}

// A source residue after packing: identical content is deduped to one
// query copy, a same-ID different-content residue fails the query with a
// conflict instead of silently returning both or either.
func TestLogsQueryResidueDedupAndConflict(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	logEvent(t, s, j.Claim, "e1", "done", "result", seed.head)

	base := s.now()
	s.now = func() time.Time { return base.Add(31 * 24 * time.Hour) }
	s.sweepIssueArchives(context.Background())

	// Identical residue (server-side record restored byte for byte).
	stored, _, err := loadArchive(filepath.Join(s.iaDir("demo", "opaque"), issueArchiveFile))
	if err != nil || len(authoredEvents(stored.Events)) != 1 {
		t.Fatalf("pack: %v", err)
	}
	e := authoredEvents(stored.Events)[0]
	writeOnline(t, s, "demo", "opaque", e)
	logs, err := s.Logs(t.Context(), "demo", "opaque")
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, l := range logs {
		if l.ID == e.ID {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("identical residue served %d times", count)
	}

	// Conflicting residue: the query must fail, never truncate silently.
	e.Text = "rewritten"
	writeOnline(t, s, "demo", "opaque", e)
	if _, err := s.Logs(t.Context(), "demo", "opaque"); err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("conflicting residue not reported: %v", err)
	}
}

// The 210-day compaction keeps the goal, the delivered result, the
// evidence, the review and the PR facts in one system-authored summary
// event the plain log query and export can retrieve, keeps decisions,
// human records and model_in/model_out collaboration metadata while
// stripping the model bodies, and repeats without ever duplicating the
// summary.
func TestCompactionSummaryAndModelMetadata(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	logEvent(t, s, j.Claim, "e1", "done", "final result", seed.head)
	logEvent(t, s, j.Claim, "e2", "talk", "noise")
	if err := s.Log(t.Context(), j.Claim, p.Event{ID: "m1", Agent: "w", Role: "worker", Kind: "model_in", To: "1/2", Text: "secret prompt body", Session: p.RunSession(j.Claim)}); err != nil {
		t.Fatal(err)
	}
	if err := s.Log(t.Context(), j.Claim, p.Event{ID: "m2", Agent: "w", Role: "worker", Kind: "model_out", To: "2/2", Text: "secret model output", Session: p.RunSession(j.Claim)}); err != nil {
		t.Fatal(err)
	}

	base := s.now()
	s.now = func() time.Time { return base.Add(211 * 24 * time.Hour) }
	s.sweepIssueArchives(context.Background())

	logs, err := s.LogsQuery(t.Context(), p.LogQuery{Project: "demo", Issue: "opaque", Kind: "summary"})
	if err != nil || len(logs) != 1 {
		t.Fatalf("summary event query: %d %v", len(logs), err)
	}
	sum := logs[0]
	for _, want := range []string{"work", "goal", "done", seed.head} {
		if !strings.Contains(sum.Text, want) {
			t.Fatalf("summary event misses %q: %q", want, sum.Text)
		}
	}
	if sum.Agent != "team" || sum.Role != "system" {
		t.Fatalf("summary author: %+v", sum)
	}

	// Model rounds survive with their bodies and metadata (#636 keeps
	// originals permanently), and the original fingerprints still dedupe
	// a replay.
	logs, err = s.Logs(t.Context(), "demo", "opaque")
	if err != nil {
		t.Fatal(err)
	}
	bodies := 0
	for _, e := range logs {
		if e.Kind == "model_in" || e.Kind == "model_out" {
			if e.Text == "" {
				t.Fatalf("compaction stripped a model body: %+v", e)
			}
			if e.Session == "" || e.To == "" {
				t.Fatalf("compaction dropped model metadata: %+v", e)
			}
			bodies++
		}
	}
	if bodies != 2 {
		t.Fatalf("model rounds kept: %d", bodies)
	}
	if err := s.Log(t.Context(), j.Claim, p.Event{ID: "m1", Agent: "w", Role: "worker", Kind: "model_in", To: "1/2", Text: "secret prompt body", Session: p.RunSession(j.Claim)}); err != nil {
		t.Fatalf("replay of original model_in after compaction: %v", err)
	}
	if n := onlineEventCount(t, s, "demo", "opaque"); n != 0 {
		t.Fatalf("model_in replay landed online: %d", n)
	}

	// A second sweep never adds a second summary.
	s.sweepIssueArchives(context.Background())
	logs, err = s.LogsQuery(t.Context(), p.LogQuery{Project: "demo", Issue: "opaque", Kind: "summary"})
	if err != nil || len(logs) != 1 {
		t.Fatalf("summary duplicated: %d %v", len(logs), err)
	}
}

// A genuinely old deployment has no ends marks at all: the first
// maintenance startup imports exactly the closed, merged decisions that
// are not active and not already archived, stamping today's time — never
// a directory age — and re-running imports nothing new.
func TestLegacyImportFirstStartup(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	// The old deployment's own online record: without a real legacy event
	// there is no local archival data, and the import must not spend a
	// host read on the issue at all (a separate test pins that).
	logEvent(t, s, j.Claim, "old1", "done", "legacy online record", seed.head)
	// Roll the deployment back to a pre-#599 state: no mark, no archive.
	if err := os.Remove(s.endmarkPath("demo", "opaque")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(s.iaDir("demo", "opaque")); err != nil {
		t.Fatal(err)
	}

	before := f.gets.Load()
	s.importLegacyEnds(t.Context())
	m, ok := s.readIssueEnd("demo", "opaque")
	if !ok || m.EndedAt.IsZero() {
		t.Fatalf("legacy closed decision not imported: %+v ok=%v", m, ok)
	}
	if f.gets.Load() <= before {
		t.Fatal("legacy import never confirmed the closed issue against the host")
	}
	first := m.EndedAt

	// The import is idempotent: a second startup never re-stamps.
	s.now = func() time.Time { return first.Add(time.Hour) }
	s.importLegacyEnds(t.Context())
	m, _ = s.readIssueEnd("demo", "opaque")
	if !m.EndedAt.Equal(first) {
		t.Fatalf("import re-stamped an existing mark: %v -> %v", first, m.EndedAt)
	}
}

// A project busy at the one-shot import never falls out of the import
// for good: once its lock is released in this process, the import
// retries, confirms against the host and stamps the mark.
func TestLegacyImportBusyProjectRecovers(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	logEvent(t, s, j.Claim, "old1", "done", "legacy online record", seed.head)
	if err := os.Remove(s.endmarkPath("demo", "opaque")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(s.iaDir("demo", "opaque")); err != nil {
		t.Fatal(err)
	}
	unlock := s.pl("demo")
	unlock.Lock() // the project is busy when the import starts
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.importLegacyEnds(t.Context())
	}()
	time.Sleep(100 * time.Millisecond) // the import meets the busy lock
	unlock.Unlock()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("legacy import never finished behind the busy lock")
	}
	if m, ok := s.readIssueEnd("demo", "opaque"); !ok || m.EndedAt.IsZero() {
		t.Fatalf("busy project never recovered its legacy import: %+v ok=%v", m, ok)
	}
}

// An old completed issue with no local archival record at all — no online
// events, no archive, no artifacts — is unknown history: the import never
// queries the host for it and never stamps it.
func TestLegacyImportNoLocalRecordNoHost(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	_, _ = finishIssue(t, s, f)
	if err := os.Remove(s.endmarkPath("demo", "opaque")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(s.iaDir("demo", "opaque")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(s.logdir("demo", "opaque")); err != nil {
		t.Fatal(err)
	}
	before := f.gets.Load()
	s.importLegacyEnds(t.Context())
	if f.gets.Load() != before {
		t.Fatalf("host queried for an issue with no local record: %d", f.gets.Load())
	}
	if _, ok := s.readIssueEnd("demo", "opaque"); ok {
		t.Fatal("mark stamped without any host confirmation")
	}
}

// A slow host read for one project must not stall another project's
// archival: the sweep runs the due issues concurrently and B packs while
// A is still waiting on its host.
func TestSlowHostOtherProjectProgresses(t *testing.T) {
	t.Parallel()
	d := testRepo(t)
	slow := &blockingHost{fixture: &fixture{issues: []p.Issue{{ID: "slowid", Title: "slow", Body: "goal"}}, base: seed.base}, release: make(chan struct{}), entered: make(chan struct{})}
	fast := &fixture{issues: []p.Issue{{ID: "fastid", Title: "fast", Body: "goal"}}, base: seed.base}
	root := t.TempDir()
	s, err := New(root, []p.Project{
		{Name: "slowp", Kind: "local", Path: d, Base: "main"},
		{Name: "fastp", Kind: "local", Path: d, Base: "main"},
	}, map[string]p.Host{"slowp": slow, "fastp": fast}, true)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	// Deliver both issues, one claim at a time; the hand-out order is the
	// lane's, not ours.
	claims := map[string]p.Job{}
	for len(claims) < 2 {
		j, err := s.Claim(ctx)
		if err != nil || j.Claim == "" || claims[j.Issue.ID].Claim != "" {
			t.Fatalf("claim: %+v %v", j, err)
		}
		claims[j.Issue.ID] = j
		h := seed.head
		if j.Base != seed.base {
			h = gitTest(t, j.Project.Path, "commit-tree", "HEAD^{tree}", "-p", j.Base, "-m", "candidate")
		}
		gitTest(t, j.Project.Path, "update-ref", "refs/heads/"+j.Branch, h)
		r := p.Result{Status: "ready", Head: h, Review: p.Review{Decision: "approve", Message: "ok", Head: h, Base: j.Base, Digest: j.Digest}}
		if err := s.Finish(ctx, j.Claim, r); err != nil {
			t.Fatal(err)
		}
		if err := s.Log(ctx, j.Claim, p.Event{ID: "e1", Agent: "w", Role: "worker", Kind: "done", Text: "result", Commits: []string{h}}); err != nil {
			t.Fatal(err)
		}
	}
	base := s.now()
	s.now = func() time.Time { return base.Add(31 * 24 * time.Hour) }
	slow.block.Store(true) // block only the sweep's host verification
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.sweepIssueArchives(context.Background())
	}()

	// While the slow host read is genuinely still blocked — confirmed by
	// its entered signal, never by a fixed sleep — the fast project's
	// issue is already packed: one project's slow host never stalls
	// another's record.
	select {
	case <-slow.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("slow host Get never started")
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if fn := onlineEventCount(t, s, "fastp", "fastid"); fn == 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if onlineEventCount(t, s, "fastp", "fastid") != 0 {
		t.Fatal("fast project stalled behind a slow host")
	}
	if sn := authoredOnlineCount(t, s, "slowp", "slowid"); sn != 1 {
		t.Fatalf("slow issue packed before its host answered: %d", sn)
	}
	close(slow.release)
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("sweep never finished the slow project")
	}
}

// A manual approval on a manual project ends the issue for real: the end
// mark is written and a release without terminal state never rewrites it.
func TestManualApprovalEndsIssue(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, true)
	j, r := ready(t, s)
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.readIssueEnd("demo", "opaque"); ok {
		t.Fatal("manual issue end-marked before approval")
	}
	if err := s.Act(t.Context(), p.Action{Project: "demo", Issue: j.Issue.ID, Action: "approve", Head: r.Head}); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 {
		t.Fatalf("manual approval did not merge: %d", f.merges)
	}
	if m, ok := s.readIssueEnd("demo", "opaque"); !ok || m.EndedAt.IsZero() {
		t.Fatalf("manual approval did not end the issue: %+v ok=%v", m, ok)
	}
	stamp, _ := s.readIssueEnd("demo", "opaque")

	// A later non-terminal release must never rewrite or withdraw a real
	// terminal mark set by afterMerge.
	if err := s.Finish(t.Context(), j.Claim, r); err == nil {
		t.Fatal("stale finish must be refused")
	}
	m, ok := s.readIssueEnd("demo", "opaque")
	if !ok || !m.EndedAt.Equal(stamp.EndedAt) {
		t.Fatalf("terminal mark rewritten outside afterMerge: %+v", m)
	}

	// The approval's own audit record is archival data like any other:
	// past the online window every original — the human approve included —
	// leaves the online directory, the archive carries exactly one human
	// approve whose text is exactly the approved candidate head, and the
	// same record is still queryable after the 210-day compaction.
	s.now = func() time.Time { return stamp.EndedAt.Add(31 * 24 * time.Hour) }
	s.sweepIssueArchives(context.Background())
	if n := onlineEventCount(t, s, "demo", "opaque"); n != 0 {
		t.Fatalf("online originals survived the window after a manual approval: %d", n)
	}
	logs, err := s.LogsQuery(t.Context(), p.LogQuery{Project: "demo", Issue: "opaque", Kind: "approve"})
	if err != nil || len(logs) != 1 {
		t.Fatalf("archived approval query: %d %v", len(logs), err)
	}
	if logs[0].Role != "human" || logs[0].Text != r.Head {
		t.Fatalf("archived approval is not the candidate head: %+v", logs[0])
	}
	s.now = func() time.Time { return stamp.EndedAt.Add(211 * 24 * time.Hour) }
	s.sweepIssueArchives(context.Background())
	logs, err = s.LogsQuery(t.Context(), p.LogQuery{Project: "demo", Issue: "opaque", Kind: "approve"})
	if err != nil || len(logs) != 1 || logs[0].Text != r.Head {
		t.Fatalf("approval not queryable after compaction: %d %v", len(logs), err)
	}
}

// A corrupt archive plus online increments is bad-pack-plus-retry: the
// sweep keeps the sources, reports corruption, and a repaired archive
// lets the next round pack exactly once.
func TestBadArchiveRetry(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	logEvent(t, s, j.Claim, "e1", "done", "first", seed.head)

	base := s.now()
	s.now = func() time.Time { return base.Add(31 * 24 * time.Hour) }
	s.sweepIssueArchives(context.Background())
	pack := filepath.Join(s.iaDir("demo", "opaque"), issueArchiveFile)
	b, err := os.ReadFile(pack)
	if err != nil {
		t.Fatal(err)
	}

	// Bad pack: late event arrives, archive tail corrupted.
	logEvent(t, s, j.Claim, "e2", "done", "second", seed.head)
	if err := os.WriteFile(pack, b[:len(b)-4], 0600); err != nil {
		t.Fatal(err)
	}
	s.sweepIssueArchives(context.Background())
	if n := onlineEventCount(t, s, "demo", "opaque"); n != 1 {
		t.Fatalf("bad pack deleted its source: %d", n)
	}
	if st := s.IssueArchiveStatus("demo", "opaque"); st.Phase != "corrupt" {
		t.Fatalf("corruption not reported: %+v", st)
	}

	// Repair: restore the intact archive bytes, retry packs exactly the
	// late event and nothing else.
	if err := os.WriteFile(pack, b, 0600); err != nil {
		t.Fatal(err)
	}
	s.sweepIssueArchives(context.Background())
	if n := onlineEventCount(t, s, "demo", "opaque"); n != 0 {
		t.Fatalf("repaired pack did not reclaim: %d", n)
	}
	a, _, err := loadArchive(pack)
	if err != nil || len(authoredEvents(a.Events)) != 2 {
		t.Fatalf("repaired archive: %d %v", len(a.Events), err)
	}
}

func writeOnline(t *testing.T, s *Server, project, issue string, e p.Event) {
	t.Helper()
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.logdir(project, issue), e.ID+".json"), b, 0600); err != nil {
		t.Fatal(err)
	}
}

// blockingHost blocks one Get until its release channel closes, so the
// test controls exactly when the host answers.
type blockingHost struct {
	*fixture
	block   atomic.Bool
	release chan struct{}
	entered chan struct{}
	once    sync.Once
}

func (h *blockingHost) Get(ctx context.Context, id string) (p.Issue, error) {
	if h.block.Load() {
		h.once.Do(func() { close(h.entered) })
		select {
		case <-h.release:
		case <-ctx.Done():
			return p.Issue{}, ctx.Err()
		}
	}
	return h.fixture.Get(ctx, id)
}

// Model metadata integrity: an intact model_in/model_out record in a
// compressed (not yet compacted) archive is fingerprint-verified like
// every other event — rewriting its body without the matching print is
// refused and keeps every source — while only the body-compacted
// compaction residue is exempted, and a model event arriving after the
// compaction never re-introduces its body permanently.
func TestArchiveModelMetadataFingerprintGuard(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	logEvent(t, s, j.Claim, "e1", "done", "final result", seed.head)
	mid := hash(j.Claim, "m1")
	if err := s.Log(t.Context(), j.Claim, p.Event{ID: "m1", Agent: "w", Role: "worker", Kind: "model_in", To: "1/2", Text: "secret prompt body", Session: p.RunSession(j.Claim)}); err != nil {
		t.Fatal(err)
	}
	base := s.now()
	s.now = func() time.Time { return base.Add(31 * 24 * time.Hour) }
	s.sweepIssueArchives(context.Background())
	pack := filepath.Join(s.iaDir("demo", "opaque"), issueArchiveFile)
	a, _, err := loadArchive(pack)
	if err != nil || a.Phase != "compressed" {
		t.Fatalf("pack: %q %v", a.Phase, err)
	}

	// Tamper with the intact model body, keep the prints, keep the gzip
	// CRC valid: the archive must refuse to read at all.
	tampered := a
	tampered.Events = append([]p.Event(nil), a.Events...) // never alias the record under repair
	for i := range tampered.Events {
		if tampered.Events[i].ID == mid {
			tampered.Events[i].Text = "rewritten body"
		}
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if err := json.NewEncoder(gz).Encode(tampered); err != nil {
		t.Fatal(err)
	}
	gz.Close()
	if err := os.WriteFile(pack, buf.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadArchiveLenient(pack); err == nil || !strings.Contains(err.Error(), "fingerprint") {
		t.Fatalf("tampered model body not refused: %v", err)
	}
	if st := s.IssueArchiveStatus("demo", "opaque"); st.Phase != "corrupt" {
		t.Fatalf("tampered model body not reported: %+v", st)
	}
	// A new online increment survives: corruption conservatively stops
	// the sweep for the issue. The increment is written directly, because
	// a Log replay against a corrupt archive correctly refuses to answer.
	late := p.Event{ID: hash(j.Claim, "e2"), Agent: "w", Role: "worker", Kind: "done", Text: "late result", Commits: []string{seed.head}, Project: "demo", Issue: "opaque", Time: s.now().UTC().Format(time.RFC3339Nano)}
	writeOnline(t, s, "demo", "opaque", late)
	s.sweepIssueArchives(context.Background())
	if n := onlineEventCount(t, s, "demo", "opaque"); n != 1 {
		t.Fatalf("corrupt archive sweep deleted the source: %d", n)
	}

	// Repair, then compact: the compacted residue legitimately carries an
	// empty body with the original fingerprint, and a late model round
	// joins the record in full — but its body never reappears once the
	// next maintenance has compacted it again.
	if err := s.saveArchive(s.iaDir("demo", "opaque"), a); err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return base.Add(211 * 24 * time.Hour) }
	s.sweepIssueArchives(context.Background())
	// #636: the summary is written once per cycle; the header stays
	// "compressed" — "compacted" names only pre-#636 reduced packages.
	if st := s.IssueArchiveStatus("demo", "opaque"); st.Phase != "compressed" {
		t.Fatalf("compaction: %+v", st)
	}
	if err := s.Log(t.Context(), j.Claim, p.Event{ID: "m2", Agent: "w", Role: "worker", Kind: "model_out", To: "2/2", Text: "late model output", Session: p.RunSession(j.Claim)}); err != nil {
		t.Fatal(err)
	}
	s.sweepIssueArchives(context.Background())
	logs, err := s.Logs(t.Context(), "demo", "opaque")
	if err != nil {
		t.Fatal(err)
	}
	m2 := p.Event{}
	for _, e := range logs {
		if e.Kind == "model_out" {
			m2 = e
		}
		// #636: compaction keeps every original — a late model round's
		// body stays queryable for good, never stripped by age.
		if (e.Kind == "model_in" || e.Kind == "model_out") && e.Text == "" {
			t.Fatalf("compaction stripped a model body: %+v", e)
		}
	}
	if m2.Text != "late model output" {
		t.Fatalf("late model round lost its body: %+v", m2)
	}
	if m2.Session == "" || m2.To != "2/2" {
		t.Fatalf("late model round lost its collaboration metadata: %+v", m2)
	}
	if n := onlineEventCount(t, s, "demo", "opaque"); n != 0 {
		t.Fatalf("late model round never merged: %d", n)
	}
	// The old-versus-new distinction holds across cycles: the compacted
	// old entry still dedupes on its original fingerprint, and the new
	// entry's own full fingerprint judges its replays.
	if err := s.Log(t.Context(), j.Claim, p.Event{ID: "m2", Agent: "w", Role: "worker", Kind: "model_out", To: "2/2", Text: "late model output", Session: p.RunSession(j.Claim)}); err != nil {
		t.Fatalf("replay of the new model round after recompaction: %v", err)
	}
	err = s.Log(t.Context(), j.Claim, p.Event{ID: "m2", Agent: "w", Role: "worker", Kind: "model_out", To: "2/2", Text: "rewritten output", Session: p.RunSession(j.Claim)})
	if err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("same-ID different-body model round not a conflict: %v", err)
	}
	if n := onlineEventCount(t, s, "demo", "opaque"); n != 0 {
		t.Fatalf("model replays landed online: %d", n)
	}
}

// Temporary and formal artifact content whose expiry work is already done
// — verified tombstones, no operable copy left — never wakes the host
// again: repeated sweeps cost zero host reads.
func TestExpiredArtifactsRepeatedSweepNoHost(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	tempDigest := putArtifact(t, s, "demo", "opaque", "screenshots/shot.png", "temp shot")
	if err := s.Log(t.Context(), j.Claim, pEventArtifact(tempDigest, "screenshots/shot.png")); err != nil {
		t.Fatal(err)
	}
	formalDigest := putArtifact(t, s, "demo", "opaque", "acceptance/late.pdf", "formal late")
	if err := s.Log(t.Context(), j.Claim, pEventArtifact(formalDigest, "acceptance/late.pdf")); err != nil {
		t.Fatal(err)
	}
	base := s.now()
	s.now = func() time.Time { return base.Add(31 * 24 * time.Hour) }
	s.sweepIssueArchives(context.Background()) // temp tombstoned, formal compressed
	s.now = func() time.Time { return base.Add(211 * 24 * time.Hour) }
	s.sweepIssueArchives(context.Background()) // formal expired, archive compacted
	if st := s.artifactStatus("demo", "opaque", tempDigest); st != "expired" {
		t.Fatalf("temp artifact not expired: %q", st)
	}
	if st := s.artifactStatus("demo", "opaque", formalDigest); st != "expired" {
		t.Fatalf("formal artifact not expired: %q", st)
	}
	gets := f.gets.Load()
	s.now = func() time.Time { return base.Add(213 * 24 * time.Hour) }
	s.sweepIssueArchives(context.Background())
	s.sweepIssueArchives(context.Background())
	if f.gets.Load() != gets {
		t.Fatalf("fully expired artifacts woke the host: %d -> %d", gets, f.gets.Load())
	}
}
