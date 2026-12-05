package daemonclient

import (
	"encoding/json"
	"time"
)

// NodeInfo mirrors GET /api/v1/node/info (minimum typed subset of the
// contract schema needed for discovery).
type NodeInfo struct {
	NodeID  string   `json:"node_id"`
	Healthy bool     `json:"healthy"`
	Repos   []string `json:"repos"` // owner/repo form
}

// Snapshot mirrors GET /api/v1/tasks. Cursor is the wire stream_cursor
// string (a non-negative int64 decimal string per contract).
type Snapshot struct {
	Tasks  []Task `json:"tasks"`
	Cursor string `json:"stream_cursor"`
}

// Task is the minimum typed view of the contract Task schema.
type Task struct {
	ID              string    `json:"id"`
	IssueKey        string    `json:"issue_key"`
	Repo            string    `json:"repo"`
	Title           string    `json:"title"`
	State           string    `json:"state"`
	PRURL           string    `json:"pr_url,omitempty"`
	ReviewReport    string    `json:"review_report,omitempty"`
	ReconcileReason string    `json:"reconcile_reason,omitempty"`
	PendingEffect   string    `json:"pending_effect,omitempty"`
	IssueNumber     int       `json:"issue_number"`
	ReviewRounds    int       `json:"review_rounds"`
	Revision        int64     `json:"revision"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`

	// Required-by-contract fields the bridge needs for routing/summaries.
	DependsOn []string `json:"depends_on"`
	Steering  []string `json:"steering"`
}

// Attention is the minimum typed view of the contract Attention schema
// (needs_input / ready_to_merge / reconcile_required prompts).
type Attention struct {
	ID           int64             `json:"id"`
	TaskID       string            `json:"task_id"`
	Kind         string            `json:"kind"`
	Revision     int64             `json:"revision"`
	PromptText   string            `json:"prompt_text"`
	Status       string            `json:"status"` // open | resolved
	ExternalRefs map[string]string `json:"external_refs,omitempty"`
	CreatedAt    time.Time         `json:"created_at"`
}

// TaskDetail mirrors GET /api/v1/tasks/{id}: the Task fields inlined (the
// contract uses allOf) plus the open attention, or nil when none is pending.
type TaskDetail struct {
	Task
	Attention *Attention `json:"attention"`
}

// Progress is the typed payload of run.progress events. ActorID/Attempt
// identify the persistent worker actor and its 1-based turn index; legacy
// daemons omit both, so zero values mean unknown.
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
	TokensIn        int64     `json:"tokens_in,omitempty"`
	TokensOut       int64     `json:"tokens_out,omitempty"`
	TS              time.Time `json:"ts,omitempty"`
	AnalysisSummary string    `json:"analysis_summary,omitempty"`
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
}

// Command is the request body for reply / steer / action mutations, matching
// the contract's ReplyInput and ActionInput schemas (text takes precedence;
// attention_id selects the exact Attention; revision performs CAS).
type Command struct {
	Text        string `json:"text,omitempty"`
	AttentionID int64  `json:"attention_id,omitempty"`
	Revision    int64  `json:"revision,omitempty"`
}

// Event is one decoded SSE frame from GET /api/v1/events/stream. Data stays
// raw so each consumer decodes the payload schema declared for its Type
// (task.updated -> Task, attention.changed -> Attention, run.progress ->
// Progress, resync -> ResyncEvent, ...).
type Event struct {
	ID   string
	Type string
	Data json.RawMessage
}
