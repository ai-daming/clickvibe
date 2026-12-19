package protocol

// The review contract shared by the Team and the Server: one formal
// conclusion's record, the tracked finding it states, and the replay that
// turns a round history into each finding's latest judgment. Both sides
// validate approvals against the same replay, so neither a reviewer nor a
// delivery can silence, downgrade or forge its way past an unresolved
// blocker or evidence gap. Suggestions never block.

import (
	"errors"
	"fmt"
	"sort"
	"strings"
)

// Finding severities separate what the Lead must treat differently: a
// blocker must be resolved before an approval, a suggestion never blocks,
// and a gap is a matter the reviewer could not judge for lack of evidence.
const (
	SeverityBlocker    = "blocker"
	SeveritySuggestion = "suggestion"
	SeverityGap        = "gap"
)

// Finding statuses are one finding's latest judgment: open until a reviewer
// states otherwise, resolved when the fix is independently confirmed, and
// overturned when evidence shows the original judgment was wrong. Silence
// never changes a status.
const (
	StatusOpen       = "open"
	StatusResolved   = "resolved"
	StatusOverturned = "overturned"
)

// A Finding is one tracked review finding. ID is assigned by the program
// when the finding is first reported and stays its identity across rounds
// and reviewers: a later reviewer references the ID to state what became of
// it, and a finding nobody mentions stays open. Severity separates what the
// Lead must treat differently; Status is the latest judgment, always backed
// by Basis — the evidence this round's judgment rests on. Severity is bound
// to the finding's identity when it is first recorded and is never updated
// by a later reference, so a blocker cannot be restated into a suggestion
// to sneak past an approval; overturning it — with this round's basis — is
// the way to retire a wrong judgment.
type Finding struct {
	ID       string `json:"id,omitempty"`
	Severity string `json:"severity"` // blocker, suggestion, gap
	Title    string `json:"title"`
	Detail   string `json:"detail,omitempty"` // location, trigger, impact, reproduction basis
	Status   string `json:"status,omitempty"` // open, resolved, overturned
	Basis    string `json:"basis,omitempty"`
}

// Validate checks one finding's contract: a known severity, a stated
// subject, and — because resolving or overturning a finding is itself a
// judgment — the basis behind either.
func (f Finding) Validate() error {
	switch f.Severity {
	case SeverityBlocker, SeveritySuggestion, SeverityGap:
	default:
		return fmt.Errorf("severity %q is not blocker, suggestion or gap", f.Severity)
	}
	if strings.TrimSpace(f.Title) == "" {
		return errors.New("a finding needs a title")
	}
	switch f.Status {
	case "", StatusOpen, StatusResolved, StatusOverturned:
	default:
		return fmt.Errorf("status %q is not open, resolved or overturned", f.Status)
	}
	if (f.Status == StatusResolved || f.Status == StatusOverturned) && strings.TrimSpace(f.Basis) == "" {
		return fmt.Errorf("a %s finding needs the basis it was judged on", f.Status)
	}
	return nil
}

type Review struct {
	Decision string `json:"decision"` // approve, changes, wait
	Message  string `json:"message"`
	Head     string `json:"head"`
	Base     string `json:"base"`
	Digest   string `json:"digest"`
	// The structured review contract. The program binds the objective
	// facts — the round number, the reviewer identity, the guidance version
	// the judgment ran under, and the candidate, baseline and issue version
	// — while the reviewer states the judgment itself: what it reviewed,
	// the acceptance situation, the verification basis, the architecture
	// judgment and the tracked findings. Everything here is optional so
	// minimal decisions and older teams keep working; the review-record
	// endpoint enforces the complete contract.
	Round        int       `json:"round,omitempty"`         // program-assigned per-issue sequence
	Reviewer     string    `json:"reviewer,omitempty"`      // specialist ID or builtin
	Member       string    `json:"member,omitempty"`        // team member id that made this record
	Guidance     string    `json:"guidance,omitempty"`      // content version of the guidance in force
	Scope        string    `json:"scope,omitempty"`         // what this review actually covered
	Acceptance   string    `json:"acceptance,omitempty"`    // acceptance situation against the requirements
	Object       string    `json:"object,omitempty"`        // reviewed object when no Git diff names it; an approval naming one is a partial pass and never publishes the candidate
	ObjectDigest string    `json:"object_digest,omitempty"` // content digest of that object
	Evidence     string    `json:"evidence,omitempty"`      // verification basis
	Architecture string    `json:"architecture,omitempty"`  // architecture judgment
	Findings     []Finding `json:"findings,omitempty"`      // this round's judgments
}

