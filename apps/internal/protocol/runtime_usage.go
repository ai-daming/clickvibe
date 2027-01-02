package protocol

// Issue #1197 wave 1: the shared wire contract for the admin-only
// 「运行与额度」runtime projection (GET /api/usage/runtime). This wave locks
// only the contract, the route and the locate semantics — no projection,
// collector or UI. The Server wave fills the projection; the Web wave
// mirrors these shapes.
//
// The report folds sources that never merge into each other:
//
//   - Live runners and teams: the exact facts GET /api/status already
//     projects (runnerViews and teamView/TeamSnapshot), reused verbatim.
//     MemberSnapshot carries no credential fields by construction — live
//     credential IDs must stay off every snapshot, so the projection joins
//     credentials only from archived evidence, never from the live side.
//   - Current-config defaults: the same EffectiveModel fold the management
//     reads use (most-specific tier wins: identity > project > runner >
//     global), read at request time. Defaults are a CURRENT fact: the
//     projection never scans historical configuration, so a default that
//     changed after a launch happened is displayed as the current default,
//     never back-dated onto the old launch.
//   - Recent archived executions: the existing #645/#1194 usage collection
//     read back through its own admin path, bounded and explicit. A live
//     refresh never triggers a full historical archive scan — the recent
//     executions query is its own, separately bounded read.
//
// Actual-versus-default is a join of two different facts: the member's
// live observed Model/Provider (MemberSnapshot, only when the Team proved
// it) against the member's current-config Default. A launch whose archived
// selection record is Kind initial (no skipped candidate, no previous
// candidate) is a plain initial selection — 沿用旧配置 is exactly that, and
// is never displayed as a failure fallback; only Kind cooldown-skip and
// Kind failure-switch carry switch evidence. Because defaults are current
// facts, "actual differs from default" states the CURRENT difference and
// never asserts what the default was at launch time.
//
// One execution is one launch/call identity (JournalUsageLaunch: session,
// member, delegation, launch, attempt, instance). Retries inside one
// launch stay inside that identity: a retry is never presented as a second
// switch. The switch evidence is exactly the selection record's Kind,
// Skipped (strictly-lower positions with their bounded redacted causes) and
// PreviousProvider/PreviousModel/SwitchReason fields.
//
// Locate contract (request evidence only): a member or an execution
// locates its usage details strictly through the existing /api/usage
// dimensions (project, issue, session, role, cli, provider, model and the
// admin-only credential filter) plus the per-request identity — the
// execution's Selection.RequestKeys cite usage.Fact.Key() values, and the
// client keeps only details whose fact key appears there. No new backend
// filter is introduced, and no launch ID, time range or member name is
// ever used to infer request membership.
//
// The whole surface is admin-only. It reuses the console gate's admin
// stamp exactly like /api/model-quota-plans; an ordinary visitor gets 401
// and the mere existence of the projection discloses nothing.

const UsageRuntimePath = "/api/usage/runtime"

// Source names of the report. Each names one independent source with its
// own freshness state; a source that cannot be read never blocks the
// others.
const (
	UsageRuntimeSourceNameRunners    = "runners"
	UsageRuntimeSourceNameTeams      = "teams"
	UsageRuntimeSourceNameDefaults   = "defaults"
	UsageRuntimeSourceNameExecutions = "executions"
)

// Source states. ok/stale/offline/error are the freshness verdicts of a
// projected source; unprojected is the wave-1 skeleton's own honest state —
// the contract exists, the projection does not yet.
const (
	UsageRuntimeSourceOK          = "ok"
	UsageRuntimeSourceStale       = "stale"
	UsageRuntimeSourceOffline     = "offline"
	UsageRuntimeSourceError       = "error"
	UsageRuntimeSourceUnprojected = "unprojected"
)

// ValidUsageRuntimeSourceState reports whether the state is wire-valid.
func ValidUsageRuntimeSourceState(s string) bool {
	switch s {
	case UsageRuntimeSourceOK, UsageRuntimeSourceStale, UsageRuntimeSourceOffline,
		UsageRuntimeSourceError, UsageRuntimeSourceUnprojected:
		return true
	}
	return false
}

// Default tiers, exactly the four-tier priority EffectiveModel attributes:
// 项目内具体身份 > 项目兜底 > Runner 级默认 > 全局兜底. An empty tier is unknown,
// never a fifth tier.
const (
	UsageRuntimeTierIdentity = "identity"
	UsageRuntimeTierProject  = "project"
	UsageRuntimeTierRunner   = "runner"
	UsageRuntimeTierGlobal   = "global"
)

// ValidUsageRuntimeTier reports whether the tier label is wire-valid.
func ValidUsageRuntimeTier(t string) bool {
	switch t {
	case UsageRuntimeTierIdentity, UsageRuntimeTierProject,
		UsageRuntimeTierRunner, UsageRuntimeTierGlobal:
		return true
	}
	return false
}

