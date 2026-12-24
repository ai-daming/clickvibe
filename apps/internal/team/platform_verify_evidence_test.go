package team

// #828 evidence wiring: every classified cv_platform_verify outcome lands
// in the shared EvidenceJournal as an attributable EvidenceTool record and
// in the bounded window the Reviewer handoff renders. Tests run on the
// fake seam — no real Runner, Server or review session — and cover the
// classified presentations (passed, failed, untested, unknown,
// unavailable), the non-applicable (candidate changed) marking, the
// archive path through the production durable journal, and the handoff
// rendering's explicit not-verified wording.

import (
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	protocol "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

var (
	errEchoReset     = errors.New("post platform-verify/query: connection reset by peer")
	errPvUnsupported = errors.New("platform verify: not supported by this Server: request")
)

// pvEvidenceJournal captures the EvidenceRecord calls the tool makes, over
// the production journal when one is attached, so the structured body and
// the attribution are assertable without re-implementing the store layout.
type noopEvidenceJournal struct{}

func (noopEvidenceJournal) EvidenceBegin(EvidenceIdent) error                    { return nil }
func (noopEvidenceJournal) EvidenceDir(EvidenceIdent) string                     { return "" }
func (noopEvidenceJournal) EvidenceFragment(EvidenceIdent, string, []byte) error { return nil }
func (noopEvidenceJournal) EvidenceRecord(EvidenceRecord)                        {}

// pvEvidenceJournal captures EvidenceRecord calls; the embedded journals
// back the LaunchJournal field and, when durable is set, the real archive.
type pvEvidenceJournal struct {
	LaunchJournal
	EvidenceJournal
	durable *durableJournal // optional real archive target
	mu      sync.Mutex
	records []EvidenceRecord
}

func (j *pvEvidenceJournal) EvidenceRecord(rec EvidenceRecord) {
	j.mu.Lock()
	j.records = append(j.records, rec)
	j.mu.Unlock()
	if j.durable != nil {
		j.durable.EvidenceRecord(rec)
	}
}

func (j *pvEvidenceJournal) snapshot() []EvidenceRecord {
	j.mu.Lock()
	defer j.mu.Unlock()
	return append([]EvidenceRecord(nil), j.records...)
}

// pvToolRecords filters the captured records to the platform-verify tool
// records and unmarshals their structured bodies.
func pvToolRecords(t *testing.T, j *pvEvidenceJournal) []platformVerifyRecord {
	t.Helper()
	var recs []platformVerifyRecord
	for _, r := range j.snapshot() {
		if r.Ident.Kind != EvidenceTool || r.Ident.Member != "lead" {
			continue
		}
		body, ok := r.Bodies["bodies/report.json"]
		if !ok {
			continue
		}
		var rec platformVerifyRecord
		if err := json.Unmarshal([]byte(body), &rec); err != nil {
			t.Fatalf("structured report body: %v", err)
		}
		if rec.Outcome != r.Outcome {
			t.Fatalf("record outcome %q disagrees with the summary %q", rec.Outcome, r.Outcome)
		}
		recs = append(recs, rec)
	}
	return recs
}

// pvEvidenceFixture extends the pv fixture with a capturing journal, so
// each test asserts both the archive record and the handoff window.
func pvEvidenceFixture(t *testing.T) (*team, *toolSession, *fakePlatformVerify, *pvEvidenceJournal) {
	t.Helper()
	tm, sess, fake := pvFixture(t)
	j := &pvEvidenceJournal{EvidenceJournal: noopEvidenceJournal{}}
	tm.launch = j
	sess.me = tm.members["lead"]
	return tm, sess, fake, j
}

// A passed receipt archives a passed record bound to the exact candidate
// pair, with the actual platform, entry, scope and per-command results,
// and the handoff window carries the same record.
func TestPlatformVerifyEvidencePassed(t *testing.T) {
	tm, sess, fake, j := pvEvidenceFixture(t)
	actual := protocol.PlatformTarget{HostOS: "darwin", HostArch: "arm64"}
	fake.requestFn = func(req protocol.PlatformVerifyRequest) protocol.PlatformVerifyStatus {
		return pvTerminal(req, protocol.PlatformVerifyPassed, 1, actual, map[string]string{"cmd1": "pass"})
	}
	out, err := sess.invoke("cv_platform_verify", pvArgs("arm64", `[["go","test","./..."]]`))
	if err != nil || !strings.Contains(out, "passed") {
		t.Fatalf("invoke: out=%q err=%v", out, err)
	}
	recs := pvToolRecords(t, j)
	if len(recs) != 1 {
		t.Fatalf("exactly one archived record expected, got %d", len(recs))
	}
	rec := recs[0]
	if rec.Outcome != pvOutcomePassed {
		t.Fatalf("outcome = %q, want passed", rec.Outcome)
	}
	if rec.Head != pvOID(1) || rec.Base != pvOID(2) {
		t.Fatalf("record must bind the tracked candidate pair: head=%q base=%q", rec.Head, rec.Base)
	}
	if rec.ActualOS != "darwin" || rec.ActualArch != "arm64" {
		t.Fatalf("actual platform fact wrong: %s/%s", rec.ActualOS, rec.ActualArch)
	}
	if rec.Entry != protocol.PlatformVerifyEntry {
		t.Fatalf("entry wrong: %q", rec.Entry)
	}
	if rec.Scope == "" || rec.RequestID == "" {
		t.Fatalf("scope and request id must be attributed: %+v", rec)
	}
	if len(rec.Commands) != 1 || rec.Commands[0].Outcome != protocol.PlatformVerifyPassed || rec.Commands[0].ExitCode == nil || *rec.Commands[0].ExitCode != 0 {
		t.Fatalf("command results wrong: %+v", rec.Commands)
	}
	if rec.Cause != "" {
		t.Fatalf("a passed record carries no cause: %q", rec.Cause)
	}
	// The exact text the Lead saw is preserved as an original body.
	for _, r := range j.snapshot() {
		if r.Ident.Kind == EvidenceTool && r.Ident.Member == "lead" && !strings.Contains(r.Bodies["bodies/report.txt"], "passed") {
			t.Fatalf("the text body must carry the Lead's report:\n%s", r.Bodies["bodies/report.txt"])
		}
	}
	// The in-memory handoff window mirrors the archive.
	if w := pvWindow(tm); len(w) != 1 || w[0].Outcome != pvOutcomePassed {
		t.Fatalf("handoff window wrong: %+v", w)
	}
}

// A failed verification archives failed with the exit code and cause, and
// the never-ran command stays explicitly untested in the record.
func TestPlatformVerifyEvidenceFailed(t *testing.T) {
	tm, sess, fake, j := pvEvidenceFixture(t)
	actual := protocol.PlatformTarget{HostOS: "darwin", HostArch: "amd64"}
	fake.requestFn = func(req protocol.PlatformVerifyRequest) protocol.PlatformVerifyStatus {
		return pvTerminal(req, protocol.PlatformVerifyFailed, 1, actual, map[string]string{
			"cmd1": "fail:build error on darwin", "cmd2": "untested:previous command failed"})
	}
	if _, err := sess.invoke("cv_platform_verify", pvArgs("", `[["go","build","./..."],["go","test","./..."]]`)); err != nil {
		t.Fatalf("invoke: %v", err)
	}
	recs := pvToolRecords(t, j)
	if len(recs) != 1 || recs[0].Outcome != pvOutcomeFailed {
		t.Fatalf("failed record wrong: %+v", recs)
	}
	rec := recs[0]
	if rec.Commands[0].ExitCode == nil || *rec.Commands[0].ExitCode != 1 || rec.Commands[0].Cause == "" {
		t.Fatalf("failed command must carry its exit code and cause: %+v", rec.Commands[0])
	}
	if !strings.Contains(rec.Untested, "cmd2") {
		t.Fatalf("the never-ran command must stay untested: %q", rec.Untested)
	}
	if notes := platformVerifyHandoffNotes(tm.platformVerifyEvidenceSnapshot()); strings.Contains(notes, "outcome=passed") || !strings.Contains(notes, "outcome=failed") {
		t.Fatalf("the handoff must present failed without reading as passed:\n%s", notes)
	}
}

// No matching Runner archives the explicit untested outcome with the
// reason, and the handoff labels it NOT verified.
func TestPlatformVerifyEvidenceUntested(t *testing.T) {
	tm, sess, fake, j := pvEvidenceFixture(t)
	fake.requestFn = pvUntestedNoMatch
	if _, err := sess.invoke("cv_platform_verify", pvArgs("", `[["go","test","./..."]]`)); err != nil {
		t.Fatalf("invoke: %v", err)
	}
	recs := pvToolRecords(t, j)
	if len(recs) != 1 || recs[0].Outcome != pvOutcomeUntested {
		t.Fatalf("untested record wrong: %+v", recs)
	}
	if recs[0].Reason != protocol.PlatformVerifyReasonNoMatchingRunner {
		t.Fatalf("the reason must be named: %q", recs[0].Reason)
	}
	if recs[0].ActualOS != "" {
		t.Fatalf("no result arrived, so no actual platform may appear: %+v", recs[0])
	}
	notes := platformVerifyHandoffNotes(tm.platformVerifyEvidenceSnapshot())
	if !strings.Contains(notes, "outcome=untested") || !strings.Contains(notes, "NOT verified") {
		t.Fatalf("the handoff must present untested explicitly:\n%s", notes)
	}
	if strings.Contains(notes, "outcome=passed") {
		t.Fatalf("an untested item must never read as passed:\n%s", notes)
	}
}

// An interrupted echo archives unknown — never passed — and the legacy
// degradation archives unavailable.
func TestPlatformVerifyEvidenceUnknownAndUnavailable(t *testing.T) {
	tm, sess, fake, j := pvEvidenceFixture(t)
	fake.requestFn = pvClaimed
	fake.queryErr = errEchoReset
	out, err := sess.invoke("cv_platform_verify", pvArgs("", `[["go","test","./..."]]`))
	if err != nil || !strings.Contains(out, "unknown") {
		t.Fatalf("unknown echo: out=%q err=%v", out, err)
	}
	recs := pvToolRecords(t, j)
	if len(recs) != 1 || recs[0].Outcome != pvOutcomeUnknown {
		t.Fatalf("unknown record wrong: %+v", recs)
	}
	if strings.Contains(platformVerifyHandoffNotes(tm.platformVerifyEvidenceSnapshot()), "outcome=passed") {
		t.Fatal("an unknown echo must never read as passed in the handoff")
	}
	// Legacy 404: explicit unavailable in both surfaces.
	tm2, sess2, fake2, j2 := pvEvidenceFixture(t)
	fake2.requestErr = errPvUnsupported
	if _, err := sess2.invoke("cv_platform_verify", pvArgs("", `[["go","test","./..."]]`)); err != nil {
		t.Fatalf("unavailable invoke: %v", err)
	}
	recs2 := pvToolRecords(t, j2)
	if len(recs2) != 1 || recs2[0].Outcome != pvOutcomeUnavailable {
		t.Fatalf("unavailable record wrong: %+v", recs2)
	}
	_ = tm2
	notes := platformVerifyHandoffNotes(tm2.platformVerifyEvidenceSnapshot())
	if !strings.Contains(notes, "outcome=unavailable") || strings.Contains(notes, "outcome=passed") {
		t.Fatalf("the handoff must present the degradation explicitly:\n%s", notes)
	}
}

// A result the current candidate no longer covers stays history: the
// record and the handoff both carry the not-applicable marking, and the
// item stays untested for the current candidate.
func TestPlatformVerifyEvidenceStaleMarkedNotApplicable(t *testing.T) {
	tm, sess, fake, j := pvEvidenceFixture(t)
	actual := protocol.PlatformTarget{HostOS: "darwin", HostArch: "arm64"}
	fake.requestFn = func(req protocol.PlatformVerifyRequest) protocol.PlatformVerifyStatus {
		st := pvTerminal(req, protocol.PlatformVerifyPassed, 1, actual, map[string]string{"cmd1": "pass"})
		st.Applicable, st.StaleReason = false, protocol.PlatformVerifyStaleCandidate
		return st
	}
	out, err := sess.invoke("cv_platform_verify", pvArgs("arm64", `[["go","test","./..."]]`))
	if err != nil || !strings.Contains(out, "no longer applies") {
		t.Fatalf("stale invoke: out=%q err=%v", out, err)
	}
	recs := pvToolRecords(t, j)
	if len(recs) != 1 || recs[0].Outcome != pvOutcomePassed {
		t.Fatalf("the stale record still archives the reported state: %+v", recs)
	}
	if recs[0].Applicable == nil || *recs[0].Applicable || recs[0].StaleReason != protocol.PlatformVerifyStaleCandidate {
		t.Fatalf("the stale marking must be explicit: %+v", recs[0])
	}
	notes := platformVerifyHandoffNotes(tm.platformVerifyEvidenceSnapshot())
	if !strings.Contains(notes, "NOT APPLICABLE") || !strings.Contains(notes, "candidate-changed") {
		t.Fatalf("the handoff must mark the stale record:\n%s", notes)
	}
	if !strings.Contains(notes, "history, not current evidence") {
		t.Fatalf("the stale record must not read as current evidence:\n%s", notes)
	}
}

// The production durable journal archives the record as a real EvidenceTool
// summary attributed to the lead, next to the platform evidence window.
func TestPlatformVerifyEvidenceArchivesThroughDurableJournal(t *testing.T) {
	tm, sess, fake, j := pvEvidenceFixture(t)
	repo := initRepoIn(t, t.TempDir())
	sink := &memSink{repo: repo}
	sink.artifactRoot = t.TempDir()
	tm.dir = t.TempDir()
	tm.repo = repo
	tm.sink = sink
	dj := &durableJournal{t: tm}
	tm.launch = &pvEvidenceJournal{LaunchJournal: dj, EvidenceJournal: dj, durable: dj}
	actual := protocol.PlatformTarget{HostOS: "darwin", HostArch: "arm64"}
	fake.requestFn = func(req protocol.PlatformVerifyRequest) protocol.PlatformVerifyStatus {
		return pvTerminal(req, protocol.PlatformVerifyPassed, 1, actual, map[string]string{"cmd1": "pass"})
	}
	if _, err := sess.invoke("cv_platform_verify", pvArgs("arm64", `[["go","test","./..."]]`)); err != nil {
		t.Fatalf("invoke: %v", err)
	}
	var summaries []protocol.JournalSummary
	for _, e := range sink.events {
		var js protocol.JournalSummary
		if err := json.Unmarshal([]byte(e.Text), &js); err != nil || js.Kind != EvidenceTool {
			continue
		}
		summaries = append(summaries, js)
	}
	if len(summaries) != 1 {
		t.Fatalf("exactly one archived tool summary expected, got %d", len(summaries))
	}
	js := summaries[0]
	if js.Member != "lead" || js.Role != "lead" || js.Outcome != pvOutcomePassed {
		t.Fatalf("summary attribution wrong: %+v", js)
	}
	_ = j
}

// The handoff renderer stays silent on an empty window and bounds the
// window it shows.
func TestPlatformVerifyHandoffNotesEmptyAndBounded(t *testing.T) {
	if notes := platformVerifyHandoffNotes(nil); notes != "" {
		t.Fatalf("an empty window renders nothing, got %q", notes)
	}
	var recs []platformVerifyRecord
	for i := 0; i < platformVerifyHandoffKeep+3; i++ {
		recs = append(recs, platformVerifyRecord{Version: 1, Outcome: pvOutcomeUntested, RequestID: "pv-x"})
	}
	notes := platformVerifyHandoffNotes(recs)
	if !strings.Contains(notes, "8 of 11 kept") {
		t.Fatalf("the handoff must name the kept bound:\n%s", notes)
	}
	if strings.Count(notes, "\n- ") != platformVerifyHandoffKeep {
		t.Fatalf("the handoff shows only the most recent window:\n%s", notes)
	}
}

// pvWindow is the in-memory handoff window the reviewer brief renders.
func pvWindow(tm *team) []platformVerifyRecord { return tm.platformVerifyEvidenceSnapshot() }

// The Reviewer handoff re-checks each record against the claim's current
// candidate before rendering: after the Team integrates a new candidate, a
// record the last query still called applicable is history, never a
// current pass for the candidate under review (#828 F4).
func TestPlatformVerifyHandoffRechecksCurrentCandidate(t *testing.T) {
	tm, sess, fake, _ := pvEvidenceFixture(t)
	actual := protocol.PlatformTarget{HostOS: "darwin", HostArch: "arm64"}
	fake.requestFn = func(req protocol.PlatformVerifyRequest) protocol.PlatformVerifyStatus {
		return pvTerminal(req, protocol.PlatformVerifyPassed, 1, actual, map[string]string{"cmd1": "pass"})
	}
	out, err := sess.invoke("cv_platform_verify", pvArgs("arm64", `[["go","test","./..."]]`))
	if err != nil || !strings.Contains(out, "passed") {
		t.Fatalf("invoke: out=%q err=%v", out, err)
	}
	// With the bound candidate still installed, the record stays applicable.
	notes := platformVerifyHandoffNotes(tm.recheckPlatformVerifyEvidence(tm.platformVerifyEvidenceSnapshot()))
	if strings.Contains(notes, "NOT APPLICABLE") || !strings.Contains(notes, "outcome=passed") {
		t.Fatalf("an unchanged candidate must keep the record applicable:\n%s", notes)
	}
	// The Team integrates a new candidate; the old pass is history now.
	tm.progressMu.Lock()
	tm.pvHead = pvOID(99)
	tm.progressMu.Unlock()
	notes = platformVerifyHandoffNotes(tm.recheckPlatformVerifyEvidence(tm.platformVerifyEvidenceSnapshot()))
	if !strings.Contains(notes, "NOT APPLICABLE (candidate-changed)") {
		t.Fatalf("a record the current candidate no longer covers must render as history:\n%s", notes)
	}
	if !strings.Contains(notes, "history, not current evidence") {
		t.Fatalf("the stale record must not read as current evidence:\n%s", notes)
	}
}
