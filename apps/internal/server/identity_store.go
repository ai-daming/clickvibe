package server

// #1083: the Server's unified team-identity catalog (TeamIdentity, §2–3 of
// docs/design/team-identities-and-capabilities.zh-CN.md).
//
// One durable JSON file under the Server root holds the whole catalog: the
// three base identities, the global custom identities, and every project's
// local layer (overlays of global identities + project-exclusive local
// identities). All identity operations go through s.identities.mu; a write
// commits through the shared atomicWrite so a failed write leaves the
// previous state and the on-disk file untouched.
//
// Legacy WorkerProfiles stay untouched on Project: on first initialization
// the catalog seeds the base identities from the factory defaults and then
// migrates every project's WorkerProfiles (legacyTeamIdentities) into
// project-exclusive local identities; a durable Initialized marker makes the
// migration and first initialization happen exactly once, so a deleted
// migrated identity stays deleted across restarts.
//
// Lock order: identities.mu -> snippets.mu and identities.mu -> pl(project).
// Identity writes and snippet writes/deletes take identities.mu first so the
// snippet reference check and the identity write cannot interleave; nothing
// under snippets.mu or a project lock ever takes identities.mu.

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	// identityFile is the single durable catalog of global identities and
	// every project's local identity layer.
	identityFile = "identities.json"
	// identityMaxBody bounds one identity write request body: the largest
	// possible prompt, snippet references and model fields plus generous
	// headroom for JSON escaping.
	identityMaxBody = 2 << 20
)

// Sentinel errors of the identity catalog. Input shape errors wrap
// p.ErrIdentityInvalid (protocol); these mark storage-level outcomes.
var (
	// ErrIdentityExists marks a create whose ID is already taken.
	ErrIdentityExists = errors.New("team identity already exists")
	// ErrIdentityNotFound marks a read, update, delete or overlay whose
	// identity ID does not exist in the addressed scope.
	ErrIdentityNotFound = errors.New("team identity not found")
	// ErrIdentityBase marks an attempt to delete or disable one of the three
	// built-in identities.
	ErrIdentityBase = fmt.Errorf("%w: base identity cannot be deleted or disabled", p.ErrIdentityInvalid)
	// ErrIdentityRoleFixed marks an update that tries to change an existing
	// identity's single permission scope.
	ErrIdentityRoleFixed = fmt.Errorf("%w: the permission scope is fixed once created", p.ErrIdentityInvalid)
	// ErrIdentityReadOnly marks an attempt to write a project overlay for a
	// project-exclusive local identity (it is edited directly instead).
	ErrIdentityReadOnly = fmt.Errorf("%w: project-exclusive identity has no overlay", p.ErrIdentityInvalid)
	// ErrSnippetReferenced marks a snippet delete refused because an identity
	// or project overlay still mounts it.
	ErrSnippetReferenced = fmt.Errorf("%w: snippet is referenced by an identity", p.ErrSnippetInvalid)
)

// identityCatalog is the on-disk form.
type identityCatalog struct {
	Initialized bool                           `json:"initialized"`
	Global      map[string]p.TeamIdentity      `json:"global"`
	Projects    map[string]p.ProjectIdentities `json:"projects"`
}

// identityLibrary is the lazily-loaded in-memory state of the catalog,
// protected by mu. Every identity read and write goes through this one lock.
type identityLibrary struct {
	mu      sync.Mutex
	loaded  bool
	catalog identityCatalog
}

func (s *Server) identitiesPath() string { return filepath.Join(s.root, identityFile) }

