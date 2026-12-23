package server

// Issue-event archival and compaction: terminal protection (only a real
// closed decision after a verified merge marks the end), the 30-day online
// window, the single self-describing compressed archive, the 180-day keep
// and the final compaction to goal/result/approvals/commits/artifact
// evidence, with replay dedup and conflict detection preserved across
// every phase and external reopens, corrupt archives and crash residues
// always conservatively protected.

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
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// finishIssue claims, delivers and merges one issue so afterMerge marks
// its real terminal time.
func finishIssue(t *testing.T, s *Server, f *fixture) (p.Job, string) {
	t.Helper()
	j, r := ready(t, s)
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatal(err)
	}
	if f.closes != 1 {
		t.Fatalf("issue not closed: %+v", f)
	}
	return j, r.Head
}

func logEvent(t *testing.T, s *Server, key, id, kind, text string, commits ...string) p.Event {
	t.Helper()
	e := p.Event{ID: id, Agent: "w", Role: "worker", Kind: kind, Text: text, Commits: commits}
	if err := s.Log(context.Background(), key, e); err != nil {
		t.Fatal(err)
	}
	return e
}

func onlineEventCount(t *testing.T, s *Server, project, issue string) int {
	t.Helper()
	files, err := os.ReadDir(s.logdir(project, issue))
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, f := range files {
		if strings.HasSuffix(f.Name(), ".json") {
			n++
		}
	}
	return n
}

// The delivery-chain audit records (#638) share the issue's event store
// and its pack lifecycle. The archive fixtures assert the pack and query
// mechanics over the events they author themselves, so these helpers
// scope the counts and comparisons to authored (non-delivery) events.
type authoredEventFile struct {
	name  string
	event p.Event
}

func authoredOnline(t *testing.T, s *Server, project, issue string) []authoredEventFile {
	t.Helper()
	files, err := os.ReadDir(s.logdir(project, issue))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []authoredEventFile
	for _, f := range files {
		if !strings.HasSuffix(f.Name(), ".json") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(s.logdir(project, issue), f.Name()))
		if err != nil {
			t.Fatal(err)
		}
		var e p.Event
		if err := json.Unmarshal(b, &e); err != nil {
			t.Fatal(err)
		}
		if e.Kind != deliveryKind {
			out = append(out, authoredEventFile{f.Name(), e})
		}
	}
	return out
}

func authoredOnlineCount(t *testing.T, s *Server, project, issue string) int {
	t.Helper()
	return len(authoredOnline(t, s, project, issue))
}

func authoredEvents(es []p.Event) []p.Event {
	var out []p.Event
	for _, e := range es {
		if e.Kind != deliveryKind {
			out = append(out, e)
		}
	}
	return out
}

// A merged, closed delivery with no pending state marks the real end; an
// active, paused or undelivered issue is never marked.
func TestIssueEndMarkProtection(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	finishIssue(t, s, f)
	if _, ok := s.readIssueEnd("demo", "opaque"); !ok {
		t.Fatal("terminal issue not end-marked")
	}

	// Pause before terminal: no mark, sweep must be a no-op.
	s2, f2, _, _ := setup(t, false)
	j, _ := ready(t, s2)
	if err := s2.Act(t.Context(), p.Action{Project: "demo", Issue: j.Issue.ID, Action: "pause"}); err != nil {
		t.Fatal(err)
	}
	// The paused claim's Finish is refused (stale) — exactly the protection
	// under test; the mark must still be absent afterwards.
	_ = s2.Finish(t.Context(), j.Claim, p.Result{Status: "ready", Head: seed.head, Review: p.Review{Decision: "approve", Head: seed.head, Base: j.Base, Digest: j.Digest}})
	_ = f2
	if _, ok := s2.readIssueEnd("demo", "opaque"); ok {
		t.Fatal("paused issue was end-marked")
	}

	// Reactivation clears the mark: a fresh claim's admission reactivates.
	s3, f3, proj, _ := setup(t, false)
	finishIssue(t, s3, f3)
	if err := s3.admit(t.Context(), p.Job{Claim: "reactivated", Project: proj, Issue: f3.issues[0]}); err != nil {
		t.Fatal(err)
	}
	if _, ok := s3.readIssueEnd("demo", "opaque"); ok {
		t.Fatal("reactivated issue keeps its end mark")
	}
	if st := s3.IssueArchiveStatus("demo", "opaque"); st.Phase != "" {
		t.Fatalf("reactivated issue archived phase %q", st.Phase)
	}
}

