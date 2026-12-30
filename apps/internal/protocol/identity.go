package protocol

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// #1083: the shared wire contract for the unified team member identity
// (TeamIdentity, §2–3 of docs/design/team-identities-and-capabilities.zh-CN.md).
// This file holds the wire shape and the pure shape validation only: one
// scalar permission scope per identity, stable IDs, the layer-2
// prompt/snippet/model/tools fields with nil-vs-empty preserved, the
// global→project append/override/local model and the ordered segment preview
// request/response. Storage, CRUD, the preview API and the Runner/Team
// consumption land in later waves; the legacy Project.WorkerProfiles field
// stays exactly as it is.
//
// Model preferences (CLI, model, effort) are validated as well-formed tokens,
// not enumerated vocabularies: the design fixes no effort list, model
// identifiers include bare names, dated names and provider/model pairs, and a
// custom CLI may be any executor. Whether a Runner actually offers a CLI,
// model or effort level is capability matching (§4.3) and stays out of this
// file. Whether a referenced snippet exists in the global library is the
// Server store's check against its catalog.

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

// Identity CLI, effort and model are the optional model-preference scalars
// of the three-step model selection (§4.2): which agent CLI, which model on
// that CLI, and which thinking effort. They are validated as well-formed
// tokens only — whether a given CLI actually offers a model or an effort
// level is a Runner capability question (§4.3) and belongs to dispatch,
// never to this wire shape.
const (
	IdentityCLICodex  = "codex"
	IdentityCLIClaude = "claude"
	IdentityCLIPi     = "pi"
)

// ValidIdentityCLI reports whether s is a well-formed agent CLI name: one
// lowercase token ([a-z0-9][a-z0-9._-]*) within the same 64-byte identifier
// bound ValidID uses everywhere else on the wire. The three constants above
// are the canonical names; a wrapper or future CLI is not refused by an
// enumeration the design never fixed. Whether the CLI exists on a Runner is
// capability matching, which this package leaves out.
func ValidIdentityCLI(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for i, c := range s {
		if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' {
			continue
		}
		if i > 0 && (c == '.' || c == '_' || c == '-') {
			continue
		}
		return false
	}
	return true
}

