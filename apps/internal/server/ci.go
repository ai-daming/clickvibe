package server

// The hosted-CI failure loop: the diagnosis of the exact candidate the
// failed checks ran on, the bounded fill from the gate's own job list, and
// the independent CI-fix budget. The round always returns with what is
// known, never blocked by the diagnosis itself.

import (
	"context"
	"errors"
	"strconv"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// maxCIFixes bounds the consecutive hosted-CI fix rounds of one issue. It
// is independent of review rounds and queue failures. At the cap the
// issue pauses for a human. A confirmed merge or human decision clears
// the count.
const maxCIFixes = 3

// maxDiagFailed bounds how many failed jobs one diagnosis lists by name;
// everything beyond it is summarized in a truncation note.
const maxDiagFailed = 10

// ciDiag collects the hosted-CI failure diagnosis of the exact candidate
// the failed checks ran on. It is a read-only best effort: a failed fetch
// becomes a note, a diagnosis of another candidate is discarded, and the
// jobs the gate itself judged fill every gap a failed or partial diagnosis
// leaves — deduplicated, redacted, bounded and bound to the exact
// candidate.
func (s *Server) ciDiag(ctx context.Context, h p.Host, x *delivery, jobs []string, cause string) *p.CIDiagnosis {
	diag := &p.CIDiagnosis{Head: x.PR.Head}
	if diagnoser, ok := h.(p.CIDiagnoser); ok {
		got, err := diagnoser.CIDiag(ctx, x.PR)
		switch {
		case err != nil:
			diag.Note = p.Diagnostic(err.Error())
		case got.Head == x.PR.Head && got.Head != "":
			diag = &got
		default:
			diag.Note = p.Diagnostic("诊断指向其他候选，已丢弃")
		}
	} else {
		// A host without the diagnosis capability (GitSocial has no hosted
		// CI at all) leaves the audit only the jobs the gate itself judged:
		// the record names that limitation instead of an absent evidence.
		diag.Note = p.Diagnostic("平台未提供托管 CI 诊断，仅记录门禁判定的作业")
	}
	known := map[string]bool{}
	for _, f := range diag.Failed {
		known[f.Job] = true
	}
	// The cause names the one job the gate judged; a job the diagnosis
	// never covered carries no one else's error as its own.
	dropped := 0
	for _, job := range jobs {
		name := p.Diagnostic(job)
		if name == "" || known[name] {
			continue
		}
		if len(diag.Failed) >= maxDiagFailed {
			dropped++
			continue
		}
		known[name] = true
		diag.Failed = append(diag.Failed, p.CIFailure{Job: name, Cause: "门禁判定失败，本作业详情未随诊断返回"})
	}
	if dropped > 0 {
		diag.Note = strings.TrimSpace(diag.Note + " 其余 " + strconv.Itoa(dropped) + " 个失败作业仅由门禁判定，未逐一列出。")
	}
	return diag
}

// failedJobsFromErr names the failed jobs a hosted-CI gate error judged:
// the full list when the host provides one, otherwise the single judged
// job, and nothing when the error carries no job identity at all. The
// marker survives wrapping, so an annotated gate error never loses the
// jobs or the merge state it judged.
func failedJobsFromErr(err error) []string {
	var multi interface{ CIJobs() []string }
	if errors.As(err, &multi) {
		return multi.CIJobs()
	}
	var named interface{ CIJob() string }
	if errors.As(err, &named) {
		return []string{named.CIJob()}
	}
	return nil
}

// isMergeStateRefusal reports a refusal the repository itself issued about
// the merge state — a draft PR, a conflict — which the gate reports under
// the synthetic "merge state" job. It is an explicit business refusal,
// never a hosted-CI failure, and it stays one through wrapping.
func isMergeStateRefusal(err error) bool {
	var named interface{ CIJob() string }
	return errors.As(err, &named) && named.CIJob() == "merge state"
}

// mergeRefusalText renders the repository's own merge-state refusal — a
// draft PR, a conflict — as the user-facing Chinese cause with its action.
// The English verdict stays visible in the parenthesised diagnosis and the
// audit trail; a refusal the gate does not type keeps the raw cause.
func mergeRefusalText(err error) string {
	var txt interface{ CIRefusalText() string }
	if errors.As(err, &txt) {
		return txt.CIRefusalText()
	}
	return "请检查 PR 状态"
}

// pendingCISource names the reviewed candidate the returned round's
// pending hosted-CI failure is about: the handoff's own CISource, which
// resolves a synthesized diagnosis through the queue derivation beside it.
func pendingCISource(d *decision) string {
	if d == nil {
		return ""
	}
	return d.Handoff.CISource()
}

// ciSource names the reviewed candidate a fresh hosted-CI failure is
// about: the origin of the delivery's own queue derivation when the
// failed checks ran on that derivation's synthesized candidate, otherwise
// the checked head itself.
func ciSource(x *delivery, head string) string {
	if x != nil && x.Queue != nil && x.Queue.Synth == head && x.Queue.Origin != "" {
		return x.Queue.Origin
	}
	return head
}

// sameCIFailure reports whether a fresh diagnosis replays the pending
// one: both are bound to the same reviewed candidate. Only the candidate
// identity is compared, never the diagnostic details — the failed-job
// list and logs are a best-effort read that a later fetch can enrich,
// truncate or fail to reproduce, so a fuller or poorer diagnosis of the
// same unrepaired candidate is still the same failure and never charges
// the fix budget a second time (#988). A repaired candidate carries a new
// head and charges its own round; three genuinely failed repair rounds
// still reach the cap.
func sameCIFailure(prevSrc, src string) bool {
	return src != "" && src == prevSrc
}

// replaysCheckedHead reports whether a fresh diagnosis judged the exact
// commit the pending diagnosis already judged. Derivation-bound identity
// resolves a synthesized diagnosis to its reviewed origin, but a claim
// made after a failed synthesis can name the synthesized head itself on
// the task branch — no refs rewound, no new queue trace — so an ordinary
// re-review of that head binds only the checked head and the derivation
// comparison misses the replay. The same commit re-judged failed is the
// same failing change whatever candidate name travels beside it (#988).
func replaysCheckedHead(d *decision, diag *p.CIDiagnosis) bool {
	return d != nil && d.Handoff != nil && d.Handoff.CI != nil &&
		d.Handoff.CI.Head != "" && diag != nil && diag.Head == d.Handoff.CI.Head
}

// carryQueueDerivation preserves the pending handoff's origin binding
// across a replay recorded from an ordinary round. keepRound rebuilds the
// handoff from the fresh delivery alone, and a round that re-reviewed the
// synthesized head directly carries no queue trace of its own — so the
// derivation tying the checked head to its reviewed origin would be
// erased and an older payload whose recoverable candidate is that origin
// would slip past the pending-failure gates. Carrying the derivation onto
// the delivery before keepRound runs keeps the binding under the existing
// handoff field; it is compatible only when the derivation's synthesized
// head is the very head this replay judged.
func carryQueueDerivation(d *decision, diag *p.CIDiagnosis) {
	if d == nil || d.Delivery == nil || d.Delivery.Queue != nil ||
		d.Handoff == nil || d.Handoff.Queue == nil || diag == nil ||
		d.Handoff.Queue.Synth != diag.Head {
		return
	}
	q := d.Handoff.Queue
	d.Delivery.Queue = &queueTrace{Origin: q.Origin, OriginBase: q.OriginBase, Synth: q.Synth, SynthBase: q.SynthBase}
}

// returnCIFailed charges one independent CI-fix round for the failed
// hosted checks and either returns the round to the Lead with the bound
// diagnosis or, at the independent cap, pauses the issue for a human while
// releasing its lane position. It leaves the review and queue failure
// counters unchanged. A diagnosis that repeats the already-pending one —
// the same candidate judged failed again without any repair between —
// never charges a second round: only a genuinely new failed candidate
// consumes the budget (#988).
func (s *Server) returnCIFailed(ctx context.Context, pr p.Project, i p.Issue, d *decision, diag *p.CIDiagnosis, cause string) error {
	repeat := sameCIFailure(pendingCISource(d), ciSource(d.Delivery, diag.Head))
	if !repeat && replaysCheckedHead(d, diag) {
		// The exact checked head was already judged failed and is still
		// unrepaired: the same replay through the synthesized head's own
		// name. Recording it must not erase the origin binding the pending
		// derivation carried.
		repeat = true
		carryQueueDerivation(d, diag)
	}
	if !repeat {
		d.CIFixes++
	}
	// Each component is redacted and bounded on its own, so the user-visible
	// single line never loses the instructions to the trailing ellipsis.
	summary := p.Diagnostic(failedJobs(diag))
	if repeat || d.CIFixes < maxCIFixes {
		count := "CI 修复第 " + strconv.Itoa(d.CIFixes) + "/" + strconv.Itoa(maxCIFixes) + " 轮，退回 Lead 修复，不消耗审查轮次"
		if repeat {
			count = "同一候选的同一失败此前已计入返修额度，本次不重复计数，退回 Lead 继续修复"
		}
		reason := "hosted checks: " + cause + "（" + count + "）失败作业: " + summary
		return s.returnToLeadDiag(ctx, pr, i, d, reason, diag)
	}
	keepRound(d, "托管 CI 连续修复已达上限，等待人工协调。")
	if d.Handoff != nil {
		d.Handoff.CI = diag
	}
	d.Delivery = nil
	d.Wait = nil
	laneClear(d)
	d.Hold = "paused"
	d.clearResult()
	d.Detail = "托管 CI 连续修复已达上限（" + strconv.Itoa(d.CIFixes) + "），已暂停等待人工协调：" + cause + " 失败作业: " + summary +
		" 请根据诊断修复候选后通过恢复入口继续（将按交接上下文重新组织验证与审查），或取消任务。本暂停不消耗审查轮次。"
	return d.save(ctx, pr, i.ID)
}

// failedJobs renders the diagnosed failed jobs for one bounded line,
// deduplicated so a repeated name never crowds the instructions out.
func failedJobs(diag *p.CIDiagnosis) string {
	if diag == nil || len(diag.Failed) == 0 {
		return "未知"
	}
	seen := map[string]bool{}
	names := make([]string, 0, len(diag.Failed))
	for _, f := range diag.Failed {
		if f.Job == "" || seen[f.Job] {
			continue
		}
		seen[f.Job] = true
		names = append(names, f.Job)
	}
	summary := strings.Join(names, ", ")
	if diag.Note != "" {
		summary += "；" + diag.Note
	}
	return summary
}
