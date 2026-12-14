package daemonclient

import (
	"encoding/json"
	"time"
)

// NodeSlots is the optional slot accounting of GET /api/v1/node/info
// (contract: {used, capacity}). Fields are pointers so callers can reserve
// unknown (absent field, older daemon) from zero: a present 0 is a real
// observation (e.g. capacity 0 while draining), an absent field is not.
type NodeSlots struct {
	Used     *int `json:"used"`
	Capacity *int `json:"capacity"`
}

// NodeInfo mirrors GET /api/v1/node/info (minimum typed subset of the
// contract schema needed for discovery). Slots and Draining are optional:
// the contract marks them required, but the client tolerates older daemons
// that omit them, leaving the pointer nil (unknown) instead of conflating
// unknown with a zero/false observation.
type NodeInfo struct {
	NodeID   string     `json:"node_id"`
	Healthy  bool       `json:"healthy"`
	Repos    []string   `json:"repos"` // owner/repo form
	Slots    *NodeSlots `json:"slots,omitempty"`
	Draining *bool      `json:"draining,omitempty"`
}

// Snapshot mirrors GET /api/v1/tasks. Cursor is the wire stream_cursor
// string (a non-negative int64 decimal string per contract).
type Snapshot struct {
	Tasks  []Task `json:"tasks"`
	Cursor string `json:"stream_cursor"`
}

// TaskBranch is an optional display hint. A malformed field leaves the
// rest of the task available for routing, lifecycle updates and approval.
type TaskBranch string

func (b *TaskBranch) UnmarshalJSON(data []byte) error {
	var value string
	if json.Unmarshal(data, &value) == nil {
		*b = TaskBranch(value)
	} else {
		*b = ""
	}
	return nil
}

// Task is the minimum typed view of the contract Task schema.
type Task struct {
	ID       string `json:"id"`
	IssueKey string `json:"issue_key"`
	Repo     string `json:"repo"`
	Title    string `json:"title"`
	State    string `json:"state"`
	PRURL    string `json:"pr_url,omitempty"`
	// PRNumber identifies the pull request the URL links to. The daemon
	// requires it before a merged partial delivery can start another round.
	PRNumber        int       `json:"pr_number,omitempty"`
	ReviewReport    string    `json:"review_report,omitempty"`
	ReconcileReason string    `json:"reconcile_reason,omitempty"`
	PendingEffect   string    `json:"pending_effect,omitempty"`
	IssueNumber     int       `json:"issue_number"`
	ReviewRounds    int       `json:"review_rounds"`
	Revision        int64     `json:"revision"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`

	// ExternalWait is the durable overlay of a task parked on a waitable
	// external failure (issue #454). It is present only while the task is
	// parked in the legacy queued state; admission clears it, so a nil
	// overlay with an active state is an attempt in flight, never proof the
	// external dependency recovered. Older daemons omit the field entirely.
	ExternalWait *ExternalWait `json:"external_wait,omitempty"`

	// PartialDelivery is present only when the human agreed that this round
	// delivers part of the Issue (issue #478). A merged task carrying it
	// means the PR merged, the source Issue stays open and work remains —
	// never that the requirement is finished. Older daemons omit the field
	// entirely, leaving the pointer nil (ordinary delivery).
	PartialDelivery *PartialDelivery `json:"partial_delivery,omitempty"`

	// DeliveryHistory lists the task's finished partial rounds, oldest
	// first (issue #478 continued rounds). It is omitted by older daemons
	// and by every task without history, leaving the slice nil; a present
	// record is the finished round's PR, its remaining work and the
	// deferred evidence of that round. PartialDelivery stays the agreement
	// of the CURRENT round; the next round's number is len+1.
	DeliveryHistory []DeliveryRecord `json:"delivery_history,omitempty"`

	// BaseBranch is the Issue declaration. EffectiveBaseBranch is the target
	// the daemon has validated and bound to the task.
	BaseBranch          TaskBranch `json:"base_branch,omitempty"`
	EffectiveBaseBranch TaskBranch `json:"effective_base_branch,omitempty"`
	DefaultBaseBranch   TaskBranch `json:"default_base_branch,omitempty"`

	effectiveBranchMalformed bool

	// Required-by-contract fields the bridge needs for routing/summaries.
	DependsOn []string `json:"depends_on"`
	Steering  []string `json:"steering"`
}

