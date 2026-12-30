package protocol

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// #1086: the frozen identity snapshot the Server writes into a claimed Job
// (§3 运行期冻结快照 of docs/design/team-identities-and-capabilities.zh-CN.md).
// At claim time the Server resolves the project's effective identities —
// enabled ones only, with layer 2 already expanded (global + project
// append/override and every mounted snippet inlined in order), the concrete
// model selection (CLI, model, effort) per identity, and the narrowed tool
// whitelist — and freezes the whole set with a content digest. A Team in
// flight consumes exactly this snapshot; later background edits to prompts,
// identities or snippets never touch it. Layer 1 (the read-only system
// permission and process base) is program-owned and never travels in the
// snapshot; layer 3 (live facts) is assembled per turn by the Team.
//
// The field is optional with omitempty: an old Server sends a Job without
// it and a Runner falls back to its local models.specialists and Skills
// paths (§5), so the wire stays fully backward compatible in both
// directions. A present snapshot that fails validation makes the claim
// fail loudly with a diagnosable cause — never a silent fallback or an
// over-privileged start.

// IdentitySnapshot is the frozen set of effective identities for one job.
// Identities is ordered: base identities first in canonical order
// (lead, worker, reviewer), then custom identities in the Server's stable
// resolution order. Version is the deterministic content digest over the
// snapshot's exact bytes (SnapshotDigest).
type IdentitySnapshot struct {
	Version    string           `json:"version"`
	Identities []FrozenIdentity `json:"identities"`
}

// FrozenIdentity is one effective identity as frozen at claim time. Unlike
// TeamIdentity — which carries editable inputs and overlays — everything
// here is already resolved: Prompt is the complete expanded layer-2
// professional text (description, prompt segments and every mounted
// snippet, in order), and Model is the concrete resolved preference with no
// inheritance left.
//
// Tools preserves nil vs explicit empty exactly as the identity catalog
// does: nil (JSON null or absent) keeps the role's full tool set; a
// non-nil slice — even empty — is the narrowed whitelist to exactly those
// names. It can only subtract from the role's ceiling, never grant beyond
// it.
type FrozenIdentity struct {
	ID          string         `json:"id"`
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Role        IdentityRole   `json:"role"`
	Prompt      string         `json:"prompt,omitempty"`
	Model       *IdentityModel `json:"model,omitempty"`
	Tools       []string       `json:"tools"`
}

// IdentityRoleToolSet mirrors, in the shared protocol package, the tool
// ceiling each permission scope is actually offered at runtime. The Server
// catalog (apps/internal/server/identity_tools.go) and the Team runtime
// (apps/internal/team/tools.go toolsForBound + specialist.go
// checkRoleTools) are the two ends it keeps in step: common tools every
// role is offered, board tools only when the shared board is mounted,
// required tools a non-empty whitelist may never remove (the formal
// handoff floor), and optional tools runtime keeps narrowable.
//
// cv_comment is lead-only, as team/tools.go appends it inside the lead
// role switch only.
type IdentityRoleToolSet struct {
	Common   []string
	Board    []string
	Required []string
	Optional []string
}

// identityRoleToolCatalog is the single shared source for role-tool
// validation of frozen snapshots and identity writes. It mirrors
// team/tools.go toolsForBound(role, true, false) plus the cv_exec shell
// fallback; whenever the runtime tool definitions change, both this
// catalog and the Server mirror must be re-checked against it.
func identityRoleToolCatalog() map[IdentityRole]IdentityRoleToolSet {
	common := []string{"cv_team", "cv_talk", "cv_inbox"}
	board := []string{"cv_board_read", "cv_board_post"}
	return map[IdentityRole]IdentityRoleToolSet{
		IdentityRoleLead: {
			Common:   common,
			Board:    board,
			Required: []string{"cv_comment", "cv_team", "cv_talk", "cv_inbox", "cv_assign", "cv_stop", "cv_wait", "cv_integrate", "cv_review", "cv_needs_input", "cv_no_changes"},
			Optional: []string{"cv_exec", "cv_reset", "cv_withdraw_proposal", "cv_platform_verify"},
		},
		IdentityRoleWorker: {
			Common:   common,
			Board:    board,
			Required: []string{"cv_team", "cv_talk", "cv_inbox", "cv_done"},
			Optional: []string{"cv_exec", "cv_sync"},
		},
		IdentityRoleReviewer: {
			Common:   common,
			Board:    board,
			Required: []string{"cv_team", "cv_talk", "cv_inbox", "cv_approve", "cv_changes", "cv_wait"},
			Optional: []string{"cv_exec"},
		},
	}
}