// Validate checks one formal review record's completeness: a real decision
// with a stated conclusion, the program-bound identity and round, findings
// that carry their own contract and reference each tracker ID once, and —
// for a full candidate approval — no unresolved blockers or evidence gaps.
// An approval naming an object is a partial pass of that object: the
// unresolved-finding gate does not apply to it, and delivery refuses an
// object round outright, so it can never publish the candidate. It applies
// to records written while a run is live; delivered results from older
// teams are checked by the delivery gates instead.
func (r Review) Validate() error {
	switch r.Decision {
	case "approve", "changes", "wait":
	default:
		return fmt.Errorf("decision %q is not approve, changes or wait", r.Decision)
	}
	if strings.TrimSpace(r.Message) == "" {
		return errors.New("a review record needs the reviewer's conclusion")
	}
	if r.Round < 1 {
		return errors.New("a review record needs its program-assigned round")
	}
	if r.Reviewer == "" || r.Guidance == "" {
		return errors.New("a review record needs the reviewer identity and the guidance version in force")
	}
	if r.ObjectDigest != "" && r.Object == "" {
		return errors.New("an object digest needs the object it digests")
	}
	if r.Object != "" && r.ObjectDigest == "" {
		return errors.New("a reviewed object binds the content digest it was judged at")
	}
	seen := map[string]bool{}
	for i := range r.Findings {
		if err := r.Findings[i].Validate(); err != nil {
			return fmt.Errorf("finding %d: %w", i+1, err)
		}
		f := r.Findings[i]
		if f.ID != "" {
			if seen[f.ID] {
				return fmt.Errorf("finding %q is stated more than once in this record; state each tracked finding once", f.ID)
			}
			seen[f.ID] = true
		}
		if r.Object == "" && r.Decision == "approve" && (f.Severity == SeverityBlocker || f.Severity == SeverityGap) && (f.Status == "" || f.Status == StatusOpen) {
			return fmt.Errorf("an approval cannot stand on the unresolved %s finding %q", f.Severity, f.Title)
		}
	}
	return nil
}

// ReplayFindings reconstructs the finding tracker from a round history:
// each finding's latest stated status wins, so a resolved or overturned
// judgment from a later round — this claim or a previous one — is what the
// next reviewer sees. Findings nobody ever mentioned stay open. A later
// reference updates only what it states; the severity the finding was first
// recorded with stays, so no restatement can downgrade it.
func ReplayFindings(rounds []Review) map[string]Finding {
	state := map[string]Finding{}
	for _, r := range rounds {
		for _, f := range r.Findings {
			if f.ID == "" {
				continue
			}
			applyJudgment(state, f.ID, f)
		}
	}
	return state
}

// applyJudgment is the one update rule both replays share: a finding whose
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

// UnresolvedFindings replays the recorded rounds, applies this round's own
// judgments on top — a stated reference carries its finding forward, a new
// finding enters the tracker — and returns every blocker or evidence gap
// whose replayed judgment is still open, sorted by tracker ID. Stating a
// known finding as still open keeps it unresolved: only resolved or
// overturned with this round's basis closes it, and a restated severity
// never downgrades the original one. Suggestions never appear; they do not
// block.
func UnresolvedFindings(rounds []Review, stated []Finding) []Finding {
	state := ReplayFindings(rounds)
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
		if f.Status == StatusOpen && (f.Severity == SeverityBlocker || f.Severity == SeverityGap) {
			open = append(open, f)
		}
	}
	return open
}

// ValidateFindingRefs checks that every finding reference names an ID the
// recorded history tracks: a fabricated, stale or mistyped ID can neither
// restate nor close someone else's finding, and a new finding omits the ID.
func ValidateFindingRefs(rounds []Review, stated []Finding) error {
	tracked := ReplayFindings(rounds)
	for _, f := range stated {
		if f.ID == "" {
			continue
		}
		if _, ok := tracked[f.ID]; !ok {
			return fmt.Errorf("unknown finding %q: judge the ids the recorded history holds, or omit the id for a new finding", f.ID)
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
