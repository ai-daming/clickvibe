package server

// #1082: the config-time capability pre-validation gate (§4.3.1) for every
// model-configuration write, split out of model_config.go (which keeps the
// storage and management read/setters) so the file concerns stay separate:
// this file holds only requirement resolution, Runner matching and the
// refusal diagnostics.
//
// Gate scope rules (§4.3.1 plus the single-fleet compatibility rules):
//
//   - A write is checked only against the projects whose model requirements
//     it actually changes. An unrelated project that already mismatches never
//     blocks an unrelated write.
//   - A project passes when at least one healthy online Runner satisfies all
//     of its required identities' resolved models (precisely CLI → model,
//     with auth and sandbox sub-observations concluded available). A project
//     that requires no model at all passes unconditionally; a pure
//     requirement-removal change therefore never fails.
//   - A Runner-tier write validates the target Runner itself: the target must
//     be online and must satisfy its own new effective default (a cleared
//     value inherits the global default tier, and is validated as that
//     effective setting), plus every project whose requirements change under
//     the target's fold. No other Runner can substitute for the target.
//   - A global-default write validates its own target even when no project's
//     requirements change: at least one online Runner must satisfy the new
//     global default as a standalone requirement.
//
// An unknown fact (an old Runner without the #1079 probe fields, an absent
// auth or sandbox sub-observation, an unreported model catalog) never counts
// as satisfied and is diagnosed as such. When no Runner matches, the write is
// refused with per-Runner diagnostics and nothing touches disk; there is no
// silent downgrade. Writes that do not change any model fact (unrelated
// prompt, snippet or tool edits, no-op model saves) skip the gate entirely.
//
// Effort participates in the resolution fold and in change detection, but
// not in Runner matching: the #1079 probe reports no effort vocabulary, so
// an effort requirement has no online fact to match against and is carried,
// not fabricated.
//
// Runtime dispatch blocking and Feishu alerting stay out (issue #1082
// non-goals); no new binding, scheduling or alarm concept is introduced. The
// default candidate fleet is simply the registered online Runners of the one
// heartbeat registry — no project-Runner binding concept exists.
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
// exactly the design's four-tier priority `项目内具体身份 > 项目兜底 >
// Runner 级默认 > 全局兜底`, least specific first. Compatibility of the
// existing #1083 data inside those four tiers:
//
//   - a global identity's own Model is the identity layer's base above the
//     admin-configurable global default (the overlay resolves over it), so
//     an existing global identity model keeps winning exactly as before —
//     the global default only fills the fields it leaves empty;
//   - a project-exclusive local identity has no global upper layer, so the
//     admin-configurable global default is its own 全局兜底 tier: with an
//     empty global identity model — and for every local identity — the
//     global value applies.
//
// Disabled identities impose no requirement. The caller holds identities.mu.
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
		out = append(out, modelRequirement{ID: g.ID, Model: p.ResolveTieredModel(cat.GlobalDefault, g.Model, runnerDefault, pj.Default, spec)})
	}
	for _, l := range pj.Local {
		if !l.EnabledOrTrue() {
			continue
		}
		out = append(out, modelRequirement{ID: l.ID, Model: p.ResolveTieredModel(cat.GlobalDefault, runnerDefault, pj.Default, l.Model)})
	}
	return out
}

// requirementsChanged reports whether one project's model requirements
// differ between two catalog states. Runner defaults do not change inside a
// project-scoped write, so folding with a nil Runner default still detects
// every possible difference (view models, project fallback, enabled set).
func requirementsChanged(prev, next identityCatalog, project string) bool {
	return foldChanged(projectRequirements(prev, project, nil), projectRequirements(next, project, nil))
}

// requirementsChangedForRunner reports whether one project's requirements
// differ between two catalog states as folded under one specific Runner's
// own default tier (the tier a Runner-default write changes). Only the
// addressed Runner's fold moves; other Runners' requirements cannot change.
func requirementsChangedForRunner(prev, next identityCatalog, project, runner string) bool {
	a := projectRequirements(prev, project, prev.RunnerDefaults[runner])
	b := projectRequirements(next, project, next.RunnerDefaults[runner])
	return foldChanged(activeRequirements(a), activeRequirements(b))
}

