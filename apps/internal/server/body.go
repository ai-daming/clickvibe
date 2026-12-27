package server

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Only explicit human acceptance can change the Issue body. A Lead proposes
// a concrete correction bound to the issue version it read, the proposer sees
// before, after and reason, and the Server — the single writer — applies the
// confirmed proposal after verifying the version and reading the result back.
//
// proposal is the decision-ref state of one correction:
//   - ID is the proposal's own version token. Every confirmation binds to it
//     inside the server lock, so a proposal replaced on the same issue
//     version can never be adopted through an older entry (old buttons and
//     stale views refuse).
//   - Question/Waiting link the ask that carried the proposal to the
//     needs_input hold it created, so rejecting or voiding releases exactly
//     that wait — never an unrelated hold.
//   - Status ""  — open, awaiting the proposer's decision;
//   - Status "applying" — an external body write is in flight or its outcome
//     is unresolved. The next explicit confirmation reads the actual body
//     first and finishes idempotently; it never rewrites blindly. A stale
//     proposal (the body moved after it was bound) is voided, never applied.
type proposal struct {
	Session  string    `json:"session,omitempty"` // non-secret identity of the proposing Lead run
	Title    string    `json:"title"`
	Body     string    `json:"body"`
	Reason   string    `json:"reason,omitempty"`
	Base     string    `json:"base"`               // issue digest the proposal is bound to
	ID       string    `json:"id"`                 // proposal version token decisions bind to
	Status   string    `json:"status,omitempty"`   // "", "applying"
	Question string    `json:"question,omitempty"` // ask request that carried this proposal
	Waiting  bool      `json:"waiting,omitempty"`  // the needs_input hold waits on this ask
	At       time.Time `json:"at"`
}

func itemProposal(d *decision) *p.Proposal {
	if d.Proposal == nil {
		return nil
	}
	return &p.Proposal{Title: d.Proposal.Title, Body: d.Proposal.Body, Reason: d.Proposal.Reason, Digest: d.Proposal.Base, ID: d.Proposal.ID}
}

// proposalAnnounce renders the complete before, after and reason for the
// public thread. Channels deliver it in full (Feishu segments long text)
// before any confirmation card, so a decision is never made from a truncated
// proposal or a pointer at the current content.
func proposalAnnounce(id string, current p.Issue, prop *proposal) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Lead 提议修改工单正文，等待原提出人在飞书卡片或 Web 工单中明确确认；普通回复不构成确认。\n\n【正文修改提案 %s】\n", id)
	if prop.Reason != "" {
		fmt.Fprintf(&b, "原因：%s\n", prop.Reason)
	}
	fmt.Fprintf(&b, "修改前标题：%s\n修改前正文：\n%s\n\n修改后标题：%s\n修改后正文：\n%s\n", current.Title, current.Body, prop.Title, prop.Body)
	return b.String()
}

// proposeBody records the current Lead's body correction on its claim. The
// proposal must match the issue's live digest: a Lead working from an older
// body proposes against the version it actually saw, never against the claim
// it holds. An in-flight write is never replaced, and a closed issue — which
// can never take another body write — accepts no proposal at all.
func (s *Server) proposeBody(ctx context.Context, key string, prop p.Proposal) error {
	j, unlock, err := s.locked(ctx, key)
	if err != nil {
		return err
	}
	defer unlock()
	title, body := strings.TrimSpace(prop.Title), strings.TrimSpace(prop.Body)
	if err := dialog.ValidateIssueDraft(title, body); err != nil {
		return err
	}
	pr := j.Project
	fresh, err := s.hosts[pr.Name].Get(ctx, j.Issue.ID)
	if err != nil {
		return err
	}
	if fresh.Closed {
		return errors.New("工单已关闭，不再接受正文修改提案")
	}
	if digest(fresh) != prop.Digest {
		return errors.New("proposal is bound to another issue version; read the current body and propose again")
	}
	d, err := readDecision(ctx, pr, j.Issue.ID)
	if err != nil {
		return err
	}
	if d.Proposal != nil && d.Proposal.Status == "applying" {
		return errors.New("an earlier body proposal is still being written; verify its result first")
	}
	// A newer Lead sends the ask identity with the proposal so a rejection
	// arriving before the ask is posted still binds that exact future wait.
	// Older callers omit it; linkProposalQuestion links the ask when posted.
	// A pre-supplied identity must be well formed and cannot claim a wait
	// another live ask already owns.
	question := strings.TrimSpace(prop.QuestionID)
	if question != "" {
		if !p.ValidID(question) {
			return errors.New("proposal question id is invalid")
		}
		if cur := s.currentWaitID(pr, j.Issue.ID, &d); cur == question {
			return errors.New("proposal question id already names a live wait")
		}
	}
	d.Proposal = &proposal{
		Session: p.RunSession(key), Title: title, Body: body, Reason: strings.TrimSpace(prop.Reason),
		Base: prop.Digest, ID: token(), Question: question, At: s.now().UTC(),
	}
	if err := d.save(ctx, pr, j.Issue.ID); err != nil {
		return err
	}
	it := s.item(pr.Name, fresh, d)
	// The token, not the issue digest, keys the announcement: a proposal
	// replaced on the same body version is announced again, never deduped.
	s.progressChanged(pr.Name, fresh, false)
	s.announce(key, "propose-"+d.Proposal.ID, it, proposalAnnounce(j.Issue.ID, fresh, d.Proposal))
	return nil
}

