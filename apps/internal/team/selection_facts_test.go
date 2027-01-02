package team

// Issue #1194 Runner-side tests: the actual-attempt credential-selection
// sidecar. The spool-level tests run the real capture entry
// (spoolNativeCapture) against real private CLI state fixtures; the journal
// test runs SpoolSelection → SpoolNative → Record through the production
// durableJournal and the strict content-addressed sink.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/credrecog"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/usage"
)

func requireSelection(t *testing.T, spool string) protocol.CredentialSelection {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(spool, selectionName))
	if err != nil {
		t.Fatalf("selection.json: %v", err)
	}
	var rec protocol.CredentialSelection
	if err := json.Unmarshal(body, &rec); err != nil {
		t.Fatalf("selection.json parse: %v", err)
	}
	if err := rec.Validate(); err != nil {
		t.Fatalf("archived selection record is not valid: %v", err)
	}
	return rec
}

func piSessionState(t *testing.T, messages ...string) string {
	t.Helper()
	state := t.TempDir()
	var lines []string
	lines = append(lines, `{"type":"session","version":3,"id":"sess-sel","timestamp":"2026-12-22T00:00:00.000Z","cwd":"/work"}`)
	lines = append(lines, messages...)
	body := ""
	for _, l := range append([]string{lines[0]}, lines[1:]...) {
		body += l + "\n"
	}
	nativeWriteFile(t, state, "sessions/slug/2026-12-22_sess.jsonl", []byte(body))
	return state
}

func selPlan(state string, attempt int, sel launchSelection) nativeCapturePlan {
	p := planNativeCapture([]string{"pi", "-p"}, state)
	p.Launch = LaunchIdent{Session: "sess", Member: "api", Deleg: 1, Launch: 3, Attempt: attempt, Inst: "run-a"}
	p.Attempt = attempt
	sel.Ident = p.Launch
	// The journal binds recognition before exec (BindLaunchCredential); the
	// spool tests carry the same pre-bound conclusion against the same
	// state fixture.
	sel.Recognized = credrecog.RecognizeIn([]string{"pi", "-p"}, state)
	sel.Ref = sel.Recognized.Ref(nil)
	p.Sel = &sel
	return p
}

// The spool tests' fixed switch for attempt-2 records.
var selSwitch = launchSwitch{PreviousProvider: "openai", PreviousModel: "gpt-5", SwitchReason: "rate_limit: 429: too many requests"}

func TestSelectionSidecarInitialConfirmedAnchoredKeys(t *testing.T) {
	state := piSessionState(t,
		// Before this launch started: a reused session's earlier request —
		// real evidence, but never claimed by this launch.
		`{"type":"message","id":"m1","parentId":"m0","timestamp":"2026-12-22T00:00:02.000Z","message":{"role":"assistant","content":[{"type":"text","text":"earlier turn"}],"api":"openai-completions","provider":"zai","model":"glm-test","usage":{"input":9,"output":1},"stopReason":"stop","responseId":"resp_old","timestamp":1797811202000}}`,
		// This launch's request with real usage.
		`{"type":"message","id":"m2","parentId":"m1","timestamp":"2026-12-22T00:00:05.000Z","message":{"role":"assistant","content":[{"type":"text","text":"working"}],"api":"openai-completions","provider":"zai","model":"glm-test","usage":{"input":12,"output":3},"stopReason":"stop","responseId":"resp_new","timestamp":1797811205000}}`,
	)
	start := time.Date(2026, 12, 22, 0, 0, 4, 0, time.UTC)
	spool := t.TempDir()
	sel := launchSelection{Position: 0, StartedAt: start}
	if _, err := spoolNativeCapture(spool, selPlan(state, 1, sel), nil); err != nil {
		t.Fatal(err)
	}
	rec := requireSelection(t, spool)
	if rec.Source != protocol.CredentialSourceTeam || rec.Kind != protocol.CredentialSelectionInitial {
		t.Fatalf("source/kind = %s/%s", rec.Source, rec.Kind)
	}
	if rec.Launch.Session != "sess" || rec.Launch.Member != "api" || rec.Launch.Launch != 3 || rec.Launch.Attempt != 1 {
		t.Fatalf("launch identity = %+v", rec.Launch)
	}
	if rec.CandidatePosition != 0 || len(rec.Skipped) != 0 {
		t.Fatalf("position/skips = %d %+v", rec.CandidatePosition, rec.Skipped)
	}
	if rec.Outcome != protocol.CredentialOutcomeConfirmed {
		t.Fatalf("outcome = %s", rec.Outcome)
	}
	if rec.Requests == nil || *rec.Requests != 2 || rec.Reported != 2 || rec.Missing != 0 {
		t.Fatalf("launch totals = %+v", rec)
	}
	if rec.OccurredAt == "" {
		t.Fatalf("occurred_at is absent")
	}
	if ts, err := time.Parse(time.RFC3339, rec.OccurredAt); err != nil || !ts.Equal(start) {
		t.Fatalf("occurred_at = %v", rec.OccurredAt)
	}
	// Only the request this launch provably made is cited: the reused
	// session's earlier request stays out.
	facts, _, _ := requireFact(t, spool)
	want := ""
	for _, f := range facts {
		if f.RequestID == "resp_new" {
			want = f.Key()
		}
	}
	if want == "" || len(rec.RequestKeys) != 1 || rec.RequestKeys[0] != want {
		t.Fatalf("request keys = %v, want [%s]", rec.RequestKeys, want)
	}
}