// IdentityRoleOfferedTools returns every tool name the role can ever be
// offered, sorted, with duplicates removed.
func IdentityRoleOfferedTools(role IdentityRole) []string {
	set, ok := identityRoleToolCatalog()[role]
	if !ok {
		return nil
	}
	out := make([]string, 0, len(set.Common)+len(set.Board)+len(set.Required)+len(set.Optional))
	for _, list := range [][]string{set.Common, set.Board, set.Required, set.Optional} {
		for _, name := range list {
			if !slices.Contains(out, name) {
				out = append(out, name)
			}
		}
	}
	slices.Sort(out)
	return out
}

// IdentityRoleRequiredTools returns the tools a non-empty whitelist may
// never remove for the role: the communication and formal-handoff floor.
// An unknown role returns nil.
func IdentityRoleRequiredTools(role IdentityRole) []string {
	set, ok := identityRoleToolCatalog()[role]
	if !ok {
		return nil
	}
	return slices.Clone(set.Required)
}

// ValidateIdentityRoleTools checks one tool whitelist against the role's
// ceiling, sharing the rule the Server's identity catalog applies. nil
// keeps the role's full set; an explicit empty slice is the wire/store
// contract's deliberate "narrow to no tools" and is accepted here, as the
// Runner treats an empty allowlist as no narrowing for formal handoffs.
// A non-empty list must name only well-formed tools the role is offered
// and must keep every required tool. An unknown role is refused.
func ValidateIdentityRoleTools(role IdentityRole, tools []string) error {
	set, ok := identityRoleToolCatalog()[role]
	if !ok {
		return fmt.Errorf("%w: unknown role %q", ErrIdentityInvalid, string(role))
	}
	if tools == nil {
		return nil
	}
	offered := IdentityRoleOfferedTools(role)
	for _, name := range tools {
		if !ValidToolName(name) {
			return fmt.Errorf("%w: invalid tool name %q", ErrIdentityInvalid, name)
		}
		if !slices.Contains(offered, name) {
			return fmt.Errorf("%w: tool %q is never offered to the %s scope", ErrIdentityInvalid, name, role)
		}
	}
	if len(tools) == 0 {
		return nil
	}
	for _, name := range set.Required {
		if !slices.Contains(tools, name) {
			return fmt.Errorf("%w: %s allowlist must keep the required tool %q", ErrIdentityInvalid, role, name)
		}
	}
	return nil
}

// ErrSnapshotInvalid marks a frozen identity snapshot the Team refuses
// before it starts: a missing digest, a digest that does not match the
// frozen content, a missing or duplicated identity ID, an uncovered base
// role, a malformed field or a tool whitelist that exceeds the role's
// ceiling. It is distinct from ErrIdentityInvalid, which marks the input
// the identity catalog refuses.
var ErrSnapshotInvalid = errors.New("invalid identity snapshot")

// errSnapshotInvalid marks every snapshot refusal with both its own cause
// and the shared identity sentinel, so callers can match either.
var errSnapshotInvalid = fmt.Errorf("%w", ErrSnapshotInvalid)

