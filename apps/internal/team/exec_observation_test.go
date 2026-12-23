package team

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLocalLaunchPlatformMatchesRuntime(t *testing.T) {
	os, arch := localLaunchPlatform()
	if os == "" || arch == "" {
		t.Fatalf("localLaunchPlatform returned empty identity: os=%q arch=%q", os, arch)
	}
}

func TestRecordExecObservationBoundsWindowAndClamps(t *testing.T) {
	tm := &team{}
	for i := 0; i < execObservationKeep+5; i++ {
		tm.recordExecObservation(ExecObservation{
			Entry:    "entry " + strings.Repeat("x", 400),
			HostOS:   "linux",
			HostArch: "amd64",
			Outcome:  LaunchError,
			Cause:    "cause\t" + strings.Repeat("y", 600),
			EndedAt:  time.Now().UTC().Format(time.RFC3339Nano),
		})
	}
	snap := tm.execObservations()
	if len(snap) != execObservationKeep {
		t.Fatalf("kept %d observations, want %d", len(snap), execObservationKeep)
	}
	last := snap[len(snap)-1]
	if last.Version != execObservationVersion {
		t.Fatalf("version = %d, want %d", last.Version, execObservationVersion)
	}
	if strings.ContainsAny(last.Entry, "\n\t\r") || strings.ContainsAny(last.Cause, "\n\t\r") {
		t.Fatalf("observation fields not flattened to one line: %q %q", last.Entry, last.Cause)
	}
	if len(last.Entry) > textBound+16 || len(last.Cause) > textBound+16 {
		t.Fatalf("unbounded fields: entry=%d cause=%d", len(last.Entry), len(last.Cause))
	}
	// Nothing is invented: without a producer timestamp or version facts,
	// the record keeps them absent instead of filling them in.
	if last.StartedAt != "" || last.Commit != "" || last.Dirty != nil {
		t.Fatalf("storage invented facts: %+v", last)
	}
	if last.HostOS != "linux" || last.HostArch != "amd64" {
		t.Fatalf("host identity lost: %+v", last)
	}
}

func TestExecObservationStorageIsPerTeam(t *testing.T) {
	a, b := &team{}, &team{}
	a.recordExecObservation(ExecObservation{Entry: "checks", Outcome: CheckPassed})
	if got := b.execObservations(); len(got) != 0 {
		t.Fatalf("a second team inherited another team's observations: %d", len(got))
	}
	if got := a.execObservations(); len(got) != 1 || got[0].Entry != "checks" {
		t.Fatalf("team window wrong: %+v", got)
	}
}

func TestExecObservationsSnapshotIsCopy(t *testing.T) {
	tm := &team{}
	tm.recordExecObservation(ExecObservation{Entry: "checks"})
	snap := tm.execObservations()
	snap = append(snap, ExecObservation{Entry: "mutated"})
	if got := tm.execObservations(); len(got) == len(snap) {
		t.Fatal("snapshot mutation leaked into the kept window")
	}
}

func TestNilTeamObservationAPIsAreSafe(t *testing.T) {
	var tm *team
	tm.recordExecObservation(ExecObservation{Entry: "checks"})
	if got := tm.execObservations(); len(got) != 0 {
		t.Fatalf("nil team returned observations: %+v", got)
	}
}

// runCheckEvidence records one execution fact copied from the finalized
// report, including on the nil-journal path: the launcher platform, the
// bounded redacted command, the result and started flag land, while version
// facts stay absent because no pre-exec snapshot was read.
func TestRunCheckEvidenceRecordsObservationNilJournal(t *testing.T) {
	useSandboxStandinIfNestedDenied(t)
	tm, _, _, repo := checkEvidenceFixture(t)
	const marker = "nil-journal-check-ran"
	argv := []string{"sh", "-c", `printf '%s' "$1"; exit 3`, "check", marker, "token=ghp_CheckSecretValue123"}
	out, err := tm.runCheckEvidence(context.Background(), argv, repo, nil, checkEvidenceIdent(1), checkEvidenceMeta(2, "review", ""))
	if err == nil {
		t.Fatal("a nonzero check must still fail")
	}
	if out != marker {
		t.Fatalf("check stdout = %q, want %q (error: %v)", out, marker, err)
	}
	snap := tm.execObservations()
	if len(snap) != 1 {
		t.Fatalf("got %d observations, want exactly one", len(snap))
	}
	obs := snap[0]
	if obs.Entry != "review" || obs.Outcome != CheckFailed {
		t.Fatalf("entry/outcome wrong: %+v", obs)
	}
	if obs.HostOS == "" || obs.HostArch == "" {
		t.Fatalf("observation lost the launcher identity: %+v", obs)
	}
	if obs.Started == nil || !*obs.Started {
		t.Fatalf("started flag missing or false: %+v", obs.Started)
	}
	if len(obs.Gaps) != 1 || !strings.Contains(obs.Gaps[0], "evidence journal unavailable") {
		t.Fatalf("unavailable journal not named in gaps: %+v", obs.Gaps)
	}
	if obs.Command == "" || strings.Contains(obs.Command, "ghp_CheckSecretValue123") {
		t.Fatalf("command not bounded redacted: %q", obs.Command)
	}
	if obs.Commit != "" || obs.Dirty != nil {
		t.Fatalf("nil-journal path invented version facts: %+v", obs)
	}
	if obs.StartedAt == "" || obs.EndedAt == "" {
		t.Fatalf("observation missing producer timestamps: %+v", obs)
	}
	if obs.Member != "dev" || obs.Role != "worker" || obs.Delegation != 2 || obs.Seq != 1 || obs.Session != "sess-check" {
		t.Fatalf("original identifiers not preserved: %+v", obs)
	}
}

