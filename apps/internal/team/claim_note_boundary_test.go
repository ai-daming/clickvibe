package team

// #642 third-round F7/F8 regression: the live failure notes — the launch
// spool-failure note, the native-tool evidence fragment-failure note and the
// scene sweep's dead-claim notes — quote the underlying OS error, which
// carries the claim's journal spool path and the claim key (the directory
// name). Every team event outlet now passes the shared archive boundary
// (logEvent, logBestEffort and note): the bounded readable reason, the
// legitimate identities and the #637 raw model materials survive exactly,
// while the claim path, its key and configured credential environment
// values do not travel.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const noteClaimLeaked = "a failure note carried the claim credential outbound"

// productionClaimTeam gives the team a real production-shaped claim
// directory: the 48-hex claim key names the directory, exactly as a Server
// claim does, so the scrub rules are exercised against the real shape
// rather than a short t.TempDir digit suffix.
func productionClaimTeam(t *testing.T) (*team, *memSink, string, string) {
	t.Helper()
	tm, sink, root := journalTeam(t)
	key := strings.Repeat("ab", 24)
	dir := filepath.Join(root, key)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	tm.dir = dir
	tm.job.Claim = key
	return tm, sink, dir, key
}

// noteCredentials plants one configured credential environment value, the
// way a live run carries both the claim key and its credentials.
func noteCredentials(t *testing.T) string {
	t.Helper()
	secret := "hv-N0teBoundaryQ7"
	t.Setenv("CV_NOTE_BOUNDARY_SECRET", secret)
	return secret
}

// assertNoClaimCredential fails when any outbound text still carries the
// claim path, its key, or the credential environment value.
func assertNoClaimCredential(t *testing.T, where, text, dir, key, secret string) {
	t.Helper()
	for _, bad := range []string{dir, key, secret} {
		if bad != "" && strings.Contains(text, bad) {
			t.Fatalf("%s in %s: %q", noteClaimLeaked, where, text)
		}
	}
}

// sinkTexts returns every event text the sink recorded, whatever its kind.
func sinkTexts(sink *memSink) []string {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	out := make([]string, 0, len(sink.events))
	for _, e := range sink.events {
		out = append(out, e.Kind+" "+e.Text)
	}
	return out
}

// inboxTexts returns every queued note text for one member.
func inboxTexts(tm *team, id string) []string {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	out := make([]string, 0, len(tm.inbox[id]))
	for _, m := range tm.inbox[id] {
		out = append(out, m.From+": "+m.Text)
	}
	return out
}

