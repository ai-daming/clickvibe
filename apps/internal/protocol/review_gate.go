package protocol

// The gating half of the review contract. Everything here is a pure
// function over the recorded rounds, so the Team and the Server recompute
// exactly the same rule from the same history: the replay that turns a
// round history into each finding's latest judgment, the snapshot a
// conclusion of one invitation judges against, and the delivery rule that
// decides what can publish a candidate. Consult conclusions inform the Lead
// but never gate; invitation events organize a batch and state no judgment,
// so they are inert in every replay.

import (
	"fmt"
	"sort"
	"strings"
)

// InvitationOf returns the invitation event recorded at the given round, or
// nil when that round holds no invitation: a conclusion can only answer an
// invitation the history actually records.
func InvitationOf(rounds []Review, round int) *Review {
	if round < 1 || round > len(rounds) {
		return nil
	}
	r := &rounds[round-1]
	if r.Decision != DecisionInvite || r.Round != round {
		return nil
	}
	return r
}

// SnapshotBefore returns the history a record answering invitation round
// inv judged against: everything recorded before that invitation. The
// reviewers of one invitation all judge this same snapshot — a conclusion
// of theirs is gated against it, never against a co-member's conclusion
// that landed after the invitation. inv of zero (no invitation) returns
// nil: the caller gates against the full history it holds.
func SnapshotBefore(rounds []Review, inv int) []Review {
	if inv < 1 || inv > len(rounds) {
		return nil
	}
	return rounds[:inv-1]
}

// Gating returns the conclusions whose judgments gate approvals and
// delivery: consult rounds inform the Lead but never gate, so their
// findings never block a delivery, an approval need not answer them, and
// only a formal judgment can retire one of their findings for gating
// purposes. Invitation events bind the review organization and state no
// judgment, so they never enter the gate.
func Gating(rounds []Review) []Review {
	out := make([]Review, 0, len(rounds))
	for _, r := range rounds {
		if r.Kind != KindConsult && r.Decision != DecisionInvite {
			out = append(out, r)
		}
	}
	return out
}

// UnresolvedGating replays the gating history, applies this round's own
// judgments on top, and returns every blocker, evidence gap or design reset
// whose replayed judgment is still open. Consult rounds never enter the
// replay: their findings stay advisory in the history, a consult judgment
// can never close a formal finding, and a consult approval is not gated at
// all. A formal round that restates a consult-origin finding asserts it
// formally, and from that round on it gates like any formal finding.
func UnresolvedGating(rounds []Review, stated []Finding) []Finding {
	return UnresolvedForReview("", "", rounds, stated)
}

// gatesApproval is the one severity rule by review kind: whether an
// approval of this kind must settle a finding of this severity to stand.
// A blocker or an evidence gap binds every formal approval; a design reset
// binds only the complete-candidate delivery review — a specialist approves
// its own scope and is never required to adjudicate another reviewer's
// systemic finding, though a formally delegated recheck may settle one.
// Consult conclusions and partial object passes gate on nothing at all.
func gatesApproval(kind, severity string) bool {
	switch severity {
	case SeverityBlocker, SeverityGap:
		return true
	case SeverityReset:
		return kind == ""
	}
	return false
}

// UnresolvedForReview is the shared rule the Server and the Team gate
// approvals with: it replays the recorded history, applies this round's own
// judgments on top, and returns the open findings an approving record of
// this review kind must answer — a consult conclusion gates on nothing, a
// partial pass of an object never gates the candidate, a formal specialist
// answers the snapshot's open blockers and evidence gaps, and the
// complete-candidate delivery review answers every open blocker, gap and
// design reset. Stating a known finding as still open keeps it unresolved:
// only resolved or overturned with this round's basis closes it, and a
// restated severity never downgrades the original one. Suggestions never
// appear; they do not block.
func UnresolvedForReview(kind, object string, rounds []Review, stated []Finding) []Finding {
	if kind == KindConsult || object != "" {
		return nil
	}
	state := ReplayFindings(Gating(rounds))
	for i, f := range stated {
		key := f.ID
		if key == "" {
			key = fmt.Sprintf("\x00new%d", i)
		}
		applyJudgment(state, key, f)
	}
	ids := make([]string, 0, len(state))
	for id := range state {
		ids = append(ids, id)
	}
	SortFindingIDs(ids)
	var open []Finding
	for _, id := range ids {
		f := state[id]
		if f.Status == StatusOpen && gatesApproval(kind, f.Severity) {
			open = append(open, f)
		}
	}
	return open
}

