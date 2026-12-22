package team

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

// evIdent is one evidence record's identity from existing dispatch facts.
func evIdent(kind string, seq int) EvidenceIdent {
	return EvidenceIdent{Kind: kind, Session: "sess", Member: "api", Role: "worker", Deleg: 1, Seq: seq}
}

// One evidence record: begin, live fragments, close. Its bodies travel to
// the original store byte-exact under pre-allocated IDs, the summary event
// names the producer kind, and the confirmed spool is gone.
func TestEvidenceRecordHandoffByteExact(t *testing.T) {
	tm, sink, dir := journalTeam(t)
	j := &durableJournal{t: tm}
	id := evIdent(EvidenceCheck, 3)

	if err := j.EvidenceBegin(id); err != nil {
		t.Fatalf("begin: %v", err)
	}
	if err := j.EvidenceFragment(id, "stdout.raw", []byte("line one\nline two\n")); err != nil {
		t.Fatalf("fragment: %v", err)
	}
	j.EvidenceRecord(EvidenceRecord{
		Ident: id, Outcome: "fail", Cause: "exit status 1",
		StartedAt: time.Now().Add(-time.Second), EndedAt: time.Now(),
		Bodies: map[string]string{
			"bodies/stderr.raw": "error: boom\n",
			"bodies/report.md":  "# report\n",
		},
		Gaps: []string{"mid-stream slice lost: the pipe closed first"},
	})

	var summaries []protocol.Event
	originals := 0
	sink.mu.Lock()
	for _, e := range sink.events {
		if e.Kind == protocol.JournalKind {
			summaries = append(summaries, e)
		}
		if e.Kind == protocol.OriginalKind {
			originals++
		}
	}
	sink.mu.Unlock()
	if len(summaries) != 1 {
		t.Fatalf("one summary event expected, got %d", len(summaries))
	}
	if summaries[0].Agent != "api" || summaries[0].Role != "worker" || summaries[0].Delegation != 1 {
		t.Fatalf("summary not tied to dispatch identity: %+v", summaries[0])
	}
	var js protocol.JournalSummary
	if err := json.Unmarshal([]byte(summaries[0].Text), &js); err != nil {
		t.Fatal(err)
	}
	if js.Kind != EvidenceCheck || js.Outcome != "fail" || js.Launch != 3 || js.Attempt != 0 {
		t.Fatalf("summary kind/outcome/seq wrong: %+v", js)
	}
	if len(js.Gaps) != 1 {
		t.Fatalf("the named gap must survive: %v", js.Gaps)
	}
	// Fragments plus bodies plus metadata, one original event each.
	if originals != len(js.Files) || len(js.Files) != 4 {
		t.Fatalf("originals=%d files=%d", originals, len(js.Files))
	}
	for _, en := range js.Files {
		got, _ := readPublishedOriginal(t, sinkArtifactRoot(t, tm), en.Digest)
		if int64(len(got)) != en.Size {
			t.Fatalf("%s: read back %d bytes, recorded %d", en.Rel, len(got), en.Size)
		}
	}
	var stdoutDigest string
	for _, en := range js.Files {
		if en.Rel == "stdout.raw" {
			stdoutDigest = en.Digest
		}
	}
	if stdoutDigest == "" {
		t.Fatalf("live fragment missing from summary: %+v", js.Files)
	}
	if got, _ := readPublishedOriginal(t, sinkArtifactRoot(t, tm), stdoutDigest); string(got) != "line one\nline two\n" {
		t.Fatal("live fragment not byte-exact")
	}
	if _, err := os.Stat(filepath.Join(dir, protocol.JournalRoot, evidenceDirName(id))); !os.IsNotExist(err) {
		t.Fatalf("confirmed evidence spool must be removed: %v", err)
	}
}

