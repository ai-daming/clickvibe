package protocol

// The design-reset responsibility of the review contract, kept in one file:
// the Lead's reset record and its validation, the judgment that decides
// which recorded conclusions can settle a reset, the replay that tracks
// the settlement standing per reset, and the query that names the resets a
// delivery of a given candidate cannot rely on. The gating half lives in
// review_gate.go and calls into this file; nothing here duplicates it.

import (
	"errors"
	"fmt"
	"strings"
)

// validateReset checks one design-reset record: the Lead's operational
// record that opens a systematic rework or states its progress. It states
// the reset finding itself and no verdict — no reviewer identity, no
// review kind, no assignment, no reviewed object — so it can never pose as
// a reviewer's conclusion or settle the reset, and no invited member can
// forge it: the record names the built-in lead, the one identity no
// assignment can ever bind. The endpoint binds it to the exact candidate
// and issue version it was opened on; the affected scope, the original
// evidence and the current progress live in the finding's title, detail
// and the record's message.
func (r Review) validateReset() error {
	switch {
	case r.Kind != "":
		return errors.New("a design reset is the Lead's operational record; it carries no review kind")
	case r.Invite != 0:
		return errors.New("a design reset answers no review invitation; it opens its own record")
	case r.Reviewer != "" || r.Guidance != "":
		return errors.New("a design reset is no reviewer's conclusion; it names no reviewer or guidance version")
	case r.Scope != "" || r.Assigned != "":
		return errors.New("a design reset binds no review scope; the affected scope lives in the reset finding")
	case r.Object != "" || r.ObjectDigest != "":
		return errors.New("a design reset is opened on the candidate, not on a reviewed object")
	case len(r.Assignments) > 0:
		return errors.New("a design reset organizes nobody; assignments live on invitation records")
	case r.Basis != nil:
		return errors.New("a design reset states no judgment, so it records no review basis")
	}
	if r.Round < 1 {
		return errors.New("a design reset needs its program-assigned round")
	}
	if r.Member != "lead" {
		return errors.New("a design reset names the Lead — the built-in lead member, the one identity no reviewer assignment can hold; no other member id records one")
	}
	if strings.TrimSpace(r.Message) == "" {
		return errors.New("a design reset states its trigger reason, scope and progress")
	}
	if len(r.Findings) == 0 {
		return errors.New("a design reset states the reset finding it opens or maintains")
	}
	for i := range r.Findings {
		f := r.Findings[i]
		if err := f.Validate(); err != nil {
			return fmt.Errorf("finding %d: %w", i+1, err)
		}
		if f.Severity != SeverityReset {
			return fmt.Errorf("a design reset records the reset finding only; finding %d is a %s", i+1, f.Severity)
		}
		if f.Status == StatusResolved || f.Status == StatusOverturned {
			return errors.New("a design reset record never settles the reset; only a formal review of the complete candidate lifts it")
		}
	}
	return nil
}

// SettleResetRefusal names why a formal conclusion of this shape cannot
// settle a design reset, or the empty string when it can: kind is the
// organizational role the conclusion was recorded with (empty for the
// complete-candidate delivery review), object a partial pass's object,
// assigned the formal scope the invitation bound and scope what the
// conclusion states it actually covered. One shared judgment stands behind
// the record contract, the settlement replay and the Team's handoff gate,
// so all three refuse exactly the same shapes — a design-reset record
// states the reset and its progress, a consult informs without gating, a
// scope-less specialist was never commissioned for the recheck, and an
// object round covers only part of the candidate: none of them lifts a
// reset, whatever they state.
func SettleResetRefusal(kind, object, assigned, scope string) string {
	if object != "" {
		return "a partial pass of an object never settles a design reset; only a formal review of the complete candidate lifts it"
	}
	switch kind {
	case "":
		return ""
	case KindSpecialist:
		if strings.TrimSpace(assigned) == "" || strings.TrimSpace(scope) == "" {
			return "a specialist settles a design reset only under its formal delegation, stating the scope this recheck actually covered; this conclusion names none, so it cannot lift the reset"
		}
		return ""
	}
	return "a consult conclusion never settles a design reset; only a formal review — of the complete candidate or a formally delegated specialist recheck — lifts it"
}

// canSettleReset reports whether the record is a formal review that can
// settle a design reset, judged by the one shared shape rule.
func canSettleReset(r *Review) bool {
	switch r.Decision {
	case "approve", "changes", "wait":
	default:
		return false
	}
	return SettleResetRefusal(r.Kind, r.Object, r.Assigned, r.Scope) == ""
}

