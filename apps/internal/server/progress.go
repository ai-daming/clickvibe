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

// progressTimeLayout renders an absolute wall-clock time with a numeric
// zone offset, so a reader can never mistake it for naive local time.
const progressTimeLayout = "2006-01-02 15:04:05 (UTC-07:00)"

// maxIdleSeconds is the largest idle reading the time arithmetic survives;
// a corrupted larger reading is discarded, not clamped.
const maxIdleSeconds = math.MaxInt64 / int64(time.Second)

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
	return p.ProgressSummary{Stage: stage, Pulse: withFacts(base, snap, observed, live), NeedsAction: needsAction(it)}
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
		return "受阻", "任务暂时受阻"
	case "queue":
		return "等待合入", withCount("正在排队等待合入", rounds)
	case "approval":
		return "等待批准", withCount("开发已完成，等待批准合入", rounds)
	case "needs_input":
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

// withFacts appends the effort facts and the trailing period, or says the
// recent-activity time is unknown when no evidence supports an estimate.
func withFacts(base string, snap *p.TeamSnapshot, observed time.Time, live liveFacts) string {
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
	if live.hasIdle && !observed.IsZero() {
		at := observed.Add(-time.Duration(live.idle) * time.Second)
		facts = append(facts, "最近活跃约 "+at.Format(progressTimeLayout))
	} else {
		facts = append(facts, "最近进展时间未知")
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
