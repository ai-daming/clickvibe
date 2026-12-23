package team

// The shared execution-observation contract (#824). One bounded, redacted
// record of where and how one actual execution ran, provided directly by
// the program that spawned the process. A compile target, a dispatch
// machine or a model's self-description is never an execution fact here:
// only the launcher's own runtime identity and the producer's own entry
// word land in a record. Unknown facts stay absent, never zero-filled;
// causes arrive already redacted and are bounded again defensively.
// Producers are wired in later waves; this file only fixes the type, the
// bounded team-side storage and the snapshot API that hands the recent
// facts to the reviewer.

import (
	"runtime"
	"sync"
	"time"
)

// execObservationVersion is the observation schema version.
const execObservationVersion = 1

// execObservationKeep bounds the recent execution facts kept in memory and
// exposed by the snapshot. Older records are dropped, never silently
// truncated inside: the snapshot is the whole kept window.
const execObservationKeep = 32

// ExecObservation is the shared record of one actual execution. HostOS and
// HostArch are the runtime identity of the process that actually spawned
// the command — the only platform fact the program can supply directly.
// TargetOS and TargetArch carry a declared compile target when the
// execution is a compile; they are descriptive, never a substitute for the
// host identity, and cross-compilation therefore stays recognizable as not
// a host run.
type ExecObservation struct {
	Version    int    `json:"version"`
	Entry      string `json:"entry"`                        // the producer's own bounded entry word, e.g. "project-check", "tool"
	HostOS     string `json:"host_os,omitempty"`            // runtime.GOOS of the executing launcher process
	HostArch   string `json:"host_arch,omitempty"`          // runtime.GOARCH of the executing launcher process
	TargetOS   string `json:"target_os,omitempty"`          // declared build target, absent when unknown
	TargetArch string `json:"target_arch,omitempty"`        // declared build target architecture, absent when unknown
	Candidate  string `json:"candidate,omitempty"`          // bounded candidate head the execution served
	Commit     string `json:"commit,omitempty"`             // pre-exec worktree commit, absent when unreadable
	Outcome    string `json:"outcome,omitempty"`            // the producer's own bounded outcome word
	Cause      string `json:"cause,omitempty"`              // bounded, redacted diagnostic; empty on success
	StartedAt  string `json:"started_at,omitempty"`         // RFC3339Nano, UTC
	EndedAt    string `json:"ended_at,omitempty"`           // RFC3339Nano, UTC
}

// localLaunchPlatform returns the platform of the process that actually
// spawns local commands — the launcher's own GOOS and GOARCH. Callers
// record it at exec time, so an archived report carries the executing
// host's identity even when the artifact was later read, built or labelled
// elsewhere.
func localLaunchPlatform() (string, string) { return runtime.GOOS, runtime.GOARCH }

// execObsMu guards the recent execution facts. The window is small and
// records arrive rarely, so one mutex over the whole slice is enough.
var execObsMu sync.Mutex

// execObs is the bounded window of recent execution facts, oldest first.
var execObs []ExecObservation

// recordExecObservation stores one execution fact in the bounded window.
// Capture is fail-open: the record is clamped defensively and never
// returned as an error, so a storage hiccup cannot change the execution it
// observed.
func recordExecObservation(obs ExecObservation) {
	if obs.Version == 0 {
		obs.Version = execObservationVersion
	}
	obs.Entry = oneLine(obs.Entry)
	obs.Outcome = oneLine(obs.Outcome)
	obs.Cause = oneLine(obs.Cause)
	obs.Candidate = oneLine(obs.Candidate)
	if obs.StartedAt == "" {
		obs.StartedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	execObsMu.Lock()
	defer execObsMu.Unlock()
	execObs = append(execObs, obs)
	if n := len(execObs) - execObservationKeep; n > 0 {
		execObs = execObs[n:]
	}
}

// execObservations returns a copy of the bounded recent execution facts,
// oldest first, for reviewer handoff. The snapshot is the whole kept
// window; nothing inside it is truncated separately.
func execObservations() []ExecObservation {
	execObsMu.Lock()
	defer execObsMu.Unlock()
	out := make([]ExecObservation, len(execObs))
	copy(out, execObs)
	return out
}
