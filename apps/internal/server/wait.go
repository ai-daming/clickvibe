package server

// The persisted auto-wait. A typed transient external failure — the merge
// gate's own reads rate-limited, hosted CI still running, a lost recovery
// read, the model service out of temporary quota — does not fail the
// delivery chain and never manufactures a human to-do: it arms a backoff
// on the decision record, which is the single persisted state a restarted
// Server rebuilds. While the wait runs, the issue's claim stays released
// and its lane position keeps the order; the pass that finds the wait due
// re-drives exactly the interrupted step, whose own reads re-verify the
// remote truth before anything writes. When the retry budget is spent,
// the issue pauses for a human — the resume re-enters the same chain from
// its recorded receipts.
//
// Failures of different interrupted steps accumulate until recovery,
// such as a confirmed delivery stage or a stable resumed session. A
// hosted-CI pending verdict is a successful read and has its own budget
// of polls, which persists through intervening read faults.

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const interruptedChecks p.WaitStage = "ci_interrupted"

const (
	maxWaitCount = 6
	// maxCIWaitCount bounds the hosted-CI pending-verdict polls. With the
	// two-minute checks backoff cap below, the full budget spans nearly
	// three hours of continuous pending CI — comfortably past the 90-minute
	// window long hosted checks really take — while the per-poll cadence,
	// and with it the GitHub API request rate, stays exactly as before.
	maxCIWaitCount        = 90
	stableRunResetWindow  = 10 * time.Minute
	maxExplicitWaitWindow = 6 * time.Hour
	retryAtBuffer         = 15 * time.Second
	// waitBudget is the rendering budget of one wait line. It matches the
	// protocol's diagnostic bound, so the line passes the Item rendering
	// un-truncated: the reason keeps its tail — where a long failure log
	// carries its real root cause — instead of losing it to a second cut.
	waitBudget = 400
)

// extWait is the persisted wait state of one delivery chain. Kind is the
// interrupted step the chain last lost — it describes the schedule, it is
// never a fact about any write. Reason is the bounded, redacted cause; the
// record carries no claim, no credential and no candidate-secret — only
// what a query about "why is this waiting" needs.
type extWait struct {
	Platform string      `json:"platform,omitempty"`
	Kind     string      `json:"kind"`            // checks, merge, publish, review, remote, claim, queue, model
	Stage    p.WaitStage `json:"stage,omitempty"` // Failure stage, independent of the retry schedule
	Reason   string      `json:"reason,omitempty"`
	// Capability is the optional single capability requirement of a
	// platform-stage handoff (#1064). Additive: legacy records omit it and
	// keep their existing platform-only wait behavior.
	Capability    *p.CapabilityRequirement `json:"capability,omitempty"`
	Count         int                      `json:"count"`
	First         time.Time                `json:"first"`
	Next          time.Time                `json:"next"`
	ExplicitUntil time.Time                `json:"explicit_until,omitempty"`
	// HandoffLimited records that the handoff lookup did not establish
	// eligibility. The release uses its saved detail even after reloading
	// the decision. Fresh reads use current issue facts instead.
	HandoffLimited bool `json:"handoff_limited,omitempty"`
	// Rewrite is the one write-related fact a chain may carry, and only an
	// observed failure can set it: the step's external write provably never
	// issued (its own pre-write read failed transiently), so the due pass
	// may re-drive the write once. A wait reason alone never proves this —
	// an armed wait whose stage read failed says nothing about a write that
	// a crashed pass may already have issued. The proof is cleared, and the
	// clearing persisted, before the write is actually sent again.
	Rewrite bool `json:"rewrite,omitempty"`
	// Cand is the delivered candidate identity (exact head and reviewed
	// issue version) the chain was armed against. A ready result of the
	// same candidate — however many fresh reviewer rounds a resumed run
	// records for it — has not advanced the interrupted delivery step, so
	// its failures keep counting in this chain; only a genuinely different
	// candidate opens a fresh one.
	Cand string `json:"cand,omitempty"`
	// Fault marks a checks-kind wait armed by a transient external read
	// failure (the merge gate's own read was lost, a lane read failed)
	// rather than a genuine hosted-CI pending verdict. Records persisted
	// before the field existed are treated as normal CI waits.
	Fault bool `json:"fault,omitempty"`
	// Count tracks the current class of wait. While a fault interrupts CI
	// polling, CIPolls holds the pending verdict count until polling resumes.
	CIPolls int `json:"ci_polls,omitempty"`
	// Progress stamps that a delivery stage genuinely completed since the
	// last armed failure — a write the reads confirmed. The next failure of
	// a different interrupted step then opens a fresh segment: the completed
	// stage never passes its retry budget to the next one.
	Progress bool `json:"progress,omitempty"`
	// Approval marks a checks-kind wait that guards a human approval gate:
	// the candidate waits for the hosted CI to pass before anyone is asked
	// to approve, so the user-facing line names the approval next instead
	// of the automatic merge.
	Approval bool `json:"approval,omitempty"`
	// CapacityWait marks a platform handoff queued on the target platform's
	// Runner load (#1199): the target is online but every online Runner
	// reports its slots full, so the issue keeps its progress and stays
	// queued — no failure counted, no budget spent — until a re-check finds
	// capacity free. Additive: legacy records omit it and keep their line.
	CapacityWait bool `json:"capacity_wait,omitempty"`
}

