package protocol

import "time"

// Shared runtime and usage display skeleton (issue #832).
//
// These types pin the optional wire contract the issue list, the dependency
// graph and the team detail view share for provable time, model and
// reported usage. Every field follows one rule — a fact that cannot be
// proven stays absent or explicitly marked missing, never zero, never
// guessed from the nearest provable value, and never split or averaged
// across members.
//
// Facts are reused, not duplicated: issue totals keep Item.RunSeconds /
// Item.RunStartedAt and decision.RunSeconds as their only writers; per-launch
// identity reuses JournalUsageLaunch; usage counts, token sums, costs and
// drill-down facts reuse UsageRow / UsageDetail / UsageReport (#645); and a
// displayable "current" model exists only where a live snapshot proves it.

// Start evidence classes for a round's first real execution start.
const (
	// StartTeam marks a start proven by the Team's recorded start event
	// (Agent "team", Role "system", Kind "start") — the authoritative start
	// fact for a Lead-driven round. A claim admission or the Runner's own
	// start event alone is never a Team start fact.
	StartTeam = "team-start"
	// StartQueue marks a merge-queue verification round, which executes
	// mechanically from its dispatch lease without a Lead start event.
	StartQueue = "queue-verification"
)

// Why a start is not shown. Missing is a stated reason, never a fabricated
// zero instant.
const (
	// StartMissingUnstarted: no execution phase was entered (still starting,
	// or closed before any execution start).
	StartMissingUnstarted = "unstarted"
	// StartMissingUnproven: execution happened, but no start fact survived
	// (for example a legacy round recorded before start events existed, or
	// a Runner start that never reached a Team start).
	StartMissingUnproven = "unproven"
	// StartMissingArchive: the archive scope could not be read, so neither a
	// start nor its absence can be proven. Partial archive failures stay
	// visible as LogGap entries and never read as unstarted.
	StartMissingArchive = "archive-unreadable"
)

// FirstStart is one round's provable first start. Either it is present on
// the container or the container's StartMissing reason is set; both absent
// is an incomplete projection, never rendered as a time.
type FirstStart struct {
	// StartedAt is the start instant, RFC 3339 in JSON.
	StartedAt time.Time `json:"started_at"`
	// Kind is StartTeam or StartQueue — which evidence class proved the
	// start, so claim admission, Runner launch and re-execution rounds
	// stay distinguishable.
	Kind string `json:"kind"`
	// Session is the non-secret run marker (RunSession of the claim) of
	// the run the start fact belongs to when proven. It is an association,
	// never a claim credential.
	Session string `json:"session,omitempty"`
}

// LatestModel names the model of one member's requests, with the source
// that proves it. A missing report never reads as a model fact: without a
// provable model there is no LatestModel at all, and a last-reported model
// is never presented as the current one — only a snapshot can confirm
// "current".
const (
	// ModelSourceReported: the newest usage fact this member actually
	// reported. Historical, never claimed current.
	ModelSourceReported = "last-reported"
	// ModelSourceSnapshot: the live snapshot observed this model in use.
	// Only this source may be displayed as the current model.
	ModelSourceSnapshot = "snapshot"
)

// LatestModel is one provable model observation. Source decides whether it
// may read as current (snapshot) or only as the most recent reported fact.
type LatestModel struct {
	Model    string `json:"model"`
	Provider string `json:"provider,omitempty"`
	// Source is ModelSourceReported or ModelSourceSnapshot.
	Source string `json:"source"`
	// OccurredAt is when the proving fact was observed, RFC 3339 in JSON.
	// Empty when the source carries no timestamp (a snapshot without one).
	OccurredAt string `json:"occurred_at,omitempty"`
	// Session and Instance associate the model fact with one run when that
	// association is proven — the snapshot's run or the run the cited
	// usage/launch record belongs to. Empty means unproven, never inferred.
	Session  string `json:"session,omitempty"`
	Instance string `json:"instance,omitempty"`
}

