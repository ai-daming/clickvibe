package team

// Issue #1194 wave 2, Runner side: the actual-attempt credential-selection
// sidecar. One record per actual CLI launch, archived as the named journal
// original protocol.CredentialSelectionName ("selection.json") beside
// usage.json and cited by the same JournalSummary Files entry — nothing
// selection-shaped is inlined into the public summary.
//
// The record answers, for the launch that actually happened: which
// configured candidate ran (its position in the pre-cooldown configured
// order the team held at launch), why it was chosen (initial / cooldown
// skip / failure switch, each meaning one verified cause), which credential
// was actually in effect after provisioning (recognized from the launch's
// own private CLI state by the shared #1193 recognition), and how the
// launch's request evidence classifies (independent of the native usage
// rows). A 429 stays a bounded rate-limit cause, never a quota verdict.
// Missing evidence stays labelled: a launch with no request and no result
// is unknown, never a fabricated success or zero.
//
// The candidate order is always the team's own configured order at launch
// time (OrderedModelCandidates on the held models). The attempt ordinal
// stays the post-cooldown actual attempt (#645); the configured position is
// recorded beside it, so a stale-configured Worker's "attempt 1" can never
// masquerade as the current primary.

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/credrecog"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/usage"
)

// selectionName is the spool-relative durable name of the selection
// sidecar: the version-safe private spool name (#1194 mixed-version
// follow-up) that a rolled-back Runner's legacy scanner can never
// enumerate as ordinary input — see CredentialSelectionSpoolName.
const selectionName = protocol.CredentialSelectionSpoolName

// spoolSelectionRel reports the durable rel of the spool's existing
// selection record: the version-safe private name, or the earlier build's
// "selection.json" when the spool was written before the rename. The
// returned name is where every further durable write goes; when the record
// is only at the earlier name, the caller moves it to the private name so
// the spool never keeps a copy a rolled-back Runner's legacy scanner could
// enumerate. ok=false reports that no record exists.
func spoolSelectionRel(dir string) (rel string, ok bool) {
	if _, err := os.Lstat(filepath.Join(dir, selectionName)); err == nil {
		return selectionName, true
	}
	if _, err := os.Lstat(filepath.Join(dir, protocol.CredentialSelectionName)); err == nil {
		return protocol.CredentialSelectionName, true
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", false
	}
	return "", false
}

// launchSelection carries one actual launch's configured-selection facts
// from the member round loop to the journal: the chosen candidate's
// position in the pre-cooldown configured order, the higher-priority
// candidates provably skipped under cooldown (each with its bounded
// redacted cause), and when the launch actually started. The zero value is
// a round's first candidate in configured order — nothing invented.
type launchSelection struct {
	Ident     LaunchIdent               // the actual launch identity (#645)
	Position  int                       // configured 0-based position of the candidate that runs
	Skipped   []protocol.CredentialSkip // cooled-down candidates before it, in configured order
	StartedAt time.Time                 // when this launch actually started
	// Recognized/Ref mirror the credential the journal bound durably into
	// the spool's selection.json before exec (#1194): the #1193 recognition
	// of the credential actually in effect for this launch, read against
	// its own post-provisioning private CLI state (credrecog.RecognizeIn)
	// at BindLaunchCredential time — immediately before exec, after
	// provisioning and every launch preparation that can change the
	// credential inputs — and its redacted conclusion derived with the
	// Runner's operations-channel key. They are never re-derived at
	// harvest; the ref stays unknown (key-missing) when recognition or the
	// key is absent — never invented from a name.
	Recognized credrecog.Evidence
	Ref        protocol.CredentialRef
	// Call is the round loop's own marker for the ONE model call this
	// launch belongs to: the non-sensitive label every fallback attempt of
	// the same candidate loop carries, so the archived fallback records
	// stay joinable as one execution by direct producer evidence — never
	// by time or adjacency guessing. Empty = the producer did not mark it
	// (an old archive): absence is honest, never inferred.
	Call string
	// outer locator: the archived record's own project/issue and the team
	// session key, so a selection quoted alone stays joinable.
	Project string
	Issue   string
	Session string
	// Device is the Runner's own opaque node identity (#1194), carried from
	// the actual claimed Runner through WithDevice into the spooled record.
	// Empty keeps the device unknown — never a host-name guess.
	Device string
}