func (w *extWait) isCI() bool {
	return w.Kind == "checks" && !w.Fault
}

// renderEnvWaitLine renders the proved environment gap's wait (#1024):
// the gap is verified, nothing failed, and the line names what changes
// the issue to move again.
func renderEnvWaitLine(w *extWait, next string) string {
	head := "已核实的执行环境缺项，等待环境恢复、其他机器领取或配置变化（第 " + strconv.Itoa(w.Count) + " 次）："
	line := composeWaitLine(w, head, waitCause(w), "")
	if next != "" {
		line += "\n将于 " + next + " 自动重试。"
	}
	return line
}

func resultWaitFailure(r p.Result) (p.WaitFailure, error) {
	if r.Wait == nil {
		return p.WaitFailure{Reason: r.Summary}, nil
	}
	failure := *r.Wait
	if failure.Capability != nil {
		if failure.Stage != p.WaitStagePlatform {
			return p.WaitFailure{}, errors.New("wait: capability handoff requires the platform stage")
		}
		if err := failure.Capability.Validate(); err != nil {
			return p.WaitFailure{}, errors.New("wait: invalid capability requirement")
		}
		if failure.Platform != "" {
			plat, ok := p.ParseRunnerPlatform(failure.Platform)
			if !ok {
				return p.WaitFailure{}, errors.New("wait: invalid platform for capability handoff")
			}
			failure.Platform = plat.String()
		}
		cp := *failure.Capability
		failure.Capability = &cp
		return failure, nil
	}
	if failure.Stage == p.WaitStagePlatform {
		if _, ok := p.ParseRunnerPlatform(failure.Platform); ok {
			return failure, nil
		}
	}
	failure.Platform = ""
	switch failure.Stage {
	case p.WaitStageModelService, p.WaitStageProjectStateRead:
	default:
		failure.Stage = "unknown"
	}
	return failure, nil
}

// waitBackoff is the delay before retry number n. Every first retry waits
// the base delay — the failure was just observed live, so even the
// hosted-CI wait never re-drives in the same breath — and each further
// retry doubles, bounded at sixteen minutes. A hosted-CI wait keeps a
// tighter schedule: regular CI finishes within a couple of minutes, so a
// missed poll must not stretch the next re-drive to minutes of idle wait
// the CI did not need; the cap keeps it at most two minutes between checks.
func waitBackoff(n int, kind string) time.Duration {
	if n <= 1 {
		return 30 * time.Second
	}
	d := (30 * time.Second) << min(n-1, 5)
	ceiling := 16 * time.Minute
	if kind == "checks" {
		ceiling = 2 * time.Minute
	}
	if d > ceiling {
		d = ceiling
	}
	return d
}

// tailWithin fits a sanitized diagnostic to the remaining display budget.
func tailWithin(s string, budget int) string {
	if budget <= 0 {
		return ""
	}
	if r := []rune(s); len(r) > budget {
		return "…" + string(r[len(r)-budget+1:])
	}
	return s
}

// waitLine renders the queryable wait state for one user-facing line: why,
// which attempt, and that no human action is needed. The saved detail
// omits the clock time, which travels on Item.WaitNext.
func waitLine(w *extWait) string {
	return renderWaitLine(w, false)
}

