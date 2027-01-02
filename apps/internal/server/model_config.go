package server

// #1082: the Server's four-tier model configuration storage and management
// entry points (§4.1–4.3 of
// docs/design/team-identities-and-capabilities.zh-CN.md).
//
// The four tiers are exactly the design's fixed priority
// `项目内具体身份 > 项目兜底 > Runner 级默认 > 全局兜底`:
//
//   - 全局兜底: Catalog.GlobalDefault — the one admin-configurable global
//     fallback field of this file (single value, written/read/cleared
//     through the management API),
//   - Runner 级默认: identityCatalog.RunnerDefaults,
//   - 项目兜底: ProjectIdentities.Default,
//   - 项目内具体身份: the project overlay / project-exclusive local
//     identity Model, with a global identity's own #1083 Model as the
//     identity layer's base above the global default (see
//     projectRequirements in model_gate.go for the exact compatibility fold).
//
// Every fold goes through protocol.ResolveTieredModel, so the priority is
// one shared rule set, not a per-caller re-implementation. An explicit CLI
// switch in any tier drops the model and effort inherited from the previous
// CLI.
//
// Every write that changes a model fact runs the config-time pre-validation
// gate of model_gate.go before anything is written; a refused save leaves
// disk untouched. This file holds storage, the management setters and the
// read entries; the gate lives in model_gate.go.
//
// No project-Runner binding concept exists: the default candidate fleet a
// save is matched against is simply the registered online Runners of the one
// heartbeat registry.
//
// Lock order: identities.mu -> runnersMu (validation reads the one
// heartbeat registry under its own lock; no heartbeat or claim path takes
// identities.mu while holding runnersMu).

