package server

// Tests for the milestone projection: whitelisted kinds only, newest
// first, bounded at the protocol budget, bad data stepped over, and no
// original event text anywhere in the result.

import (
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func ev(kind, role, at string) p.Event {
	return p.Event{ID: "ev-" + kind + "-" + at, Project: "p", Issue: "1",
		Agent: role, Role: role, Kind: kind, Time: at, Text: "secret-token CV_SERVER_TOKEN=xyz"}
}

func sameDayClock(hour, min int) time.Time {
	now := time.Now()
	return time.Date(now.Year(), now.Month(), now.Day(), hour, min, 0, 0, now.Location())
}

func rfc(at time.Time) string { return at.UTC().Format(time.RFC3339Nano) }

// TestMilestoneProgressWhitelist: only the milestone kinds pass; every
// high-frequency noise kind — commands, tool calls, model traffic, board
// posts, member messages — is filtered, and a decision counts only when a
// reviewer recorded it (the Lead's bookkeeping decision and the Runner's
// finish record are both excluded).
func TestMilestoneProgressWhitelist(t *testing.T) {
	t.Parallel()
	observed := time.Now()
	es := []p.Event{
		ev("command", "worker", rfc(sameDayClock(14, 0))),
		ev("tool_call", "worker", rfc(sameDayClock(14, 1))),
		ev("model_in", "worker", rfc(sameDayClock(14, 2))),
		ev("model_out", "worker", rfc(sameDayClock(14, 3))),
		ev("board", "worker", rfc(sameDayClock(14, 4))),
		ev("message", "worker", rfc(sameDayClock(14, 5))),
		ev("note", "system", rfc(sameDayClock(14, 6))),
		ev("check", "system", rfc(sameDayClock(14, 7))),
		ev("decision", "lead", rfc(sameDayClock(14, 8))),   // Lead bookkeeping, not a review conclusion
		ev("decision", "runner", rfc(sameDayClock(14, 8))), // the Runner's finish record
		ev("assign", "lead", rfc(sameDayClock(14, 9))),
		ev("done", "worker", rfc(sameDayClock(14, 10))),
		ev("decision", "reviewer", rfc(sameDayClock(14, 11))),
	}
	ms := milestoneProgress(es, observed)
	if len(ms) != 3 {
		t.Fatalf("only the whitelisted milestones pass, got %d: %+v", len(ms), ms)
	}
	if ms[0].Summary != "给出了审查结论" || ms[0].Actor != "Reviewer" {
		t.Fatalf("the reviewer decision projects wrongly: %+v", ms[0])
	}
	if ms[1].Summary != "提交了结果" || ms[2].Summary != "派发了一名成员" {
		t.Fatalf("fixed phrases changed: %+v", ms)
	}
	for _, m := range ms {
		if strings.Contains(m.Summary, "secret") || strings.Contains(m.Actor, "secret") ||
			strings.Contains(m.Summary, "worker") || strings.Contains(m.Summary, "CV_") {
			t.Fatalf("original event text leaked onto the card: %+v", m)
		}
	}
}

// TestMilestoneProgressRolePinned: each whitelisted kind renders only
// under its authoritative author role — a kind recorded under the wrong
// role is bad data and is stepped over, never surfaced, and a human audit
// record never becomes a milestone at all.
func TestMilestoneProgressRolePinned(t *testing.T) {
	t.Parallel()
	observed := time.Now()
	good := func(kind, role string, m int) p.Event { e := ev(kind, role, rfc(sameDayClock(10, m))); return e }
	es := []p.Event{
		good("publish", "lead", 0),           // wrong author: the Lead never publishes the branch
		good("wait", "lead", 1),              // wrong author: the automatic wait is system-authored
		good("asked", "system", 2),           // wrong author
		good("answered", "reviewer", 3),      // wrong author
		good("start", "lead", 4),             // wrong author
		good("review_invite", "reviewer", 5), // wrong author
		good("stop", "worker", 6),            // wrong author
		good("review_invite", "lead", 7),
		good("asked", "lead", 8),
		ev("approve", "human", rfc(sameDayClock(10, 9))), // a human action kind never collides
		good("answered", "lead", 10),
		good("wait", "system", 11),
	}
	ms := milestoneProgress(es, observed)
	want := []string{"执行自动暂停，稍后自动续跑", "收到答复，继续执行", "向用户提问，等待答复", "发起了独立审查"}
	if len(ms) != len(want) {
		t.Fatalf("role-pinned kinds render only under their author: got %d %+v", len(ms), ms)
	}
	for i, w := range want {
		if ms[i].Summary != w {
			t.Fatalf("milestone %d = %q, want %q", i, ms[i].Summary, w)
		}
	}
	if ms[0].Actor != "团队" || ms[1].Actor != "Lead" || ms[3].Actor != "Lead" {
		t.Fatalf("subject labels follow the fixed role map: %+v", ms)
	}
}

// TestMilestoneProgressOrderAndBudget: the newest milestone renders first
// and the stream never exceeds the protocol budget.
func TestMilestoneProgressOrderAndBudget(t *testing.T) {
	t.Parallel()
	observed := time.Now()
	es := []p.Event{}
	base := sameDayClock(9, 0)
	for i := 0; i < p.MaxProgressMilestones+4; i++ {
		es = append(es, ev("done", "worker", rfc(base.Add(time.Duration(i)*time.Minute))))
	}
	ms := milestoneProgress(es, observed)
	if len(ms) != p.MaxProgressMilestones {
		t.Fatalf("the stream stays bounded at %d, got %d", p.MaxProgressMilestones, len(ms))
	}
	last := base.Add(time.Duration(p.MaxProgressMilestones+3) * time.Minute)
	if ms[0].At != compactActivityTime(last, observed) {
		t.Fatalf("the newest milestone renders first, got %s want %s", ms[0].At, compactActivityTime(last, observed))
	}
	for i := 1; i < len(ms); i++ {
		if ms[i].At == ms[i-1].At {
			t.Fatalf("distinct events must keep their own times: %+v", ms)
		}
	}
}

// TestMilestoneProgressBadData: a malformed or absent recorded time marks
// bad data — the event is stepped over, never surfaced — and an empty or
// all-bad stream renders nothing at all.
func TestMilestoneProgressBadData(t *testing.T) {
	t.Parallel()
	observed := time.Now()
	es := []p.Event{
		ev("done", "worker", "not-a-clock"),
		ev("done", "worker", ""),
		ev("start", "system", rfc(sameDayClock(8, 30))),
	}
	ms := milestoneProgress(es, observed)
	if len(ms) != 1 || ms[0].Summary != "领取任务，开始执行" {
		t.Fatalf("bad clocks are stepped over, good events still pass: %+v", ms)
	}
	if got := milestoneProgress(nil, observed); got != nil {
		t.Fatalf("no events render no milestones, got %+v", got)
	}
	if got := milestoneProgress([]p.Event{ev("done", "worker", "bad")}, observed); got != nil {
		t.Fatalf("an all-bad stream renders nothing, got %+v", got)
	}
}

// TestMilestoneProgressActorLabels: system-recorded roles carry fixed
// subject labels; a frozen professional role name on a member-scoped
// milestone shows as the same bounded subject — no raw role string is ever
// forwarded, because no display redaction is a reliable boundary for an
// arbitrary credential.
func TestMilestoneProgressActorLabels(t *testing.T) {
	t.Parallel()
	observed := time.Now()
	long := strings.Repeat("长", 64)
	es := []p.Event{
		ev("assign", "lead", rfc(sameDayClock(9, 0))),
		ev("adopt", "system", rfc(sameDayClock(9, 1))),
		ev("publish", "system", rfc(sameDayClock(9, 2))),
		ev("wait", "system", rfc(sameDayClock(9, 3))),
		ev("answered", "lead", rfc(sameDayClock(9, 4))),
		ev("stop", "lead", rfc(sameDayClock(9, 5))),
		ev("failure", "worker", rfc(sameDayClock(9, 6))),
		ev("done", long, rfc(sameDayClock(9, 7))),
	}
	ms := milestoneProgress(es, observed)
	want := []string{"成员", "成员", "Lead", "Lead", "团队", "团队", "团队", "Lead"}
	for i, w := range want {
		if ms[i].Actor != w {
			t.Fatalf("actor %d = %q, want %q", i, ms[i].Actor, w)
		}
	}
	for _, m := range ms {
		if strings.Contains(m.Actor, "长") || strings.Contains(m.Actor, "CV_") {
			t.Fatalf("no raw role text ever reaches the actor label: %+v", m)
		}
	}
}