func renderWaitLine(w *extWait, showNext bool) string {
	if w.Capability != nil {
		return staticCapabilityWaitLine(w, showNext)
	}
	var next string
	if showNext && !w.Next.IsZero() {
		next = w.Next.In(p.DisplayZone).Format("2006-01-02 15:04:05 -07:00")
	}
	if !w.isCI() {
		if w.Kind == "env" {
			return renderEnvWaitLine(w, next)
		}
		if w.CapacityWait && w.Stage == p.WaitStagePlatform {
			return capacityWaitLine(w, next)
		}
		head := fmt.Sprintf("外部服务暂时不可用，正在自动退避重试，暂无需人工介入（第 %d 次）：", w.Count)
		if w.Stage == p.WaitStagePlatform {
			head = "已进入自动重试，优先由 " + w.Platform + " 环境接手，未匹配时重新检查可用环境。"
		} else if w.Stage == interruptedChecks {
			head = fmt.Sprintf("托管 CI 未完成，系统会自动查询新的检查结果（第 %d 次）：", w.Count)
		}
		line := composeWaitLine(w, head, waitCause(w), "")
		if next != "" {
			if w.Stage == interruptedChecks {
				line += "\n将于 " + next + " 再次查询，无需点击恢复。"
			} else {
				line += "\n将于 " + next + " 自动重试。"
			}
		}
		return line
	}
	after := "通过后自动合入"
	if w.Approval {
		after = "通过后将进入人工审批"
	}
	polls := fmt.Sprintf("已查询 %d 次", w.Count)
	if next != "" {
		polls += "，将于 " + next + " 自动查询状态"
	}
	head := "正在等待 CI 检查完成，" + after + "，无需人工介入（" + polls + "）："
	return composeWaitLine(w, head, waitCause(w), "")
}

// capacityWaitLine renders the queued platform handoff (#1199): the wait
// is the target platform's temporary full load, not a failure — the line
// names the observed load, the kept handoff cause and the automatic
// recovery condition, and never a human to-do.
func capacityWaitLine(w *extWait, next string) string {
	head := "平台交接排队等待容量：目标平台 " + w.Platform + " 的在线 Runner 当前全部满载，"
	tail := "。工单进度已保留，任一目标 Runner 释放容量后将自动接手并继续，无需人工介入。"
	line := composeWaitLine(w, head, waitCause(w), tail)
	if next != "" {
		line += "\n将于 " + next + " 自动重新检查目标平台容量。"
	}
	return line
}

func waitStageLabel(stage p.WaitStage) string {
	switch stage {
	case p.WaitStageModelService:
		return "模型调用阶段"
	case p.WaitStageProjectStateRead:
		return "项目状态读取阶段"
	case "", interruptedChecks, p.WaitStagePlatform:
		return ""
	default:
		return "执行中断阶段"
	}
}

func composeWaitLine(w *extWait, head, reason, tail string) string {
	if stage := waitStageLabel(w.Stage); stage != "" {
		head += stage + "："
	}
	budget := waitBudget - len([]rune(head)) - len([]rune(tail))
	if isLegacyRunnerWait(w) {
		return head + fitLegacyWaitDiagnostic(reason, budget) + tail
	}
	return head + tailWithin(reason, budget) + tail
}

func waitCause(w *extWait) string {
	// Runner diagnostics identify the interrupted work. Summarize only
	// Server-originated waits, whose kind already describes their step.
	if w.Kind != "model" {
		if brief := p.TransientSummary(w.Reason); brief != "" {
			return brief
		}
	}
	return w.Reason
}

// waitAdmissionLine explains why the issue cannot be claimed when the
// persisted backoff falls due while retaining the original failure cause.
func waitAdmissionLine(w *extWait, why string) string {
	head := "已记录自动退避，但当前" + why + "，不符合领取条件，退避到期不会自动重新领取："
	tail := "当前限制解除且其他领取条件满足后，以实际领取结果为准。"
	return composeWaitLine(w, head, waitCause(w), tail)
}

func waitNeedsClaim(d *decision) bool {
	return d.Hold == "" && (d.Delivery == nil || d.Delivery.Pending == "")
}