// replayUnits walks the recorded history one review unit at a time, in
// order: a default conclusion and a design-reset record are a unit of
// their own, the conclusions answering one invitation arrive together as
// one unit, and invitation events organize the review without judging it,
// so they yield no unit. Both replays — the finding tracker and the reset
// settlements — share this walker, so they read one history the same way.
func replayUnits(rounds []Review, apply func([]Review)) {
	applied := map[int]bool{}
	for i := range rounds {
		r := rounds[i]
		switch {
		case r.Decision == DecisionInvite:
			// An invitation organizes; it never judges.
		case r.Invite == 0:
			apply([]Review{r})
		case !applied[r.Invite]:
			applied[r.Invite] = true
			var rs []Review
			for j := i; j < len(rounds); j++ {
				if rounds[j].Invite == r.Invite {
					rs = append(rs, rounds[j])
				}
			}
			apply(rs)
		}
	}
}

// ReviewUnits splits the recorded history into the independent review units
// the replays read, in order: a default conclusion and a design-reset record
// are a unit of their own, the conclusions answering one invitation arrive
// together as one unit, and invitation events organize the review without
// judging it, so they yield no unit. The hard-stop counters share this
// split, so a streak counts exactly what the gate replays: one invitation's
// rejections are one rejected round, never two.
func ReviewUnits(rounds []Review) [][]Review {
	var units [][]Review
	replayUnits(rounds, func(rs []Review) { units = append(units, rs) })
	return units
}

// ReplayFindings reconstructs the finding tracker from a round history:
// each finding's latest stated judgment wins, so a resolved or overturned
// judgment from a later round — this claim or a previous one — is what the
// next reviewer sees. Findings nobody ever mentioned stay open. A later
// reference updates only what it states; the severity the finding was first
// recorded with stays, so no restatement can downgrade it.
//
// Judgments apply one review unit at a time, in history order. The
// conclusions answering one invitation all judged the same snapshot, so a
// disagreement inside the unit keeps the finding open — one member's
// resolved never cancels another member's open — until an independent
// re-review outside the unit judges it with this round's basis. Invitation
// events bind the organization and state no judgment, so they never enter
// the replay.
func ReplayFindings(rounds []Review) map[string]Finding {
	state := map[string]Finding{}
	replayUnits(rounds, func(rs []Review) { applyUnit(state, rs) })
	return state
}

// applyUnit applies one review unit's judgments to the tracker: every
// stated judgment updates its finding, and a disagreement inside the unit —
// one member stating the finding open while another retires it — keeps the
// finding open, with the open judgment's own wording and basis.
func applyUnit(state map[string]Finding, rs []Review) {
	opens := map[string]Finding{}
	for _, r := range rs {
		for _, f := range r.Findings {
			if f.ID == "" {
				continue
			}
			if f.Status == "" || f.Status == StatusOpen {
				opens[f.ID] = f
			}
			applyJudgment(state, f.ID, f)
		}
	}
	for id, f := range opens {
		if cur, ok := state[id]; ok && cur.Status != StatusOpen {
			open := f
			open.Status = StatusOpen
			state[id] = open
		}
	}
}

// applyJudgment is the finding tracker's update rule: a finding whose
// judgment was never recorded enters the tracker open, and a later judgment
// carries the same finding forward, updating only what this round stated.
// The severity the finding was first recorded with never changes, so no
// restatement can downgrade it. key is the tracker entry the judgment
// updates; a stated finding without an ID is judged under a synthetic key
// and keeps its empty ID.
func applyJudgment(state map[string]Finding, key string, f Finding) {
	if f.Status == "" {
		f.Status = StatusOpen
	}
	prev, ok := state[key]
	if !ok {
		state[key] = f
		return
	}
	next := prev
	if f.Status != "" {
		next.Status = f.Status
	}
	if f.Basis != "" {
		next.Basis = f.Basis
	}
	if f.Title != "" {
		next.Title = f.Title
	}
	if f.Detail != "" {
		next.Detail = f.Detail
	}
	state[key] = next
}

// UnresolvedFindings replays the gating rounds and returns every blocker,
// evidence gap or design reset whose replayed judgment is still open,
// sorted by tracker ID — the complete-candidate gate the delivery rule
// replays.
func UnresolvedFindings(rounds []Review, stated []Finding) []Finding {
	return UnresolvedForReview("", "", rounds, stated)
}

