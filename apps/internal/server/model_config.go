package server

// #1082: the Server's four-tier model configuration, deterministic
// resolution and config-time capability pre-validation (§4.1–4.3 of
// docs/design/team-identities-and-capabilities.zh-CN.md).
//
// The four tiers are exactly the design's fixed priority
// `项目内具体身份 > 项目兜底 > Runner 级默认 > 全局兜底`:
//
//   - 全局兜底: the global identity's Model (the existing #1083 catalog
//     field; the one authoritative source, never a shadow copy),
//   - Runner 级默认: identityCatalog.RunnerDefaults (this file's storage),
//   - 项目兜底: ProjectIdentities.Default (the protocol field this wave
//     adds),
//   - 项目内具体身份: the project overlay / project-exclusive local
//     identity Model (the existing #1083 fields).
//
// Every fold goes through protocol.ResolveTieredModel, so the priority is
// one shared rule set, not a per-caller re-implementation. An explicit CLI
// switch in any tier drops the model and effort inherited from the previous
// CLI.
//
// Config-time pre-validation (§4.3.1): every entry point that actually
// changes a model preference re-checks, before anything is written, that
// for every project at least one healthy online Runner satisfies ALL of
// that project's required identities' resolved models — precisely CLI →
// model, with auth and sandbox sub-observations concluded available. An
// unknown fact (an old Runner without the #1079 probe fields, an absent
// auth or sandbox sub-observation, an unreported model catalog) never
// counts as satisfied and is diagnosed as such. When no Runner matches,
// the write is refused with per-Runner diagnostics and nothing touches
// disk; there is no silent downgrade. Writes that do not change any model
// fact (unrelated prompt, snippet or tool edits, no-op model saves) skip
// the check entirely, so historical data and unrelated edits stay intact.
//
// Effort participates in the resolution fold and in change detection, but
// not in Runner matching: the #1079 probe reports no effort vocabulary, so
// an effort requirement has no online fact to match against and is carried,
// not fabricated.
//
// Runtime dispatch blocking and Feishu alerting stay out (issue #1082
// non-goals); no new binding, scheduling or alarm concept is introduced.
//
// Lock order: identities.mu -> runnersMu (validation reads the one
// heartbeat registry under its own lock; no heartbeat or claim path takes
// identities.mu while holding runnersMu).

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/obs"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// ErrModelCapability marks a model-configuration write refused by the
// config-time capability pre-validation (§4.3.1): no online Runner covers
// the affected scope. The HTTP layer maps it to 422 with the per-Runner
// diagnostics attached.
var ErrModelCapability = errors.New("model capability validation failed")

// ModelCapabilityIssue is one Runner's diagnostic inside a refused save:
// why that Runner cannot serve the requirement now.
type ModelCapabilityIssue struct {
	Runner string `json:"runner"`
	State  string `json:"state"`
	Reason string `json:"reason"`
}

// ModelCapabilityError carries the per-Runner diagnostics of one refused
// model-configuration save.
type ModelCapabilityError struct {
	Message string                 `json:"message"`
	Runners []ModelCapabilityIssue `json:"runners"`
}

func (e *ModelCapabilityError) Error() string {
	return ErrModelCapability.Error() + ": " + e.Message
}

// modelRequirement is one identity's resolved four-tier model preference in
// one project, under one candidate Runner's own default tier.
type modelRequirement struct {
	ID    string
	Model *p.IdentityModel
}

// ModelsConfigView is the management API read model: every configured
// project fallback and Runner default tier.
type ModelsConfigView struct {
	Projects map[string]*p.IdentityModel `json:"projects"`
	Runners  map[string]*p.IdentityModel `json:"runners"`
}

// ModelsConfigResult is one accepted model-configuration write's response:
// the Runner IDs that currently satisfy the checked scope.
type ModelsConfigResult struct {
	OK             bool     `json:"ok"`
	MatchedRunners []string `json:"matched_runners"`
}

