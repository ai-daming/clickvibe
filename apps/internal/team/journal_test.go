package team

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// journalTeam builds a minimal team whose journal can run for real: a
// claim directory, a shared artifact store and an in-memory sink.
func journalTeam(t *testing.T) (*team, *memSink, string) {
	t.Helper()
	restoreSegmentSize(t, 4096)
	sink := &memSink{}
	dir := t.TempDir()
	tm := &team{sink: sink, dir: dir, members: map[string]*member{"api": {id: "api", role: "worker"}}, session: "sess", inbox: map[string][]msg{}}
	tm.job.ArtifactDir = t.TempDir()
	return tm, sink, dir
}

func ident(l, a int) LaunchIdent {
	return LaunchIdent{Session: "sess", Member: "api", Deleg: 1, Launch: l, Attempt: a}
}

// fakeState builds a private CLI state directory the way a real CLI leaves
// it: its native session subtree holding one JSONL transcript.
func fakeState(t *testing.T, cli string) (string, []byte) {
	t.Helper()
	root := t.TempDir()
	body := []byte("{\"type\":\"event\",\"model\":\"glm-5.3-flash\"}\n")
	rel := "sessions/2026/rollout-1.jsonl"
	if cli == "claude" {
		rel = "projects/-tmp-proj/uuid-1.jsonl"
	}
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	// Configuration installed by privateCLI is a symlink: it must never be
	// followed into the spool.
	if err := os.Symlink(path, filepath.Join(root, "config.json")); err != nil {
		t.Fatal(err)
	}
	return root, body
}