// waitUnknownEligibilityLine renders the handoff wait whose eligibility
// read itself failed (#793): the uncertainty leads — before the cause — so
// the line never reads as a confirmed exclusion or a guaranteed recovery;
// the due retry is stated as subject to the actual claim result. The cause
// keeps its redacted tail within the budget, so a long diagnostic never
// pushes the line past it nor loses its root cause.
func waitUnknownEligibilityLine(w *extWait) string {
	head := "外部服务暂时不可用，已自动退避（第 " + strconv.Itoa(w.Count) + " 次）；领取资格暂时无法确认，到期重试以实际领取结果为准："
	return composeWaitLine(w, head, waitCause(w), "")
}

// waitEligibilityDetail renders the handoff wait line together with the
// issue's current admission fact. A fresh read decides; a failed read
// stays unknown — never a confirmed exclusion, never a guaranteed
// recovery. The whole line stays within the wait budget.
func (s *Server) waitCauseFor(w *extWait) string {
	if w != nil && w.Capability != nil {
		return s.capabilityWaitSummary(w)
	}
	return waitCause(w)
}

func (s *Server) waitAdmissionLine(w *extWait, why string) string {
	head := "已记录自动退避，但当前" + why + "，不符合领取条件，退避到期不会自动重新领取："
	tail := "当前限制解除且其他领取条件满足后，以实际领取结果为准。"
	return composeWaitLine(w, head, s.waitCauseFor(w), tail)
}

func (s *Server) waitEligibilityDetail(pr p.Project, fresh p.Issue, w *extWait, lookupErr error) string {
	if lookupErr == nil {
		if fresh.Closed {
			return composeWaitLine(w, "工单已关闭，不会自动重新领取：", s.waitCauseFor(w), "")
		}
		if v := exclusionLabel(fresh); v != "" {
			return s.waitAdmissionLine(w, "已带排除标签 "+v)
		}
		if pr.RequiredLabel != "" && !hasRequiredLabel(pr, fresh) {
			return s.waitAdmissionLine(w, "缺少所需标签 "+pr.RequiredLabel)
		}
		if len(fresh.OpenBlockers) != 0 {
			refs := tailWithin(p.Diagnostic(strings.Join(fresh.OpenBlockers, "、")), waitBudget/4)
			return s.waitAdmissionLine(w, "有未解除的原生阻塞工单 "+refs)
		}
		if w.Capability != nil {
			return s.capabilityWaitDetail(w)
		}
		return waitLine(w)
	}
	return s.waitUnknownEligibilityLine(w)
}

func (s *Server) waitUnknownEligibilityLine(w *extWait) string {
	if w != nil && w.Capability != nil {
		head := "外部服务暂时不可用，已自动退避（第 " + strconv.Itoa(w.Count) + " 次）；领取资格暂时无法确认，到期重试以实际领取结果为准："
		return composeWaitLine(w, head, s.waitCauseFor(w), "")
	}
	return waitUnknownEligibilityLine(w)
}

// writeProof says what one observed failure proves about the interrupted
// step's external write: nothing (a read failed), that no write was
// issued (the step's own pre-write read failed transiently), or that the
// write WAS issued and its outcome is unknown.
type writeProof int

const (
	proofUnknown writeProof = iota
	proofPreWrite
	proofWritten
)

// armWait records one more waitable failure of the delivery chain and
// schedules the next automatic retry or pauses the issue for a human.
// Across interrupted steps, failures accumulate until a recovery or a
// confirmed stage completion. A restarted Server resumes the schedule
// from the decision record.
func (s *Server) armWait(ctx context.Context, pr p.Project, i p.Issue, d *decision, kind, reason string, proof writeProof) error {
	// Every arm through here is a transient external failure of the
	// interrupted step; a checks kind it produces is a fault, never a
	// genuine pending verdict.
	return s.armWaitUntil(ctx, pr, i, d, kind, p.WaitFailure{Reason: reason}, proof, time.Time{}, kind == "checks", false)
}

// armCIWait arms the one genuine hosted-CI wait: the merge gate's own
// pre-merge read served a pending verdict, the merge was never issued, and
// the backoff only re-reads the gate.
func (s *Server) armCIWait(ctx context.Context, pr p.Project, i p.Issue, d *decision, reason string) error {
	return s.armWaitUntil(ctx, pr, i, d, "checks", p.WaitFailure{Reason: reason}, proofPreWrite, time.Time{}, false, false)
}