// loadIdentitiesLocked reads the catalog from disk, seeding the factory
// defaults and migrating every project's legacy WorkerProfiles on first
// initialization. The caller holds identities.mu. A corrupt or unreadable
// file is an error, never silently overwritten.
func (s *Server) loadIdentitiesLocked() (identityCatalog, error) {
	if s.identities.loaded {
		return s.identities.catalog, nil
	}
	data, err := os.ReadFile(s.identitiesPath())
	if errors.Is(err, os.ErrNotExist) {
		cat, err := s.seedIdentityCatalog()
		if err != nil {
			return identityCatalog{}, err
		}
		if err := s.saveIdentitiesLocked(cat); err != nil {
			return identityCatalog{}, err
		}
		s.identities.catalog, s.identities.loaded = cat, true
		return cat, nil
	}
	if err != nil {
		return identityCatalog{}, fmt.Errorf("read identity catalog: %s", Safe(err))
	}
	var cat identityCatalog
	if err := json.Unmarshal(data, &cat); err != nil {
		return identityCatalog{}, fmt.Errorf("parse identity catalog: %s", Safe(err))
	}
	if cat.Global == nil {
		cat.Global = map[string]p.TeamIdentity{}
	}
	if cat.Projects == nil {
		cat.Projects = map[string]p.ProjectIdentities{}
	}
	if !cat.Initialized {
		// A catalog without the initialization mark never came from this
		// writer; refuse to guess rather than re-seeding over admin data.
		return identityCatalog{}, errors.New("parse identity catalog: missing initialized marker")
	}
	// The base identities always exist; a hand-edited catalog that lost one
	// is repaired from the factory defaults without touching anything else.
	for _, base := range factoryTeamIdentities() {
		if cur, ok := cat.Global[base.ID]; !ok || cur.Role != base.Role {
			if !ok {
				cat.Global[base.ID] = base
			}
		}
	}
	s.identities.catalog, s.identities.loaded = cat, true
	return cat, nil
}

// saveIdentitiesLocked commits cat through the shared atomicWrite. The
// caller holds identities.mu. A failure leaves the caller's in-memory state
// and the on-disk file as they were.
func (s *Server) saveIdentitiesLocked(cat identityCatalog) error {
	if err := s.atomicWrite(s.identitiesPath(), cat); err != nil {
		return fmt.Errorf("write identity catalog: %s", Safe(err))
	}
	return nil
}

// seedIdentityCatalog builds the first-initialization catalog: the factory
// base identities as global defaults, then every project's legacy
// WorkerProfiles migrated into its local layer. A legacy profile whose ID
// collides with a base identity only fills that base identity's display
// fields when they are still the factory defaults; the base role is never
// changed and no duplicate record is created.
func (s *Server) seedIdentityCatalog() (identityCatalog, error) {
	cat := identityCatalog{
		Initialized: true,
		Global:      map[string]p.TeamIdentity{},
		Projects:    map[string]p.ProjectIdentities{},
	}
	factory := map[string]p.TeamIdentity{}
	for _, id := range factoryTeamIdentities() {
		cat.Global[id.ID] = id
		factory[id.ID] = id
	}
	for _, name := range s.Projects() {
		pr := s.projects[name]
		if len(pr.WorkerProfiles) == 0 {
			continue
		}
		var local []p.TeamIdentity
		for _, id := range legacyTeamIdentities(pr.WorkerProfiles) {
			if p.IsBaseIdentityID(id.ID) {
				base, ok := cat.Global[id.ID]
				if ok && base.Name == factory[id.ID].Name && base.Description == factory[id.ID].Description {
					if id.Name != "" {
						base.Name = id.Name
					}
					if id.Description != "" {
						base.Description = id.Description
					}
					cat.Global[id.ID] = base
				}
				continue
			}
			if _, dup := cat.Global[id.ID]; dup {
				continue
			}
			id.Role = p.IdentityRoleWorker // §5: legacy profiles map to 成果产出权
			local = append(local, id)
		}
		if len(local) > 0 {
			cat.Projects[name] = p.ProjectIdentities{Local: local}
		}
	}
	return cat, nil
}

func (s *Server) identitiesLock()   { s.identities.mu.Lock() }
func (s *Server) identitiesUnlock() { s.identities.mu.Unlock() }

func cloneIdentity(in p.TeamIdentity) p.TeamIdentity {
	out := in
	out.SnippetIDs = append([]string(nil), in.SnippetIDs...)
	out.Tools = cloneTools(in.Tools)
	if in.Model != nil {
		m := *in.Model
		out.Model = &m
	}
	if in.Enabled != nil {
		b := *in.Enabled
		out.Enabled = &b
	}
	return out
}

