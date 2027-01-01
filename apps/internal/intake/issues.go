package intake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// issueIssueBodyClip bounds one cv_issues detail reply so a huge issue body
// cannot blow the tool-result budget of the round.
const issueDetailBodyClip = 16000

// issueAccess carries this round's on-demand issue reading, hung on
// chatActions. The callbacks are fixed to the project chosen by the
// authenticated channel: no tool accepts a project from the model, and
// issue facts reach the model only through these callbacks. Discussion
// rounds no longer preload the open-issue list; querying, deduplication
// and drafting fetch issues here instead.
type issueAccess struct {
	mu sync.Mutex
	// ctx is the round context captured at construction; tool callbacks run
	// inside model tool calls and reuse it so a round timeout still bounds
	// every issue read.
	ctx context.Context
	// project is the round's fixed project, used only to render the prepare
	// prompt content; no tool accepts a project from the model.
	project string
	// listItems returns the current open-issue items of the round's fixed
	// project. The callback carries the round context; failures surface to
	// the model as a retriable tool error without ending the round.
	openSource func(context.Context) (protocol.Source, error)
	listItems  func(ctx context.Context) ([]protocol.Item, error)
	// readItem returns one issue of the fixed project by ID plus the
	// optional read-only delivery/runtime evidence sidecar (#952). Unknown,
	// closed or cross-project IDs follow the same project-isolation rules
	// as validateDuplicates.
	readItem func(ctx context.Context, id string) (protocol.Item, *intakeapi.IssueEvidence, error)
	// prepareTried records that cv_prepare_issue was attempted this round,
	// even when it failed before a snapshot was stored. Tool state, not
	// reply content, decides whether the no-submission guard applies.
	prepareTried bool
	// prepared is the snapshot cv_prepare_issue produced this round.
	// cv_draft and cv_create_issue that draft or create an issue require a
	// prepared snapshot matching the current open set; a nil snapshot
	// blocks submission.
	prepared *preparedSnapshot
	// associated lists the issue IDs the Connector bound to this round's
	// conversation (#952). The Connector is the single source of the
	// association; the model can neither add nor widen it. Associated
	// issues are rendered in the round's context and stay readable through
	// cv_issues by ID, including closed and merged ones that the open list
	// never shows.
	associated []string
	// deliverySnapshots carries this round's settled-group delivery
	// snapshots (#958), already filtered to the authorized association set
	// by the caller. They back cv_issue_version's read-back of an earlier
	// delivered version after the history window was trimmed. Nil on
	// rounds without snapshots: every rendering keeps its exact old shape.
	deliverySnapshots []dialog.SettledDelivery
	// versionScope lists the issue IDs cv_issue_version may read this
	// round: the round's own association set, intersected with the topic's
	// disclosed SharedIssues on a shared round — the same authorized set
	// that filtered deliverySnapshots. An id outside it, notably an
	// undisclosed association of a shared session, is denied before any
	// read: the model cannot widen the scope by naming an id.
	versionScope []string
}

// preparedSnapshot is the full contract plus the duplicate-check snapshot
// cv_prepare_issue returns: the items captured at preparation time and the
// issue digest of that same set. Draft submission and creation compare the
// digest against the live list so a changed open set invalidates the
// model's earlier comparison.
type preparedSnapshot struct {
	Items  []protocol.Item
	Digest string
}

// newIssueAccess binds on-demand issue reading to one round's authenticated
// project. Both callbacks fail independently: a list failure never ends the
// round, it surfaces to the model as a retriable tool error.
func newIssueAccess(ctx context.Context, project string, desk *intakeapi.Client, associated []string) *issueAccess {
	return &issueAccess{
		ctx:        ctx,
		project:    project,
		openSource: func(ctx context.Context) (protocol.Source, error) { return desk.IntakeSource(ctx, project) },
		listItems:  func(_ context.Context) ([]protocol.Item, error) { return desk.Items(ctx, project) },
		readItem: func(_ context.Context, id string) (protocol.Item, *intakeapi.IssueEvidence, error) {
			return desk.ItemWithEvidence(ctx, project, id)
		},
		associated: associated,
	}
}