// Failure classes. They are names for the failure the archived record's
// OWN evidence states (the bounded redacted causes: a 429 stays
// rate-limited and never becomes a quota verdict). An empty class is
// "the record does not prove a failure class" — unknown, never filled in.
const (
	UsageRuntimeFailureRateLimited     = "rate_limited"
	UsageRuntimeFailureQuotaExhausted  = "quota_exhausted"
	UsageRuntimeFailureAuth            = "auth_failed"
	UsageRuntimeFailureTimeout         = "timeout"
	UsageRuntimeFailureError           = "error"
	UsageRuntimeFailureCooldownSkipped = "cooldown_skipped"
)

// ValidUsageRuntimeFailureClass reports whether the class is wire-valid.
func ValidUsageRuntimeFailureClass(c string) bool {
	switch c {
	case UsageRuntimeFailureRateLimited, UsageRuntimeFailureQuotaExhausted,
		UsageRuntimeFailureAuth, UsageRuntimeFailureTimeout,
		UsageRuntimeFailureError, UsageRuntimeFailureCooldownSkipped:
		return true
	}
	return false
}

// UsageRuntimeSource is one source's freshness statement: what it is,
// whether it could be read, and when its data was last updated (RFC 3339
// with offset; empty = the source did not date it — unknown, never
// reassigned). Detail carries a bounded, redacted diagnostic when state
// is error, and names the affected scope so the rest of the view stays
// queryable; on a non-error state it may carry the projection's own
// bounded-read statement (e.g. the executions cap), never a diagnostic
// invented into an error.
type UsageRuntimeSource struct {
	Name      string `json:"name"`
	State     string `json:"state"`
	UpdatedAt string `json:"updated_at,omitempty"`
	Detail    string `json:"detail,omitempty"`
}

// UsageRuntimeRunner is one heartbeat-registry runner projected from the
// same facts /api/status serves. No credential or claim material: the id
// is the registry's own 16-hex id.
type UsageRuntimeRunner struct {
	ID       string `json:"id"`
	Name     string `json:"name,omitempty"`
	Online   bool   `json:"online"`
	LastSeen string `json:"last_seen,omitempty"`
	Capacity int    `json:"capacity,omitempty"`
	Active   int    `json:"active,omitempty"`
	// Defaults is this runner's own current configured model sources, read
	// from THIS node's latest #1193 credential report (keyed by the exact
	// runner ID — same-named models on two runners stay two facts) with each
	// candidate's #1196 confirmed-plan citation joined. A runner whose node
	// never reported carries none; the Intake node's report is never hung on
	// a runner — Intake presents only as its own execution source.
	Defaults []UsageRuntimeDefault `json:"defaults,omitempty"`
}

// UsageRuntimeTeam is one live team view (the exact /api/status team facts)
// plus its members projected with the default and credential joins.
type UsageRuntimeTeam struct {
	Project    string               `json:"project"`
	Issue      string               `json:"issue"`
	Title      string               `json:"title,omitempty"`
	Stage      string               `json:"stage,omitempty"`
	RunnerID   string               `json:"runner_id,omitempty"`
	RunnerName string               `json:"runner_name,omitempty"`
	Waiting    bool                 `json:"waiting"`
	Started    bool                 `json:"started"`
	Snapshot   *TeamSnapshot        `json:"snapshot,omitempty"` // exact live fact, verbatim
	Members    []UsageRuntimeMember `json:"members"`
}

// UsageRuntimeMember is one live member fact (embedded MemberSnapshot:
// role, state, activity, the Team-proven Model/Provider) joined with the
// two admin-only attributions. Every joined field is empty when its join
// is unproven — unknown is never filled with a guess, a zero or a success.
// The credential fields are an ARCHIVED join: they come from the same
// proven project/issue/member's last #1194 selection record, refreshed
// only when the execution evidence is refreshed (history=1). A live read
// that did not read the archive leaves them empty — unproven at read
// time, never carried over from a stale read, and the live snapshot fact
// (Model/Provider) and the last archived credential fact are never
// merged into one attribution.
type UsageRuntimeMember struct {
	MemberSnapshot
	// Default is the member's current-config effective model from the
	// same EffectiveModel fold the management reads use; DefaultTier the
	// most specific tier that contributed it. Empty = the Server could
	// not resolve one for this member's scope.
	Default     string `json:"default,omitempty"`
	DefaultTier string `json:"default_tier,omitempty"`
	// CredentialID/State/Reason follow the #1194 attribution discipline:
	// a proven credential states state known without a reason; an
	// unprovable one states unknown with exactly one fixed reason
	// (CredentialAttributionReason*). CredentialID names the #1193
	// credential identity derived from the redacted conclusion — never a
	// secret. PlanID cites the #1196 plan containing that credential
	// when the membership is proven; empty otherwise.
	CredentialID     string `json:"credential_id,omitempty"`
	CredentialState  string `json:"credential_state,omitempty"`
	CredentialReason string `json:"credential_reason,omitempty"`
	PlanID           string `json:"plan_id,omitempty"`
}

