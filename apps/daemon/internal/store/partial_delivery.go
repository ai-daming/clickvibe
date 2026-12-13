package store

// TaskPartialDelivery is the human-agreed partial delivery of the current
// round: the PR is published without a closing line and a merge the daemon
// performs leaves the source Issue open. It exists only after the Lead
// recorded a delivered human reply as that agreement, and a later reply that
// withdraws it clears the whole record.
type TaskPartialDelivery struct {
	// TurnID is the Lead turn that recorded the human's decision.
	TurnID int64 `json:"turn_id"`
	// Deferred names the declared evidence the human agreed not to require
	// this round.
	Deferred []string `json:"deferred,omitempty"`
	// Remaining is the Lead-written Markdown list of the acceptance work
	// this round does not deliver, declared on each done verdict.
	Remaining string `json:"remaining,omitempty"`
}

// Defers reports whether name is a declared evidence name the human agreed
// to defer this round.
func (p *TaskPartialDelivery) Defers(name string) bool {
	if p == nil {
		return false
	}
	for _, deferred := range p.Deferred {
		if deferred == name {
			return true
		}
	}
	return false
}