// prepareAttempted reports whether cv_prepare_issue was attempted this
// round, including attempts that failed before a snapshot was stored: a
// failed preparation followed by a success text is the same bypass shape.
func (a *issueAccess) prepareAttempted() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.prepareTried
}

// snapshot returns the round's prepared snapshot, or nil when the model has
// not called cv_prepare_issue yet.
func (a *issueAccess) snapshot() *preparedSnapshot {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.prepared
}

// prepare fetches the open-issue list, records the digest snapshot the draft
// and create paths check against, and returns the rendered full contract
// content for the model.
func (a *issueAccess) prepare() (string, error) {
	a.mu.Lock()
	a.prepared = nil
	a.mu.Unlock()
	items, err := a.listItems(a.ctx)
	if err != nil {
		return "", err
	}
	contract := draftingGuide + "\n" + fallbackTemplate
	if a.openSource != nil {
		src, err := a.openSource(a.ctx)
		if err != nil {
			return "", fmt.Errorf("读取项目建单快照: %w", err)
		}
		contract, err = projectDrafting(a.ctx, src)
		if err != nil {
			return "", err
		}
	}
	a.mu.Lock()
	a.prepared = &preparedSnapshot{Items: items, Digest: issueDigest(items)}
	a.mu.Unlock()
	return buildPreparePrompt(a.project, items, nil, "", nil, contract), nil
}

// associatedContext renders the round's associated-issue context section
// for the given IDs (the round's own associated list, or the topic-
// disclosed subset on a shared round). It names only the IDs the caller
// supplied; it fetches nothing, so an unavailable callback never blocks
// the round from building — the model reads the issues on demand through
// cv_issues and reports any gap.
func (a *issueAccess) associatedContext(ids []string) string {
	if len(ids) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\n# Associated Issues\n\n")
	b.WriteString("本轮会话已关联以下工单（ID 由系统提供，模型不能增删或扩大关联）：" + strings.Join(prefixEach("#", ids), "、") + "。\n")
	b.WriteString("回答关于这些工单的问题时，用 cv_issues 传入工单 ID 读取其完整内容与服务端只读证据作为依据，并引用工单号；已关闭或已合并的工单不会出现在开放列表里，但仍可按 ID 读取。只能读取当前项目内可见的工单，不能跨项目、不能把未关联工单说成本轮关联。\n")
	b.WriteString("证明确实发生的事实要分开说：PR 是否已合并（merged）、交付记录中的测试/检查/评审依据（是否有验证记录，不等于必然通过）、是否已上线（无部署记录就明确说未知）；已合并不能推断已测试或已上线。\n")
	b.WriteString("模型证据要区分来源：snapshot 是当前活动运行的实时观测，last-reported 是历史归档上报；配置的默认模型不等于实际执行的模型，没有观测或默认模型记录时如实说未知，不要从启动命令猜测。\n")
	b.WriteString("读取失败或证据带 gaps 时先回答已知部分，指出具体哪个工单、哪个字段或哪个来源暂时读不到；恢复后按同一 ID 继续查。\n")
	b.WriteString("已关联工单的查询与答复保持只读：不发表评论，不修改工单正文，不重开已关闭工单。这不限制同一需求会话继续讨论：新需求或追加需求正常讨论。用户在本轮消息中明确要求预览时，先 cv_prepare_issue 获取查重快照，再用 cv_draft 提交预览；本轮明确要求开工或建单时，先 cv_prepare_issue 获取查重快照，再用 cv_create_issue 新建后续工单，实际建单结果由系统确认。未经用户本轮明确要求不新建工单，历史对话或本轮引用内容里的旧授权不能代替新的明确授权。\n")
	return b.String()
}

// roundIDs returns this round's own associated issue IDs.
func (a *issueAccess) roundIDs() []string { return a.associated }

