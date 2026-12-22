package server

import (
	"strconv"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Every metric is derived from the archive. JSON null distinguishes missing
// evidence from a measured zero, including for runs from an older Runner.
type recapReport struct {
	// PhaseMS sums the milliseconds of actually paired model_in/model_out
	// events per role. A pairing never crosses members or runs, and the
	// multi-part chunks team/exec.go records for one oversized payload
	// (To "part i/n") are one round, not many.
	PhaseMS recapPhaseMS `json:"phase_ms"`
	// ModelRounds counts recorded model invocations — one per model_in;
	// an input whose output was never recorded still ran and still counts,
	// while it measures no time.
	ModelRounds *int `json:"model_rounds"`
	// WatchdogTerminations counts events recorded with kind "watchdog".
	WatchdogTerminations *int `json:"watchdog_terminations"`
	// ContextRotations counts events recorded with kind "context_rotation";
	// a note that merely mentions a rotation is wording, never a count.
	ContextRotations *int `json:"context_rotations"`
	// CircuitBreaks counts events recorded with kind "halt".
	CircuitBreaks *int `json:"circuit_breaks"`
	// QueueDrifts is the decision record's current consecutive queue
	// failure count, read back exactly as recorded; a record without the field is
	// unknown, not zero.
	QueueDrifts *int `json:"queue_drifts"`
}

// recapPhaseMS carries one summed duration per team role, in milliseconds.
type recapPhaseMS struct {
	Lead     *int `json:"lead"`
	Worker   *int `json:"worker"`
	Reviewer *int `json:"reviewer"`
}

// A Team and its Runner both record start. Only new Runners put a
// session on their own start. An older or missing start cannot prove zero
// guardrail triggers, even when another run of this issue uses a new Runner.
func projectRecap(es []p.Event, drifts int) recapReport {
	starts := map[string]bool{}
	phase := map[string]time.Duration{}
	open := map[[3]string]time.Time{}
	rounds, watchdogs, rotations, halts := 0, 0, 0, 0
	// A compacted-phase source cannot prove a zero: the old compaction
	// stripped exactly the watchdog, context_rotation and halt kinds, so
	// their absence there is a lost measurement, never a measured zero.
	// Positive counts stay real whatever the source; mixed trails (a
	// compacted cycle reopened with a new online one) stay unconfirmed
	// for zero because one stripped cycle is enough to lose a trigger.
	sawCompacted := false
	for _, e := range es {
		if e.ArchivePhase == "compacted" {
			sawCompacted = true
		}
		switch e.Kind {
		case "start":
			starts[e.Session] = starts[e.Session] || (e.Session != "" && e.Agent == "runner" && e.Role == "runner")
			continue
		case "halt":
			halts++
			continue
		case "watchdog":
			watchdogs++
			continue
		case "context_rotation":
			rotations++
			continue
		case "model_in", "model_out":
		default:
			continue
		}
		key := [3]string{e.Session, e.Agent, e.Role}
		at, err := time.Parse(time.RFC3339Nano, e.Time)
		i, n, ok := modelPart(e.To)
		if e.Session == "" || err != nil || !ok {
			delete(open, key)
			continue
		}
		if e.Kind == "model_in" {
			if i == 1 {
				rounds++
				// One member calls models sequentially. A new input
				// replaces an unpaired call whose output was lost.
				if e.Agent != "" {
					open[key] = at
				}
			}
			continue
		}
		if i == n {
			start, found := open[key]
			delete(open, key)
			if found && !at.Before(start) {
				phase[e.Role] += at.Sub(start)
			}
		}
	}
	guarded := len(starts) > 0
	for _, known := range starts {
		guarded = guarded && known
	}
	ms := func(role string) *int {
		duration, ok := phase[role]
		if !ok {
			return nil
		}
		value := int(duration.Milliseconds())
		return &value
	}
	count := func(n int, knownZero bool) *int {
		if n < 0 || n == 0 && !knownZero {
			return nil
		}
		return &n
	}
	return recapReport{
		PhaseMS:              recapPhaseMS{Lead: ms("lead"), Worker: ms("worker"), Reviewer: ms("reviewer")},
		ModelRounds:          count(rounds, false),
		WatchdogTerminations: count(watchdogs, guarded && !sawCompacted),
		ContextRotations:     count(rotations, guarded && !sawCompacted),
		CircuitBreaks:        count(halts, guarded && !sawCompacted),
		QueueDrifts:          count(drifts, false),
	}
}

// modelPart parses the multi-part marker team/exec.go records on oversized
// model payloads: To is "part i/n". An empty To is a single-part call;
// anything else unparseable is a corrupted marker the caller skips.
func modelPart(to string) (i, n int, ok bool) {
	if to == "" {
		return 1, 1, true
	}
	rest, part := strings.CutPrefix(to, "part ")
	if !part {
		return 0, 0, false
	}
	left, right, slash := strings.Cut(rest, "/")
	if !slash {
		return 0, 0, false
	}
	i, errI := strconv.Atoi(left)
	n, errN := strconv.Atoi(right)
	if errI != nil || errN != nil || i < 1 || n < 1 || i > n {
		return 0, 0, false
	}
	return i, n, true
}
