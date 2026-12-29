package protocol

import "time"

// Issue #1027 shared contract: the environment block facts the original
// issue page shows, and the in-place re-verification request/response.
// These types are the first-wave skeleton only: they name the fields the
// three downstream workstreams produce and consume. Nothing here dispatches
// work, clears a block, replays a script or touches a lease — those remain
// the existing flows' authority.
//
// Redaction and boundedness rules travel with the fields: Detail and every
// Note/Reason stay one bounded line through p.Diagnostic; commands carry
// argv only, never environment, credentials or absolute private paths;
// machine identities are the authenticated RunnerIDs the Server already
// proved. Historical items without these facts keep their existing meaning:
// a nil EnvBlock renders exactly as before.

// EnvBlockKind names why the issue cannot proceed for environment reasons.
// network_error is kept distinct from missing on purpose (issue contract:
// 实际网络错误和缺项分离显示), and a not-yet-claimed issue with no
// suitable machine is never rendered as a run failure.
type EnvBlockKind string

const (
	// EnvBlockMissing: a proved tool/version/permission gap on the machine
	// that reported it (the #1024 taskEnvGap facts).
	EnvBlockMissing EnvBlockKind = "missing"
	// EnvBlockPlatform: a proved hard platform condition no request can
	// satisfy (the #1022 dispatch gate's 机器未声明/不匹配 wording).
	EnvBlockPlatform EnvBlockKind = "platform_mismatch"
	// EnvBlockUnknown: the requirement cannot be judged yet — unproven
	// script conditions, undeclared platform, pre-start gap before any
	// observation exists.
	EnvBlockUnknown EnvBlockKind = "unknown_condition"
	// EnvBlockOffline: no suitable machine right now — none claimed the
	// work, or the only candidate is temporarily offline.
	EnvBlockOffline EnvBlockKind = "runner_offline"
	// EnvBlockNetwork: a real network failure reaching a dependency source
	// or a Runner; retried by the existing backoff, not by re-verify.
	EnvBlockNetwork EnvBlockKind = "network_error"
)

// EnvBlockStage names which entry the block interrupts: "claim" (ordinary
// dispatch), "queue" (merge-queue re-verification) or "verify"
// (cross-platform platform-verify could not launch).
const (
	EnvBlockStageClaim  = "claim"
	EnvBlockStageQueue  = "queue"
	EnvBlockStageVerify = "verify"
)

// EnvCondition is one required-vs-actual fact. AutoProvisionable marks a
// tool the machine can prepare itself: the page must not ask the user to
// configure those by hand (acceptance: 自动可准备的工具不要求用户手工配置).
type EnvCondition struct {
	Tool      string `json:"tool"`
	Required  string `json:"required,omitempty"` // bounded, redacted requirement
	Actual    string `json:"actual,omitempty"`   // bounded observed fact; empty = unknown
	Satisfied bool   `json:"satisfied,omitempty"`
	// AutoProvisionable: the Runner can fetch/verify this itself; the page
	// shows "机器会自动准备" instead of a manual step.
	AutoProvisionable bool `json:"auto_provisionable,omitempty"`
	// Origin locates the declaring source (file, entry) like
	// factCondition renders it, so the check stays locatable.
	Origin string `json:"origin,omitempty"`
}

// EnvCommand is one affected command: which step it belongs to and its
// redacted argv. Diagnostic text, never a replay script.
type EnvCommand struct {
	Stage string   `json:"stage,omitempty"` // e.g. checks, verify, queue-synthesis
	Argv  []string `json:"argv,omitempty"`
	Note  string   `json:"note,omitempty"`
}

// EnvReverifyOffer is the in-place re-verify affordance the projection
// attaches when a re-verify may proceed. The page sends it back through
// POST /api/actions with Action == ActionEnvReverify; ExpectedStatus and
// ExpectedWaitID bind the click to the exact waiting instance the user saw,
// so a stale page or a double click cannot disturb a newer lease
// (acceptance: 页面过期及重复操作不会重复派发、误报成功或改动新租约).
// For the verify stage ExpectedWaitID is the record's opaque wait
// generation: a reopen starts a new generation, so a page from the earlier
// one can only learn the newer state, never start another attempt.
type EnvReverifyOffer struct {
	Action         string `json:"action"` // always ActionEnvReverify
	ExpectedStatus string `json:"expected_status,omitempty"`
	ExpectedWaitID string `json:"expected_wait_id,omitempty"`
	// VerifyRequestID is the stable scope identifier for the verify stage:
	// the platform-verify record the offer was projected from, so the click
	// settles that exact record and never a newer or older one. Empty on
	// the claim/queue stages.
	VerifyRequestID string `json:"verify_request_id,omitempty"`
}

