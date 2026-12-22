package team

// Job-level unattended-run hard stops. A single job that stops converging —
// consecutive formal reviews without an approval, consecutive design resets
// without a settling review, or an active-work budget that ran out — must
// pause for a human decision instead of burning the night quota: the run
// ends with a structured stop summary as a needs_input result, which the
// Server turns into a human-decision hold while the Runner's team process
// exits and frees its concurrency slot. The counters are independent by
// design: invitation records, consult opinions and environmental waits
// never advance them; the review streak resets only when an independent
// review unit ends approved, and the reset streak truncates only when a
// formal review settles the standing resets.

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Safe defaults for the unattended-run guardrails. Every threshold is
// configurable at the node level (runner.json models) and the job-level
// breakers also per project; zero keeps the default — except max_run_seconds,
// where zero (unset or explicit) means no total-run limit and the convergence
// breakers plus the member watchdog do the stopping — and a negative value is
// rejected when the configuration loads.
const (
	defMaxReviews = 4
	defMaxResets  = 2
	defNoProgress = 5 * time.Minute
	defRotateKB   = 128
)

// guard is the resolved set of hard-stop thresholds for one run.
type guard struct {
	maxRun                time.Duration // total active work per job, human waits excluded
	maxReviews, maxResets int           // consecutive formal non-approvals / consecutive resets
	noProgress            time.Duration // member watchdog: silent model session bound
	rotateBytes           int           // member prompt size that rotates its chat history
}

// resolveGuard applies the safe defaults, then the node-level values, then
// the project overrides for the job-level breakers. The watchdog and
// rotation thresholds govern member processes on this node, so they stay
// node-level.
func resolveGuard(pr *protocol.Guardrails, m protocol.Models) guard {
	g := guard{
		maxRun:      secondsOrDefault(m.MaxRunSeconds, 0), // 0 = no total-run limit
		maxReviews:  countOrDefault(m.MaxConsecReviews, defMaxReviews),
		maxResets:   countOrDefault(m.MaxConsecResets, defMaxResets),
		noProgress:  secondsOrDefault(m.NoProgressSeconds, defNoProgress),
		rotateBytes: countOrDefault(m.RotateContextKB, defRotateKB) << 10,
	}
	if pr != nil {
		if pr.MaxRunSeconds > 0 {
			g.maxRun = time.Duration(pr.MaxRunSeconds) * time.Second
		}
		if pr.MaxConsecReviews > 0 {
			g.maxReviews = pr.MaxConsecReviews
		}
		if pr.MaxConsecResets > 0 {
			g.maxResets = pr.MaxConsecResets
		}
	}
	return g
}

func secondsOrDefault(v int, def time.Duration) time.Duration {
	if v <= 0 {
		return def
	}
	return time.Duration(v) * time.Second
}

func countOrDefault(v, def int) int {
	if v <= 0 {
		return def
	}
	return v
}

// timeBudget accumulates the time a job actively works. Human waits are
// excluded: the run pauses the clock for the whole needs_input wait, so an
// overnight wait for an answer cannot consume the budget. The budget timer
// goroutine reads it while the run goroutine pauses and resumes, so every
// access takes the lock; a pause or resume wakes the timer through the
// coalescing channel so it re-arms for the exact unused remainder.
// Local time.Now samples and Go timers use the monotonic, suspend-excluding
// clock on macOS and Linux. Never convert them to UTC before computing a duration.
type timeBudget struct {
	mu       sync.Mutex
	start    time.Time
	pausedAt time.Time
	paused   time.Duration
	wake     chan struct{}
}

// notify pokes the budget timer: the buffered channel coalesces bursts, and
// a nil channel (a bare timeBudget in a unit test) simply drops the poke.
func (b *timeBudget) notify() {
	if b.wake == nil {
		return
	}
	select {
	case b.wake <- struct{}{}:
	default:
	}
}

func (b *timeBudget) pause(now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.pausedAt.IsZero() {
		b.pausedAt = now
	}
	b.notify()
}

func (b *timeBudget) resume(now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.pausedAt.IsZero() {
		b.paused += now.Sub(b.pausedAt)
		b.pausedAt = time.Time{}
	}
	b.notify()
}

func (b *timeBudget) used(now time.Time) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	used := now.Sub(b.start) - b.paused
	if !b.pausedAt.IsZero() {
		used -= now.Sub(b.pausedAt)
	}
	if used < 0 {
		used = 0
	}
	return used
}

