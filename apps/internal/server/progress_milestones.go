package server

// Read-only projection of the archived collaboration events into the
// bounded milestone stream the progress card shows. The projection invents
// nothing and forwards nothing: only whitelisted structured event kinds
// pass, each pinned to the exact recorded role that authors it, every
// summary is a fixed display phrase per kind, and the actor is a fixed
// subject label per role — never the raw role string, never redacted free
// text, because no display redaction is a reliable boundary for an
// arbitrary credential that was never meant to be displayed. Event bodies,
// commands, messages, model text, member ids and raw kind or role names
// never leave the archive. A malformed recorded time, an unknown kind or a
// kind recorded under the wrong role marks bad data — the event is stepped
// over, never surfaced — and a failed event read degrades to no milestones
// at all while the rest of the progress card stays intact.

import (
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// milestoneSpec pins one whitelisted milestone kind to the recorded role
// that authors it and the fixed display pair the card shows. Role is the
// authoritative author: the same kind recorded under any other role is
// bad data and is stepped over (the decision kind, for example, is also
// written by the Lead's own workflow bookkeeping and the Runner's finish
// record — neither is a review conclusion).
type milestoneSpec struct {
	phrase string // the fixed summary; no event text ever passes through
	role   string // the only recorded role that may author this kind
	actor  string // the fixed subject label for that role
}

// milestoneKinds is the whole whitelist. Anything not listed here —
// commands, tool calls, model traffic, board posts, notes, messages,
// checks — is high-frequency noise by definition and never becomes a
// milestone. Each entry's phrase states only what the writing site
// actually proves:
//
//   - start/adopt/publish/wait come from the system path (team.go,
//     team.go, exec.go, wait.go); wait is the run's automatic backoff
//     pause (model service or external-state read), never a human wait;
//   - publish is the team's own branch verification right before the
//     ready result returns to the Runner — the Server's merge queue
//     follows later, so the phrase claims only the handoff, not the
//     merge;
//   - asked is the Lead's cv_needs_input ask (its own structured kind),
//     answered the recorded reply arrival, both authored by the Lead;
//   - review_invite is the Lead's one fixed-kind event that a formal
//     review batch opened (the invitation's facts live in the decision
//     record, not in this event);
//   - decision is only a reviewer's recorded conclusion;
//   - done/failure are member-scoped results (role not pinned: the
//     member's structural role is whatever the run recorded);
//   - assign/stop are the Lead's delegation moves.
var milestoneKinds = map[string]milestoneSpec{
	"start":         {phrase: "领取任务，开始执行", role: "system", actor: "团队"},
	"assign":        {phrase: "派发了一名成员", role: "lead", actor: "Lead"},
	"done":          {phrase: "提交了结果", role: "", actor: "成员"},
	"failure":       {phrase: "成员报告失败", role: "", actor: "成员"},
	"stop":          {phrase: "结束了一名成员", role: "lead", actor: "Lead"},
	"adopt":         {phrase: "采纳结果进入候选", role: "system", actor: "团队"},
	"publish":       {phrase: "候选校验完成，提交服务端合并", role: "system", actor: "团队"},
	"decision":      {phrase: "给出了审查结论", role: "reviewer", actor: "Reviewer"},
	"asked":         {phrase: "向用户提问，等待答复", role: "lead", actor: "Lead"},
	"answered":      {phrase: "收到答复，继续执行", role: "lead", actor: "Lead"},
	"wait":          {phrase: "执行自动暂停，稍后自动续跑", role: "system", actor: "团队"},
	"review_invite": {phrase: "发起了独立审查", role: "lead", actor: "Lead"},
}

// milestoneActor renders the fixed subject label for a member-scoped
// milestone: system-recorded roles have fixed labels and every other
// recorded role — a member's structural role, an empty or malformed one —
// shows as the same bounded subject "成员". No raw role string is ever
// forwarded.
func milestoneActor(role string) string {
	switch role {
	case "lead":
		return "Lead"
	case "reviewer":
		return "Reviewer"
	case "runner":
		return "Runner"
	case "system":
		return "团队"
	case "human":
		return "用户"
	}
	return "成员"
}

// milestoneProgress projects the archived events into at most
// p.MaxProgressMilestones milestones, newest first. The events arrive
// oldest-first (Logs sorts by timestamp), so the scan walks backwards and
// stops once the budget is full. A human audit record never becomes a
// milestone: the human's own actions surface through the approval and
// comment channels, not here.
func milestoneProgress(es []p.Event, observed time.Time) []p.ProgressMilestone {
	out := make([]p.ProgressMilestone, 0, p.MaxProgressMilestones)
	for i := len(es) - 1; i >= 0 && len(out) < p.MaxProgressMilestones; i-- {
		e := es[i]
		if e.Role == "human" {
			continue
		}
		spec, ok := milestoneKinds[e.Kind]
		if !ok || (spec.role != "" && e.Role != spec.role) {
			continue
		}
		at, err := time.Parse(time.RFC3339Nano, e.Time)
		if err != nil {
			continue
		}
		actor := spec.actor
		if spec.role == "" {
			actor = milestoneActor(e.Role)
		}
		out = append(out, p.ProgressMilestone{
			At:      compactActivityTime(at.In(observed.Location()), observed),
			Actor:   actor,
			Summary: spec.phrase,
		})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