// UsageRuntimeCandidate is one configured candidate with its #1196 plan
// citation. The credential stays the #1193 redacted conclusion — a plan
// citation names a confirmed plan membership, never a secret.
type UsageRuntimeCandidate struct {
	CredentialCandidate
	// PlanID/PlanName cite the #1196 confirmed plan containing this
	// credential when the membership is proven; empty = unknown.
	PlanID   string `json:"plan_id,omitempty"`
	PlanName string `json:"plan_name,omitempty"`
}

// UsageRuntimeDefault is one configured model source of one runner: the
// CredentialUsage-shaped scope/role/project/identity conclusion (the
// #1193 report's own scope vocabulary — device default, project or
// identity override, or unknown) with the candidate list in its configured
// order, each candidate plan-cited. ReportedAt is the reporting node's own
// latest report timestamp (RFC 3339; empty = the source did not date it).
type UsageRuntimeDefault struct {
	CredentialUsage                         // flattens scope/role/project/identity; Candidates overridden below
	Candidates      []UsageRuntimeCandidate `json:"candidates,omitempty"`
	ReportedAt      string                  `json:"reported_at,omitempty"`
}

// UsageRuntimeExecution is one recent archived execution: the grouped
// #1194 selection records of ONE launch lineage (one JournalUsageLaunch
// run: session, member, delegation, launch, instance — the producers'
// own identities, so a reused session, a switch-induced attempt and a
// separate delegation stay separate), enriched with the plan citation and
// the evidence-stated failure class.
type UsageRuntimeExecution struct {
	// Selection is the final observed selection: the LAST attempt record of
	// the execution in time order, verbatim — identity, chosen position,
	// redacted Credential ref, skip/switch evidence, Outcome, outer
	// locator (project/issue/device/record context) and the RequestKeys
	// that anchor its own attempt's requests.
	Selection CredentialSelection `json:"selection"`
	// Attempts are the execution's grouped CredentialSelection records in
	// time order, each verbatim from its own archived source record (a
	// record is never rewritten into a group). The execution's full
	// request-anchor set is the UNION of the attempts' own request_keys,
	// derived by the consumer from these original records — the Server
	// never writes a merged key list back into a source record.
	Attempts []CredentialSelection `json:"attempts,omitempty"`
	// PlanID/PlanName cite the #1196 plan containing the executed
	// credential when the membership is proven; empty = unknown.
	PlanID   string `json:"plan_id,omitempty"`
	PlanName string `json:"plan_name,omitempty"`
	// FailureClass names the failure the record's own evidence states
	// (UsageRuntimeFailure*). Empty = the record proves no failure class:
	// missing evidence is never inferred as normal.
	FailureClass string `json:"failure_class,omitempty"`
	// EndOutcome/EndCause are the FINAL attempt's own launch-summary
	// terminal facts (JournalSummary Outcome/Cause, team source only): the
	// launch's recorded end, classified for the display verdict. They keep
	// the terminal cause distinguishable from the primary's switch reason
	// (which stays on the earlier attempt record verbatim) — a primary 429
	// whose backup ended in a timeout reads timeout here, and a first
	// launch with no backup carries its own recorded end. Empty = the
	// summary did not record it; nothing is inferred.
	EndOutcome string `json:"end_outcome,omitempty"`
	EndCause   string `json:"end_cause,omitempty"`
}

// UsageRuntimeReport is the admin-only response of GET /api/usage/runtime.
// Every slice is present (possibly empty) so a consumer can distinguish
// "no facts" from a missing field; Gaps names the scopes that could not be
// read, each with its bounded reason.
//
//   - Recent archived executions: the existing #645/#1194 usage collection
//     read back through its own admin path, bounded and explicit. A live
//     refresh never triggers a historical archive read — a plain GET
//     projects only the live/default sources and marks the executions
//     source stale (its evidence is not refreshed); GET history=1 is the
//     explicit, separately bounded executions refresh on the same response
//     shape. Live and historical results never overwrite one another.
type UsageRuntimeReport struct {
	Generated  string                  `json:"generated"`
	Sources    []UsageRuntimeSource    `json:"sources"`
	Runners    []UsageRuntimeRunner    `json:"runners"`
	Teams      []UsageRuntimeTeam      `json:"teams"`
	Executions []UsageRuntimeExecution `json:"executions"`
	Gaps       []LogGap                `json:"gaps,omitempty"`
}