// ValidateFindingRefs checks that every finding reference names an ID the
// recorded history tracks: a fabricated, stale or mistyped ID can neither
// restate nor close someone else's finding. The refusal names the item and
// the legal correction: a new finding omits the ID, and never-filed fixed
// background material belongs in the record's evidence, not in an invented ID.
func ValidateFindingRefs(rounds []Review, stated []Finding) error {
	tracked := ReplayFindings(rounds)
	for i, f := range stated {
		if f.ID == "" {
			continue
		}
		if _, ok := tracked[f.ID]; !ok {
			return fmt.Errorf("finding %d (%s): unknown finding %q: judge an id the recorded history holds, or omit the id for a new finding; never-filed fixed background belongs in the evidence, not an invented id", i+1, f.Title, f.ID)
		}
	}
	return nil
}

// NextFindingID continues the per-issue tracker numbering across rounds,
// claims and reviewers: the highest F-number ever recorded, plus one.
func NextFindingID(rounds []Review) string {
	max := 0
	for _, r := range rounds {
		for _, f := range r.Findings {
			var n int
			if _, err := fmt.Sscanf(f.ID, "F%d", &n); err == nil && n > max {
				max = n
			}
		}
	}
	return fmt.Sprintf("F%d", max+1)
}

// SortFindingIDs orders tracker IDs by their number so F10 follows F9;
// unknown shapes keep a stable, deterministic tail.
func SortFindingIDs(ids []string) {
	nums := make(map[string]int, len(ids))
	for _, id := range ids {
		var n int
		if cnt, _ := fmt.Sscanf(id, "F%d", &n); cnt == 1 && n > 0 {
			nums[id] = n
		} else {
			nums[id] = -1
		}
	}
	sort.Slice(ids, func(i, j int) bool {
		a, b := ids[i], ids[j]
		if nums[a] != nums[b] {
			return nums[a] < nums[b]
		}
		return a < b
	})
}

// FormatFindings names findings for a diagnosis: the tracker ID when one is
// bound, always the title.
func FormatFindings(fs []Finding) string {
	parts := make([]string, len(fs))
	for i, f := range fs {
		if f.ID != "" {
			parts[i] = f.ID + " (" + f.Title + ")"
			continue
		}
		parts[i] = "(" + f.Title + ")"
	}
	return strings.Join(parts, ", ")
}

func shortSHA(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	if s == "" {
		return "none"
	}
	return s
}

// InvitedDelivery lists the member ids an invitation commissioned for the
// complete-candidate review — the assignments without an organizational
// kind. Specialist and consult assignments never open a delivery review:
// a specialist scope gates through its own rule and consult never gates.
func InvitedDelivery(inv *Review) []string {
	if inv == nil {
		return nil
	}
	var out []string
	for _, a := range inv.Assignments {
		if a.Kind == "" {
			out = append(out, a.Member)
		}
	}
	return out
}

