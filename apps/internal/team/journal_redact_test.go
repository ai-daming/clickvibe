package team

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The serialization boundary of the launch journal: the spool's local
// meta.json keeps the private CLI state dir's path (recovery salvages from
// it), while every outbound event — the completion summary and the
// recovery summaries alike, and the diagnostics they quote — must never
// carry the claim directory's path or a native_source path, because the
// claim's path embeds its credential-bearing name.

// assertNoClaimPath fails if any event in the sink carries the claim
// directory's path or a native_source field in its text.
func assertNoClaimPath(t *testing.T, tm *team, sink *memSink, where string) {
	t.Helper()
	sink.mu.Lock()
	defer sink.mu.Unlock()
	for _, e := range sink.events {
		if tm.dir != "" && strings.Contains(e.Text, tm.dir) {
			t.Fatalf("%s: event %s (%s) carries the claim path: %s", where, e.ID, e.Kind, e.Text)
		}
		if e.Kind == protocol.JournalKind && strings.Contains(e.Text, "native_source") {
			t.Fatalf("%s: summary event %s carries native_source: %s", where, e.ID, e.Text)
		}
	}
}

// A completed launch whose private CLI state dir lives under the claim
// (production layout) and whose diagnostics quote claim-scoped paths:
// the summary event carries identity, files and worded gaps, but neither
// native_source nor any claim path; the local meta.json still holds the
// source for recovery.
func TestJournalSummaryEventOmitsNativeSourceAndClaimPath(t *testing.T) {
	t.Parallel()
	tm, sink, dir := journalTeam(t)
	j := &durableJournal{t: tm}
	// A private CLI state directory in the production location: inside the
	// claim, with one native session file in it.
	state, body := fakeState(t, "codex")
	defer os.RemoveAll(state)
	rel := filepath.Join(dir, protocol.JournalRoot, dirName(ident(1, 1)))
	if err := os.MkdirAll(filepath.Dir(rel), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(state, filepath.Join(dir, "cli-e2estate")); err != nil {
		t.Fatal(err)
	}
	state = filepath.Join(dir, "cli-e2estate")
	id := ident(1, 1)
	if err := j.SpoolSource(id, []string{"codex"}, state); err != nil {
		t.Fatal(err)
	}
	if err := j.SpoolNative(id, []string{"codex"}, state, nil); err != nil {
		t.Fatalf("native spool: %v", err)
	}
	rec := LaunchRecord{
		Ident: id, Role: "worker", CLI: "codex",
		Input: "the full prompt\n", FinalText: "done.", Outcome: LaunchOK,
		// A cause a real OS error would have written: the claim path inside.
		Cause: "exec codex: fork " + filepath.Join(dir, "journal", "x") + ": no such file",
		Roots: CLIJournalRoots([]string{"codex"}),
	}
	j.Record(rec)

	summary, _ := journalKinds(sink)
	if len(summary) != 1 {
		t.Fatalf("one summary event expected, got %d", len(summary))
	}
	var js protocol.JournalSummary
	if err := json.Unmarshal([]byte(summary[0].Text), &js); err != nil {
		t.Fatal(err)
	}
	if js.NativeSource != "" {
		t.Fatalf("summary event must not carry native_source: %q", js.NativeSource)
	}
	if !strings.Contains(js.Cause, "[claim]") || strings.Contains(js.Cause, dir) {
		t.Fatalf("a claim path in the cause must be redacted: %q", js.Cause)
	}
	assertNoClaimPath(t, tm, sink, "completion")
	// The local meta.json keeps the source: recovery reads it from disk.
	var local protocol.JournalSummary
	b, err := os.ReadFile(filepath.Join(dir, protocol.JournalRoot, dirName(id), protocol.JournalMetaName))
	if err != nil {
		// The spool is archived after a confirmed handoff; the archived
		// copy inside the store is then the local record.
		sp := filepath.Join(dir, protocol.JournalRoot, dirName(id))
		if _, serr := os.Stat(sp); !os.IsNotExist(serr) {
			t.Fatalf("meta.json: %v", err)
		}
		return
	}
	if json.Unmarshal(b, &local) == nil && local.NativeSource != state {
		t.Fatalf("local meta must keep the source path: %q", local.NativeSource)
	}
	_ = body
}

// A recovery that salvages from a surviving private CLI state dir: the
// interrupted summary names the recovered files, and — like the completion
// summary — carries neither native_source nor the claim path, while the
// native bytes themselves are archived.
func TestJournalRecoverySummaryOmitsNativeSourceAndClaimPath(t *testing.T) {
	t.Parallel()
	tm, sink, dir := journalTeam(t)
	id := ident(15, 1)
	sp := filepath.Join(dir, protocol.JournalRoot, dirName(id))
	if err := os.MkdirAll(sp, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sp, protocol.JournalOpenName), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// A surviving private state dir inside the claim, as after a strong kill.
	state := filepath.Join(dir, "cli-survived")
	native := filepath.Join(state, "sessions", "rollout-1.jsonl")
	if err := os.MkdirAll(filepath.Dir(native), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(native, []byte("{\"type\":\"event\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The partial identity metadata a SpoolBegin before exec persisted,
	// with the production-shaped absolute source path.
	pm := protocol.JournalSummary{
		Version: 1, Session: id.Session, Member: id.Member, Delegation: id.Deleg,
		Launch: id.Launch, Attempt: id.Attempt, Instance: id.Inst,
		CLI: "codex", NativeSource: state,
	}
	if err := os.WriteFile(filepath.Join(sp, protocol.JournalMetaName), mustJSON(t, pm), 0o600); err != nil {
		t.Fatal(err)
	}
	newDurableJournal(tm) // runs recover()

	summary, _ := journalKinds(sink)
	if len(summary) != 1 {
		t.Fatalf("one interrupted summary expected, got %d", len(summary))
	}
	var js protocol.JournalSummary
	if err := json.Unmarshal([]byte(summary[0].Text), &js); err != nil {
		t.Fatal(err)
	}
	if js.Outcome != LaunchInterrupted || js.NativeSource != "" {
		t.Fatalf("interrupted summary must name the outcome without the source path: %+v", js)
	}
	recovered := false
	for _, g := range js.Gaps {
		if strings.Contains(g, "recovered from the private CLI state directory") {
			recovered = true
		}
	}
	if !recovered {
		t.Fatalf("the salvage must be named: %+v", js.Gaps)
	}
	assertNoClaimPath(t, tm, sink, "recovery")
}

// A transient sink failure while the completion summary is delivered: the
// note that carries the diagnostic quotes an OS error whose message names
// the claim-scoped sink path (a pending-*.json write). The note keeps the
// cause, with the claim's path redacted, and a later summary attempt is
// still delivered — the failure is transient, not standing.
func TestJournalSummarySinkFailureNoteKeepsCauseAndRedactsClaimPath(t *testing.T) {
	t.Parallel()
	tm, sink, dir := journalTeam(t)
	j := newDurableJournal(tm)
	// Fail exactly once, on the JournalKind summary event, with an error
	// shaped like the production sink's: a claim-scoped path inside.
	var failed atomic.Bool
	tm.sink = &journalFailSink{memSink: sink, claim: dir, hit: &failed}

	rec := LaunchRecord{
		Ident: ident(21, 1), Role: "worker", CLI: "codex",
		Input: "the prompt\n", FinalText: "done.", Outcome: LaunchOK,
		Roots: CLIJournalRoots([]string{"codex"}),
	}
	j.Record(rec)

	if !failed.Load() {
		t.Fatal("the failing sink was never invoked")
	}
	var note string
	for _, n := range noteTexts(sink) {
		if strings.Contains(n, "Journal summary for launch") && strings.Contains(n, "not logged") {
			note = n
		}
	}
	if note == "" {
		t.Fatalf("no summary-failure note issued; notes: %q", noteTexts(sink))
	}
	if !strings.Contains(note, "broken pipe") {
		t.Fatalf("the note must keep the failure cause: %q", note)
	}
	if !strings.Contains(note, "[claim]") {
		t.Fatalf("the note must redact the claim path: %q", note)
	}
	if strings.Contains(note, dir) {
		t.Fatalf("the note carries the claim path: %q", note)
	}

	// The failure is transient: a later summary attempt is delivered, and
	// its own body keeps the redaction contract.
	dj := j.(*durableJournal)
	dj.summarize(context.Background(), rec, spoolFileEntries(filepath.Join(dir, protocol.JournalRoot, dirName(rec.Ident))), nil)
	summary, _ := journalKinds(sink)
	if len(summary) != 1 {
		t.Fatalf("one summary event expected after retry, got %d", len(summary))
	}
	var js protocol.JournalSummary
	if err := json.Unmarshal([]byte(summary[0].Text), &js); err != nil {
		t.Fatal(err)
	}
	if js.Launch != rec.Ident.Launch {
		t.Fatalf("the retried summary must carry the same identity: %+v", js)
	}
	assertNoClaimPath(t, tm, sink, "retry")
}

// journalFailSink fails the first JournalKind event with an error whose
// message carries the claim directory's path, then delegates everything
// else to the recording sink.
type journalFailSink struct {
	*memSink
	claim string
	hit   *atomic.Bool
}

func (s *journalFailSink) Log(ctx context.Context, e protocol.Event) error {
	if e.Kind == protocol.JournalKind && !s.hit.Swap(true) {
		return fmt.Errorf("write %s: broken pipe", filepath.Join(s.claim, "pending-1.json"))
	}
	return s.memSink.Log(ctx, e)
}

func noteTexts(sink *memSink) []string {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	var out []string
	for _, e := range sink.events {
		if e.Kind == "note" {
			out = append(out, e.Text)
		}
	}
	return out
}

// A public CI identifier and a credential can each occur inside an
// unrelated digest. Only the credential in free text should be removed.
func TestJournalSummaryKeepsReferencesAcrossCredentialMatches(t *testing.T) {
	t.Setenv("GITHUB_RUN_NUMBER", "1373")
	t.Setenv("CV_INTAKE_TOKEN", "ab12")
	tm, sink, _ := journalTeam(t)
	core := (&durableJournal{t: tm}).core()
	digest := strings.Repeat("1373ab12", 8)
	core.logMeta(t.Context(), protocol.JournalSummary{
		Version: 1, Member: "api", Session: "sess", Launch: 1373,
		Cause: "run 1373 used ab12", Gaps: []string{"missing ab12"},
		Model: "model-ab12", CLI: "cli-ab12",
		Files: []protocol.JournalEntry{{Rel: "bodies/args.json", Digest: digest}},
	})
	js, _ := checkEvidenceSummary(t, sink)
	if len(js.Files) != 1 || js.Files[0].Digest != digest || js.Launch != 1373 {
		t.Errorf("structural fields changed: %+v", js)
	}
	if js.Cause != "run 1373 used [redacted]" || len(js.Gaps) != 1 || js.Gaps[0] != "missing [redacted]" ||
		js.Model != "model-[redacted]" || js.CLI != "cli-[redacted]" {
		t.Errorf("incorrect metadata redaction: %+v", js)
	}
	for _, kv := range checkBaseEnv() {
		if strings.HasPrefix(kv, "GITHUB_RUN_NUMBER=") || strings.HasPrefix(kv, "CV_INTAKE_TOKEN=") {
			t.Fatal("check inherited a filtered variable")
		}
	}
}
