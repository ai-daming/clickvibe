package server

// #1083: the Server's unified team-identity business operations — global
// identity CRUD, the project layer (overlays and project-exclusive local
// identities) and the effective-value resolution the list/detail/preview
// views share. The durable catalog, its seeding, clones and the snippet
// reference validation live in identity_store.go; the snippet reference
// scans live in identity_refs.go.
//
// Every write takes s.identities.mu through identitiesLock and commits
// through saveIdentitiesLocked (the shared atomicWrite), so a failed write
// leaves the catalog and the on-disk file unchanged.

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// ---- global CRUD ----

// GlobalIdentities lists every global identity in deterministic order: the
// three base identities first in canonical order, then custom identities by
// ID.
func (s *Server) GlobalIdentities() ([]p.TeamIdentity, error) {
	s.identitiesLock()
	defer s.identitiesUnlock()
	cat, err := s.loadIdentitiesLocked()
	if err != nil {
		return nil, err
	}
	return sortedIdentities(cat.Global), nil
}

func sortedIdentities(m map[string]p.TeamIdentity) []p.TeamIdentity {
	out := make([]p.TeamIdentity, 0, len(m))
	for _, id := range p.BaseIdentityIDs {
		if v, ok := m[id]; ok {
			out = append(out, cloneIdentity(v))
		}
	}
	custom := make([]string, 0, len(m))
	for id := range m {
		if !p.IsBaseIdentityID(id) {
			custom = append(custom, id)
		}
	}
	sort.Strings(custom)
	for _, id := range custom {
		out = append(out, cloneIdentity(m[id]))
	}
	return out
}

// GetGlobalIdentity answers one global identity by ID; missing is
// ErrIdentityNotFound and a malformed ID is p.ErrIdentityInvalid.
func (s *Server) GetGlobalIdentity(id string) (p.TeamIdentity, error) {
	if !p.ValidIdentityID(id) {
		return p.TeamIdentity{}, fmt.Errorf("%w: invalid id %q", p.ErrIdentityInvalid, id)
	}
	s.identitiesLock()
	defer s.identitiesUnlock()
	cat, err := s.loadIdentitiesLocked()
	if err != nil {
		return p.TeamIdentity{}, err
	}
	v, ok := cat.Global[id]
	if !ok {
		return p.TeamIdentity{}, fmt.Errorf("%w: %q", ErrIdentityNotFound, id)
	}
	return cloneIdentity(v), nil
}

// CreateGlobalIdentity validates and adds one global identity. The ID must
// be a stable identity ID and free in the global catalog. A global identity
// is shared by every project, so the ID may not duplicate an existing
// project-exclusive local identity anywhere (deterministic global-vs-local
// collision: a global ID is global everywhere, never shadowed per project).
// The three base identities already exist and cannot be created again
// (ErrIdentityExists).
func (s *Server) CreateGlobalIdentity(in p.TeamIdentity) (p.TeamIdentity, error) {
	norm, err := p.NormalizeIdentityInput(in)
	if err != nil {
		return p.TeamIdentity{}, err
	}
	if err := validateIdentityTools(norm.Role, norm.Tools); err != nil {
		return p.TeamIdentity{}, err
	}
	s.identitiesLock()
	defer s.identitiesUnlock()
	cat, err := s.loadIdentitiesLocked()
	if err != nil {
		return p.TeamIdentity{}, err
	}
	if _, ok := cat.Global[norm.ID]; ok {
		return p.TeamIdentity{}, fmt.Errorf("%w: %q", ErrIdentityExists, norm.ID)
	}
	if projectLocalIdentityExistsAnywhere(cat, norm.ID) {
		return p.TeamIdentity{}, fmt.Errorf("%w: id %q is already a project-exclusive identity", ErrIdentityExists, norm.ID)
	}
	if err := s.validateIdentitySnippetRefs(norm.SnippetIDs); err != nil {
		return p.TeamIdentity{}, err
	}
	next := cloneIdentityCatalog(cat)
	next.Global[norm.ID] = cloneIdentity(norm)
	if err := s.validateModelChangeLocked(cat, next); err != nil {
		return p.TeamIdentity{}, err
	}
	if err := s.saveIdentitiesLocked(next); err != nil {
		return p.TeamIdentity{}, err
	}
	s.identities.catalog = next
	return cloneIdentity(norm), nil
}

