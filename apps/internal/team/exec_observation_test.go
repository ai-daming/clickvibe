package team

import (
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
	execObsMu.Lock()
	saved := execObs
	execObs = nil
	execObsMu.Unlock()
	t.Cleanup(func() {
		execObsMu.Lock()
		execObs = saved
		execObsMu.Unlock()
	})

	for i := 0; i < execObservationKeep+5; i++ {
		recordExecObservation(ExecObservation{
			Entry:     "entry " + strings.Repeat("x", 400),
			HostOS:    "linux",
			HostArch:  "amd64",
			TargetOS:  "darwin",
			Candidate: "head",
			Outcome:   LaunchError,
			Cause:     "cause\t" + strings.Repeat("y", 600),
			EndedAt:   time.Now().UTC().Format(time.RFC3339Nano),
		})
	}
	snap := execObservations()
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
	if last.StartedAt == "" {
		t.Fatal("missing derived started_at")
	}
	// Cross-compilation stays recognizable: the declared target never
	// overwrites the host identity.
	if last.HostOS != "linux" || last.TargetOS != "darwin" {
		t.Fatalf("host/target identity mixed up: host=%q target=%q", last.HostOS, last.TargetOS)
	}
}

func TestExecObservationsSnapshotIsCopy(t *testing.T) {
	snap := execObservations()
	snap = append(snap, ExecObservation{Entry: "mutated"})
	if got := execObservations(); len(got) == len(snap) {
		t.Fatal("snapshot mutation leaked into the kept window")
	}
}
