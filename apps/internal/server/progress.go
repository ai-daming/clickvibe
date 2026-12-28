package server

// Read-only projection of one delivery item into the business-facing
// progress summary: fixed phrases plus numeric counts and times only.

import (
	"fmt"
	"math"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// compactActivityTime renders a recent activity time compactly: the clock
// time alone within the observed calendar day, and with the month and day
// once the reading crosses a day boundary. It feeds only the ActiveAt
// display field; the Pulse sentence stays free of any time rendering.
func compactActivityTime(at, observed time.Time) string {
	sameDay := at.Year() == observed.Year() && at.YearDay() == observed.YearDay()
	if sameDay {
		return at.Format("15:04")
	}
	return at.Format("01-02 15:04")
}

// maxIdleSeconds is the largest idle reading the time arithmetic survives;
// a corrupted larger reading is discarded, not clamped.
const maxIdleSeconds = math.MaxInt64 / int64(time.Second)

// memberIDRunes bounds a member identifier on the progress projection.
const memberIDRunes = 64

// needsReasonRunes bounds the needs_input hold's reason summary in the
// progress pulse: one bounded, redacted line, never the raw log.
const needsReasonRunes = 160

// clipRunes keeps a string within a rune budget.
func clipRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// liveFacts is what one pass over the snapshot's running members
// establishes: how many run, whether a reviewer runs, and the idle facts.
type liveFacts struct {
	running  int
	reviewer bool
	idle     int
	hasIdle  bool
}

// progress projects one item into its display facts. scanLive runs once
// here, and withFacts is applied once here to append facts and the period.
func progress(it p.Item, snap *p.TeamSnapshot, observed time.Time, rounds []p.Review) p.ProgressSummary {
	live := scanLive(snap)
	stage, base := progressStage(it, snap, live, rounds)
	return p.ProgressSummary{
		Proposal:    proposalBrief(it),
		Stage:       stage,
		Pulse:       withFacts(base, snap, live),
		NeedsAction: needsAction(it),
		Terminal:    it.Status == "closed" && it.PR.Merged,
		ActiveAt:    activeAt(snap, observed, live),
		IssueURL:    p.SafeLink(it.Issue.URL),
		PRURL:       p.SafeLink(it.PR.URL),
		Members:     memberProgress(snap),
	}
}

// proposalBrief projects the open body proposal into the bounded display
// brief the progress card renders: the exact version token a decision must
// name, the item status the buttons bind, and the same excerpt bounds the
// standalone proposal card clips to. No proposal, no brief.
func proposalBrief(it p.Item) *p.ProgressProposal {
	if it.Proposal == nil || it.Proposal.ID == "" {
		return nil
	}
	prop := it.Proposal
	return &p.ProgressProposal{
		ID:     clipRunes(prop.ID, p.ProgressProposalIDRunes),
		Status: clipRunes(it.Status, p.ProgressProposalStatusRunes),
		Title:  clipRunes(strings.TrimSpace(prop.Title), p.ProgressProposalTitleRunes),
		Body:   clipRunes(prop.Body, p.ProgressProposalBodyRunes),
		Reason: clipRunes(strings.TrimSpace(prop.Reason), p.ProgressProposalReasonRunes),
	}
}

// activeAt renders the compact recent-activity time from the same idle
// evidence the effort facts use; without usable evidence it stays empty,
// so consumers never invent a time.
func activeAt(snap *p.TeamSnapshot, observed time.Time, live liveFacts) string {
	if !live.hasIdle || observed.IsZero() {
		return ""
	}
	return compactActivityTime(observed.Add(-time.Duration(live.idle)*time.Second), observed)
}

// memberProgress projects the snapshot's members into sanitized display
// facts. An unknown state reads as ended, a negative elapsed reading is
// discarded, and an activity outside the SafeActivity whitelist is omitted
// without rejecting the member.
func memberProgress(snap *p.TeamSnapshot) []p.MemberProgress {
	if snap == nil {
		return nil
	}
	out := make([]p.MemberProgress, 0, len(snap.Members))
	for _, m := range snap.Members {
		state := m.State
		switch state {
		case "queued", "running", "idle", "stopped":
		default:
			state = "stopped"
		}
		elapsed := m.ElapsedSeconds
		if elapsed < 0 {
			elapsed = 0
		}
		mp := p.MemberProgress{
			Role:           strings.TrimSpace(clipRunes(p.Diagnostic(m.Role), 32)),
			ID:             strings.TrimSpace(clipRunes(p.Diagnostic(m.ID), memberIDRunes)),
			State:          state,
			ElapsedSeconds: elapsed,
		}
		if a := p.SafeActivity(strings.TrimSpace(m.Activity)); a != "" {
			mp.Activity = a
		}
		if mp.ID == "" {
			mp.ID = "成员"
		}
		out = append(out, mp)
	}
	return out
}

// needsAction decides the NeedsAction banner: open approval, needs_input
// and paused always ask the human; closed and cancelled never do.
func needsAction(it p.Item) bool {
	switch it.Status {
	case "approval", "needs_input", "paused":
		return true
	case "closed", "cancelled":
		return false
	}
	return it.QuestionID != "" || it.Proposal != nil
}

// progressStage names the big-stage milestone and returns its base phrase
// without facts and without the trailing period.
func progressStage(it p.Item, snap *p.TeamSnapshot, live liveFacts, rounds []p.Review) (string, string) {
	switch it.Status {
	case "available":
		return "待领取", "任务已就绪，等待团队领取"
	case "starting":
		return "启动中", "团队已领取，等待启动"
	case "running":
		if it.Proposal != nil || it.QuestionID != "" {
			switch {
			case it.Proposal != nil && it.QuestionID != "":
				return "提案与提问待确认", "正文修改提案等待确认，团队还有一项提问等待答复"
			case it.Proposal != nil:
				return "提案待确认", "请确认正文修改提案"
			default:
				return "等待答复", "团队有一项提问等待答复"
			}
		}
		if live.reviewer {
			return "独立审查中", "团队正在独立审查本次改动"
		}
		if snap == nil {
			return "方案与开发验证", "团队已开工"
		}
		return "方案与开发验证", "团队正在执行任务"
	case "blocked":
		if it.WaitKind != "" && it.WaitNext == nil && it.WaitText != "" {
			return "核对交付结果", "系统正在自动核对交付结果"
		}
		return "受阻", "任务暂时受阻"
	case "queue":
		return "等待合入", withCount("正在排队等待合入", rounds)
	case "approval":
		return "等待批准", withCount("开发已完成，等待批准合入", rounds)
	case "needs_input":
		// The hold's own Detail is the single authoritative cause (a Lead's
		// ask or the Server's stop diagnostic). It surfaces here, redacted
		// and bounded to one line, so the top card names what waits; a
		// Detail-less hold falls back to the fixed phrase, never to a blank.
		stage := "等待答复"
		if it.Result != nil {
			switch it.Result.Kind {
			case p.ResultFailed:
				stage = "执行失败"
			case p.ResultNoChanges:
				stage = "无需改动"
			case p.ResultNeedsInput:
				if it.Result.WaitID == "" {
					stage = "执行已停止"
				}
			}
		}
		if reason := strings.TrimSpace(p.Diagnostic(it.Detail)); reason != "" {
			return stage, stage + "：" + clipRunes(reason, needsReasonRunes)
		}
		if stage != "等待答复" {
			return stage, stage
		}
		return "等待答复", "有事项正在等待答复"
	case "paused":
		if it.PR.Merged {
			return "已暂停", "候选已合入，本次为部分交付，任务已暂停，等待确认下一步"
		}
		return "已暂停", "任务已暂停，等待确认下一步"
	case "cancelled":
		return "已取消", "任务已取消"
	case "closed":
		if it.PR.Merged {
			return "已完成", "改动已合入，任务完成"
		}
		return "已关闭", "任务已关闭"
	}
	return "状态待确认", "状态暂时无法确认"
}

// scanLive makes the single pass over the snapshot's running members; a
// damaged idle reading disqualifies only itself, not the member.
func scanLive(snap *p.TeamSnapshot) liveFacts {
	var f liveFacts
	if snap == nil {
		return f
	}
	for _, m := range snap.Members {
		if m.State != "running" {
			continue
		}
		f.running++
		if m.Role == "reviewer" {
			f.reviewer = true
		}
		if m.IdleSeconds >= 0 && int64(m.IdleSeconds) <= maxIdleSeconds && (!f.hasIdle || m.IdleSeconds < f.idle) {
			f.idle, f.hasIdle = m.IdleSeconds, true
		}
	}
	return f
}

// withFacts appends the effort facts and the trailing period. The
// recent-activity time is not part of the sentence: it renders once, in
// the ActiveAt display field, and every consumer reads that field.
func withFacts(base string, snap *p.TeamSnapshot, live liveFacts) string {
	facts := []string{}
	if snap != nil {
		switch {
		case snap.UsedSeconds >= 60:
			facts = append(facts, fmt.Sprintf("已投入 %d 分钟", snap.UsedSeconds/60))
		case snap.UsedSeconds > 0:
			facts = append(facts, "已投入不足 1 分钟")
		}
		if live.running > 0 {
			facts = append(facts, fmt.Sprintf("%d 人进行中", live.running))
		}
	}
	if len(facts) == 0 {
		return base + "。"
	}
	return base + "，" + strings.Join(facts, "，") + "。"
}

// withCount notes how many formal review conclusions the recorded history
// holds, on the stages where the count answers a natural question.
func withCount(base string, rounds []p.Review) string {
	if n := formalRounds(rounds); n > 0 {
		return fmt.Sprintf("%s，累计有 %d 条正式审查结论", base, n)
	}
	return base
}

// formalRounds counts the recorded approve/changes/wait conclusions of the
// delivery review itself; an unknown Kind never counts as one.
func formalRounds(rounds []p.Review) int {
	n := 0
	for i := range rounds {
		switch rounds[i].Decision {
		case "approve", "changes", "wait":
			if rounds[i].Kind == "" {
				n++
			}
		}
	}
	return n
}
