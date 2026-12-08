// Package reconcile defines the recovery policy for durable external operations.
//
// The package is the single authority for two things: which human actions a
// journaled operation permits (capability selection, consumed identically by
// the GitHub and Feishu notification surfaces, their reply routes, the
// transactional HITL layer and the runner), and the exact command-to-intent
// interpretation of human replies. It never classifies free-form text.
package reconcile

import "strings"

type Kind string

const (
	None         Kind = ""
	Invalid      Kind = "invalid"
	Push         Kind = "push"
	CreatePR     Kind = "create_pr"
	UpdatePRBody Kind = "update_pr_body"
	// UpdateGitHubMetadata journals the narrow Lead-interpreted GitHub
	// metadata delivery (source issue body, PR title). Its recovery is a
	// reconcile-first read of the exact field before any write, and it binds
	// only to the confirmed pushed candidate.
	UpdateGitHubMetadata Kind = "update_github_metadata"
	Merge                Kind = "merge"
	// Known-merged inspection phases journaled after an acknowledged merge:
	// verifying the exact merged commit (verify_merge) and closing the source
	// issue (close_issue). They permit resume and cancel only — never the
	// explicit delivery confirmation or the merge-replaying resolve-unmerged.
	VerifyMerge Kind = "verify_merge"
	CloseIssue  Kind = "close_issue"
)

// Durable action names. Resume and ResolveUnmerged are the wire actions of
// the existing request enums, routes and schema. ResumeConfirm is the
// distinct internal queued action prefix persisted in the existing
// reconcile_action field when a human explicitly authorized recovery of a
// journaled delivery operation with the exact literal /resume --confirm
// command; it is never a wire action. The queued value encodes the current
// kind:identity so execution stays bound to exactly one journaled operation.
const (
	Resume          = "resume"
	ResumeConfirm   = "resume_confirm"
	ResolveUnmerged = "resolve_unmerged"
	Cancel          = "cancel"
)

// Exact reply commands. Interpretation is exact-match only; the explicit
// delivery command is the plain literal /resume --confirm with no argument.
const (
	ResumeCommand       = "/resume"
	ConfirmCommandText  = "/resume --confirm"
	RetryMergeCommand   = "/retry-merge"
	ResolveCommand      = "/resolve-unmerged"
	ResolveCommandAlias = "/resolve_unmerged" // existing deterministic alias
	CancelCommand       = "/cancel"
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
		case Push, CreatePR, UpdatePRBody, UpdateGitHubMetadata, Merge, VerifyMerge, CloseIssue:
			return Effect{Kind: Kind(kind), Identity: identity}
		}
	}
	return Effect{Kind: Invalid}
}

// Record renders the journaled operation identity ("kind:identity");
// "" when there is none.
func (e Effect) Record() string {
	if e.Kind == None || e.Kind == Invalid || e.Identity == "" {
		return ""
	}
	return string(e.Kind) + ":" + e.Identity
}

// Allows reports which actions the journal permits. Phase, task ownership
// and remote prerequisites are checked by the daemon at their own boundaries.
// The explicit delivery authorization exists only for the journaled delivery
// writes; /resolve-unmerged is explicit only for merge.
func (e Effect) Allows(action string) bool {
	switch action {
	case Cancel:
		return true
	case Resume:
		return e.Kind != Invalid
	case ResumeConfirm:
		switch e.Kind {
		case Push, CreatePR, UpdatePRBody, UpdateGitHubMetadata:
			return true
		}
		return false
	case ResolveUnmerged:
		return e.Kind == Merge
	default:
		return false
	}
}

// ConfirmCommand is the exact public reply command that explicitly
// authorizes recovery of the journaled operation; "" when the effect has no
// explicit recovery form. Delivery writes confirm through the literal
// "/resume --confirm"; a merge confirms through "/resolve-unmerged" only.
// The known-merged inspection phases (verify_merge, close_issue) have no
// explicit form: plain /resume replays their inspection-only finalization.
func (e Effect) ConfirmCommand() string {
	switch e.Kind {
	case Push, CreatePR, UpdatePRBody, UpdateGitHubMetadata:
		return ConfirmCommandText
	case Merge:
		return ResolveCommand
	default:
		return ""
	}
}

// ConfirmAction encodes the explicit authorization for exactly this effect
// as the internal queued action persisted in the existing reconcile_action
// field; only the journaled delivery writes bind this way (a merge is
// explicitly authorized through resolve_unmerged and verified against the
// reviewed HEAD at execution, and the known-merged inspection phases never
// queue an explicit authorization). Execution re-derives the value from the
// current journal and compares, so a stale authorization never applies to a
// different operation.
func (e Effect) ConfirmAction() string {
	switch e.Kind {
	case Push, CreatePR, UpdatePRBody, UpdateGitHubMetadata:
		return ResumeConfirm + ":" + e.Record()
	}
	return ""
}

// Authorizes reports whether a persisted queued action is the live explicit
// authorization for exactly the current journaled operation.
func (e Effect) Authorizes(action string) bool {
	return action != "" && action == e.ConfirmAction()
}

// Interpret maps one exact reply command to the durable wire action and
// reports whether it carries explicit recovery authorization. ok is false
// for anything that is not one of the effect's commands: unknown text never
// falls through to an action, and a command that the durable operation does
// not permit is not an action either.
func (e Effect) Interpret(text string) (action string, confirmed bool, ok bool) {
	text = strings.TrimSpace(text)
	switch text {
	case CancelCommand:
		return Cancel, false, true
	case ResumeCommand:
		if e.Allows(Resume) {
			return Resume, false, true
		}
	case ConfirmCommandText:
		// The literal /resume --confirm authorizes delivery recovery; the
		// operation itself is bound internally via ConfirmAction.
		if e.Allows(ResumeConfirm) {
			return Resume, true, true
		}
	case RetryMergeCommand, ResolveCommand, ResolveCommandAlias:
		// Explicit recovery is a merge-only operation: delivery records
		// never accept it on any surface, and the known-merged inspection
		// phases recover through plain /resume only.
		if e.Kind == Merge && e.Allows(ResolveUnmerged) {
			return ResolveUnmerged, true, true
		}
	}
	return "", false, false
}

// Diagnostic removes the command suffixes used by older startup producers.
// Existing persisted attentions can be rendered by either channel.
func Diagnostic(reason string) string {
	reason = strings.TrimSuffix(reason, " If the merge did not land, use resolve_unmerged.")
	return strings.TrimSuffix(reason, " If the remote write did not happen, use resume.")
}
