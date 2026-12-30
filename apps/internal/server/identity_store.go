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
//
// This file is the catalog storage layer (types, load/save/seed, clones, lock
// helpers and snippet-reference validation). The global/project business
// operations and effective-value resolution live in identity_ops.go, and the
// snippet reference scans live in identity_refs.go.

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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

// identityCatalog is the on-disk form. GlobalDefault is the single
// admin-configurable global fallback model tier of #1082 (§4.2:
// `项目内具体身份 > 项目兜底 > Runner 级默认 > 全局兜底`): one optional
// preference applied under every identity fold — below a global identity's
// own Model (which stays the identity layer's base, see
// projectRequirements), and as the lowest tier of project-exclusive local
// identities, which have no global upper layer. RunnerDefaults is the
// Runner-level default model tier: one optional preference per registered
// Runner ID, keyed by the heartbeat registry's Runner ID. All tiers live
// beside the identity layers in this one durable file so the whole
// resolution order commits atomically through one writer under one lock; no
// second model store exists.
type identityCatalog struct {
	Initialized    bool                           `json:"initialized"`
	Global         map[string]p.TeamIdentity      `json:"global"`
	Projects       map[string]p.ProjectIdentities `json:"projects"`
	RunnerDefaults map[string]*p.IdentityModel    `json:"runner_defaults,omitempty"`
	// GlobalDefault is the 全局兜底 tier (#1082 §4.2), added after the
	// RunnerDefaults wave. Omitted in JSON when unset, so catalogs written
	// before it existed load unchanged.
	GlobalDefault *p.IdentityModel `json:"global_default,omitempty"`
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
	if cat.RunnerDefaults == nil {
		cat.RunnerDefaults = map[string]*p.IdentityModel{}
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
// WorkerProfiles migrated into its own local layer.
//
// A legacy profile whose ID collides with a base identity (lead, worker or
// reviewer) is NOT imported into the catalog. The base identities are global
// and shared by every project, so writing a project's legacy display name or
// description into cat.Global would leak one project's data into every other
// project. The base identity keeps its own canonical role and fields, and the
// legacy profile is left where it always lived: Project.WorkerProfiles, which
// the legacy readers (profile() in archive.go and its callers) keep reading
// unchanged — so claims, log archives and board `mine` attribution for that
// legacy profile stay continuous without any catalog record.
//
// The other collision — a legacy profile whose ID equals a global custom
// identity some admin created — is skipped for the same reason: the global
// ID already owns that identity in every project's view, and a second local
// record with the same ID would shadow or be shadowed by it.
func (s *Server) seedIdentityCatalog() (identityCatalog, error) {
	cat := identityCatalog{
		Initialized: true,
		Global:      map[string]p.TeamIdentity{},
		Projects:    map[string]p.ProjectIdentities{},
	}
	for _, id := range factoryTeamIdentities() {
		cat.Global[id.ID] = id
	}
	for _, name := range s.Projects() {
		pr := s.projects[name]
		if len(pr.WorkerProfiles) == 0 {
			continue
		}
		var local []p.TeamIdentity
		for _, id := range legacyTeamIdentities(pr.WorkerProfiles) {
			if p.IsBaseIdentityID(id.ID) {
				// The base identity is global and canonical; a project's legacy
				// profile with a base ID never rewrites it and never becomes a
				// duplicate local record. Legacy attribution keeps reading
				// Project.WorkerProfiles directly.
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
	out.Default = in.Default.Clone()
	return out
}

func cloneIdentityCatalog(cat identityCatalog) identityCatalog {
	out := identityCatalog{Initialized: cat.Initialized, Global: make(map[string]p.TeamIdentity, len(cat.Global)), Projects: make(map[string]p.ProjectIdentities, len(cat.Projects)), RunnerDefaults: make(map[string]*p.IdentityModel, len(cat.RunnerDefaults))}
	for k, v := range cat.Global {
		out.Global[k] = cloneIdentity(v)
	}
	for k, v := range cat.Projects {
		out.Projects[k] = cloneProjectIdentities(v)
	}
	for k, v := range cat.RunnerDefaults {
		out.RunnerDefaults[k] = v.Clone()
	}
	out.GlobalDefault = cat.GlobalDefault.Clone()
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