func TestSelectionSidecarKinds(t *testing.T) {
	state := piSessionState(t)
	start := time.Now()
	spool := t.TempDir()
	// Cooldown skip: the round's first actual attempt ran the backup after
	// the primary was provably cooled down.
	sel := launchSelection{Position: 1, StartedAt: start,
		Skipped: []protocol.CredentialSkip{{Position: 0, Reason: "rate_limit: 429: rate limited"}}}
	if _, err := spoolNativeCapture(spool, selPlan(state, 1, sel), nil); err != nil {
		t.Fatal(err)
	}
	rec := requireSelection(t, spool)
	if rec.Kind != protocol.CredentialSelectionCooldownSkip || rec.CandidatePosition != 1 ||
		len(rec.Skipped) != 1 || rec.Skipped[0].Position != 0 || rec.Skipped[0].Reason == "" {
		t.Fatalf("cooldown-skip record = %+v", rec)
	}

	// Failure switch: attempt 2 follows the failed primary and cites it.
	spool2 := t.TempDir()
	sel2 := launchSelection{Position: 1, StartedAt: start}
	plan := selPlan(state, 2, sel2)
	plan.PreviousProvider, plan.PreviousModel, plan.SwitchReason = selSwitch.PreviousProvider, selSwitch.PreviousModel, selSwitch.SwitchReason
	if _, err := spoolNativeCapture(spool2, plan, nil); err != nil {
		t.Fatal(err)
	}
	rec2 := requireSelection(t, spool2)
	if rec2.Kind != protocol.CredentialSelectionFailureSwitch || rec2.PreviousProvider != "openai" ||
		rec2.PreviousModel != "gpt-5" || rec2.SwitchReason == "" {
		t.Fatalf("failure-switch record = %+v", rec2)
	}
	// A failure switch that also passed cooled candidates cites them.
	if len(rec2.Skipped) != 0 {
		t.Fatalf("unexpected skips on plain switch = %+v", rec2.Skipped)
	}
}

func TestSelectionSidecarNoResponseAndFailureOutcomes(t *testing.T) {
	// No request evidence at all: a launch that never got a response is
	// unknown — labelled, with no request count at all (absence is not a
	// proven zero), never filled.
	spool := t.TempDir()
	sel := launchSelection{Position: 0, StartedAt: time.Now()}
	if _, err := spoolNativeCapture(spool, selPlan(piSessionState(t), 1, sel), nil); err != nil {
		t.Fatal(err)
	}
	rec := requireSelection(t, spool)
	if rec.Outcome != protocol.CredentialOutcomeUnknown || rec.Requests != nil ||
		rec.Reported != 0 || rec.TrueZero != 0 || rec.Missing != 0 {
		t.Fatalf("no-response record = %+v", rec)
	}
	if len(rec.RequestKeys) != 0 {
		t.Fatalf("unknown launch cited request keys = %v", rec.RequestKeys)
	}

	// A request that ran and failed without reporting usage: failed, not
	// unreported — its key is still proven and still cited.
	state := piSessionState(t,
		`{"type":"message","id":"m2","parentId":"m1","timestamp":"2026-12-22T00:00:05.000Z","message":{"role":"assistant","content":[{"type":"text","text":""}],"provider":"zai","model":"glm-test","stopReason":"error","errorMessage":"429: rate limited","usage":{"input":0,"output":0},"timestamp":1797811205000}}`,
	)
	spool2 := t.TempDir()
	if _, err := spoolNativeCapture(spool2, selPlan(state, 1, sel), nil); err != nil {
		t.Fatal(err)
	}
	rec2 := requireSelection(t, spool2)
	if rec2.Outcome != protocol.CredentialOutcomeFailed {
		t.Fatalf("failed-request outcome = %s", rec2.Outcome)
	}
	if rec2.TrueZero != 1 {
		t.Fatalf("the failed request's explicit zero usage keeps its reported values: %+v", rec2)
	}

	// Requests that ran without any usage record at all: unreported.
	state2 := piSessionState(t,
		`{"type":"message","id":"m2","parentId":"m1","timestamp":"2026-12-22T00:00:05.000Z","message":{"role":"assistant","content":[{"type":"text","text":"partial"}],"provider":"zai","model":"glm-test","stopReason":"stop","responseId":"resp_u","timestamp":1797811205000}}`,
	)
	spool3 := t.TempDir()
	if _, err := spoolNativeCapture(spool3, selPlan(state2, 1, sel), nil); err != nil {
		t.Fatal(err)
	}
	rec3 := requireSelection(t, spool3)
	if rec3.Outcome != protocol.CredentialOutcomeUnreported || rec3.Reported != 0 || rec3.Missing != 1 {
		t.Fatalf("unreported record = %+v", rec3)
	}
}

