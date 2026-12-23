package team

// Reviewer handoff of the shared execution facts (#824). The reviewer's
// brief carries a bounded section rendered from the team's recent
// execution observations: facts the program itself observed when one of
// its processes spawned a command — the launcher's own platform identity,
// the command line, the pre-exec worktree version, the started flag and
// the result. Nothing here is inferred: a declared compile target, the
// machine that dispatched the work and any model's self-description are
// not execution facts and never appear as one. Records with unknown or
// absent fields render them as unknown or leave them out; conflicting
// records are both listed as recorded, so the reviewer can identify the
// source instead of the handoff picking a winner. The window is frozen at
// invitation time like the review's history view, and a wrapper or
// temporary replacement is visible as exactly the command that ran — it
// never extends the covered scope beyond itself.

import (
	"fmt"
	"strings"
)

// execHandoffKeep bounds how many of the most recent execution records the
// reviewer's brief carries. Older records stay in the team's bounded window
// and in the archived evidence; the handoff names the limit rather than
// silently implying full coverage.
const execHandoffKeep = 8

// execHandoffNotes renders the bounded execution-facts section for a
// reviewer brief. An empty window renders no section at all: the brief
// stays exactly what it was. Every field is re-bounded defensively even
// though the producer already bounded it, so the brief can never carry an
// unbounded or multi-line fragment.
func execHandoffNotes(obs []ExecObservation) string {
	if len(obs) == 0 {
		return ""
	}
	shown := obs
	if len(shown) > execHandoffKeep {
		shown = shown[len(shown)-execHandoffKeep:]
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\n\nRecent execution records (%d of %d kept, program-observed when each command was launched; a declared build target, the dispatching machine or a model's self-description is not an execution fact; launcher identity comes only from the process that spawned the command; command and cause are the producer's free text shown quoted, every other field is program-observed):", len(shown), len(obs))
	for _, o := range shown {
		b.WriteString("\n- " + execHandoffLine(o))
		if len(o.Gaps) > 0 {
			gaps := make([]string, 0, len(o.Gaps))
			for _, g := range o.Gaps {
				if g = oneLine(g); g != "" {
					gaps = append(gaps, g)
				}
			}
			if len(gaps) > 0 {
				b.WriteString("\n  capture gaps: " + strings.Join(gaps, "; "))
			}
		}
	}
	b.WriteString("\nA command that ran a wrapper, a replacement or a cross-compile covers only what it actually ran: the original or replaced path stays untested unless a record shows it ran. The commit facts are the pre-exec snapshot taken at launch, not the reviewed candidate — compare them against the candidate yourself. Records that conflict stay unresolved — name the source you can verify, and never mark an unverified item as passed.")
	return b.String()
}

// execHandoffLine renders one observation as one bounded line. Absent
// facts stay absent; the launcher platform is named only when the
// launching process supplied it — a record without one says so instead of
// inheriting the caller's or any remote platform.
func execHandoffLine(o ExecObservation) string {
	var parts []string
	add := func(format string, args ...any) {
		parts = append(parts, fmt.Sprintf(format, args...))
	}
	if o.Entry != "" {
		add("entry=%s", oneLine(o.Entry))
	}
	if o.Member != "" {
		who := oneLine(o.Member)
		if o.Role != "" {
			who += "/" + oneLine(o.Role)
		}
		add("member=%s", who)
	}
	if o.Session != "" {
		add("session=%s", oneLine(o.Session))
	}
	if o.Delegation != 0 {
		add("deleg=%d", o.Delegation)
	}
	if o.Seq != 0 {
		add("run#%d", o.Seq)
	}
	if o.HostOS != "" || o.HostArch != "" {
		add("launcher=%s/%s", oneLine(o.HostOS), oneLine(o.HostArch))
	} else {
		add("launcher unknown (no platform fact from the launching process; it may have run nested or remotely)")
	}
	if o.Started != nil && *o.Started {
		add("started")
	} else if o.Started != nil {
		add("did not start")
	}
	if o.Outcome != "" {
		add("outcome=%s", oneLine(o.Outcome))
	}
	if o.Cause != "" {
		add("cause=%q", oneLine(o.Cause))
	}
	if o.Command != "" {
		add("command: %q", oneLine(o.Command))
	}
	if o.Commit != "" {
		version := "pre-exec " + oneLine(o.Commit)
		if o.Dirty != nil {
			if *o.Dirty {
				version += " (dirty)"
			} else {
				version += " (clean)"
			}
		}
		add("%s", version)
	}
	if o.StartedAt != "" && o.EndedAt != "" {
		add("%s→%s", oneLine(o.StartedAt), oneLine(o.EndedAt))
	} else if o.StartedAt != "" {
		add("started_at=%s", oneLine(o.StartedAt))
	}
	return strings.Join(parts, " ")
}
