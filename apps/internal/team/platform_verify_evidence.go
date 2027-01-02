package team

// Evidence and reviewer-handoff wiring for the Lead's cv_platform_verify
// (#828). Every classified outcome — passed, failed, untested, unknown or
// the unavailable degradation — lands once in the shared EvidenceJournal as
// an attributable EvidenceTool record (the tool's bodies carry the
// structured report and the exact text the Lead saw) and once in a bounded
// in-memory window that the Reviewer handoff renders next to the #824
// execution facts. Untested, unknown and unavailable always render as
// explicitly not verified — never as a pass — and a record the current
// candidate no longer covers (Applicable=false) is history, labelled as
// such. The channel reuses the existing journal and handoff machinery; no
// new gate, required Lead step or review-flow change is added.

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Team-side outcome words for one cv_platform_verify invocation. passed,
// failed and untested come from the Server's classified status; unknown and
// unavailable are the team-side classifications the tool itself names.
const (
	pvOutcomePassed      = protocol.PlatformVerifyPassed
	pvOutcomeFailed      = protocol.PlatformVerifyFailed
	pvOutcomeUntested    = protocol.PlatformVerifyUntested
	pvOutcomeUnknown     = "unknown"
	pvOutcomeUnavailable = "unavailable"
)

// platformVerifyKeep bounds the recent platform-verify records kept in
// memory for the reviewer handoff, exactly like execObservationKeep. Older
// records stay in the archived evidence; the handoff names the limit.
const platformVerifyKeep = 8

// platformVerifyCaseRecord is one required Go test case's classified fact
// on one command (#1190). A required case the receipt did not report is
// kept with the outcome no result and the bounded incomplete-evidence
// cause, so absence stays visible in the journal and handoff.
type platformVerifyCaseRecord struct {
	Package string `json:"package"`
	Test    string `json:"test"`
	Outcome string `json:"outcome"` // passed | failed | untested | no result
	Cause   string `json:"cause,omitempty"`
}

// platformVerifyCommandRecord is one requested command's classified result,
// copied from the receipt when one arrived.
type platformVerifyCommandRecord struct {
	Name     string `json:"name"`
	Argv     string `json:"argv"`
	Outcome  string `json:"outcome"`
	ExitCode *int   `json:"exit_code,omitempty"`
	Cause    string `json:"cause,omitempty"`
	// Incomplete carries the receipt's bounded, redacted command-level note
	// (#1190) that the case evidence stream was known to be incomplete —
	// present exactly when the per-case facts cannot be trusted as a
	// complete observation even where they read as passed. Empty when the
	// receipt reported a complete stream.
	Incomplete string                     `json:"incomplete,omitempty"`
	Cases      []platformVerifyCaseRecord `json:"cases,omitempty"`
}

// platformVerifyRecord is the bounded, structured body of one
// cv_platform_verify outcome. Every fact is copied from the request the
// team posted and the status the Server classified — the binding it pinned
// (claim candidate head, baseline, progress version), the requested target,
// the executing Runner's actual platform and entry, the per-command results
// and the reason a result stayed untested or stopped applying. Absent facts
// stay absent; nothing is inferred or zero-filled.
type platformVerifyRecord struct {
	Version     int                           `json:"version"`
	Outcome     string                        `json:"outcome"` // passed | failed | untested | unknown | unavailable
	RequestID   string                        `json:"request_id,omitempty"`
	Project     string                        `json:"project,omitempty"`
	Issue       string                        `json:"issue,omitempty"`
	Head        string                        `json:"head,omitempty"`
	Base        string                        `json:"base,omitempty"`
	TargetOS    string                        `json:"target_os,omitempty"`
	TargetArch  string                        `json:"target_arch,omitempty"`
	ActualOS    string                        `json:"actual_os,omitempty"`
	ActualArch  string                        `json:"actual_arch,omitempty"`
	Entry       string                        `json:"entry,omitempty"`
	Scope       string                        `json:"scope,omitempty"`
	Attempt     int                           `json:"attempt,omitempty"`
	Applicable  *bool                         `json:"applicable,omitempty"`
	StaleReason string                        `json:"stale_reason,omitempty"`
	Reason      string                        `json:"reason,omitempty"`
	Untested    string                        `json:"untested,omitempty"`
	Commands    []platformVerifyCommandRecord `json:"commands,omitempty"`
	StartedAt   string                        `json:"started_at,omitempty"`
	EndedAt     string                        `json:"ended_at,omitempty"`
	Cause       string                        `json:"cause,omitempty"`
}

