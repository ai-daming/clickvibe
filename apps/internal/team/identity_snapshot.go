package team

import (
	"fmt"
	"slices"

	protocol "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// #1086: Team-side consumption of the Server-frozen identity snapshot. When
// a claimed Job carries identity_snapshot, the run binds every role from the
// frozen identities instead of the Runner-local models.specialists, and the
// Lead staffs workers and reviewers from the same frozen set — including
// custom identities, shown under # Specialists by their unified ID. Layer 1
// (the role text and tool ceiling in session.go and tools.go) stays
// program-owned: a frozen identity can only add professional guidance and
// subtract tools, never cross the role boundary. The snapshot's expanded
// layer-2 prompt and concrete model replace the local definition and its
// skill-file paths, so a later background edit can never drift an in-flight
// Team. An absent snapshot (old Server) keeps the full legacy local path
// untouched; a present-but-invalid snapshot fails the run before any member
// starts, with the protocol validator's diagnosable cause.

// identityModelArgv resolves one frozen concrete model preference to the
// launch argv the member runs, reusing each native adapter's own launch
// convention (verified against the installed CLIs' --help):
//
//   - codex runs non-interactively through its native exec subcommand and
//     reads the prompt from stdin via the trailing "-" (the member session
//     adapter classifies `codex exec ... -`); the thinking effort rides the
//     documented `-c model_reasoning_effort=<effort>` override;
//   - claude runs non-interactively through its print entry `-p`, with
//     `--model` and the native `--effort <effort>` flag;
//   - pi runs non-interactively through its print entry `-p`, with the
//     model as `--model` and the thinking effort carried as the documented
//     `:<effort>` suffix on the model token (`provider/id:<thinking>`).
//
// Any other (wrapper) CLI keeps the bounded generic handling: the CLI as
// the entry with `--model <model>[:<effort>]`. A frozen preference is
// always concrete (protocol.Validate enforces cli and model); a nil
// preference keeps the role's configured command.
func identityModelArgv(m *protocol.IdentityModel) []string {
	if m == nil || m.CLI == "" || m.Model == "" {
		return nil
	}
	switch protocol.CommandName([]string{m.CLI}) {
	case nativeCLICodex:
		argv := []string{m.CLI, "exec", "--model", m.Model}
		if m.Effort != "" {
			argv = append(argv, "-c", "model_reasoning_effort="+m.Effort)
		}
		return append(argv, "-")
	case nativeCLIClaude:
		argv := []string{m.CLI, "-p", "--model", m.Model}
		if m.Effort != "" {
			argv = append(argv, "--effort", m.Effort)
		}
		return argv
	case nativeCLIPi:
		name := m.Model
		if m.Effort != "" {
			name += ":" + m.Effort
		}
		return []string{m.CLI, "--model", name, "-p"}
	}
	name := m.Model
	if m.Effort != "" {
		name += ":" + m.Effort
	}
	return []string{m.CLI, "--model", name}
}

// snapshotModels resolves the frozen snapshot into the effective Models one
// run binds: every frozen identity becomes a professional definition keyed
// by its unified ID, the three canonical identities bind their matching
// roles, and the Runner-local base commands stay as the fallback for an
// identity without a frozen model. Skills are never carried — layer 2 is
// already expanded in the frozen prompt — and every other Runner-level
// fact (fallbacks, guardrails, limits) passes through unchanged.
func snapshotModels(local protocol.Models, snap protocol.IdentitySnapshot) protocol.Models {
	out := local
	out.Specialists = make([]protocol.Specialist, 0, len(snap.Identities))
	for _, id := range snap.Identities {
		out.Specialists = append(out.Specialists, protocol.Specialist{
			ID:          id.ID,
			Name:        id.Name,
			Description: id.Description,
			Prompt:      id.Prompt,
			Model:       identityModelArgv(id.Model),
			Tools:       slices.Clone(id.Tools),
			Role:        string(id.Role),
		})
	}
	out.Bindings = map[string]string{
		"lead":     "lead",
		"worker":   "worker",
		"reviewer": "reviewer",
	}
	return out
}

// bindFrozenRoles snapshots, once per run, what each canonical role runs
// with when the Server froze the identities: the same freeze as bindRoles —
// definition clone, role-ceiling tool check, resolved command and content
// version — minus the Runner-local structural validation, which the
// protocol's snapshot validator already replaced. Every canonical identity
// is required by the snapshot contract, so each role always runs the frozen
// professional text; a role without a frozen model keeps its configured
// command.
func bindFrozenRoles(models protocol.Models, skills map[string][]skill) (map[string]*roleBinding, error) {
	binds := make(map[string]*roleBinding, len(bindingRoles))
	for _, role := range bindingRoles {
		b := &roleBinding{argv: slices.Clone(models.Command(role))}
		sp, err := bindSpecialist(models, role, skills)
		if err != nil {
			return nil, fmt.Errorf("frozen identity %q: %v", role, err)
		}
		if err := checkDeclaredRole(role, &sp); err != nil {
			return nil, fmt.Errorf("frozen identity %q: %v", role, err)
		}
		if err := checkRoleTools(role, &sp); err != nil {
			return nil, fmt.Errorf("frozen identity %q: %v", role, err)
		}
		sp.version = definitionVersion(sp, b.argv)
		b.prof = &sp
		binds[role] = b
	}
	return binds, nil
}

// applyIdentitySnapshot validates an optional frozen snapshot and, when
// present, returns the effective Models the run consumes. Validation runs
// before anything else in the run, so an invalid or over-privileged
// snapshot fails with a diagnosable cause before any member, worktree or
// log event exists — never a silent fallback and never a partial start.
func applyIdentitySnapshot(models protocol.Models, snap *protocol.IdentitySnapshot) (protocol.Models, error) {
	if snap == nil {
		return models, nil // legacy: old Server, keep the local path untouched
	}
	if err := snap.Validate(); err != nil {
		return protocol.Models{}, fmt.Errorf("identity snapshot: %v", err)
	}
	return snapshotModels(models, *snap), nil
}