func cloneOverlay(in p.IdentityOverlay) p.IdentityOverlay {
	out := in
	out.SnippetIDsAppend = append([]string(nil), in.SnippetIDsAppend...)
	out.SnippetIDs = append([]string(nil), in.SnippetIDs...)
	if in.Enabled != nil {
		b := *in.Enabled
		out.Enabled = &b
	}
	return out
}

func cloneProjectIdentities(in p.ProjectIdentities) p.ProjectIdentities {
	out := p.ProjectIdentities{Local: make([]p.TeamIdentity, len(in.Local))}
	for i, id := range in.Local {
		out.Local[i] = cloneIdentity(id)
	}
	if len(in.Overlays) > 0 {
		out.Overlays = make(map[string]p.IdentityOverlay, len(in.Overlays))
		for k, o := range in.Overlays {
			out.Overlays[k] = cloneOverlay(o)
		}
	}
	return out
}

func cloneIdentityCatalog(cat identityCatalog) identityCatalog {
	out := identityCatalog{Initialized: cat.Initialized, Global: make(map[string]p.TeamIdentity, len(cat.Global)), Projects: make(map[string]p.ProjectIdentities, len(cat.Projects))}
	for k, v := range cat.Global {
		out.Global[k] = cloneIdentity(v)
	}
	for k, v := range cat.Projects {
		out.Projects[k] = cloneProjectIdentities(v)
	}
	return out
}

// ---- snippet reference validation ----

// identitySnippetExists reports whether id is in the global snippet library.
// The caller holds snippets.mu through snippetLibraryExistsLocked or holds
// identities.mu and calls snippetRefExists which takes snippets.mu itself.
func (s *Server) snippetLibraryExistsLocked(id string) (bool, error) {
	cat, err := s.loadSnippetsLocked()
	if err != nil {
		return false, err
	}
	_, ok := cat.Snippets[id]
	return ok, nil
}

// validateIdentitySnippetRefs checks that every referenced snippet exists in
// the global library. The caller holds identities.mu; snippets.mu is taken
// inside. Missing references wrap p.ErrIdentityInvalid with the ID named.
func (s *Server) validateIdentitySnippetRefs(ids ...[]string) error {
	all := make([]string, 0)
	for _, list := range ids {
		all = append(all, list...)
	}
	if len(all) == 0 {
		return nil
	}
	s.snippets.mu.Lock()
	defer s.snippets.mu.Unlock()
	return validateSnippetRefsLocked(all, func(id string) bool {
		ok, err := s.snippetLibraryExistsLocked(id)
		return err == nil && ok
	})
}

// validateSnippetRefsLocked reports the first missing reference as
// p.ErrIdentityInvalid naming the snippet.
func validateSnippetRefsLocked(ids []string, exists func(string) bool) error {
	for _, id := range ids {
		if !exists(id) {
			return fmt.Errorf("%w: snippet %q not found", p.ErrIdentityInvalid, id)
		}
	}
	return nil
}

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
// be a stable identity ID and free in the global catalog; a create may also
// not reuse an ID that exists as a project-exclusive local identity (IDs
// stay unambiguous across the catalog). The three base identities already
// exist and cannot be created again (ErrIdentityExists).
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
	if projectLocalIdentityExists(cat, norm.ID) {
		return p.TeamIdentity{}, fmt.Errorf("%w: id %q is already a project-exclusive identity", ErrIdentityExists, norm.ID)
	}
	if err := s.validateIdentitySnippetRefs(norm.SnippetIDs); err != nil {
		return p.TeamIdentity{}, err
	}
	next := cloneIdentityCatalog(cat)
	next.Global[norm.ID] = cloneIdentity(norm)
	if err := s.saveIdentitiesLocked(next); err != nil {
		return p.TeamIdentity{}, err
	}
	s.identities.catalog = next
	return cloneIdentity(norm), nil
}

