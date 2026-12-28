package server

import (
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// observedCST is a fixed server receive time in a +08:00 zone, so every
// expected rendering below is deterministic.
var observedCST = time.Date(2026, 2, 6, 10, 0, 0, 0, time.FixedZone("CST", 8*3600))

func runningMember(id, role string, idle int) p.MemberSnapshot {
	return p.MemberSnapshot{ID: id, Role: role, State: "running", IdleSeconds: idle}
}

func reviewerSnap() *p.TeamSnapshot {
	return &p.TeamSnapshot{Members: []p.MemberSnapshot{runningMember("rev", "reviewer", 12)}}
}

// TestProgressStages walks the authoritative status mapping through the
// whole lifecycle, asserting Stage, Pulse and NeedsAction on every case.
func TestProgressStages(t *testing.T) {
	t.Parallel()
	proposal := &p.Proposal{Title: "t", Body: "b", Digest: "d"}
	live := &p.TeamSnapshot{
		UsedSeconds: 300,
		Members: []p.MemberSnapshot{
			runningMember("lead", "lead", 30),
			runningMember("dev1", "worker", 90),
		},
	}
	whitelist := []p.Review{
		{Decision: "approve", Round: 1, Reviewer: "r1", Guidance: "v1", Message: "ok"},
		{Decision: "changes", Round: 2, Reviewer: "r2", Guidance: "v1", Message: "fix"},
		{Decision: "wait", Round: 3, Reviewer: "r3", Guidance: "v1", Message: "hold"},
	}
	cases := []struct {
		name       string
		it         p.Item
		snap       *p.TeamSnapshot
		rounds     []p.Review
		stage      string
		pulseHas   []string
		pulseLacks []string
		activeAt   string
		needs      bool
	}{
		{name: "available", it: p.Item{Status: "available"}, stage: "待领取",
			pulseHas: []string{"等待团队领取"}},
		{name: "starting without snapshot", it: p.Item{Status: "starting"}, stage: "启动中",
			pulseHas:   []string{"团队已领取，等待启动"},
			pulseLacks: []string{"已开工"}},
		{name: "starting with snapshot", it: p.Item{Status: "starting"}, snap: live, stage: "启动中",
			pulseHas:   []string{"团队已领取，等待启动", "已投入 5 分钟", "2 人进行中"},
			pulseLacks: []string{"已开工", "活跃", "未知"}, activeAt: "09:59"},
		{name: "plain running", it: p.Item{Status: "running"}, snap: live, stage: "方案与开发验证",
			pulseHas:   []string{"团队正在执行任务", "已投入 5 分钟", "2 人进行中"},
			pulseLacks: []string{"活跃", "未知"}, activeAt: "09:59"},
		{name: "running without snapshot", it: p.Item{Status: "running"}, stage: "方案与开发验证",
			pulseHas:   []string{"团队已开工"},
			pulseLacks: []string{"正在执行"}},
		{name: "running under independent review", it: p.Item{Status: "running"}, snap: reviewerSnap(),
			stage: "独立审查中", pulseHas: []string{"独立审查"}, activeAt: "09:59"},
		{name: "running with pending question", it: p.Item{Status: "running", QuestionID: "q1"},
			stage:      "等待答复",
			pulseHas:   []string{"团队有一项提问等待答复"},
			pulseLacks: []string{"暂缓推进"}, needs: true},
		{name: "running with open proposal", it: p.Item{Status: "running", Proposal: proposal},
			stage:      "提案待确认",
			pulseHas:   []string{"请确认正文修改提案"},
			pulseLacks: []string{"暂缓推进"}, needs: true},
		{name: "running with proposal and question", it: p.Item{Status: "running", QuestionID: "q1", Proposal: proposal},
			stage:      "提案与提问待确认",
			pulseHas:   []string{"正文修改提案等待确认", "团队还有一项提问等待答复"},
			pulseLacks: []string{"暂缓推进"}, needs: true},
		{name: "pending proposal outranks a live review", it: p.Item{Status: "running", Proposal: proposal},
			snap: reviewerSnap(), stage: "提案待确认",
			pulseHas:   []string{"请确认正文修改提案"},
			pulseLacks: []string{"独立审查", "暂缓推进"}, activeAt: "09:59", needs: true},
		{name: "blocked", it: p.Item{Status: "blocked"}, snap: live, stage: "受阻",
			pulseHas: []string{"受阻", "已投入 5 分钟"}, activeAt: "09:59"},
		{name: "blocked without snapshot", it: p.Item{Status: "blocked"}, stage: "受阻",
			pulseHas: []string{"受阻"}},
		{name: "queue", it: p.Item{Status: "queue"}, stage: "等待合入",
			pulseHas:   []string{"正在排队等待合入"},
			pulseLacks: []string{"正式审查结论"}},
		{name: "queue with recorded conclusions", it: p.Item{Status: "queue"}, rounds: whitelist,
			stage:      "等待合入",
			pulseHas:   []string{"正在排队等待合入", "累计有 3 条正式审查结论"},
			pulseLacks: []string{"通过结论"}},
		{name: "approval without recorded conclusions", it: p.Item{Status: "approval"}, stage: "等待批准",
			needs:      true,
			pulseHas:   []string{"开发已完成", "等待批准合入"},
			pulseLacks: []string{"通过结论", "正式审查结论"}},
		{name: "approval with recorded conclusions", it: p.Item{Status: "approval"}, rounds: whitelist,
			stage: "等待批准", needs: true,
			pulseHas:   []string{"等待批准合入", "累计有 3 条正式审查结论"},
			pulseLacks: []string{"通过结论"}},
		{name: "needs_input", it: p.Item{Status: "needs_input"}, stage: "待核实",
			pulseHas: []string{"工单已交回"}, pulseLacks: []string{"等待答复"}, needs: true},
		{name: "needs_input with stop diagnostic", it: p.Item{Status: "needs_input",
			Detail: "merge: github fetch base: fatal: unable to access 'https://github.com/acme/demo.git/': GnuTLS, handshake failed: The TLS connection was non-properly terminated."},
			stage:      "待核实",
			pulseHas:   []string{"待核实：", "github fetch base", "GnuTLS, handshake failed"},
			pulseLacks: []string{"有事项正在等待答复"}, needs: true},
		{name: "needs_input reason stays redacted and bounded", it: p.Item{Status: "needs_input",
			Detail: "merge: https://bearer%20tok@github.com/acme/demo.git 中断，需要拍板 " + strings.Repeat("长", 400)},
			stage:      "待核实",
			pulseHas:   []string{"待核实：", "[redacted]"},
			pulseLacks: []string{"bearer", strings.Repeat("长", 200)}, needs: true},
		{name: "needs_input with whitespace-only detail falls back", it: p.Item{Status: "needs_input", Detail: "   \n\t "},
			stage:      "待核实",
			pulseHas:   []string{"工单已交回"},
			pulseLacks: []string{"等待答复："}, needs: true},
		{name: "paused", it: p.Item{Status: "paused"}, stage: "已暂停",
			pulseHas: []string{"等待确认下一步"}, needs: true},
		{name: "paused after merged candidate", it: p.Item{Status: "paused", PR: p.PR{Merged: true}},
			stage: "已暂停", pulseHas: []string{"部分交付", "等待确认下一步"}, needs: true},
		{name: "cancelled ignores stale leftovers",
			it: p.Item{Status: "cancelled", QuestionID: "q1", Proposal: proposal}, stage: "已取消",
			pulseHas:   []string{"已取消"},
			pulseLacks: []string{"等待答复", "确认正文"}},
		{name: "closed merged", it: p.Item{Status: "closed", PR: p.PR{Merged: true}},
			stage: "已完成", pulseHas: []string{"已合入"}},
		{name: "closed without merge evidence", it: p.Item{Status: "closed"},
			stage: "已关闭", pulseHas: []string{"任务已关闭"}, pulseLacks: []string{"未合入"}},
		{name: "closed ignores stale leftovers",
			it: p.Item{Status: "closed", QuestionID: "q1", Proposal: proposal}, stage: "已关闭",
			pulseLacks: []string{"等待答复", "确认正文"}},
		{name: "unknown status", it: p.Item{Status: "mystery"}, stage: "状态待确认",
			pulseHas: []string{"状态暂时无法确认"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := progress(tc.it, tc.snap, observedCST, tc.rounds)
			if got.Stage != tc.stage {
				t.Fatalf("stage = %q, want %q", got.Stage, tc.stage)
			}
			for _, want := range tc.pulseHas {
				if !strings.Contains(got.Pulse, want) {
					t.Fatalf("pulse %q must mention %q", got.Pulse, want)
				}
			}
			for _, no := range tc.pulseLacks {
				if strings.Contains(got.Pulse, no) {
					t.Fatalf("pulse %q must not mention %q", got.Pulse, no)
				}
			}
			if got.ActiveAt != tc.activeAt {
				t.Fatalf("active_at = %q, want %q", got.ActiveAt, tc.activeAt)
			}
			if got.NeedsAction != tc.needs {
				t.Fatalf("needs_action = %v, want %v", got.NeedsAction, tc.needs)
			}
		})
	}
}

// TestProgressReviewCountIsStatistics: recorded rounds are facts about the
// past; only empty-Kind approve/changes/wait count, as statistics only.
func TestProgressReviewCountIsStatistics(t *testing.T) {
	t.Parallel()
	filtered := []p.Review{
		{Decision: p.DecisionInvite, Round: 1, Message: "invited the roster",
			Assignments: []p.ReviewAssignment{{Member: "rev1", Reviewer: "d", Guidance: "v1"}}},
		{Decision: "approve", Kind: p.KindConsult, Round: 3, Reviewer: "rev2", Guidance: "v1",
			Message: "consult pass", Invite: 1, Member: "rev2"},
		{Decision: "approve", Kind: p.KindSpecialist, Round: 4, Reviewer: "rev3", Guidance: "v1",
			Message: "scope pass", Invite: 1, Member: "rev3", Scope: "docs", Assigned: "docs"},
		{Decision: p.DecisionReset, Round: 5, Message: "reset in progress"},
		{Decision: "approve", Kind: "mystery", Round: 7, Reviewer: "rev4", Guidance: "v1",
			Message: "unknown kind never counts"},
	}
	conclusions := append(append([]p.Review{}, filtered...),
		p.Review{Decision: "changes", Round: 6, Reviewer: "rev1", Guidance: "v1",
			Message: "fix", Invite: 1, Member: "rev1"})

	got := progress(p.Item{Status: "running"}, &p.TeamSnapshot{
		Members: []p.MemberSnapshot{runningMember("dev1", "worker", 5)}}, observedCST, conclusions)
	if got.Stage != "方案与开发验证" {
		t.Fatalf("a conclusion history must not pose as a live review, stage = %q", got.Stage)
	}
	for _, no := range []string{"审查", "正式审查结论"} {
		if strings.Contains(got.Pulse, no) {
			t.Fatalf("pulse %q must not present recorded rounds as a review", got.Pulse)
		}
	}

	got = progress(p.Item{Status: "approval"}, nil, time.Time{}, filtered)
	if strings.Contains(got.Pulse, "正式审查结论") || strings.Contains(got.Pulse, "通过结论") {
		t.Fatalf("invite/consult/specialist/reset and unknown kinds never count: %q", got.Pulse)
	}
	got = progress(p.Item{Status: "approval"}, nil, time.Time{}, conclusions)
	if !strings.Contains(got.Pulse, "累计有 1 条正式审查结论") || strings.Contains(got.Pulse, "通过结论") {
		t.Fatalf("approve/changes/wait count once as statistics, never as a pass: %q", got.Pulse)
	}
	got = progress(p.Item{Status: "queue"}, nil, time.Time{}, conclusions)
	if !strings.Contains(got.Pulse, "累计有 1 条正式审查结论") {
		t.Fatalf("the merge-wait stage may state the recorded total: %q", got.Pulse)
	}
}

// TestProgressRecentActivityEvidence: the recent-activity estimate comes
// only from usable running idle readings against the receive time.
func TestProgressRecentActivityEvidence(t *testing.T) {
	t.Parallel()
	it := p.Item{Status: "running"}
	for _, tc := range []struct {
		name string
		snap *p.TeamSnapshot
		at   time.Time
	}{
		{"no snapshot", nil, observedCST},
		{"no receive time", &p.TeamSnapshot{Members: []p.MemberSnapshot{runningMember("lead", "lead", 10)}}, time.Time{}},
		{"no running member", &p.TeamSnapshot{Members: []p.MemberSnapshot{
			{ID: "dev1", Role: "worker", State: "stopped", IdleSeconds: 1},
			{ID: "lead", Role: "lead", State: "queued"},
		}}, observedCST},
		{"no usable reading", &p.TeamSnapshot{Members: []p.MemberSnapshot{
			runningMember("lead", "lead", -5),
			runningMember("dev9", "worker", 1<<40),
		}}, observedCST},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := progress(it, tc.snap, tc.at, nil); got.ActiveAt != "" {
				t.Fatalf("%s must render no activity time, got %q", tc.name, got.ActiveAt)
			}
		})
	}
	pair := &p.TeamSnapshot{Members: []p.MemberSnapshot{
		runningMember("slow", "worker", 600),
		runningMember("fast", "worker", 45),
	}}
	if got := progress(it, pair, observedCST, nil); got.ActiveAt != "09:59" {
		t.Fatalf("smallest running idle names the latest activity, got %q", got.ActiveAt)
	}
	ceiling := &p.TeamSnapshot{Members: []p.MemberSnapshot{runningMember("lead", "lead", int(maxIdleSeconds))}}
	if got := progress(it, ceiling, observedCST, nil); got.ActiveAt == "" {
		t.Fatalf("a reading at the Duration ceiling must render, got %q", got.ActiveAt)
	}
}