// pvOutcomeForState classifies a Server status state into the team-side
// outcome word. A request still in flight after the bounded wait is
// unknown, never passed.
func pvOutcomeForState(state string) string {
	switch state {
	case protocol.PlatformVerifyPassed:
		return pvOutcomePassed
	case protocol.PlatformVerifyFailed:
		return pvOutcomeFailed
	case protocol.PlatformVerifyUntested:
		return pvOutcomeUntested
	}
	return pvOutcomeUnknown
}

// recordPlatformVerify appends one outcome to the team's bounded handoff
// window. Capture is fail-open, like every evidence producer: the record is
// clamped defensively and storage can never fail the tool result.
func (t *team) recordPlatformVerify(rec platformVerifyRecord) {
	if t == nil {
		return
	}
	if rec.Version == 0 {
		rec.Version = 1
	}
	rec.Outcome = oneLine(rec.Outcome)
	rec.Cause = oneLine(rec.Cause)
	t.pvEvidenceMu.Lock()
	defer t.pvEvidenceMu.Unlock()
	t.pvEvidence = append(t.pvEvidence, rec)
	if n := len(t.pvEvidence) - platformVerifyKeep; n > 0 {
		t.pvEvidence = t.pvEvidence[n:]
	}
}

// platformVerifyEvidenceSnapshot returns a copy of the bounded recent
// platform-verify outcomes, oldest first, for the reviewer handoff.
func (t *team) platformVerifyEvidenceSnapshot() []platformVerifyRecord {
	if t == nil {
		return nil
	}
	t.pvEvidenceMu.Lock()
	defer t.pvEvidenceMu.Unlock()
	out := make([]platformVerifyRecord, len(t.pvEvidence))
	copy(out, t.pvEvidence)
	return out
}