import (
	"fmt"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// ModelsConfigView is the management API read model: the global fallback
// tier plus every configured project fallback and Runner default tier.
type ModelsConfigView struct {
	Global   *p.IdentityModel            `json:"global"`
	Projects map[string]*p.IdentityModel `json:"projects"`
	Runners  map[string]*p.IdentityModel `json:"runners"`
}

// ModelsConfigResult is one accepted model-configuration write's response:
// the Runner IDs that currently satisfy the checked scope.
type ModelsConfigResult struct {
	OK             bool     `json:"ok"`
	MatchedRunners []string `json:"matched_runners"`
}

// normalizeModelInput normalizes an optional write payload.
func normalizeModelInput(in *p.IdentityModel) (*p.IdentityModel, error) {
	if in == nil {
		return nil, nil
	}
	norm, err := in.Normalize()
	if err != nil {
		return nil, err
	}
	return &norm, nil
}

// SetGlobalDefaultModel writes or clears the single global fallback model
// tier (全局兜底), the least specific tier of the four-tier priority. The
// write is validated against its own target first — at least one online
// Runner must satisfy the new value even when no project's requirements
// change — and then against every project whose requirements actually
// change; unrelated already-mismatched projects never block it. An
// unchanged value (a no-op save) keeps the stored state and skips the gate.
func (s *Server) SetGlobalDefaultModel(in *p.IdentityModel) (ModelsConfigResult, error) {
	m, err := normalizeModelInput(in)
	if err != nil {
		return ModelsConfigResult{}, err
	}
	s.identitiesLock()
	defer s.identitiesUnlock()
	cat, err := s.loadIdentitiesLocked()
	if err != nil {
		return ModelsConfigResult{}, err
	}
	next := cloneIdentityCatalog(cat)
	next.GlobalDefault = m.Clone()
	if sameModel(cat.GlobalDefault, m) {
		return ModelsConfigResult{OK: true}, nil
	}
	if err := s.validateGlobalDefaultTargetLocked(m); err != nil {
		return ModelsConfigResult{}, err
	}
	online, _ := s.runnerFacts()
	matched, err := s.validateProjectsLocked(next, s.changedProjects(cat, next))
	if err != nil {
		return ModelsConfigResult{}, err
	}
	if err := s.saveIdentitiesLocked(next); err != nil {
		return ModelsConfigResult{}, err
	}
	s.identities.catalog = next
	// The honest matched fleet: the changed projects' matched lists plus the
	// Runners that satisfy the new global default itself (every online
	// Runner when the tier is cleared — it imposes nothing).
	standalone := []string{}
	for _, e := range online {
		if ok, _, _ := modelSatisfies(e.Capabilities, m); ok {
			standalone = append(standalone, e.ID)
		}
	}
	list := unionMatched(map[string][]string{"projects": unionMatched(matched), "standalone": standalone})
	if list == nil {
		list = []string{}
	}
	return ModelsConfigResult{OK: true, MatchedRunners: list}, nil
}

// SetProjectDefaultModel writes or clears one project's fallback model tier
// (项目兜底). Only the addressed project is validated: an unrelated project
// that already mismatches never blocks this write. A change passes only when
// the config-time gate holds; an unchanged value (a no-op save) keeps the
// stored state and skips the gate.
func (s *Server) SetProjectDefaultModel(project string, in *p.IdentityModel) (ModelsConfigResult, error) {
	m, err := normalizeModelInput(in)
	if err != nil {
		return ModelsConfigResult{}, err
	}
	s.identitiesLock()
	defer s.identitiesUnlock()
	if _, ok := s.projects[project]; !ok {
		return ModelsConfigResult{}, fmt.Errorf("%w: project %q", ErrIdentityNotFound, project)
	}
	cat, err := s.loadIdentitiesLocked()
	if err != nil {
		return ModelsConfigResult{}, err
	}
	next := cloneIdentityCatalog(cat)
	npj := next.Projects[project]
	npj.Default = m.Clone()
	next.Projects[project] = npj
	if sameModel(cat.Projects[project].Default, m) {
		return ModelsConfigResult{OK: true}, nil
	}
	matched, err := s.validateProjectsLocked(next, []string{project})
	if err != nil {
		return ModelsConfigResult{}, err
	}
	if err := s.saveIdentitiesLocked(next); err != nil {
		return ModelsConfigResult{}, err
	}
	s.identities.catalog = next
	return ModelsConfigResult{OK: true, MatchedRunners: matched[project]}, nil
}

// SetRunnerDefaultModel writes or clears one registered Runner's default
// model tier (Runner 级默认). The Runner must be registered AND online: the
// gate validates the target Runner itself against its own new effective
// default (a cleared value inherits the global default and is validated as
// that effective setting) and against every project whose requirements
// change under its fold — no other Runner can stand in for the target. The
// response's matched list is the union of the projects' matched fleets in
// the saved state, never a cross-project intersection that could report
// success with an empty list.
func (s *Server) SetRunnerDefaultModel(runner string, in *p.IdentityModel) (ModelsConfigResult, error) {
	m, err := normalizeModelInput(in)
	if err != nil {
		return ModelsConfigResult{}, err
	}
	if !runnerIDPattern.MatchString(runner) {
		return ModelsConfigResult{}, fmt.Errorf("%w: runner %q", ErrIdentityNotFound, runner)
	}
	s.identitiesLock()
	defer s.identitiesUnlock()
	s.runnersMu.Lock()
	_, registered := s.runners[runner]
	s.runnersMu.Unlock()
	if !registered {
		return ModelsConfigResult{}, fmt.Errorf("%w: runner %q is not registered", ErrIdentityNotFound, runner)
	}
	cat, err := s.loadIdentitiesLocked()
	if err != nil {
		return ModelsConfigResult{}, err
	}
	next := cloneIdentityCatalog(cat)
	if m == nil {
		delete(next.RunnerDefaults, runner)
	} else {
		next.RunnerDefaults[runner] = m.Clone()
	}
	if sameModel(cat.RunnerDefaults[runner], m) {
		return ModelsConfigResult{OK: true}, nil
	}
	if err := s.validateRunnerTargetLocked(cat, next, runner); err != nil {
		return ModelsConfigResult{}, err
	}
	// The matched fleet of the saved state: every online Runner that
	// satisfies some project's requirements under its own default tier.
	online, _ := s.runnerFacts()
	per := map[string][]string{}
	for name := range next.Projects {
		list, _ := matchedRunners(next, name, online)
		per[name] = list
	}
	matched := unionMatched(per)
	if len(matched) == 0 {
		// The target at least satisfies its own effective default (the gate
		// guaranteed it), so the honest matched fleet is never empty.
		matched = []string{runner}
	}
	if err := s.saveIdentitiesLocked(next); err != nil {
		return ModelsConfigResult{}, err
	}
	s.identities.catalog = next
	return ModelsConfigResult{OK: true, MatchedRunners: matched}, nil
}

// ModelsConfig reads every configured tier for the management API. The
// caller takes no lock; the read goes through identities.mu.
func (s *Server) ModelsConfig() (ModelsConfigView, error) {
	s.identitiesLock()
	defer s.identitiesUnlock()
	cat, err := s.loadIdentitiesLocked()
	if err != nil {
		return ModelsConfigView{}, err
	}
	view := ModelsConfigView{Projects: map[string]*p.IdentityModel{}, Runners: map[string]*p.IdentityModel{}}
	view.Global = cat.GlobalDefault.Clone()
	for name := range s.projects {
		if d := cat.Projects[name].Default; d != nil {
			view.Projects[name] = d.Clone()
		}
	}
	for id, d := range cat.RunnerDefaults {
		view.Runners[id] = d.Clone()
	}
	return view, nil
}

// EffectiveModel resolves one identity's effective four-tier model in one
// project under one Runner's default tier (§4.2: 项目内具体身份 > 项目兜底 >
// Runner 级默认 > 全局兜底). This is the normal read entry for what the
// Server's effective configuration actually resolves to: it goes through
// the same authoritative projectRequirements fold the gate validates with —
// one resolution, one fact source. A global identity is resolved with its
// project overlay applied; a project-exclusive local identity with its own
// Model. A disabled identity resolves to nil. Runtime dispatch keeps its
// existing freeze path (issue #1082 non-goal); this entry is for reads.
func (s *Server) EffectiveModel(project, runner, id string) (*p.IdentityModel, error) {
	m, _, _, err := s.effectiveModelTiered(project, runner, id)
	return m, err
}

// effectiveModelTiered resolves the same authoritative fold as
// EffectiveModel and additionally attributes the most specific tier that
// contributed a field to the result: the identity model → CredentialScope
// identity, else the project default → project, else the runner/global
// default → device, per the #1193 report scope vocabulary. The third
// return is the same attribution as a UsageRuntimeTier label
// (identity/project/runner/global): device splits into runner when the
// runner tier carries its own configured default and global when the
// fold fell through to the global fallback. A disabled identity or an
// unsolvable projection returns nils: nothing was configured, nothing is
// attributed, nothing is guessed.
func (s *Server) effectiveModelTiered(project, runner, id string) (*p.IdentityModel, string, string, error) {
	if _, ok := s.projects[project]; !ok {
		return nil, "", "", fmt.Errorf("%w: project %q", ErrIdentityNotFound, project)
	}
	if !p.ValidIdentityID(id) {
		return nil, "", "", fmt.Errorf("%w: invalid id %q", p.ErrIdentityInvalid, id)
	}
	s.identitiesLock()
	defer s.identitiesUnlock()
	cat, err := s.loadIdentitiesLocked()
	if err != nil {
		return nil, "", "", err
	}
	var runnerDefault *p.IdentityModel
	runnerConfigured := false
	if runner != "" {
		if !runnerIDPattern.MatchString(runner) {
			return nil, "", "", fmt.Errorf("%w: runner %q", ErrIdentityNotFound, runner)
		}
		s.runnersMu.Lock()
		_, registered := s.runners[runner]
		s.runnersMu.Unlock()
		if !registered {
			return nil, "", "", fmt.Errorf("%w: runner %q is not registered", ErrIdentityNotFound, runner)
		}
		runnerConfigured = cat.RunnerDefaults[runner] != nil
		runnerDefault = effectiveRunnerDefault(cat, runner)
	}
	if g, ok := cat.Global[id]; ok {
		var spec *p.IdentityOverlay
		if o, has := cat.Projects[project].Overlays[id]; has {
			spec = &o
		}
		if !g.EnabledOrTrue() || (spec != nil && !spec.EnabledOrTrue()) {
			return nil, "", "", nil
		}
		identityModel := specModel(spec)
		resolved := p.ResolveTieredModel(cat.GlobalDefault, g.Model, runnerDefault, cat.Projects[project].Default, identityModel).Clone()
		scope := credentialScopeGlobalIdentity(cat.GlobalDefault, g.Model, runnerDefault, cat.Projects[project].Default, identityModel)
		return resolved, scope, runtimeTierLabel(scope, runnerConfigured), nil
	}
	for _, l := range cat.Projects[project].Local {
		if l.ID == id {
			if !l.EnabledOrTrue() {
				return nil, "", "", nil
			}
			resolved := p.ResolveTieredModel(cat.GlobalDefault, runnerDefault, cat.Projects[project].Default, l.Model).Clone()
			scope := credentialScopeLocalIdentity(cat.GlobalDefault, runnerDefault, cat.Projects[project].Default, l.Model)
			return resolved, scope, runtimeTierLabel(scope, runnerConfigured), nil
		}
	}
	return nil, "", "", fmt.Errorf("%w: %q", ErrIdentityNotFound, id)
}

// effectiveScopeModel resolves the same authoritative fold WITHOUT an
// identity tier: the project default against the runner/global defaults —
// the proven project/runner scope facts for a member with no explicit
// identity evidence. The attribution names the most specific contributing
// tier (project or runner/global), the same vocabulary the identity reads
// use; nothing configured anywhere returns nils: unknown, never guessed.
func (s *Server) effectiveScopeModel(project, runner string) (*p.IdentityModel, string, string, error) {
	if _, ok := s.projects[project]; !ok {
		return nil, "", "", fmt.Errorf("%w: project %q", ErrIdentityNotFound, project)
	}
	s.identitiesLock()
	defer s.identitiesUnlock()
	cat, err := s.loadIdentitiesLocked()
	if err != nil {
		return nil, "", "", err
	}
	var runnerDefault *p.IdentityModel
	runnerConfigured := false
	if runner != "" {
		if !runnerIDPattern.MatchString(runner) {
			return nil, "", "", fmt.Errorf("%w: runner %q", ErrIdentityNotFound, runner)
		}
		s.runnersMu.Lock()
		_, registered := s.runners[runner]
		s.runnersMu.Unlock()
		if !registered {
			return nil, "", "", fmt.Errorf("%w: runner %q is not registered", ErrIdentityNotFound, runner)
		}
		runnerConfigured = cat.RunnerDefaults[runner] != nil
		runnerDefault = effectiveRunnerDefault(cat, runner)
	}
	resolved := p.ResolveTieredModel(cat.GlobalDefault, runnerDefault, cat.Projects[project].Default)
	if resolved == nil {
		return nil, "", "", fmt.Errorf("%w: no project or device default configured", ErrIdentityNotFound)
	}
	scope := p.CredentialScopeDevice
	if !credentialModelEqual(resolved, p.ResolveTieredModel(cat.GlobalDefault, runnerDefault)) {
		scope = p.CredentialScopeProject
	}
	return resolved.Clone(), scope, runtimeTierLabel(scope, runnerConfigured), nil
}

// runtimeTierLabel renders a credential scope attribution as the
// UsageRuntimeTier label: identity and project pass through; device splits
// into runner when the runner tier carries its own configured default and
// global when the fold fell through to the global fallback (or no runner
// scope was given at all).
func runtimeTierLabel(scope string, runnerConfigured bool) string {
	switch scope {
	case p.CredentialScopeIdentity:
		return p.UsageRuntimeTierIdentity
	case p.CredentialScopeProject:
		return p.UsageRuntimeTierProject
	case p.CredentialScopeDevice:
		if runnerConfigured {
			return p.UsageRuntimeTierRunner
		}
		return p.UsageRuntimeTierGlobal
	}
	return ""
}

// credentialScopeGlobalIdentity attributes the most specific tier that
// contributed to the global-identity fold (the exact sequence the branch
// folds: global default, the identity's global model, the runner default,
// the project default, the project overlay). The fold merges set fields
// rather than replacing whole tiers, so each attribution compares the
// resolved preference against the same fold with that tier removed — an
// exact trailing-prefix test, because nil tiers fold as no-ops. The
// identity's global model and the overlay are identity-level; the project
// default is project-level; everything the device tiers alone produce is
// device.
func credentialScopeGlobalIdentity(globalDefault, globalIdentity, runnerDefault, projectDefault, overlay *p.IdentityModel) string {
	resolved := p.ResolveTieredModel(globalDefault, globalIdentity, runnerDefault, projectDefault, overlay)
	if !credentialModelEqual(resolved, p.ResolveTieredModel(globalDefault, globalIdentity, runnerDefault, projectDefault)) {
		return p.CredentialScopeIdentity // the project overlay contributed
	}
	if !credentialModelEqual(resolved, p.ResolveTieredModel(globalDefault, runnerDefault, projectDefault)) {
		return p.CredentialScopeIdentity // the identity's global model contributed
	}
	if !credentialModelEqual(resolved, p.ResolveTieredModel(globalDefault, runnerDefault)) {
		return p.CredentialScopeProject // the project default contributed
	}
	return p.CredentialScopeDevice
}

// credentialScopeLocalIdentity is the same attribution for a
// project-exclusive local identity, whose fold is global default, runner
// default, project default, identity model.
func credentialScopeLocalIdentity(globalDefault, runnerDefault, projectDefault, identity *p.IdentityModel) string {
	resolved := p.ResolveTieredModel(globalDefault, runnerDefault, projectDefault, identity)
	if !credentialModelEqual(resolved, p.ResolveTieredModel(globalDefault, runnerDefault, projectDefault)) {
		return p.CredentialScopeIdentity
	}
	if !credentialModelEqual(resolved, p.ResolveTieredModel(globalDefault, runnerDefault)) {
		return p.CredentialScopeProject
	}
	return p.CredentialScopeDevice
}

// credentialModelEqual compares two folded preferences. Two nils are the
// same fact: nothing is configured anywhere, which is the device scope.
func credentialModelEqual(a, b *p.IdentityModel) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// specModel extracts an overlay's model preference.
func specModel(o *p.IdentityOverlay) *p.IdentityModel {
	if o == nil {
		return nil
	}
	return o.Model
}