// remaining reports how long the active-work clock may still run before
// the limit is reached, and whether the clock is paused right now. The
// caller disarms its timer while paused — a human wait is not active work
// — and arms it for exactly the reported remainder otherwise, so the bound
// is reached on the dot.
func (b *timeBudget) remaining(now time.Time, limit time.Duration) (time.Duration, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	paused := !b.pausedAt.IsZero()
	used := now.Sub(b.start) - b.paused
	if paused {
		used -= now.Sub(b.pausedAt)
	}
	if used < 0 {
		used = 0
	}
	rem := limit - used
	if rem < 0 {
		rem = 0
	}
	return rem, paused
}

// haltReason is one fired breaker: its kind picks the suggested options,
// the detail states the trigger with the counter that crossed its bound.
type haltReason struct {
	kind, detail string
}

// consecNoApprove counts the tail of independent review units that did not
// end approved — units, not conclusions: the reviewers of one invitation
// judged the same snapshot together, so two rejections in one batch are one
// rejected round, and a co-member's approval cannot offset a rejection —
// such a unit counts exactly once. Consult opinions never gate: a
// consult-only unit is skipped entirely, and consult conclusions inside a
// unit do not influence its verdict. A unit that deals with nothing but
// design resets is a reset round, not a review round — it advances the
// reset breaker, never this one — so the two hard stops cannot trigger
// each other. Only a unit every formal member approved resets the streak.
func consecNoApprove(rounds []protocol.Review) int {
	n := 0
	for _, unit := range protocol.ReviewUnits(rounds) {
		formal := protocol.Gating(unit)
		if len(formal) == 0 {
			continue // a consult-only unit gates nothing
		}
		rejected, approved := false, false
		stated, resetOnly := 0, true
		for _, r := range formal {
			for _, f := range r.Findings {
				stated++
				if f.Severity != protocol.SeverityReset {
					resetOnly = false
				}
			}
			switch r.Decision {
			case "changes", "wait":
				rejected = true
			case "approve":
				approved = true
			}
		}
		if rejected {
			if !(resetOnly && stated > 0) {
				n++
			}
		} else if approved {
			n = 0
		}
	}
	return n
}

// consecResets counts the independent review rounds the history holds that
// left a design reset newly standing — the rounds a delivery gate would
// still refuse to publish over. One round counts once, however many resets
// it opened and whichever of one invitation's reviewers raised them; a
// record that only restates the standing resets' state — the Lead's
// progress note, a reviewer holding one open — opens nothing and is never
// counted again; and a round whose settlement the replay holds removes its
// reset from the count. The standing set is the protocol's own replay, so
// the breaker and the delivery gate read one history and can never diverge
// over a stale conclusion.
func consecResets(rounds []protocol.Review) int {
	standing := func(rs []protocol.Review) map[string]bool {
		m := map[string]bool{}
		for _, id := range protocol.StandingResets(rs) {
			m[id] = true
		}
		return m
	}
	opener := map[string]int{} // standing reset id → the unit that opened it
	var done []protocol.Review
	for i, unit := range protocol.ReviewUnits(protocol.Gating(rounds)) {
		done = append(done, unit...)
		now := standing(done)
		for id := range opener {
			if !now[id] {
				delete(opener, id) // settled — its round stops counting
			}
		}
		for id := range now {
			if _, ok := opener[id]; !ok {
				opener[id] = i // this round opened the reset, once
			}
		}
	}
	units := map[int]bool{}
	for _, i := range opener {
		units[i] = true
	}
	return len(units)
}

func decisionName(d string) string {
	switch d {
	case "approve":
		return "评审通过"
	case "changes":
		return "要求修改"
	case "wait":
		return "等待证据"
	case protocol.DecisionReset:
		return "设计重置"
	case protocol.DecisionInvite:
		return "评审邀请"
	}
	return d
}

// watchBudget cancels the run's budget context the moment the active-work
// clock reaches its bound. It arms a timer for exactly the unused budget —
// the breaker fires at the configured bound, with no polling gap a late
// delivery could slip through — and re-arms on every pause and resume of a
// human wait, which the clock signals through its wake channel; a pause
// disarms the timer, so an overnight wait for an answer neither consumes
// the budget nor fires mid-wait. Expiry trips the budget breaker and
// cancels, and a breaker some other counter already fired is honored the
// same way when the timer reads it; between turns the run's own loop-top
// haltPending check stops the job. The watcher never outlives the run's
// context.
func (t *team) watchBudget(ctx context.Context, cancel context.CancelFunc, done chan<- struct{}) {
	defer close(done)
	timer := time.NewTimer(0)
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	defer timer.Stop()
	arm := func() bool { // reports whether a breaker has fired and the watcher must exit
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		rem, paused := t.budget.remaining(time.Now(), t.guard.maxRun)
		if t.guard.maxRun <= 0 || paused {
			return false
		}
		if rem <= 0 {
			return t.haltPending() != nil // the budget is spent: trip it now
		}
		timer.Reset(rem)
		return false
	}
	if arm() {
		cancel()
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.budget.wake:
			if arm() {
				cancel()
				return
			}
		case <-timer.C:
			if arm() {
				cancel()
				return
			}
		}
	}
}