func journalKinds(sink *memSink) (summary []protocol.Event, originals int) {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	for _, e := range sink.events {
		if e.Kind == protocol.JournalKind {
			summary = append(summary, e)
		}
		if e.Kind == protocol.OriginalKind {
			originals++
		}
	}
	return summary, originals
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// One launch: its native session file, prompt, raw streams and final text
// are all handed to the original store byte-exact, the summary event names
// the evidence, and the confirmed spool is gone.
func TestJournalLaunchHandoffByteExact(t *testing.T) {
	tm, sink, dir := journalTeam(t)
	state, body := fakeState(t, "codex")
	j := &durableJournal{t: tm}

	if err := j.SpoolNative(ident(1, 1), state, CLIJournalRoots([]string{"codex"})); err != nil {
		t.Fatalf("native spool: %v", err)
	}
	rec := LaunchRecord{
		Ident: ident(1, 1), Role: "worker", CLI: "codex", Model: "p/m",
		Input: "the full prompt\n", RawStdout: "raw stdout line\n",
		FinalText: "I finished this turn.", Outcome: LaunchOK,
		StartedAt: time.Now().Add(-time.Second), EndedAt: time.Now(),
		Roots: CLIJournalRoots([]string{"codex"}),
	}
	j.Record(rec)

	summary, originals := journalKinds(sink)
	if len(summary) != 1 {
		t.Fatalf("one summary event expected, got %d", len(summary))
	}
	var js protocol.JournalSummary
	if err := json.Unmarshal([]byte(summary[0].Text), &js); err != nil {
		t.Fatal(err)
	}
	if js.Member != "api" || js.Delegation != 1 || js.Launch != 1 || js.Attempt != 1 || js.Outcome != LaunchOK {
		t.Fatalf("summary identity incomplete: %+v", js)
	}
	if originals != len(js.Files) {
		t.Fatalf("original events=%d, recorded files=%d", originals, len(js.Files))
	}
	if len(js.Files) != 5 || len(js.Gaps) != 0 { // meta + 3 bodies + 1 native file
		t.Fatalf("summary files=%d gaps=%v", len(js.Files), js.Gaps)
	}
	// Every recorded file is readable back from the original store
	// byte-exact through its digest.
	for _, en := range js.Files {
		got, _ := readPublishedOriginal(t, tm.job.ArtifactDir, en.Digest)
		if int64(len(got)) != en.Size {
			t.Fatalf("%s: read back %d bytes, recorded %d", en.Rel, len(got), en.Size)
		}
	}
	// The confirmed spool is gone.
	sp := filepath.Join(dir, protocol.JournalRoot, dirName(ident(1, 1)))
	if _, err := os.Stat(sp); !os.IsNotExist(err) {
		t.Fatalf("confirmed spool must be removed: %v", err)
	}
	// And the native transcript survived the private directory's removal,
	// byte-exact, reachable under its digest.
	native := "sessions/2026/rollout-1.jsonl"
	var nativeDigest string
	for _, en := range js.Files {
		if en.Rel == native {
			nativeDigest = en.Digest
		}
	}
	if nativeDigest == "" {
		t.Fatalf("native file %s missing from summary", native)
	}
	if got, _ := readPublishedOriginal(t, tm.job.ArtifactDir, nativeDigest); string(got) != string(body) {
		t.Fatal("native transcript not byte-exact")
	}
}

// A replayed record (resend, restart, repeated Record) adds nothing: the
// ledger recognizes every already-handed-off file.
func TestJournalReplayNeverDoubleLogs(t *testing.T) {
	tm, sink, _ := journalTeam(t)
	state, _ := fakeState(t, "pi")
	j := &durableJournal{t: tm}
	rec := LaunchRecord{
		Ident: ident(2, 1), Role: "worker", CLI: "pi", Model: "p/m",
		Input: "prompt", RawStdout: "out", FinalText: "done", Outcome: LaunchOK,
		StartedAt: time.Now(), EndedAt: time.Now(),
	}
	if err := j.SpoolNative(ident(2, 1), state, CLIJournalRoots([]string{"pi"})); err != nil {
		t.Fatal(err)
	}
	j.Record(rec)
	before := eventIdentity(sink)
	// Same identity again: the spool is already gone, so a plain resend of
	// the same record re-runs SpoolNative and Record exactly as a restart
	// would — and every journal event must carry exactly its standing ID,
	// so the Server's same-ID dedupe counts it once.
	if err := j.SpoolNative(ident(2, 1), state, CLIJournalRoots([]string{"pi"})); err != nil {
		t.Fatal(err)
	}
	j.Record(rec)
	after := eventIdentity(sink)
	if len(after) != len(before) {
		t.Fatalf("replay changed the event set: %d -> %d", len(before), len(after))
	}
	for id, to := range after {
		if before[id] != to {
			t.Fatalf("replay re-identified event %s: %q != %q", id, before[id], to)
		}
	}
}

// eventIdentity maps each logged event's ID to its original target, so a
// replay can be checked by identity rather than by count.
func eventIdentity(sink *memSink) map[string]string {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	out := map[string]string{}
	for _, e := range sink.events {
		if e.Kind == protocol.JournalKind || e.Kind == protocol.OriginalKind {
			out[e.ID] = e.To
		}
	}
	return out
}

// A crash mid-handoff leaves a complete, unarchived spool; a resumed run's
// recovery hands it off once, and a second recovery adds nothing.
func TestJournalCrashRecoveryReplaySafe(t *testing.T) {
	tm, sink, dir := journalTeam(t)
	j := &durableJournal{t: tm}
	rec := LaunchRecord{
		Ident: ident(3, 1), Role: "lead", CLI: "claude", Model: "p/m",
		Input: "prompt", RawStdout: strings.Repeat("event\n", 500), FinalText: "done",
		Outcome: LaunchTimeout, Cause: "round timeout",
		StartedAt: time.Now(), EndedAt: time.Now(),
	}
	// Simulate the crash: the spool exists with a complete record but the
	// handoff never ran to its marker.
	sp := filepath.Join(dir, protocol.JournalRoot, dirName(rec.Ident))
	if err := os.MkdirAll(filepath.Join(sp, "bodies"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sp, "bodies", "stdout.raw"), []byte("raw event stream bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sp, protocol.JournalMetaName), mustJSON(t, j.meta(rec, nil, []string{"crashed before handoff"})), 0o600); err != nil {
		t.Fatal(err)
	}
	// Recovery hands it off once: the metadata and every captured file.
	newDurableJournal(tm)
	summary, originals := journalKinds(sink)
	if len(summary) != 1 || originals != 2 {
		t.Fatalf("recovery must hand off meta + body once: summaries=%d originals=%d", len(summary), originals)
	}
	if _, err := os.Stat(sp); !os.IsNotExist(err) {
		t.Fatal("recovered spool must be removed")
	}
	// A second recovery is a no-op.
	n := len(sink.kinds())
	newDurableJournal(tm)
	if got := len(sink.kinds()); got != n {
		t.Fatalf("second recovery added %d events", got-n)
	}
}

// A crash before the record was complete leaves the spool untouched: its
// open marker keeps recovery away and the sweep keeps the claim.
func TestJournalCrashBeforeRecordCompleteKeepsSpool(t *testing.T) {
	tm, sink, dir := journalTeam(t)
	sp := filepath.Join(dir, protocol.JournalRoot, dirName(ident(4, 1)))
	if err := os.MkdirAll(sp, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sp, protocol.JournalOpenName), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(sp, "bodies"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sp, "bodies", "stdout.raw"), []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	newDurableJournal(tm)
	if len(sink.kinds()) != 0 {
		t.Fatal("an incomplete spool must never be half-handed-off")
	}
	if _, err := os.Stat(filepath.Join(sp, "bodies", "stdout.raw")); err != nil {
		t.Fatalf("incomplete spool must stay for the sweep guard: %v", err)
	}
}

// Without a shared artifact store the handoff is honestly impossible: the
// spool is marked ended (the sweep may reclaim), the summary event carries
// the facts, and nothing pretends the bytes traveled.
func TestJournalWithoutArtifactStoreSaysSo(t *testing.T) {
	tm, sink, dir := journalTeam(t)
	tm.job.ArtifactDir = ""
	j := &durableJournal{t: tm}
	rec := LaunchRecord{
		Ident: ident(5, 1), Role: "worker", CLI: "pi", Model: "p/m",
		Input: "prompt", FinalText: "done", Outcome: LaunchOK,
		StartedAt: time.Now(), EndedAt: time.Now(),
	}
	j.Record(rec)
	summary, originals := journalKinds(sink)
	if len(summary) != 1 || originals != 0 {
		t.Fatalf("no store must mean no originals: summaries=%d originals=%d", len(summary), originals)
	}
	var js protocol.JournalSummary
	json.Unmarshal([]byte(summary[0].Text), &js)
	if len(js.Files) == 0 {
		t.Fatal("metadata file should still be recorded locally")
	}
	// The spool ended: the archived marker exists and the sweep's guard
	// no longer sees the claim as holding native evidence.
	sp := filepath.Join(dir, protocol.JournalRoot, dirName(rec.Ident))
	if _, err := os.Stat(filepath.Join(sp, protocol.JournalArchivedName)); err != nil {
		t.Fatalf("ended spool must carry its marker: %v", err)
	}
}

// A launch whose CLI produced no native files keeps the gap explicit: the
// spool error lands in the summary, never a silent hole.
func TestJournalMissingNativeFilesRecorded(t *testing.T) {
	tm, sink, _ := journalTeam(t)
	j := &durableJournal{t: tm}
	state := t.TempDir() // no session subtree at all
	err := j.SpoolNative(ident(6, 1), state, CLIJournalRoots([]string{"pi"}))
	if err == nil || !strings.Contains(err.Error(), "no native session files") {
		t.Fatalf("missing native files must be reported: %v", err)
	}
	rec := LaunchRecord{
		Ident: ident(6, 1), Role: "worker", CLI: "pi", Model: "p/m",
		Input: "prompt", FinalText: "done", Outcome: LaunchOK,
		StartedAt: time.Now(), EndedAt: time.Now(),
		SpoolErr: protocol.DiagnosticTail(oneLine(err.Error())),
	}
	j.Record(rec)
	summary, _ := journalKinds(sink)
	var js protocol.JournalSummary
	json.Unmarshal([]byte(summary[0].Text), &js)
	hit := false
	for _, g := range js.Gaps {
		if strings.Contains(g, "native session spool") {
			hit = true
		}
	}
	if !hit {
		t.Fatalf("gap must name the missing native evidence: %+v", js.Gaps)
	}
}

// A spool-unavailable journal still records the launch honestly: the
// summary event carries the gap, the launch result is untouched.
func TestJournalSpoolUnavailableFailOpen(t *testing.T) {
	sink := &memSink{}
	tm := &team{sink: sink, members: map[string]*member{"api": {id: "api", role: "worker"}}, session: "sess", inbox: map[string][]msg{}}
	j := &durableJournal{t: tm} // no claim directory at all
	rec := LaunchRecord{
		Ident: ident(7, 1), Role: "worker", CLI: "pi", Model: "p/m",
		Input: "prompt", FinalText: "done", Outcome: LaunchOK,
		StartedAt: time.Now(), EndedAt: time.Now(),
	}
	j.Record(rec)
	summary, originals := journalKinds(sink)
	if len(summary) != 1 || originals != 0 {
		t.Fatalf("unavailable spool must summarize with no originals: %d/%d", len(summary), originals)
	}
	var js protocol.JournalSummary
	json.Unmarshal([]byte(summary[0].Text), &js)
	if len(js.Gaps) == 0 {
		t.Fatal("unavailable spool must be a recorded gap")
	}
}

// A handoff the artifact store refuses is temporary: the spool stays
// behind unarchived, so the sweep cannot reclaim the evidence, and a
// recovery finishes the job without duplication.
func TestJournalHandoffRefusalKeepsSpoolForSweep(t *testing.T) {
	tm, sink, dir := journalTeam(t)
	j := &durableJournal{t: tm}
	state, _ := fakeState(t, "codex")
	rec := LaunchRecord{
		Ident: ident(8, 1), Role: "worker", CLI: "codex", Model: "p/m",
		Input: "prompt", FinalText: "done", Outcome: LaunchOK,
		StartedAt: time.Now(), EndedAt: time.Now(),
	}
	if err := j.SpoolNative(ident(8, 1), state, CLIJournalRoots([]string{"codex"})); err != nil {
		t.Fatal(err)
	}
	// The store is not available: its root is a plain file, so publishing
	// fails for the whole round.
	blocked := filepath.Join(dir, "blocked-store")
	if err := os.WriteFile(blocked, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	tm.job.ArtifactDir = blocked
	j.Record(rec)
	sp := filepath.Join(dir, protocol.JournalRoot, dirName(rec.Ident))
	if _, err := os.Stat(sp); err != nil {
		t.Fatalf("a refused handoff must keep the spool: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sp, protocol.JournalArchivedName)); !os.IsNotExist(err) {
		t.Fatal("a refused handoff must not write the archived marker")
	}
	// The archival capacity recovers; the resumed run hands the same spool
	// off exactly once.
	tm.job.ArtifactDir = t.TempDir()
	newDurableJournal(tm)
	summary, originals := journalKinds(sink)
	if len(summary) != 2 || originals != 4 { // meta + input + final + native file
		t.Fatalf("recovery after refusal: summaries=%d originals=%d", len(summary), originals)
	}
	if _, err := os.Stat(sp); !os.IsNotExist(err) {
		t.Fatal("recovered spool must be removed")
	}
	n := len(sink.kinds())
	newDurableJournal(tm)
	if got := len(sink.kinds()); got != n {
		t.Fatalf("post-recovery re-run added %d events", got-n)
	}
}