func TestSelectionForCandidatePositions(t *testing.T) {
	primary := []string{"pi", "-p", "--model", "primary"}
	backup := []string{"pi", "-p", "--model", "backup"}
	tertiary := []string{"pi", "-p", "--model", "tertiary"}
	// The configured order the team holds at launch.
	posOf := map[string]int{modelKey(primary): 0, modelKey(backup): 1, modelKey(tertiary): 2}
	start := time.Now()
	// The primary and the backup are both under cooldown; the round enters
	// at the tertiary.
	cooled := []protocol.CredentialSkip{
		{Position: 0, Reason: "rate_limit: 429"},
		{Position: 1, Reason: "quota: billing cooldown"},
		// A candidate that cooled AFTER this round's position (not possible
		// for a single round, but the filter must never cite it) — a higher
		// configured position is not a skip this attempt passed.
		{Position: 3, Reason: "later position"},
	}
	sel := selectionForCandidate(tertiary, posOf, cooled, start, "")
	if sel.Position != 2 || len(sel.Skipped) != 2 || sel.Skipped[0].Position != 0 || sel.Skipped[1].Position != 1 {
		t.Fatalf("selection = %+v", sel)
	}
	// A plain first attempt in configured order: initial, nothing skipped.
	if sel2 := selectionForCandidate(primary, posOf, nil, start, ""); sel2.Position != 0 || len(sel2.Skipped) != 0 {
		t.Fatalf("initial selection = %+v", sel2)
	}
	// Old team vs new team: the same "attempt 1" under two different held
	// configurations resolves to different configured positions, so a
	// stale-configured Worker's attempt 1 can never masquerade as the
	// current primary.
	oldOrder := map[string]int{modelKey(primary): 0, modelKey(backup): 1}
	newOrder := map[string]int{modelKey(backup): 0, modelKey(primary): 1}
	if selectionForCandidate(primary, oldOrder, nil, start, "").Position != 0 {
		t.Fatal("old order: primary is position 0")
	}
	if selectionForCandidate(primary, newOrder, nil, start, "").Position != 1 {
		t.Fatal("new order: primary is position 1")
	}
}

func TestAnchoredRequestKeysOriginsAndUnprovable(t *testing.T) {
	start := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	sel := launchSelection{StartedAt: start}
	sess := "pi\x1fsess\x1f"
	facts := []usage.Fact{
		// stdout stream and terminal facts are this launch's own bytes.
		{CLI: "pi", NativeSessionID: "sess", RequestID: "s1", Origin: usage.OriginStream, Index: 1},
		{CLI: "pi", NativeSessionID: "sess", Origin: usage.OriginTerminal, Index: 2, OccurredAt: "2025-01-01T00:00:00Z"},
		// A native fact inside the launch's wall time is anchored.
		{CLI: "pi", NativeSessionID: "sess", RequestID: "n1", Origin: usage.OriginNative, OccurredAt: "2026-12-22T00:00:03Z"},
		// A native fact before the launch started is a reused session's
		// history: never claimed.
		{CLI: "pi", NativeSessionID: "sess", RequestID: "n0", Origin: usage.OriginNative, OccurredAt: "2025-01-01T00:00:00Z"},
		// A native fact without a recorded time is unprovable: omitted.
		{CLI: "pi", NativeSessionID: "sess", RequestID: "n2", Origin: usage.OriginNative},
		// A fact without any key material is omitted: absent is not proof.
		{Origin: usage.OriginStream},
	}
	keys := anchoredRequestKeys(sel, facts)
	if len(keys) != 3 {
		t.Fatalf("keys = %v", keys)
	}
	if keys[0] != sess+"req:s1" || keys[1] != sess+"idx:2:2" || keys[2] != sess+"req:n1" {
		t.Fatalf("keys = %v", keys)
	}
	// No start time: only the launch's own bytes stay provable.
	if keys := anchoredRequestKeys(launchSelection{}, facts); len(keys) != 2 {
		t.Fatalf("keys without start = %v", keys)
	}
}