// projectLocalIdentityExists reports whether one project's exclusive local
// layer already holds id. Project-exclusive identities are scoped to their
// project: the same ID may exist independently in two unrelated projects, so
// a new local identity is only checked against the addressed project.
func projectLocalIdentityExists(cat identityCatalog, project, id string) bool {
	for _, v := range cat.Projects[project].Local {
		if v.ID == id {
			return true
		}
	}
	return false
}

// projectLocalIdentityExistsAnywhere reports whether any project's exclusive
// local layer holds id. A global identity is shared by every project, so a
// new global ID may not duplicate an existing project-local one anywhere —
// keeping the global-vs-local collision deterministic (a global ID is either
// global everywhere or local; never shadowed in one project).
func projectLocalIdentityExistsAnywhere(cat identityCatalog, id string) bool {
	for name := range cat.Projects {
		if projectLocalIdentityExists(cat, name, id) {
			return true
		}
	}
	return false
}

// UpdateGlobalIdentity replaces the mutable fields of an existing global
// identity. The role is fixed once created: a different role is refused with
// ErrIdentityRoleFixed. A base identity cannot be disabled (ErrIdentityBase).
// A missing ID is ErrIdentityNotFound; a failed write leaves the catalog
// unchanged.
func (s *Server) UpdateGlobalIdentity(id string, in p.TeamIdentity) (p.TeamIdentity, error) {
	if !p.ValidIdentityID(id) {
		return p.TeamIdentity{}, fmt.Errorf("%w: invalid id %q", p.ErrIdentityInvalid, id)
	}
	in.ID = id
	norm, err := p.NormalizeIdentityInput(in)
	if err != nil {
		return p.TeamIdentity{}, err
	}
	if err := validateIdentityTools(norm.Role, norm.Tools); err != nil {
		return p.TeamIdentity{}, err
	}
	s.identitiesLock()
	defer s.identitiesUnlock()
	cat, err := s.loadIdentitiesLocked()
	if err != nil {
		return p.TeamIdentity{}, err
	}
	cur, ok := cat.Global[id]
	if !ok {
		return p.TeamIdentity{}, fmt.Errorf("%w: %q", ErrIdentityNotFound, id)
	}
	if norm.Role != cur.Role {
		return p.TeamIdentity{}, fmt.Errorf("%w: %q has scope %q, got %q", ErrIdentityRoleFixed, id, cur.Role, norm.Role)
	}
	if p.IsBaseIdentityID(id) && !norm.EnabledOrTrue() {
		return p.TeamIdentity{}, fmt.Errorf("%w: %q", ErrIdentityBase, id)
	}
	if err := s.validateIdentitySnippetRefs(norm.SnippetIDs); err != nil {
		return p.TeamIdentity{}, err
	}
	next := cloneIdentityCatalog(cat)
	next.Global[id] = cloneIdentity(norm)
	if err := s.validateModelChangeLocked(cat, next); err != nil {
		return p.TeamIdentity{}, err
	}
	if err := s.saveIdentitiesLocked(next); err != nil {
		return p.TeamIdentity{}, err
	}
	s.identities.catalog = next
	return cloneIdentity(norm), nil
}

// DeleteGlobalIdentity removes one custom global identity. A base identity
// is refused with ErrIdentityBase. Deleting a global custom also drops its
// overlays from every project: the identity is gone, so there is nothing
// left for an overlay to modify (the project records carry no dangling
// overlay and a later same-ID global never silently inherits stale project
// edits). A project's own exclusive identities are untouched. Overlays dropped
// with the global do not come back: a later same-ID global starts from the
// project's default append-and-inherit view. Missing is ErrIdentityNotFound.
func (s *Server) DeleteGlobalIdentity(id string) error {
	if !p.ValidIdentityID(id) {
		return fmt.Errorf("%w: invalid id %q", p.ErrIdentityInvalid, id)
	}
	if p.IsBaseIdentityID(id) {
		return fmt.Errorf("%w: %q", ErrIdentityBase, id)
	}
	s.identitiesLock()
	defer s.identitiesUnlock()
	cat, err := s.loadIdentitiesLocked()
	if err != nil {
		return err
	}
	if _, ok := cat.Global[id]; !ok {
		return fmt.Errorf("%w: %q", ErrIdentityNotFound, id)
	}
	next := cloneIdentityCatalog(cat)
	delete(next.Global, id)
	for name, pj := range next.Projects {
		if _, ok := pj.Overlays[id]; ok {
			delete(pj.Overlays, id)
			next.Projects[name] = pj
		}
	}
	// The identity (and its dropped overlays) leave every project's model
	// requirements; the gate runs only over the projects that actually
	// change, and a pure requirement-removal change passes by construction.
	if err := s.validateModelChangeLocked(cat, next); err != nil {
		return err
	}
	if err := s.saveIdentitiesLocked(next); err != nil {
		return err
	}
	s.identities.catalog = next
	return nil
}