// 30 days after the real end the online events are compressed into one
// verified archive, the source files are reclaimed only afterwards, and
// queries plus replay semantics are unchanged: an identical replay is
// deduped without any further write, a same-ID different-content replay is
// a conflict.
func TestIssueArchiveCompression(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	e := logEvent(t, s, j.Claim, "e1", "done", "result", seed.head)
	logEvent(t, s, j.Claim, "e2", "talk", "noise")

	// Inside the window the sweep is a no-op: everything stays online.
	s.sweepIssueArchives(context.Background())
	if n := authoredOnlineCount(t, s, "demo", "opaque"); n != 2 {
		t.Fatalf("events packed inside the online window: %d", n)
	}

	base := s.now()
	s.now = func() time.Time { return base.Add(31 * 24 * time.Hour) }
	s.sweepIssueArchives(context.Background())

	if n := onlineEventCount(t, s, "demo", "opaque"); n != 0 {
		t.Fatalf("online events survived compression: %d", n)
	}
	packed, _, err := loadArchive(filepath.Join(s.iaDir("demo", "opaque"), issueArchiveFile))
	if err != nil || len(authoredEvents(packed.Events)) != 2 {
		t.Fatalf("archive: %d %v", len(packed.Events), err)
	}
	if st := s.IssueArchiveStatus("demo", "opaque"); st.Phase != "compressed" {
		t.Fatalf("status: %+v", st)
	}
	logs, err := s.Logs(t.Context(), "demo", "opaque")
	if err != nil || len(authoredEvents(logs)) != 2 {
		t.Fatalf("archived query: %d %v", len(logs), err)
	}

	// Replay of the exact same authored event: deduped, no third copy and
	// no extra write anywhere.
	if err := s.Log(t.Context(), j.Claim, p.Event{ID: "e1", Agent: "w", Role: "worker", Kind: "done", Text: "result", Commits: []string{seed.head}}); err != nil {
		t.Fatal(err)
	}
	if n := onlineEventCount(t, s, "demo", "opaque"); n != 0 {
		t.Fatalf("duplicate re-archived online: %d", n)
	}
	logs, err = s.Logs(t.Context(), "demo", "opaque")
	if err != nil || len(authoredEvents(logs)) != 2 {
		t.Fatalf("duplicate replay changed the record: %d %v", len(logs), err)
	}

	// Same ID, different content: conflict, never a silent replacement.
	err = s.Log(t.Context(), j.Claim, p.Event{ID: "e1", Agent: "w", Role: "worker", Kind: "done", Text: "rewritten"})
	if err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("conflict not detected: %v", err)
	}
	_ = e
}

// After 30+180 days the archive compaction (#636) no longer deletes
// anything: every detail stays queryable, the goal comes from the
// delivered issue title, a rebuildable summary joins the record, and
// conflict detection survives on the fingerprints.
func TestIssueArchiveCompaction(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	logEvent(t, s, j.Claim, "e1", "done", "final result", seed.head)
	logEvent(t, s, j.Claim, "e2", "command", "npm test output")
	logEvent(t, s, j.Claim, "e3", "artifact", "report.txt")
	logEvent(t, s, j.Claim, "e4", "talk", "chatting")

	base := s.now()
	s.now = func() time.Time { return base.Add(211 * 24 * time.Hour) }
	s.sweepIssueArchives(context.Background())

	// #636: the summary is written once per cycle; the header stays
	// "compressed" — "compacted" names only pre-#636 reduced packages.
	if st := s.IssueArchiveStatus("demo", "opaque"); st.Phase != "compressed" {
		t.Fatalf("status: %+v", st)
	}
	logs, err := s.Logs(t.Context(), "demo", "opaque")
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]bool{}
	for _, e := range logs {
		kinds[e.Kind] = true
	}
	if !kinds["done"] || !kinds["artifact"] {
		t.Fatalf("compaction lost evidence: %v", kinds)
	}
	if !kinds["command"] || !kinds["talk"] {
		t.Fatalf("compaction dropped detail originals: %v", kinds)
	}
	// The goal is the delivered issue's own title — never the runner's
	// start text, which only names the project.
	a, ok, err := loadArchive(filepath.Join(s.iaDir("demo", "opaque"), issueArchiveFile))
	if err != nil || !ok || a.Goal != "work" {
		t.Fatalf("goal: %q ok=%v err=%v", a.Goal, ok, err)
	}
	// Conflict detection still works from the compacted fingerprint record.
	err = s.Log(t.Context(), j.Claim, p.Event{ID: "e1", Agent: "w", Role: "worker", Kind: "done", Text: "rewritten", Commits: []string{seed.head}})
	if err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("compacted conflict not detected: %v", err)
	}
	// The exact replay is still a dedupe, never a new record.
	if err := s.Log(t.Context(), j.Claim, p.Event{ID: "e2", Agent: "w", Role: "worker", Kind: "command", Text: "npm test output"}); err != nil {
		t.Fatal(err)
	}
	if n := onlineEventCount(t, s, "demo", "opaque"); n != 0 {
		t.Fatalf("post-compaction replay landed online: %d", n)
	}
}