// RunFacts is one run round's display skeleton. Session is the existing
// non-secret run marker from Event/JournalSummary; Instance is the run
// instance JournalSummary records when available. Neither is a new
// identifier and no claim credential is exposed.
type RunFacts struct {
	Session  string `json:"session,omitempty"`
	Instance string `json:"instance,omitempty"`
	// Start is the round's provable first start; nil together with an
	// empty StartMissing is an incomplete projection, never rendered.
	Start *FirstStart `json:"start,omitempty"`
	// StartMissing is a StartMissing* reason when no start fact exists.
	StartMissing string `json:"start_missing,omitempty"`
	// Seconds is the round's actually-executing time in whole seconds,
	// measured at settlement or as of this response for an unsettled lease.
	// Nil means not provable; a non-nil zero is a measured zero.
	// The decision record and the live lease stay the only timing facts.
	Seconds *int `json:"seconds,omitempty"`
}

// UsageSummary is one compact scoped usage total for display (the issue
// list card, a member's cumulative row). It embeds the existing UsageRow
// count, token and cost shape so those facts are not redefined; dimension
// fields stay empty because the enclosing object names the scope. Requests
// are deduplicated before summing (one request never counts twice) and a
// member's total is never averaged or split onto another member.
//
// Absent token sums stay nil (unknown, never zero); an explicit zero stays
// a zero. Gaps lists bounded archive scopes that could not be read, so a
// partial read is never served as a complete zero.
type UsageSummary struct {
	UsageRow
	Gaps []LogGap `json:"gaps,omitempty"`
}

// MemberFacts is one actual member instance's cumulative display skeleton,
// keyed by (session, member id) exactly like the collaboration view —
// same-named members of different runs stay separate. Usage traces back
// through UsageReport details to the archived per-request facts; nothing
// here averages, splits or re-counts another member's calls.
type MemberFacts struct {
	Session string `json:"session,omitempty"`
	ID      string `json:"id"`
	Role    string `json:"role,omitempty"`
	// Seconds is this member's cumulative actually-executing time across
	// its archived launches in whole seconds, provable only from archived
	// launch spans. Nil means not provable, never zero. The live snapshot's
	// member elapsed_seconds remains the current round's separate fact.
	Seconds *int `json:"seconds,omitempty"`
	// Usage is the deduplicated aggregation over this member's archived
	// requests. Nil when no usage read proved archived requests for the
	// member — absence, never a zero row.
	Usage *UsageSummary `json:"usage,omitempty"`
	// LatestModel is the newest provable model for this member, or nil
	// when nothing proves one (no report, no snapshot).
	LatestModel *LatestModel `json:"latest_model,omitempty"`
}

// RuntimeReport is one issue's shared runtime and usage skeleton: the
// issue-level first start or its missing reason, its run rounds, its
// actual members' cumulative facts, and the issue usage read, all filled
// from the existing records.
type RuntimeReport struct {
	// FirstStart is the issue's earliest provable execution start, proven
	// only by a real Team start event (Agent "team", Role "system",
	// Kind "start"). A claim admission, a Runner start stamp or a
	// queue-verification round's dispatch instant never fills it — a queue
	// round's proven start stays a per-round fact in Runs. When an earlier
	// recorded round's start time is known missing, a re-claim round's
	// start must not masquerade as the first one. Nil together with an
	// empty StartMissing is an incomplete projection, never rendered.
	FirstStart *FirstStart `json:"first_start,omitempty"`
	// StartMissing is a StartMissing* reason when no execution start can be
	// proven for the issue (never started, no surviving start fact, or an
	// unreadable archive).
	StartMissing string `json:"start_missing,omitempty"`
	// Runs are the run rounds in recorded order. Empty means no run round
	// is provable — absence, never a fabricated round.
	Runs []RunFacts `json:"runs,omitempty"`
	// RunHistoryIncomplete marks settled time whose session breakdown cannot
	// be fully recovered, including legacy time without an archived session.
	RunHistoryIncomplete bool `json:"run_history_incomplete,omitempty"`
	// Members are the actual member instances' cumulative facts. Empty
	// means none is provable.
	Members []MemberFacts `json:"members,omitempty"`
	// Usage is the issue's usage read (#645): the aggregation over the
	// issue's deduplicated archived requests with the bounded gaps of
	// scopes that could not be read — partial archive failure and unreported
	// usage stay visible as gaps and missing counts, never as zeros. Nil
	// means the usage read was not part of this response.
	Usage *UsageReport `json:"usage,omitempty"`
	// Gaps are bounded archive read gaps that prevented the runtime facts
	// themselves (start, runs or member launches). Usage read gaps stay in
	// Usage.Gaps.
	Gaps []LogGap `json:"gaps,omitempty"`
}