func TestSelectionJournalSidecarRidesHandoff(t *testing.T) {
	tm, base, _ := journalTeam(t)
	tm.credKey = protocol.DeriveCredentialIDKey([]byte("server-master-secret-0123456789abcdef"))
	j := &durableJournal{t: tm, inst: "run-a"}

	// A codex launch state: the recognized credential is the auth.json API
	// key, post-provisioning.
	state := t.TempDir()
	rel := filepath.Join(state, "sessions", "2026", "rollout-sel.jsonl")
	if err := os.MkdirAll(filepath.Dir(rel), 0o700); err != nil {
		t.Fatal(err)
	}
	body := `{"timestamp":"2026-12-22T00:00:00Z","type":"session_meta","payload":{"session_id":"s-sel","model_provider":"openai"}}` + "\n"
	if err := os.WriteFile(rel, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "auth.json"), []byte(`{"OPENAI_API_KEY":"sk-launch-key-fixture"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	id := LaunchIdent{Session: "sess", Member: "api", Deleg: 1, Launch: 1, Attempt: 1, Inst: "run-a"}
	sel := launchSelection{Position: 1, StartedAt: time.Now().Add(-time.Minute),
		Skipped: []protocol.CredentialSkip{{Position: 0, Reason: "rate_limit: 429: rate limited"}}}
	if err := j.SpoolSelection(id, sel, launchSwitch{}); err != nil {
		t.Fatal(err)
	}
	// The pre-exec durable binding: before the CLI ever starts, the spool
	// already holds the proven configured facts with the credential and
	// the outcome unknown — a crash mid-launch leaves this record for
	// recovery, never a fabricated credential or count.
	pre, err := os.ReadFile(filepath.Join(j.spoolDir(id), selectionName))
	if err != nil {
		t.Fatalf("pre-exec selection.json: %v", err)
	}
	var preRec protocol.CredentialSelection
	if err := json.Unmarshal(pre, &preRec); err != nil {
		t.Fatalf("pre-exec selection parse: %v", err)
	}
	if err := preRec.Validate(); err != nil {
		t.Fatalf("pre-exec selection record is not valid: %v", err)
	}
	if preRec.Kind != protocol.CredentialSelectionCooldownSkip || preRec.CandidatePosition != 1 ||
		len(preRec.Skipped) != 1 || preRec.Outcome != protocol.CredentialOutcomeUnknown ||
		preRec.Requests != nil || preRec.Credential.State != protocol.CredentialStateUnknown {
		t.Fatalf("pre-exec selection record = %+v", preRec)
	}
	// The credential binding (#1194): immediately before exec, against the
	// launch's own post-provisioning state and the effective argv. The
	// proven configured facts stay untouched; the credential becomes
	// durable before the CLI ever starts.
	if err := j.BindLaunchCredential(id, []string{"codex", "exec", "-m", "gpt-5"}, state); err != nil {
		t.Fatal(err)
	}
	bound := requireSelection(t, j.spoolDir(id))
	if bound.Kind != protocol.CredentialSelectionCooldownSkip || bound.CandidatePosition != 1 ||
		len(bound.Skipped) != 1 || bound.Outcome != protocol.CredentialOutcomeUnknown ||
		bound.Requests != nil || bound.Credential.State != protocol.CredentialStateIdentified {
		t.Fatalf("pre-exec bound selection record = %+v", bound)
	}
	// The credential the launch owns is now fixed. A writer that changes
	// the private state after the binding — the CLI's own auth refresh or
	// any other writer — never reassigns this record: harvest keeps the
	// bound credential, it never re-recognizes.
	if err := os.WriteFile(filepath.Join(state, "auth.json"), []byte(`{"OPENAI_API_KEY":"sk-rotated-midrun-fixture"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := j.SpoolNative(id, []string{"codex", "exec", "-m", "gpt-5"}, state, nil); err != nil {
		t.Fatal(err)
	}
	// The record is written beside usage.json and validated before the
	// handoff; keep its digest to match the archived Files entry.
	selBody, err := os.ReadFile(filepath.Join(j.spoolDir(id), selectionName))
	if err != nil {
		t.Fatalf("selection.json: %v", err)
	}
	var rec protocol.CredentialSelection
	if err := json.Unmarshal(selBody, &rec); err != nil {
		t.Fatalf("selection parse: %v", err)
	}
	if err := rec.Validate(); err != nil {
		t.Fatalf("selection record is not valid: %v", err)
	}
	wantDigest := sha256.Sum256(selBody)
	now := time.Now()
	j.Record(LaunchRecord{
		Ident: id, Role: "worker", CLI: "codex", Model: "openai/gpt-5",
		Input: "prompt", FinalText: "final", Outcome: LaunchOK,
		StartedAt: now, EndedAt: now,
	})

	// The spool is removed on a confirmed archive; the summary's Files
	// entry citing the selection original with its exact digest is the
	// handoff evidence.
	found := false
	base.mu.Lock()
	events := append([]protocol.Event(nil), base.events...)
	base.mu.Unlock()
	for _, e := range events {
		if e.Kind != protocol.JournalKind {
			continue
		}
		var js protocol.JournalSummary
		if json.Unmarshal([]byte(e.Text), &js) != nil || js.Launch != 1 {
			continue
		}
		for _, en := range js.Files {
			if en.Rel == selectionName && en.Digest == hex.EncodeToString(wantDigest[:]) {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("journal summary does not cite %s with the handoff digest", selectionName)
	}
	if _, err := os.Stat(filepath.Join(j.spoolDir(id), selectionName)); !os.IsNotExist(err) {
		t.Fatalf("confirmed archive left the spool behind: %v", err)
	}
	if rec.Kind != protocol.CredentialSelectionCooldownSkip || rec.CandidatePosition != 1 {
		t.Fatalf("journal record = %+v", rec)
	}
	if rec.RecordKey != "sess" || rec.RecordChannel != protocol.CredentialSourceTeam {
		t.Fatalf("record locator = %+v", rec)
	}
	if rec.Credential.State != protocol.CredentialStateIdentified || rec.Credential.Subject != protocol.CredentialSubjectAPIKey {
		t.Fatalf("credential = %+v", rec.Credential)
	}
	credID := rec.Credential.ID
	if len(credID) != len(protocol.CredentialIDPrefix)+1+64 || credID[:len(protocol.CredentialIDPrefix)] != protocol.CredentialIDPrefix || credID[len(protocol.CredentialIDPrefix)] != '-' {
		t.Fatalf("credential ID shape = %q", rec.Credential.ID)
	}
	// The archived credential is the one bound before exec, not the state
	// the writer rotated after it.
	if bound.Credential.ID != credID {
		t.Fatalf("harvest reassigned the credential: bound %q, archived %q", bound.Credential.ID, credID)
	}
	if rec.CLI != "codex" || rec.Model != "gpt-5" {
		t.Fatalf("labels = %s/%s", rec.CLI, rec.Model)
	}
}

func TestSelectionRecoveryNeverFabricates(t *testing.T) {
	// A recovery rescan builds its plan without a selection: the spool gets
	// usage.json but never a selection record.
	state := piSessionState(t,
		`{"type":"message","id":"m2","parentId":"m1","timestamp":"2026-12-22T00:00:02.000Z","message":{"role":"assistant","content":[{"type":"text","text":"x"}],"provider":"zai","model":"glm-test","usage":{"input":1,"output":1},"stopReason":"stop","responseId":"resp_r","timestamp":1797811202000}}`,
	)
	spool := t.TempDir()
	plan := planNativeCapture([]string{"pi", "-p"}, state)
	plan.Launch = LaunchIdent{Session: "sess", Member: "api", Launch: 9, Attempt: 1, Inst: "run-b"}
	if _, err := spoolNativeCapture(spool, plan, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(spool, selectionName)); !os.IsNotExist(err) {
		t.Fatalf("recovery fabricated a selection record: %v", err)
	}
	if _, err := os.Stat(filepath.Join(spool, usageName)); err != nil {
		t.Fatalf("recovery lost usage facts: %v", err)
	}
}

func TestSelectionLaunchEntryStartupFailure(t *testing.T) {
	// The actual launch entry (startLaunch → exec → harvest → finish) with
	// a deterministic local CLI fixture: the CLI exits non-zero before any
	// session, response or usage exists. The proven configured facts bind
	// durably before exec, and the launch's own lifecycle classifies the
	// selection failed — with no request count invented — in the archived
	// record.
	tm, _, _, _ := productionClaimTeam(t)
	j := &durableJournal{t: tm, inst: "run-a"}
	tm.launch = j
	m := tm.members["api"]

	fixture := filepath.Join(t.TempDir(), "pi")
	// Deterministic local CLI fixture: a real process that exits non-zero
	// before any request, response or usage exists; its private state is
	// pre-seeded with the session header a real CLI writes at startup.
	if err := os.WriteFile(fixture, []byte("#!/bin/sh\necho 'model startup failed: no route to provider' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	state := piSessionState(t)

	sel := launchSelection{Position: 1, StartedAt: time.Now(),
		Skipped: []protocol.CredentialSkip{{Position: 0, Reason: "rate_limit: 429: rate limited"}}}
	span := tm.startLaunch(m, []string{fixture, "-p", "--model", "backup"}, 1, "in", state, launchSwitch{}, sel)
	if span == nil {
		t.Fatal("startLaunch returned no span")
	}
	// Before exec: the spool already holds the durable pre-exec selection.
	pre := requireSelection(t, j.spoolDir(span.ident))
	if pre.Kind != protocol.CredentialSelectionCooldownSkip || pre.CandidatePosition != 1 ||
		len(pre.Skipped) != 1 || pre.Outcome != protocol.CredentialOutcomeUnknown ||
		pre.Requests != nil || pre.Credential.State != protocol.CredentialStateUnknown ||
		pre.Launch.Launch != span.ident.Launch {
		t.Fatalf("pre-exec selection = %+v", pre)
	}

	// A real, failing CLI process: the launch's own bytes, nothing else.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, fixture)
	cmd.Stdout = &span.capture.out
	cmd.Stderr = &span.capture.err
	execErr := cmd.Run()
	if execErr == nil {
		t.Fatal("the fixture CLI must fail")
	}
	if !tm.harvestLaunch(span, state) {
		t.Fatal("a captured source must let cleanup proceed")
	}
	// At harvest the request evidence is still absent: outcome unknown.
	harvested := requireSelection(t, j.spoolDir(span.ident))
	if harvested.Outcome != protocol.CredentialOutcomeUnknown || harvested.Requests != nil {
		t.Fatalf("harvest-time selection = %+v", harvested)
	}
	preDigest := spoolDigest(t, j.spoolDir(span.ident), selectionName)
	tm.finishLaunch(span, LaunchError, protocol.DiagnosticTail(oneLine(execErr.Error())), "", false)

	// The record binds the launch lifecycle and archives under its
	// standing identity; the spool itself is gone on a confirmed handoff.
	found := false
	sink := tm.sink.(*memSink)
	sink.mu.Lock()
	events := append([]protocol.Event(nil), sink.events...)
	sink.mu.Unlock()
	for _, e := range events {
		if e.Kind != protocol.JournalKind {
			continue
		}
		var js protocol.JournalSummary
		if json.Unmarshal([]byte(e.Text), &js) != nil || js.Attempt != 1 || js.Outcome != LaunchError {
			continue
		}
		for _, en := range js.Files {
			if en.Rel != selectionName || en.Digest == preDigest {
				continue
			}
			body, man := readPublishedOriginal(t, sink.artifactRoot, en.Digest)
			_ = man
			var rec protocol.CredentialSelection
			if err := json.Unmarshal(body, &rec); err != nil {
				t.Fatalf("archived selection parse: %v", err)
			}
			if err := rec.Validate(); err != nil {
				t.Fatalf("archived selection is not valid: %v", err)
			}
			if rec.Outcome != protocol.CredentialOutcomeFailed || rec.Requests != nil ||
				rec.CandidatePosition != 1 || len(rec.Skipped) != 1 ||
				rec.Credential.State == protocol.CredentialStateIdentified {
				t.Fatalf("archived selection = %+v", rec)
			}
			found = true
		}
	}
	if !found {
		t.Fatal("the archived record did not bind the launch failure")
	}
	if _, err := os.Stat(filepath.Join(j.spoolDir(span.ident), selectionName)); !os.IsNotExist(err) {
		t.Fatalf("confirmed archive left the spool behind: %v", err)
	}
}

func spoolDigest(t *testing.T, dir, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatalf("%s: %v", rel, err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestSelectionRecoveryPreservesPreExecRecord(t *testing.T) {
	// A crash before exec leaves the durable pre-exec selection in the
	// spool; the recovery rescan salvages the native source but never
	// rewrites the proven configured facts — the credential stays unknown,
	// no count is invented, the outcome stays honestly unobserved.
	tm, _, _, _ := productionClaimTeam(t)
	j := &durableJournal{t: tm, inst: "run-b"}
	id := LaunchIdent{Session: "sess", Member: "api", Deleg: 1, Launch: 9, Attempt: 1, Inst: "run-b"}
	sel := launchSelection{Position: 2, StartedAt: time.Now(),
		Skipped: []protocol.CredentialSkip{{Position: 0, Reason: "rate_limit: 429"}, {Position: 1, Reason: "quota: billing cooldown"}}}
	if err := j.SpoolSelection(id, sel, launchSwitch{}); err != nil {
		t.Fatal(err)
	}
	spool := j.spoolDir(id)
	pre, err := os.ReadFile(filepath.Join(spool, selectionName))
	if err != nil {
		t.Fatal(err)
	}
	// The durable source association a pre-exec SpoolSource leaves behind.
	state := piSessionState(t)
	if err := j.SpoolSource(id, []string{"pi", "-p"}, state); err != nil {
		t.Fatal(err)
	}
	var meta protocol.JournalSummary
	body, err := os.ReadFile(filepath.Join(spool, protocol.JournalMetaName))
	if err != nil || json.Unmarshal(body, &meta) != nil {
		t.Fatalf("partial meta: %v", err)
	}
	if _, retry := harvestNativeSource(spool, meta); retry {
		t.Fatal("a clean source must not stay retryable")
	}
	after, err := os.ReadFile(filepath.Join(spool, selectionName))
	if err != nil {
		t.Fatalf("recovery lost the pre-exec selection record: %v", err)
	}
	if !bytes.Equal(pre, after) {
		t.Fatal("recovery rewrote the pre-exec selection record")
	}
	rec := requireSelection(t, spool)
	if rec.Kind != protocol.CredentialSelectionCooldownSkip || rec.CandidatePosition != 2 ||
		len(rec.Skipped) != 2 || rec.Outcome != protocol.CredentialOutcomeUnknown ||
		rec.Requests != nil || rec.Credential.State != protocol.CredentialStateUnknown {
		t.Fatalf("preserved selection = %+v", rec)
	}
}

func TestSelectionBoundCredentialSurvivesMidRunRotation(t *testing.T) {
	// The launch's credential is bound durably immediately before exec,
	// against the state that actual provisioning prepared (real
	// privateCLI + real environment precedence, no ambient fallback, no
	// external provider). The fixture CLI then runs for real: it writes a
	// genuine pi session with request usage and rotates the private
	// credential the way a CLI auth refresh — or any other writer — would,
	// after the binding. The archived selection keeps the bound credential
	// with its own request evidence; a later launch provisions a fresh
	// state and binds the newly provisioned credential's ID.
	tm, _, _, _ := productionClaimTeam(t)
	tm.credKey = protocol.DeriveCredentialIDKey([]byte("server-master-secret-0123456789abcdef"))
	j := &durableJournal{t: tm, inst: "run-a"}
	tm.launch = j
	m := tm.members["api"]

	// Actual prepare/provision with real environment precedence: the host
	// identity source is empty (no ambient configuration to fall back to)
	// and the documented provider env key is the only credential — exactly
	// what provisionPiEnvLogin maps into the fresh private state at
	// privateCLI's shared boundary.
	host := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", host)
	const launchKey = "sk-ant-bound-launch-0000000000000000000001"
	t.Setenv("ANTHROPIC_API_KEY", launchKey)

	argv := []string{"pi", "-p", "--provider", "anthropic", "--model", "anthropic/claude-sonnet-4"}
	_, state, _, err := privateCLI(tm.dir, argv)
	if err != nil || state == "" {
		t.Fatalf("privateCLI: %q %v", state, err)
	}
	// Provisioning really happened: the env login landed in the fresh
	// state's own auth.json, and the empty host source contributed nothing.
	prov, err := os.ReadFile(filepath.Join(state, "auth.json"))
	if err != nil || !bytes.Contains(prov, []byte(launchKey)) {
		t.Fatalf("provisioned auth.json did not map the launch env login: %q %v", prov, err)
	}
	if entries, _ := os.ReadDir(host); len(entries) != 0 {
		t.Fatalf("the empty host identity source must contribute nothing: %v", entries)
	}

	// The real local CLI fixture: writes one pi session with real usage,
	// then rotates the private credential — after the binding below.
	fixture := filepath.Join(t.TempDir(), "pi")
	script := `#!/bin/sh
set -eu
state="$1"
sess_dir="$state/sessions/slug"
mkdir -p "$sess_dir"
now_iso="$(date -u +%Y-%m-%dT%H:%M:%S.000Z)"
now_ms="$(date +%s)000"
sess="$sess_dir/$(date -u +%Y-%m-%d)_rot.jsonl"
printf '{"type":"session","version":3,"id":"sess-rot","timestamp":"%s","cwd":"/work"}\n' "$now_iso" > "$sess"
printf '{"type":"message","id":"m1","parentId":null,"timestamp":"%s","message":{"role":"assistant","content":[{"type":"text","text":"done"}],"api":"openai-completions","provider":"anthropic","model":"claude-fixture","usage":{"input":3,"output":2},"stopReason":"stop","responseId":"resp_rot","timestamp":%s}}\n' "$now_iso" "$now_ms" >> "$sess"
printf '{"anthropic":{"type":"api_key","key":"sk-ant-rotated-midrun-0000000000000000002"}}\n' > "$state/auth.json"
echo done
`
	if err := os.WriteFile(fixture, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	span := tm.startLaunch(m, append([]string{fixture}, append(argv[1:], state)...), 1, "in", state, launchSwitch{}, launchSelection{Position: 0, StartedAt: time.Now().Add(-time.Minute)})
	if span == nil {
		t.Fatal("startLaunch returned no span")
	}
	// Before the binding: the proven configured facts with the credential
	// unknown — nothing about provisioning was provable at SpoolSelection.
	pre := requireSelection(t, j.spoolDir(span.ident))
	if pre.Credential.State != protocol.CredentialStateUnknown || pre.Requests != nil {
		t.Fatalf("pre-bind selection = %+v", pre)
	}

	// Bind immediately before exec, against the provisioned state and the
	// effective argv — the moment the identity is provable.
	tm.bindLaunchCredential(span, span.argv, state)
	bound := requireSelection(t, j.spoolDir(span.ident))
	if bound.Credential.State != protocol.CredentialStateIdentified ||
		bound.Credential.Subject != protocol.CredentialSubjectAPIKey ||
		bound.CLI != "pi" || bound.Outcome != protocol.CredentialOutcomeUnknown ||
		bound.Requests != nil {
		t.Fatalf("bound selection = %+v", bound)
	}
	boundID := bound.Credential.ID
	if boundID == "" {
		t.Fatal("the bound credential carries no redacted ID")
	}

	// The fixture runs for real: usage lands, the credential rotates.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, fixture, state)
	cmd.Stdout = &span.capture.out
	cmd.Stderr = &span.capture.err
	if err := cmd.Run(); err != nil {
		t.Fatalf("fixture CLI: %v", err)
	}
	rot, err := os.ReadFile(filepath.Join(state, "auth.json"))
	if err != nil || !bytes.Contains(rot, []byte("sk-ant-rotated-midrun")) {
		t.Fatalf("fixture did not rotate the credential: %q %v", rot, err)
	}

	if !tm.harvestLaunch(span, state) {
		t.Fatal("a captured source must let cleanup proceed")
	}
	harvested := requireSelection(t, j.spoolDir(span.ident))
	if harvested.Credential.ID != boundID || harvested.Credential.State != protocol.CredentialStateIdentified {
		t.Fatalf("harvest reassigned the credential: %+v (bound %q)", harvested.Credential, boundID)
	}
	if harvested.Outcome != protocol.CredentialOutcomeConfirmed || harvested.Requests == nil ||
		*harvested.Requests != 1 || len(harvested.RequestKeys) != 1 {
		t.Fatalf("harvested selection = %+v", harvested)
	}
	preDigest := spoolDigest(t, j.spoolDir(span.ident), selectionName)
	tm.finishLaunch(span, LaunchOK, "", "done", false)

	// The archived record keeps the bound credential with the prior
	// request; the rotated key's identity appears nowhere.
	sink := tm.sink.(*memSink)
	archived := false
	sink.mu.Lock()
	events := append([]protocol.Event(nil), sink.events...)
	sink.mu.Unlock()
	for _, e := range events {
		if e.Kind != protocol.JournalKind {
			continue
		}
		var js protocol.JournalSummary
		if json.Unmarshal([]byte(e.Text), &js) != nil || js.Launch != span.ident.Launch {
			continue
		}
		for _, en := range js.Files {
			if en.Rel != selectionName {
				continue
			}
			// An ok launch rewrites nothing after harvest: the archived
			// record is exactly the harvested bound record.
			if en.Digest != preDigest {
				t.Fatalf("archived selection digest %s differs from the harvested record %s", en.Digest, preDigest)
			}
			body, _ := readPublishedOriginal(t, sink.artifactRoot, en.Digest)
			var rec protocol.CredentialSelection
			if err := json.Unmarshal(body, &rec); err != nil || rec.Validate() != nil {
				t.Fatalf("archived selection parse: %q %v", body, err)
			}
			if rec.Credential.ID != boundID || rec.Outcome != protocol.CredentialOutcomeConfirmed ||
				rec.Requests == nil || *rec.Requests != 1 {
				t.Fatalf("archived selection = %+v (bound %q)", rec, boundID)
			}
			// The mid-run rotated credential is a different identity: derive
			// its redacted ref from a state that holds only it, and never
			// accept it as this launch's bound ID.
			rotState := t.TempDir()
			if err := os.WriteFile(filepath.Join(rotState, "auth.json"), []byte(`{"anthropic":{"type":"api_key","key":"sk-ant-rotated-midrun-0000000000000000002"}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			rotRef := credrecog.RecognizeIn([]string{"pi", "-p", "--provider", "anthropic"}, rotState).Ref(tm.credKey)
			if rotRef.ID != "" && rotRef.ID == rec.Credential.ID {
				t.Fatal("the archived record names the mid-run rotated credential")
			}
			archived = true
		}
	}
	if !archived {
		for _, e := range events {
			if e.Kind == protocol.JournalKind {
				t.Logf("journal event: %s", e.Text)
			}
		}
		t.Fatal("the selection was not archived with the launch")
	}

	// A later launch: the environment itself rotates, privateCLI provisions
	// a fresh state generation from it, and the binding names the newly
	// provisioned credential — never the previous launch's ID.
	const nextKey = "sk-ant-next-launch-0000000000000000000003"
	t.Setenv("ANTHROPIC_API_KEY", nextKey)
	_, state2, _, err := privateCLI(tm.dir, argv)
	if err != nil || state2 == "" {
		t.Fatalf("privateCLI (next): %q %v", state2, err)
	}
	span2 := tm.startLaunch(m, append([]string{fixture}, append(argv[1:], state2)...), 1, "in", state2, launchSwitch{}, launchSelection{Position: 0, StartedAt: time.Now()})
	tm.bindLaunchCredential(span2, span2.argv, state2)
	bound2 := requireSelection(t, j.spoolDir(span2.ident))
	if bound2.Credential.State != protocol.CredentialStateIdentified || bound2.Credential.ID == "" {
		t.Fatalf("next launch binding = %+v", bound2.Credential)
	}
	if bound2.Credential.ID == boundID {
		t.Fatal("a newly provisioned state must not reuse the previous launch's credential ID")
	}
}

// The round loop's call marker (#1197 grouping evidence): the marker the
// loop hands selectionForCandidate travels into the spooled wire record —
// every fallback attempt of one model call carries the same non-sensitive
// label, and an unmarked selection stays honest (no call_id).
func TestSelectionRecordCarriesCallMarker(t *testing.T) {
	sel := selectionForCandidate([]string{"cli", "--model", "m"}, map[string]int{"m": 0}, nil, time.Now(), "42")
	sel.Ref = protocol.CredentialRef{State: protocol.CredentialStateIdentified, Subject: protocol.CredentialSubjectAPIKey, ID: "cvv1-test"}
	rec := selectionRecord(sel, 1, launchSwitch{}, usageCounts{}, nil)
	if rec.CallID != "42" {
		t.Fatalf("call marker lost: %+v", rec)
	}
	if err := rec.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
	unmarked := selectionRecord(launchSelection{Ref: sel.Ref}, 1, launchSwitch{}, usageCounts{}, nil)
	if unmarked.CallID != "" {
		t.Fatalf("unmarked record invented a call id: %+v", unmarked)
	}
}