// foldChanged compares two sorted requirement lists by identity and model.
func foldChanged(a, b []modelRequirement) bool {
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

// changedProjects returns the sorted names of the Server's projects whose
// model requirements differ between two catalog states — the only projects
// a write's gate may check. Every registered project participates, not only
// the ones that already carry catalog entries: a project with no identity
// record still resolves its identities through the global and global
// default tiers.
func (s *Server) changedProjects(prev, next identityCatalog) []string {
	var out []string
	for name := range s.projects {
		if requirementsChanged(prev, next, name) {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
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

// validateProjectsLocked is the config-time gate (§4.3.1) over the candidate
// catalog state, restricted to the named projects: each is checked
// independently, and each must have at least one healthy online Runner
// satisfying its required identities' resolved models — unless it requires
// no model at all, in which case it passes unconditionally (a pure
// requirement-removal change never fails). A project that already mismatches
// but is not named here never blocks the write. The caller holds
// identities.mu. It returns each checked project's matched Runner list.
func (s *Server) validateProjectsLocked(cat identityCatalog, projects []string) (map[string][]string, error) {
	online, offline := s.runnerFacts()
	matched := map[string][]string{}
	for _, project := range projects {
		list, active := matchedRunners(cat, project, online)
		matched[project] = list
		if active && len(list) == 0 {
			return nil, s.modelCoverageFailure(cat, project, online, offline)
		}
	}
	return matched, nil
}

// validateModelChangeLocked is the hook every identity-layer write runs
// before saving: only a write that actually changes some project's model
// requirements runs the config-time gate, and only for those changed
// projects; unrelated prompt, snippet, tool or enabled-off edits keep the
// historical behaviour of passing without any capability check, and an
// unrelated project that already mismatches never blocks the write. The
// caller holds identities.mu.
func (s *Server) validateModelChangeLocked(prev, next identityCatalog) error {
	affected := s.changedProjects(prev, next)
	if len(affected) == 0 {
		return nil
	}
	_, err := s.validateProjectsLocked(next, affected)
	return err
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

// targetRunnerFacts finds one online Runner's live capability entry. A
// registered but currently offline Runner has no entry: the bool is false
// and the offline diagnostic names it.
func targetRunnerFact(online []onlineCapabilityEntry, runner string) (*onlineCapabilityEntry, bool) {
	for i := range online {
		if online[i].ID == runner {
			return &online[i], true
		}
	}
	return nil, false
}

// effectiveRunnerDefault is one Runner's own default tier as it actually
// resolves after a write: the written value, or — when the tier is empty —
// the inherited global default. Validation of the Runner tier always checks
// this effective setting, never the bare stored one.
func effectiveRunnerDefault(cat identityCatalog, runner string) *p.IdentityModel {
	if d := cat.RunnerDefaults[runner]; d != nil {
		return d
	}
	return cat.GlobalDefault
}

// unionMatched merges per-project matched Runner lists into one sorted
// union. A union (not an intersection) is the honest matched fleet of a
// multi-project write: each project is served by the Runners that satisfy
// it, and one project failing to narrow another's list would otherwise
// report success with an empty list.
func unionMatched(perProject map[string][]string) []string {
	seen := map[string]bool{}
	var out []string
	for _, list := range perProject {
		for _, id := range list {
			if !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
	}
	sort.Strings(out)
	return out
}

// validateRunnerTargetLocked is the Runner-tier gate: the target Runner must
// itself be online and satisfy its own new effective default, and must
// satisfy every project whose requirements change under its fold. No other
// Runner can stand in for the target: a Runner default names one machine's
// preference, so a fully capable bystander never validates an offline or
// incapable target. The caller holds identities.mu.
func (s *Server) validateRunnerTargetLocked(prev, next identityCatalog, runner string) error {
	online, _ := s.runnerFacts()
	target, ok := targetRunnerFact(online, runner)
	if !ok {
		return &ModelCapabilityError{
			Message: fmt.Sprintf("目标 Runner %s 当前离线，无法保存其默认模型（需目标 Runner 在线并满足实际生效的设置）", runner),
			Runners: []ModelCapabilityIssue{{Runner: runner, State: "offline", Reason: "Runner 离线（超过心跳时限未上报），待上线后重新探测"}},
		}
	}
	if ok2, _, reason := modelSatisfies(target.Capabilities, effectiveRunnerDefault(next, runner)); !ok2 {
		return &ModelCapabilityError{
			Message: fmt.Sprintf("目标 Runner %s 不满足其保存后的实际生效模型（%s）", runner, reason),
			Runners: []ModelCapabilityIssue{{Runner: runner, State: p.CapabilityUnknown, Reason: reason}},
		}
	}
	names := make([]string, 0, len(s.projects))
	for name := range s.projects {
		if requirementsChangedForRunner(prev, next, name, runner) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	for _, project := range names {
		if _, ok3, state, reason := requirementsSatisfied(target.Capabilities, projectRequirements(next, project, next.RunnerDefaults[runner])); !ok3 {
			return &ModelCapabilityError{
				Message: fmt.Sprintf("目标 Runner %s 无法满足项目 %s 变更后的必需身份模型（%s）", runner, project, reason),
				Runners: []ModelCapabilityIssue{{Runner: runner, State: state, Reason: reason}},
			}
		}
	}
	return nil
}

// validateGlobalDefaultTargetLocked is the global-tier target check: the new
// global default must be satisfiable by at least one online Runner even when
// no project's requirements change (zero affected projects never skips the
// target check). A cleared value sets no target. The caller holds
// identities.mu.
func (s *Server) validateGlobalDefaultTargetLocked(m *p.IdentityModel) error {
	if m == nil || m.CLI == "" {
		return nil
	}
	online, offline := s.runnerFacts()
	var issues []ModelCapabilityIssue
	for _, e := range online {
		if ok, state, reason := modelSatisfies(e.Capabilities, m); !ok {
			issues = append(issues, ModelCapabilityIssue{Runner: e.ID, State: state, Reason: reason})
		} else {
			return nil
		}
	}
	if len(issues) == 0 && len(offline) == 0 {
		return &ModelCapabilityError{Message: "全局兜底模型没有可满足它的在线 Runner（当前没有已注册的 Runner）"}
	}
	for _, id := range offline {
		issues = append(issues, ModelCapabilityIssue{Runner: id, State: "offline", Reason: "Runner 离线（超过心跳时限未上报），待上线后重新探测"})
	}
	return &ModelCapabilityError{Message: "全局兜底模型没有可满足它的在线 Runner", Runners: issues}
}