// A late supplement after compaction lands online, the next sweep merges
// it into the archive, and the merged query never crosses projects.
func TestIssueArchiveLateSupplement(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	logEvent(t, s, j.Claim, "e1", "done", "final result", seed.head)

	base := s.now()
	s.now = func() time.Time { return base.Add(211 * 24 * time.Hour) }
	s.sweepIssueArchives(context.Background())

	// A late supplement arrives under the issue's own claim routing:
	// origins outlive the lease, exactly the late-supplement path.
	late := p.Event{ID: "late", Agent: "w", Role: "worker", Kind: "done", Text: "late supplement", Commits: []string{seed.head}, Session: p.RunSession(j.Claim)}
	if err := s.Log(t.Context(), j.Claim, late); err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return base.Add(212 * 24 * time.Hour) }
	s.sweepIssueArchives(context.Background())

	logs, err := s.Logs(t.Context(), "demo", "opaque")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range logs {
		if e.Text == "late supplement" {
			found = true
		}
	}
	if !found {
		t.Fatal("late supplement lost after merge")
	}
	if st := s.IssueArchiveStatus("demo", "opaque"); st.Phase != "compressed" {
		t.Fatalf("status: %+v", st)
	}
	// And never crosses to another issue's query.
	other := s.logdir("demo", "otherissue")
	if err := os.MkdirAll(other, 0700); err != nil {
		t.Fatal(err)
	}
	logs, err = s.LogsQuery(t.Context(), p.LogQuery{Project: "demo", Issue: "otherissue"})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range logs {
		if e.Issue == "opaque" {
			t.Fatal("archive crossed issues")
		}
	}
}

// An interrupted source reclaim leaves an already-packed event online; the
// next sweep recognizes it as a replay of the archived record, deletes
// exactly that copy and never duplicates the event.
func TestIssueArchiveSourceReclaimInterrupted(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	logEvent(t, s, j.Claim, "e1", "done", "result", seed.head)

	base := s.now()
	s.now = func() time.Time { return base.Add(31 * 24 * time.Hour) }
	s.sweepIssueArchives(context.Background())
	if n := onlineEventCount(t, s, "demo", "opaque"); n != 0 {
		t.Fatalf("reclaim incomplete: %d", n)
	}

	// The delete-source step was lost: the same event is back online with
	// identical content and its server-side ID.
	e := p.Event{ID: hash(j.Claim, "e1"), Agent: "w", Role: "worker", Kind: "done", Text: "result", Commits: []string{seed.head}, Project: "demo", Issue: "opaque", Time: time.Now().UTC().Format(time.RFC3339Nano)}
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.logdir("demo", "opaque"), hash(j.Claim, "e1")+".json"), b, 0600); err != nil {
		t.Fatal(err)
	}
	s.sweepIssueArchives(context.Background())

	if n := onlineEventCount(t, s, "demo", "opaque"); n != 0 {
		t.Fatalf("replayed source copy survived: %d", n)
	}
	logs, err := s.Logs(t.Context(), "demo", "opaque")
	if err != nil || len(authoredEvents(logs)) != 1 {
		t.Fatalf("archive after interrupted reclaim: %d %v", len(logs), err)
	}
}