// armCIApprovalWait arms the pre-approval hosted-CI wait of a manual
// candidate: the same schedule and kind, but the user-facing line names
// the approval that follows the pass instead of the automatic merge.
func (s *Server) armCIApprovalWait(ctx context.Context, pr p.Project, i p.Issue, d *decision, reason string) error {
	return s.armWaitUntil(ctx, pr, i, d, "checks", p.WaitFailure{Reason: reason}, proofUnknown, time.Time{}, false, true)
}

// annotateWaitEligibility re-renders an armed wait's detail against the
// issue's current admission and records the eligibility check in the
// delivery audit (#793). The schedule the backoff armed stays untouched —
// only the user-facing explanation tracks the current admission.
func (s *Server) annotateWaitEligibility(ctx context.Context, pr p.Project, i p.Issue, d *decision, fresh p.Issue, gerr error) error {
	detail := s.waitEligibilityDetail(pr, fresh, d.Wait, gerr)
	if gerr != nil {
		s.auditDelivery(pr, i, d, d.Wait.Kind, attemptWaiting, "领取资格暂时无法确认，按未知处理，不误报排除也不保证恢复："+p.Diagnostic(gerr.Error()))
	} else {
		s.auditDelivery(pr, i, d, d.Wait.Kind, attemptWaiting, "当前不符合领取条件，退避到期不会自动重新领取："+p.Diagnostic(detail))
	}
	d.Wait.HandoffLimited = true
	d.Detail = detail
	return d.save(ctx, pr, i.ID)
}

// releaseItem renders the release announcement's item from the claim-time
// issue copy (#793). The copy is stale — labels may have moved since the
// claim — so this render cannot re-derive the admission the way a fresh
// Item or list read does. A wait whose persisted detail the handoff
// annotated (a confirmed block or a failed eligibility read) keeps
// that honest wording and carries no due-retry schedule; any other armed
// wait re-renders the automatic line the schedule backs.
func (s *Server) releaseItem(n string, i p.Issue, d *decision) p.Item {
	it := s.item(n, i, *d)
	if autoWaiting(d) && d.Wait.HandoffLimited {
		it.Status = "blocked"
		it.Detail = d.Detail
		it.WaitKind, it.WaitNext, it.WaitText = "", nil, ""
	}
	return it
}

// computedWait derives the next wait record without saving it. It is the
// single chain/count/backoff calculation shared by armWaitUntil and the
// one-save unconfirmed pause. It returns the prepared record, whether the
// explicit retry branch applies, and whether the budget is spent (pause).
func computedWait(d *decision, kind string, failure p.WaitFailure, proof writeProof, retryAt time.Time, fault, approval bool, now time.Time) (*extWait, bool, bool) {
	var w *extWait
	if d.Wait != nil {
		cp := *d.Wait
		w = &cp
	}
	switch {
	case w == nil, w.Progress:
		// A first failure, or the first failure after a completed stage:
		// both open a fresh chain.
		w = &extWait{First: now, Rewrite: proof == proofPreWrite}
	case proof == proofPreWrite:
		w.Rewrite = true
	case proof == proofWritten:
		w.Rewrite = false
	}
	// A capacity queue (#1199) never survives a computed re-arm: every arm
	// through here observes a failure, not the fleet's load, so the next
	// line renders the failure the chain actually carries.
	w.CapacityWait = false
	// A proved environment gap (#1024) opens its own backoff chain: the
	// env kind never inherits the ordinary failure count it interrupts,
	// and a later ordinary failure never inherits the env chain's count —
	// entering or leaving the env kind restarts the count at zero.
	wasCI := w.isCI()
	wasEnv := !wasCI && w.Kind == "env"
	if approval {
		w.Approval = true
	}
	w.Progress = false
	w.Kind, w.Stage, w.Platform = kind, failure.Stage, failure.Platform
	if failure.Capability != nil {
		cp := *failure.Capability
		w.Capability = &cp
	} else {
		w.Capability = nil
	}
	reason := failure.Reason
	if isLegacyRunnerWait(w) {
		reason = fitLegacyWaitDiagnostic(reason, waitBudget)
	} else {
		reason = p.DiagnosticTail(redactClaimKeys(reason))
	}
	w.Reason = reason
	w.HandoffLimited = false
	w.Fault = fault
	limit := maxWaitCount
	if w.isCI() {
		limit = maxCIWaitCount
		if !wasCI {
			// A pending verdict confirms that the gate read recovered.
			w.Count, w.CIPolls = w.CIPolls, 0
		}
	} else if wasCI {
		w.CIPolls, w.Count = w.Count, 0
	} else if !wasCI && wasEnv != (kind == "env") {
		w.Count = 0
	}
	w.Count++
	if w.Count > limit {
		return w, false, true
	}
	if !retryAt.IsZero() && retryAt.After(now) && retryAt.Sub(now) <= maxExplicitWaitWindow {
		next := retryAt.Add(retryAtBuffer).UTC()
		if next.Sub(w.First) > maxExplicitWaitWindow+time.Minute {
			return w, false, true
		}
		w.Next = next
		w.ExplicitUntil = next
		return w, true, false
	}
	w.ExplicitUntil = time.Time{}
	w.Next = now.Add(waitBackoff(w.Count, kind))
	return w, false, false
}

