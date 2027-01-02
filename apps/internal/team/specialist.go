package team

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// bindingRoles are the actual team roles a professional definition can be
// bound to via models.bindings, iterated in this fixed order so bindings
// freeze deterministically. Structural validation of roles, references and
// definitions lives in protocol.ValidateSpecialists, which bindRoles calls.
var bindingRoles = []string{"lead", "worker", "reviewer"}

// skill is one skill file's frozen content, loaded at Team start from a path
// explicitly provided in the trusted Runner configuration.
type skill struct {
	Name string `json:"name"`
	Body string `json:"body"`
}

// specialist is the frozen snapshot a role's members run with: a copy of the
// professional definition plus the loaded skill contents and a content
// version. The snapshot is taken once when the Team starts; config reloads,
// renames and later edits never rewrite the guidance behind judgments
// already made.
type specialist struct {
	def     protocol.Specialist
	skills  []skill
	version string // hex prefix of the snapshot's canonical content hash
}

// specialistIdentity is a member's public logical identity (#1197): the
// frozen specialist definition ID — the same ID the member's specialist
// section already cites. A plain role member (no professional binding) has
// no provable identity: empty, never the roster ID, which is a per-run
// label that must not be read back as an identity.
func specialistIdentity(m *member) string {
	if m == nil || m.prof == nil {
		return ""
	}
	return m.prof.def.ID
}

// roleBinding freezes, once per team run, what one role runs with: the
// professional definition snapshot and the resolved command, cloned from
// the configuration so later edits never reach running members.
type roleBinding struct {
	prof *specialist
	argv []string
}

// bindRoles snapshots, once per Team run, what each role runs with. An
// unknown binding key or reference, an unreadable skill file and an
// allowlist that conflicts with the role fail here with a diagnosis, before
// any member or log event exists. Roles without a binding keep their role
// defaults. The skills map is the run's shared skill cache: definitions
// bound to a role and definitions the Lead picks dynamically for members
// read every skill file once and freeze to the same content version.
func bindRoles(models protocol.Models, skills map[string][]skill) (map[string]*roleBinding, error) {
	if err := models.ValidateSpecialists(); err != nil {
		return nil, err
	}
	loaded := skills
	binds := make(map[string]*roleBinding, len(bindingRoles))
	for _, role := range bindingRoles {
		b := &roleBinding{argv: slices.Clone(models.Command(role))}
		if id := models.Bindings[role]; id != "" {
			sp, err := bindSpecialist(models, id, loaded)
			if err != nil {
				return nil, fmt.Errorf("binding %q: %v", role, err)
			}
			if err := checkRoleTools(role, &sp); err != nil {
				return nil, fmt.Errorf("binding %q: %v", role, err)
			}
			// The version also covers the role's actual command, so a
			// definition on the default model still re-versions when the
			// command behind it changes.
			sp.version = definitionVersion(sp, b.argv)
			b.prof = &sp
		}
		binds[role] = b
	}
	return binds, nil
}

// bindSpecialist resolves one definition by ID and freezes it: a clone of
// the configured text plus the loaded contents of every skill file the
// definition lists. loaded caches skill contents per definition ID within
// one team start, so several roles bound to the same definition read each
// file only once. A missing or unreadable skill file is a diagnosable
// failure, never a silent name-only reference. Display names never resolve:
// a renamed definition is still the same definition, and a new name alone
// grants nothing.
func bindSpecialist(models protocol.Models, id string, loaded map[string][]skill) (specialist, error) {
	def, ok := specialistByID(models, id)
	if !ok {
		return specialist{}, fmt.Errorf("unknown specialist %q", id)
	}
	if _, ok := loaded[id]; !ok {
		skills, err := loadSkills(def)
		if err != nil {
			return specialist{}, err
		}
		loaded[id] = skills
	}
	sp := specialist{
		def: protocol.Specialist{
			ID: def.ID, Name: def.Name, Description: def.Description, Prompt: def.Prompt,
			Model: slices.Clone(def.Model), Skills: slices.Clone(def.Skills), Tools: slices.Clone(def.Tools),
			Role: def.Role,
		},
		skills: loaded[id],
	}
	sp.version = definitionVersion(sp, nil)
	return sp, nil
}

// loadSkills reads one definition's skill files. A failure names the skill
// by its basename with a redacted cause: the full private path never
// reaches a diagnosis, not even inside the OS error text.
func loadSkills(def protocol.Specialist) ([]skill, error) {
	var skills []skill
	for _, path := range def.Skills {
		base := filepath.Base(path)
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("specialist %q skill %q: %s", def.ID, base, redactSecrets(oneLine(strings.ReplaceAll(err.Error(), path, base))))
		}
		skills = append(skills, skill{Name: base, Body: string(b)})
	}
	return skills, nil
}

