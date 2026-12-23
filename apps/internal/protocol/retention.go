package protocol

import "time"

// Retention preview and execution records (#640). This is a read-only
// projection shared by the Server's own retention sources (issue artifacts
// and the other managed Server copies): every value is derived from the
// authoritative content and references — this record is never a second
// policy state. Reason is a fixed, bounded category; EligibleAt is the
// earliest reclaim time only when the terminal clock is reliable and the
// material is not permanently protected, and stays absent otherwise.
// EstimatedBytes is the content bytes the target currently holds (what a
// reclaim is expected to release); ReleasedBytes is the actual content
// bytes this execution released, never counted twice across repeated
// rounds or restarts.
type CleanupEntry struct {
	Scope          string     `json:"scope"`
	Owner          string     `json:"owner"`
	Target         string     `json:"target"`
	Kind           string     `json:"kind,omitempty"`
	Path           string     `json:"path,omitempty"`
	Reason         string     `json:"reason"`
	Action         string     `json:"action,omitempty"`
	Reclaimable    bool       `json:"reclaimable,omitempty"`
	EligibleAt     *time.Time `json:"eligible_at,omitempty"`
	EstimatedBytes int64      `json:"estimated_bytes"`
	ReleasedBytes  int64      `json:"released_bytes,omitempty"`
	Failure        string     `json:"failure,omitempty"`

	// The optional physical counts leave the legacy content-byte fields
	// intact. ReleasedAllocatedBytes is filled only for a verified result.
	EstimatedAllocatedBytes *int64 `json:"estimated_allocated_bytes,omitempty"`
	ReleasedAllocatedBytes  *int64 `json:"released_allocated_bytes,omitempty"`
}

// CleanupBatch is one preview/execution batch. Entries describe the same
// ownership scope in both forms; an execution record (State set) adds the
// per-entry ReleasedBytes/Failure and the batch totals. Reconciled marks a
// record whose interrupted execution was observed against the real disk
// state after a restart.
type CleanupBatch struct {
	Batch          string         `json:"batch"`
	Scope          string         `json:"scope"`
	Owner          string         `json:"owner,omitempty"`
	Project        string         `json:"project,omitempty"`
	Issue          string         `json:"issue,omitempty"`
	At             time.Time      `json:"at"`
	State          string         `json:"state,omitempty"`
	Entries        []CleanupEntry `json:"entries"`
	EstimatedBytes int64          `json:"estimated_bytes"`
	ReleasedBytes  int64          `json:"released_bytes,omitempty"`
	Failure        string         `json:"failure,omitempty"`
	Reconciled     bool           `json:"reconciled,omitempty"`

	// Batch-level physical counts follow the same rules as CleanupEntry.
	EstimatedAllocatedBytes *int64 `json:"estimated_allocated_bytes,omitempty"`
	ReleasedAllocatedBytes  *int64 `json:"released_allocated_bytes,omitempty"`
}

// CleanupRun is the execution-record form of one batch; it is the same
// shape with State set (started/completed/failed/reconciled) and per-entry
// released_bytes/failure populated.
type CleanupRun = CleanupBatch