// platformVerifyEvidence archives one classified cv_platform_verify outcome
// under the shared evidence contract and adds it to the reviewer handoff
// window. The in-memory window always records; the journal record is
// fail-open — an absent or unusable journal drops the archived copy and the
// Lead's text stays the only surface, exactly like a disabled capture
// elsewhere. Bodies carry the structured report and the exact text the
// Lead saw; the outcome and cause flow into the bounded journal summary.
func (s *toolSession) platformVerifyEvidence(outcome, cause string, startedAt time.Time, req *protocol.PlatformVerifyRequest, st *protocol.PlatformVerifyStatus, text string) {
	rec := platformVerifyRecord{
		Version:   1,
		Outcome:   outcome,
		Cause:     oneLine(protocol.Diagnostic(cause)),
		StartedAt: startedAt.UTC().Format(time.RFC3339Nano),
		EndedAt:   time.Now().UTC().Format(time.RFC3339Nano),
	}
	if req != nil {
		rec.RequestID = oneLine(req.RequestID)
		rec.Project = oneLine(req.Binding.Project)
		rec.Issue = oneLine(req.Binding.Issue)
		rec.Head = oneLine(req.Binding.Head)
		rec.Base = oneLine(req.Binding.Base)
		rec.TargetOS = oneLine(req.Target.HostOS)
		rec.TargetArch = oneLine(req.Target.HostArch)
		rec.Scope = oneLine(req.Scope)
		if st != nil {
			rec.Attempt = st.Attempt
		}
	}
	if st != nil {
		applicable := st.Applicable
		rec.Applicable = &applicable
		rec.StaleReason = oneLine(st.StaleReason)
		rec.Reason = oneLine(st.Reason)
		if len(st.Untested) > 0 {
			rec.Untested = oneLine(strings.Join(st.Untested, ", "))
		}
		rec.Attempt = st.Attempt
		if r := st.Receipt; r != nil {
			rec.ActualOS, rec.ActualArch, rec.Entry = oneLine(r.Actual.HostOS), oneLine(r.Actual.HostArch), oneLine(r.Entry)
			if !r.StartedAt.IsZero() {
				rec.StartedAt = r.StartedAt.UTC().Format(time.RFC3339Nano)
			}
			if !r.EndedAt.IsZero() {
				rec.EndedAt = r.EndedAt.UTC().Format(time.RFC3339Nano)
			}
		}
	}
	// Per-command records — and each command's required Go case facts (#1190)
	// — are built from the posted request whenever one exists, so even an
	// unknown echo or an old receipt without case facts shows every required
	// case with its reason for having no result.
	if req != nil {
		var receipt *protocol.PlatformVerifyReceipt
		if st != nil {
			receipt = st.Receipt
		}
		results := map[string]protocol.PlatformVerifyCommandResult{}
		if receipt != nil {
			for _, c := range receipt.Commands {
				results[c.Name] = c
			}
		}
		for _, c := range req.Commands {
			cr := platformVerifyCommandRecord{Name: oneLine(c.Name), Argv: oneLine(strings.Join(c.Argv, " ")), Outcome: "no result"}
			if r, ok := results[c.Name]; ok {
				cr.Outcome, cr.ExitCode, cr.Cause, cr.Incomplete = oneLine(r.Outcome), r.ExitCode, oneLine(r.Cause), oneLine(r.GoCasesIncomplete)
			}
			facts := map[protocol.PlatformVerifyGoCase]protocol.PlatformVerifyGoCaseResult{}
			if r, ok := results[c.Name]; ok {
				for _, f := range r.GoCases {
					facts[protocol.PlatformVerifyGoCase{Package: f.Package, Test: f.Test}] = f
				}
			}
			for _, want := range c.Required {
				cc := platformVerifyCaseRecord{Package: oneLine(want.Package), Test: oneLine(want.Test), Outcome: "no result", Cause: protocol.PlatformVerifyCaseNoFactCause}
				if f, ok := facts[want]; ok {
					cc.Outcome, cc.Cause = oneLine(f.Outcome), oneLine(f.Cause)
				}
				cr.Cases = append(cr.Cases, cc)
			}
			rec.Commands = append(rec.Commands, cr)
		}
	}
	s.team.recordPlatformVerify(rec)
	ej, inst := s.team.nativeToolEvidence()
	if ej == nil {
		return
	}
	id, _ := s.team.nativeNextToolIdent(s.me, inst)
	bodies := map[string]string{"bodies/report.txt": s.team.nativeToolScrubClaimPath(text)}
	if b, err := json.Marshal(rec); err == nil {
		bodies["bodies/report.json"] = string(b)
	}
	ej.EvidenceRecord(EvidenceRecord{
		Ident: id, Outcome: outcome, Cause: rec.Cause,
		StartedAt: startedAt, EndedAt: time.Now(),
		Bodies: bodies,
	})
}

// recheckPlatformVerifyEvidence re-applies the claim's current candidate
// binding to a handoff snapshot: a record whose bound head or baseline the
// claim no longer holds is history now, whatever its last Server query
// said, so an earlier passed result is never presented as current evidence
// for a candidate the reviewers are judging. An Applicable=false record is
// never promoted back; with no uploaded candidate or a record without a
// bound head there is nothing to compare, so the record keeps its captured
// facts.
func (t *team) recheckPlatformVerifyEvidence(recs []platformVerifyRecord) []platformVerifyRecord {
	head, base := t.platformVerifyCandidate()
	for i := range recs {
		if recs[i].Applicable != nil && !*recs[i].Applicable {
			continue
		}
		switch {
		case head != "" && recs[i].Head != "" && recs[i].Head != head:
			f := false
			recs[i].Applicable, recs[i].StaleReason = &f, protocol.PlatformVerifyStaleCandidate
		case base != "" && recs[i].Base != "" && recs[i].Base != base:
			f := false
			recs[i].Applicable, recs[i].StaleReason = &f, protocol.PlatformVerifyStaleBaseline
		}
	}
	return recs
}

// platformVerifyHandoffKeep bounds how many of the most recent
// platform-verify records the reviewer's brief carries.
const platformVerifyHandoffKeep = 8

// platformVerifyHandoffCaseKeep bounds how many required-case entries one
// handoff record renders before an explicit "N more" tail; the full list
// stays in the journal record.
const platformVerifyHandoffCaseKeep = 12