func (s *Server) armWaitUntil(ctx context.Context, pr p.Project, i p.Issue, d *decision, kind string, failure p.WaitFailure, proof writeProof, retryAt time.Time, fault, approval bool) error {
	if deliveryRequiresHuman(d) {
		// An uncertain receipt is a human verification stop: a lost read
		// neither arms an automatic backoff behind it nor overwrites the
		// safe diagnostic the human is acting on.
		return nil
	}
	now := s.now().UTC()
	// Arming a wait ends the executing round: fold the live/expired lease's
	// elapsed time into the same persisted wait transition.
	s.applyLeaseRunToDecision(d, s.issueLeaseKey(pr.Name, i.ID), now)
	w, explicit, pause := computedWait(d, kind, failure, proof, retryAt, fault, approval, now)
	if pause {
		return s.pauseWait(ctx, pr, i, d, w)
	}
	d.Wait = w
	d.Detail = s.waitDetailFor(w)
	if explicit {
		head := "第 " + strconv.Itoa(w.Count) + " 次等待，将于 " + w.Next.In(p.DisplayZone).Format("2006-01-02 15:04:05 -07:00") + " 重试："
		s.auditDelivery(pr, i, d, kind, attemptWaiting, composeWaitLine(w, head, s.waitAuditCauseFor(w, w.Reason), ""))
		return d.save(ctx, pr, i.ID)
	}
	head := "第 " + strconv.Itoa(w.Count) + " 次自动退避，将于 " + w.Next.In(p.DisplayZone).Format("2006-01-02 15:04:05 -07:00") + " 重试："
	switch proof {
	case proofPreWrite:
		head += "前置读取失败，写入未发出："
	case proofWritten:
		head += "写入已发出，回执未确认："
	}
	s.auditDelivery(pr, i, d, kind, attemptWaiting, composeWaitLine(w, head, s.waitAuditCauseFor(w, w.Reason), ""))
	return d.save(ctx, pr, i.ID)
}

// explicitWaitSpent bounds a provider-scheduled retry. Ordinary waits
// only spend an attempt when a retry actually runs and observes a failure
// or another pending CI verdict.
func explicitWaitSpent(d *decision, now time.Time) bool {
	w := d.Wait
	return w != nil && !w.ExplicitUntil.IsZero() && !now.Before(w.Next) &&
		now.Sub(w.First) > maxExplicitWaitWindow+time.Minute
}

// Older Runners supplied a combined summary. Only their records need
// this compatibility cleanup before using it as a display cause.
var legacyWaitPromises = strings.NewReplacer(
	"；系统将按退避计划到时重新检查；若届时仍符合领取条件将自动继续，无需人工介入。", "",
	"；系统将按退避计划自动重新领取并继续，无需人工介入。", "",
)

// Old Runner summaries have a separate provider hint before the cause.
// Persisted reasons and pause details may already have collapsed newlines.
var legacyRecoveryHint = regexp.MustCompile(`(?:^…?|\s+)预计恢复时间：\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}\s+原因：`)