// ---- project layer ----

// ProjectIdentitiesView is one project's whole effective identity layer: the
// resolved global identities (base + global custom, with overlays applied to
// prompt/snippets/enabled and no inheritance into local identities) plus the
// project-exclusive local identities. Overlays are echoed so a console can
// edit them.
type ProjectIdentitiesView struct {
	Identities []p.TeamIdentity             `json:"identities"`
	Local      []p.TeamIdentity             `json:"local"`
	Overlays   map[string]p.IdentityOverlay `json:"overlays,omitempty"`
	// Default is the project's fallback model tier (#1082 §4.2), echoed so a
	// console can edit it alongside the identity layers.
	Default *p.IdentityModel `json:"default,omitempty"`
}

// LoadProjectIdentities returns the project's view without taking the
// project lock (the identity catalog itself is guarded by identities.mu).
func (s *Server) ProjectIdentities(name string) (ProjectIdentitiesView, error) {
	if _, ok := s.projects[name]; !ok {
		return ProjectIdentitiesView{}, fmt.Errorf("%w: project %q", ErrIdentityNotFound, name)
	}
	s.identitiesLock()
	defer s.identitiesUnlock()
	cat, err := s.loadIdentitiesLocked()
	if err != nil {
		return ProjectIdentitiesView{}, err
	}
	return projectIdentitiesView(cat, name), nil
}

func projectIdentitiesView(cat identityCatalog, name string) ProjectIdentitiesView {
	pj := cat.Projects[name]
	view := ProjectIdentitiesView{Overlays: cloneOverlays(pj.Overlays), Default: pj.Default.Clone()}
	global := sortedIdentities(cat.Global)
	view.Identities = make([]p.TeamIdentity, 0, len(global))
	for _, g := range global {
		view.Identities = append(view.Identities, resolvedGlobalIdentity(g, pj.Overlays[g.ID]))
	}
	view.Local = make([]p.TeamIdentity, len(pj.Local))
	for i, v := range pj.Local {
		view.Local[i] = cloneIdentity(v)
	}
	sort.SliceStable(view.Local, func(i, j int) bool { return view.Local[i].ID < view.Local[j].ID })
	return view
}

func cloneOverlays(in map[string]p.IdentityOverlay) map[string]p.IdentityOverlay {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]p.IdentityOverlay, len(in))
	for k, v := range in {
		out[k] = cloneOverlay(v)
	}
	return out
}

// effectiveOverlay resolves the project-effective model/tools onto a clone
// of one global identity's overlay, or returns nil when there is no overlay:
// an effort-only overlay keeps the global CLI/model, an explicit CLI switch
// drops the old CLI's model, and project tools may only narrow the global
// whitelist. Both the admin preview and the snapshot freeze assemble through
// this one preparation, so what a person previews and what a Team is frozen
// with agree byte-for-byte (the Team's snapshotModels/bindFrozenRoles assume
// the effective model and narrowed tools are already applied).
func effectiveOverlay(identity p.TeamIdentity, overlay *p.IdentityOverlay) *p.IdentityOverlay {
	if overlay == nil {
		return nil
	}
	ov := cloneOverlay(*overlay)
	ov.Model = resolveEffectiveModel(identity.Model, overlay.Model)
	ov.Tools = narrowIdentityTools(identity.Tools, overlay.Tools)
	return &ov
}