// TaskUpdated is the task.updated event payload. Reply metadata belongs only
// to the event emitted when the daemon accepts the reply.
type TaskUpdated struct {
	Task
	HumanReply *HumanReply `json:"human_reply,omitempty"`
}

type HumanReply struct {
	Source  string `json:"source,omitempty"`
	Summary string `json:"summary,omitempty"`
}

// ExternalWait mirrors the parked-wait overlay of GET /api/v1/tasks (issue
// #454). Reason is the daemon's bounded, secret-redacted, single-line cause;
// NextAttemptAt is zero only when the producer could not schedule one.
type ExternalWait struct {
	Phase         string    `json:"phase"`
	Class         string    `json:"class"`
	Reason        string    `json:"reason"`
	Attempts      int       `json:"attempts"`
	FirstFailedAt time.Time `json:"first_failed_at"`
	NextAttemptAt time.Time `json:"next_attempt_at"`
}

// PartialDelivery mirrors the optional partial_delivery object of the
// contract Task schema (issue #478). TurnID is the Lead turn that recorded
// the human's decision; Deferred names the declared evidence the human
// agreed not to require this round (absent or empty when none); Remaining
// is the Lead-written Markdown listing the acceptance work still open
// (absent until the first delivery).
type PartialDelivery struct {
	TurnID    int64    `json:"turn_id"`
	Deferred  []string `json:"deferred,omitempty"`
	Remaining string   `json:"remaining,omitempty"`
}

// DeliveryRecord is one entry of the optional delivery_history array of the
// contract Task schema (issue #478 continued rounds): a finished partial
// round with its 1-based Round number, the merged PR, the remaining work
// written then and the evidence the human agreed to defer then. MergedAt is
// the instant that round's PR merged.
type DeliveryRecord struct {
	Round     int       `json:"round"`
	PRNumber  int       `json:"pr_number"`
	PRURL     string    `json:"pr_url,omitempty"`
	Remaining string    `json:"remaining,omitempty"`
	Deferred  []string  `json:"deferred,omitempty"`
	MergedAt  time.Time `json:"merged_at"`
}

// WaitNotice is the once-per-episode informational wait notice (issue #454).
// NextAttemptAt stays nil while an attempt is in flight: there is no
// scheduled next attempt to report, and the rendering must say so truthfully
// instead of inventing a wall-clock trigger.
type WaitNotice struct {
	TaskID        string     `json:"task_id"`
	Phase         string     `json:"phase"`
	Class         string     `json:"class"`
	Reason        string     `json:"reason"`
	Attempts      int        `json:"attempts"`
	FirstFailedAt time.Time  `json:"first_failed_at"`
	NextAttemptAt *time.Time `json:"next_attempt_at,omitempty"`
}

// WaitGroupMember is one task's entry in a persisted needs-human cause
// group. Phase and Reason retain that member's own wait context.
type WaitGroupMember struct {
	TaskID string `json:"task_id"`
	Phase  string `json:"phase"`
	Reason string `json:"reason"`
}

// WaitNeedsHuman is the payload of both needs-human event types: the
// per-group notice on creation (task.wait_needs_human) and the membership
// updates that follow (task.wait_needs_human_members). Group is the
// daemon's stable hashed group identity; Cause is the normalized actionable
// cause the group formed around; Members is always the FULL current
// membership.
type WaitNeedsHuman struct {
	Group   string            `json:"group"`
	Class   string            `json:"class"`
	Cause   string            `json:"cause"`
	Members []WaitGroupMember `json:"members"`
}

// Attention is the minimum typed view of the contract Attention schema
// (needs_input / ready_to_merge / reconcile_required prompts).
type Attention struct {
	ID             int64             `json:"id"`
	TaskID         string            `json:"task_id"`
	Kind           string            `json:"kind"`
	Revision       int64             `json:"revision"`
	PromptText     string            `json:"prompt_text"`
	Status         string            `json:"status"` // open | resolved
	ExternalRefs   map[string]string `json:"external_refs,omitempty"`
	CreatedAt      time.Time         `json:"created_at"`
	ProtectedPaths *ApprovalPaths    `json:"protected_paths,omitempty"`
}

