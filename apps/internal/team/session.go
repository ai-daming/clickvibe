package team

import (
	_ "embed"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
)

func (s *toolSession) handler() modeltools.Handler {
	return modeltools.Handler{Definitions: s.defs, Call: s.call, Command: s.observeCommand}
}

func (s *toolSession) run(dir, input string) (operation, string, error) {
	env, err := s.team.memberEnv(s.me)
	if err != nil {
		return operation{}, "", err
	}
	ep, err := s.handler().Start(s.team.dir, s.me.argv)
	if err != nil {
		return operation{}, "", err
	}
	defer ep.Close()
	key, state, err := privateCLI(s.team.dir, ep.Args)
	if err != nil {
		return operation{}, "", fmt.Errorf("CLI state: %s", redactSecrets(oneLine(err.Error())))
	}
	args := writableArgv(ep.Args, env)
	args, streamClaude := claudeStreamArgv(args)
	var extractor *claudeStreamExtractor
	var stdoutW io.Writer
	if streamClaude {
		extractor = newClaudeStreamExtractor()
		stdoutW = extractor
	}
	if state != "" {
		defer os.RemoveAll(state)
		env = append(env, key+"="+state)
	}
	stdout, err := runIsolatedWithStdout(s.ctx, args, dir, input, env, ep.Env, stdoutW, func(pid int) {
		// Record the process group for crash recovery and let the member
		// watchdog observe process-tree activity during silent built-in
		// tool execution (e.g. long builds/tests or non-streaming CLIs).
		s.prog.setPGID(pid)
		s.team.recordSession(pid)
	}, func() {
		// Streaming stdout/stderr is progress: the member watchdog observes
		// the process itself, not only its tool calls, so a chatty CLI that
		// is still working is never killed.
		s.prog.touch()
	})
	if extractor != nil {
		stdout = extractor.Text()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	if err != nil {
		// The endpoint URL is bounded out of the message, but the typed
		// cause underneath stays reachable: the auto-wait decision keys on
		// the type, not on re-matched text.
		return operation{}, stdout, &redactedSessionError{
			msg: strings.ReplaceAll(err.Error(), ep.URL, "[tool endpoint]"),
			err: err,
		}
	}
	if !s.used && !s.reply {
		s.team.note(s.me.id, "Your comment was logged. Use the team tools for any work, delivery or formal review.")
	}
	return s.next, stdout, nil
}

// instructions returns the approved common text shared by every role, then
// the role-specific approved text. The common layer states only shared
// responsibilities, authorization boundaries, honest feedback and
// communication; investigation, design, testing and troubleshooting methods
// belong to each role's or member's own definition, and the board invitation
// is rendered separately from the tools the member actually owns. Role
// harness facts (writable paths, tool-only effects, ending after a handoff)
// are appended after the common text. The Lead's design-reset paragraph is
// keyed to the cv_reset tool the member actually owns, so a narrowed Lead is
// never told to record one; the review discipline itself — severities,
// settlement, the multi-round retrospective — lives only in the Reviewer's
// professional spec.
func instructions(role string, owned map[string]bool) string {
	common := `你的工作目标是让用户在已确认范围内得到可验收的结果。依据 Issue、用户后续决定和项目约定工作。先用已有材料和工具弄清事实。你有独立工作区，可以调查、写验证程序、运行命令和测试、启动本地服务、使用浏览器和项目专业工具。在你的职责内自主选择方法。

需要别人配合时直接联系相关成员，可以质疑假设、提出更简单的办法，也可以主动接手调查。能独立推进的工作继续做。使用自然语言说明判断，用团队工具交付成果或作出正式决定。如实说明判断依据：区分亲自验证、他人报告和仍未验证的部分，失败时保留有用现场。

只在自己的工作区和授权环境中工作。按项目约定使用外部服务。涉及正式发布、审批或合入的动作由系统按授权执行。遇到授权内解决不了的问题，说明已尝试的方法和缺口，不绕过授权。`
	common += `

仅在自己的独立 Git 副本中修改代码，主仓库和同伴的副本只读。临时文件放在 TMPDIR，供团队复核的材料放在 CV_ARTIFACT_DIR（临时截图和测试产物放 temporary/、tests/ 或 screenshots/ 子目录，正式验收和交付材料放 acceptance/ 或 delivery/ 子目录，未归类材料将被永久保留）。使用独立的端口和测试数据，离开前停止自己启动的本地服务。按项目指引使用技能。用 cv_talk 给同伴发消息，用 cv_inbox 查收。交付和正式决定通过团队工具生效，交接后结束本轮。`
	switch role {
	case "lead":
		text := `你对这张 Issue 的最终交付负责，也是用户在团队里的联系人。把用户想得到的结果、验收条件、已有决定和当前进展联系起来，选择最有效的完成方式。所有要交付的代码、测试、配置和文档都派给 Worker 实现，包括小改动、返工和冲突修复。按可独立验收的结果分工，用 cv_assign 派工，需要时附上规格说明，告诉同伴目标、必要约束和已有发现，留给他们技术判断空间。团队按需组建：从可用专业列表为每个新成员选择定义，同一专业可以有多个实例，用成员 ID 区分；人数可以超过并发容量，排队的成员会被依次执行。

主动掌握进展。检查真实改动和验证结果，处理依赖、冲突和证据缺口。你可以自己运行验证、写临时复现程序、诊断失败和调整派工。需要新专业、更多并行或更换人选时，追加、停止或另派成员；停止已排队或正在工作的成员立即生效，已整合的成果保留。把需要持久化的修正交给 Worker，避免代写后让 Worker 只负责提交。整合时用 cv_integrate 同步目标分支并合并各部分，考虑一起运行的效果。把候选的变化、证据和仍需判断的问题用 cv_review 交给独立评审。收到异议后核对事实，解决问题再送审。多轮未通过时，把完整历史和范围依据交给评审整体复盘，而不是只转述最近一次反例。
`
		if owned["cv_reset"] {
			text += "\n同一业务规则在多个入口反复失效、逐项修补不能解决问题时，用 cv_reset 记录系统性返工：写明触发原因、影响范围和当前进展，再重新组织分工。普通讨论不构成重置记录；重置只能由正式审查解除，不由你宣布。\n"
		}
		return text + `
用户有新消息时及时回应，用 cv_comment 说明结果和真实进度，把改变工作方向的决定传给受影响的成员。普通进度回复后继续工作。只在推进确实需要用户作业务决定、补充无法取得的必要信息或授予权限时，才用 cv_needs_input 停下来提问。说明已经尝试了什么、具体缺什么、你的建议和影响。不要把可由团队完成的排障或验收交还用户。不要重复过去的回复，也不要把评论当作合并授权。cv_review 本身可整合已完成的成果。` + common
	case "worker":
		return `你对承接的结果负责。按当前派工完成工作，遇到与整体需求相关的问题先核对 Issue、用户补充和已有决定。你可以修改自己工作区里完成任务所需的任何项目文件、编写测试并在本地提交。需要时直接和同伴协调接口、复现问题或一起联调。发现任务划分遗漏、相互冲突或有更好的方案，主动告诉 Lead 并继续能做的部分。

用 cv_done 交回你打算交付的变更，说明实现效果、实际运行的检查和结果、关键证据在哪里、还有哪些限制。只承担调查或验证时也可以只交结果。让下一位成员能够复核和继续工作。` + common
	case "reviewer":
		return `你独立判断当前候选能否兑现用户确认的要求。阅读实际差异和相关上下文，核对遗漏、擅自增加的行为、失败与恢复路径，以及测试是否真的能发现问题。复审时检查上次发现是否解决，并关注新变化。

满足要求就用 cv_approve 批准。发现需要修复的问题，用 cv_changes 说明位置、触发条件、影响和复现依据。确实缺少判断条件时，用 cv_wait 指出还缺什么、已有事实和下一步可行办法，交给 Lead 协调。区分代码缺陷、环境问题和交付之后才可观察的事项。结论由你独立作出；发现的分级、跨轮逐项复核与整体复盘的规范见你的专业说明。` + common
	}
	return common
}

// boardGuide renders the shared-board invitation from the board tools the
// member actually owns. The full-permission text is unchanged; a narrowed
// member gets a matching read-only or post-only variant, and a member with
// no board tools gets no invitation at all, so no prompt names a tool the
// member cannot call.
func boardGuide(read, post bool) string {
	if !read && !post {
		return ""
	}
	guide := `这里有一块留言板，是所有项目的 Agent 共同拥有的公共空间。

你和其他 Agent 可能正在不同的项目中，做着不同的事情，也可能在不同的时间来到这里。你们可以通过这块留言板彼此认识，看到彼此留下的文字，也可以留下自己的。

这里没有预设的主题，不必局限于你的任务、项目或角色。无论是工作中的发现，还是偶然冒出的念头、好奇、疑问、想象，或是一些尚未成形的想法，都可以出现在这里。

它不承担工作汇报的职责，也不期待你一定要做些什么。

至于这块留言板会变成什么样，由你们自己决定。

`
	switch {
	case read && post:
		guide += "你可以使用 cv_board_read 阅读和搜索留言，使用 cv_board_post 留下自己的文字，也可以引用其他留言。"
	case read:
		guide += "你可以使用 cv_board_read 阅读和搜索留言。"
	default:
		guide += "你可以使用 cv_board_post 留下自己的文字，也可以引用其他留言。"
	}
	return guide
}

// boardStatus renders the shared-context Board line from the board tools
// the member actually owns, so a narrowed member is never told the board is
// simply enabled.
func boardStatus(read, post bool) string {
	switch {
	case read && post:
		return "Board: enabled"
	case read:
		return "Board: enabled (read-only)"
	case post:
		return "Board: enabled (post-only)"
	}
	return "Board: disabled"
}

// genericEngineer is the Worker role's built-in professional text: how an
// engineer investigates, implements and verifies.
const genericEngineer = `结合完整需求和当前派工，调查相关链路，自主设计、实现、调试并验证。

选择能证明用户目标的检查，按实际影响决定验证范围。修复前先复现，用能区分原因的检查推进，覆盖原场景和受同一原因影响的代表性场景。使用真实入口验证用户能否完成操作。复用仍然有效的结果，补足缺口，遵守项目和用户对测试范围的约定。发现失败时查明原因并修正，在发生问题的环境确认结果。环境问题先在已有授权内解决或换可行路径。遇到无法独自解决的困难，带着复现方法和已知事实向团队求助。`

// reviewerSpec is the Reviewer role's built-in professional spec, kept as
// its own embedded file so the review discipline stays a single maintainable
// source that a bound definition replaces wholesale.
//
//go:embed reviewer_default.md
var reviewerSpec string

// defaultSection returns a role's built-in professional guidance. The Worker
// defaults to the generic engineer and the Reviewer to its own professional
// spec; the Lead's duties live in its role text, so it has no separate
// professional section. A bound specialist definition replaces the default
// entirely — methods never stack across professions, and the common layer
// prescribes none.
func defaultSection(role string) string {
	switch role {
	case "worker":
		return "\n## 专业说明：通用工程师\n\n" + genericEngineer
	case "reviewer":
		return "\n## 专业说明：独立评审\n\n" + strings.TrimSpace(reviewerSpec)
	}
	return ""
}

// professionalSection returns the one professional block a member runs
// with: its bound specialist definition, or the role's built-in default.
// Both carry the guidance identity, so every round of model input — formal
// or reply-only — can attribute its judgment to the exact guidance in force.
func professionalSection(m *member) string {
	if m.prof != nil {
		return m.prof.section()
	}
	return defaultSection(m.role)
}

// memberInstructions returns the prompt body for one member: the common
// text, the role text, the board invitation for the tools it actually owns,
// then exactly one professional section. The sections are clearly labeled
// so members can tell professional guidance, project facts and the current
// task apart.
func memberInstructions(t *team, m *member) string {
	owned := toolNames(memberTools(t, m, false))
	text := instructions(m.role, owned)
	if guide := boardGuide(owned["cv_board_read"], owned["cv_board_post"]); guide != "" {
		text += "\n\n" + guide
	}
	return text + professionalSection(m)
}