// A strong kill between begin and record: recovery salvages the fragments
// as an explicitly interrupted record of the right kind, and a replayed
// recovery adds nothing — the ledger keeps it idempotent.
func TestEvidenceCrashRecoverySalvage(t *testing.T) {
	tm, sink, dir := journalTeam(t)
	j := &durableJournal{t: tm}
	id := evIdent(EvidenceTool, 1)
	if err := j.EvidenceBegin(id); err != nil {
		t.Fatalf("begin: %v", err)
	}
	if err := j.EvidenceFragment(id, "bodies/args.json", []byte(`{"cmd":"grep -rn pattern"}`)); err != nil {
		t.Fatalf("fragment: %v", err)
	}
	// The kill: the open marker stays, no metadata rewrite, no record.

	ctx := context.Background()
	recoverClaimSpools(ctx, &journalCore{claimDir: dir, publish: testPublisher(tm.sink.(*memSink)),
		session: "sess", sink: sink.Log, note: func(member, text string) {}})

	var summaries []protocol.Event
	originals := 0
	sink.mu.Lock()
	for _, e := range sink.events {
		if e.Kind == protocol.JournalKind {
			summaries = append(summaries, e)
		}
		if e.Kind == protocol.OriginalKind {
			originals++
		}
	}
	sink.mu.Unlock()
	if len(summaries) != 1 || originals != 2 { // fragment + metadata
		t.Fatalf("salvage events: summaries=%d originals=%d", len(summaries), originals)
	}
	var js protocol.JournalSummary
	if err := json.Unmarshal([]byte(summaries[0].Text), &js); err != nil {
		t.Fatal(err)
	}
	if js.Kind != EvidenceTool || js.Outcome != LaunchInterrupted || js.Member != "api" {
		t.Fatalf("interrupted summary wrong: %+v", js)
	}
	if !strings.Contains(strings.Join(js.Gaps, "; "), "interrupted") {
		t.Fatalf("interruption must be a named gap: %v", js.Gaps)
	}
	// The salvaged fragment is readable back byte-exact.
	var argsDigest string
	for _, en := range js.Files {
		if en.Rel == "bodies/args.json" {
			argsDigest = en.Digest
		}
	}
	if argsDigest == "" {
		t.Fatalf("salvaged fragment missing: %+v", js.Files)
	}
	if got, _ := readPublishedOriginal(t, sinkArtifactRoot(t, tm), argsDigest); string(got) != `{"cmd":"grep -rn pattern"}` {
		t.Fatal("salvaged fragment not byte-exact")
	}

	// Replay: a second recovery logs nothing and stores nothing.
	before := len(sink.events)
	recoverClaimSpools(ctx, &journalCore{claimDir: dir, publish: testPublisher(tm.sink.(*memSink)),
		session: "sess", sink: sink.Log, note: func(member, text string) {}})
	if len(sink.events) != before {
		t.Fatalf("replayed recovery must be a no-op: %d -> %d events", before, len(sink.events))
	}
}

// Two producers of the same member and sequence never collide: their spool
// directories and standing event IDs differ, and each survives a replay
// with exactly its own ID.
func TestEvidenceKindsDoNotCollide(t *testing.T) {
	a := evIdent(EvidenceMessage, 1)
	b := evIdent(EvidenceScene, 1)
	if evidenceDirName(a) == evidenceDirName(b) {
		t.Fatal("distinct kinds must get distinct spool directories")
	}
	ia := evidenceEventID(a.Kind, LaunchIdent{Session: a.Session, Inst: a.Inst, Member: a.Member, Deleg: a.Deleg, Launch: a.Seq}, "bodies/x")
	ib := evidenceEventID(b.Kind, LaunchIdent{Session: b.Session, Inst: b.Inst, Member: b.Member, Deleg: b.Deleg, Launch: b.Seq}, "bodies/x")
	if ia == ib {
		t.Fatal("distinct kinds must get distinct event IDs")
	}
	// The launch derivation is untouched: kind "" keeps the standing hash.
	launch := journalEventID(LaunchIdent{Session: "sess", Member: "api", Deleg: 1, Launch: 2, Attempt: 3}, "summary")
	empty := evidenceEventID("", LaunchIdent{Session: "sess", Member: "api", Deleg: 1, Launch: 2, Attempt: 3}, "summary")
	if launch != empty {
		t.Fatal("the launch event ID derivation must be unchanged")
	}
}

// An unknown producer kind or a member-less identity is refused before any
// spool exists — a typo must not open an unidentifiable spool class.
func TestEvidenceRefusesUnknownKind(t *testing.T) {
	tm, _, dir := journalTeam(t)
	j := &durableJournal{t: tm}
	if err := j.EvidenceBegin(EvidenceIdent{Kind: "msg", Session: "sess", Member: "api", Seq: 1}); err == nil {
		t.Fatal("an unknown kind must be refused")
	}
	if err := j.EvidenceBegin(EvidenceIdent{Kind: EvidenceTool, Session: "sess", Seq: 1}); err == nil {
		t.Fatal("an identity without a member must be refused")
	}
	entries, err := os.ReadDir(filepath.Join(dir, protocol.JournalRoot))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("a refused record must leave no spool: %v", entries)
	}
}
