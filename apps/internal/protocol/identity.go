package protocol

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// #1083 wave 1: the shared wire types for the unified team member identity
// (TeamIdentity, §2–3 of docs/design/team-identities-and-capabilities.zh-CN.md).
// This file holds only the wire contract: one scalar permission scope per
// identity, stable IDs, the layer-2 prompt/snippet/model/tools fields with
// nil-vs-empty preserved, the global→project append/override/local model and
// the ordered segment preview request/response. Storage, CRUD, the preview
// API and the Runner/Team consumption land in later waves; the legacy
// Project.WorkerProfiles field stays exactly as it is.

// IdentityRole is the single permission scope an identity is created with
// (§2.1). Strictly one value — an identity never holds several scopes, and
// the scope's ceiling is enforced by the program, never by a prompt.
type IdentityRole string

const (
	// IdentityRoleLead: 协调权 — owns delivery coordination, never produces
	// the final deliverable and never flips a review verdict.
	IdentityRoleLead IdentityRole = "lead"
	// IdentityRoleWorker: 成果产出权 — an isolated writable workspace and
	// responsibility for the deliverable handed back for integration.
	IdentityRoleWorker IdentityRole = "worker"
	// IdentityRoleReviewer: 正式评审权 — an isolated review copy whose
	// verdict gates release; invited members never become producers.
	IdentityRoleReviewer IdentityRole = "reviewer"
)

// BaseIdentityIDs lists the three built-in identities in canonical order.
// They always exist, are never deletable, and need no separate default
// role-binding indirection.
var BaseIdentityIDs = []string{"lead", "worker", "reviewer"}

// IsBaseIdentityID reports whether id names one of the three built-in
// identities.
func IsBaseIdentityID(id string) bool { return slices.Contains(BaseIdentityIDs, id) }

// ValidIdentityRole reports whether r is one of the three permission scopes.
func ValidIdentityRole(r IdentityRole) bool {
	return r == IdentityRoleLead || r == IdentityRoleWorker || r == IdentityRoleReviewer
}

// ValidIdentityID reports whether id is a stable identity ID. The three base
// IDs are always valid here even though ValidID reserves "lead" and
// "reviewer" as participant names elsewhere on the wire; every other ID
// follows ValidID, so custom identities can never collide with reserved
// participant names such as "review", "team", "system" or "all".
func ValidIdentityID(id string) bool {
	if IsBaseIdentityID(id) {
		return true
	}
	return ValidID(id)
}

// Identity effort and CLI are the optional model-preference scalars of the
// three-step model selection (§4.2). CLI values mirror the AI executors the
// Runner probes; effort values are the thinking-intensity steps the
// underlying CLIs expose.
const (
	IdentityCLICodex  = "codex"
	IdentityCLIClaude = "claude"
	IdentityCLIPi     = "pi"
)

// Identity effort values, in ascending intensity.
const (
	IdentityEffortMinimal = "minimal"
	IdentityEffortLow     = "low"
	IdentityEffortMedium  = "medium"
	IdentityEffortHigh    = "high"
)

// ValidIdentityCLI reports whether s names a known agent CLI tool.
func ValidIdentityCLI(s string) bool {
	return s == IdentityCLICodex || s == IdentityCLIClaude || s == IdentityCLIPi
}

// ValidIdentityEffort reports whether s is a known thinking-intensity step.
func ValidIdentityEffort(s string) bool {
	switch s {
	case IdentityEffortMinimal, IdentityEffortLow, IdentityEffortMedium, IdentityEffortHigh:
		return true
	}
	return false
}

// IdentityModel is the optional per-identity model preference: which agent
// CLI, which model on that CLI, and which thinking effort. Any field left
// empty inherits from the next layer (project → runner → global).
type IdentityModel struct {
	CLI    string `json:"cli,omitempty"`
	Model  string `json:"model,omitempty"`
	Effort string `json:"effort,omitempty"`
}

// Normalize validates one IdentityModel. Empty fields inherit; a set field
// must be well-formed.
func (m IdentityModel) Normalize() (IdentityModel, error) {
	if m.CLI != "" && !ValidIdentityCLI(m.CLI) {
		return m, fmt.Errorf("%w: unknown cli %q", ErrIdentityInvalid, m.CLI)
	}
	if m.Model != "" && !ValidID(m.Model) {
		return m, fmt.Errorf("%w: invalid model %q", ErrIdentityInvalid, m.Model)
	}
	if m.Effort != "" && !ValidIdentityEffort(m.Effort) {
		return m, fmt.Errorf("%w: unknown effort %q", ErrIdentityInvalid, m.Effort)
	}
	return m, nil
}

// ErrIdentityInvalid marks identity input the Server refuses before it
// touches storage: an invalid or reserved ID, an unknown permission scope,
// a malformed tool name, snippet reference or model preference. It is
// distinct from ErrIdentityExists and ErrIdentityNotFound, which the Server
// storage wave defines.
var ErrIdentityInvalid = errors.New("invalid team identity")