func projectLocalIdentityExists(cat identityCatalog, id string) bool {
	for _, pj := range cat.Projects {
		for _, v := range pj.Local {
			if v.ID == id {
				return true
			}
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
	view := ProjectIdentitiesView{Overlays: cloneOverlays(pj.Overlays)}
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
	if over == nil {
		if base == nil {
			return nil
		}
		cp := *base
		return &cp
	}
	out := p.IdentityModel{}
	if over.CLI != "" && (base == nil || over.CLI != base.CLI) {
		// Explicit CLI switch: no model/effort inheritance from the old CLI.
		out.CLI = over.CLI
		out.Model = over.Model
		out.Effort = over.Effort
		return &out
	}
	if base != nil {
		out = *base
	}
	if over.CLI != "" {
		out.CLI = over.CLI
	}
	if over.Model != "" {
		out.Model = over.Model
	}
	if over.Effort != "" {
		out.Effort = over.Effort
	}
	return &out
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
// scratch and never inherit a global identity's fields. An ID already used by
// a global or any project-exclusive identity is ErrIdentityExists (ErrIdentityExists
// for a duplicate).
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
	if projectLocalIdentityExists(cat, norm.ID) {
		return p.TeamIdentity{}, fmt.Errorf("%w: %q", ErrIdentityExists, norm.ID)
	}
	if err := s.validateIdentitySnippetRefs(norm.SnippetIDs); err != nil {
		return p.TeamIdentity{}, err
	}
	next := cloneIdentityCatalog(cat)
	pj := next.Projects[project]
	pj.Local = append(pj.Local, cloneIdentity(norm))
	next.Projects[project] = pj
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
		if projectLocalIdentityExists(cat, id) {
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
	if err := s.saveIdentitiesLocked(next); err != nil {
		return err
	}
	s.identities.catalog = next
	return nil
}

// ---- snippet reference queries ----

// identitySnippetRefsLocked returns the sorted identity keys that mount
// snippet id, across the global catalog and every project's local layer and
// overlays. The caller holds identities.mu and snippets.mu (or neither, and
// calls this through snippetReferencesForLocked). Keys are "global:<id>",
// "project:<project>:<id>" for local identities and
// "project:<project>:<id>:overlay" for overlay references.
func identitySnippetRefsLocked(cat identityCatalog, snippetID string) []string {
	refs := []string{}
	add := func(key string, ids []string) {
		if slices.Contains(ids, snippetID) {
			refs = append(refs, key)
		}
	}
	for id, v := range cat.Global {
		add("global:"+id, v.SnippetIDs)
	}
	projects := make([]string, 0, len(cat.Projects))
	for name := range cat.Projects {
		projects = append(projects, name)
	}
	sort.Strings(projects)
	for _, name := range projects {
		pj := cat.Projects[name]
		for _, v := range pj.Local {
			add("project:"+name+":"+v.ID, v.SnippetIDs)
		}
		ovs := make([]string, 0, len(pj.Overlays))
		for id := range pj.Overlays {
			ovs = append(ovs, id)
		}
		sort.Strings(ovs)
		for _, id := range ovs {
			ov := pj.Overlays[id]
			add("project:"+name+":"+id+":overlay", ov.SnippetIDs)
			add("project:"+name+":"+id+":overlay", ov.SnippetIDsAppend)
		}
	}
	sort.Strings(refs)
	return refs
}

// identitySnippetReferenced reports whether any identity in the catalog
// references snippetID. The caller holds identities.mu.
func identitySnippetReferenced(cat identityCatalog, snippetID string) bool {
	for _, v := range cat.Global {
		if slices.Contains(v.SnippetIDs, snippetID) {
			return true
		}
	}
	for _, pj := range cat.Projects {
		for _, v := range pj.Local {
			if slices.Contains(v.SnippetIDs, snippetID) {
				return true
			}
		}
		for _, ov := range pj.Overlays {
			if slices.Contains(ov.SnippetIDs, snippetID) || slices.Contains(ov.SnippetIDsAppend, snippetID) {
				return true
			}
		}
	}
	return false
}

// snippetReferenceKeys returns the reference keys for one snippet. It takes
// identities.mu and must be called WITHOUT snippets.mu held (lock order is
// identities.mu -> snippets.mu).
func (s *Server) snippetReferenceKeys(snippetID string) ([]string, error) {
	s.identitiesLock()
	defer s.identitiesUnlock()
	cat, err := s.loadIdentitiesLocked()
	if err != nil {
		return nil, err
	}
	return identitySnippetRefsLocked(cat, snippetID), nil
}