// decideBody applies or discards the open proposal on the proposer's explicit
// decision. Act has already bound the decision to the live proposal token
// inside the server lock; identity was checked by the channel entry (the Web
// conversation of the original proposer, the signed Feishu card of the
// original topic owner, or a caller the Server authenticated with its own
// management credentials).
func (s *Server) decideBody(ctx context.Context, pr p.Project, i p.Issue, d *decision, a p.Action) error {
	if a.Action == "reject_body" {
		return s.rejectBody(ctx, pr, i, d, a)
	}
	return s.adoptBody(ctx, pr, i, d, a)
}

// rejectBody discards the proposal. The body is untouched, so reviews,
// approvals and the recorded spec stay valid; the record comment carries
// the proposal's authenticated ask identity so it answers that exact
// question and wakes a live waiting team without closing a replacement
// question. Only the hold that waits on this proposal's own ask is released
// — an unrelated hold or a cancellation stays.
func (s *Server) rejectBody(ctx context.Context, pr p.Project, i p.Issue, d *decision, a p.Action) error {
	if d.Proposal.Status == "applying" {
		return s.refuseBodyApplying(a, "正文修改正在写入，请先核对写入结果再拒绝", "提案仍为 applying，正文未变更")
	}
	if i.Closed {
		// A closed or merged issue takes no more external writes: discard
		// the leftover proposal and report the actual state honestly.
		where := "已关闭"
		if d.Delivery != nil && d.Delivery.PR.Merged {
			where = "已合入交付"
		}
		detail := "正文修改提案未执行：工单" + where + "，正文保持不变，不再对外写入。"
		d.Proposal = nil
		if d.Hold == "" {
			d.Detail = detail
		}
		if e := d.save(ctx, pr, i.ID); e != nil {
			return s.auditFailure(a, e, "拒绝结果未持久化；正文未变更")
		}
		return s.refuseEffect(a, detail, "提案已清除，工单已关闭，正文未变更")
	}
	text := strings.TrimSpace(a.Text)
	if text == "" {
		text = "已拒绝正文修改提案，按当前正文继续。"
	}
	propQuestion := d.Proposal.Question
	if err := s.postComment(ctx, pr.Name, i.ID, p.Comment{Role: "user", Text: text,
		RequestID: a.RequestID, QuestionID: propQuestion}); err != nil {
		return s.auditFailure(a, err, "拒绝理由评论未确认；提案保留，正文未变更")
	}
	waiting := d.Proposal.Waiting
	d.Proposal = nil
	if waiting && d.Hold == "needs_input" {
		d.Hold, d.Detail = "", ""
		d.clearResult()
	}
	if err := d.save(ctx, pr, i.ID); err != nil {
		return s.auditFailure(a, err, "拒绝结果未持久化；正文未变更")
	}
	reason := strings.TrimSpace(a.Text)
	return s.auditAction(a, "accepted", reason, "正文修改提案已拒绝，正文未变更")
}