// TestProgressLeavesNoRawContentBehind: the projection outputs fixed
// phrases, numeric counts and times only, never raw input content.
func TestProgressLeavesNoRawContentBehind(t *testing.T) {
	t.Parallel()
	claim := strings.Repeat("a", 48)
	secrets := []string{
		claim,
		"ghp_" + strings.Repeat("Xy9", 12),
		"/Users/somebody/secret-env",
		"feature/hidden-branch",
		"glm-4.7-air",
		"curl https://internal.example.com",
		"deadbeefcafe0123456789",
		"内部评审意见原文",
	}
	it := p.Item{
		Status:     "running",
		QuestionID: "req-" + secrets[1],
		Detail:     secrets[0] + " " + secrets[2] + " " + secrets[7],
		Proposal:   &p.Proposal{Title: secrets[4], Body: secrets[3], Reason: secrets[6]},
	}
	snap := &p.TeamSnapshot{UsedSeconds: 120, Members: []p.MemberSnapshot{
		{ID: secrets[1], Role: secrets[5], State: "running", IdleSeconds: 20, Activity: secrets[5]},
		runningMember("lead", "lead", 20),
	}}
	rounds := []p.Review{{
		Decision: "approve", Round: 1, Reviewer: secrets[4], Guidance: "v1",
		Message: secrets[7] + " " + secrets[6], Evidence: secrets[2], Head: secrets[3],
	}}
	// The needs_input hold now surfaces its redacted Detail in the pulse
	// (Issue #678), so the secrets that live only in that Detail are
	// expected there — credentials still redacted; every other status and
	// every other field keeps the fixed-phrase-only rule.
	inDetail := map[string]bool{claim: true, "/Users/somebody/secret-env": true, "内部评审意见原文": true}
	for _, status := range []string{"running", "approval", "needs_input", "blocked", "paused", "closed"} {
		it.Status = status
		got := progress(it, snap, observedCST, rounds)
		for _, field := range []struct{ name, text string }{{"stage", got.Stage}, {"pulse", got.Pulse}} {
			for _, s := range secrets {
				if status == "needs_input" && field.name == "pulse" && inDetail[s] {
					continue
				}
				if strings.Contains(field.text, s) {
					t.Fatalf("%s: %s %q leaked %q", status, field.name, field.text, s)
				}
			}
		}
	}
}