// resetLift is one standing settlement of a design reset: the formal review
// that settled it and the invitation round its review unit answered — zero
// for an independent default re-review, which judged the whole history it
// received.
type resetLift struct {
	review *Review
	inv    int
}

// resetSettlements replays the gating history one review unit at a time
// and returns, per reset finding, the formal review whose settlement
// currently stands. The same unit's hold — a reviewer restating the reset
// open — stands over a co-member's settlement, and a later open statement,
// from a reviewer or the Lead's reset record, clears the settlement again.
//
// A settlement answering an invitation stands only while every Lead
// progress record on the same reset predates that invitation: the unit
// judged the invitation-time snapshot, so progress the Lead recorded after
// the invitation is evidence the settling reviewers never saw, and their
// older conclusions cannot lift the updated reset. Progress on a different
// reset leaves this settlement untouched, and an independent re-review —
// which judged the progress record itself — settles on top of it as
// before.
func resetSettlements(rounds []Review) map[string]resetLift {
	lifts := map[string]resetLift{}
	replayUnits(rounds, func(rs []Review) {
		settled := map[string]resetLift{}
		held := map[string]bool{}
		for i := range rs {
			r := &rs[i]
			for _, f := range r.Findings {
				if f.Severity != SeverityReset || f.ID == "" {
					continue
				}
				if f.Status == StatusResolved || f.Status == StatusOverturned {
					if canSettleReset(r) {
						settled[f.ID] = resetLift{review: r, inv: r.Invite}
					}
					continue
				}
				held[f.ID] = true
			}
		}
		for id, l := range settled {
			if held[id] {
				continue
			}
			lifts[id] = l
		}
		for id := range held {
			delete(lifts, id)
		}
	})
	progress := map[string]int{}
	for i := range rounds {
		r := rounds[i]
		if r.Decision != DecisionReset {
			continue
		}
		for _, f := range r.Findings {
			if f.Severity == SeverityReset && f.ID != "" && r.Round > progress[f.ID] {
				progress[f.ID] = r.Round
			}
		}
	}
	for id, l := range lifts {
		if l.inv > 0 && progress[id] >= l.inv {
			delete(lifts, id)
		}
	}
	return lifts
}

// StandingResets names the design resets the recorded history leaves
// standing, sorted by tracker ID: every reset finding the gating replay
// tracks that is still open, or whose settlement the replay no longer
// holds — a settlement applies only while no Lead progress on the same
// reset postdates the invitation it answered, and only a formal review of
// the settling shape lifts a reset at all. The hard-stop streak counts
// exactly this set, so the breaker and the delivery gate read one history
// through one replay and can never diverge over a stale conclusion.
func StandingResets(rounds []Review) []string {
	state := ReplayFindings(Gating(rounds))
	lifts := resetSettlements(Gating(rounds))
	ids := make([]string, 0, len(state))
	for id, f := range state {
		if f.Severity == SeverityReset && (f.Status == StatusOpen || lifts[id].review == nil) {
			ids = append(ids, id)
		}
	}
	SortFindingIDs(ids)
	return ids
}

// UnsettledResets names the design resets whose settlement does not apply
// to a delivery of the exact candidate head on baseline at issue version
// digest, carrying each reset's original tracker ID, title and detail —
// the shared query the Team and the Server run against the current version
// before review and delivery. A reset still open is not listed here: the
// unresolved-findings rule already names it, with the same ID. A listed
// reset was settled, but the settlement binds another candidate or issue
// version, or the Lead's progress on the same reset postdates the settling
// reviewers' snapshot — so the next reviewer can pick the original ID up,
// state this round's basis, and settle it again on the work actually
// delivered. Sorted by tracker ID.
func UnsettledResets(rounds []Review, head, base, digest string) []Finding {
	state := ReplayFindings(Gating(rounds))
	lifts := resetSettlements(Gating(rounds))
	ids := make([]string, 0, len(state))
	for id := range state {
		if state[id].Severity == SeverityReset {
			ids = append(ids, id)
		}
	}
	SortFindingIDs(ids)
	var stale []Finding
	for _, id := range ids {
		if state[id].Status == StatusOpen {
			continue
		}
		l := lifts[id]
		if l.review == nil || l.review.Head != head || l.review.Base != base || l.review.Digest != digest {
			stale = append(stale, state[id])
		}
	}
	return stale
}
