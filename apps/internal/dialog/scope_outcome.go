package dialog

// Scope disposition constants (#957): how this round treats the current
// multi-item ProposalScope. They let the Connector own one durable exact
// scope per conversation without re-deriving intent from text shapes.
//
//   - ScopeKept: an ordinary follow-up that did not change the scope. The
//     current scope and its start entry stay valid (the cv_ready follow-up
//     case: a question about cost or model keeps the button usable).
//   - ScopeReplaced: the round produced a new or edited confirmed scope;
//     Scope carries the complete replacement and any earlier start entry
//     for the superseded scope is invalidated.
//   - ScopePaused: the user explicitly deferred. The scope itself stays
//     recoverable in Scope, but its start button/card must be invalidated.
//   - ScopeInvalid: the current scope is no longer valid (for example a
//     contradicting requirement); Scope is nil or only discussion context.
//
// A capable caller receives exactly one disposition per round; a legacy or
// incapable caller never receives one (Response.Scope stays nil and the
// existing single-item Draft/Confirm behaviour is unchanged).
const (
	ScopeKept     = "kept"
	ScopeReplaced = "replaced"
	ScopePaused   = "paused"
	ScopeInvalid  = "invalidated"
)

// ScopeOutcome is the typed scope disposition of one round (#957). It is
// the shared contract between Intake's semantic judgment and the
// Connector's durable scope ownership: the Connector persists exactly the
// Scope named here and never infers keep/replace/pause from message text.
//
// Authorized marks that Scope is the complete authorized scope handed to
// the trusted Connector for execution (the explicit or natural-language
// start). It is deliberately separate from any created receipt: model
// submission, authorization and creation acknowledgement remain distinct
// facts, and the Connector records creation outcomes in its own durable
// start groups, never inside this response.
type ScopeOutcome struct {
	// Disposition is one of the Scope* constants above.
	Disposition string `json:"disposition"`
	// Scope is the authoritative complete scope after this round. Kept
	// rounds may echo the unchanged scope; invalidated rounds leave it nil.
	Scope *ProposalScope `json:"scope,omitempty"`
	// Authorized marks Scope as the round's authorized execution handoff
	// to the trusted Connector. Never true together with ScopeInvalid, and
	// never a creation receipt.
	Authorized bool `json:"authorized,omitempty"`
}

// Valid reports whether the outcome names a known disposition and keeps
// its invariants (authorization requires a scope; an invalidated round
// never authorizes).
func (o ScopeOutcome) Valid() bool {
	switch o.Disposition {
	case ScopeKept, ScopeReplaced:
		return o.Scope != nil && (!o.Authorized || o.Scope.Validate() == nil)
	case ScopePaused:
		// An explicit deferral keeps the scope recoverable: it may carry it,
		// or leave it nil so the Connector pauses its own stored exact scope
		// (#957 contract). Either way it never authorizes execution.
		return !o.Authorized && (o.Scope == nil || o.Scope.Validate() == nil)
	case ScopeInvalid:
		return !o.Authorized && o.Scope == nil
	}
	return false
}
