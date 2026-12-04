// Package reconcile defines the recovery policy for durable external operations.
package reconcile

import "strings"

type Kind string

const (
	None         Kind = ""
	Invalid      Kind = "invalid"
	Push         Kind = "push"
	CreatePR     Kind = "create_pr"
	UpdatePRBody Kind = "update_pr_body"
	Merge        Kind = "merge"
)

const (
	Resume          = "resume"
	ResolveUnmerged = "resolve_unmerged"
	Cancel          = "cancel"
)

type Effect struct {
	Kind     Kind
	Identity string
}

// Parse reads the existing kind:identity journal format.
func Parse(record string) Effect {
	if record == "" {
		return Effect{Kind: None}
	}
	kind, identity, found := strings.Cut(record, ":")
	if found && strings.TrimSpace(identity) != "" {
		switch Kind(kind) {
		case Push, CreatePR, UpdatePRBody, Merge:
			return Effect{Kind: Kind(kind), Identity: identity}
		}
	}
	return Effect{Kind: Invalid}
}

// Allows reports which actions the journal permits. Phase, task ownership
// and remote prerequisites are checked by the daemon at their own boundaries.
func (e Effect) Allows(action string) bool {
	switch action {
	case Cancel:
		return true
	case Resume:
		return e.Kind != Invalid
	case ResolveUnmerged:
		return e.Kind != None && e.Kind != Invalid
	default:
		return false
	}
}

// Diagnostic removes the command suffixes used by older startup producers.
// Existing persisted attentions can be rendered by either channel.
func Diagnostic(reason string) string {
	reason = strings.TrimSuffix(reason, " If the merge did not land, use resolve_unmerged.")
	return strings.TrimSuffix(reason, " If the remote write did not happen, use resume.")
}
