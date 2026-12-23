package team

// The shared execution-observation contract (#824). One bounded, redacted
// record of where and how one actual execution ran, provided directly by
// the program that spawned the process. A compile target, a dispatch
// machine or a model's self-description is never an execution fact here:
// only the launcher's own runtime identity and the producer's own entry
// word land in a record. Unknown facts stay absent, never zero-filled;
// causes arrive already redacted and are bounded again defensively.
// Producers record from their finalized checkReport so the observation and
// the archived material can never disagree; this file fixes the type, the
// bounded per-team storage and the snapshot API that hands the recent
// facts to the reviewer.

import (
	"runtime"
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
// records arrive rarely, so one mutex over the whole slice is enough. The
// window lives on the team, so parallel test teams stay isolated.

// ExecObservation is the shared record of one actual execution. HostOS and
// HostArch are the runtime identity of the process that actually spawned
// the command — the only platform fact the program can supply directly.
// TargetOS and TargetArch carry a declared compile target when the
// execution is a compile; they are descriptive, never a substitute for the
// host identity, and cross-compilation therefore stays recognizable as not
// a host run. The identity, version, command, result and gap fields are
// copied from the finalized checkReport the producer already wrote; the
// program records no fact it did not itself observe, so an absent field
// stays absent and nothing is invented — no candidate, no timestamp.
type ExecObservation struct {
	Version    int    `json:"version"`
	Entry      string `json:"entry"`                 // the producer's own bounded entry word, e.g. "checks", "review", "tool"
	Session    string `json:"session,omitempty"`     // the run's own session marker, from the report ident
	Seq        int    `json:"seq,omitempty"`         // per-member evidence sequence, from the report ident
	Member     string `json:"member,omitempty"`      // original member identifier, from the report ident
	Role       string `json:"role,omitempty"`        // original role identifier, from the report ident
	Delegation int    `json:"delegation,omitempty"` // original delegation identifier, from the report ident
	HostOS     string `json:"host_os,omitempty"`    // runtime.GOOS of the executing launcher process
	HostArch   string `json:"host_arch,omitempty"`  // runtime.GOARCH of the executing launcher process
	TargetOS   string `json:"target_os,omitempty"`  // declared build target, absent when unknown
	TargetArch string `json:"target_arch,omitempty"` // declared build target architecture, absent when unknown
	Candidate  string `json:"candidate,omitempty"`   // bounded candidate head the execution served; producers leave it absent rather than invent one
	Command    string `json:"command,omitempty"`     // bounded, redacted command line, from the report
	Commit     string `json:"commit,omitempty"`      // pre-exec worktree commit, absent when unreadable
	Dirty      *bool  `json:"dirty,omitempty"`       // pre-exec worktree dirty state, absent when unreadable
	Started    *bool  `json:"started,omitempty"`     // whether the process actually started
	Outcome    string `json:"outcome,omitempty"`     // the producer's own bounded outcome word
	Cause      string `json:"cause,omitempty"`       // bounded, redacted diagnostic; empty on success
	StartedAt  string `json:"started_at,omitempty"` // RFC3339Nano, UTC, observed by the producer
	EndedAt    string `json:"ended_at,omitempty"`   // RFC3339Nano, UTC, observed by the producer
	Gaps       []string `json:"gaps,omitempty"`     // named capture gaps carried by the finalized report
}

// localLaunchPlatform returns the platform of the process that actually
// spawns local commands — the launcher's own GOOS and GOARCH. Callers
// record it at exec time, so an archived report carries the executing
// host's identity even when the artifact was later read, built or labelled
// elsewhere.
func localLaunchPlatform() (string, string) { return runtime.GOOS, runtime.GOARCH }

// observationFromReport derives one execution fact from a finalized
// checkReport. Every field is copied from what the producer already
// recorded at exec time — the bounded, redacted command line, the
// launcher's own platform identity, the pre-exec version including the
// dirty state, the original identifiers, the started flag and result, and
// the named capture gaps. Nothing is re-derived, guessed or filled in.
func observationFromReport(r *checkReport) ExecObservation {
	return ExecObservation{
		Entry:      r.Phase,
		Session:    r.Session,
		Seq:        r.Seq,
		Member:     r.Member,
		Role:       r.Role,
		Delegation: r.Delegation,
		HostOS:     r.HostOS,
		HostArch:   r.HostArch,
		Command:    r.Command,
		Commit:     r.Commit,
		Dirty:      r.Dirty,
		Started:    r.Started,
		Outcome:    r.Outcome,
		Cause:      r.Cause,
		StartedAt:  r.StartedAt,
		EndedAt:    r.EndedAt,
		Gaps:       r.Gaps,
	}
}

// recordExecObservation stores one execution fact in the team's bounded
// window. Capture is fail-open: the record is clamped defensively and never
// returned as an error, so a storage hiccup cannot change the execution it
// observed.
func (t *team) recordExecObservation(obs ExecObservation) {
	if t == nil {
		return
	}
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
	t.execObsMu.Lock()
	defer t.execObsMu.Unlock()
	t.execObs = append(t.execObs, obs)
	if n := len(t.execObs) - execObservationKeep; n > 0 {
		t.execObs = t.execObs[n:]
	}
}

// execObservations returns a copy of the bounded recent execution facts,
// oldest first, for reviewer handoff. The snapshot is the whole kept
// window; nothing inside it is truncated separately.
func (t *team) execObservations() []ExecObservation {
	if t == nil {
		return nil
	}
	t.execObsMu.Lock()
	defer t.execObsMu.Unlock()
	out := make([]ExecObservation, len(t.execObs))
	copy(out, t.execObs)
	return out
}