// A hard spool failure (the claim's journal root is not a directory, so the
// spool's mkdir fails with the claim path inside the OS error) keeps the
// readable reason in both the note and the record's SpoolErr, and neither
// carries the claim path, its key, or the credential environment value.
func TestSpoolFailureNoteAndCauseKeepClaimCredentialsOut(t *testing.T) {
	tm, sink, dir, key := productionClaimTeam(t)
	tm.wake = make(chan struct{}, 1)
	tm.launch = &durableJournal{t: tm}
	secret := noteCredentials(t)
	if err := os.WriteFile(filepath.Join(dir, protocol.JournalRoot), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	span := &launchSpan{ident: ident(1, 1), role: "worker", start: time.Now()}
	if tm.harvestLaunch(span, t.TempDir()) {
		t.Fatal("a failed spool must keep the claim for recovery, not fail cleanup open")
	}
	note := ""
	sink.mu.Lock()
	for _, e := range sink.events {
		if e.Kind == "note" {
			note += e.Text + "\n"
		}
	}
	sink.mu.Unlock()
	if !strings.Contains(note, "native session spool failed") || !strings.Contains(note, "recoverable") {
		t.Fatalf("readable spool-failure reason lost: %q", note)
	}
	assertNoClaimCredential(t, "spool-failure note", note, dir, key, secret)
	assertNoClaimCredential(t, "record SpoolErr", span.spoolErr, dir, key, secret)
	if !strings.Contains(span.spoolErr, "[claim]") {
		t.Fatalf("SpoolErr must name the scrubbed claim path, got %q", span.spoolErr)
	}
}

// A native-tool evidence record that opened but cannot take a fragment (the
// bodies path is a regular file) notes the failure with the readable
// relative name and the scrubbed cause — the claim path and key stay out.
func TestNativeToolFragmentFailureNoteKeepsClaimCredentialsOut(t *testing.T) {
	tm, sink, dir, key := productionClaimTeam(t)
	tm.launch = &durableJournal{t: tm}
	secret := noteCredentials(t)
	id := evIdent(EvidenceTool, 1)
	if err := tm.launch.(EvidenceJournal).EvidenceBegin(id); err != nil {
		t.Fatalf("begin: %v", err)
	}
	if err := os.WriteFile(filepath.Join(tm.launch.(EvidenceJournal).EvidenceDir(id), "bodies"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	nativeWriteToolFragment(tm, id, "bodies/args.json", `{"cmd":"ls"}`)
	note := ""
	sink.mu.Lock()
	for _, e := range sink.events {
		if e.Kind == "note" {
			note += e.Text + "\n"
		}
	}
	sink.mu.Unlock()
	if !strings.Contains(note, "bodies/args.json") || !strings.Contains(note, "not captured") {
		t.Fatalf("readable fragment-failure reason lost: %q", note)
	}
	assertNoClaimCredential(t, "fragment-failure note", note, dir, key, secret)
}

// The sweep's dead-claim scene notes — the spool-write and marker-write
// failures — scrub like every other outlet: the readable failure shape
// survives, the claim path and key do not travel into the Runner's log.
func TestSceneSweepFailureNotesKeepClaimCredentialsOut(t *testing.T) {
	_, _, dir, key := productionClaimTeam(t)
	secret := noteCredentials(t)
	if err := os.MkdirAll(filepath.Join(dir, "wt", "api-123"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, protocol.JournalRoot), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	var notes []string
	PreserveClaimScenes(dir, func(text string) { notes = append(notes, text) })
	if len(notes) == 0 || !strings.Contains(strings.Join(notes, "\n"), "not written") {
		t.Fatalf("scene sweep failure notes expected, got %v", notes)
	}
	for _, n := range notes {
		assertNoClaimCredential(t, "scene sweep note", n, dir, key, secret)
	}
}

// The shared event boundary scrubs every team event outlet — logf/logEvent,
// logBestEffort, direct logEvent and note (event and inbox) — while the
// legitimate identities stay and the #637 raw model materials remain
// byte-exact.
func TestSharedEventBoundaryScrubsOutletsAndKeepsModelMaterials(t *testing.T) {
	tm, sink, dir, key := productionClaimTeam(t)
	secret := noteCredentials(t)
	ctx := context.Background()
	raw := "ran in " + filepath.Join(dir, "wt", "api") + " key " + key + " env " + secret + " done"

	if err := tm.logf(ctx, "api", "worker", "command", "", raw); err != nil {
		t.Fatalf("logf: %v", err)
	}
	tm.logBestEffort(ctx, "team", "system", "note", "lead", "best effort "+raw)
	if err := tm.logEvent(ctx, protocol.Event{Agent: "api", Role: "worker", Kind: "decision", Text: "decision " + raw}); err != nil {
		t.Fatalf("logEvent: %v", err)
	}
	tm.note("lead", "queued "+raw)
	if err := tm.logModel(ctx, "api", "worker", "model_in", "raw in "+raw); err != nil {
		t.Fatalf("model_in: %v", err)
	}
	if err := tm.logModel(ctx, "api", "worker", "model_out", "raw out "+raw); err != nil {
		t.Fatalf("model_out: %v", err)
	}

	sink.mu.Lock()
	events := append([]protocol.Event(nil), sink.events...)
	sink.mu.Unlock()
	for _, e := range events {
		if e.Kind == "model_in" || e.Kind == "model_out" {
			want := "raw in " + raw
			if e.Kind == "model_out" {
				want = "raw out " + raw
			}
			if e.Text != want {
				t.Fatalf("#637 raw model material %s altered: got %q want %q", e.Kind, e.Text, want)
			}
			continue
		}
		assertNoClaimCredential(t, e.Kind+" event", e.Text, dir, key, secret)
		switch e.Kind {
		case "command":
			if !strings.Contains(e.Text, "ran in [claim]/wt/api") || !strings.Contains(e.Text, "[redacted]") || !strings.Contains(e.Text, "done") {
				t.Fatalf("readable command reason lost: %q", e.Text)
			}
			if e.Agent != "api" || e.Role != "worker" {
				t.Fatalf("legitimate identities altered: %+v", e)
			}
		case "decision":
			if !strings.Contains(e.Text, "decision ") || e.Agent != "api" || e.Role != "worker" {
				t.Fatalf("decision event altered: %+v", e)
			}
		case "note":
			if !strings.Contains(e.Text, "[claim]") || e.To != "lead" {
				t.Fatalf("note event lost its scrubbed marker or recipient: %+v", e)
			}
		}
	}
	inbox := strings.Join(inboxTexts(tm, "lead"), "\n")
	if inbox == "" || !strings.Contains(inbox, "queued") || !strings.Contains(inbox, "[claim]") {
		t.Fatalf("queued note lost readable content: %q", inbox)
	}
	assertNoClaimCredential(t, "inbox note", inbox, dir, key, secret)
}

// The whole outlet sweep under a real claim directory: a normal launch
// handoff, then a strong kill salvaged by both the live recovery engine and
// the sweep's dead-claim engine — every sink event, every recovery note,
// every archived original and the member inbox together carry neither the
// claim path, its key, nor the credential environment value, while the
// readable outcomes, named gaps and identity survive.
func TestNormalAndRecoveryOutletsSweepClaimCredentials(t *testing.T) {
	tm, sink, dir, key := productionClaimTeam(t)
	j := &durableJournal{t: tm}
	secret := noteCredentials(t)

	// Normal: one complete launch record hands off cleanly. Its private CLI
	// state dir lives inside the claim, the production layout.
	state, _ := fakeState(t, "codex")
	defer os.RemoveAll(state)
	relState := filepath.Join(dir, "cli-e2estate")
	if err := os.Rename(state, relState); err != nil {
		t.Fatalf("move state under claim: %v", err)
	}
	if err := j.SpoolNative(ident(1, 1), []string{"codex"}, relState, nil); err != nil {
		t.Fatalf("native spool: %v", err)
	}
	j.Record(LaunchRecord{Ident: ident(1, 1), Role: "worker", CLI: "codex", Model: "p/m",
		Input: "prompt", Outcome: LaunchOK, StartedAt: time.Now().Add(-time.Second), EndedAt: time.Now()})

	// Interrupted: a second launch opened its spool and was killed before
	// its record; the live recovery engine salvages what is on disk.
	if err := j.SpoolBegin(ident(2, 1)); err != nil {
		t.Fatalf("spool begin: %v", err)
	}
	tid := evIdent(EvidenceTool, 2)
	if err := j.EvidenceBegin(tid); err != nil {
		t.Fatalf("evidence begin: %v", err)
	}
	if err := j.EvidenceFragment(tid, "bodies/args.json", []byte(`{"cmd":"grep -rn pattern"}`)); err != nil {
		t.Fatalf("fragment: %v", err)
	}
	newDurableJournal(tm) // runs the live recovery engine

	// A third interrupted launch recovered by the sweep's dead-claim shape:
	// no live team owns the claim, only the claim directory and its store.
	if err := j.SpoolBegin(ident(3, 1)); err != nil {
		t.Fatalf("spool begin: %v", err)
	}
	tid3 := evIdent(EvidenceTool, 3)
	if err := j.EvidenceBegin(tid3); err != nil {
		t.Fatalf("evidence begin: %v", err)
	}
	if err := j.EvidenceFragment(tid3, "bodies/result.txt", []byte("survived")); err != nil {
		t.Fatalf("fragment: %v", err)
	}
	var sweepEvents []protocol.Event
	var recNotes []string
	recoverClaimSpools(context.Background(), &journalCore{claimDir: dir, publish: testPublisher(tm.sink.(*memSink)),
		session: "sess", sink: func(_ context.Context, ev protocol.Event) error {
			sweepEvents = append(sweepEvents, ev)
			return nil
		}, note: func(_, text string) { recNotes = append(recNotes, text) }})

	for _, txt := range sinkTexts(sink) {
		assertNoClaimCredential(t, "sink event", txt, dir, key, secret)
	}
	for _, ev := range sweepEvents {
		assertNoClaimCredential(t, "sweep recovery event", ev.Kind+" "+ev.Text, dir, key, secret)
	}
	for _, n := range recNotes {
		assertNoClaimCredential(t, "recovery note", n, dir, key, secret)
	}
	inbox := strings.Join(inboxTexts(tm, "lead"), "\n")
	assertNoClaimCredential(t, "inbox notes", inbox, dir, key, secret)

	// The interrupted records stayed explicitly incomplete in both the live
	// and the sweep-recovered outlets: recovery never reads as clean success.
	var live, swept int
	sink.mu.Lock()
	for _, ev := range sink.events {
		if ev.Kind != protocol.JournalKind {
			continue
		}
		var js protocol.JournalSummary
		if json.Unmarshal([]byte(ev.Text), &js) != nil {
			continue
		}
		if js.Outcome == LaunchInterrupted {
			live++
		}
	}
	sink.mu.Unlock()
	for _, ev := range sweepEvents {
		if ev.Kind != protocol.JournalKind {
			continue
		}
		var js protocol.JournalSummary
		if json.Unmarshal([]byte(ev.Text), &js) != nil {
			continue
		}
		if js.Outcome == LaunchInterrupted {
			swept++
		}
	}
	if live == 0 || swept == 0 {
		t.Fatalf("interrupted summaries expected from both engines, live=%d swept=%d", live, swept)
	}
}

// A salvage whose first handoff attempt fails (the recorded store path is
// unusable) keeps the spool; the retried salvage re-reads the meta.json the
// first attempt rewrote in its archive form and must not grow duplicate
// interrupted-gap lines — in the standing summary or in the archived
// meta.json original.
func TestSalvageRetryDoesNotDuplicateInterruptedGap(t *testing.T) {
	tm, sink, dir, _ := productionClaimTeam(t)
	j := &durableJournal{t: tm}
	if err := j.SpoolBegin(ident(1, 1)); err != nil {
		t.Fatalf("spool begin: %v", err)
	}
	tid := evIdent(EvidenceTool, 1)
	if err := j.EvidenceBegin(tid); err != nil {
		t.Fatalf("evidence begin: %v", err)
	}
	if err := j.EvidenceFragment(tid, "bodies/args.json", []byte(`{"cmd":"ls"}`)); err != nil {
		t.Fatalf("fragment: %v", err)
	}
	blocked := filepath.Join(dir, "store")
	if err := os.WriteFile(blocked, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	// First attempt: the store root is a file, so the handoff fails and the
	// spool is kept with its archive-form metadata.
	sink.artifactRoot = filepath.Join(blocked, "sub")
	recoverClaimSpools(ctx, &journalCore{claimDir: dir, publish: testPublisher(sink),
		session: "sess", sink: sink.Log, note: func(string, string) {}})
	if _, err := os.Stat(filepath.Join(dir, protocol.JournalRoot, evidenceDirName(tid))); err != nil {
		t.Fatalf("a failed handoff must keep the spool: %v", err)
	}
	// Retry with a working store: the record hands off exactly once, and no
	// gap line is duplicated by the replay.
	sink.mu.Lock()
	sink.events = nil
	sink.mu.Unlock()
	store := t.TempDir()
	sink.artifactRoot = store
	recoverClaimSpools(ctx, &journalCore{claimDir: dir, publish: testPublisher(sink),
		session: "sess", sink: sink.Log, note: func(string, string) {}})
	summaries := evidenceSummaries(t, sink, EvidenceTool)
	if len(summaries) != 1 {
		t.Fatalf("one interrupted summary expected, got %d", len(summaries))
	}
	seen := map[string]int{}
	for _, g := range summaries[0].Gaps {
		seen[g]++
		if seen[g] > 1 {
			t.Fatalf("a salvage retry duplicated the gap %q: %v", g, summaries[0].Gaps)
		}
	}
	if !strings.Contains(strings.Join(summaries[0].Gaps, "; "), "interrupted") {
		t.Fatalf("the interrupted gap must survive the retry: %v", summaries[0].Gaps)
	}
	// The archived meta.json original carries the same single gap lines.
	for _, en := range summaries[0].Files {
		if en.Rel != protocol.JournalMetaName {
			continue
		}
		got, _ := readPublishedOriginal(t, store, en.Digest)
		var archived protocol.JournalSummary
		if err := json.Unmarshal(got, &archived); err != nil {
			t.Fatalf("archived meta.json: %v", err)
		}
		metaSeen := map[string]int{}
		for _, g := range archived.Gaps {
			metaSeen[g]++
			if metaSeen[g] > 1 {
				t.Fatalf("salvage retry duplicated the archived meta.json gap %q: %v", g, archived.Gaps)
			}
		}
		return
	}
	t.Fatal("archived meta.json not listed in the recovered summary")
}
