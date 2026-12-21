package protocol

// TEMPORARY local stand-in for the #618 protocol contract owned by
// milestone-server. Not for delivery: the merged branch supplies the
// authoritative definition.
type ProgressMilestone struct {
	At      string `json:"at,omitempty"`
	Actor   string `json:"actor,omitempty"`
	Summary string `json:"summary,omitempty"`
}