// SnapshotDigest is the deterministic content digest of a frozen snapshot:
// the lowercase hex SHA-256 of its canonical JSON encoding, with the
// Version field itself excluded so the digest is computed over exactly the
// content it seals. Struct field order fixes the encoding; identity order,
// tool order and every byte of Prompt are all inside the hash, so any
// background change that would alter a Team's judgment basis yields a new
// digest.
func SnapshotDigest(s IdentitySnapshot) string {
	sealed := s
	sealed.Version = ""
	b, err := json.Marshal(sealed)
	if err != nil {
		// FrozenIdentity holds no exotic types; marshaling cannot fail.
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Freeze sets Version to the snapshot's content digest and returns the
// frozen value to send.
func (s IdentitySnapshot) Freeze() IdentitySnapshot {
	s.Version = SnapshotDigest(s)
	return s
}

// Validate checks the snapshot's own structure and its frozen digest:
//
//   - Version must be present and must equal SnapshotDigest of the
//     content, so any drift between the digest and the frozen bytes is a
//     loud refusal, never a silent acceptance;
//   - every identity has a valid unique stable ID, a non-empty name, a
//     valid role and a valid optional model preference;
//   - tool whitelists stay within the role's ceiling
//     (ValidateIdentityRoleTools);
//   - the three canonical base identities exist and each carries exactly
//     its matching role (lead→lead, worker→worker, reviewer→reviewer) —
//     the base trio is the team's shape by convention; custom identities
//     may share a base role but never substitute for the canonical pair,
//     and a project may narrow an identity's tools but never leave a role
//     without its canonical member.
func (s IdentitySnapshot) Validate() error {
	if s.Version == "" {
		return fmt.Errorf("%w: missing content digest", errSnapshotInvalid)
	}
	if got := SnapshotDigest(s); got != s.Version {
		return fmt.Errorf("%w: content digest mismatch: frozen %q, computed %q", errSnapshotInvalid, s.Version, got)
	}
	if len(s.Identities) == 0 {
		return fmt.Errorf("%w: no identities", errSnapshotInvalid)
	}
	covered := map[string]bool{}
	seen := map[string]bool{}
	for i, id := range s.Identities {
		switch {
		case !ValidIdentityID(id.ID):
			return fmt.Errorf("%w: identity %d: invalid id %q", errSnapshotInvalid, i, id.ID)
		case seen[id.ID]:
			return fmt.Errorf("%w: identity id %q is frozen more than once", errSnapshotInvalid, id.ID)
		case strings.TrimSpace(id.Name) == "":
			return fmt.Errorf("%w: identity %q: name is empty", errSnapshotInvalid, id.ID)
		case !ValidIdentityRole(id.Role):
			return fmt.Errorf("%w: identity %q: unknown role %q", errSnapshotInvalid, id.ID, string(id.Role))
		}
		seen[id.ID] = true
		covered[id.ID] = true
		if IsBaseIdentityID(id.ID) && id.Role != IdentityRole(id.ID) {
			return fmt.Errorf("%w: canonical identity %q must carry the %s role, got %q", errSnapshotInvalid, id.ID, id.ID, string(id.Role))
		}
		if id.Model != nil {
			n, err := id.Model.Normalize()
			if err != nil {
				return fmt.Errorf("%w: identity %q: %v", errSnapshotInvalid, id.ID, err)
			}
			// A frozen model preference is already resolved: concrete CLI and
			// model, effort optional. Partial preferences are an inheritance
			// concept of the identity catalog (IdentityModel.Normalize accepts
			// them there); once frozen they would leave the Team guessing.
			if n.CLI == "" || n.Model == "" {
				return fmt.Errorf("%w: identity %q: frozen model must be concrete (cli and model set), got cli %q model %q", errSnapshotInvalid, id.ID, n.CLI, n.Model)
			}
		}
		if err := ValidateIdentityRoleTools(id.Role, id.Tools); err != nil {
			return fmt.Errorf("%w: identity %q: %v", errSnapshotInvalid, id.ID, err)
		}
	}
	for _, id := range BaseIdentityIDs {
		if !covered[id] {
			return fmt.Errorf("%w: no %s identity", errSnapshotInvalid, id)
		}
	}
	return nil
}