// DeliveryReadiness replays the recorded history and reports whether a full
// delivery of the candidate (head on baseline at issue version digest) can
// stand on it, and which recorded round would publish. The rule, recomputed
// the same way by the Team and by the Server:
//
//   - the latest delivery review must approve the complete candidate. The
//     latest record that opens or states a complete-candidate review decides:
//     a delivery-kind invitation recorded after an approval opens a review
//     that must conclude — whatever answered it so far stands as one unit,
//     and the members that have not concluded are missing votes, so a
//     pending group is never published over by the approval it supersedes.
//     Within one review unit — the conclusions answering one invitation — the
//     invited delivery reviewers stand together: any member's changes or
//     wait vetoes what the others approved, however brief the verdict and
//     whichever side of the approvals it lands on, a member that never
//     concluded is a missing vote, and with two or more delivery reviewers
//     invited the unit stands on at least two approvals of the complete
//     candidate. A single invited reviewer — like the default reviewer with
//     no invitation at all — keeps the old single-approval rule. A later
//     independent re-review (a new unit or the default single reviewer)
//     supersedes the unit again. A partial pass of an object never
//     publishes.
//   - the publishing approval must bind exactly this candidate, baseline and
//     issue version: a prior approval of other work is never reused.
//   - every formal scope the Lead invited specialists for — the latest
//     invitation per scope and object binding — must be satisfied: each
//     specialist commissioned for that scope approves the bound content, so
//     any formal veto or missing vote keeps the scope unmet. An object
//     review never substitutes for a Git scope, and re-inviting a scope
//     demands a fresh approval of it.
//   - no formal blocker or evidence gap may remain open; a same-unit
//     disagreement keeps the finding open until an independent re-review
//     resolves or overturns it with basis.
//   - no design reset may stand unsettled on the candidate being delivered.
//     A reset — a formal review's reset finding or the Lead's reset record —
//     blocks every delivery and is never silenced by other reviewers'
//     approvals; only a formal review settles it — the complete candidate's
//     delivery review, or a formally delegated specialist recheck with this
//     round's basis — and the settlement binds exactly the candidate and
//     issue version that review judged, so reworked work needs a fresh
//     settlement of its own.
//
// Consult conclusions never appear in this rule. The returned reasons name
// what blocks; nil means the history supports publishing pub.
func DeliveryReadiness(rounds []Review, head, base, digest string) (Review, []string) {
	last := Review{}
	found := false
	for i := range rounds {
		r := rounds[i]
		switch {
		case r.Kind == "" && r.Decision != DecisionInvite && r.Decision != DecisionReset:
			last, found = r, true
		case r.Decision == DecisionInvite && len(InvitedDelivery(&r)) > 0:
			last, found = r, true
		}
	}
	if !found {
		return Review{}, []string{"no delivery review of the complete candidate is recorded yet"}
	}
	var reasons []string
	pub := Review{}
	unit := last.Invite
	if last.Decision == DecisionInvite {
		// The invitation opens the unit its conclusions join: the approval
		// recorded before it is superseded, whatever answered so far stands
		// as one unit, and everyone invited who has not concluded is a
		// missing vote — an invitation nobody answered yet is reported as
		// such, never silently covered by the approval it displaced.
		unit = last.Round
	}
	if unit > 0 {
		// One invitation, one verdict: the unit's full-candidate approvals
		// are what can publish, and the invited delivery reviewers stand or
		// fall together — the verdict of one is never offset by another's.
		inv := InvitationOf(rounds, unit)
		if inv == nil {
			return Review{}, []string{fmt.Sprintf("the delivery conclusions answer invitation round %d, but no invitation event with that round is recorded; the review organization must live in the recorded history before anything can publish", unit)}
		}
		invited := InvitedDelivery(inv)
		concluded := map[string]bool{}
		for _, r := range rounds {
			if r.Invite != unit || r.Kind != "" {
				continue
			}
			concluded[r.Member] = true
			switch {
			case r.Decision != "approve":
				reasons = append(reasons, fmt.Sprintf("review round %d (%s) belongs to the same invitation as the approvals; a reviewer's %s within a review is not offset by other reviewers' approvals — an independent re-review decides", r.Round, r.Decision, r.Decision))
			case r.Object != "":
				reasons = append(reasons, fmt.Sprintf("review round %d approved object %q within the same invitation; a partial pass of an object never publishes the candidate", r.Round, r.Object))
			case r.Round > pub.Round:
				pub = r
			}
		}
		for _, m := range invited {
			if !concluded[m] {
				reasons = append(reasons, fmt.Sprintf("member %q was invited to review at round %d and has not concluded yet; a missing vote cannot stand behind a delivery", m, unit))
			}
		}
		if pub.Round == 0 && len(reasons) == 0 {
			reasons = append(reasons, fmt.Sprintf("the invitation at round %d never received a full-candidate approval", unit))
		}
	} else {
		switch {
		case last.Decision != "approve":
			reasons = append(reasons, fmt.Sprintf("any earlier approval is superseded by round %d (%s); the latest delivery conclusion must approve the complete candidate", last.Round, last.Decision))
		case last.Object != "":
			reasons = append(reasons, fmt.Sprintf("any earlier approval is superseded by round %d, a partial pass of object %q that never publishes the candidate", last.Round, last.Object))
		default:
			pub = last
		}
	}
	if pub.Round > 0 && (pub.Head != head || pub.Base != base || pub.Digest != digest) {
		reasons = append(reasons, fmt.Sprintf("the approval that stands (round %d) binds candidate %s on baseline %s at issue version %s, not the candidate now being delivered (%s on %s at %s); a prior approval is never reused for other work",
			pub.Round, shortSHA(pub.Head), shortSHA(pub.Base), shortSHA(pub.Digest), shortSHA(head), shortSHA(base), shortSHA(digest)))
	}
	reasons = append(reasons, unmetScopes(rounds, head, base, digest)...)
	if open := UnresolvedGating(rounds, nil); len(open) > 0 {
		reasons = append(reasons, fmt.Sprintf("unresolved findings %s", FormatFindings(open)))
	}
	if stale := UnsettledResets(rounds, head, base, digest); len(stale) > 0 {
		reasons = append(reasons, fmt.Sprintf("the design reset %s stands unsettled on the candidate being delivered (%s on %s at %s): a settlement applies only on the candidate the settling review bound, so a formal review — of the complete candidate or a formally delegated specialist recheck — settles it here",
			FormatFindings(stale), shortSHA(head), shortSHA(base), shortSHA(digest)))
	}
	if len(reasons) > 0 {
		return Review{}, reasons
	}
	return pub, nil
}

