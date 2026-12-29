package server

import (
	"errors"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// #1083 B1b: unit tests for the factory software identities and the
// segmented prompt preview assembly (apps/internal/server/identity_prompt.go).
// They assert the fixed segment order directly rather than through a protocol
// validator, since the assembler itself controls the order.

func ipBool(b bool) *bool { return &b }

func ipSnippets() map[string]p.PromptSnippet {
	return map[string]p.PromptSnippet{
		"go-test-discipline": {ID: "go-test-discipline", Name: "Go 测试纪律", Body: "Run go test -race on the affected packages."},
		"web-browser-qa":     {ID: "web-browser-qa", Name: "浏览器验收", Body: "Drive the real page in a browser."},
		"blank":              {ID: "blank", Name: "空片段", Body: "  \n\t"},
	}
}

func ipKinds(resp p.IdentityPreviewResponse) []string {
	out := make([]string, 0, len(resp.Segments))
	for _, s := range resp.Segments {
		out = append(out, s.Kind)
	}
	return out
}

func ipEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func ipKindIndex(kind string) int {
	switch kind {
	case p.PreviewSegmentBase:
		return 0
	case p.PreviewSegmentGlobal:
		return 1
	case p.PreviewSegmentProjectOverride:
		return 1
	case p.PreviewSegmentProjectAppend:
		return 2
	case p.PreviewSegmentSnippet:
		return 3
	case p.PreviewSegmentNotice:
		return 4
	}
	return -1
}

// ipAssertOrder enforces the assembly's own contract: base first, notice
// last, everything in between non-decreasing by kind rank, every segment
// non-empty, and snippet segments carry their Source.
func ipAssertOrder(t *testing.T, resp p.IdentityPreviewResponse) {
	t.Helper()
	if len(resp.Segments) < 2 {
		t.Fatalf("expected at least base+notice, got %v", ipKinds(resp))
	}
	if resp.Segments[0].Kind != p.PreviewSegmentBase {
		t.Fatalf("first segment must be base, got %q", resp.Segments[0].Kind)
	}
	if resp.Segments[len(resp.Segments)-1].Kind != p.PreviewSegmentNotice {
		t.Fatalf("last segment must be notice, got %q", resp.Segments[len(resp.Segments)-1].Kind)
	}
	last := -1
	seenNonSnippet := map[string]bool{}
	for i, s := range resp.Segments {
		rank := ipKindIndex(s.Kind)
		if rank < 0 {
			t.Fatalf("segment %d has unknown kind %q", i, s.Kind)
		}
		if rank < last {
			t.Fatalf("segment %d (%s) out of order after rank %d: %v", i, s.Kind, last, ipKinds(resp))
		}
		if rank == last && s.Kind != p.PreviewSegmentSnippet {
			t.Fatalf("segment %d (%s) repeats a non-snippet kind: %v", i, s.Kind, ipKinds(resp))
		}
		last = rank
		if strings.TrimSpace(s.Body) == "" {
			t.Fatalf("segment %d (%s) has an empty body", i, s.Kind)
		}
		if s.Kind == p.PreviewSegmentSnippet {
			if !p.ValidID(s.Source) {
				t.Fatalf("snippet segment %d has invalid source %q", i, s.Source)
			}
			continue
		}
		if seenNonSnippet[s.Kind] {
			t.Fatalf("non-snippet kind %q appears twice", s.Kind)
		}
		seenNonSnippet[s.Kind] = true
	}
}

func ipFind(resp p.IdentityPreviewResponse, kind string) (p.PreviewSegment, bool) {
	for _, s := range resp.Segments {
		if s.Kind == kind {
			return s, true
		}
	}
	return p.PreviewSegment{}, false
}

func ipSnippetSources(resp p.IdentityPreviewResponse) []string {
	var out []string
	for _, s := range resp.Segments {
		if s.Kind == p.PreviewSegmentSnippet {
			out = append(out, s.Source)
		}
	}
	return out
}

// --- factory identities ---

func TestIdentityPromptFactoryIdentities(t *testing.T) {
	got := factoryTeamIdentities()
	if len(got) != 3 {
		t.Fatalf("expected 3 base identities, got %d", len(got))
	}
	wantRoles := []p.IdentityRole{p.IdentityRoleLead, p.IdentityRoleWorker, p.IdentityRoleReviewer}
	for i, idn := range got {
		if idn.ID != p.BaseIdentityIDs[i] {
			t.Errorf("identity %d: id = %q, want %q", i, idn.ID, p.BaseIdentityIDs[i])
		}
		if idn.Role != wantRoles[i] {
			t.Errorf("identity %q: role = %q, want %q", idn.ID, idn.Role, wantRoles[i])
		}
		if !p.IsBaseIdentityID(idn.ID) {
			t.Errorf("identity %q must be a base id", idn.ID)
		}
		if strings.TrimSpace(idn.Name) == "" || strings.TrimSpace(idn.Description) == "" {
			t.Errorf("identity %q: name and description must be set", idn.ID)
		}
		if idn.Enabled != nil || !idn.EnabledOrTrue() {
			t.Errorf("identity %q: enabled must be absent (on by default)", idn.ID)
		}
		if idn.Tools != nil || idn.Model != nil || len(idn.SnippetIDs) != 0 {
			t.Errorf("identity %q: factory preset must not pre-set tools/model/snippets", idn.ID)
		}
		// The factory preset must be a substantive software-development prompt:
		// a substantial body that spells out the role's coordinates, not a stub
		// and not the layer-1 base text.
		if len([]rune(idn.Prompt)) < 800 {
			t.Errorf("identity %q: factory prompt too small (%d runes) to be the complete software preset", idn.ID, len([]rune(idn.Prompt)))
		}
		if base := identityPermissionBase(idn.Role); strings.Contains(idn.Prompt, base) {
			t.Errorf("identity %q: factory prompt must not duplicate the layer-1 base", idn.ID)
		}
	}
	// Distinct prompts per role.
	seen := map[string]string{}
	for _, idn := range got {
		if other, ok := seen[idn.Prompt]; ok {
			t.Errorf("identities %q and %q share the same factory prompt", other, idn.ID)
		}
		seen[idn.Prompt] = idn.ID
	}

	// Fresh copy every call: a caller mutation never corrupts the factory.
	got[0].Prompt = "mutated"
	got[1].Role = p.IdentityRoleReviewer
	again := factoryTeamIdentities()
	if again[0].Prompt == "mutated" || again[1].Role != p.IdentityRoleWorker {
		t.Error("factoryTeamIdentities must return a fresh copy each call")
	}
}

func TestIdentityPromptFactoryExcludesLayer1AndRuntimeFacts(t *testing.T) {
	// The base invariants moved to layer 1, and runtime facts belong to the
	// runtime layer: the factory layer-2 prompts must not carry them.
	layer1Markers := []string{
		"[层 1 · 系统权限与流程底座", "本段是程序硬编码的只读底座",
		"[系统声明]", "模拟角色预览",
	}
	runtimeMarkers := []string{
		"# Task", "# Issue", "# Project", "# Shared context", "# Team", "# Specialists",
		"# Review history", "# Inbox", "Authoritative facts", "Worker capacity",
	}
	for _, idn := range factoryTeamIdentities() {
		for _, m := range layer1Markers {
			if strings.Contains(idn.Prompt, m) {
				t.Errorf("identity %q factory prompt carries layer-1 marker %q", idn.ID, m)
			}
		}
		for _, m := range runtimeMarkers {
			if strings.Contains(idn.Prompt, m) {
				t.Errorf("identity %q factory prompt carries runtime marker %q", idn.ID, m)
			}
		}
	}
	// The generic cross-industry restrictions are not repeated in layer 2:
	// toggle policy / harness facts are layer-1 concerns now.
	for _, banned := range []string{"Do not introduce feature flags", "$CV_ARTIFACT_DIR", "cv_sync", "Worker capacity"} {
		for _, idn := range factoryTeamIdentities() {
			if strings.Contains(idn.Prompt, banned) {
				t.Errorf("identity %q factory prompt still carries generic restriction %q", idn.ID, banned)
			}
		}
	}
}

func TestIdentityPromptFactorySoftwareBaseline(t *testing.T) {
	// The factory software preset must be substantive per role: enough to
	// work out of the box with no configuration.
	checks := map[string][]string{
		"lead":     {"delegat", "integrat", "review", "acceptance"},
		"worker":   {"reproduc", "test", "verify", "evidence"},
		"reviewer": {"independen", "blocker", "suggestion", "gap", "reset"},
	}
	for _, idn := range factoryTeamIdentities() {
		lower := strings.ToLower(idn.Prompt)
		for _, needle := range checks[idn.ID] {
			if !strings.Contains(lower, needle) {
				t.Errorf("identity %q factory prompt missing software-baseline concept %q", idn.ID, needle)
			}
		}
	}
}

// --- layer 1: cross-industry read-only base per role ---

func TestIdentityPermissionBaseCrossIndustryPerRole(t *testing.T) {
	bases := map[p.IdentityRole]string{}
	for _, role := range []p.IdentityRole{p.IdentityRoleLead, p.IdentityRoleWorker, p.IdentityRoleReviewer} {
		base := identityPermissionBase(role)
		if strings.TrimSpace(base) == "" {
			t.Fatalf("role %q has no layer-1 base", role)
		}
		if !strings.HasPrefix(base, "[层 1 · 系统权限与流程底座") {
			t.Errorf("role %q base missing the layer-1 marker: %q", role, base[:min(len(base), 40)])
		}
		if !strings.Contains(base, "程序硬编码的只读底座") {
			t.Errorf("role %q base must declare itself read-only", role)
		}
		// Cross-industry: the base never carries software-only vocabulary.
		lower := strings.ToLower(base)
		for _, banned := range []string{"git", "ci ", "commit", "pull request", " go ", "golang", "代码", "仓库"} {
			if strings.Contains(lower, banned) {
				t.Errorf("role %q base must stay cross-industry, carries %q", role, banned)
			}
		}
		bases[role] = base
	}
	for k, b := range bases {
		if k != p.IdentityRoleLead && strings.Contains(b, bases[p.IdentityRoleLead]) {
			t.Errorf("role %q base embeds the lead base", k)
		}
	}
	if identityPermissionBase("unknown") != "" {
		t.Error("unknown role must have no permission base")
	}
	// Lead base states the boundary: responsible for delivery, never produces.
	lead := bases[p.IdentityRoleLead]
	for _, want := range []string{"不直接产出最终交付物", "不能把评审的打回改成通过", "系统按授权执行"} {
		if !strings.Contains(lead, want) {
			t.Errorf("lead base missing invariant %q", want)
		}
	}
	// Worker base: writable isolated workspace, reports honestly.
	worker := bases[p.IdentityRoleWorker]
	for _, want := range []string{"独立可写工作区", "如实", "没有协调权与正式评审权"} {
		if !strings.Contains(worker, want) {
			t.Errorf("worker base missing invariant %q", want)
		}
	}
	// Reviewer base: isolated copy, gates release, never turns producer.
	reviewer := bases[p.IdentityRoleReviewer]
	for _, want := range []string{"隔离的评审副本", "发布门禁", "不得转任成果产出", "严格独立"} {
		if !strings.Contains(reviewer, want) {
			t.Errorf("reviewer base missing invariant %q", want)
		}
	}
}

// --- assembly: plain global identity ---

func TestIdentityPreviewPlainGlobal(t *testing.T) {
	idn := p.TeamIdentity{
		ID: "worker", Name: "Worker", Description: "交付者", Role: p.IdentityRoleWorker,
		Prompt: "implement the change", SnippetIDs: []string{"go-test-discipline", "web-browser-qa"},
	}
	resp, err := assembleIdentityPreview(idn, nil, false, "", ipSnippets())
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}
	ipAssertOrder(t, resp)
	want := []string{p.PreviewSegmentBase, p.PreviewSegmentGlobal, p.PreviewSegmentSnippet, p.PreviewSegmentSnippet, p.PreviewSegmentNotice}
	if got := ipKinds(resp); !ipEqual(got, want) {
		t.Fatalf("segment kinds = %v, want %v", got, want)
	}
	if resp.ID != "worker" || resp.Role != p.IdentityRoleWorker || !resp.Enabled {
		t.Errorf("response header wrong: %+v", resp)
	}
	if resp.Tools != nil {
		t.Errorf("nil Tools must stay nil, got %v", resp.Tools)
	}
	if resp.Model != nil {
		t.Errorf("absent model must stay nil, got %+v", resp.Model)
	}
	base := resp.Segments[0].Body
	if !strings.Contains(base, "成果产出权") {
		t.Errorf("base segment must be the worker scope: %q", base[:min(len(base), 60)])
	}
	global, _ := ipFind(resp, p.PreviewSegmentGlobal)
	if !strings.Contains(global.Body, "定位：交付者") || !strings.Contains(global.Body, "implement the change") {
		t.Errorf("global segment must carry description then prompt: %q", global.Body)
	}
	if got := ipSnippetSources(resp); !ipEqual(got, []string{"go-test-discipline", "web-browser-qa"}) {
		t.Errorf("snippet order = %v", got)
	}
	if got := resp.Segments[2].Body; got != "Run go test -race on the affected packages." {
		t.Errorf("snippet body must be the snippet's verbatim body, got %q", got)
	}
	if !strings.Contains(resp.Segments[len(resp.Segments)-1].Body, "不改变系统授权、工具上限、项目事实与当前任务") {
		t.Errorf("notice segment missing the closing declaration: %q", resp.Segments[len(resp.Segments)-1].Body)
	}
}