// haltPending reports the fired breaker, if any, and trips the budget
// breaker when the accumulated active work has reached its bound. The Run
// goroutine calls it at the loop top and the budget timer calls it on
// expiry, so the halt state and the budget clock are both guarded.
func (t *team) haltPending() *haltReason {
	if h := t.firedHalt(); h != nil {
		return h
	}
	if t.guard.maxRun > 0 {
		if used := t.budget.used(time.Now()); used >= t.guard.maxRun {
			t.mu.Lock()
			if t.halt == nil {
				t.halt = &haltReason{kind: "budget", detail: fmt.Sprintf("工单活跃工作时长 %s 达到上限 %s（等待人工答复的时间不计入）", used.Round(time.Second), t.guard.maxRun)}
			}
			h := t.halt
			t.mu.Unlock()
			return h
		}
	}
	return nil
}

// firedHalt reports an already-fired breaker without tripping one, so a
// late reader (the run's deferred cleanup) cannot manufacture a halt the
// run never reached.
func (t *team) firedHalt() *haltReason {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.halt
}

// haltResult turns a fired breaker into the run's final result: a
// needs_input status the Server maps to a human-decision hold, with a
// structured summary naming the trigger, the current blocker, the open
// findings, the attempted path and the options a human has. The same
// summary lands in the execution log as a halt event.
func (t *team) haltResult(ctx context.Context, h *haltReason) (protocol.Result, error) {
	summary := t.haltSummary(h)
	if err := t.logf(ctx, "team", "system", "halt", "", oneLine(redactSecrets(summary))); err != nil {
		return protocol.Result{}, err
	}
	return protocol.Result{Status: "needs_input", Summary: summary}, nil
}

// haltSummary renders the structured stop summary. Every free-text section
// is sanitized and bounded on its own, so a hostile or oversized conclusion
// can neither leak a credential into the summary nor crowd the later
// sections and the suggested options out of it — the numbered options are
// the last thing the summary renders and are never truncated. The summary
// tells the human what already passed (resolved findings, prior approvals),
// what still blocks (titles in plain language, not bare tracker ids) and
// what they can decide, and a summary without any recorded review states
// that plainly instead of inventing progress.
func (t *team) haltSummary(h *haltReason) string {
	rounds := t.roundsSnapshot()
	// Only formal conclusions (a consult opinion or the Lead's invitation
	// record is neither) may name the current blocker.
	gating := protocol.Gating(rounds)
	open := protocol.UnresolvedGating(rounds, nil)
	var b strings.Builder
	// The trigger detail is typed internally — counters and durations only,
	// no recorded free text — so it is intrinsically bounded; the redaction
	// and cut stay as cheap defense in depth.
	fmt.Fprintf(&b, "工单已触发硬熔断，自动暂停转人工决策。\n触发原因：%s。\n", cutText(redactSecrets(h.detail), 400))
	fmt.Fprintf(&b, "已通过进展：%s\n", haltProgress(rounds, len(open)))
	if n := len(gating); n > 0 {
		last := gating[n-1]
		// The gate records carry no authoritative binding between this
		// conclusion and the candidate now on the table, so the line is
		// labelled as the latest formal review's context, not as a verdict
		// on the current candidate.
		fmt.Fprintf(&b, "当前卡点（最近一次正式评审结论，未绑定当前候选）：第 %d 轮（%s）：%s\n", last.Round, decisionName(last.Decision), cutText(redactSecrets(last.Message), 400))
	} else {
		b.WriteString("当前卡点：尚无正式评审记录；本工单还没有一次可交付的正式结论。\n")
	}
	if len(open) > 0 {
		fmt.Fprintf(&b, "未解阻塞：还有 %d 项未解决：%s\n", len(open), cutText(formatFindingsImpact(open), 600))
	} else {
		b.WriteString("未解阻塞：暂无未解的正式阻塞发现。\n")
	}
	if tried := haltTried(rounds); tried != "" {
		fmt.Fprintf(&b, "已尝试路径：%s\n", tried)
	} else {
		b.WriteString("已尝试路径：本工单还没有正式评审轮次。\n")
	}
	switch h.kind {
	case "reviews":
		b.WriteString("建议选项（回复编号；选 2 或 3 请同时附上具体要求或范围说明，回复后工单会重新领取）：\n" +
			"1. 按当前候选接受现状，授权系统按现有候选继续合规交付；\n" +
			"2. 给出补充要求或调整验收口径后继续修复（请附具体要求）；\n" +
			"3. 调整范围或取消本工单（请说明调整方式）。\n" +
			"注意：仅回复“继续”会重复同一僵局；人工裁决后系统仍按正式评审与审批门禁继续，不会跳过任何审查。")
	case "resets":
		b.WriteString("建议选项（回复编号；选 1 或 2 请同时附上具体裁决或约束说明，回复后工单会重新领取）：\n" +
			"1. 对设计方向给出人工裁决（请附裁决内容）；\n" +
			"2. 调整约束或范围后继续（请附具体调整）；\n" +
			"3. 授权在现有证据下继续（设计重置仍需正式评审解除）。\n" +
			"注意：仅回复“继续”会重复同一僵局；人工裁决后系统仍按正式评审与审批门禁继续，不会跳过任何审查。")
	default:
		b.WriteString("建议选项（回复编号；选 1 或 2 请同时附上具体说明，回复后工单会重新领取）：\n" +
			"1. 拆分或缩小工单范围后继续（请说明拆分或缩小方式）；\n" +
			"2. 延长本工单可用工作时长后继续（请说明延长多少）；\n" +
			"3. 取消本工单。\n" +
			"注意：仅回复“继续”不改变时长预算，会很快再次熔断；人工裁决后系统仍按正式评审与审批门禁继续，不会跳过任何审查。")
	}
	return strings.TrimSpace(b.String())
}