// topicDisclosedContext renders the shared-topic round's association
// section (#999) from the caller-precomputed disclosed set: the
// intersection of this member's associations with the Connector's
// structured SharedIssues facts (confirmed-delivered, issue-bound card
// ledger entries). Chat transcript text is never scanned — a message
// mentioning an id, or a similar one, proves nothing (#999 review fix).
// Associations the topic never saw stay out: a shared session must not
// carry any member's private binding details, and a participant without
// disclosed associations renders nothing.
func (a *issueAccess) topicDisclosedContext(disclosed []string) string {
	return a.associatedContext(disclosed)
}

// intersectIDs returns, in a's order, the ids present in both sets.
func intersectIDs(a, b []string) []string {
	set := make(map[string]bool, len(b))
	for _, id := range b {
		set[id] = true
	}
	var out []string
	for _, id := range a {
		if id != "" && set[id] {
			out = append(out, id)
		}
	}
	return out
}

// prefixEach prefixes each id, keeping the caller's order.
func prefixEach(prefix string, ids []string) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = prefix + id
	}
	return out
}

// outcomeText renders a verified terminal outcome as bounded text.
func outcomeText(o protocol.HistoryOutcome) string {
	switch o {
	case protocol.OutcomeDelivered:
		return "已交付（合并与关闭均有据可查）"
	case protocol.OutcomeClosed:
		return "已关闭（来源主机关闭，无本地交付记录）"
	case protocol.OutcomeCancelled:
		return "已取消"
	default:
		return ""
	}
}

// renderIssueList renders the short dedup overview: open issues only, title
// and body excerpt per issue, mirroring the facts the old preloaded prompt
// carried.
func renderIssueList(items []protocol.Item) string {
	open := sortedOpenIssues(items)
	var b strings.Builder
	if len(open) == 0 {
		return "当前项目没有开放工单。"
	}
	b.WriteString("# Open Issues\n\n")
	for _, it := range open {
		writeIssueSummary(&b, it)
	}
	return b.String()
}

// writeIssueSummary writes one issue's short overview as quoted Markdown.
func writeIssueSummary(b *strings.Builder, it protocol.Item) {
	b.WriteString("### Issue " + it.Issue.ID + "\n")
	quote := func(s string) { b.WriteString("> " + strings.ReplaceAll(s, "\n", "\n> ") + "\n") }
	quote("Title: " + it.Issue.Title)
	if len(it.Issue.Labels) > 0 {
		quote("Labels: " + strings.Join(it.Issue.Labels, ", "))
	}
	quote(clipRunes(it.Issue.Body, 300))
	quote("Status: " + statusText(it.Status) + " " + it.Status + " " + clipRunes(it.Detail, 1200))
	if it.PR.Head != "" {
		quote("PR: " + it.PR.URL + " candidate " + it.PR.Head)
	}
	b.WriteString("\n")
}