// With the journal attached, the finalized report's version snapshot —
// commit plus dirty state — and any named capture gaps carry into the
// observation verbatim.
func TestRunCheckEvidenceObservationCarriesVersionAndGaps(t *testing.T) {
	useSandboxStandinIfNestedDenied(t)
	tm, _, journal, repo := checkEvidenceFixture(t)
	base := headSHA(t, repo)
	if err := os.WriteFile(filepath.Join(repo, "dirty.txt"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := tm.runCheckEvidence(context.Background(), []string{"sh", "-c", "exit 0"}, repo, journal, checkEvidenceIdent(1), checkEvidenceMeta(0, "checks", base)); err != nil {
		t.Fatalf("clean command failed: %v", err)
	}
	snap := tm.execObservations()
	if len(snap) != 1 {
		t.Fatalf("got %d observations, want exactly one", len(snap))
	}
	obs := snap[0]
	if obs.Entry != "checks" || obs.Outcome != CheckPassed {
		t.Fatalf("entry/outcome wrong: %+v", obs)
	}
	if obs.Commit != base {
		t.Fatalf("observation commit %q, want the pre-exec head %q", obs.Commit, base)
	}
	if obs.Dirty == nil || !*obs.Dirty {
		t.Fatalf("dirty state missing or clean: %+v", obs.Dirty)
	}
}

// The cv_exec producer records the same fact shape from its own finalized
// report, under the tool entry, and stays safe with a nil journal.
func TestRunExecEvidenceRecordsObservationNilJournal(t *testing.T) {
	useSandboxStandinIfNestedDenied(t)
	tm, _, _, repo := checkEvidenceFixture(t)
	argv := []string{"sh", "-c", "printf hi"}
	stdout, _, _, err := tm.runExecEvidence(context.Background(), argv, repo, nil, nil, checkEvidenceIdent(7), strings.Join(argv, " "), nil, nil)
	if err != nil {
		t.Fatalf("command failed: %v", err)
	}
	if stdout != "hi" {
		t.Fatalf("stdout = %q, want hi", stdout)
	}
	snap := tm.execObservations()
	if len(snap) != 1 {
		t.Fatalf("got %d observations, want exactly one", len(snap))
	}
	obs := snap[0]
	if obs.Entry != "tool" || obs.Outcome != CheckPassed {
		t.Fatalf("entry/outcome wrong: %+v", obs)
	}
	if obs.HostOS == "" || obs.HostArch == "" || obs.Started == nil || !*obs.Started {
		t.Fatalf("observation lost launcher identity or started flag: %+v", obs)
	}
	if obs.Commit != "" || obs.Dirty != nil {
		t.Fatalf("nil-journal path invented facts: %+v", obs)
	}
	if len(obs.Gaps) != 1 || !strings.Contains(obs.Gaps[0], "evidence journal unavailable") {
		t.Fatalf("unavailable journal not named in cv_exec gaps: %+v", obs.Gaps)
	}
}

// A known-bad identity is a different known fact from an absent journal,
// and both reach the handoff gaps without implying any archive happened.
func TestRunCheckEvidenceObservationNamesUnusableIdentity(t *testing.T) {
	useSandboxStandinIfNestedDenied(t)
	tm, _, journal, repo := checkEvidenceFixture(t)
	bad := checkEvidenceIdent(1)
	bad.Member = ""
	if _, err := tm.runCheckEvidence(context.Background(), []string{"sh", "-c", "exit 0"}, repo, journal, bad, checkEvidenceMeta(0, "checks", "")); err != nil {
		t.Fatalf("command failed: %v", err)
	}
	snap := tm.execObservations()
	if len(snap) != 1 {
		t.Fatalf("got %d observations, want exactly one", len(snap))
	}
	if len(snap[0].Gaps) != 1 || !strings.Contains(snap[0].Gaps[0], "invalid evidence identity") {
		t.Fatalf("unusable identity not named in gaps: %+v", snap[0].Gaps)
	}
}

// With the journal attached, no unavailability gap is invented: the gaps
// stay exactly what the capture pass itself named (here none), so an
// observation without such a gap is not read as an archive success claim
// beyond what the record actually shows.
func TestRunCheckEvidenceObservationCarriesNoJournalGapWhenAttached(t *testing.T) {
	useSandboxStandinIfNestedDenied(t)
	tm, _, journal, repo := checkEvidenceFixture(t)
	if _, err := tm.runCheckEvidence(context.Background(), []string{"sh", "-c", "exit 0"}, repo, journal, checkEvidenceIdent(1), checkEvidenceMeta(0, "checks", "")); err != nil {
		t.Fatalf("clean command failed: %v", err)
	}
	obs := tm.execObservations()[0]
	for _, g := range obs.Gaps {
		if strings.Contains(g, "journal unavailable") || strings.Contains(g, "invalid evidence identity") {
			t.Fatalf("journal path invented an availability gap: %q", g)
		}
	}
	if obs.StartedAt == "" {
		t.Fatal("observation lost the producer timestamp")
	}
}