// EnvVerifyBlock carries the platform-verify-specific projection (issue
// acceptance: 补验无法启动时显示目标平台、候选、命令、未验证原因及复查结果).
// Candidates are bounded candidate heads, never lease credentials.
type EnvVerifyBlock struct {
	Platform       string       `json:"platform,omitempty"`
	Candidates     []string     `json:"candidates,omitempty"`
	Commands       []EnvCommand `json:"commands,omitempty"`
	UntestedReason string       `json:"untested_reason,omitempty"`
	// Outcome is the latest re-verify judgement for this record — one of
	// the EnvVerifyOutcome values: "pending" (a re-verify wait is running),
	// "unavailable" (no matching Runner / the deadline passed without a
	// result) or "available" (the record may be re-verified in place).
	// An old candidate's outcome never overwrites the current record's
	// state; the projection derives it only from the authoritative record.
	Outcome string `json:"outcome,omitempty"`
}

// EnvVerifyOutcome names the re-verify judgement the Verify sub-block
// reports.
const (
	// EnvVerifyOutcomePending: a re-verify attempt's bounded wait is
	// running; no new attempt may start.
	EnvVerifyOutcomePending = "pending"
	// EnvVerifyOutcomeUnavailable: the wait ended without a result — no
	// matching Runner or a claimed run that never answered.
	EnvVerifyOutcomeUnavailable = "unavailable"
	// EnvVerifyOutcomeAvailable: the record is a proven absence and may be
	// re-verified in place.
	EnvVerifyOutcomeAvailable = "available"
)

// EnvBlock is the additive status projection on p.Item: why the issue is
// environment-blocked, what it affects, and whether the user can re-verify
// in place. Nil keeps every historical item's existing rendering. The
// Server clears it when the condition changes, so a recovered issue loses
// the stale reason with the block itself.
type EnvBlock struct {
	Stage      string         `json:"stage"`
	Kind       EnvBlockKind   `json:"kind"`
	Detail     string         `json:"detail,omitempty"` // bounded, redacted one-line reason
	Commands   []EnvCommand   `json:"commands,omitempty"`
	Conditions []EnvCondition `json:"conditions,omitempty"`
	// Recoverable: conditions changed or a suitable machine may appear;
	// false for invariant blocks a re-verify cannot clear.
	Recoverable bool              `json:"recoverable,omitempty"`
	Reverify    *EnvReverifyOffer `json:"reverify,omitempty"`
	Verify      *EnvVerifyBlock   `json:"verify,omitempty"`
	UpdatedAt   time.Time         `json:"updated_at,omitempty"`
}

// ActionEnvReverify is the in-place re-verify action name on the existing
// POST /api/actions surface. It reuses the desk action pipeline — the same
// authentication, ExpectedStatus/ExpectedWaitID binding, request-ID
// idempotency and audit records as reply/approve/resume — so no new route,
// channel or permission is introduced.
const ActionEnvReverify = "env_reverify"

// EnvReverifyRequest is the wire shape the page (or channel) sends. It is
// the /api/actions body restricted to what a re-verify needs.
type EnvReverifyRequest struct {
	Project        string `json:"project"`
	Issue          string `json:"issue"`
	ExpectedStatus string `json:"expected_status,omitempty"`
	ExpectedWaitID string `json:"expected_wait_id,omitempty"`
	// VerifyRequestID scopes a verify-stage re-verify to the exact
	// platform-verify record (envblock_verify.go). Empty means the request
	// targets the claim/queue stages.
	VerifyRequestID string `json:"verify_request_id,omitempty"`
	// RequestID keeps the existing action idempotency: a repeated click
	// with the same ID never dispatches twice.
	RequestID string `json:"request_id,omitempty"`
}

// EnvReverifyState names the settled outcome the Server reports.
const (
	// EnvReverifyDispatched: the block was judged stale and the ordinary
	// flow may take the work again; no project script was replayed here.
	EnvReverifyDispatched = "dispatched"
	// EnvReverifyUnchanged: conditions observed unchanged; nothing was
	// re-dispatched and no repeated download was started (acceptance:
	// 未变化时不循环下载).
	EnvReverifyUnchanged = "unchanged"
	// EnvReverifyInvariant: the block is invariant for this scope; the
	// original record is kept as-is.
	EnvReverifyInvariant = "invariant"
)

// EnvReverifyResult is the response body. Unaccepted requests fail through
// the existing writeErr path (409 stale binding, 403 no permission, 400
// malformed) — Accepted is only true for a settled re-verification.
type EnvReverifyResult struct {
	Accepted bool   `json:"accepted"`
	State    string `json:"state,omitempty"` // EnvReverifyState values
	Detail   string `json:"detail,omitempty"`
}