// renderIssueDetail renders one issue's full contract for cv_issues with an
// ID: complete body, status, execution detail, delivery/runtime evidence and
// PR state, bounded by clipping. Missing evidence is stated as a gap, never
// filled by inference.
func renderIssueDetail(it protocol.Item, ev *intakeapi.IssueEvidence) string {
	var b strings.Builder
	quote := func(s string) { b.WriteString("> " + strings.ReplaceAll(s, "\n", "\n> ") + "\n") }
	b.WriteString("# Issue " + it.Issue.ID + "\n\n")
	quote("Title: " + it.Issue.Title)
	if it.Issue.URL != "" {
		quote("URL: " + it.Issue.URL)
	}
	if len(it.Issue.Labels) > 0 {
		quote("Labels: " + strings.Join(it.Issue.Labels, ", "))
	}
	b.WriteString("\n> Body:\n")
	quote(clipRunes(it.Issue.Body, issueDetailBodyClip))
	quote("Status: " + statusText(it.Status) + " " + it.Status)
	if it.Issue.Closed {
		quote("Issue closed: true")
	}
	if it.Issue.Cancelled {
		quote("Issue cancelled: true")
	}
	if o := outcomeText(it.Outcome); o != "" {
		quote("Outcome: " + string(it.Outcome) + " " + o)
	}
	if it.Detail != "" {
		quote("Detail: " + clipRunes(it.Detail, issueDetailBodyClip))
	}
	if len(it.Issue.Dependencies) > 0 {
		quote("Dependencies: " + strings.Join(it.Issue.Dependencies, ", "))
	}
	if len(it.BlockedBy) > 0 {
		quote("Blocked by: " + strings.Join(it.BlockedBy, ", "))
	}
	if len(it.WaitingFor) > 0 {
		quote("Waiting for: " + strings.Join(it.WaitingFor, ", "))
	}
	if it.QuestionID != "" {
		quote("Question ID: " + it.QuestionID)
	}
	if it.Result != nil {
		quote("Result: kind=" + string(it.Result.Kind) + " detail=" + clipRunes(it.Result.Detail, 1200))
		if it.Result.Question != "" {
			quote("Question: " + clipRunes(it.Result.Question, 1200))
		}
	}
	if it.Progress != nil {
		line := "Progress: stage=" + it.Progress.Stage + " pulse=" + it.Progress.Pulse
		if it.Progress.Terminal {
			line += " terminal=true"
		}
		if it.Progress.NeedsAction {
			line += " needs_action=true"
		}
		quote(clipRunes(line, 1200))
		for _, m := range it.Progress.Milestones {
			quote("Milestone " + m.At + " " + m.Actor + ": " + m.Summary)
		}
	}
	if it.Proposal != nil {
		quote("Pending proposal: title=" + it.Proposal.Title + " reason=" + it.Proposal.Reason + " (awaiting the original proposer; ordinary discussion cannot approve it)")
	}
	if it.Approval != nil {
		reason := it.Approval.Reason
		if it.Approval.ReapprovalReason != "" {
			reason = it.Approval.ReapprovalReason
		}
		if reason != "" {
			quote(clipRunes("Approval required: "+reason, 1200))
		}
		if it.Approval.CIStatus != "" {
			quote("Hosted CI status: " + clipRunes(it.Approval.CIStatus, 400))
		}
	}
	if it.RunSeconds > 0 {
		quote("Accumulated run seconds: " + strconv.Itoa(it.RunSeconds))
	}
	if it.PR.ID != "" || it.PR.URL != "" || it.PR.Head != "" || it.PR.Merged || it.PR.Closed {
		line := "PR: " + it.PR.URL + " candidate " + it.PR.Head
		if it.PR.Base != "" {
			line += " base " + it.PR.Base
		}
		if it.PR.Branch != "" {
			line += " branch " + it.PR.Branch
		}
		switch {
		case it.PR.Merged:
			line += " merged=true"
		case it.PR.Closed:
			line += " closed=true"
		default:
			line += " merged=false"
		}
		quote(clipRunes(line, 1200))
		switch {
		case it.PR.Merged && (it.Status == "closed" || it.Issue.Closed):
			quote("Completion: 已完成（PR 已合并且工单已关闭）。")
		case it.PR.Merged:
			quote("Completion/PR: PR 已合并（工单尚未关闭）。")
		case it.Status == "closed" || it.Issue.Closed:
			quote("Completion: 已关闭，但没有 PR 合并事实。")
		}
	}
	writeEvidenceSection(&b, ev)
	return b.String()
}