// sameModel reports whether two optional model preferences carry the same
// set fields. IdentityModel is a comparable struct of three strings.
func sameModel(a, b *p.IdentityModel) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// projectRequirements resolves one project's required identities against
// one candidate Runner's default tier. The fold order per identity is
// exactly the design's: global identity Model (the 全局兜底 layer), the
// Runner's own default, the project fallback, then the project's
// identity-specific preference (overlay for a global identity, the local
// identity's own Model for a project-exclusive one). Disabled identities
// impose no requirement. The caller holds identities.mu.
func projectRequirements(cat identityCatalog, project string, runnerDefault *p.IdentityModel) []modelRequirement {
	pj := cat.Projects[project]
	var out []modelRequirement
	for _, g := range sortedIdentities(cat.Global) {
		spec := (*p.IdentityModel)(nil)
		enabled := g.EnabledOrTrue()
		if o, has := pj.Overlays[g.ID]; has {
			if !o.EnabledOrTrue() {
				enabled = false
			}
			spec = o.Model
		}
		if !enabled {
			continue
		}
		out = append(out, modelRequirement{ID: g.ID, Model: p.ResolveTieredModel(g.Model, runnerDefault, pj.Default, spec)})
	}
	for _, l := range pj.Local {
		if !l.EnabledOrTrue() {
			continue
		}
		out = append(out, modelRequirement{ID: l.ID, Model: p.ResolveTieredModel(runnerDefault, pj.Default, l.Model)})
	}
	return out
}

// requirementsChanged reports whether one project's model requirements
// differ between two catalog states. Runner defaults do not change inside a
// project-scoped write, so folding with a nil Runner default still detects
// every possible difference (view models, project fallback, enabled set).
func requirementsChanged(prev, next identityCatalog, project string) bool {
	a := activeRequirements(projectRequirements(prev, project, nil))
	b := activeRequirements(projectRequirements(next, project, nil))
	if len(a) != len(b) {
		return true
	}
	for i := range a {
		if a[i].ID != b[i].ID || !sameModel(a[i].Model, b[i].Model) {
			return true
		}
	}
	return false
}

// activeRequirements drops requirements that name no CLI target: an
// identity without a resolved model imposes nothing on the fleet, so adding
// or removing such an identity is not a model change.
func activeRequirements(reqs []modelRequirement) []modelRequirement {
	out := make([]modelRequirement, 0, len(reqs))
	for _, r := range reqs {
		if r.Model != nil && r.Model.CLI != "" {
			out = append(out, r)
		}
	}
	return out
}

// requirementsActive reports whether any requirement names an actual CLI →
// model target. A project with no model requirement imposes nothing on the
// Runner fleet and always passes.
func requirementsActive(reqs []modelRequirement) bool {
	for _, r := range reqs {
		if r.Model != nil && r.Model.CLI != "" {
			return true
		}
	}
	return false
}

// modelSatisfies matches one resolved preference against one Runner's live
// capability block: precisely CLI → model, with auth and sandbox concluded
// available. The bool answers "satisfied"; the strings name the failing
// observation's state and a bounded, credential-free diagnostic. Every
// unknown fact — old Runner without the probe fields, absent sub-observation,
// unreported model catalog — is diagnosed as unknown and never counts as
// satisfied (no fabricated availability).
func modelSatisfies(caps *p.RunnerCapabilities, m *p.IdentityModel) (bool, string, string) {
	if m == nil || m.CLI == "" {
		return true, "", ""
	}
	var tool *p.CLIToolObservation
	if caps != nil {
		for i := range caps.CLITools {
			if caps.CLITools[i].Name == m.CLI {
				tool = &caps.CLITools[i]
				break
			}
		}
	}
	if tool == nil {
		return false, p.CapabilityUnknown, "未上报 CLI " + m.CLI + " 的探测结果（旧 Runner 或探针未完成）"
	}
	if tool.State != p.ObservationAvailable {
		reason := tool.Reason
		if tool.State == p.ObservationUnavailable && reason == "" {
			reason = p.CLIReasonNotFound
		}
		return false, tool.State, "CLI " + m.CLI + " 不可用（" + obs.Safe(reason) + "）"
	}
	switch {
	case tool.Auth == nil:
		return false, p.CapabilityUnknown, "CLI " + m.CLI + " 认证状态未知（未上报 auth 子观测）"
	case tool.Auth.State != p.AuthConfigured:
		reason := "缺少登录/认证配置"
		if tool.Auth.State == p.AuthUnknown {
			reason = "认证状态未知（" + obs.Safe(tool.Auth.Reason) + "）"
		}
		return false, p.CapabilityUnknown, "CLI " + m.CLI + " " + reason
	}
	switch {
	case tool.Sandbox == nil:
		return false, p.CapabilityUnknown, "CLI " + m.CLI + " 沙箱自检状态未知（未上报 sandbox 子观测）"
	case tool.Sandbox.State != p.ObservationAvailable:
		reason := tool.Sandbox.Reason
		if reason == "" {
			reason = p.CLIReasonSandboxRefused
		}
		return false, tool.Sandbox.State, "CLI " + m.CLI + " 沙箱自检未通过（" + obs.Safe(reason) + "）"
	}
	if m.Model != "" {
		var catalog *p.CLIModels
		if caps != nil {
			for i := range caps.ModelCatalog {
				if caps.ModelCatalog[i].CLI == m.CLI {
					catalog = &caps.ModelCatalog[i]
					break
				}
			}
		}
		if catalog == nil {
			return false, p.CapabilityUnknown, "未上报 CLI " + m.CLI + " 的可用模型清单"
		}
		found := false
		for _, name := range catalog.Models {
			if name == m.Model {
				found = true
				break
			}
		}
		if !found {
			return false, p.CapabilityUnavailable, "缺少模型 " + m.Model
		}
	}
	return true, "", ""
}

