package server

// Read-only projection of the archived collaboration events into the
// bounded milestone stream the progress card shows. The projection invents
// nothing and forwards nothing: only whitelisted structured event kinds
// pass, every summary is a fixed display phrase per kind, the actor is a
// bounded role label, and the time is the same compact server rendering as
// ActiveAt. Event bodies, commands, messages, model text, member ids and
// raw kind names never leave the archive. A malformed or absent recorded
// time marks bad data — the event is stepped over, never surfaced, and a
// failed event read degrades to no milestones at all while the rest of the
// progress card stays intact.

import (
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// milestonePhrases map the whitelisted milestone kinds to their fixed
// display phrase. Any kind outside this whitelist — commands, tool calls,
// model traffic, board posts, notes, received messages — is high-frequency
// noise by definition and never becomes a milestone.
var milestonePhrases = map[string]string{
	"start":    "领取任务，开始执行",
	"assign":   "派发了一名成员",
	"done":     "提交了结果",
	"failure":  "成员报告失败",
	"stop":     "结束了一名成员",
	"adopt":    "采纳结果进入候选",
	"publish":  "进入合并队列",
	"decision": "给出了审查结论",
	"wait":     "等待人工答复",
	"answered": "答复了提问",
}

// milestoneActor renders the bounded role label. The four system-recorded
// roles have fixed labels; any other recorded role is a frozen professional
// role name and passes through the same display redaction and clipping as
// the member projection's role, or shows as a member when empty.
func milestoneActor(role string) string {
	switch role {
	case "lead":
		return "Lead"
	case "reviewer":
		return "Reviewer"
	case "system":
		return "团队"
	case "worker":
		return "成员"
	}
	if r := clipRunes(p.Diagnostic(role), 32); r != "" {
		return r
	}
	return "成员"
}

// milestoneProgress projects the archived events into at most
// p.MaxProgressMilestones milestones, newest first. The events arrive
// oldest-first (Logs sorts by timestamp), so the scan walks backwards and
// stops once the budget is full. A decision event only counts when a
// reviewer recorded it — the Lead's own decision lines are workflow
// bookkeeping, not review conclusions.
func milestoneProgress(es []p.Event, observed time.Time) []p.ProgressMilestone {
	out := make([]p.ProgressMilestone, 0, p.MaxProgressMilestones)
	for i := len(es) - 1; i >= 0 && len(out) < p.MaxProgressMilestones; i-- {
		e := es[i]
		phrase, ok := milestonePhrases[e.Kind]
		if !ok {
			continue
		}
		if e.Kind == "decision" && e.Role != "reviewer" {
			continue
		}
		at, err := time.Parse(time.RFC3339Nano, e.Time)
		if err != nil {
			continue
		}
		out = append(out, p.ProgressMilestone{
			At:      compactActivityTime(at.In(observed.Location()), observed),
			Actor:   milestoneActor(e.Role),
			Summary: phrase,
		})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