// WithCredentialKey delivers the Runner's operations-channel credential-ID
// key (#1193) to the run: the derived HMAC key that turns one launch's
// recognized credential into its redacted cross-device ID on the selection
// record. A key that is absent or too short to be the derived key is not
// stored — every selection then names its credential unknown with the
// fixed key-missing reason, never a guess.
func WithCredentialKey(key []byte) RunOption {
	return func(t *team) {
		if len(key) >= 32 {
			t.credKey = append([]byte(nil), key...)
		}
	}
}

// validRunnerDevice reports whether s is the bounded opaque runner identity
// shape the Server itself validates (16 lowercase hex chars): an opaque ID,
// never a host name or free-form label.
func validRunnerDevice(s string) bool {
	if len(s) != 16 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// WithDevice delivers the Runner's own opaque node identity (#1194) to the
// run: the authenticated claim identity the Runner presents to the Server,
// recorded on its selection records' device dimension. Anything that is not
// the bounded opaque-ID shape is not stored — the device stays unknown,
// never a host-name guess.
func WithDevice(device string) RunOption {
	return func(t *team) {
		if validRunnerDevice(device) {
			t.device = device
		}
	}
}

// selectionForCandidate assembles the round loop's selection facts for the
// candidate that is about to run: its configured position from the
// pre-cooldown order, and only the cooled-down candidates strictly before
// it — one that cooled after this candidate's position is not a skip this
// attempt provably passed.
func selectionForCandidate(candArgv []string, posOf map[string]int, cooledSkips []protocol.CredentialSkip, startedAt time.Time, call string) launchSelection {
	sel := launchSelection{Position: posOf[modelKey(candArgv)], StartedAt: startedAt, Call: call}
	for _, skip := range cooledSkips {
		if skip.Position < sel.Position {
			sel.Skipped = append(sel.Skipped, skip)
		}
	}
	return sel
}

// selectionKind derives the selection kind from the actual attempt ordinal
// and the switch facts the round carried. An attempt following a failed
// candidate is a failure-switch; a first attempt that entered past cooled
// candidates is a cooldown-skip; everything else is the round's initial
// candidate in configured order. A board or review launch (attempt 0) is
// its own round's initial candidate.
func selectionKind(sel launchSelection, attempt int, sw launchSwitch) string {
	switch {
	case attempt >= 2 || sw.PreviousProvider != "" || sw.PreviousModel != "" || sw.SwitchReason != "":
		return protocol.CredentialSelectionFailureSwitch
	case len(sel.Skipped) > 0:
		return protocol.CredentialSelectionCooldownSkip
	default:
		return protocol.CredentialSelectionInitial
	}
}

// anchoredRequestKeys cites the usage.Fact.Key() identities of the requests
// actually anchored to THIS launch. The raw stdout stream and the terminal
// record are this launch's own bytes; a native-session fact is anchored
// only when its recorded time provably falls inside this launch — a reused
// session's earlier requests, a rotated credential's history and a
// recovery rescan are never claimed by a later launch. A fact without a
// usable key is omitted: an absent key is not proof.
func anchoredRequestKeys(sel launchSelection, facts []usage.Fact) []string {
	var keys []string
	seen := map[string]bool{}
	for _, f := range facts {
		if f.Origin != usage.OriginStream && f.Origin != usage.OriginTerminal {
			// native-session fact: provable only inside this launch's wall time
			if sel.StartedAt.IsZero() || f.OccurredAt == "" {
				continue
			}
			ts, ok := parseNativeTime(f.OccurredAt)
			if !ok || ts.Before(sel.StartedAt) {
				continue
			}
		}
		k := f.Key()
		if k == "" || seen[k] {
			continue
		}
		seen[k] = true
		keys = append(keys, k)
	}
	return keys
}

// selectionOutcome classifies the launch's request evidence into the
// contract's outcome vocabulary. Confirmed needs at least one verified
// usage report from a request that did not fail — a failed request keeps
// its reported values per #645 but never confirms the selection; recorded
// failures without a successful request are failed; requests that ran
// without any verifiable usage are unreported; no request evidence at all
// (a launch that never got a response) stays unknown — labelled, never
// filled.
func selectionOutcome(counts usageCounts, facts []usage.Fact) string {
	confirmed := false
	failed := false
	for _, f := range facts {
		if f.IsError != nil && *f.IsError {
			failed = true
			continue
		}
		if st := f.State(); st == usage.StateReported || st == usage.StateTrueZero {
			confirmed = true
		}
	}
	switch {
	case confirmed:
		return protocol.CredentialOutcomeConfirmed
	case failed:
		return protocol.CredentialOutcomeFailed
	}
	if counts.Requests > 0 {
		return protocol.CredentialOutcomeUnreported
	}
	return protocol.CredentialOutcomeUnknown
}

// selectionRecord assembles the wire record from the launch's own facts.
// Every field is evidence; one the launch cannot prove stays empty or
// unknown, never guessed. It also builds the pre-exec form: with no
// captured request facts (counts zero, facts nil) the launch totals stay
// absent and the outcome stays unknown — a launch that has not produced
// request evidence has no count to assert, never a proven zero.
func selectionRecord(sel launchSelection, attempt int, sw launchSwitch, counts usageCounts, facts []usage.Fact) protocol.CredentialSelection {
	reqs := counts.Requests
	rec := protocol.CredentialSelection{
		Source: protocol.CredentialSourceTeam,
	}
	if launch := usageLaunchOf(sel.Ident); launch != nil {
		rec.Launch = *launch
	}
	rec.Kind = selectionKind(sel, attempt, sw)
	rec.CandidatePosition = sel.Position
	rec.Credential = sel.Ref
	rec.Outcome = selectionOutcome(counts, facts)
	rec.Project, rec.Issue = sel.Project, sel.Issue
	rec.RecordChannel, rec.RecordKey = protocol.CredentialSourceTeam, sel.Session
	rec.Device = sel.Device
	// Launch totals (#645): a present Requests is a proven count — this
	// launch's own captured request evidence exists. No request evidence at
	// all (a launch that never got a response, or has not run yet) carries
	// no count: absence stays nil, never an invented zero.
	if len(facts) > 0 {
		rec.Requests, rec.Reported, rec.TrueZero, rec.Missing = &reqs, counts.Reported, counts.TrueZero, counts.Missing
	}
	rec.Skipped = append(rec.Skipped, sel.Skipped...)
	rec.PreviousProvider, rec.PreviousModel, rec.SwitchReason = sw.PreviousProvider, sw.PreviousModel, sw.SwitchReason
	rec.CallID = sel.Call
	rec.CLI, rec.Model, rec.Provider = sel.Recognized.CLI, sel.Recognized.Model, sel.Recognized.Provider
	if !sel.StartedAt.IsZero() {
		rec.OccurredAt = sel.StartedAt.Format(time.RFC3339)
	}
	rec.RequestKeys = anchoredRequestKeys(sel, facts)
	return rec
}

// writeSelectionFacts writes spoolDir/selection.json: one launch's
// credential-selection record beside usage.json, validated against the
// shared contract before it touches the spool. A failure is a spool
// failure like an evidence write failure — the record never ships
// unvalidated, and a broken record never silently disappears.
func writeSelectionFacts(spoolDir string, sel launchSelection, attempt int, sw launchSwitch, counts usageCounts, facts []usage.Fact) error {
	rec := selectionRecord(sel, attempt, sw, counts, facts)
	if err := rec.Validate(); err != nil {
		return err
	}
	body, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	_, err = writeSpoolFile(spoolDir, selectionName, body)
	return err
}

// spooledSelection reads the spool's durable selection record back into
// the launchSelection the request-evidence carry needs. The record is the
// selection's only state: every field is what the pre-exec writes proven —
// the configured position, the skips, the start time, the credential bound
// before exec with its redacted ref, and the recognized labels. A spool
// without a selection record (a journal without the pre-exec writes, a
// recovery rescan) reports none: nothing is fabricated.
func spooledSelection(spoolDir string) (launchSelection, bool) {
	rel, ok := spoolSelectionRel(spoolDir)
	if !ok {
		return launchSelection{}, false
	}
	body, err := os.ReadFile(filepath.Join(spoolDir, rel))
	if err != nil {
		return launchSelection{}, false
	}
	var rec protocol.CredentialSelection
	if err := json.Unmarshal(body, &rec); err != nil {
		return launchSelection{}, false
	}
	sel := launchSelection{
		Position:   rec.CandidatePosition,
		Call:       rec.CallID,
		Skipped:    append([]protocol.CredentialSkip(nil), rec.Skipped...),
		Recognized: credrecog.Evidence{CLI: rec.CLI, Model: rec.Model, Provider: rec.Provider},
		Ref:        rec.Credential,
		Project:    rec.Project,
		Issue:      rec.Issue,
		Session:    rec.RecordKey,
		Device:     rec.Device,
	}
	if rec.OccurredAt != "" {
		if ts, err := time.Parse(time.RFC3339, rec.OccurredAt); err == nil {
			sel.StartedAt = ts
		}
	}
	return sel, true
}

// bindSelectionCredential durably patches the spooled pre-exec selection
// record with the credential recognized immediately before exec: the
// redacted ref, the recognized CLI/provider/model labels. The proven
// configured facts (position, skips, kind, start time) and the record's
// outcome are untouched — the outcome stays unknown until real request or
// lifecycle evidence classifies it, and no request count appears. A record
// whose credential is already identified is never rewritten: the first
// binding before exec is the one the launch owns. No record in the spool
// (a journal without the pre-exec write, a recovery-only path) is nothing
// to bind.
func bindSelectionCredential(spoolDir string, ev credrecog.Evidence, key []byte) error {
	rel, ok := spoolSelectionRel(spoolDir)
	if !ok {
		return nil
	}
	body, err := os.ReadFile(filepath.Join(spoolDir, rel))
	if err != nil {
		return err
	}
	var rec protocol.CredentialSelection
	if err := json.Unmarshal(body, &rec); err != nil {
		return err
	}
	if rec.Credential.State == protocol.CredentialStateIdentified {
		return nil
	}
	rec.Credential = ev.Ref(key)
	rec.CLI, rec.Provider, rec.Model = ev.CLI, ev.Provider, ev.Model
	if err := rec.Validate(); err != nil {
		return err
	}
	bound, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return rewriteSpoolSelection(spoolDir, rel, bound)
}

// bindSelectionLaunchOutcome re-classifies an already-spooled selection
// record when the launch's own lifecycle is a known CLI failure — the
// LaunchRecord classifies startup and command failure independently of any
// request evidence, and a launch that provably failed before or during its
// command is a failed selection, not an unknown one. A launch that produced
// no such verdict (timeout, watchdog, cancellation, a still-running
// recovery) keeps its unknown: absence of request evidence alone is never
// upgraded. An existing non-unknown outcome — request evidence already
// classified the launch — is never rewritten.
func bindSelectionLaunchOutcome(dir, outcome string) error {
	if outcome != LaunchError && outcome != LaunchFailover {
		return nil
	}
	rel, ok := spoolSelectionRel(dir)
	if !ok {
		return nil // no selection spooled for this launch: nothing to bind
	}
	body, err := os.ReadFile(filepath.Join(dir, rel))
	if err != nil {
		return err
	}
	var rec protocol.CredentialSelection
	if err := json.Unmarshal(body, &rec); err != nil {
		return err
	}
	if rec.Outcome != protocol.CredentialOutcomeUnknown {
		return nil
	}
	rec.Outcome = protocol.CredentialOutcomeFailed
	if err := rec.Validate(); err != nil {
		return err
	}
	bound, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return rewriteSpoolSelection(dir, rel, bound)
}

// rewriteSpoolSelection durably rewrites one already-spooled selection
// record. A record found at the earlier build's plain name is moved to the
// version-safe private name first, and the plain-named copy is removed
// once the private copy is durable: the spool then holds only bytes a
// rolled-back Runner's legacy scanner can never enumerate, in whatever
// order a crash between the two steps lands.
func rewriteSpoolSelection(dir, rel string, b []byte) error {
	if _, err := writeSpoolFile(dir, selectionName, b); err != nil {
		return err
	}
	if rel != selectionName {
		if err := os.Remove(filepath.Join(dir, rel)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}