// requirementsSatisfied reports whether one Runner satisfies every
// requirement; the first failure's identity, state and diagnostic come back.
func requirementsSatisfied(caps *p.RunnerCapabilities, reqs []modelRequirement) (string, bool, string, string) {
	for _, r := range reqs {
		if ok, state, reason := modelSatisfies(caps, r.Model); !ok {
			return r.ID, false, state, "身份 " + r.ID + "：" + reason
		}
	}
	return "", true, "", ""
}

// runnerFacts snapshots the one heartbeat registry: the online entries with
// their live capability blocks, and the IDs of registered Runners that are
// currently offline (kept so a refused save can name them).
func (s *Server) runnerFacts() ([]onlineCapabilityEntry, []string) {
	now := s.now()
	s.runnersMu.Lock()
	online := make([]onlineCapabilityEntry, 0, len(s.runners))
	var offline []string
	for id, rec := range s.runners {
		if !isRunnerOnline(rec, now) {
			offline = append(offline, id)
			continue
		}
		caps := cloneRunnerCapabilities(rec.snap.Capabilities)
		online = append(online, onlineCapabilityEntry{ID: id, Capabilities: caps, Platform: effectiveRunnerPlatform(rec, caps)})
	}
	s.runnersMu.Unlock()
	sort.Slice(online, func(i, j int) bool { return online[i].ID < online[j].ID })
	sort.Strings(offline)
	return online, offline
}

// matchedRunners returns the online Runner IDs that satisfy all of one
// project's requirements under each Runner's own default tier, plus whether
// anything is required at all. A project with no active requirement — under
// any candidate's fold — imposes nothing on the fleet: it passes
// unconditionally with every online Runner listed.
func matchedRunners(cat identityCatalog, project string, online []onlineCapabilityEntry) ([]string, bool) {
	all := make([]string, 0, len(online))
	for _, e := range online {
		all = append(all, e.ID)
	}
	sort.Strings(all)
	if !requirementsActive(projectRequirements(cat, project, nil)) {
		anyActive := false
		for _, e := range online {
			if requirementsActive(projectRequirements(cat, project, cat.RunnerDefaults[e.ID])) {
				anyActive = true
				break
			}
		}
		if !anyActive {
			return all, false
		}
	}
	var matched []string
	for _, e := range online {
		if _, ok, _, _ := requirementsSatisfied(e.Capabilities, projectRequirements(cat, project, cat.RunnerDefaults[e.ID])); ok {
			matched = append(matched, e.ID)
		}
	}
	sort.Strings(matched)
	return matched, true
}