// adoptBody applies the proposal as the single writer. One attempt, then a
// read-back: an error whose effect landed is a success, and an unresolved
// outcome stays in the applying state for the next explicit confirmation.
// The issue `i` was read by Act under the same lock hold, so no second read
// is needed before the write.
func (s *Server) adoptBody(ctx context.Context, pr p.Project, i p.Issue, d *decision, a p.Action) error {
	h := s.hosts[pr.Name]
	editor, ok := h.(p.BodyEditor)
	if !ok {
		return s.refuseEffect(a, "project host cannot edit issue bodies", "未写入正文")
	}
	prop := *d.Proposal
	if i.Closed {
		// A merged or closed issue never takes another body write: refuse
		// the external write and report the actual delivery state honestly.
		where := "已关闭"
		if d.Delivery != nil && d.Delivery.PR.Merged {
			where = "已合入交付"
		}
		detail := "正文修改提案未执行：工单" + where + "，正文按当前记录保留，不再接受新的正文写入，也不会重新交付或再次合入。"
		d.Proposal = nil
		if d.Hold == "" {
			d.Detail = detail
		}
		if e := d.save(ctx, pr, i.ID); e != nil {
			return s.auditFailure(a, e, "采纳结果未持久化；正文未变更")
		}
		return s.refuseEffect(a, detail, "提案已清除，工单已关闭，正文未变更")
	}
	title, body := prop.Title, preserveRequestMarker(i.Body, prop.Body)
	if prop.Status == "applying" && bodyApplied(i, title, body) {
		// A previous attempt already landed (lost receipt or restart):
		// finish the bookkeeping without writing again. Checked before the
		// digest so a landed write is never mistaken for a foreign edit.
		if err := s.finishBody(ctx, pr, i, d, a); err != nil {
			if ae := s.auditAction(a, "applied", Safe(err), "正文已应用并回读确认；记录清理未完成"); ae != nil {
				return errors.Join(err, ae)
			}
			return err
		}
		return s.auditAction(a, "applied", "", "正文已是提案内容，确认完成，未重复写入")
	}
	if digest(i) != prop.Base {
		// The live body moved after the proposal was bound: the proposal is
		// void and the other edit stands. Nothing was written. The wait the
		// proposal created is released with it, and the thread record wakes
		// a live waiting team so no run parks on a dead question.
		waiting := d.Proposal.Waiting
		asked := d.Proposal.Question != ""
		d.Proposal = nil
		void := "正文修改提案已过期：确认前正文已有新的改动，提案作废，未写入任何修改。"
		if waiting && d.Hold == "needs_input" {
			d.Hold = ""
			d.clearResult()
			d.Detail = void
		} else if d.Hold == "" {
			d.Detail = void
		}
		if e := d.save(ctx, pr, i.ID); e != nil {
			return s.auditFailure(a, e, "过期提案清理未持久化；正文未变更")
		}
		effect := "提案已过期作废，正文未变更"
		if asked {
			if e := s.postComment(ctx, pr.Name, i.ID, p.Comment{Role: "user", Text: "正文修改提案已过期作废，请按当前正文继续。"}); e != nil {
				effect = "提案已过期作废，正文未变更；提醒评论发送失败：" + Safe(e)
				if ae := s.auditAction(a, "rejected", void, effect); ae != nil {
					return errors.Join(fmt.Errorf("提案已过期作废，但提醒评论发送失败：%s", Safe(e)), ae)
				}
				return fmt.Errorf("提案已过期作废，但提醒评论发送失败：%s", Safe(e))
			}
		}
		if ae := s.auditAction(a, "rejected", void, effect); ae != nil {
			return ae
		}
		return &bodyConflictErr{err: errors.New("提案已过期：确认前正文已被更新，未写入任何修改")}
	}
	if d.Proposal.Status != "applying" {
		d.Proposal.Status = "applying"
		if e := d.save(ctx, pr, i.ID); e != nil {
			return s.auditFailure(a, e, "提案状态未持久化；未写入正文")
		}
	}
	// The human instruction is durable before the external write: a lost
	// receipt or crash after this point still leaves the decision recorded,
	// and the follow-up outcome record shows the verified result.
	if e := s.auditAction(a, "accepted", "", "正文修改已受理，正在写入并等待回读确认"); e != nil {
		return e
	}
	writeErr := func() error {
		_, err := editor.UpdateBody(ctx, i.ID, title, body)
		return err
	}()
	fresh, err := h.Get(ctx, i.ID)
	if err != nil {
		res := uncertainBody(pr, i, d, err)
		if ae := s.auditAction(a, "unknown", Safe(err), "正文写入结果未确认；再次确认先核对实际正文，不盲目重写"); ae != nil {
			return errors.Join(res, ae)
		}
		return res
	}
	if !bodyApplied(fresh, title, body) {
		cause := errors.New("body edit not confirmed by read-back")
		if writeErr != nil {
			cause = writeErr
		}
		res := uncertainBody(pr, i, d, cause)
		if ae := s.auditAction(a, "unknown", Safe(cause), "正文写入结果未确认；再次确认先核对实际正文，不盲目重写"); ae != nil {
			return errors.Join(res, ae)
		}
		return res
	}
	if err := s.finishBody(ctx, pr, i, d, a); err != nil {
		if ae := s.auditAction(a, "applied", Safe(err), "正文已更新并回读确认；记录清理未完成"); ae != nil {
			return errors.Join(err, ae)
		}
		return err
	}
	return s.auditAction(a, "applied", "", "正文已更新并回读确认，提案已清理")
}