// haltProgress renders what already passed, distinguished from what the
// current candidate still blocks on: it counts the unique findings the
// ledger replay marks resolved or overturned (one finding counted once,
// however often it was judged) and the formal approval rounds as history.
// The gate records carry no authoritative binding between a conclusion and
// the candidate it judged (Gating includes specialist approvals, and Head
// or Digest cannot be checked against the candidate without I/O), so the
// latest formal conclusion is always stated as historical context and the
// summary explicitly says the current candidate's approval cannot be
// established from these records alone — neither from the latest round nor
// from historical approval totals. Without any formal review it says so
// rather than inventing progress.
func haltProgress(rounds []protocol.Review, open int) string {
	gating := protocol.Gating(rounds)
	if len(gating) == 0 {
		return "尚无正式评审记录，暂无可统计的通过或已解决进展。"
	}
	resolved := 0
	for _, f := range protocol.ReplayFindings(gating) {
		if f.Status == protocol.StatusResolved || f.Status == protocol.StatusOverturned {
			resolved++
		}
	}
	approvals := 0
	for _, r := range gating {
		if r.Decision == "approve" {
			approvals++
		}
	}
	last := gating[len(gating)-1]
	hist := fmt.Sprintf("最近一次正式结论是第 %d 轮「%s」，属历史轮次记录", last.Round, decisionName(last.Decision))
	bound := "仅凭这些记录无法确认当前候选是否已获正式通过"
	if resolved == 0 && approvals == 0 {
		return fmt.Sprintf("已有 %d 轮正式评审，暂无已解决发现，也还没有通过轮次；%s；%s。", len(gating), hist, bound)
	}
	return fmt.Sprintf("已有 %d 轮正式评审（历史通过 %d 轮）；累计 %d 项发现已解决或被推翻，当前仍有 %d 项未解阻塞；%s；%s。", len(gating), approvals, resolved, open, hist, bound)
}

// formatFindingsImpact renders the open findings title-first, with every
// free-text field — id, title and impact detail — redacted before any cut,
// so a credential planted in any of them can neither leak into the line nor
// survive a cut that would otherwise split it into a still-recognizable
// fragment. Each detail is bounded on its own, so a long or hostile detail
// cannot crowd the other findings' readable titles out of the line. It
// never reduces a finding to a bare tracker id.
func formatFindingsImpact(fs []protocol.Finding) string {
	parts := make([]string, len(fs))
	for i, f := range fs {
		name := strings.TrimSpace(redactSecrets(f.Title))
		if id := strings.TrimSpace(redactSecrets(f.ID)); id != "" {
			name = id + " " + name
		}
		if d := strings.TrimSpace(f.Detail); d != "" {
			name += "：影响 " + cutText(redactSecrets(d), 200)
		}
		parts[i] = name
	}
	return strings.Join(parts, "；")
}

// haltTried renders the last formal conclusions as the attempted path,
// oldest to newest, so the human sees what was already tried.
func haltTried(rounds []protocol.Review) string {
	var parts []string
	for _, r := range rounds {
		if r.Kind == protocol.KindConsult {
			continue
		}
		switch r.Decision {
		case "approve", "changes", "wait", protocol.DecisionReset:
			parts = append(parts, fmt.Sprintf("#%d %s", r.Round, decisionName(r.Decision)))
		}
	}
	if len(parts) > 5 {
		parts = parts[len(parts)-5:]
	}
	return strings.Join(parts, " → ")
}