// writeEvidenceSection renders the optional Server delivery/runtime
// projection. Absent projection or gaps stay visible so the model can answer
// the known part and name the missing field.
func writeEvidenceSection(b *strings.Builder, ev *intakeapi.IssueEvidence) {
	b.WriteString("\n# Delivery and Runtime Evidence\n\n")
	if ev == nil {
		b.WriteString("> 服务端没有提供交付/运行证据投影；目前只能依据上面的工单字段回答。测试/检查依据、实际执行模型、配置默认模型与上线状态均按未知处理，不能从已合并或已关闭推断。\n")
		return
	}
	b.WriteString("> 以下为只读证据（项目作用域）；未列出或列入 Gaps 的字段按未知处理。\n")
	if ev.ConfiguredChecks > 0 {
		b.WriteString("> Configured checks: " + strconv.Itoa(ev.ConfiguredChecks) + "（仅配置数量，不代表已执行或通过）\n")
	} else {
		b.WriteString("> Configured checks: 0 或未配置检查命令（不等于无需测试，也不代表已执行）\n")
	}
	if ev.Delivery == nil {
		b.WriteString("> Delivery record: 未记录\n")
	} else {
		d := ev.Delivery
		state := "已记录"
		if d.Pending != "" {
			state = "已记录，仍有待完成步骤 pending=" + d.Pending
		}
		b.WriteString("> Delivery record: " + state + "\n")
		if d.Summary != "" {
			b.WriteString("> Delivery summary: " + clipRunes(d.Summary, 2000) + "\n")
		}
		if d.Evidence != "" {
			b.WriteString("> Delivery evidence: " + clipRunes(d.Evidence, 2000) + "\n")
		}
		if d.GatePassed {
			b.WriteString("> Hosted checks gate passed: true（该候选的托管检查门禁事实）\n")
		}
		if d.Manual {
			b.WriteString("> Manual approval required for this delivery: true\n")
		}
		if r := d.Review; r != nil {
			line := "> Delivery review: " + r.Decision
			if r.Round > 0 {
				line += " round=" + strconv.Itoa(r.Round)
			}
			if r.Reviewer != "" {
				line += " reviewer=" + r.Reviewer
			}
			if r.Kind != "" {
				line += " kind=" + r.Kind
			}
			if r.Scope != "" {
				line += " scope=" + clipRunes(r.Scope, 400)
			}
			b.WriteString(line + "\n")
			if r.Message != "" {
				b.WriteString("> Review message: " + clipRunes(r.Message, 2000) + "\n")
			}
			if r.Head != "" || r.Base != "" || r.Digest != "" {
				cand := "candidate=" + r.Head + " base=" + r.Base
				if r.Digest != "" {
					cand += " issue_digest=" + r.Digest
				}
				b.WriteString("> Reviewed version: " + clipRunes(cand, 600) + "\n")
			}
			if r.Acceptance != "" {
				b.WriteString("> Review acceptance: " + clipRunes(r.Acceptance, 2000) + "\n")
			}
			if r.Evidence != "" {
				b.WriteString("> Review verification evidence: " + clipRunes(r.Evidence, 2000) + "\n")
			}
			if r.Architecture != "" {
				b.WriteString("> Review architecture judgment: " + clipRunes(r.Architecture, 1200) + "\n")
			}
			for _, f := range r.Findings {
				line := f.Severity + " " + f.ID + " " + f.Title
				if f.Status != "" {
					line += " status=" + f.Status
				}
				if f.Detail != "" {
					line += " detail=" + clipRunes(f.Detail, 600)
				}
				if f.Basis != "" {
					line += " basis=" + clipRunes(f.Basis, 600)
				}
				b.WriteString("> Finding: " + clipRunes(line, 1600) + "\n")
			}
			if r.ChecksFingerprint != "" {
				b.WriteString("> Checks fingerprint: " + r.ChecksFingerprint + "（仅该轮检查清单的指纹，不是执行结果）\n")
			}
			switch {
			case !r.PendingEvidenceKnown:
				b.WriteString("> Mandatory evidence at review close: unknown（未记录）\n")
			case r.PendingEvidenceItems == 0:
				b.WriteString("> Mandatory evidence at review close: complete\n")
			default:
				b.WriteString("> Mandatory evidence at review close: pending items=" + strconv.Itoa(r.PendingEvidenceItems) + "\n")
			}
		} else {
			b.WriteString("> Delivery review: 未记录\n")
		}
	}
	if len(ev.Models) > 0 {
		b.WriteString("> Actual model observations:\n")
		for _, m := range ev.Models {
			line := "- " + m.Model
			if m.Provider != "" {
				line += " provider=" + m.Provider
			}
			line += " source=" + m.Source
			if m.Role != "" {
				line += " role=" + m.Role
			}
			if m.Agent != "" {
				line += " agent=" + m.Agent
			}
			if m.CLI != "" {
				line += " cli=" + m.CLI
			}
			if m.Session != "" {
				line += " session=" + m.Session
			}
			if m.Instance != "" {
				line += " instance=" + m.Instance
			}
			if m.OccurredAt != "" {
				line += " occurred_at=" + m.OccurredAt
			}
			b.WriteString("> " + clipRunes(line, 800) + "\n")
		}
	}
	if len(ev.Gaps) > 0 {
		b.WriteString("> Evidence gaps:\n")
		for _, g := range ev.Gaps {
			b.WriteString("> - " + g.Scope + ": " + clipRunes(g.Reason, 500) + "\n")
		}
	}
}