// A broken gzip tail (CRC corruption) is conservative: nothing is deleted,
// the phase reports corruption, queries fail loudly and the late event
// stays online for the next healthy round.
func TestIssueArchiveCRCTailCorruption(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	logEvent(t, s, j.Claim, "e1", "done", "final result")

	base := s.now()
	s.now = func() time.Time { return base.Add(31 * 24 * time.Hour) }
	s.sweepIssueArchives(context.Background())
	dir := s.iaDir("demo", "opaque")
	pack := filepath.Join(dir, issueArchiveFile)
	b, err := os.ReadFile(pack)
	if err != nil {
		t.Fatal(err)
	}
	// Corrupt the tail: the gzip stream's CRC trailer no longer matches.
	if err := os.WriteFile(pack, b[:len(b)-4], 0600); err != nil {
		t.Fatal(err)
	}
	// A late event arrives under the same routing; the sweep must not
	// delete anything. It is written directly, because a Log replay
	// against a corrupt archive correctly refuses to answer.
	e := p.Event{ID: hash(j.Claim, "late"), Agent: "w", Role: "worker", Kind: "done", Text: "late", Project: "demo", Issue: "opaque", Time: s.now().UTC().Format(time.RFC3339Nano)}
	lb, lerr := json.Marshal(e)
	if lerr != nil {
		t.Fatal(lerr)
	}
	if err := os.WriteFile(filepath.Join(s.logdir("demo", "opaque"), hash(j.Claim, "late")+".json"), lb, 0600); err != nil {
		t.Fatal(err)
	}
	s.sweepIssueArchives(context.Background())

	if st := s.IssueArchiveStatus("demo", "opaque"); st.Phase != "corrupt" {
		t.Fatalf("corruption not reported: %+v", st)
	}
	if n := onlineEventCount(t, s, "demo", "opaque"); n != 1 {
		t.Fatalf("late event not preserved online: %d", n)
	}
	if _, err := s.Logs(t.Context(), "demo", "opaque"); err == nil {
		t.Fatal("corrupt archive query must fail, not silently truncate")
	}
	// And the bad archive is never treated as new data by the unscoped
	// search either.
	if _, err := s.LogsQuery(t.Context(), p.LogQuery{}); err == nil {
		t.Fatal("unscoped query must fail on a corrupt archive")
	}
}

// An archive whose own header names another scope is never read as this
// issue's data: the scoped query refuses it, the unscoped search never
// returns it for the wrong project and the sweep stops for the issue.
func TestIssueArchiveWrongScope(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	logEvent(t, s, j.Claim, "e1", "done", "final result")

	foreign := issueArchive{Project: "other", Issue: "intruder", Phase: "compressed", Events: []p.Event{{ID: "x", Kind: "done", Text: "smuggled"}}, Prints: map[string]string{"x": eventFingerprint(p.Event{ID: "x", Kind: "done", Text: "smuggled"})}}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if err := json.NewEncoder(gz).Encode(foreign); err != nil {
		t.Fatal(err)
	}
	gz.Close()
	if err := os.MkdirAll(s.iaDir("demo", "opaque"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.iaDir("demo", "opaque"), issueArchiveFile), buf.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}

	if st := s.IssueArchiveStatus("demo", "opaque"); st.Phase != "corrupt" {
		t.Fatalf("wrong scope not reported: %+v", st)
	}
	if _, err := s.Logs(t.Context(), "demo", "opaque"); err == nil {
		t.Fatal("scoped query accepted a foreign archive")
	}
	logs, err := s.LogsQuery(t.Context(), p.LogQuery{})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range logs {
		if e.Text == "smuggled" {
			t.Fatal("unscoped search read a foreign archive")
		}
	}

	base := s.now()
	s.now = func() time.Time { return base.Add(31 * 24 * time.Hour) }
	s.sweepIssueArchives(context.Background())
	if n := authoredOnlineCount(t, s, "demo", "opaque"); n != 1 {
		t.Fatalf("wrong-scope sweep touched the online source: %d", n)
	}
}

// An issue reopened on the host after its closure is withdrawn from
// archival before anything is reclaimed: the mark is cleared and the
// online record stays untouched.
func TestIssueArchiveExternalReopen(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	logEvent(t, s, j.Claim, "e1", "done", "final result")

	base := s.now()
	s.now = func() time.Time { return base.Add(31 * 24 * time.Hour) }
	f.issues[0].Closed = false // reopened externally after the closure
	s.sweepIssueArchives(context.Background())

	if _, ok := s.readIssueEnd("demo", "opaque"); ok {
		t.Fatal("reopened issue keeps its end mark")
	}
	if n := authoredOnlineCount(t, s, "demo", "opaque"); n != 1 {
		t.Fatalf("reopened issue was archived: %d", n)
	}
	if st := s.IssueArchiveStatus("demo", "opaque"); st.Phase != "" {
		t.Fatalf("reopened issue reported phase %q", st.Phase)
	}
}

// A legacy end mark without a time keeps the issue protected for the full
// window from the first trusted confirmation, which the sweep stamps once.
func TestIssueArchiveLegacyMarkNoTime(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	logEvent(t, s, j.Claim, "e1", "done", "final result")

	// Simulate the legacy record: ended, but no trusted time.
	if err := s.atomicWrite(s.endmarkPath("demo", "opaque"), endMark{Project: "demo", Issue: "opaque"}); err != nil {
		t.Fatal(err)
	}
	s.sweepIssueArchives(context.Background())
	if n := authoredOnlineCount(t, s, "demo", "opaque"); n != 1 {
		t.Fatalf("legacy-marked issue archived without a window: %d", n)
	}
	m, ok := s.readIssueEnd("demo", "opaque")
	if !ok || m.EndedAt.IsZero() {
		t.Fatalf("legacy mark not stamped: %+v ok=%v", m, ok)
	}

	base := s.now()
	s.now = func() time.Time { return base.Add(31 * 24 * time.Hour) }
	s.sweepIssueArchives(context.Background())
	if n := onlineEventCount(t, s, "demo", "opaque"); n != 0 {
		t.Fatalf("online record survived the full window: %d", n)
	}
}