func legacyWaitDiagnostic(text string) string {
	text = legacyRecoveryHint.ReplaceAllString(legacyWaitPromises.Replace(text), " 原因：")
	// A historical tail cut may start partway through the old promise.
	// Drop that fragment at the cause boundary when the stage is gone.
	if strings.HasPrefix(text, "…") {
		if intro, cause, ok := strings.Cut(text, "原因："); ok && strings.HasSuffix(strings.TrimSpace(intro), "无需人工介入。") {
			return "…原因：" + cause
		}
	}
	return text
}

func isLegacyRunnerWait(w *extWait) bool {
	return w != nil && w.Kind == "model" && w.Stage == ""
}

// Older summaries put the stage before the provider output and the saved
// progress after it. Reserve space for the available stage before taking
// the redacted tail, both when saving and when fitting a display line.
func fitLegacyWaitDiagnostic(reason string, budget int) string {
	reason = redactClaimKeys(legacyWaitDiagnostic(reason))
	for _, stage := range []string{"模型服务暂时不可用", "项目外部状态读取暂时失败"} {
		if body, ok := strings.CutPrefix(reason, stage); ok {
			prefix := stage + "："
			remaining := budget - len([]rune(prefix))
			if remaining > 0 {
				body = strings.TrimPrefix(body, "，本次执行已自动暂停")
				body = strings.TrimLeft(body, "：。；， \n\t")
				return prefix + tailWithin(p.DiagnosticTail(body), remaining)
			}
			break
		}
	}
	return tailWithin(p.DiagnosticTail(reason), budget)
}

func manualWaitPauseLine(w *extWait, note string) string {
	return composeManualWaitPauseLine(w, note, w.Reason)
}

func composeManualWaitPauseLine(w *extWait, note, cause string) string {
	head := "已人工暂停自动等待："
	if w.isCI() {
		head += "托管 CI 检查："
	}
	tail := "。可通过恢复入口继续，或取消任务。"
	if note = p.DiagnosticTail(note); note != "" {
		// Leave room for the cause when the operator also supplied a
		// long note. The original action remains in the action audit.
		tail = "。暂停备注：" + tailWithin(note, waitBudget/2) + tail
	}
	return composeWaitLine(w, head, cause, tail)
}

func (s *Server) manualWaitPauseLine(w *extWait, note string) string {
	cause := w.Reason
	if w.Capability != nil {
		cause = s.capabilityWaitSummary(w)
	}
	return composeManualWaitPauseLine(w, note, cause)
}

// pauseWait releases an exhausted wait's lane position and keeps the
// delivery receipts for verification on resume.
// platformPauseOutcome carries what the dispatch pass itself observed when
// it decided to pause an unconfirmed platform handoff (#1128): the pause
// line's cause must come from the same observation as the trigger, not
// from a second registry read that a heartbeat may have changed in
// between. It lives only in the pause call — nothing new is persisted.
type platformPauseOutcome struct{ offline bool }

