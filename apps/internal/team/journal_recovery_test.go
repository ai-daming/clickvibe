package team

// Recovery-gap coverage for #637 on top of the durable journal: fragments
// persist while the CLI runs (a strong kill keeps what was captured), the
// pre-exec source association lets recovery salvage native session files
// from a surviving private state directory without re-running the CLI, a
// harvest failure keeps the private state instead of destroying it, and an
// identity-less spool is kept with an honest note — never a nil-error
// diagnostic.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// A launch whose process was killed mid-stream leaves an open spool with
// exactly the fragments already written — prompt, partial streams — plus
// the pre-exec source association. Recovery salvages all of it, native
// session files included, byte-exact, without re-running the CLI.
func TestJournalFragmentSpoolAndSourceSalvage(t *testing.T) {
	t.Parallel()
	tm, sink, dir := journalTeam(t)
	j := &durableJournal{t: tm}
	state, body := fakeState(t, "codex")
	id := ident(12, 1)

	if err := j.SpoolBegin(id); err != nil {
		t.Fatal(err)
	}
	if err := j.SpoolSource(id, []string{"codex"}, state); err != nil {
		t.Fatal(err)
	}
	if err := j.SpoolFragment(id, "bodies/input.txt", []byte("the full prompt\n")); err != nil {
		t.Fatal(err)
	}
	if err := j.SpoolFragment(id, "bodies/stdout.raw", []byte("partial st")); err != nil {
		t.Fatal(err)
	}
	if err := j.SpoolFragment(id, "bodies/stdout.raw", []byte("ream tail\n")); err != nil {
		t.Fatal(err)
	}
	sp := filepath.Join(dir, protocol.JournalRoot, dirName(id))
	// The pre-exec association is durable before exec: the partial meta
	// names the private state dir recovery may salvage from.
	var pm protocol.JournalSummary
	b, err := os.ReadFile(filepath.Join(sp, protocol.JournalMetaName))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &pm); err != nil {
		t.Fatal(err)
	}
	if pm.NativeSource != state || pm.Member != id.Member {
		t.Fatalf("partial meta must carry identity and native source: %+v", pm)
	}
	// The kill: no Record ever runs. Recovery happens at the next
	// construction — no CLI, no member session.
	newDurableJournal(tm)
	summary, _ := journalKinds(sink)
	if len(summary) != 1 {
		t.Fatalf("one interrupted summary expected, got %d", len(summary))
	}
	var js protocol.JournalSummary
	if err := json.Unmarshal([]byte(summary[0].Text), &js); err != nil {
		t.Fatal(err)
	}
	if js.Outcome != LaunchInterrupted || js.Member != "api" {
		t.Fatalf("interrupted summary wrong: %+v", js)
	}
	promptOK, streamOK, nativeOK := false, false, false
	recovered := false
	for _, en := range js.Files {
		got, _ := readPublishedOriginal(t, sink.artifactRoot, en.Digest)
		switch en.Rel {
		case "bodies/input.txt":
			promptOK = string(got) == "the full prompt\n"
		case "bodies/stdout.raw":
			streamOK = string(got) == "partial stream tail\n"
		case nativeSpoolPrefix + "/sessions/2026/rollout-1.jsonl":
			nativeOK = string(got) == string(body)
		}
	}
	for _, g := range js.Gaps {
		if strings.Contains(g, "recovered from the private CLI state directory") {
			recovered = true
		}
	}
	if !promptOK || !streamOK || !nativeOK || !recovered {
		t.Fatalf("salvage incomplete: prompt=%v stream=%v native=%v recoveredGap=%v files=%+v gaps=%+v", promptOK, streamOK, nativeOK, recovered, js.Files, js.Gaps)
	}
	if _, err := os.Stat(sp); !os.IsNotExist(err) {
		t.Fatalf("salvaged spool must be removed: %v", err)
	}
}