// The automatic trigger runs on the server's own lifecycle: it archives
// without any click or new log, and the goroutine ends with the context.
func TestIssueArchiveLifecycleTrigger(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	logEvent(t, s, j.Claim, "e1", "done", "final result")

	base := s.now()
	s.now = func() time.Time { return base.Add(31 * 24 * time.Hour) }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.MaintainIssueArchives(ctx)
	}()

	// The first sweep runs immediately, without any Log or console call.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if n := onlineEventCount(t, s, "demo", "opaque"); n == 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if n := onlineEventCount(t, s, "demo", "opaque"); n != 0 {
		t.Fatal("automatic trigger never archived the ended issue")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("maintenance goroutine leaked past its context")
	}
}

// Concurrent audits and queries under the archive lock never corrupt the
// record or race the sweep (run with -race).
func TestIssueArchiveConcurrentAuditAndQuery(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	for i := 0; i < 5; i++ {
		logEvent(t, s, j.Claim, fmt.Sprintf("e%d", i), "done", "result", seed.head)
	}
	base := s.now()
	s.now = func() time.Time { return base.Add(31 * 24 * time.Hour) }

	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			if _, err := s.LogsQuery(t.Context(), p.LogQuery{Project: "demo", Issue: "opaque"}); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			if err := s.audit(p.Action{Project: "demo", Issue: "opaque", Action: "note", Text: "human note"}); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		s.sweepIssueArchives(context.Background())
	}()
	wg.Wait()

	logs, err := s.Logs(t.Context(), "demo", "opaque")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, e := range logs {
		if seen[e.ID] {
			t.Fatalf("concurrent query observed event %s twice", e.ID)
		}
		seen[e.ID] = true
	}
	// Every human note is archival data like any worker event: a follow-up
	// sweep packs the remainder, nothing stays online, all twenty notes
	// and the original five events are in the record exactly once, and a
	// second sweep is idempotent.
	s.sweepIssueArchives(context.Background())
	if n := onlineEventCount(t, s, "demo", "opaque"); n != 0 {
		t.Fatalf("human notes survived online after the pack: %d", n)
	}
	logs, err = s.Logs(t.Context(), "demo", "opaque")
	if err != nil {
		t.Fatal(err)
	}
	seen = map[string]bool{}
	notes := 0
	original := 0
	for _, e := range logs {
		if seen[e.ID] {
			t.Fatalf("archived event %s duplicated", e.ID)
		}
		seen[e.ID] = true
		if e.Role == "human" && e.Kind == "note" {
			notes++
		}
		if e.Kind == "done" && e.Role == "worker" {
			original++
		}
	}
	if notes != 20 {
		t.Fatalf("archived human notes: %d", notes)
	}
	if original != 5 {
		t.Fatalf("archived original events: %d", original)
	}
	pack := filepath.Join(s.iaDir("demo", "opaque"), issueArchiveFile)
	before, err := os.ReadFile(pack)
	if err != nil {
		t.Fatal(err)
	}
	s.sweepIssueArchives(context.Background())
	after, err := os.ReadFile(pack)
	if err != nil || string(after) != string(before) {
		t.Fatalf("second sweep is not idempotent: %v", err)
	}
}

// Unscoped search and export keep the #589 semantics: every hosted
// project's archive joins one query, filters and limits apply, and a
// non-hosted project's archive never leaks.
func TestIssueArchiveSearchAndExport(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	logEvent(t, s, j.Claim, "e1", "done", "unique-result-token", seed.head)

	base := s.now()
	s.now = func() time.Time { return base.Add(31 * 24 * time.Hour) }
	s.sweepIssueArchives(context.Background())

	logs, err := s.LogsQuery(t.Context(), p.LogQuery{Kind: "done", Limit: 5})
	if err != nil || len(logs) == 0 {
		t.Fatalf("unscoped archived search: %d %v", len(logs), err)
	}
	hit := false
	for _, e := range logs {
		if e.Text == "unique-result-token" {
			hit = true
		}
		if e.Project != "demo" {
			t.Fatalf("search crossed projects: %+v", e)
		}
	}
	if !hit {
		t.Fatal("archived event not searchable")
	}
}
