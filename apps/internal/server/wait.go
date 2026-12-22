package server

// The persisted auto-wait. A typed transient external failure — the merge
// gate's own reads rate-limited, hosted CI still running, a lost recovery
// read, the model service out of temporary quota — does not fail the
// delivery chain and never manufactures a human to-do: it arms a backoff
// on the decision record, which is the single persisted state a restarted
// Server rebuilds. While the wait runs, the issue's claim stays released
// and its lane position keeps the order; the pass that finds the wait due
// re-drives exactly the interrupted step, whose own reads re-verify the
// remote truth before anything writes. Past the recovery window the issue
// pauses for a human — the resume re-enters the same chain from its
// recorded receipts.
//
// One delivery chain has one budget. Failures of different interrupted
// steps — a claim read, then a model outage, then a lost reconciliation
// read — accumulate in the same chain: only a stage that genuinely
// completed (a write the reads confirmed, a delivery step that advanced)
// opens the next segment with a fresh count and window. A chain that
// merely changes which step it lost can never evade the bound.

import (
	"context"
	"fmt"
	"strconv"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The recovery window: at most maxWaitCount automatic retries, and never
// longer than maxWaitWindow from the first failure of the chain. A chain
// that exhausts either bound pauses for a human instead of looping.
const (
	maxWaitCount          = 6
	maxWaitWindow         = time.Hour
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
	Kind          string    `json:"kind"` // checks, merge, publish, review, remote, claim, queue, model
	Reason        string    `json:"reason,omitempty"`
	Count         int       `json:"count"`
	First         time.Time `json:"first"`
	Next          time.Time `json:"next"`
	ExplicitUntil time.Time `json:"explicit_until,omitempty"`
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
	// rather than a genuine hosted-CI pending verdict. The schedule is
	// identical — the same kind, the same backoff — only the user-facing
	// line differs: an external fault must not read as a normal CI wait.
	// Records persisted before the field existed keep the CI wording.
	Fault bool `json:"fault,omitempty"`
	// Progress stamps that a delivery stage genuinely completed since the
	// last armed failure — a write the reads confirmed. The next failure of
	// a different interrupted step then opens a fresh segment: the completed
	// stage never passes its spent window or count to the next one.
	Progress bool `json:"progress,omitempty"`
	// Approval marks a checks-kind wait that guards a human approval gate:
	// the candidate waits for the hosted CI to pass before anyone is asked
	// to approve, so the user-facing line names the approval next instead
	// of the automatic merge.
	Approval bool `json:"approval,omitempty"`
}

// waitBackoff is the delay before retry number n. Every first retry waits
// the base delay — the failure was just observed live, so even the
// hosted-CI wait never re-drives in the same breath — and each further
// retry doubles, bounded at sixteen minutes. A hosted-CI wait keeps a
// tighter schedule: regular CI finishes within a couple of minutes, so a
// missed poll must not stretch the next re-drive to minutes of idle wait
// the CI did not need; the cap keeps it at most two minutes between
// checks while the recovery window still bounds the whole chain.
func waitBackoff(n int, kind string) time.Duration {
	if n <= 1 {
		return 30 * time.Second
	}
	d := time.Duration(1<<uint(n-1)) * 30 * time.Second
	ceiling := 16 * time.Minute
	if kind == "checks" {
		ceiling = 2 * time.Minute
	}
	if d > ceiling {
		d = ceiling
	}
	return d
}

// tailWithin collapses and redacts s to the reason's budget: the tail
// stays, because a long failure log carries its real root cause at the
// very end.
func tailWithin(s string, budget int) string {
	if r := []rune(s); len(r) > budget {
		return "…" + string(r[len(r)-budget:])
	}
	return s
}

// waitLine renders the queryable wait state for one user-facing line: why,
// which attempt, and that no human action is needed. It embeds no clock
// time: a bare time string formatted in the host's timezone reads as the
// user's local time and has misled East-eight-zone users by eight hours.
// The absolute next retry moment is carried structurally on Item.WaitNext
// and rendered by Reply in the display zone. The line is composed inside
// the diagnostic budget, so the Item rendering never cuts the tail cause a
// second time.
func waitLine(w *extWait) string {
	head := "外部服务暂时不可用，正在自动退避重试，暂无需人工介入（第 " + strconv.Itoa(w.Count) + " 次）："
	// A checks-kind wait is a normal hosted-CI wait only when it was armed
	// from a genuine pending verdict; one armed by a transient external
	// read failure (Fault) keeps the same schedule but shows the fault
	// wording, so a lost GitHub read never masquerades as healthy CI.
	if w.Kind == "checks" && !w.Fault {
		head = "正在等待 CI 检查完成，通过后自动合入，无需人工介入（第 " + strconv.Itoa(w.Count) + " 次复检）："
		if w.Approval {
			head = "正在等待 CI 检查完成，通过后将进入人工审批，无需人工介入（第 " + strconv.Itoa(w.Count) + " 次复检）："
		}
	}
	// The cause the user reads is the short Chinese summary when the stored
	// redacted diagnostic matches a common transient wording — a long raw
	// English error beside an automatic-retry sentence reads as a request
	// for manual action. An unmatched cause keeps the stored diagnostic
	// verbatim. The raw reason stays untouched in the persisted wait record
	// and in the auditDelivery lines; only this display projection is
	// summarized.
	cause := p.TransientSummary(w.Reason)
	if cause == "" {
		cause = tailWithin(w.Reason, waitBudget-len([]rune(head)))
	}
	return head + cause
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
// either schedules the next automatic retry or, past the recovery window,
// pauses the issue for a human. The chain accumulates across interrupted
// steps: a failure of a different step continues the same chain — its
// count and spent time still bound it — unless the chain carries the
// Progress stamp of a genuinely completed stage, which opens the next
// segment with its own count and first-failure time. The decision record
// is the only write: a restarted Server resumes the same schedule from it.
func (s *Server) armWait(ctx context.Context, pr p.Project, i p.Issue, d *decision, kind, reason string, proof writeProof) error {
	// Every arm through here is a transient external failure of the
	// interrupted step; a checks kind it produces is a fault, never a
	// genuine pending verdict.
	return s.armWaitUntil(ctx, pr, i, d, kind, reason, proof, time.Time{}, kind == "checks", false)
}

// armCIWait arms the one genuine hosted-CI wait: the merge gate's own
// pre-merge read served a pending verdict, the merge was never issued, and
// the backoff only re-reads the gate. Same kind and schedule as a faulted
// checks wait; only the user-facing line presents it as normal CI.
func (s *Server) armCIWait(ctx context.Context, pr p.Project, i p.Issue, d *decision, reason string) error {
	return s.armWaitUntil(ctx, pr, i, d, "checks", reason, proofPreWrite, time.Time{}, false, false)
}

// armCIApprovalWait arms the pre-approval hosted-CI wait of a manual
// candidate: the same schedule and kind, but the user-facing line names
// the approval that follows the pass instead of the automatic merge.
func (s *Server) armCIApprovalWait(ctx context.Context, pr p.Project, i p.Issue, d *decision, reason string) error {
	return s.armWaitUntil(ctx, pr, i, d, "checks", reason, proofUnknown, time.Time{}, false, true)
}

func (s *Server) armWaitUntil(ctx context.Context, pr p.Project, i p.Issue, d *decision, kind, reason string, proof writeProof, retryAt time.Time, fault, approval bool) error {
	now := s.now().UTC()
	w := d.Wait
	switch {
	case w == nil, w.Progress:
		// A first failure, or the first failure after a completed stage:
		// both open a fresh chain.
		w = &extWait{Kind: kind, First: now, Rewrite: proof == proofPreWrite, Approval: approval}
	case proof == proofPreWrite:
		w.Rewrite = true
	case proof == proofWritten:
		w.Rewrite = false
	}
	if approval {
		w.Approval = true
	}
	w.Progress = false
	w.Kind, w.Reason = kind, reason
	w.Fault = fault
	w.Count++
	if !retryAt.IsZero() && retryAt.After(now) && retryAt.Sub(now) <= maxExplicitWaitWindow {
		next := retryAt.Add(retryAtBuffer).UTC()
		if w.Count > maxWaitCount || next.Sub(w.First) > maxExplicitWaitWindow+time.Minute {
			return s.pauseWait(ctx, pr, i, d, w)
		}
		w.Next = next
		w.ExplicitUntil = next
		d.Wait = w
		d.Detail = waitLine(w)
		s.auditDelivery(pr, i, d, kind, attemptWaiting, "第 "+strconv.Itoa(w.Count)+" 次等待，将于 "+next.In(p.DisplayZone).Format("2006-01-02 15:04:05 -07:00")+" 继续："+reason)
		return d.save(ctx, pr, i.ID)
	}
	w.ExplicitUntil = time.Time{}
	if w.Count > maxWaitCount || now.Sub(w.First)+waitBackoff(w.Count, kind) > maxWaitWindow {
		return s.pauseWait(ctx, pr, i, d, w)
	}
	w.Next = now.Add(waitBackoff(w.Count, kind))
	d.Wait = w
	d.Detail = waitLine(w)
	switch proof {
	case proofPreWrite:
		reason = "前置读取失败，写入未发出：" + reason
	case proofWritten:
		reason = "写入已发出，回执未确认：" + reason
	}
	s.auditDelivery(pr, i, d, kind, attemptWaiting, "第 "+strconv.Itoa(w.Count)+" 次自动退避，将于 "+w.Next.In(p.DisplayZone).Format("2006-01-02 15:04:05 -07:00")+" 重试："+reason)
	return d.save(ctx, pr, i.ID)
}

// waitSpent reports whether a due wait has exhausted the recovery window:
// the pass must stop the line before it re-drives — a re-drive past the
// window could write outward before the next observed failure's armWait
// ever paused it.
func waitSpent(d *decision, now time.Time) bool {
	if d.Wait == nil || now.Before(d.Wait.Next) {
		return false
	}
	if !d.Wait.ExplicitUntil.IsZero() {
		return now.Sub(d.Wait.First) > maxExplicitWaitWindow+time.Minute
	}
	return now.Sub(d.Wait.First) > maxWaitWindow
}

// pauseWait converts an exhausted wait into the graceful stop: the lane
// position is released (the queue and the Runner slots run on), the issue
// holds for a human, and the delivery receipts stay recorded — the resume
// re-enters the chain from them, never rewriting a write that the reads
// show as done.
func (s *Server) pauseWait(ctx context.Context, pr p.Project, i p.Issue, d *decision, w *extWait) error {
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
	head := fmt.Sprintf("自动等待 %d 次后仍未恢复，已暂停等待人工处理：", w.Count)
	tail := "可通过恢复入口继续（系统会先核对实际远端状态再继续交付链，不重复已完成的写入），或取消任务。"
	d.Detail = head + tailWithin(w.Reason, waitBudget-len([]rune(head))-len([]rune(tail))) + tail
	s.auditDelivery(pr, i, d, w.Kind, attemptPaused, d.Detail)
	return d.save(ctx, pr, i.ID)
}

// waiting reports whether the decision's persisted backoff still holds at
// this moment.
func waiting(d *decision, now time.Time) bool {
	return d.Wait != nil && now.Before(d.Wait.Next)
}

// autoWaiting reports whether the decision carries an automatic wait that
// must present itself as such: running, or already due but not yet
// re-scheduled. A human pause keeps its spent wait record for the
// diagnostics, so the two genuine human holds are excluded here — they
// must never be masked into an automatic wait.
func autoWaiting(d *decision) bool {
	return d.Wait != nil && d.Hold != "paused" && d.Hold != "cancelled"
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