// resolvedGlobalIdentity returns the project-effective form of one global
// identity with its overlay applied: append keeps global prompt/snippets
// (the preview assembles the append separately through the overlay), override
// replaces them with the project's own prompt/snippets, and enabled is the
// AND of both layers.
//
// Model: a non-nil overlay model wins per field (an empty sub-field inherits
// the global one), matching the design's "specific beats general".
// Tools: the project may only narrow the global whitelist. A non-nil overlay
// tools list intersects the global list (nil global = the role's full set,
// so the overlay list is the narrowing); it can never add a tool the global
// allowlist excluded.
func resolvedGlobalIdentity(g p.TeamIdentity, o p.IdentityOverlay) p.TeamIdentity {
	out := cloneIdentity(g)
	if o.Mode == p.IdentityOverlayOverride {
		out.Prompt = o.Prompt
		out.SnippetIDs = append([]string(nil), o.SnippetIDs...)
	}
	if !o.EnabledOrTrue() {
		f := false
		out.Enabled = &f
	}
	out.Model = resolveEffectiveModel(g.Model, o.Model)
	out.Tools = narrowIdentityTools(g.Tools, o.Tools)
	return out
}

// resolveEffectiveModel resolves the project's model preference over the
// global one per field: a set overlay field wins and an absent one inherits
// the global value. An explicit CLI switch starts from the new CLI: its model
// and effort are not inherited from the old CLI (the model names belong to
// the old CLI). effort-only or model-only overlays keep the global CLI and
// the other fields.
func resolveEffectiveModel(base, over *p.IdentityModel) *p.IdentityModel {
	// The generic protocol fold (#1082 wave 1) implements exactly this
	// rule set, so every tiered consumer shares one fact source.
	return p.ResolveModelOver(base, over)
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// GetProjectIdentity resolves one identity in a project's view: a global
// identity with the project's overlay applied, or a project-exclusive local
// identity. The returned overlay is non-nil only when the identity is global
// and the project has an overlay for it (for preview assembly).
func (s *Server) GetProjectIdentity(project, id string) (p.TeamIdentity, *p.IdentityOverlay, bool, error) {
	if _, ok := s.projects[project]; !ok {
		return p.TeamIdentity{}, nil, false, fmt.Errorf("%w: project %q", ErrIdentityNotFound, project)
	}
	if !p.ValidIdentityID(id) {
		return p.TeamIdentity{}, nil, false, fmt.Errorf("%w: invalid id %q", p.ErrIdentityInvalid, id)
	}
	s.identitiesLock()
	defer s.identitiesUnlock()
	cat, err := s.loadIdentitiesLocked()
	if err != nil {
		return p.TeamIdentity{}, nil, false, err
	}
	pj := cat.Projects[project]
	if g, ok := cat.Global[id]; ok {
		var ov *p.IdentityOverlay
		if o, has := pj.Overlays[id]; has {
			o = cloneOverlay(o)
			ov = &o
		}
		return cloneIdentity(g), ov, false, nil
	}
	for _, v := range pj.Local {
		if v.ID == id {
			return cloneIdentity(v), nil, true, nil
		}
	}
	return p.TeamIdentity{}, nil, false, fmt.Errorf("%w: %q", ErrIdentityNotFound, id)
}

// CreateProjectLocalIdentity adds a project-exclusive identity. It has no
// global upper layer: its prompt, snippets, model and tools are written from
// scratch and never inherit a global identity's fields.
//
// Project-exclusive identities are scope-isolated: the ID may not collide with
// a global identity (global always wins) nor with this same project's local
// layer (ErrIdentityExists), but the same ID in a different, unrelated project
// is a separate record and does not block this create.
func (s *Server) CreateProjectLocalIdentity(project string, in p.TeamIdentity) (p.TeamIdentity, error) {
	if _, ok := s.projects[project]; !ok {
		return p.TeamIdentity{}, fmt.Errorf("%w: project %q", ErrIdentityNotFound, project)
	}
	in.ID = strings.TrimSpace(in.ID)
	norm, err := p.NormalizeIdentityInput(in)
	if err != nil {
		return p.TeamIdentity{}, err
	}
	if err := validateIdentityTools(norm.Role, norm.Tools); err != nil {
		return p.TeamIdentity{}, err
	}
	s.identitiesLock()
	defer s.identitiesUnlock()
	cat, err := s.loadIdentitiesLocked()
	if err != nil {
		return p.TeamIdentity{}, err
	}
	if _, ok := cat.Global[norm.ID]; ok {
		return p.TeamIdentity{}, fmt.Errorf("%w: %q is a global identity", ErrIdentityExists, norm.ID)
	}
	if projectLocalIdentityExists(cat, project, norm.ID) {
		return p.TeamIdentity{}, fmt.Errorf("%w: %q", ErrIdentityExists, norm.ID)
	}
	if err := s.validateIdentitySnippetRefs(norm.SnippetIDs); err != nil {
		return p.TeamIdentity{}, err
	}
	next := cloneIdentityCatalog(cat)
	pj := next.Projects[project]
	pj.Local = append(pj.Local, cloneIdentity(norm))
	next.Projects[project] = pj
	if err := s.validateModelChangeLocked(cat, next); err != nil {
		return p.TeamIdentity{}, err
	}
	if err := s.saveIdentitiesLocked(next); err != nil {
		return p.TeamIdentity{}, err
	}
	s.identities.catalog = next
	return cloneIdentity(norm), nil
}

// UpdateProjectLocalIdentity replaces the mutable fields of one
// project-exclusive identity. Role is fixed; a failed write leaves the
// catalog unchanged.
func (s *Server) UpdateProjectLocalIdentity(project, id string, in p.TeamIdentity) (p.TeamIdentity, error) {
	if _, ok := s.projects[project]; !ok {
		return p.TeamIdentity{}, fmt.Errorf("%w: project %q", ErrIdentityNotFound, project)
	}
	if !p.ValidIdentityID(id) {
		return p.TeamIdentity{}, fmt.Errorf("%w: invalid id %q", p.ErrIdentityInvalid, id)
	}
	in.ID = id
	norm, err := p.NormalizeIdentityInput(in)
	if err != nil {
		return p.TeamIdentity{}, err
	}
	if err := validateIdentityTools(norm.Role, norm.Tools); err != nil {
		return p.TeamIdentity{}, err
	}
	s.identitiesLock()
	defer s.identitiesUnlock()
	cat, err := s.loadIdentitiesLocked()
	if err != nil {
		return p.TeamIdentity{}, err
	}
	if _, ok := cat.Global[id]; ok {
		return p.TeamIdentity{}, fmt.Errorf("%w: %q is a global identity; write its project overlay instead", ErrIdentityReadOnly, id)
	}
	pj := cat.Projects[project]
	idx := slices.IndexFunc(pj.Local, func(v p.TeamIdentity) bool { return v.ID == id })
	if idx < 0 {
		return p.TeamIdentity{}, fmt.Errorf("%w: %q", ErrIdentityNotFound, id)
	}
	cur := pj.Local[idx]
	if norm.Role != cur.Role {
		return p.TeamIdentity{}, fmt.Errorf("%w: %q has scope %q, got %q", ErrIdentityRoleFixed, id, cur.Role, norm.Role)
	}
	if err := s.validateIdentitySnippetRefs(norm.SnippetIDs); err != nil {
		return p.TeamIdentity{}, err
	}
	next := cloneIdentityCatalog(cat)
	npj := next.Projects[project]
	npj.Local[idx] = cloneIdentity(norm)
	next.Projects[project] = npj
	if err := s.validateModelChangeLocked(cat, next); err != nil {
		return p.TeamIdentity{}, err
	}
	if err := s.saveIdentitiesLocked(next); err != nil {
		return p.TeamIdentity{}, err
	}
	s.identities.catalog = next
	return cloneIdentity(norm), nil
}

// DeleteProjectLocalIdentity removes one project-exclusive identity. Missing
// is ErrIdentityNotFound; a global ID is refused (overlays are deleted
// through DeleteProjectOverlay instead).
func (s *Server) DeleteProjectLocalIdentity(project, id string) error {
	if _, ok := s.projects[project]; !ok {
		return fmt.Errorf("%w: project %q", ErrIdentityNotFound, project)
	}
	if !p.ValidIdentityID(id) {
		return fmt.Errorf("%w: invalid id %q", p.ErrIdentityInvalid, id)
	}
	s.identitiesLock()
	defer s.identitiesUnlock()
	cat, err := s.loadIdentitiesLocked()
	if err != nil {
		return err
	}
	pj := cat.Projects[project]
	idx := slices.IndexFunc(pj.Local, func(v p.TeamIdentity) bool { return v.ID == id })
	if idx < 0 {
		return fmt.Errorf("%w: %q", ErrIdentityNotFound, id)
	}
	next := cloneIdentityCatalog(cat)
	npj := next.Projects[project]
	npj.Local = append(npj.Local[:idx], npj.Local[idx+1:]...)
	next.Projects[project] = npj
	if err := s.validateModelChangeLocked(cat, next); err != nil {
		return err
	}
	if err := s.saveIdentitiesLocked(next); err != nil {
		return err
	}
	s.identities.catalog = next
	return nil
}

// SetProjectOverlay writes a project overlay for a global identity. The ID
// must be an existing global identity and not a project-exclusive local one.
// The overlay shape is validated by p.ValidateIdentityOverlay; every snippet
// it references must exist. Enabled=false cannot disable a base identity.
func (s *Server) SetProjectOverlay(project, id string, o p.IdentityOverlay) (p.IdentityOverlay, error) {
	if _, ok := s.projects[project]; !ok {
		return p.IdentityOverlay{}, fmt.Errorf("%w: project %q", ErrIdentityNotFound, project)
	}
	if !p.ValidIdentityID(id) {
		return p.IdentityOverlay{}, fmt.Errorf("%w: invalid id %q", p.ErrIdentityInvalid, id)
	}
	norm, err := p.NormalizeIdentityOverlay(o)
	if err != nil {
		return p.IdentityOverlay{}, err
	}
	if p.IsBaseIdentityID(id) && !norm.EnabledOrTrue() {
		return p.IdentityOverlay{}, fmt.Errorf("%w: %q", ErrIdentityBase, id)
	}
	s.identitiesLock()
	defer s.identitiesUnlock()
	cat, err := s.loadIdentitiesLocked()
	if err != nil {
		return p.IdentityOverlay{}, err
	}
	g, ok := cat.Global[id]
	if !ok {
		if projectLocalIdentityExists(cat, project, id) {
			return p.IdentityOverlay{}, fmt.Errorf("%w: %q", ErrIdentityReadOnly, id)
		}
		return p.IdentityOverlay{}, fmt.Errorf("%w: %q", ErrIdentityNotFound, id)
	}
	// The project narrowing must stay inside the role ceiling and may only
	// subtract from the global whitelist: a list naming a tool the role is
	// never offered, or a tool the global allowlist excluded, is refused.
	if norm.Tools != nil {
		if err := validateIdentityTools(g.Role, norm.Tools); err != nil {
			return p.IdentityOverlay{}, err
		}
		if g.Tools != nil {
			for _, name := range norm.Tools {
				if !slices.Contains(g.Tools, name) {
					return p.IdentityOverlay{}, fmt.Errorf("%w: project narrowing may not add %s outside the global allowlist", p.ErrIdentityInvalid, name)
				}
			}
		}
	}
	if err := s.validateIdentitySnippetRefs(norm.SnippetIDs, norm.SnippetIDsAppend); err != nil {
		return p.IdentityOverlay{}, err
	}
	next := cloneIdentityCatalog(cat)
	npj := next.Projects[project]
	if npj.Overlays == nil {
		npj.Overlays = map[string]p.IdentityOverlay{}
	}
	npj.Overlays[id] = cloneOverlay(norm)
	next.Projects[project] = npj
	if err := s.validateModelChangeLocked(cat, next); err != nil {
		return p.IdentityOverlay{}, err
	}
	if err := s.saveIdentitiesLocked(next); err != nil {
		return p.IdentityOverlay{}, err
	}
	s.identities.catalog = next
	return cloneOverlay(norm), nil
}

// DeleteProjectOverlay removes a project's overlay for a global identity,
// returning the identity to the default append-and-inherit behaviour.
func (s *Server) DeleteProjectOverlay(project, id string) error {
	if _, ok := s.projects[project]; !ok {
		return fmt.Errorf("%w: project %q", ErrIdentityNotFound, project)
	}
	if !p.ValidIdentityID(id) {
		return fmt.Errorf("%w: invalid id %q", p.ErrIdentityInvalid, id)
	}
	s.identitiesLock()
	defer s.identitiesUnlock()
	cat, err := s.loadIdentitiesLocked()
	if err != nil {
		return err
	}
	pj := cat.Projects[project]
	if _, ok := pj.Overlays[id]; !ok {
		return fmt.Errorf("%w: overlay %q", ErrIdentityNotFound, id)
	}
	next := cloneIdentityCatalog(cat)
	npj := next.Projects[project]
	delete(npj.Overlays, id)
	next.Projects[project] = npj
	if err := s.validateModelChangeLocked(cat, next); err != nil {
		return err
	}
	if err := s.saveIdentitiesLocked(next); err != nil {
		return err
	}
	s.identities.catalog = next
	return nil
}