// platformVerifyHandoffNotes renders the bounded platform re-verify section
// for a reviewer brief, next to the #824 execution facts. An empty window
// renders nothing: the brief stays exactly what it was. Untested, unknown
// and unavailable never read as passed, and a non-applicable record is
// labelled history.
func platformVerifyHandoffNotes(recs []platformVerifyRecord) string {
	if len(recs) == 0 {
		return ""
	}
	shown := recs
	if len(shown) > platformVerifyHandoffKeep {
		shown = shown[len(shown)-platformVerifyHandoffKeep:]
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\n\nPlatform re-verify records (%d of %d kept; these acceptance commands ran on another authorized Runner's machine for this Team, reported through the Server, not executed locally — the actual platform, entry and per-command outcomes are the executing Runner's reported facts):", len(shown), len(recs))
	for _, r := range shown {
		var parts []string
		add := func(format string, args ...any) {
			parts = append(parts, fmt.Sprintf(format, args...))
		}
		add("outcome=%s", oneLine(r.Outcome))
		if r.RequestID != "" {
			add("request=%s", oneLine(r.RequestID))
		}
		if r.Head != "" || r.Base != "" {
			add("candidate=%s baseline=%s", oneLine(short(r.Head)), oneLine(short(r.Base)))
		}
		if r.TargetOS != "" {
			target := r.TargetOS
			if r.TargetArch != "" {
				target += "/" + r.TargetArch
			}
			add("target=%s", target)
		}
		if r.ActualOS != "" {
			actual := r.ActualOS
			if r.ActualArch != "" {
				actual += "/" + r.ActualArch
			}
			add("actual=%s", actual)
		}
		if r.Entry != "" {
			add("entry=%s", oneLine(r.Entry))
		}
		if r.Scope != "" {
			add("scope=%q", oneLine(r.Scope))
		}
		if r.Applicable != nil && !*r.Applicable {
			add("NOT APPLICABLE (%s) — history, not current evidence", oneLine(r.StaleReason))
		}
		if r.Reason != "" {
			add("reason=%q", oneLine(r.Reason))
		}
		if r.Untested != "" {
			add("untested=[%s]", oneLine(r.Untested))
		}
		if r.Cause != "" {
			add("cause=%q", oneLine(r.Cause))
		}
		if len(r.Commands) > 0 {
			var cmds []string
			for _, c := range r.Commands {
				s := c.Name + ":" + oneLine(c.Outcome)
				if c.ExitCode != nil {
					s += fmt.Sprintf(" (exit %d)", *c.ExitCode)
				}
				// #1190: the bounded, redacted incompleteness note stays visible
				// next to the outcome, so a pass over an incomplete case stream is
				// never read as a proven pass in the brief.
				if c.Incomplete != "" {
					s += " (case evidence incomplete: " + oneLine(c.Incomplete) + ")"
				}
				cmds = append(cmds, s)
			}
			add("commands=[%s]", oneLine(strings.Join(cmds, "; ")))
		}
		// #1190: every required case stays visible with its own fact — pass,
		// fail, skip or no result — never inferred from the command exit. The
		// rendered list is bounded, and an omission is counted, not silent.
		var caseParts []string
		caseTotal := 0
		for _, c := range r.Commands {
			for _, cc := range c.Cases {
				caseTotal++
				if len(caseParts) < platformVerifyHandoffCaseKeep {
					s := c.Name + ":" + cc.Package + "/" + cc.Test + "=" + cc.Outcome
					if cc.Cause != "" && cc.Outcome != "passed" {
						s += "(" + cc.Cause + ")"
					}
					caseParts = append(caseParts, s)
				}
			}
		}
		if len(caseParts) > 0 {
			if n := caseTotal - len(caseParts); n > 0 {
				caseParts = append(caseParts, fmt.Sprintf("+%d more required case(s) in the journal", n))
			}
			add("required_cases=[%s]", oneLine(strings.Join(caseParts, "; ")))
		}
		b.WriteString("\n- " + strings.Join(parts, " "))
	}
	b.WriteString("\nAn untested, unknown or unavailable platform re-verify record means that item was NOT verified — never mark it as passed. A record marked not applicable belongs to an earlier candidate, baseline or requirement; compare the bound candidate against the reviewed candidate yourself.")
	return b.String()
}