// TeamIdentity is one unified member identity: the merged replacement for
// the project-side WorkerProfiles and the Runner-side Specialists (§2.2).
// ID is stable across tasks and carries a legacy Profile.ID unchanged, so
// log archives and board `mine` attribution stay continuous.
//
// Tools preserves nil vs explicit empty: nil (JSON null or absent) keeps the
// role's full tool set; a non-nil slice — even empty — narrows the role's
// set to exactly those names. Tools can only subtract from the role's
// ceiling; it never grants anything beyond the permission scope.
//
// Enabled is tri-state on the wire: nil means enabled (the default), an
// explicit false disables the identity. Read EnabledOrTrue instead of the
// pointer so consumers cannot mistake absent for off.
type TeamIdentity struct {
	ID          string         `json:"id"`
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Role        IdentityRole   `json:"role"`
	Prompt      string         `json:"prompt,omitempty"`
	SnippetIDs  []string       `json:"snippet_ids,omitempty"`
	Model       *IdentityModel `json:"model,omitempty"`
	Tools       []string       `json:"tools"`
	Enabled     *bool          `json:"enabled,omitempty"`
}

// EnabledOrTrue reports the identity's enabled state; absent means enabled.
func (t TeamIdentity) EnabledOrTrue() bool { return t.Enabled == nil || *t.Enabled }

// LegacyProfileIdentity maps one legacy Project.WorkerProfiles entry to the
// unified identity it continues after upgrade (§5): the same stable ID, name
// and description, the 成果产出权 (worker) permission scope, enabled, and no
// prompt, snippets, model preference or tool narrowing — the legacy Profile
// never carried those fields. The stored WorkerProfiles field itself stays
// untouched; this conversion is what the Server storage wave will apply.
func LegacyProfileIdentity(p Profile) (TeamIdentity, error) {
	enabled := true
	id := TeamIdentity{
		ID:          p.ID,
		Name:        p.Name,
		Description: p.Description,
		Role:        IdentityRoleWorker,
		Enabled:     &enabled,
	}
	if !ValidIdentityID(id.ID) {
		return id, fmt.Errorf("%w: legacy profile has invalid id %q", ErrIdentityInvalid, p.ID)
	}
	return id, nil
}