// TestProgressInvestedTimeFormatting: the invested budget renders as whole
// minutes, says so below one, and stays silent with nothing invested.
func TestProgressInvestedTimeFormatting(t *testing.T) {
	t.Parallel()
	it := p.Item{Status: "running"}
	snap := &p.TeamSnapshot{UsedSeconds: 59, Members: []p.MemberSnapshot{runningMember("lead", "lead", 2)}}
	if got := progress(it, snap, observedCST, nil); !strings.Contains(got.Pulse, "已投入不足 1 分钟") {
		t.Fatalf("under a minute must say so, got %q", got.Pulse)
	}
	snap.UsedSeconds = 0
	if got := progress(it, snap, observedCST, nil); strings.Contains(got.Pulse, "已投入") {
		t.Fatalf("nothing invested must stay silent, got %q", got.Pulse)
	}
	snap.UsedSeconds = 90 * 60
	if got := progress(it, snap, observedCST, nil); !strings.Contains(got.Pulse, "已投入 90 分钟") {
		t.Fatalf("invested minutes must render as a plain number, got %q", got.Pulse)
	}
}

// TestProgressMembersProjection: the per-member projection keeps every
// member, but only display-safe facts: whitelisted activity, bounded id and
// role, known state, non-negative elapsed, and the existing links.
func TestProgressMembersProjection(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("w", 200)
	it := p.Item{
		Status: "running",
		Issue:  p.Issue{URL: "https://github.com/ai-daming/clickvibe/issues/617"},
		PR:     p.PR{URL: "https://github.com/ai-daming/clickvibe/pull/42"},
	}
	snap := &p.TeamSnapshot{Members: []p.MemberSnapshot{
		{ID: "lead", Role: "lead", State: "running", Activity: "go test", ElapsedSeconds: 95},
		{ID: long, Role: "worker", State: "queued", Activity: "curl https://internal.example.com -H secret", ElapsedSeconds: -7},
		{ID: "rev", Role: "reviewer", State: "idle"},
		{ID: "old", Role: "worker", State: "weird", Activity: "not-a-tool --with args", ElapsedSeconds: 30},
	}}
	got := progress(it, snap, observedCST, nil)
	if len(got.Members) != 4 {
		t.Fatalf("every member must project, got %d", len(got.Members))
	}
	first := got.Members[0]
	if first.Activity != "go test" || first.ElapsedSeconds != 95 || first.State != "running" {
		t.Fatalf("a clean member passes through: %+v", first)
	}
	second := got.Members[1]
	if second.ID != strings.Repeat("w", 64) {
		t.Fatalf("an overlong id must clip, got %d runes", len([]rune(second.ID)))
	}
	if second.Activity != "" || second.ElapsedSeconds != 0 {
		t.Fatalf("a non-whitelist activity drops and a negative elapsed zeroes: %+v", second)
	}
	if got.Members[2].State != "idle" {
		t.Fatalf("an idle reviewer keeps its state: %+v", got.Members[2])
	}
	last := got.Members[3]
	if last.State != "stopped" || last.Activity != "" {
		t.Fatalf("an unknown state reads as ended and an unknown activity drops: %+v", last)
	}
	if got.IssueURL != it.Issue.URL || got.PRURL != it.PR.URL {
		t.Fatalf("existing links must project: %q %q", got.IssueURL, got.PRURL)
	}

	// Link safety: markdown delimiters and non-https schemes never project.
	bad := progress(p.Item{Status: "running",
		Issue: p.Issue{URL: "https://evil.example.com/a(b) [x] \n javascript:alert(1)"},
	}, nil, observedCST, nil)
	if bad.IssueURL != "" {
		t.Fatalf("a link with delimiters or a foreign scheme never projects: %q", bad.IssueURL)
	}
	if bad.Members != nil {
		t.Fatalf("no snapshot means no members: %+v", bad.Members)
	}
}

// TestProgressCompactActivityTime: the compact activity time shows the
// clock time within the observed day and gains the month and day only
// across a day boundary.
func TestProgressCompactActivityTime(t *testing.T) {
	t.Parallel()
	it := p.Item{Status: "running"}
	snap := &p.TeamSnapshot{Members: []p.MemberSnapshot{runningMember("lead", "lead", 600)}}
	got := progress(it, snap, observedCST, nil)
	if got.ActiveAt != "09:50" || strings.Contains(got.Pulse, "UTC") || strings.Contains(got.Pulse, "活跃") {
		t.Fatalf("same-day activity must render compactly in ActiveAt only: %q / %q", got.ActiveAt, got.Pulse)
	}
	cross := time.Date(2026, 2, 6, 0, 30, 0, 0, observedCST.Location())
	snap = &p.TeamSnapshot{Members: []p.MemberSnapshot{runningMember("lead", "lead", 3600)}}
	if got := progress(it, snap, cross, nil); got.ActiveAt != "02-05 23:30" {
		t.Fatalf("cross-day activity must carry the month and day: %q", got.ActiveAt)
	}
}