// ValidIdentityEffort reports whether s is a well-formed thinking-effort
// token: one lowercase word ([a-z][a-z0-9_-]*) within the same 64-byte
// identifier bound ValidID uses everywhere else on the wire. The design
// fixes no effort vocabulary and the CLIs already accept a `<thinking>`
// suffix (Pi `provider/id:<thinking>`), so named levels such as "low",
// "high", "xhigh" or "minimal" are carried, not enumerated; an empty effort
// inherits. A malformed token is refused.
func ValidIdentityEffort(s string) bool {
	if s == "" || len(s) > 64 || s[0] < 'a' || s[0] > 'z' {
		return false
	}
	for _, c := range s[1:] {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// ValidIdentityModel reports whether s is a well-formed model identifier:
// a bare model name ("sonnet", "glm-5.3", "gpt-5.4", a dated
// "claude-sonnet-4-5-20250929") or a provider/model pair
// ("zai-coding-cn/glm-5.3", Pi's documented provider/id form). Each part is
// [A-Za-z0-9][A-Za-z0-9._-]*; at most one slash; at most 128 bytes — the
// same single-line identifier bound the protocol already uses for board and
// platform IDs — and no whitespace or control characters. An empty model
// inherits.
func ValidIdentityModel(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	parts := strings.Split(s, "/")
	if len(parts) > 2 {
		return false
	}
	for _, part := range parts {
		if !validIdentityModelPart(part) {
			return false
		}
	}
	return true
}

func validIdentityModelPart(s string) bool {
	if s == "" {
		return false
	}
	for i, c := range s {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' {
			continue
		}
		if i > 0 && (c == '.' || c == '_' || c == '-') {
			continue
		}
		return false
	}
	return true
}

// IdentityModel is the optional per-identity model preference: which agent
// CLI, which model on that CLI, and which thinking effort. Any field left
// empty inherits from the next layer (project → runner → global).
type IdentityModel struct {
	CLI    string `json:"cli,omitempty"`
	Model  string `json:"model,omitempty"`
	Effort string `json:"effort,omitempty"`
}

// Normalize returns the trimmed preference and validates every set field.
// Empty fields inherit; set fields must be well-formed (ValidIdentityCLI,
// ValidIdentityModel, ValidIdentityEffort).
func (m IdentityModel) Normalize() (IdentityModel, error) {
	out := IdentityModel{CLI: strings.TrimSpace(m.CLI), Model: strings.TrimSpace(m.Model), Effort: strings.TrimSpace(m.Effort)}
	if out.CLI != "" && !ValidIdentityCLI(out.CLI) {
		return out, fmt.Errorf("%w: invalid cli %q", ErrIdentityInvalid, m.CLI)
	}
	if out.Model != "" && !ValidIdentityModel(out.Model) {
		return out, fmt.Errorf("%w: invalid model %q", ErrIdentityInvalid, m.Model)
	}
	if out.Effort != "" && !ValidIdentityEffort(out.Effort) {
		return out, fmt.Errorf("%w: invalid effort %q", ErrIdentityInvalid, m.Effort)
	}
	return out, nil
}

// Clone returns a copy whose pointer and slices never alias the original,
// so callers can normalize or store a value without mutating the input.
func (m *IdentityModel) Clone() *IdentityModel {
	if m == nil {
		return nil
	}
	c := *m
	return &c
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

// LegacyProfileIdentity maps one legacy Project.WorkerProfiles value to the
// unified identity it continues after upgrade (§5): the same stable ID,
// name and description, the 成果产出权 (worker) permission scope, enabled,
// and no prompt, snippets, model preference or tool narrowing — the legacy
// Profile never carried those fields. The mapping is defined over the map
// value's Profile.ID (never the alias key), and a Profile whose ID is one of
// the base IDs still maps here with worker semantics — the caller reconciles
// it with the existing base identity instead of creating a duplicate. The
// stored WorkerProfiles field itself stays untouched.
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
// model preference must parse.
//
// Tools keeps the nil-vs-empty distinction the wire carries: nil (and an
// absent field) stays nil and inherits the role's full set, while an
// explicit empty whitelist stays a non-nil empty slice (narrowing to no
// tools) — and that distinction must survive a persistence JSON round trip.
//
// Whether every referenced snippet exists in the global library is the
// Server's reference check against the library, not a wire-shape question,
// so it is not repeated here.
func NormalizeIdentityInput(in TeamIdentity) (TeamIdentity, error) {
	out := TeamIdentity{
		ID:          in.ID,
		Name:        strings.TrimSpace(in.Name),
		Description: strings.TrimSpace(in.Description),
		Role:        in.Role,
		Prompt:      in.Prompt,
		Model:       in.Model.Clone(),
		Tools:       cloneIdentityTools(in.Tools),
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
	for _, name := range out.Tools {
		if !ValidToolName(name) {
			return out, fmt.Errorf("%w: invalid tool name %q", ErrIdentityInvalid, name)
		}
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

// cloneIdentityTools copies an optional tool whitelist while preserving nil
// vs explicit empty: nil stays nil (inherit the role's full set) and a
// non-nil slice — even empty — stays non-nil. The copy never aliases the
// caller's backing array.
func cloneIdentityTools(in []string) []string {
	if in == nil {
		return nil
	}
	return append(make([]string, 0, len(in)), in...)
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
// SnippetIDs do. Model and Tools are the project-local model preference and
// tool narrowing, valid in either mode: a nil Model inherits the global
// preference (a non-nil Model overrides per field, an empty sub-field still
// inheriting), and nil Tools inherits the global/base tool set while a
// non-nil slice — even empty — narrows to exactly those names. Enabled is
// the project-local stop: nil inherits, an explicit false hides the identity
// from this project's teams.
type IdentityOverlay struct {
	Mode             string         `json:"mode,omitempty"`
	PromptAppend     string         `json:"prompt_append,omitempty"`
	SnippetIDsAppend []string       `json:"snippet_ids_append,omitempty"`
	Prompt           string         `json:"prompt,omitempty"`
	SnippetIDs       []string       `json:"snippet_ids,omitempty"`
	Model            *IdentityModel `json:"model,omitempty"`
	Tools            []string       `json:"tools"`
	Enabled          *bool          `json:"enabled,omitempty"`
}

// EnabledOrTrue reports the project-local enabled state; absent means on.
func (o IdentityOverlay) EnabledOrTrue() bool { return o.Enabled == nil || *o.Enabled }

// ValidateIdentityOverlay checks one overlay's shape: the mode (when set)
// is append or override, only the fields of that mode are populated, every
// snippet reference is a well-formed ID in the mode's own field, the
// optional model preference is well-formed and every tool name is a
// well-formed team tool name. The model and tools fields apply in both
// modes.
func ValidateIdentityOverlay(o IdentityOverlay) error {
	switch o.Mode {
	case "", IdentityOverlayAppend:
		if o.Prompt != "" || len(o.SnippetIDs) > 0 {
			return fmt.Errorf("%w: append overlay must not set prompt/snippet_ids", ErrIdentityInvalid)
		}
		for _, id := range o.SnippetIDsAppend {
			if !ValidID(id) {
				return fmt.Errorf("%w: invalid snippet reference %q", ErrIdentityInvalid, id)
			}
		}
	case IdentityOverlayOverride:
		if o.PromptAppend != "" || len(o.SnippetIDsAppend) > 0 {
			return fmt.Errorf("%w: override overlay must not set prompt_append/snippet_ids_append", ErrIdentityInvalid)
		}
		for _, id := range o.SnippetIDs {
			if !ValidID(id) {
				return fmt.Errorf("%w: invalid snippet reference %q", ErrIdentityInvalid, id)
			}
		}
	default:
		return fmt.Errorf("%w: unknown overlay mode %q", ErrIdentityInvalid, o.Mode)
	}
	if o.Model != nil {
		if _, err := o.Model.Normalize(); err != nil {
			return err
		}
	}
	for _, name := range o.Tools {
		if !ValidToolName(name) {
			return fmt.Errorf("%w: invalid tool name %q", ErrIdentityInvalid, name)
		}
	}
	return nil
}

// NormalizeIdentityOverlay validates one overlay and returns the value to
// store: the mode is canonicalized (empty → append), snippet references are
// deduplicated in first-seen order in the mode's own field, the model
// preference is trimmed/validated and tools cloned, with nil-vs-explicit-
// empty Tools preserved exactly as in NormalizeIdentityInput. A field
// belonging to the other mode is refused rather than silently dropped.
func NormalizeIdentityOverlay(o IdentityOverlay) (IdentityOverlay, error) {
	out := IdentityOverlay{
		Mode:             o.Mode,
		PromptAppend:     o.PromptAppend,
		SnippetIDsAppend: o.SnippetIDsAppend,
		Prompt:           o.Prompt,
		SnippetIDs:       o.SnippetIDs,
		Model:            o.Model.Clone(),
		Tools:            cloneIdentityTools(o.Tools),
		Enabled:          o.Enabled,
	}
	if out.Mode == "" {
		out.Mode = IdentityOverlayAppend
	}
	if err := ValidateIdentityOverlay(out); err != nil {
		return out, err
	}
	if out.Mode == IdentityOverlayOverride {
		out.SnippetIDs = dedupeIdentityIDs(out.SnippetIDs)
		out.SnippetIDsAppend = nil
	} else {
		out.SnippetIDsAppend = dedupeIdentityIDs(out.SnippetIDsAppend)
		out.SnippetIDs = nil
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

// dedupeIdentityIDs keeps the first occurrence of each ID in order; a nil
// or empty input yields nil.
func dedupeIdentityIDs(ids []string) []string {
	if len(ids) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

// ProjectIdentities is a project's whole local identity layer: overlays of
// global identities plus project-exclusive identities. Local identities
// have no global upper layer — their prompt is written from scratch and
// they never inherit a global identity's prompt, snippets or model
// preference.
type ProjectIdentities struct {
	Overlays map[string]IdentityOverlay `json:"overlays,omitempty"`
	Local    []TeamIdentity             `json:"local,omitempty"`
	// Default is the project-level fallback model preference (§4.2):
	// `项目内具体身份 > 项目兜底 > Runner 级默认 > 全局兜底`. A nil pointer
	// means the layer sets nothing and every identity inherits downward; a
	// non-nil one folds per field under each identity's own preference and
	// over the Runner default and global fallback. Well-formedness is the
	// IdentityModel.Normalize contract; whether a Runner actually offers the
	// resolved CLI/model stays capability matching (§4.3) at the Server.
	Default *IdentityModel `json:"default,omitempty"`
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

// Validate checks a preview request's own shape: the identity ID must be a
// stable identity ID, and an explicit PreviewRole (non-empty) must be one of
// the three permission scopes. An absent PreviewRole is valid and defaults
// to the identity's own role; an explicitly invalid one is refused here so
// the Server answers 4xx instead of silently rendering some other role.
func (r IdentityPreviewRequest) Validate() error {
	if !ValidIdentityID(r.ID) {
		return fmt.Errorf("%w: invalid identity id %q", ErrIdentityInvalid, r.ID)
	}
	if r.PreviewRole != "" && !ValidIdentityRole(r.PreviewRole) {
		return fmt.Errorf("%w: unknown preview role %q", ErrIdentityInvalid, string(r.PreviewRole))
	}
	return nil
}

// EffectiveRole reports which permission scope the preview renders the
// layer-1 base for: the requested simulation when present, else the
// identity's own role. Only an absent PreviewRole defaults; an explicitly
// invalid one is refused by Validate (and returns the identity's own role
// here so a caller that skipped Validate never invents a scope).
func (r IdentityPreviewRequest) EffectiveRole(id TeamIdentity) IdentityRole {
	if r.PreviewRole != "" && ValidIdentityRole(r.PreviewRole) {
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