// A spool whose recorded identity carries no member (valid JSON, nil
// error) cannot be attributed: it is kept with an explicit note and never
// panics on the missing error.
func TestJournalSalvageEmptyMemberKeepsSpool(t *testing.T) {
	t.Parallel()
	tm, sink, dir := journalTeam(t)
	sp := filepath.Join(dir, protocol.JournalRoot, dirName(ident(13, 1)))
	if err := os.MkdirAll(filepath.Join(sp, "bodies"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sp, protocol.JournalOpenName), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sp, protocol.JournalMetaName), []byte(`{"version":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sp, "bodies", "stdout.raw"), []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	newDurableJournal(tm)
	if len(sink.kinds()) != 1 || !sink.hasEvent("note", "recorded identity has no member") {
		t.Fatalf("member-less spool must be kept with an explicit note, got %v", sink.kinds())
	}
	if _, err := os.Stat(filepath.Join(sp, "bodies", "stdout.raw")); err != nil {
		t.Fatalf("member-less spool must stay for the sweep guard: %v", err)
	}
}

// A recorded source that no longer exists is an honest named gap, not a
// silent hole in the interrupted summary.
// A salvage retried after a failed handoff must reproduce the exact
// persisted metadata: the first attempt rewrote meta.json in its archive
// form (NativeSource dropped, the vanished source named as a gap), and the
// retry reads that clean copy — harvestNativeSource then returns an empty
// cause, which must not be appended as a trailing empty gap line. A grown
// meta.json changes the serialized bytes of the deterministic summary
// event replay logs under the same event ID.
func TestJournalSalvageRetryPreservesPersistedMetaBytes(t *testing.T) {
	t.Parallel()
	tm, sink, dir := journalTeam(t)
	j := &durableJournal{t: tm}
	state, _ := fakeState(t, "codex")
	id := ident(20, 1)
	if err := j.SpoolBegin(id); err != nil {
		t.Fatal(err)
	}
	if err := j.SpoolSource(id, []string{"codex"}, state); err != nil {
		t.Fatal(err)
	}
	// A fragment gives the handoff something to publish, so the injected
	// store failure actually fails the handoff and keeps the spool.
	if err := j.SpoolFragment(id, "bodies/input.txt", []byte("partial prompt\n")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(state); err != nil {
		t.Fatal(err)
	}
	sp := filepath.Join(dir, protocol.JournalRoot, dirName(id))
	metaPath := filepath.Join(sp, protocol.JournalMetaName)
	// First salvage: the archive-form meta.json is persisted, but the
	// handoff fails, so the spool stays for a later attempt.
	sink.artifactErr = errors.New("original store temporarily unavailable")
	newDurableJournal(tm)
	first, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatalf("first salvage must persist the archive-form meta: %v", err)
	}
	var fm protocol.JournalSummary
	if err := json.Unmarshal(first, &fm); err != nil {
		t.Fatal(err)
	}
	if fm.NativeSource != "" {
		t.Fatalf("persisted archive meta must drop the native source: %+v", fm)
	}
	// Retry: the same spool is salvaged again from its own persisted copy,
	// with the store still failing so the spool stays for comparison.
	newDurableJournal(tm)
	second, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatalf("retry must keep the spool's meta: %v", err)
	}
	if string(first) != string(second) {
		t.Fatalf("retry changed the persisted meta bytes (%d -> %d):\nfirst:  %s\nsecond: %s", len(first), len(second), first, second)
	}
	var sm protocol.JournalSummary
	if err := json.Unmarshal(second, &sm); err != nil {
		t.Fatal(err)
	}
	for _, g := range sm.Gaps {
		if g == "" {
			t.Fatalf("the replayed meta carries an empty gap line: %+v", sm.Gaps)
		}
	}
	_, summaryEvents := journalSummaryEvents(sink)
	if len(summaryEvents) < 2 || summaryEvents[0].Text != summaryEvents[len(summaryEvents)-1].Text {
		t.Fatalf("the retried summary must keep its exact serialized bytes: %+v", summaryEvents)
	}
	// With the store healthy again, the retried spool is reclaimed.
	sink.artifactErr = nil
	newDurableJournal(tm)
	if _, err := os.Stat(sp); !os.IsNotExist(err) {
		t.Fatalf("the retried spool must still be reclaimed after a clean handoff: %v", err)
	}
}

func TestJournalSourceGoneRecordedAsGap(t *testing.T) {
	t.Parallel()
	tm, sink, _ := journalTeam(t)
	j := &durableJournal{t: tm}
	state, _ := fakeState(t, "pi")
	id := ident(14, 1)
	if err := j.SpoolBegin(id); err != nil {
		t.Fatal(err)
	}
	if err := j.SpoolSource(id, []string{"pi"}, state); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(state); err != nil {
		t.Fatal(err)
	}
	newDurableJournal(tm)
	summary, _ := journalKinds(sink)
	var js protocol.JournalSummary
	if len(summary) != 1 {
		t.Fatalf("one interrupted summary expected, got %d", len(summary))
	}
	if err := json.Unmarshal([]byte(summary[0].Text), &js); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, g := range js.Gaps {
		if strings.Contains(g, "no longer exists") {
			found = true
		}
	}
	if !found {
		t.Fatalf("the vanished source must be a named gap: %+v", js.Gaps)
	}
}

// harvestFailRecorder fails the native spool, so the session-level cleanup
// must keep the private CLI state directory instead of destroying data
// that is still recoverable.
type harvestFailRecorder struct {
	launchRecorder
	fail error
}

func (r *harvestFailRecorder) SpoolNative(id LaunchIdent, argv []string, stateDir string, rawStdout []byte, sw ...launchSwitch) error {
	if err := r.launchRecorder.SpoolNative(id, argv, stateDir, rawStdout, sw...); err != nil {
		return err
	}
	return r.fail
}

func TestSessionKeepsPrivateStateWhenNativeSpoolFails(t *testing.T) {
	withoutNamespaceSandbox(t)
	repo, bin, dir := launchFixture(t)
	lead := piFakeModel(t, bin, "lead", "", []string{
		`{"name":"cv_no_changes","arguments":{"summary":"nothing"}}`,
	})
	sink := &memSink{repo: repo}
	jr := &harvestFailRecorder{fail: fmt.Errorf("spool refused: disk full")}
	models := p.Models{Lead: lead, Worker: []string{"true"}, Reviewer: []string{"true"}, TimeoutSeconds: 30}
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/ljournal-keep"
	j.Digest = "d-ljournal-keep"
	if _, err := Run(context.Background(), j, models, dir, sink, withLaunchJournalForTest(jr)); err != nil {
		t.Fatalf("a spool failure must stay fail-open for the inference: %v", err)
	}
	jrs := jr
	jrs.mu.Lock()
	defer jrs.mu.Unlock()
	if len(jrs.spool) == 0 || jrs.spool[0].dir == "" {
		t.Fatalf("the launch must have attempted the native spool: %+v", jrs.spool)
	}
	if _, err := os.Stat(filepath.Join(jrs.spool[0].dir, "sessions", "native.jsonl")); err != nil {
		t.Fatalf("a failed native spool must keep the private CLI state dir: %v", err)
	}
	if !sink.hasEvent("note", "the private CLI state directory is kept") {
		t.Fatalf("the kept directory must be observable: %v", sink.kinds())
	}
}

// The production default (a durable journal attached to every run) persists
// the prompt, the raw streams and the native session files into the spool
// during the launch itself — before any Record, harvest or cleanup.
func TestRunDefaultJournalPersistsLaunchFragments(t *testing.T) {
	withoutNamespaceSandbox(t)
	repo, bin, dir := launchFixture(t)
	lead := piFakeModel(t, bin, "lead", "", []string{
		`{"name":"cv_no_changes","arguments":{"summary":"nothing"}}`,
	})
	sink := &memSink{repo: repo, artifactErr: errors.New("upload spool unavailable")}
	models := p.Models{Lead: lead, Worker: []string{"true"}, Reviewer: []string{"true"}, TimeoutSeconds: 30}
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/ljournal-frag"
	j.Digest = "d-ljournal-frag"
	// No journal option: the production default attaches the durable
	// journal.
	if _, err := Run(context.Background(), j, models, dir, sink); err != nil {
		t.Fatalf("Run: %v", err)
	}
	root := filepath.Join(dir, protocol.JournalRoot)
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) == 0 {
		t.Fatalf("the default durable journal must spool launches: %v", err)
	}
	found := false
	for _, e := range entries {
		sp := filepath.Join(root, e.Name())
		if !strings.HasSuffix(e.Name(), "lead-d0-l1-a1") {
			continue
		}
		found = true
		input, err := os.ReadFile(filepath.Join(sp, "bodies", "input.txt"))
		if err != nil || len(input) == 0 {
			t.Fatalf("the prompt must be persisted during the launch: %v", err)
		}
		out, err := os.ReadFile(filepath.Join(sp, "bodies", "stdout.raw"))
		if err != nil || !strings.Contains(string(out), "raw stdout from turn 1") {
			t.Fatalf("the raw stdout must be persisted during the launch: %v (%q)", err, out)
		}
		native, err := os.ReadFile(filepath.Join(sp, nativeSpoolPrefix, "sessions", "native.jsonl"))
		if err != nil || !strings.Contains(string(native), "native turn 1") {
			t.Fatalf("the native session file must be in the spool: %v", err)
		}
		var meta protocol.JournalSummary
		b, err := os.ReadFile(filepath.Join(sp, protocol.JournalMetaName))
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(b, &meta); err != nil {
			t.Fatal(err)
		}
		// The completed record's persisted metadata is its archive form:
		// the private CLI state dir was a recovery fact while the spool was
		// open, and an ended record never harvests from it — the native
		// session files above are already in the spool.
		if meta.Outcome != LaunchOK || meta.Member != "lead" || meta.NativeSource != "" {
			t.Fatalf("completed meta wrong: %+v", meta)
		}
	}
	if !found {
		t.Fatalf("the lead launch spool is missing under %s", root)
	}
}

// A resumption of the same claim whose interrupted launch could not be
// archived must never share the dead run's spool directory: a fresh run
// launches the same member with the same per-member sequence, so a
// session-blind spool name would overwrite the captured prompt and append
// its own stream to the killed launch's fragments. The spool name is
// therefore scoped by the session marker, and the interrupted spool stays
// exactly as the kill left it until recovery archives it.
func TestJournalReplayDoesNotClobberInterruptedSpool(t *testing.T) {
	withoutNamespaceSandbox(t)
	repo, bin, claim := launchFixture(t)
	dead, sink, dir := journalTeam(t)
	sink.artifactErr = errors.New("upload spool unavailable")
	if dir != claim {
		dir = claim
		dead.dir = claim
	}
	id := LaunchIdent{Session: "dead-session", Member: "lead", Deleg: 0, Launch: 1, Attempt: 1}
	j := &durableJournal{t: dead}
	if err := j.SpoolBegin(id); err != nil {
		t.Fatal(err)
	}
	if err := j.SpoolFragment(id, "bodies/input.txt", []byte("the killed run's prompt\n")); err != nil {
		t.Fatal(err)
	}
	if err := j.SpoolFragment(id, "bodies/stdout.raw", []byte("the killed run's partial stream\n")); err != nil {
		t.Fatal(err)
	}
	sp := filepath.Join(claim, protocol.JournalRoot, dirName(id))

	// A fresh resumption of the same claim: a new session, the same member
	// and launch sequence, a launch that completes.
	lead := piFakeModel(t, bin, "lead", "", []string{
		`{"name":"cv_no_changes","arguments":{"summary":"nothing"}}`,
	})
	models := p.Models{Lead: lead, Worker: []string{"true"}, Reviewer: []string{"true"}, TimeoutSeconds: 30}
	jb := baseJob(repo)
	jb.Base = headSHA(t, repo)
	jb.Branch = "clickvibe/ljournal-replay"
	jb.Digest = "d-ljournal-replay"
	if _, err := Run(context.Background(), jb, models, claim, sink); err != nil {
		t.Fatalf("the resumption must run: %v", err)
	}

	input, err := os.ReadFile(filepath.Join(sp, "bodies", "input.txt"))
	if err != nil || string(input) != "the killed run's prompt\n" {
		t.Fatalf("the interrupted prompt must survive a resumption byte-exact: %v %q", err, input)
	}
	out, err := os.ReadFile(filepath.Join(sp, "bodies", "stdout.raw"))
	if err != nil || string(out) != "the killed run's partial stream\n" {
		t.Fatalf("the interrupted stream must not be appended to or overwritten: %v %q", err, out)
	}
	if _, err := os.Stat(filepath.Join(sp, protocol.JournalOpenName)); err != nil {
		t.Fatalf("the interrupted spool must stay open for recovery: %v", err)
	}
	var meta protocol.JournalSummary
	b, err := os.ReadFile(filepath.Join(sp, protocol.JournalMetaName))
	if err != nil {
		t.Fatal(err)
	}
	if json.Unmarshal(b, &meta) != nil || meta.Session != "dead-session" {
		t.Fatalf("the interrupted spool's identity must stay the dead run's: %s", b)
	}
}

// A real harvest failure with the source still on disk — here, one of the
// two native session files is unreadable — is not a genuine capture gap
// even when the other file spools fine: a partial capture means some
// original bytes are still captured nowhere, so the salvage keeps the
// spool and its recorded NativeSource instead of scrubbing and archiving
// it. A later attempt after the read failure clears recovers both files
// and ends the record with both byte contents verifiable in the store.
func TestJournalSalvageKeepsSourceForLaterRecovery(t *testing.T) {
	t.Parallel()
	tm, sink, dir := journalTeam(t)
	j := &durableJournal{t: tm}
	state, body := fakeState(t, "codex")
	// A second allowlisted native session file: its distinct bytes are the
	// partial-capture witness — the readable file spools while this one
	// fails, and both must be byte-exact in the store after the recovery.
	secondRel := "sessions/2026/rollout-2.jsonl"
	secondBody := []byte("{\"type\":\"event\",\"seq\":2}\n")
	second := filepath.Join(state, filepath.FromSlash(secondRel))
	if err := os.WriteFile(second, secondBody, 0o600); err != nil {
		t.Fatal(err)
	}
	id := ident(16, 1)
	if err := j.SpoolBegin(id); err != nil {
		t.Fatal(err)
	}
	if err := j.SpoolSource(id, []string{"codex"}, state); err != nil {
		t.Fatal(err)
	}
	sp := filepath.Join(dir, protocol.JournalRoot, dirName(id))
	// The real read failure: the second allowlisted native session file is
	// unreadable, so the harvest captures only the first while the source
	// survives.
	if err := os.Chmod(second, 0o000); err != nil {
		t.Fatal(err)
	}
	newDurableJournal(tm)

	// The spool stays: no interrupted summary event, no archived marker,
	// and meta.json still names the private source the retry harvests from.
	summary, originals := journalKinds(sink)
	if len(summary) != 0 || originals != 0 {
		t.Fatalf("a failed harvest must not end the record: %d summaries, %d originals", len(summary), originals)
	}
	var pm protocol.JournalSummary
	b, err := os.ReadFile(filepath.Join(sp, protocol.JournalMetaName))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &pm); err != nil {
		t.Fatal(err)
	}
	if pm.NativeSource != state || pm.Member != id.Member {
		t.Fatalf("a failed harvest keeps the spool and its recorded source: %+v", pm)
	}
	if _, err := os.Lstat(filepath.Join(sp, protocol.JournalArchivedName)); !os.IsNotExist(err) {
		t.Fatalf("a failed harvest must not write the archived marker: %v", err)
	}

	// The later recovery: the read failure cleared, the same spool's
	// salvage succeeds — both original files travel byte-exact and the
	// record ends in its archive form without the private source.
	if err := os.Chmod(second, 0o600); err != nil {
		t.Fatal(err)
	}
	newDurableJournal(tm)
	summary, originals = journalKinds(sink)
	if len(summary) != 1 || originals == 0 {
		t.Fatalf("the recovered harvest must end the record: %d summaries, %d originals", len(summary), originals)
	}
	// The successful recovery ends the spool: its bytes travelled to the
	// original store, the archived meta drops the private source, and the
	// native session file is in the record's file listing byte-counted.
	if _, err := os.Stat(sp); !os.IsNotExist(err) {
		t.Fatalf("the successful recovery must end and remove the spool: %v", err)
	}
	var am protocol.JournalSummary
	if err := json.Unmarshal([]byte(summary[0].Text), &am); err != nil {
		t.Fatal(err)
	}
	if am.NativeSource != "" {
		t.Fatalf("the archived summary must drop the private source after a successful harvest: %+v", am)
	}
	listed := 0
	for _, f := range am.Files {
		switch f.Rel {
		case "native/sessions/2026/rollout-1.jsonl":
			if f.Size != int64(len(body)) {
				t.Fatalf("recovered first file size %d, want %d", f.Size, len(body))
			}
			got, _ := readPublishedOriginal(t, sink.artifactRoot, f.Digest)
			if string(got) != string(body) {
				t.Fatalf("recovered first file bytes differ: %q", got)
			}
			listed++
		case "native/sessions/2026/rollout-2.jsonl":
			if f.Size != int64(len(secondBody)) {
				t.Fatalf("recovered second file size %d, want %d", f.Size, len(secondBody))
			}
			got, _ := readPublishedOriginal(t, sink.artifactRoot, f.Digest)
			if string(got) != string(secondBody) {
				t.Fatalf("recovered second file bytes differ: %q", got)
			}
			listed++
		}
	}
	if listed != 2 {
		t.Fatalf("both recovered native session files must be in the record byte-verified: %d of 2: %+v", listed, am.Files)
	}
}

// A recorded source that exists but holds no allowlisted native session
// files is an expected absence, not a stuck I/O failure: the salvage adds
// the gap and ends the record — the spool is not pinned forever on a
// source that provably has nothing to yield. The archived summary is the
// one the archive boundary produces (no NativeSource), and the expected-
// missing gap is the capture outcome, not the harvest cause text.
func TestJournalSalvageExpectedMissingSourceEndsRecord(t *testing.T) {
	t.Parallel()
	tm, sink, dir := journalTeam(t)
	j := &durableJournal{t: tm}
	state := t.TempDir() // no allowlisted native session files at all
	id := ident(17, 1)
	if err := j.SpoolBegin(id); err != nil {
		t.Fatal(err)
	}
	if err := j.SpoolSource(id, []string{"codex"}, state); err != nil {
		t.Fatal(err)
	}
	sp := filepath.Join(dir, protocol.JournalRoot, dirName(id))
	// The spool itself carries the capture outcome of the expected-absence
	// salvage: evidence.json names expected-missing and holds no file.
	newDurableJournal(tm)
	summary, _ := journalKinds(sink)
	if len(summary) != 1 {
		t.Fatalf("an expected-missing source must end the record: %d summaries", len(summary))
	}
	if _, err := os.Stat(sp); !os.IsNotExist(err) {
		t.Fatalf("the ended spool must not stay behind: %v", err)
	}
	var am protocol.JournalSummary
	if err := json.Unmarshal([]byte(summary[0].Text), &am); err != nil {
		t.Fatal(err)
	}
	if am.Outcome != LaunchInterrupted {
		t.Fatalf("the archived summary names the interruption: %+v", am)
	}
	if strings.Contains(summary[0].Text, "native_source") {
		t.Fatalf("the archived summary must not carry the private source: %s", summary[0].Text)
	}
	joined := strings.Join(am.Gaps, " ")
	if !strings.Contains(joined, "recovery from the recorded private CLI state directory") || !strings.Contains(joined, nativeGapExpectedMissing) {
		t.Fatalf("the expected-missing capture outcome must be a named gap: %+v", am.Gaps)
	}
	if !strings.Contains(joined, "interrupted before its record completed") {
		t.Fatalf("the interruption gap is named too: %+v", am.Gaps)
	}
}

// An empty recorded source is an expected absence through the shared
// capture outcome: with an allowlisted directory present but no files, the
// salvage names the expected-missing gap and ends the record — never a
// read failure, never a pinned spool.
func TestJournalSalvageEmptyAllowlistedSourceEndsRecord(t *testing.T) {
	t.Parallel()
	tm, sink, dir := journalTeam(t)
	j := &durableJournal{t: tm}
	state := t.TempDir()
	if err := os.MkdirAll(filepath.Join(state, "sessions"), 0o700); err != nil {
		t.Fatal(err)
	}
	id := ident(18, 1)
	if err := j.SpoolBegin(id); err != nil {
		t.Fatal(err)
	}
	if err := j.SpoolSource(id, []string{"codex"}, state); err != nil {
		t.Fatal(err)
	}
	sp := filepath.Join(dir, protocol.JournalRoot, dirName(id))
	newDurableJournal(tm)
	summary, originals := journalKinds(sink)
	if len(summary) != 1 {
		t.Fatalf("an empty allowlisted source must end the record: %d summaries", len(summary))
	}
	if _, err := os.Stat(sp); !os.IsNotExist(err) {
		t.Fatalf("the ended spool is removed after a clean handoff: %v", err)
	}
	// The originals that travel are the spool's own record files (the
	// recorded meta and the evidence); no native session file is among them.
	if originals == 0 {
		t.Fatalf("the record itself still travels")
	}
	var am protocol.JournalSummary
	if err := json.Unmarshal([]byte(summary[0].Text), &am); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(am.Gaps, " ")
	if !strings.Contains(joined, nativeGapExpectedMissing) {
		t.Fatalf("the expected-missing capture outcome must be a named gap: %+v", am.Gaps)
	}
	for _, g := range am.Gaps {
		if strings.Contains(g, nativeGapReadError) {
			t.Fatalf("an empty source is not a read failure: %+v", am.Gaps)
		}
	}
}
