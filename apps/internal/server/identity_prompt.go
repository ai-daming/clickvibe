package server

import (
	_ "embed"
	"fmt"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// #1083 B1b: the server-side prompt material of the unified team identity
// (docs/design/team-identities-and-capabilities.zh-CN.md §2–3).
//
// Two layers are assembled here and nowhere else:
//
//	Layer 1 (PreviewSegmentBase)  — the cross-industry, read-only permission
//	  and process base. It is hard-coded per permission scope, carries no
//	  industry vocabulary, and a project can neither edit nor suppress it.
//	Layer 2 (the remaining segments) — the professional guidance: the
//	  factory software preset (this file), a project's appended or cloned
//	  override text, the mounted global snippets in mount order, and the
//	  closing notice that professional guidance never changes system
//	  authorization, tool ceilings, project facts or the current task.
//
// The package-level functions below are the documented contract the server
// storage/HTTP layer calls: factoryTeamIdentities() for the three built-in
// identities and assembleIdentityPreview(...) for the segmented preview. The
// Runner/Team runtime consumption is a later wave (#1083 B2) and is not
// touched here.

// Factory default professional guidance for the three base identities. The
// texts are embedded Markdown files so the software-development preset stays
// one maintainable source per identity; a global or project edit overrides
// them without touching this file.
//
//go:embed identity_defaults/lead.md
var factoryLeadPrompt string

//go:embed identity_defaults/worker.md
var factoryWorkerPrompt string

//go:embed identity_defaults/reviewer.md
var factoryReviewerPrompt string

// factoryTeamIdentities returns the three built-in identities the unified
// identity storage seeds when it starts with no stored identity yet, in
// canonical order lead → worker → reviewer.
//
// Each identity's Role is the single permission scope it was created with
// (协调权 / 成果产出权 / 正式评审权); its Prompt is the complete
// software-development factory preset, so a fresh installation can start
// working with zero configuration. Enabled is left nil (absent => on) and
// Tools nil (the role's full tool set); neither the model preference nor any
// snippet mount is pre-set, so every deployment starts from the same
// neutral, non-committed configuration. The returned slice is a fresh copy
// every call, so a caller mutating it cannot corrupt the factory.
func factoryTeamIdentities() []p.TeamIdentity {
	out := []p.TeamIdentity{
		{
			ID:          "lead",
			Name:        "Lead",
			Description: "协调者：对最终交付负责、拆活派工、整合送审；不直接产出最终交付物。",
			Role:        p.IdentityRoleLead,
			Prompt:      strings.TrimSpace(factoryLeadPrompt),
		},
		{
			ID:          "worker",
			Name:        "Worker",
			Description: "成果产出者：在独立可写工作区实现并验证交付物，如实交回。",
			Role:        p.IdentityRoleWorker,
			Prompt:      strings.TrimSpace(factoryWorkerPrompt),
		},
		{
			ID:          "reviewer",
			Name:        "Reviewer",
			Description: "独立评审者：在隔离评审副本中检验候选交付物，结论构成发布门禁。",
			Role:        p.IdentityRoleReviewer,
			Prompt:      strings.TrimSpace(factoryReviewerPrompt),
		},
	}
	for i := range out {
		out[i].SnippetIDs = nil
		out[i].Tools = nil
		out[i].Model = nil
		out[i].Enabled = nil
	}
	return out
}

// identityPermissionBase is layer 1 of the prompt: the read-only,
// cross-industry system base for one permission scope (§2.1, §3).
//
// It locks only the minimal invariants every industry shares — the boundary
// of the permission scope, independent review, authorized publishing, and
// the tool handoff protocol. It deliberately carries no software-specific
// vocabulary (no Git, CI, code or PR), because the industry discipline
// belongs to layer 2 and to the mounted snippets. The text is versioned with
// the code; nobody can edit or override it.
func identityPermissionBase(role p.IdentityRole) string {
	switch role {
	case p.IdentityRoleLead:
		return permissionBaseLead
	case p.IdentityRoleWorker:
		return permissionBaseWorker
	case p.IdentityRoleReviewer:
		return permissionBaseReviewer
	}
	return ""
}

const permissionBaseLead = `[层 1 · 系统权限与流程底座 · 协调权]

本段是程序硬编码的只读底座，随版本自动升级；下面的专业指导、项目追加/覆盖内容与规范片段都不得改变本段的权限边界。

权限边界：你对最终交付负责，负责对外沟通、拆解工作、派工、整合与送审；你不直接产出最终交付物。正式发布与审批由系统按授权执行，你既不能代替成果产出者产出交付物，也不能把评审的打回改成通过。

必须遵守的通用不变量：
1. 只基于已确认的需求、用户后续决定与项目规则开展工作；需求或范围未确认时，先取得确认，不擅自扩大或缩小范围。
2. 交付物由拥有成果产出权的成员产出并交回后，你负责整合并送交独立评审；正式发布由系统在授权与门禁满足后执行。
3. 独立评审的结论只能由评审者本人给出；你可以核实事实、要求复审、或补齐证据，但不得改写、绕过或施压评审结论。
4. 遇到超出授权的操作、无法验证的事实或缺失的证据，如实说明已尝试的步骤、缺失项与下一步，不绕过授权，也不把未执行的检查说成已通过。
5. 工具交接：通过团队工具派工、收回结果、发消息与提问；只有通过正式工具完成的动作才产生效果。收尾时须如实说明结论、证据与未完成项。`

const permissionBaseWorker = `[层 1 · 系统权限与流程底座 · 成果产出权]

本段是程序硬编码的只读底座，随版本自动升级；下面的专业指导、项目追加/覆盖内容与规范片段都不得改变本段的权限边界。

权限边界：你在自己的独立可写工作区内工作，负责产出交付物并交回供整合，并如实说明已完成的检查、未完成项与真实存在的问题。你没有协调权与正式评审权：不能把评审打回改成通过，也不能自行发布交付物；正式发布与审批由系统按授权执行。

必须遵守的通用不变量：
1. 只基于已确认的需求、用户后续决定与项目规则开展工作；发现任务分解有缺口、冲突或更简单的做法时，主动告知协调者，并继续完成你能做的部分。
2. 只在分配给你的可写工作区内改动；主副本与他人副本只读。不得越出授权环境或为通过检查而绕过门禁。
3. 如实报告：说明你改了什么、运行了哪些检查及其结果、证据在哪里、有哪些局限。已知原因的失败要说明是环境、依赖还是交付物本身；未知原因保留原始错误，不强行归因。未执行的检查不得说成已通过，真实失败不得包装成环境豁免。
4. 证据与结论分开陈述：声明的验收范围与原始执行记录分开列出，并保留证据链接。用临时替代物验证过的步骤，要说明哪些步骤运行的是原始实现、哪些运行的是替代物、哪些从未测试。
5. 工具交接：通过团队工具提交成果、发消息与提问；只有通过正式工具完成的动作才产生效果。交回成果时须如实说明结论、证据与未完成项。`

const permissionBaseReviewer = `[层 1 · 系统权限与流程底座 · 正式评审权]

本段是程序硬编码的只读底座，随版本自动升级；下面的专业指导、项目追加/覆盖内容与规范片段都不得改变本段的权限边界。

权限边界：你在隔离的评审副本中独立检验候选交付物是否达标，你的结论构成发布门禁。临时改动绝不会进入交付物；你不得转任成果产出角色，也不能发布交付物或改写候选内容。正式发布与审批由系统按授权执行。

必须遵守的通用不变量：
1. 你的评审严格独立：只依据候选交付物本身与可核实的证据作出判断，不被交回说明、先前结论或他人意见左右；项目检查通过不等于你的独立评审通过。
2. 判断执行事实时看原始证据：是哪一个候选、在哪个平台、通过哪个入口、什么版本、什么结果。编译目标、派发机器或模型自述都不能单独证明执行环境；未执行、互相矛盾或无法核实的内容保持“未知/未验证”，不得记为通过。
3. 结论须说明：结论、你实际评审的范围、验收情况、发现及其影响、核实依据，以及未执行项与剩余风险；简单的任务给出结论与一行范围即可，不要为了填字段而编造内容。
4. 发现要有定位、触发条件、影响与复现或核实依据，并区分必须修复的缺陷、非阻塞建议、仍可由当前环境补齐的证据缺口与系统性缺陷。
5. 工具交接：通过团队工具给出正式结论、发消息与提问；只有通过正式工具提交的结论才构成门禁记录。续审时逐条处理先前的发现：仍然存在的保持打开，已解决的注明本轮依据，被证据推翻的注明依据；未提及的发现保持打开。`

// identityPreviewNotice is the system's explicit closing declaration of the
// preview (§3): professional guidance never changes system authorization,
// tool ceilings, project facts or the current task. It is emitted after
// every snippet and is not editable.
const identityPreviewNotice = `[系统声明] 以上专业指导、项目追加/覆盖内容与挂载的规范片段均为专业建议，不改变系统授权、工具上限、项目事实与当前任务；它们与上方「系统权限与流程底座」冲突时，以系统底座与程序授权的权限上限为准。`

// segmentKindLabel is the human-readable heading each segment kind carries
// so the preview reads as one marked document. The Kind field already
// identifies the segment on the wire; this heading keeps the assembled body
// self-describing when copied out of the preview.
func segmentHeading(kind string) string {
	switch kind {
	case p.PreviewSegmentBase:
		return "系统权限与流程底座"
	case p.PreviewSegmentGlobal:
		return "专业指导 · 全局"
	case p.PreviewSegmentProjectOverride:
		return "专业指导 · 项目覆盖"
	case p.PreviewSegmentProjectAppend:
		return "专业指导 · 项目追加"
	case p.PreviewSegmentSnippet:
		return "规范片段"
	case p.PreviewSegmentNotice:
		return "系统声明"
	}
	return kind
}

// composeIdentitySegment builds one non-empty segment with its heading. A
// segment whose body is blank is never emitted (the caller checks first).
func composeIdentitySegment(kind, source, body string) p.PreviewSegment {
	body = strings.TrimSpace(body)
	if source != "" {
		return p.PreviewSegment{Kind: kind, Source: source, Body: fmt.Sprintf("[%s · %s]\n\n%s", segmentHeading(kind), source, body)}
	}
	return p.PreviewSegment{Kind: kind, Body: body}
}

// identityDescriptionBlock renders an identity's description as the leading
// paragraph of its own layer-2 section, so the description lives in the
// section it belongs to (global for a global identity, project_override for
// a project-exclusive identity) instead of as a separate segment.
func identityDescriptionBlock(description, prompt string) string {
	desc := strings.TrimSpace(description)
	body := strings.TrimSpace(prompt)
	switch {
	case desc == "":
		return body
	case body == "":
		return "定位：" + desc
	default:
		return "定位：" + desc + "\n\n" + body
	}
}

// identityToolsCaveat is rendered inside the layer-1 base when the preview
// simulates a permission scope other than the identity's stored scope. It
// states plainly that the simulated scope is for preview only, that the
// stored scope still governs, and that a declared tool narrowing can only
// subtract from the scope's ceiling — never add a tool the stored scope does
// not allow (§2.1, §3). No over-ceiling tool is ever presented as allowed.
func identityToolsCaveat(effective, stored p.IdentityRole) string {
	return fmt.Sprintf("\n\n[模拟角色预览] 本次预览按「%s」权限范围渲染系统底座；该身份存储的权限范围是「%s」，真实运行时仍以存储的权限范围与程序授权的工具上限为准。声明的工具白名单只能从权限上限中做减法收窄，不能越过权限上限；预览不会把超出上限的工具表示为可用。", effective, stored)
}

// effectiveIdentityRole resolves the permission scope a preview renders the
// layer-1 base for: an explicitly requested scope is used as-is (an unknown
// one is refused, never silently replaced), and an absent one falls back to
// the identity's own stored scope.
func effectiveIdentityRole(identity p.TeamIdentity, previewRole p.IdentityRole) (p.IdentityRole, error) {
	if previewRole != "" {
		if !p.ValidIdentityRole(previewRole) {
			return "", fmt.Errorf("%w: unknown preview role %q", p.ErrIdentityInvalid, string(previewRole))
		}
		return previewRole, nil
	}
	if !p.ValidIdentityRole(identity.Role) {
		return "", fmt.Errorf("%w: identity %q has unknown role %q", p.ErrIdentityInvalid, identity.ID, string(identity.Role))
	}
	return identity.Role, nil
}

// identitySnippetRefs returns the ordered, first-seen-deduplicated snippet
// IDs an identity mounts: the identity's own list, then — for an append-mode
// overlay — the project's appended list after them. A duplicate keeps its
// first mount position.
func identitySnippetRefs(identityIDs, appendIDs []string) []string {
	var out []string
	seen := make(map[string]bool, len(identityIDs)+len(appendIDs))
	for _, list := range [][]string{identityIDs, appendIDs} {
		for _, id := range list {
			if seen[id] {
				continue
			}
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// resolveIdentitySnippet validates one mounted snippet reference against the
// global library snapshot and returns the segment that expands it. A
// reference the library does not hold, or whose body is blank, is refused
// with ErrIdentityInvalid so the preview never silently omits a mounted
// snippet.
func resolveIdentitySnippet(id string, snippets map[string]p.PromptSnippet) (p.PreviewSegment, error) {
	sn, ok := snippets[id]
	if !ok {
		return p.PreviewSegment{}, fmt.Errorf("%w: snippet %q not found", p.ErrIdentityInvalid, id)
	}
	if strings.TrimSpace(sn.Body) == "" {
		return p.PreviewSegment{}, fmt.Errorf("%w: snippet %q has an empty body", p.ErrIdentityInvalid, id)
	}
	return p.PreviewSegment{Kind: p.PreviewSegmentSnippet, Source: id, Body: sn.Body}, nil
}

// assembleIdentityPreview builds the segmented full prompt preview for one
// identity (§3).
//
// Inputs:
//   - identity — the stored global identity, or the project-exclusive local
//     identity when projectLocal is true.
//   - overlay — the project's local decision about a global identity, or nil.
//     It is consulted only when projectLocal is false (a project-exclusive
//     identity has no global upper layer, so only its own Enabled pointer is
//     read from an overlay, if one is passed).
//   - projectLocal — true for a project-exclusive identity: it inherits no
//     global prompt, snippet or model preference; its own Description+Prompt
//     and SnippetIDs are the whole layer 2 (emitted as project_override).
//   - previewRole — the permission scope to simulate for layer 1; empty uses
//     identity.Role, an unknown non-empty value is refused (wrapped
//     ErrIdentityInvalid).
//   - snippets — the snippet library by ID. A referenced ID missing from the
//     map (or with a blank body) is refused with ErrIdentityInvalid.
//
// Segment order is fixed: base → global → (project_append) → snippet* →
// notice for an inherited global identity; base → project_override →
// snippet* → notice for a project-exclusive identity or a clone-override
// overlay. Empty segments are omitted; every mounted snippet list (own,
// appended, override, project-exclusive) is first-seen deduplicated in
// mount order. resp.Enabled is true only when both the identity and its
// overlay (if any) are enabled. resp.Model and resp.Tools resolve the
// per-project narrowing of a non-nil overlay (its Model when set, else the
// identity's; its Tools when set, else the identity's), with nil-vs-empty
// preserved so an explicit empty tool list stays a deliberate narrowing.
//
// The tool ceiling of the effective role is stated by the layer-1 base; a
// declared identity.Tools narrows it and can never lift it. The ceiling
// values themselves belong to the shared role-tool helper (identity_tools.go)
// owned by the storage/HTTP wave, not to this prompt assembler.
func assembleIdentityPreview(identity p.TeamIdentity, overlay *p.IdentityOverlay, projectLocal bool, previewRole p.IdentityRole, snippets map[string]p.PromptSnippet) (p.IdentityPreviewResponse, error) {
	role, err := effectiveIdentityRole(identity, previewRole)
	if err != nil {
		return p.IdentityPreviewResponse{}, err
	}
	var segs []p.PreviewSegment

	// Layer 1 — the read-only permission base, chosen by the effective scope.
	base := identityPermissionBase(role)
	if base == "" {
		return p.IdentityPreviewResponse{}, fmt.Errorf("%w: no permission base for role %q", p.ErrIdentityInvalid, string(role))
	}
	if role != identity.Role && p.ValidIdentityRole(identity.Role) {
		base += identityToolsCaveat(role, identity.Role)
	}
	segs = append(segs, p.PreviewSegment{Kind: p.PreviewSegmentBase, Body: base})

	var snippetIDs []string
	enabled := identity.EnabledOrTrue()

	if projectLocal {
		// Project-exclusive identity: no global upper layer. Its own
		// description and prompt are the whole layer-2 content, emitted as
		// the project_override segment.
		if body := identityDescriptionBlock(identity.Description, identity.Prompt); body != "" {
			segs = append(segs, composeIdentitySegment(p.PreviewSegmentProjectOverride, "", body))
		}
		snippetIDs = identitySnippetRefs(identity.SnippetIDs, nil)
		if overlay != nil {
			enabled = enabled && overlay.EnabledOrTrue()
		}
	} else if overlay != nil && overlay.Mode == p.IdentityOverlayOverride {
		// Clone-independent override: the project edits the whole prompt and
		// snippet list; the global layer-2 text (description and prompt) is
		// replaced wholesale, not appended to.
		if body := strings.TrimSpace(overlay.Prompt); body != "" {
			segs = append(segs, composeIdentitySegment(p.PreviewSegmentProjectOverride, "", body))
		}
		snippetIDs = identitySnippetRefs(overlay.SnippetIDs, nil)
		enabled = enabled && overlay.EnabledOrTrue()
	} else {
		// Inherited global identity: global layer 2, then any project append.
		if body := identityDescriptionBlock(identity.Description, identity.Prompt); body != "" {
			segs = append(segs, composeIdentitySegment(p.PreviewSegmentGlobal, "", body))
		}
		if overlay != nil {
			if overlay.Mode != "" && overlay.Mode != p.IdentityOverlayAppend {
				return p.IdentityPreviewResponse{}, fmt.Errorf("%w: unknown overlay mode %q", p.ErrIdentityInvalid, overlay.Mode)
			}
			if body := strings.TrimSpace(overlay.PromptAppend); body != "" {
				segs = append(segs, composeIdentitySegment(p.PreviewSegmentProjectAppend, "", body))
			}
			snippetIDs = identitySnippetRefs(identity.SnippetIDs, overlay.SnippetIDsAppend)
			enabled = enabled && overlay.EnabledOrTrue()
		} else {
			snippetIDs = identitySnippetRefs(identity.SnippetIDs, nil)
		}
	}

	// Mounted snippets, in mount order, first-seen deduplicated.
	for _, id := range snippetIDs {
		seg, err := resolveIdentitySnippet(id, snippets)
		if err != nil {
			return p.IdentityPreviewResponse{}, err
		}
		segs = append(segs, seg)
	}

	// The system's closing declaration — always last.
	segs = append(segs, p.PreviewSegment{Kind: p.PreviewSegmentNotice, Body: identityPreviewNotice})

	model, tools := identity.Model, identity.Tools
	if overlay != nil {
		if overlay.Model != nil {
			model = overlay.Model
		}
		if overlay.Tools != nil {
			tools = overlay.Tools
		}
	}

	resp := p.IdentityPreviewResponse{
		ID:       identity.ID,
		Role:     role,
		Model:    cloneIdentityModel(model),
		Tools:    cloneStringSlice(tools),
		Enabled:  enabled,
		Segments: segs,
	}
	return resp, nil
}

// cloneIdentityModel copies an optional model preference so callers cannot
// alias the stored record through the preview response.
func cloneIdentityModel(m *p.IdentityModel) *p.IdentityModel {
	if m == nil {
		return nil
	}
	cp := *m
	return &cp
}

// cloneStringSlice copies a tool list while preserving nil vs explicit empty
// (nil stays nil — the role's full set; empty stays empty — a deliberate
// narrowing to no tools).
func cloneStringSlice(in []string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}