func (s *Server) pauseWait(ctx context.Context, pr p.Project, i p.Issue, d *decision, w *extWait, handoff ...platformPauseOutcome) error {
	if x := d.Delivery; x != nil && x.Pending != "merge" && x.Pending != "close" && x.Pending != "review" && x.Pending != "publish" && x.Pending != "gate" {
		// No write is in flight: the marker returns to its pre-write value
		// so nothing auto-redrives while the human decides. A write whose
		// outcome is unknown — merge, close, review, publish — keeps its
		// pending marker: only reconciliation by reading, never a resume or
		// a re-claim, may resolve it. The pre-approval CI gate keeps its
		// marker for the same reason: the resume re-enters the gate, never
		// skips the checks the approval was waiting for.
		x.Pending = ""
	}
	defer s.progressOnSave(pr.Name, i, d, d.revision)
	laneClear(d)
	d.Wait = w
	d.Hold = "paused"
	d.clearResult()
	head := fmt.Sprintf("自动等待 %d 次后仍未恢复，已暂停等待人工处理：", w.Count)
	if w.isCI() {
		// A hosted-CI wait that ran its whole polling budget reads as a
		// long-running CI timeout, distinct from an exhausted read-fault
		// budget: the resume must verify the remote, not assume a fault.
		head = fmt.Sprintf("托管 CI 检查已连续查询 %d 次仍未完成，已暂停等待人工处理：", w.Count)
	}
	tail := "。可通过恢复入口继续（系统会先核对实际远端状态再继续交付链，不重复已完成的写入），或取消任务。"
	cause := w.Reason
	if w.Capability != nil {
		cause = s.capabilityWaitSummary(w)
	} else if w.Stage == p.WaitStagePlatform && w.Platform != "" {
		// A paused platform handoff (#1128) names the missing target and its
		// real cause — the trigger and the rendered line stay on one
		// observation: the dispatch pass carries its own outcome here instead
		// of leaving the line to re-read a registry a heartbeat may have
		// changed. The two genuine causes render distinctly: a confirmed
		// offline target, or an online target that let the preference window
		// pass without taking the issue. It never renders as the
		// external-fault "waited N times, verify the remote" template, and no
		// remote write is what is blocked — a matching Runner is.
		offline := !slices.Contains(s.onlinePlatforms(), w.Platform)
		if len(handoff) == 1 {
			offline = handoff[0].offline
		}
		head = "平台交接未完成，已暂停等待人工处理：目标平台 " + w.Platform
		if offline {
			head += " 离线，原因："
		} else {
			head += " 在线但未在优先窗口内接手，原因："
		}
		// Hold=paused skips every claim until the explicit resume, so the
		// line names only that entry — never an automatic takeover.
		tail = "。请通过人工恢复入口继续，或取消任务。"
		// A legacy Runner's summary may carry an obsolete automatic-recovery
		// promise in its reason; the known historical suffixes are stripped,
		// the bounded and redacted actual cause is kept.
		cause = legacyWaitDiagnostic(cause)
	}
	d.Detail = composeWaitLine(w, head, cause, tail)
	if hint := publishManualOpenHint(pr, s.hosts[pr.Name], d, w, i.ID); hint != "" {
		// The Item projection bounds its detail with p.Diagnostic (400
		// runes): keep the manual-open hint inside that same budget so the
		// host link and its instruction survive the display boundary.
		if room := waitBudget - len([]rune(d.Detail)) - 1; room > 0 {
			d.Detail += "。" + tailWithin(hint, room)
		}
	}
	s.auditDelivery(pr, i, d, w.Kind, attemptPaused, d.Detail)
	s.applyLeaseRunToDecision(d, s.issueLeaseKey(pr.Name, i.ID), s.now())
	return d.save(ctx, pr, i.ID)
}

// waiting reports whether the decision's persisted backoff still holds at
// this moment.
func waiting(d *decision, now time.Time) bool {
	return autoWaiting(d) && now.Before(d.Wait.Next)
}

// autoWaiting reports whether the decision carries an automatic wait that
// must present itself as such: running, or already due but not yet
// re-scheduled. A human pause keeps its spent wait record for the
// diagnostics, so the two genuine human holds are excluded here — they
// must never be masked into an automatic wait.
func autoWaiting(d *decision) bool {
	return d.Wait != nil && d.Hold != "paused" && d.Hold != "cancelled" && !deliveryRequiresHuman(d)
}

// waitKind names the interrupted step a recovery wait re-drives. A lane
// pending is the queue's own stage: its reads accumulate with the queue
// chain the lane turns arm.
func waitKind(pending string) string {
	switch pending {
	case "", "merge":
		return "merge"
	case "gate":
		// The pre-approval gate re-drives the same checks step the merge
		// gate serves; the record keeps one kind for both.
		return "checks"
	case "checks", "publish", "review", "close":
		return pending
	default:
		return "queue"
	}
}

// laneTransient resolves one queue-turn read failure: a typed transient
// cause arms the head candidate's persisted backoff and leaves the turn
// empty (the lane simply stops reading the remote until the wait is due),
// while any other failure returns as before. The lane's read serves the
// step the head's chain is already armed for — a published head
// reconciling a lost publish read keeps the publish stage, never a
// relabel into "queue" that would lose the recovery step.
func (s *Server) laneTransient(ctx context.Context, pr p.Project, id string, d *decision, err error) error {
	if !p.IsTransient(err) {
		return err
	}
	kind := "queue"
	if d.Wait != nil && d.Wait.Kind != "" && d.Wait.Kind != "queue" {
		kind = d.Wait.Kind
	}
	return s.armWait(ctx, pr, p.Issue{ID: id}, d, kind, p.Diagnostic(err.Error()), proofUnknown)
}