func TestIdentityPreviewOmitsEmptySegments(t *testing.T) {
	// An identity with no prompt and no description has no global layer-2
	// block: base + notice only, no empty segments emitted.
	idn := p.TeamIdentity{ID: "custom", Name: "Custom", Role: p.IdentityRoleWorker}
	resp, err := assembleIdentityPreview(idn, nil, false, "", nil)
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}
	ipAssertOrder(t, resp)
	want := []string{p.PreviewSegmentBase, p.PreviewSegmentNotice}
	if got := ipKinds(resp); !ipEqual(got, want) {
		t.Fatalf("segment kinds = %v, want %v", got, want)
	}
	if _, ok := ipFind(resp, p.PreviewSegmentGlobal); ok {
		t.Error("empty global segment must be omitted")
	}
}

func TestIdentityPreviewToolsNarrowingAndModelPreserved(t *testing.T) {
	// nil tools (role's full set) stays nil; an explicit empty narrowing stays
	// explicit empty; a set narrowing stays as-is; the model is copied.
	full := p.TeamIdentity{ID: "a", Name: "A", Role: p.IdentityRoleWorker, Prompt: "x"}
	resp, err := assembleIdentityPreview(full, nil, false, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Tools != nil {
		t.Errorf("nil tools must stay nil, got %#v", resp.Tools)
	}

	none := p.TeamIdentity{ID: "b", Name: "B", Role: p.IdentityRoleWorker, Prompt: "x", Tools: []string{}}
	resp, err = assembleIdentityPreview(none, nil, false, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Tools == nil || len(resp.Tools) != 0 {
		t.Errorf("explicit empty tools must stay non-nil empty, got %#v", resp.Tools)
	}

	model := &p.IdentityModel{CLI: p.IdentityCLICodex, Model: "gpt-5", Effort: "high"}
	narrowed := p.TeamIdentity{ID: "c", Name: "C", Role: p.IdentityRoleWorker, Prompt: "x", Tools: []string{"cv_done", "cv_talk"}, Model: model}
	resp, err = assembleIdentityPreview(narrowed, nil, false, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !ipEqual(resp.Tools, []string{"cv_done", "cv_talk"}) {
		t.Errorf("tools = %v", resp.Tools)
	}
	if resp.Model == nil || resp.Model.CLI != p.IdentityCLICodex || resp.Model.Model != "gpt-5" || resp.Model.Effort != "high" {
		t.Errorf("model = %+v", resp.Model)
	}
	if model.Effort != "high" {
		t.Errorf("assembling must not mutate the input model, got %q", model.Effort)
	}
	// Mutating the response must not alias the input model.
	resp.Model.Effort = "low"
	resp.Tools[0] = "mutated"
	if narrowed.Tools[0] != "cv_done" {
		t.Error("response tools must be a copy, not an alias")
	}
}

// --- assembly: project overlay modes ---

func TestIdentityPreviewProjectAppend(t *testing.T) {
	idn := p.TeamIdentity{
		ID: "worker", Name: "Worker", Description: "交付者", Role: p.IdentityRoleWorker,
		Prompt: "global prompt", SnippetIDs: []string{"go-test-discipline"},
	}
	overlay := &p.IdentityOverlay{
		Mode:             p.IdentityOverlayAppend,
		PromptAppend:     "project extra guidance",
		SnippetIDsAppend: []string{"go-test-discipline", "web-browser-qa"},
	}
	resp, err := assembleIdentityPreview(idn, overlay, false, "", ipSnippets())
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}
	ipAssertOrder(t, resp)
	want := []string{p.PreviewSegmentBase, p.PreviewSegmentGlobal, p.PreviewSegmentProjectAppend, p.PreviewSegmentSnippet, p.PreviewSegmentSnippet, p.PreviewSegmentNotice}
	if got := ipKinds(resp); !ipEqual(got, want) {
		t.Fatalf("segment kinds = %v, want %v", got, want)
	}
	global, _ := ipFind(resp, p.PreviewSegmentGlobal)
	if !strings.Contains(global.Body, "global prompt") {
		t.Errorf("append keeps the global prompt: %q", global.Body)
	}
	appendSeg, _ := ipFind(resp, p.PreviewSegmentProjectAppend)
	if !strings.Contains(appendSeg.Body, "project extra guidance") {
		t.Errorf("append segment body: %q", appendSeg.Body)
	}
	// Global snippets first, then appended, first-seen deduplicated.
	if got := ipSnippetSources(resp); !ipEqual(got, []string{"go-test-discipline", "web-browser-qa"}) {
		t.Errorf("merged snippet order = %v", got)
	}
	if !resp.Enabled {
		t.Error("append overlay without Enabled must stay enabled")
	}
}

func TestIdentityPreviewProjectAppendEmptyOmitsSegment(t *testing.T) {
	idn := p.TeamIdentity{ID: "worker", Name: "Worker", Role: p.IdentityRoleWorker, Prompt: "global prompt"}
	overlay := &p.IdentityOverlay{Mode: p.IdentityOverlayAppend}
	resp, err := assembleIdentityPreview(idn, overlay, false, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	ipAssertOrder(t, resp)
	if _, ok := ipFind(resp, p.PreviewSegmentProjectAppend); ok {
		t.Error("empty prompt_append must not emit a project_append segment")
	}
	want := []string{p.PreviewSegmentBase, p.PreviewSegmentGlobal, p.PreviewSegmentNotice}
	if got := ipKinds(resp); !ipEqual(got, want) {
		t.Fatalf("segment kinds = %v, want %v", got, want)
	}
}

func TestIdentityPreviewProjectOverride(t *testing.T) {
	// Clone-independent override: the project edits the whole layer 2 itself
	// and no longer follows the global prompt or snippet list.
	idn := p.TeamIdentity{
		ID: "worker", Name: "Worker", Description: "global description", Role: p.IdentityRoleWorker,
		Prompt: "global prompt", SnippetIDs: []string{"go-test-discipline"},
	}
	overlay := &p.IdentityOverlay{
		Mode:       p.IdentityOverlayOverride,
		Prompt:     "project's own complete prompt",
		SnippetIDs: []string{"web-browser-qa"},
	}
	resp, err := assembleIdentityPreview(idn, overlay, false, "", ipSnippets())
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}
	ipAssertOrder(t, resp)
	want := []string{p.PreviewSegmentBase, p.PreviewSegmentProjectOverride, p.PreviewSegmentSnippet, p.PreviewSegmentNotice}
	if got := ipKinds(resp); !ipEqual(got, want) {
		t.Fatalf("segment kinds = %v, want %v", got, want)
	}
	if _, ok := ipFind(resp, p.PreviewSegmentGlobal); ok {
		t.Error("override must not emit the global segment")
	}
	ov, _ := ipFind(resp, p.PreviewSegmentProjectOverride)
	if !strings.Contains(ov.Body, "project's own complete prompt") {
		t.Errorf("override body: %q", ov.Body)
	}
	if strings.Contains(ov.Body, "global prompt") || strings.Contains(ov.Body, "global description") {
		t.Errorf("override must replace the global layer-2 text wholesale: %q", ov.Body)
	}
	if got := ipSnippetSources(resp); !ipEqual(got, []string{"web-browser-qa"}) {
		t.Errorf("override snippet list must replace the global one, got %v", got)
	}
}

func TestIdentityPreviewProjectOverrideEmptyPromptStillSegmentBaseOnly(t *testing.T) {
	// An override with an empty prompt and no snippets is a deliberate empty
	// layer 2: base + notice, no override segment, no global segment.
	idn := p.TeamIdentity{ID: "worker", Name: "Worker", Role: p.IdentityRoleWorker, Prompt: "global prompt"}
	overlay := &p.IdentityOverlay{Mode: p.IdentityOverlayOverride}
	resp, err := assembleIdentityPreview(idn, overlay, false, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	ipAssertOrder(t, resp)
	want := []string{p.PreviewSegmentBase, p.PreviewSegmentNotice}
	if got := ipKinds(resp); !ipEqual(got, want) {
		t.Fatalf("segment kinds = %v, want %v", got, want)
	}
}

// --- assembly: project-exclusive local identity, no global inheritance ---

func TestIdentityPreviewProjectLocalNoGlobalInheritance(t *testing.T) {
	// A project-exclusive identity has no global upper layer: its own
	// description+prompt and snippets are the whole layer 2, emitted as
	// project_override, never a global segment.
	globalPrompt := "a global identity prompt that must never leak"
	local := p.TeamIdentity{
		ID: "ui-qa", Name: "UI QA", Description: "前端项目专属验收", Role: p.IdentityRoleReviewer,
		Prompt: "local prompt", SnippetIDs: []string{"web-browser-qa"},
	}
	resp, err := assembleIdentityPreview(local, nil, true, "", ipSnippets())
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}
	ipAssertOrder(t, resp)
	want := []string{p.PreviewSegmentBase, p.PreviewSegmentProjectOverride, p.PreviewSegmentSnippet, p.PreviewSegmentNotice}
	if got := ipKinds(resp); !ipEqual(got, want) {
		t.Fatalf("segment kinds = %v, want %v", got, want)
	}
	if _, ok := ipFind(resp, p.PreviewSegmentGlobal); ok {
		t.Error("project-local identity must never emit a global segment")
	}
	if _, ok := ipFind(resp, p.PreviewSegmentProjectAppend); ok {
		t.Error("project-local identity must never emit a project_append segment")
	}
	ov, _ := ipFind(resp, p.PreviewSegmentProjectOverride)
	if !strings.Contains(ov.Body, "定位：前端项目专属验收") || !strings.Contains(ov.Body, "local prompt") {
		t.Errorf("project_override must carry the local description+prompt: %q", ov.Body)
	}
	if strings.Contains(ov.Body, globalPrompt) {
		t.Error("project-local identity must not inherit a global prompt")
	}
	if !strings.Contains(resp.Segments[0].Body, "正式评审权") {
		t.Error("base must render the identity's own reviewer scope")
	}
}

func TestIdentityPreviewProjectLocalIgnoresOverlayText(t *testing.T) {
	// A stray overlay passed for a project-local identity must not inject
	// global/append text or replace the local definition; only its Enabled
	// stop can hide the identity.
	local := p.TeamIdentity{ID: "integrator", Name: "Integrator", Role: p.IdentityRoleWorker, Prompt: "local only"}
	overlay := &p.IdentityOverlay{Mode: p.IdentityOverlayAppend, PromptAppend: "should not appear", Prompt: "also not", Enabled: ipBool(false)}
	resp, err := assembleIdentityPreview(local, overlay, true, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	ipAssertOrder(t, resp)
	if got := ipKinds(resp); !ipEqual(got, []string{p.PreviewSegmentBase, p.PreviewSegmentProjectOverride, p.PreviewSegmentNotice}) {
		t.Fatalf("segment kinds = %v", got)
	}
	if strings.Contains(resp.Segments[1].Body, "should not appear") || strings.Contains(resp.Segments[1].Body, "also not") {
		t.Errorf("overlay text leaked into a project-local preview: %q", resp.Segments[1].Body)
	}
	if strings.TrimSpace(resp.Segments[1].Body) != "local only" {
		t.Errorf("project-local project_override must be the local prompt exactly, got %q", resp.Segments[1].Body)
	}
	if resp.Enabled {
		t.Error("overlay Enabled=false must hide the identity")
	}
}

// --- effective enabled tri-state ---

func TestIdentityPreviewEffectiveEnabled(t *testing.T) {
	base := p.TeamIdentity{ID: "worker", Name: "Worker", Role: p.IdentityRoleWorker, Prompt: "x"}
	cases := []struct {
		name         string
		identityOff  *bool
		overlayOff   *bool
		projectLocal bool
		want         bool
	}{
		{"absent identity + no overlay = on", nil, nil, false, true},
		{"identity explicitly on", ipBool(true), nil, false, true},
		{"identity disabled", ipBool(false), nil, false, false},
		{"overlay disabled hides enabled identity", nil, ipBool(false), false, false},
		{"identity disabled + overlay on stays disabled", ipBool(false), ipBool(true), false, false},
		{"local identity disabled", ipBool(false), nil, true, false},
		{"local identity on", nil, nil, true, true},
	}
	for _, c := range cases {
		idn := base
		idn.Enabled = c.identityOff
		var overlay *p.IdentityOverlay
		if c.overlayOff != nil {
			overlay = &p.IdentityOverlay{Enabled: c.overlayOff}
		}
		resp, err := assembleIdentityPreview(idn, overlay, c.projectLocal, "", nil)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if resp.Enabled != c.want {
			t.Errorf("%s: enabled = %v, want %v", c.name, resp.Enabled, c.want)
		}
		// A disabled identity still renders its segments so the admin can see
		// what it would send; only the effective enabled flag changes.
		ipAssertOrder(t, resp)
	}
}

// --- simulated alternate role and tool ceilings ---

func TestIdentityPreviewSimulatedRoleUsesEffectiveBaseAndNeverOverCeiling(t *testing.T) {
	idn := p.TeamIdentity{
		ID: "worker", Name: "Worker", Role: p.IdentityRoleWorker, Prompt: "x",
		Tools: []string{"cv_done"},
	}
	resp, err := assembleIdentityPreview(idn, nil, false, p.IdentityRoleReviewer, nil)
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}
	ipAssertOrder(t, resp)
	if resp.Role != p.IdentityRoleReviewer {
		t.Errorf("response role must be the simulated role, got %q", resp.Role)
	}
	base := resp.Segments[0].Body
	if !strings.Contains(base, "[层 1 · 系统权限与流程底座 · 正式评审权]") {
		t.Errorf("base must render the simulated reviewer scope: %q", base[:min(len(base), 80)])
	}
	if strings.Contains(base, "[层 1 · 系统权限与流程底座 · 成果产出权]") {
		t.Errorf("base must not render the stored worker scope when simulating reviewer: %q", base[:min(len(base), 80)])
	}
	if !strings.Contains(base, "[模拟角色预览]") || !strings.Contains(base, "存储的权限范围是「worker」") {
		t.Errorf("base must carry the simulation caveat naming the stored scope: %q", base)
	}
	if !strings.Contains(base, "不能越过权限上限") {
		t.Errorf("base must state declared tools never lift the ceiling: %q", base)
	}
	// The simulated preview never represents an over-ceiling tool as allowed:
	// the response tools stay the identity's own narrowing, never the simulated
	// role's tool set, and no tool outside the identity's declaration appears.
	for _, name := range resp.Tools {
		if name != "cv_done" {
			t.Errorf("simulated preview leaked a tool not declared by the identity: %q", name)
		}
	}
	if !ipEqual(resp.Tools, []string{"cv_done"}) {
		t.Errorf("tools must stay the stored narrowing, got %v", resp.Tools)
	}
}

func TestIdentityPreviewSameRoleHasNoSimulationCaveat(t *testing.T) {
	idn := p.TeamIdentity{ID: "lead", Name: "Lead", Role: p.IdentityRoleLead, Prompt: "x"}
	for _, pr := range []p.IdentityRole{"", p.IdentityRoleLead} {
		resp, err := assembleIdentityPreview(idn, nil, false, pr, nil)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(resp.Segments[0].Body, "[模拟角色预览]") {
			t.Errorf("previewRole=%q: no simulation caveat for the identity's own role", pr)
		}
		if resp.Role != p.IdentityRoleLead {
			t.Errorf("previewRole=%q: role = %q", pr, resp.Role)
		}
	}
}

// --- failure paths ---

func TestIdentityPreviewRejectsUnknownPreviewRole(t *testing.T) {
	idn := p.TeamIdentity{ID: "worker", Name: "Worker", Role: p.IdentityRoleWorker, Prompt: "x"}
	_, err := assembleIdentityPreview(idn, nil, false, "admin", nil)
	if err == nil || !errors.Is(err, p.ErrIdentityInvalid) {
		t.Fatalf("unknown preview role must be refused wrapping ErrIdentityInvalid, got %v", err)
	}
}

func TestIdentityPreviewRejectsInvalidIdentityRole(t *testing.T) {
	idn := p.TeamIdentity{ID: "worker", Name: "Worker", Role: "boss", Prompt: "x"}
	if _, err := assembleIdentityPreview(idn, nil, false, "", nil); err == nil || !errors.Is(err, p.ErrIdentityInvalid) {
		t.Fatalf("invalid identity role must be refused wrapping ErrIdentityInvalid, got %v", err)
	}
	// An explicit valid previewRole wins when the stored role is invalid.
	resp, err := assembleIdentityPreview(idn, nil, false, p.IdentityRoleWorker, nil)
	if err != nil {
		t.Fatalf("explicit valid previewRole should render: %v", err)
	}
	if resp.Role != p.IdentityRoleWorker {
		t.Errorf("explicit previewRole must be the response role, got %q", resp.Role)
	}
	if strings.Contains(resp.Segments[0].Body, "boss") {
		t.Errorf("stray stored role leaked into the base caveat: %q", resp.Segments[0].Body[:min(len(resp.Segments[0].Body), 120)])
	}
}

func TestIdentityPreviewRejectsMissingSnippet(t *testing.T) {
	idn := p.TeamIdentity{ID: "worker", Name: "Worker", Role: p.IdentityRoleWorker, Prompt: "x", SnippetIDs: []string{"go-test-discipline", "does-not-exist"}}
	_, err := assembleIdentityPreview(idn, nil, false, "", ipSnippets())
	if err == nil || !errors.Is(err, p.ErrIdentityInvalid) {
		t.Fatalf("missing snippet reference must be refused wrapping ErrIdentityInvalid, got %v", err)
	}
	if !strings.Contains(err.Error(), "does-not-exist") {
		t.Errorf("error must name the missing snippet: %v", err)
	}
}

func TestIdentityPreviewRejectsMissingOverlaySnippet(t *testing.T) {
	idn := p.TeamIdentity{ID: "worker", Name: "Worker", Role: p.IdentityRoleWorker, Prompt: "x"}
	overlay := &p.IdentityOverlay{Mode: p.IdentityOverlayAppend, SnippetIDsAppend: []string{"missing-append"}}
	if _, err := assembleIdentityPreview(idn, overlay, false, "", ipSnippets()); err == nil || !errors.Is(err, p.ErrIdentityInvalid) {
		t.Fatalf("missing appended snippet must be refused, got %v", err)
	}
	override := &p.IdentityOverlay{Mode: p.IdentityOverlayOverride, SnippetIDs: []string{"missing-override"}}
	if _, err := assembleIdentityPreview(idn, override, false, "", ipSnippets()); err == nil || !errors.Is(err, p.ErrIdentityInvalid) {
		t.Fatalf("missing override snippet must be refused, got %v", err)
	}
	local := p.TeamIdentity{ID: "integrator", Name: "I", Role: p.IdentityRoleWorker, Prompt: "x", SnippetIDs: []string{"missing-local"}}
	if _, err := assembleIdentityPreview(local, nil, true, "", ipSnippets()); err == nil || !errors.Is(err, p.ErrIdentityInvalid) {
		t.Fatalf("missing local snippet must be refused, got %v", err)
	}
}

func TestIdentityPreviewRejectsBlankSnippetBody(t *testing.T) {
	idn := p.TeamIdentity{ID: "worker", Name: "Worker", Role: p.IdentityRoleWorker, Prompt: "x", SnippetIDs: []string{"blank"}}
	if _, err := assembleIdentityPreview(idn, nil, false, "", ipSnippets()); err == nil || !errors.Is(err, p.ErrIdentityInvalid) {
		t.Fatalf("blank snippet body must be refused, got %v", err)
	}
}

func TestIdentityPreviewRejectsUnknownOverlayMode(t *testing.T) {
	idn := p.TeamIdentity{ID: "worker", Name: "Worker", Role: p.IdentityRoleWorker, Prompt: "x"}
	overlay := &p.IdentityOverlay{Mode: "replace"}
	if _, err := assembleIdentityPreview(idn, overlay, false, "", nil); err == nil || !errors.Is(err, p.ErrIdentityInvalid) {
		t.Fatalf("unknown overlay mode must be refused, got %v", err)
	}
}

func TestIdentityPreviewNilSnippetsMapWithNoRefs(t *testing.T) {
	idn := p.TeamIdentity{ID: "worker", Name: "Worker", Role: p.IdentityRoleWorker, Prompt: "x"}
	if _, err := assembleIdentityPreview(idn, nil, false, "", nil); err != nil {
		t.Fatalf("no refs never touch the snippets map: %v", err)
	}
	idn.SnippetIDs = []string{"go-test-discipline"}
	if _, err := assembleIdentityPreview(idn, nil, false, "", nil); err == nil {
		t.Fatal("a ref against a nil map must be refused, not silently skipped")
	}
}

func TestIdentityPreviewSnippetDedupFirstSeenAcrossSources(t *testing.T) {
	idn := p.TeamIdentity{ID: "worker", Name: "Worker", Role: p.IdentityRoleWorker, Prompt: "x",
		SnippetIDs: []string{"a", "b", "a"}}
	overlay := &p.IdentityOverlay{Mode: p.IdentityOverlayAppend, SnippetIDsAppend: []string{"b", "c", "c"}}
	snips := map[string]p.PromptSnippet{
		"a": {ID: "a", Body: "A"}, "b": {ID: "b", Body: "B"}, "c": {ID: "c", Body: "C"},
	}
	resp, err := assembleIdentityPreview(idn, overlay, false, "", snips)
	if err != nil {
		t.Fatal(err)
	}
	ipAssertOrder(t, resp)
	if got := ipSnippetSources(resp); !ipEqual(got, []string{"a", "b", "c"}) {
		t.Fatalf("dedup order = %v, want [a b c]", got)
	}
}

func TestIdentityPreviewFactoryIdentityRendersZeroConfig(t *testing.T) {
	// A factory identity with no configuration at all renders a complete,
	// ordered preview: base (its scope) + the software preset global + notice.
	for _, idn := range factoryTeamIdentities() {
		resp, err := assembleIdentityPreview(idn, nil, false, "", nil)
		if err != nil {
			t.Fatalf("factory identity %q: %v", idn.ID, err)
		}
		ipAssertOrder(t, resp)
		want := []string{p.PreviewSegmentBase, p.PreviewSegmentGlobal, p.PreviewSegmentNotice}
		if got := ipKinds(resp); !ipEqual(got, want) {
			t.Errorf("factory identity %q: segment kinds = %v, want %v", idn.ID, got, want)
		}
		if !strings.Contains(resp.Segments[0].Body, identityScopeLabel(idn.Role)) {
			t.Errorf("factory identity %q: base must name its scope %q", idn.ID, identityScopeLabel(idn.Role))
		}
		global, _ := ipFind(resp, p.PreviewSegmentGlobal)
		if !strings.Contains(global.Body, idn.Prompt) {
			t.Errorf("factory identity %q: global segment must carry the factory prompt", idn.ID)
		}
		if _, ok := ipFind(resp, p.PreviewSegmentSnippet); ok {
			t.Errorf("factory identity %q: no snippets are mounted by default", idn.ID)
		}
	}
}

// identityScopeLabel maps a permission scope to the label layer 1 uses.
func identityScopeLabel(role p.IdentityRole) string {
	switch role {
	case p.IdentityRoleLead:
		return "协调权"
	case p.IdentityRoleWorker:
		return "成果产出权"
	case p.IdentityRoleReviewer:
		return "正式评审权"
	}
	return ""
}

func TestIdentityPreviewOverlayModelAndToolsResolution(t *testing.T) {
	idn := p.TeamIdentity{ID: "worker", Name: "Worker", Role: p.IdentityRoleWorker, Prompt: "x",
		Model: &p.IdentityModel{CLI: p.IdentityCLIPi, Model: "global-model"}, Tools: []string{"read", "write"}}
	// nil overlay: the identity's own declarations pass through.
	resp, err := assembleIdentityPreview(idn, nil, false, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Model == nil || resp.Model.Model != "global-model" || len(resp.Tools) != 2 {
		t.Fatalf("nil overlay: model/tools = %v/%v", resp.Model, resp.Tools)
	}
	// nil overlay fields inherit the identity's; set fields replace wholesale.
	overlay := &p.IdentityOverlay{Mode: p.IdentityOverlayAppend, PromptAppend: "extra"}
	resp, err = assembleIdentityPreview(idn, overlay, false, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Model == nil || resp.Model.Model != "global-model" || !ipEqual(resp.Tools, []string{"read", "write"}) {
		t.Fatalf("nil overlay fields must inherit: model=%v tools=%v", resp.Model, resp.Tools)
	}
	overlay.Model = &p.IdentityModel{CLI: p.IdentityCLICodex, Model: "project-model"}
	overlay.Tools = []string{"read"}
	resp, err = assembleIdentityPreview(idn, overlay, false, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Model == nil || resp.Model.CLI != p.IdentityCLICodex || resp.Model.Model != "project-model" {
		t.Fatalf("non-nil overlay model must replace: %v", resp.Model)
	}
	if !ipEqual(resp.Tools, []string{"read"}) {
		t.Fatalf("non-nil overlay tools must narrow: %v", resp.Tools)
	}
	// An explicit empty overlay tool list stays a deliberate narrowing.
	overlay.Tools = []string{}
	resp, err = assembleIdentityPreview(idn, overlay, false, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Tools == nil || len(resp.Tools) != 0 {
		t.Fatalf("explicit empty overlay tools must stay empty non-nil: %#v", resp.Tools)
	}
}

func TestIdentityScopeLabelCoversEveryRole(t *testing.T) {
	for _, role := range []p.IdentityRole{p.IdentityRoleLead, p.IdentityRoleWorker, p.IdentityRoleReviewer} {
		label := identityScopeLabel(role)
		if label == "" || !strings.Contains(identityPermissionBase(role), label) {
			t.Errorf("role %q: base must carry its scope label %q", role, label)
		}
	}
	if identityScopeLabel("other") != "" {
		t.Error("unknown role has no scope label")
	}
}

func TestIdentityPreviewCloneOverrideIgnoresGlobalSnippetsAndDescription(t *testing.T) {
	// The clone-independent layer 2 is exactly the overlay's own text and
	// snippet list: no global description, prompt, or snippet survives.
	idn := p.TeamIdentity{
		ID: "reviewer", Name: "Reviewer", Description: "global reviewer description", Role: p.IdentityRoleReviewer,
		Prompt: "global reviewer prompt", SnippetIDs: []string{"go-test-discipline"},
	}
	overlay := &p.IdentityOverlay{Mode: p.IdentityOverlayOverride, Prompt: "project reviewer prompt", SnippetIDs: []string{"web-browser-qa", "web-browser-qa"}}
	resp, err := assembleIdentityPreview(idn, overlay, false, "", ipSnippets())
	if err != nil {
		t.Fatal(err)
	}
	ipAssertOrder(t, resp)
	for _, seg := range resp.Segments {
		if seg.Kind == p.PreviewSegmentGlobal {
			t.Fatalf("override must not emit a global segment: %v", ipKinds(resp))
		}
		if seg.Kind == p.PreviewSegmentSnippet && seg.Source != "web-browser-qa" {
			t.Errorf("override must only mount its own snippet list, got %q", seg.Source)
		}
	}
	if got := ipSnippetSources(resp); !ipEqual(got, []string{"web-browser-qa"}) {
		t.Errorf("override snippet sources = %v, want [web-browser-qa]", got)
	}
	ov, ok := ipFind(resp, p.PreviewSegmentProjectOverride)
	if !ok {
		t.Fatal("override must emit a project_override segment")
	}
	if strings.Contains(ov.Body, "global reviewer") {
		t.Errorf("override project_override leaked global description/prompt: %q", ov.Body)
	}
}