// ApprovalPaths holds all or a contiguous page of one approval's evidence.
type ApprovalPaths struct {
	Paths []string `json:"paths"`
	Total int      `json:"total"`
}

type LeadReply struct {
	TaskID     string    `json:"task_id"`
	TurnID     int64     `json:"turn_id"`
	DecisionID int64     `json:"decision_id"`
	Status     string    `json:"status"`
	Text       string    `json:"text"`
	AcceptedAt time.Time `json:"accepted_at"`
}

// TaskDetail mirrors GET /api/v1/tasks/{id}: the Task fields inlined (the
// contract uses allOf) plus the run history and open attention.
type TaskDetail struct {
	Task
	Attention        *Attention  `json:"attention"`
	LeadReplies      []LeadReply `json:"lead_replies,omitempty"`
	LeadConversation bool        `json:"lead_conversation,omitempty"`
	// ExternalWaitEpisode is the read-only projection of the daemon's live
	// wait episode (issue #455 release fixture). A present object with a
	// zero FirstFailedAt means the daemon knows no live episode; a present
	// object with a timestamp carries the live episode's identity even
	// during an active attempt (the parked external_wait overlay is gone
	// then, so this is the only wire evidence an attempt rides an episode).
	// An absent object means an older daemon.
	ExternalWaitEpisode *ExternalWaitEpisode `json:"external_wait_episode,omitempty"`
	// An empty array confirms there are no runs. An omitted or null field
	// leaves the run history unknown.
	Runs []TaskRun `json:"runs"`
}

// ExternalWaitEpisode carries the live wait episode's identity: the exact
// first-failure instant the episode started from, full RFC3339Nano
// precision on the wire.
type ExternalWaitEpisode struct {
	FirstFailedAt time.Time `json:"first_failed_at"`
}

// WaitEpisodeIdentity resolves the detail's episode evidence. known=false
// means the daemon predates the projection; otherwise live=false means no
// live episode and live=true carries the exact episode identity.
func (d *TaskDetail) WaitEpisodeIdentity() (firstFailed time.Time, live, known bool) {
	if d.ExternalWaitEpisode == nil {
		return time.Time{}, false, false
	}
	first := d.ExternalWaitEpisode.FirstFailedAt
	return first, !first.IsZero(), true
}

// TaskRun contains status and execution statistics from a task's run history.
// Missing fields in legacy records decode as zero values.
type TaskRun struct {
	ID                              int64     `json:"id,omitempty"`
	Role                            string    `json:"role,omitempty"`
	ActorID                         string    `json:"actor_id,omitempty"`
	Backend                         string    `json:"backend,omitempty"`
	Model                           string    `json:"model,omitempty"`
	Status                          string    `json:"status"`
	DurationMS                      int64     `json:"duration_ms"`
	TokensIn                        int64     `json:"tokens_in"`
	TokensOut                       int64     `json:"tokens_out"`
	StartedAt                       time.Time `json:"started_at,omitempty"`
	FinishedAt                      time.Time `json:"finished_at,omitempty"`
	explicitZeroIn, explicitZeroOut bool
}