// specialistByID finds a Runner-side definition by its ID.
func specialistByID(models protocol.Models, id string) (protocol.Specialist, bool) {
	for _, s := range models.Specialists {
		if s.ID == id {
			return s, true
		}
	}
	return protocol.Specialist{}, false
}

// definitionVersion content-hashes the whole snapshot — definition text,
// the resolved command and the skill contents — so every round's model
// input and the archived binding event can attribute the exact guidance and
// model in force without exposing commands or other private configuration.
func definitionVersion(sp specialist, argv []string) string {
	b, err := json.Marshal(struct {
		Def     protocol.Specialist `json:"def"`
		Skills  []skill             `json:"skills,omitempty"`
		Command []string            `json:"command,omitempty"`
	}{sp.def, sp.skills, argv})
	if err != nil {
		return "unknown"
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

// bindMember creates a new member from its role's frozen binding: the
// professional definition snapshot and the resolved command.
func bindMember(id, role, task string, binds map[string]*roleBinding) *member {
	m := &member{id: id, role: role, task: task}
	if b := binds[role]; b != nil {
		m.prof, m.argv = b.prof, b.argv
	}
	return m
}

// boundWorker caches one Lead-chosen definition's resolution for the whole
// team run: the frozen snapshot, the resolved command and, on failure, the
// redacted diagnosis. Every member bound to the same definition carries the
// same snapshot and version, and a repeated attempt reproduces the same
// diagnosis without re-reading skill files.
type boundWorker struct {
	sp   specialist
	argv []string
	err  error
}

// bindWorkerSpecialist snapshots one definition the Lead picked for a new
// worker member: the frozen definition, its resolved command — the
// definition's own model when it carries one, otherwise the worker role's
// frozen command — and a content version covering both. The result is cached
// per run, so two members of one specialty are two instances of one frozen
// identity, never two readings of a moving configuration. Only the Lead
// goroutine resolves assignments, so the caches need no extra lock. A
// definition the worker role can never satisfy fails with a diagnosis; the
// assignment is rejected and the run continues.
func (t *team) bindWorkerSpecialist(id string) (specialist, []string, error) {
	if b, ok := t.specs[id]; ok {
		return b.sp, b.argv, b.err
	}
	sp, err := bindSpecialist(t.models, id, t.skills)
	if err == nil {
		err = checkDeclaredRole("worker", &sp)
	}
	if err == nil {
		err = checkRoleTools("worker", &sp)
	}
	var argv []string
	if err == nil {
		if len(sp.def.Model) > 0 {
			argv = slices.Clone(sp.def.Model)
		} else {
			argv = slices.Clone(t.binds["worker"].argv)
		}
		sp.version = definitionVersion(sp, argv)
	}
	t.specs[id] = boundWorker{sp: sp, argv: argv, err: err}
	return sp, argv, err
}

// specialistList renders the definitions the Lead may staff new members
// with: one line per definition, ID first, with the declared role a frozen
// identity carries (its staffing scope, #1086). Only the ID, display name,
// declared role and description are shown — commands, skill paths and other
// private configuration never reach a prompt or a log.
func specialistList(models protocol.Models) []string {
	lines := make([]string, 0, len(models.Specialists))
	for _, s := range models.Specialists {
		name := s.Name
		if name == "" {
			name = s.ID
		}
		line := fmt.Sprintf("%s (%s)", s.ID, name)
		if s.Role != "" {
			line += " [" + s.Role + "]"
		}
		if s.Description != "" {
			line += " — " + s.Description
		}
		lines = append(lines, line)
	}
	return lines
}

// checkDeclaredRole enforces a frozen identity's declared permission scope
// at staffing time (#1086): snapshotModels keys every definition by its
// unified ID but keeps the identity's declared role, and the Lead may only
// staff a definition into that role. Without this check the role bindings
// would be a formality — the Lead could staff a frozen reviewer identity as
// a worker, or a frozen worker identity as a reviewer, crossing the
// Server-frozen staffing boundary while each role's tool ceiling still
// held. The hard-coded ceilings stay in checkRoleTools; this check only
// binds the declared scope. A definition without a declared role (the
// legacy Runner-local path) is unrestricted here, unchanged.
func checkDeclaredRole(role string, sp *specialist) error {
	if sp.def.Role == "" || sp.def.Role == role {
		return nil
	}
	return fmt.Errorf("specialist %q declares the %s role; a %s member cannot run it", sp.def.ID, sp.def.Role, role)
}

// checkRoleTools validates one definition's optional tool allowlist against
// the member's actual role. The required set derives from the same source
// that offers tools at runtime — the role's formal, non-board session — so
// the shared communication trio and the role's formal handoffs can never
// drift from what is actually granted. Board tools and the shell fallback
// stay optional: an allowlist may narrow them, and only tools the role can
// be offered may appear. Declarations never grant capabilities beyond the role.
func checkRoleTools(role string, sp *specialist) error {
	if len(sp.def.Tools) == 0 {
		return nil
	}
	offered := toolNames(toolsFor(role, true, false))
	offered["cv_exec"] = true // granted only when the command opts into the shell fallback
	for _, name := range sp.def.Tools {
		if !offered[name] {
			return fmt.Errorf("specialist %q declares %s, which the %s role never offers", sp.def.ID, name, role)
		}
	}
	for _, d := range toolsFor(role, false, false) {
		// The Lead's design-reset record, the worker's baseline sync and the
		// Lead's platform re-verify and proposal withdrawal stay narrowable like the board tools: an
		// allowlist written before they existed keeps binding unchanged, and a
		// narrowed member can still run every other formal handoff.
		if d.Name == "cv_reset" || d.Name == "cv_sync" || d.Name == "cv_platform_verify" || d.Name == "cv_withdraw_proposal" {
			continue
		}
		if !slices.Contains(sp.def.Tools, d.Name) {
			return fmt.Errorf("specialist %q would remove %s, which the %s role needs for communication or formal delivery", sp.def.ID, d.Name, role)
		}
	}
	return nil
}

func toolNames(defs []modeltools.Definition) map[string]bool {
	names := make(map[string]bool, len(defs))
	for _, d := range defs {
		names[d.Name] = true
	}
	return names
}

// narrowTools intersects the offered team tools with the member's declared
// allowlist. Nothing is added back: the intersection can only remove, and
// validation already guaranteed the role's required tools survive.
func narrowTools(defs []modeltools.Definition, allowed []string) []modeltools.Definition {
	out := make([]modeltools.Definition, 0, len(defs))
	for _, d := range defs {
		if slices.Contains(allowed, d.Name) {
			out = append(out, d)
		}
	}
	return out
}

// section renders the member's professional guidance: a clearly separated
// block appended after the role text, so a member can tell professional
// guidance, project facts (# Project) and the current task (# Task) apart.
// It carries the frozen skill contents and the snapshot version, and never
// overrides the system authorization or the formal role.
func (s *specialist) section() string {
	var b strings.Builder
	name := s.def.Name
	if name == "" {
		name = s.def.ID
	}
	fmt.Fprintf(&b, "\n## Specialist Guidance: %s\n\n", name)
	fmt.Fprintf(&b, "This section is provided by your specialist definition (ID %s, version %s) and describes your focus, judgment principles, and methods. System authorization, available tools, project facts, and the current task are governed by the other sections and are not altered by this guidance.\n", s.def.ID, s.version)
	if s.def.Description != "" {
		fmt.Fprintf(&b, "\nRole: %s\n", s.def.Description)
	}
	if s.def.Prompt != "" {
		fmt.Fprintf(&b, "\n%s\n", s.def.Prompt)
	}
	for _, sk := range s.skills {
		fmt.Fprintf(&b, "\n### Skill: %s\n\n%s\n", sk.Name, sk.Body)
	}
	return b.String()
}

// logIdentity records, once per member, the professional guidance it runs
// with: the bound definition's ID and content version — which covers the
// resolved command — or the role's built-in guidance with its own version.
// The structured MemberInstance carries the same facts as fields — the
// definition ID, display name and snapshot version, or "builtin" with its
// version — so the record attributes each round, including reply-only
// turns, to the exact guidance and model in force without reading the
// wording. Model commands and other private configuration never appear in
// the log. With a Server-frozen identity snapshot (#1086) the recorded
// Member.Version is the full snapshot digest, so the Server owns unified
// Board/log attribution against the exact frozen set; the 16-hex guidance
// hash stays in the rendered text as the guidance-content fact.
func (t *team) logIdentity(ctx context.Context, m *member) error {
	inst := &protocol.MemberInstance{Specialist: "builtin", Version: defaultVersion(m.role, m.argv)}
	guidance := fmt.Sprintf("built-in %s guidance version %s", m.role, inst.Version)
	if m.prof != nil {
		version := m.prof.version
		if t.identityVersion != "" {
			version = t.identityVersion
		}
		inst = &protocol.MemberInstance{Specialist: m.prof.def.ID, Name: m.prof.def.Name, Version: version}
		guidance = fmt.Sprintf("specialist %s version %s", m.prof.def.ID, m.prof.version)
	}
	return t.logMemberEvent(ctx, m, protocol.Event{Kind: "profile", Text: guidance, Member: inst})
}

// defaultVersion content-hashes a role's built-in guidance and its actual
// command, so archived profile events attribute default-role rounds to the
// exact guidance and model in force. The full-permission role toolset keys
// the text, matching the unbound member that runs it. Commands are never
// printed.
func defaultVersion(role string, argv []string) string {
	b, err := json.Marshal(struct {
		Role    string   `json:"role"`
		Text    string   `json:"text"`
		Command []string `json:"command,omitempty"`
	}{role, instructions(role, toolNames(toolsFor(role, true, false))) + defaultSection(role), argv})
	if err != nil {
		return "unknown"
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}