// NormalizeIdentityInput validates one identity write and returns the record
// to store. Display fields are trimmed, a non-empty name is required, the
// ID must be a stable identity ID, the permission scope is mandatory and
// single, snippet references are ordered and deduplicated in first-seen
// order, tool names must be well-formed team tool names, and the optional
// model preference must parse. Whether every referenced snippet exists in
// the global library is the Server's reference check, not a wire-shape
// question, so it is not repeated here.
func NormalizeIdentityInput(in TeamIdentity) (TeamIdentity, error) {
	out := TeamIdentity{
		ID:          in.ID,
		Name:        strings.TrimSpace(in.Name),
		Description: strings.TrimSpace(in.Description),
		Role:        in.Role,
		Prompt:      in.Prompt,
		Model:       in.Model,
		Enabled:     in.Enabled,
	}
	if !ValidIdentityID(out.ID) {
		return out, fmt.Errorf("%w: invalid id %q", ErrIdentityInvalid, in.ID)
	}
	if out.Name == "" {
		return out, fmt.Errorf("%w: name is empty", ErrIdentityInvalid)
	}
	if !ValidIdentityRole(out.Role) {
		return out, fmt.Errorf("%w: unknown role %q", ErrIdentityInvalid, string(in.Role))
	}
	seen := map[string]bool{}
	for _, id := range in.SnippetIDs {
		if !ValidID(id) {
			return out, fmt.Errorf("%w: invalid snippet reference %q", ErrIdentityInvalid, id)
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		out.SnippetIDs = append(out.SnippetIDs, id)
	}
	for _, name := range in.Tools {
		if !ValidToolName(name) {
			return out, fmt.Errorf("%w: invalid tool name %q", ErrIdentityInvalid, name)
		}
		out.Tools = append(out.Tools, name)
	}
	if out.Model != nil {
		m, err := out.Model.Normalize()
		if err != nil {
			return out, err
		}
		out.Model = &m
	}
	return out, nil
}

// IdentityOverlayMode values name how a project treats one global identity.
const (
	// IdentityOverlayAppend (the default): keep the global prompt and
	// snippet list and append the project's own prompt text and snippet IDs
	// after them; an unset model preference inherits the global one.
	IdentityOverlayAppend = "append"
	// IdentityOverlayOverride ("clone independent"): the project edits the
	// whole prompt and snippet list itself and no longer follows later
	// global edits.
	IdentityOverlayOverride = "override"
)

// IdentityOverlay is one project's local decision about a global identity
// (§2.3). An empty Mode means append. In append mode only PromptAppend and
// SnippetIDsAppend take effect; in override mode only Prompt and
// SnippetIDs do. Enabled is the project-local stop: nil inherits, an
// explicit false hides the identity from this project's teams.
type IdentityOverlay struct {
	Mode             string   `json:"mode,omitempty"`
	PromptAppend     string   `json:"prompt_append,omitempty"`
	SnippetIDsAppend []string `json:"snippet_ids_append,omitempty"`
	Prompt           string   `json:"prompt,omitempty"`
	SnippetIDs       []string `json:"snippet_ids,omitempty"`
	Enabled          *bool    `json:"enabled,omitempty"`
}

// EnabledOrTrue reports the project-local enabled state; absent means on.
func (o IdentityOverlay) EnabledOrTrue() bool { return o.Enabled == nil || *o.Enabled }

// ValidateIdentityOverlay checks one overlay's shape: the mode (when set)
// is append or override, and only the fields of that mode are populated.
func ValidateIdentityOverlay(o IdentityOverlay) error {
	switch o.Mode {
	case "", IdentityOverlayAppend:
		if o.Prompt != "" || len(o.SnippetIDs) > 0 {
			return fmt.Errorf("%w: append overlay must not set prompt/snippet_ids", ErrIdentityInvalid)
		}
	case IdentityOverlayOverride:
		if o.PromptAppend != "" || len(o.SnippetIDsAppend) > 0 {
			return fmt.Errorf("%w: override overlay must not set prompt_append/snippet_ids_append", ErrIdentityInvalid)
		}
		seen := map[string]bool{}
		for _, id := range o.SnippetIDs {
			if !ValidID(id) {
				return fmt.Errorf("%w: invalid snippet reference %q", ErrIdentityInvalid, id)
			}
			if seen[id] {
				continue
			}
			seen[id] = true
		}
	default:
		return fmt.Errorf("%w: unknown overlay mode %q", ErrIdentityInvalid, o.Mode)
	}
	for _, id := range o.SnippetIDsAppend {
		if !ValidID(id) {
			return fmt.Errorf("%w: invalid snippet reference %q", ErrIdentityInvalid, id)
		}
	}
	return nil
}

// ProjectIdentities is a project's whole local identity layer: overlays of
// global identities plus project-exclusive identities. Local identities
// have no global upper layer — their prompt is written from scratch and
// they never inherit a global identity's prompt, snippets or model
// preference.
type ProjectIdentities struct {
	Overlays map[string]IdentityOverlay `json:"overlays,omitempty"`
	Local    []TeamIdentity             `json:"local,omitempty"`
}

// Preview segment kinds, in the fixed order the preview API emits them.
const (
	// PreviewSegmentBase: 层 1 系统权限与流程底座 — code-hardcoded read-only
	// invariants of the identity's permission scope.
	PreviewSegmentBase = "base"
	// PreviewSegmentGlobal: the global identity's layer-2 professional
	// guidance (description + prompt).
	PreviewSegmentGlobal = "global"
	// PreviewSegmentProjectOverride: the project's cloned independent layer 2.
	PreviewSegmentProjectOverride = "project_override"
	// PreviewSegmentProjectAppend: the project's appended layer-2 text.
	PreviewSegmentProjectAppend = "project_append"
	// PreviewSegmentSnippet: one mounted global snippet, expanded in mount
	// order; Source names the snippet.
	PreviewSegmentSnippet = "snippet"
	// PreviewSegmentNotice: the system's explicit closing declaration that
	// professional guidance never changes system authorization, tool
	// ceilings, project facts or the current task.
	PreviewSegmentNotice = "notice"
)

// PreviewSegment is one marked block of the assembled prompt. Kind is one of
// the PreviewSegment* values; Source carries the snippet ID for snippet
// segments.
type PreviewSegment struct {
	Kind   string `json:"kind"`
	Source string `json:"source,omitempty"`
	Body   string `json:"body"`
}

// IdentityPreviewRequest names what to assemble: a project (empty = global
// view only), an identity ID, and the permission scope simulated for the
// layer-1 base — defaulting to the identity's own role.
type IdentityPreviewRequest struct {
	Project     string       `json:"project,omitempty"`
	ID          string       `json:"id"`
	PreviewRole IdentityRole `json:"preview_role,omitempty"`
}

// EffectiveRole reports which permission scope the preview renders the
// layer-1 base for: the requested simulation when valid, else the
// identity's own role.
func (r IdentityPreviewRequest) EffectiveRole(id TeamIdentity) IdentityRole {
	if ValidIdentityRole(r.PreviewRole) {
		return r.PreviewRole
	}
	return id.Role
}

// IdentityPreviewResponse is the segmented full prompt preview (§3). The
// segments are ordered: the layer-1 base first, then the effective layer-2
// professional guidance in global → project_override / project_append
// order (a local project identity has only its own segment), then every
// mounted snippet in mount order, and finally the notice.
type IdentityPreviewResponse struct {
	ID       string           `json:"id"`
	Role     IdentityRole     `json:"role"`
	Model    *IdentityModel   `json:"model,omitempty"`
	Tools    []string         `json:"tools"`
	Enabled  bool             `json:"enabled"`
	Segments []PreviewSegment `json:"segments"`
}