// uncertainBody keeps the proposal in its applying state with a bounded,
// single-line cause. Nothing is rewritten here; the next explicit
// confirmation reads the actual body and only then completes or re-applies.
func uncertainBody(pr p.Project, i p.Issue, d *decision, cause error) error {
	if d.Proposal != nil {
		d.Proposal.Status = "applying"
	}
	d.Detail = "正文修改正在核对：" + Safe(cause)
	if e := d.save(context.Background(), pr, i.ID); e != nil {
		return errors.Join(e, cause)
	}
	return fmt.Errorf("正文修改写入结果未确认（%s），请稍后重新确认以核对实际结果，不会盲目重写", Safe(cause))
}

// finishBody records the adoption on the thread, clears the proposal and
// invalidates everything bound to the old body. The comment is a user
// comment so a live waiting team wakes on it.
func (s *Server) finishBody(ctx context.Context, pr p.Project, i p.Issue, d *decision, a p.Action) error {
	// The body is already updated: a failed record comment must never
	// resurrect the proposal or invite a second write.
	err := s.postComment(ctx, pr.Name, i.ID, p.Comment{Role: "user", Text: "已确认采纳正文修改提案，工单正文已更新。", RequestID: a.RequestID})
	waiting := d.Proposal.Waiting
	d.Proposal = nil
	switch {
	case d.Delivery != nil && !d.Delivery.PR.Merged:
		// Reviews, approvals and the delivered plan were bound to the old
		// body; they no longer apply. The round's facts are kept for the
		// next claim, which re-checks against the new body.
		keepRound(d, "正文已按原提出人确认更新，上一轮候选与审查基于旧正文。")
		d.Delivery = nil
		d.Hold = ""
		d.clearResult()
		d.Detail = "正文已按原提出人确认更新，需对照新正文重新检查、评审并送审。"
	case waiting && d.Hold == "needs_input":
		d.Hold, d.Detail = "", ""
		d.clearResult()
	case d.Hold == "":
		d.Detail = ""
	}
	if e := d.save(ctx, pr, i.ID); e != nil {
		return errors.Join(err, e)
	}
	return err
}

// requestMarkerPattern matches the create-time idempotency marker the Server
// appends to GitHub issue bodies.
var requestMarkerPattern = regexp.MustCompile(`<!--\s*clickvibe:request:[^<>\n]+?-->`)

// preserveRequestMarker carries the create-time idempotency marker into the
// proposed body: a confirmed correction replaces the content, never the
// issue's provenance. Any marker text inside the proposal is stripped first,
// so a proposal can neither replace the original marker nor forge one.
func preserveRequestMarker(current, proposed string) string {
	cleaned := strings.TrimSpace(requestMarkerPattern.ReplaceAllString(proposed, ""))
	if m := requestMarkerPattern.FindString(current); m != "" {
		return cleaned + "\n\n" + m
	}
	return cleaned
}

// bodyApplied reports whether the host's current issue already carries the
// proposed title and body.
func bodyApplied(got p.Issue, title, body string) bool {
	return strings.TrimSpace(got.Title) == strings.TrimSpace(title) &&
		strings.TrimSpace(got.Body) == strings.TrimSpace(body)
}