var issuesTool = modeltools.Definition{Name: "cv_issues", Description: "List the open issues of this project on demand: ID, title, status and a short body excerpt for deduplication. Pass an issue ID to read one issue's full contract instead; closed and merged issues stay readable by ID even though they are absent from the list.", Schema: json.RawMessage(`{"type":"object","properties":{"id":{"type":"string","description":"Read this one issue's full content instead of listing"}},"additionalProperties":false}`)}

var prepareIssueTool = modeltools.Definition{Name: "cv_prepare_issue", Description: "Load project templates, domain guidance plus the current open-issue deduplication snapshot. Use before attaching items to cv_ready, submitting a preview (cv_draft) or a build request (cv_create_issue); preparing alone creates nothing and does not allow a creation claim in the reply. Accepts no arguments (no project, sender or identity can be supplied).", Schema: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`)}

// tools wires cv_issues and cv_prepare_issue into the round's tool chain.
// Both calls read through the round's fixed-project callbacks; failures come
// back as retriable tool errors and the round continues.
func (a *issueAccess) tools(h modeltools.Handler) modeltools.Handler {
	h.Definitions = append(h.Definitions, issuesTool, prepareIssueTool, issueHistoryTool)
	next := h.Call
	h.Call = func(id, name string, args json.RawMessage) modeltools.Result {
		switch name {
		case "cv_issue_version":
			var q struct {
				ID      string `json:"id"`
				Version string `json:"version"`
			}
			dec := json.NewDecoder(strings.NewReader(string(args)))
			dec.DisallowUnknownFields()
			if dec.Decode(&q) != nil || strings.TrimSpace(q.ID) == "" {
				return modeltools.Reply("", errors.New("参数无效：需要工单 ID"))
			}
			text, err := a.issueVersion(a.ctx, strings.TrimSpace(q.ID), q.Version)
			if err != nil {
				return modeltools.Reply("", err)
			}
			return modeltools.Reply(text, nil)
		case "cv_issues":
			var q struct {
				ID string `json:"id"`
			}
			if len(strings.TrimSpace(string(args))) > 0 {
				dec := json.NewDecoder(strings.NewReader(string(args)))
				dec.DisallowUnknownFields()
				if dec.Decode(&q) != nil {
					return modeltools.Reply("", errors.New("参数无效"))
				}
			}
			if query := strings.TrimSpace(q.ID); query != "" {
				it, ev, err := a.readItem(a.ctx, query)
				if err != nil {
					return modeltools.Reply("", err)
				}
				return modeltools.Reply(renderIssueDetail(it, ev), nil)
			}
			items, err := a.listItems(a.ctx)
			if err != nil {
				return modeltools.Reply("", err)
			}
			return modeltools.Reply(renderIssueList(items), nil)
		case "cv_prepare_issue":
			if len(strings.TrimSpace(string(args))) > 0 {
				dec := json.NewDecoder(strings.NewReader(string(args)))
				dec.DisallowUnknownFields()
				if dec.Decode(&struct{}{}) != nil {
					return modeltools.Reply("", errors.New("参数无效"))
				}
			}
			a.mu.Lock()
			a.prepareTried = true
			a.mu.Unlock()
			content, err := a.prepare()
			if err != nil {
				return modeltools.Reply("", err)
			}
			return modeltools.Reply(content, nil)
		}
		return next(id, name, args)
	}
	return h
}