func (r *TaskRun) UnmarshalJSON(data []byte) error {
	type plain TaskRun
	var wire struct {
		plain
		TokensIn  *int64 `json:"tokens_in"`
		TokensOut *int64 `json:"tokens_out"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	*r = TaskRun(wire.plain)
	if wire.TokensIn != nil {
		r.TokensIn = *wire.TokensIn
		r.explicitZeroIn = r.TokensIn == 0
	}
	if wire.TokensOut != nil {
		r.TokensOut = *wire.TokensOut
		r.explicitZeroOut = r.TokensOut == 0
	}
	return nil
}

// UsageCounters returns the counters present in the task detail response.
func (r TaskRun) UsageCounters() (in, out *int64) {
	if r.TokensIn != 0 || r.explicitZeroIn {
		in = &r.TokensIn
	}
	if r.TokensOut != 0 || r.explicitZeroOut {
		out = &r.TokensOut
	}
	return in, out
}

// Progress is the typed payload of run.progress events. ActorID/Attempt
// identify the persistent worker actor and its 1-based turn index; legacy
// daemons omit both, so zero values mean unknown.
//
// Type/Action keep the daemon producer's wire vocabulary so no new wire
// fields are needed: known Type values are "turn", "message", "thinking",
// "bash", "file_edit", "file_read", "transport_notice" and "result";
// Action embeds the concrete target — the full shell command after
// "bash ", the relative path after "file_edit "/"file_read ", the fixed
// transport forms ("reconnect n/m", "fallback", "fallback https") — and
// thinking frames may carry the explicitly public AnalysisSummary (model
// commentary or provider reasoning summary, never raw private reasoning).
// A bare bash action may carry a CommandKind of test, build, install or git.
type Progress struct {
	RunID           int64     `json:"run_id"`
	TaskID          string    `json:"task_id"`
	Role            string    `json:"role"`
	ActorID         string    `json:"actor_id,omitempty"`
	Attempt         int64     `json:"attempt,omitempty"`
	Label           string    `json:"label,omitempty"`
	ElapsedMS       int64     `json:"elapsed_ms"`
	ParentRunID     int64     `json:"parent_run_id,omitempty"`
	Type            string    `json:"type,omitempty"`
	Action          string    `json:"action,omitempty"`
	CommandKind     string    `json:"command_kind,omitempty"`
	TokensIn        int64     `json:"tokens_in,omitempty"`
	TokensOut       int64     `json:"tokens_out,omitempty"`
	TS              time.Time `json:"ts,omitempty"`
	AnalysisSummary string    `json:"analysis_summary,omitempty"`
}

// ProgressFrame preserves counter presence for consumers of the SSE payload.
// Progress itself remains the activity representation used by existing callers.
type ProgressFrame struct {
	Progress
	TokensIn  *int64 `json:"tokens_in,omitempty"`
	TokensOut *int64 `json:"tokens_out,omitempty"`
}

// RunLifecycle is the published subset used for the topic progress card.
// ActorID/Attempt are optional for legacy daemons: ActorID identifies the
// persistent worker actor, Attempt its 1-based turn index.
type RunLifecycle struct {
	RunID      int64     `json:"run_id"`
	TaskID     string    `json:"task_id"`
	Role       string    `json:"role"`
	ActorID    string    `json:"actor_id,omitempty"`
	Attempt    int64     `json:"attempt,omitempty"`
	Label      string    `json:"label"`
	Status     string    `json:"status"`
	Summary    string    `json:"result_summary"`
	StartedAt  time.Time `json:"started_at,omitempty"`
	FinishedAt time.Time `json:"finished_at,omitempty"`

	// Model mirrors the Run schema's backend model metadata; older daemons
	// omit it, leaving the empty string as unknown.
	Model string `json:"model,omitempty"`
	// TokensIn/TokensOut are the optional cumulative run counters of the
	// Run schema. Pointers keep an absent counter (older daemon) distinct
	// from a present 0, and let terminal frames stay authoritative per
	// field without conflating unknown with zero.
	TokensIn  *int64 `json:"tokens_in,omitempty"`
	TokensOut *int64 `json:"tokens_out,omitempty"`
}

// Command is the request body for reply / steer / action mutations, matching
// the contract's ReplyInput and ActionInput schemas (text takes precedence;
// attention_id selects the exact Attention and revision compares the
// attention revision for attention actions). The bridge only sends cancel
// bound to an open reconcile attention with a positive id and revision, or
// — issue #455 — the wait cancel of a confirmed parked wait: that command
// carries WaitFirstFailedAt, the exact episode identity observed at
// admission, which the daemon atomically requires to still be parked.
type Command struct {
	Text        string `json:"text,omitempty"`
	AttentionID int64  `json:"attention_id,omitempty"`
	Revision    int64  `json:"revision,omitempty"`
	// WaitFirstFailedAt is the RFC3339Nano episode identity of a wait
	// cancel. Empty on every other command kind, so legacy dispatches keep
	// byte-identical bodies. On a daemon without the atomic episode guard
	// the field is not sent at all: the bridge refuses the unguarded write
	// instead.
	WaitFirstFailedAt string `json:"wait_first_failed_at,omitempty"`
}

// Event is one decoded SSE frame from GET /api/v1/events/stream. Data stays
// raw so each consumer decodes the payload schema declared for its Type
// (task.updated -> TaskUpdated, attention.changed -> Attention, run.progress ->
// Progress, resync -> ResyncEvent, ...).
type Event struct {
	ID   string
	Type string
	Data json.RawMessage
}