// scopeRequirement is one formal scope the Lead invited specialists for:
// the scope text, the object binding it was invited at, and the specialist
// members the latest invitation for that pair commissioned — all of whom
// must approve the bound content. Requirement identity is the scope text,
// so a renamed or narrowed re-invitation opens a new requirement and can
// never silently retire the old one, and re-organizing the roster never
// deletes a requirement: only a fresh approval retires it.
type scopeRequirement struct {
	scope, object, objDigest string
	round                    int
	members                  []string
}

// unmetScopes names every invited formal scope whose latest invitation has
// specialist approvals outstanding. A Git-candidate scope is satisfied when
// every specialist invited for it answers that invitation with an approval
// bound to exactly the candidate, baseline and issue version being
// delivered; an object scope, when every invited specialist approves the
// invited content digest at this issue version — an object review never
// substitutes for a Git scope. Any formal veto or missing vote leaves the
// scope unmet, and replacing or re-inviting a reviewer always demands a
// fresh approval.
func unmetScopes(rounds []Review, head, base, digest string) []string {
	var reqs []scopeRequirement
	index := map[string]int{}
	for _, r := range rounds {
		if r.Decision != DecisionInvite {
			continue
		}
		scopes := map[string][]string{}
		var order []string
		for _, a := range r.Assignments {
			if a.Kind != KindSpecialist || strings.TrimSpace(a.Scope) == "" {
				continue
			}
			if _, ok := scopes[a.Scope]; !ok {
				order = append(order, a.Scope)
			}
			scopes[a.Scope] = append(scopes[a.Scope], a.Member)
		}
		for _, scope := range order {
			key := scope + "\x00" + r.Object
			req := scopeRequirement{scope: scope, object: r.Object, objDigest: r.ObjectDigest, round: r.Round, members: scopes[scope]}
			if i, ok := index[key]; ok {
				// The latest invitation for this scope and object binding
				// holds the requirement.
				reqs[i] = req
				continue
			}
			index[key] = len(reqs)
			reqs = append(reqs, req)
		}
	}
	approved := make([]map[string]bool, len(reqs))
	for i := range approved {
		approved[i] = map[string]bool{}
	}
	for _, r := range rounds {
		if r.Kind != KindSpecialist || r.Decision != "approve" {
			continue
		}
		for i, req := range reqs {
			if r.Invite != req.round || r.Assigned != req.scope || r.Object != req.object || approved[i][r.Member] {
				continue
			}
			commissioned := false
			for _, m := range req.members {
				if m == r.Member {
					commissioned = true
					break
				}
			}
			if !commissioned {
				continue
			}
			if req.object == "" {
				if r.Head == head && r.Base == base && r.Digest == digest {
					approved[i][r.Member] = true
				}
				continue
			}
			if r.ObjectDigest != "" && r.ObjectDigest == req.objDigest && r.Digest == digest {
				approved[i][r.Member] = true
			}
		}
	}
	var reasons []string
	for i, req := range reqs {
		if len(approved[i]) == len(req.members) {
			continue
		}
		var missing []string
		for _, m := range req.members {
			if !approved[i][m] {
				missing = append(missing, fmt.Sprintf("%q", m))
			}
		}
		if req.object == "" {
			reasons = append(reasons, fmt.Sprintf("the formal scope %q invited at round %d still awaits a specialist approval of the candidate being delivered from %s", req.scope, req.round, strings.Join(missing, ", ")))
		} else {
			reasons = append(reasons, fmt.Sprintf("the formal scope %q for object %q (content %s) invited at round %d still awaits a specialist approval of that content from %s", req.scope, req.object, shortSHA(req.objDigest), req.round, strings.Join(missing, ", ")))
		}
	}
	return reasons
}