// validateModelCoverageLocked is the config-time gate (§4.3.1) over the
// candidate catalog state: for every project, at least one healthy online
// Runner must satisfy all required identities' resolved models. Any failure
// refuses the whole write with per-Runner diagnostics; nothing has been
// written at that point. The caller holds identities.mu. It returns the
// per-project matched Runner lists of the passing state.
func (s *Server) validateModelCoverageLocked(next identityCatalog) (map[string][]string, error) {
	online, offline := s.runnerFacts()
	matched := map[string][]string{}
	names := make([]string, 0, len(s.projects))
	for name := range s.projects {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, project := range names {
		list, _ := matchedRunners(next, project, online)
		if len(list) > 0 {
			matched[project] = list
			continue
		}
		matched[project] = nil
		return nil, s.modelCoverageFailure(next, project, online, offline)
	}
	return matched, nil
}

// modelCoverageFailure assembles one project's refusal: the exact missing
// CLI → model targets and every Runner's reason for not satisfying them.
func (s *Server) modelCoverageFailure(cat identityCatalog, project string, online []onlineCapabilityEntry, offline []string) error {
	reqs := projectRequirements(cat, project, nil)
	var want []string
	for _, r := range reqs {
		if r.Model != nil && r.Model.CLI != "" {
			want = append(want, r.ID+"→"+r.Model.CLI+"/"+r.Model.Model)
		}
	}
	msg := fmt.Sprintf("项目 %s 没有满足全部必需身份模型的在线 Runner（%s）", project, strings.Join(want, "、"))
	if len(want) == 0 {
		msg = fmt.Sprintf("项目 %s 没有满足全部必需身份模型的在线 Runner", project)
	}
	var issues []ModelCapabilityIssue
	for _, e := range online {
		_, ok, state, reason := requirementsSatisfied(e.Capabilities, projectRequirements(cat, project, cat.RunnerDefaults[e.ID]))
		if !ok {
			issues = append(issues, ModelCapabilityIssue{Runner: e.ID, State: state, Reason: reason})
		}
	}
	if len(online) == 0 && len(offline) == 0 {
		msg += "；当前没有已注册的 Runner"
	}
	for _, id := range offline {
		issues = append(issues, ModelCapabilityIssue{Runner: id, State: "offline", Reason: "Runner 离线（超过心跳时限未上报），待上线后重新探测"})
	}
	return &ModelCapabilityError{Message: msg, Runners: issues}
}

// intersectMatched narrows per-project matched lists to the Runners that
// satisfy every project (used when a Runner default changes: its tier folds
// into every project's resolution).
func intersectMatched(perProject map[string][]string) []string {
	var out []string
	first := true
	for _, list := range perProject {
		if first {
			out = append([]string(nil), list...)
			first = false
			continue
		}
		keep := out[:0]
		for _, id := range out {
			if len(list) == 0 {
				continue
			}
			for _, v := range list {
				if v == id {
					keep = append(keep, id)
					break
				}
			}
		}
		out = keep
	}
	sort.Strings(out)
	return out
}

// SetProjectDefaultModel writes or clears one project's fallback model tier
// (项目兜底). A change passes only when the config-time gate holds; an
// unchanged value (a no-op save) keeps the stored state and skips the gate.
func (s *Server) SetProjectDefaultModel(project string, in *p.IdentityModel) (ModelsConfigResult, error) {
	m := (*p.IdentityModel)(nil)
	if in != nil {
		norm, err := in.Normalize()
		if err != nil {
			return ModelsConfigResult{}, err
		}
		m = &norm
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
	prev := cat
	next := cloneIdentityCatalog(cat)
	npj := next.Projects[project]
	npj.Default = m.Clone()
	next.Projects[project] = npj
	if sameModel(prev.Projects[project].Default, m) {
		return ModelsConfigResult{OK: true}, nil
	}
	matched, err := s.validateModelCoverageLocked(next)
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
// model tier (Runner 级默认). The Runner must already exist in the heartbeat
// registry; a change passes only when the config-time gate holds — which for
// this tier means the Runner set must still cover every project.
func (s *Server) SetRunnerDefaultModel(runner string, in *p.IdentityModel) (ModelsConfigResult, error) {
	m := (*p.IdentityModel)(nil)
	if in != nil {
		norm, err := in.Normalize()
		if err != nil {
			return ModelsConfigResult{}, err
		}
		m = &norm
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
	prev := cat
	next := cloneIdentityCatalog(cat)
	if m == nil {
		delete(next.RunnerDefaults, runner)
	} else {
		next.RunnerDefaults[runner] = m.Clone()
	}
	if sameModel(prev.RunnerDefaults[runner], m) {
		return ModelsConfigResult{OK: true}, nil
	}
	matched, err := s.validateModelCoverageLocked(next)
	if err != nil {
		return ModelsConfigResult{}, err
	}
	if err := s.saveIdentitiesLocked(next); err != nil {
		return ModelsConfigResult{}, err
	}
	s.identities.catalog = next
	return ModelsConfigResult{OK: true, MatchedRunners: intersectMatched(matched)}, nil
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

// validateProjectModelChangeLocked is the hook every project-scoped identity
// write runs before saving: only a write that actually changes the project's
// model requirements runs the config-time gate; unrelated prompt, snippet,
// tool or enabled-off edits keep the historical behaviour of passing without
// any capability check. The caller holds identities.mu.
func (s *Server) validateProjectModelChangeLocked(prev, next identityCatalog, project string) error {
	if !requirementsChanged(prev, next, project) {
		return nil
	}
	_, err := s.validateModelCoverageLocked(next)
	return err
}

// validateGlobalIdentityModelChangeLocked is the global identity write hook:
// a model or enabled change folds into every project's resolution, so the
// gate runs over all projects; an unrelated edit skips it.
func (s *Server) validateGlobalIdentityModelChangeLocked(prev, next identityCatalog, id string) error {
	if sameModel(prev.Global[id].Model, next.Global[id].Model) && prev.Global[id].EnabledOrTrue() == next.Global[id].EnabledOrTrue() {
		return nil
	}
	_, err := s.validateModelCoverageLocked(next)
	return err
}
