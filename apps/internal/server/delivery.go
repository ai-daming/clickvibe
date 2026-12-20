package server

import (
	"context"
	"errors"
	"fmt"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The target may advance between claim and review. Verify ancestry against
// the reviewed commit and compare it to the actual branch before publishing.
// Running project commands must not block heartbeats or other projects.
func (s *Server) Finish(ctx context.Context, key string, r p.Result) error {
	j, err := s.current(key, true)
	if err != nil {
		return err
	}
	// The whole delivery is one project's business: it holds only the
	// project lock, so a slow write never blocks other projects' claims,
	// heartbeats or deliveries.
	unlock := s.pl(j.Project.Name)
	unlock.Lock()
	defer unlock.Unlock()
	if _, err = s.current(key, true); err != nil {
		return err
	}
	if j.Queue != nil {
		return s.queueFinish(ctx, key, r)
	}
	if r.Status == "ready" {
		if e := validate(j, r); e != nil {
			return e
		}
		if e := verify(ctx, j.Project, r.Head, r.Review.Base); e != nil {
			return e
		}
		if len(j.Project.Checks) > 0 && strings.TrimSpace(r.Evidence) == "" {
			return errors.New("submission: missing required verification evidence")
		}
	}
	// The lease's project snapshot is the claim-time configuration: the
	// rules the server holds right now decide what may deliver. A project
	// dropped from the configuration leaves nothing to deliver into.
	pr, ok := s.projects[j.Project.Name]
	if !ok {
		return fmt.Errorf("submission: project %s is no longer configured", j.Project.Name)
	}
	i := j.Issue
	h := s.hosts[pr.Name]
	d, err := readDecision(ctx, pr, i.ID)
	if err != nil {
		return err
	}
	if d.Hold != "" {
		return ErrStale
	}
	// The delivered approval must be the conclusion this claim already
	// recorded: a structured round must be newer than the claim-time
	// snapshot and the latest one in the recorded history, and a legacy
	// approval must not publish over its still-open findings. Checked
	// before anything else touches the round.
	if r.Status == "ready" {
		if e := deliveredRound(&d, len(j.Rounds), r); e != nil {
			return e
		}
	}
	// While a body write is unresolved or a correction still awaits the
	// proposer's decision, the acceptance basis may be changing: a ready
	// candidate must not publish until the basis settles. A failure or
	// progress report may still pass. The proposer's confirm and reject
	// entries always decide an open proposal, so the pause is never permanent.
	fresh := i
	if r.Status == "ready" {
		var e error
		if fresh, e = h.Get(ctx, i.ID); e != nil {
			return e
		}
		if d.Proposal != nil {
			if d.Proposal.Status == "applying" {
				return errors.New("正文修改写入尚未核对完成，请先确认其结果再交付")
			}
			if liveProposal(&d, fresh) {
				return errors.New("正文修改提案待原提出人确认：请先在其确认入口接受或拒绝提案，再交付候选")
			}
			// Unbound or expired: the proposer already moved the body
			// elsewhere, so this proposal cannot decide the current basis
			// and must not block the delivery the new requirements asked for.
			d.Proposal = nil
		}
	}
	// A late human comment, including one posted directly on the host,
	// must not be silently overwritten by a result that never saw it.
	comments, err := teamComments(ctx, h, i.ID, d)
	if err != nil {
		return err
	}
	latest := p.Transcript(comments)
	if latest != j.Feedback && r.FeedbackDigest != p.FeedbackDigest(latest) {
		// A late comment must never be silently overwritten by a result that
		// never saw it — and the finished round's facts must not be lost
		// either: a ready round returns to the Lead with its candidate,
		// review conclusion, evidence and exact issue version kept as
		// context for the next claim, which also reads the unread comment.
		// The snapshot never revives the approval; delivering still requires
		// a live review bound to the round it judged.
		if r.Status == "ready" {
			reviewed, vErr := reviewedVersion(i.ID, r)
			if vErr != nil {
				reviewed = p.Issue{}
			}
			// The kept candidate must be a verifiable fact, not the result's
			// claim: read the task branch back before the round is recorded.
			// A branch that no longer holds the candidate is a conflict —
			// refuse with the bounded cause instead of snapshotting an
			// unverified head, exactly like the publish path below.
			if err := currentHead(ctx, pr, j.Branch, r.Head); err != nil {
				return err
			}
			// The returned round's conclusion joins the issue's review
			// history with its handoff facts.
			d.Rounds = appendRound(d.Rounds, r.Review)
			defer s.release(key, i, &d)
			d.Handoff = roundFromResult(r, reviewed, j.Issue, commentArrived)
			return s.returnToLead(ctx, pr, i, &d, commentArrived)
		}
		return s.release(key, i, &d)
	}
	if r.Status != "ready" {
		switch r.Status {
		case "failed", "needs_input", "no_changes":
		default:
			return errors.New("unknown execution result")
		}
		if r.Status == "needs_input" && d.Proposal != nil && d.Proposal.Status == "" && d.Proposal.Question != "" {
			// The run is ending on the ask that carried the proposal: the
			// needs_input hold now waits on that proposal, so deciding it
			// later releases exactly this wait.
			if _, started, question := s.ownership(pr.Name, i.ID); started && question == d.Proposal.Question {
				d.Proposal.Waiting = true
			}
		}
		d.Hold = "needs_input"
		d.Detail = r.Status + ": " + r.Summary
		if e := d.save(ctx, pr, i.ID); e != nil {
			return e
		}
		return s.release(key, i, &d)
	}
	if err := s.eligible(ctx, pr, fresh); err != nil {
		_ = s.release(key, fresh, &d)
		return fmt.Errorf("submission: %w", err)
	}
	base, e := h.Base(ctx)
	if e != nil {
		return e
	}
	// The delivered round must carry the exact issue version its review
	// judged, and that version must be the platform's current one. The
	// Server verifies the pairing instead of trusting it and never rewrites
	// a review onto a newer version: any drift returns the round to the
	// Lead with its facts preserved for the next claim.
	reviewed, e := reviewedVersion(i.ID, r)
	if e != nil {
		return e
	}
	bind := digest(fresh)
	if bind != r.Review.Digest {
		d.Rounds = appendRound(d.Rounds, r.Review)
		defer s.release(key, i, &d)
		d.Handoff = roundFromResult(r, reviewed, j.Issue, issueEdited)
		return s.returnToLead(ctx, pr, i, &d, issueEdited)
	}
	// The round is judged against the delivery rules the server holds now:
	// a lease claimed before a rule change never publishes evidence that
	// was gathered under the old ones. The round returns to the Lead with
	// its facts and re-runs under the new rules.
	if policy(pr) != policy(j.Project) {
		reason := "项目交付规则已变更，请按新规则重新执行检查和评审。"
		d.Rounds = appendRound(d.Rounds, r.Review)
		defer s.release(key, i, &d)
		d.Handoff = roundFromResult(r, reviewed, j.Issue, reason)
		return s.returnToLead(ctx, pr, i, &d, reason)
	}
	if base != r.Review.Base {
		// The target advanced past the reviewed baseline: instead of a full
		// model round, the candidate parks in the project's merge lane and
		// is mechanically re-verified on the latest baseline when its turn
		// comes. The facts stay verifiable in the recorded round, and the
		// read state this delivery verified is what the queue dispatch
		// compares later feedback against.
		feedback := p.FeedbackDigest(humanFeedback(comments))
		d.Rounds = appendRound(d.Rounds, r.Review)
		defer s.release(key, i, &d)
		return s.parkCandidate(ctx, pr, i, &d, j, r, base, feedback)
	}
	needsApproval, e := protected(ctx, pr, base, r.Head)
	if e != nil {
		return e
	}
	old, e := h.Lookup(ctx, i.ID, j.Branch)
	if e != nil {
		return e
	}
	if old.Merged || old.Closed {
		return errors.New("submission: existing PR closed externally")
	}
	if old.ID != j.PriorPR.ID || (old.Head != j.PriorPR.Head && old.Head != r.Head) {
		return errors.New("submission: PR head changed externally")
	}
	// The task branch itself must still hold the reviewed candidate: the
	// ancestry check above verifies commits, not the branch ref, and Publish
	// runs after these reads. The same ref check guards the later merge in
	// land — the two sit around different external writes.
	if err := currentHead(ctx, pr, j.Branch, r.Head); err != nil {
		return err
	}
	// An older client proves its review's issue version by digest only — no
	// carried body. It stays compatible while the platform still holds the
	// version the claim carried; once the body has moved, an unverified
	// pairing must not deliver: the Lead reads the current version, reviews
	// against it and delivers carrying that exact version.
	if reviewed.Title == "" && reviewed.Body == "" && r.Review.Digest != j.Digest {
		return errors.New("submission: the delivered result identifies its reviewed issue version by digest only and the claimed version has changed; reread the current issue, review against it and deliver carrying that exact version")
	}
	deliveredSpec, e := bindDeliveredSpec(&d, bind, r)
	if e != nil {
		return e
	}
	d.Delivery = &delivery{Policy: policy(pr), Review: r.Review, PR: p.PR{Branch: j.Branch, Head: r.Head, Base: base}, Evidence: r.Evidence, Spec: deliveredSpec, Summary: r.Summary, Pending: "publish", Authorized: !needsApproval, Manual: needsApproval, IssueTitle: fresh.Title, IssueBody: fresh.Body, FeedbackDigest: p.FeedbackDigest(humanFeedback(comments))}
	// The delivered round's review enters the issue's history next to the
	// conclusions recorded while the run was live. A result from an older
	// team carries no round number; the Server numbers it here.
	d.Rounds = appendRound(d.Rounds, r.Review)
	d.Hold = "needs_input"
	d.Detail = "Checking PR publication"
	if e := d.save(ctx, pr, i.ID); e != nil {
		return e
	}
	// Publish, the review record and the completion announcement describe
	// the platform's current version, never the copy the claim carried: a
	// correction adopted mid-run must not leak stale text outward.
	defer s.release(key, fresh, &d)
	published, e := h.Publish(ctx, fresh, j.Branch, r.Head, base, r.Summary)
	if errors.Is(e, p.ErrBaseChanged) {
		// The target moved before the record landed: the same candidate
		// parks in the merge lane for one mechanical re-verification.
		return s.parkDelivery(ctx, pr, i, &d, "发布时目标分支已推进，候选需要按序重验。", true)
	}
	if e != nil {
		actual, readErr := h.Lookup(ctx, i.ID, j.Branch)
		if readErr != nil || actual.ID == "" || actual.Head != r.Head || actual.Merged {
			return s.uncertain(pr, i, &d, e)
		}
		published = actual
	}
	return s.review(ctx, pr, fresh, &d, published)
}

func freshTitle(i p.Issue, r p.Result) string {
	if r.IssueTitle != "" {
		return r.IssueTitle
	}
	return i.Title
}

func freshBody(i p.Issue, r p.Result) string {
	if r.IssueBody != "" {
		return r.IssueBody
	}
	return i.Body
}

// bindDeliveredSpec applies the delivery-time plan rules of a ready round
// to the decision, shared by the direct and lane-parked delivery paths.
func bindDeliveredSpec(d *decision, bind string, r p.Result) (string, error) {
	deliveredSpec := ""
	if r.Spec != "" {
		deliveredSpec = strings.TrimSpace(r.Spec)
		if d.Spec != "" && d.SpecDigest == r.Review.Digest && deliveredSpec != d.Spec {
			return "", errors.New("submission: the delivered plan does not match the plan recorded for the reviewed issue version; the recorded plan stays authoritative — request review carrying the recorded plan, or record the corrected plan first and review again")
		}
		if d.Spec != "" && d.SpecDigest != r.Review.Digest && deliveredSpec == d.Spec {
			return "", errors.New("submission: the delivered plan is the record bound to an earlier issue version and the body has moved; a plan must not be silently rebound — record the plan for the current version through the spec entry, then deliver")
		}
		d.Spec, d.SpecDigest = deliveredSpec, bind
	} else if d.Spec != "" && d.SpecDigest == r.Review.Digest {
		return "", errors.New("submission: the delivered result drops the plan recorded for the reviewed issue version; the recorded plan stays authoritative — request review carrying the recorded plan")
	}
	return deliveredSpec, nil
}

func validate(j p.Job, r p.Result) error {
	v := r.Review
	if v.Decision != "approve" || v.Digest == "" || v.Base == "" || v.Head != r.Head || strings.TrimSpace(v.Message) == "" {
		return errors.New("submission: need independent approval for exact candidate, base and issue")
	}
	// The review's issue version is checked against the platform's current
	// state after the fresh read below, so an edit after the claim never
	// passes silently and a review never gets rewritten onto a newer version.
	if j.Project.RequireSpec && strings.TrimSpace(r.Spec) == "" {
		return errors.New("submission: required spec missing")
	}
	return nil
}
func currentHead(ctx context.Context, pr p.Project, b, h string) error {
	actual, e := git(ctx, pr.Path, nil, "rev-parse", "--verify", "refs/heads/"+b)
	if e != nil {
		return e
	}
	if actual != h {
		return errors.New("candidate branch changed")
	}
	return nil
}
func (s *Server) uncertain(pr p.Project, i p.Issue, d *decision, cause error) error {
	d.Hold = "needs_input"
	d.Detail = d.Delivery.Pending + ": " + Safe(cause)
	if e := d.save(context.Background(), pr, i.ID); e != nil {
		return errors.Join(e, cause)
	}
	return fmt.Errorf("delivery %s: %w", d.Delivery.Pending, cause)
}
func (s *Server) review(ctx context.Context, pr p.Project, i p.Issue, d *decision, actual p.PR) error {
	x := d.Delivery
	if actual.ID == "" || actual.Head != x.PR.Head || actual.Merged || actual.Closed || actual.Branch != x.PR.Branch {
		return s.uncertain(pr, i, d, errors.New("unexpected published candidate"))
	}
	// The publish verified one exact base; the live lookup's base names the
	// target as it stands now and never replaces it. The exact PR identity
	// the host confirms is taken, the verified base is kept, and a drifted
	// base means the target moved past what this candidate was verified on:
	// the candidate re-queues for a fresh re-verification on the moved tip
	// instead of resuming a merge chain on a base its checks never ran on.
	drifted := actual.Base != "" && actual.Base != x.PR.Base
	x.PR.ID, x.PR.URL = actual.ID, actual.URL
	if drifted {
		return s.parkDelivery(ctx, pr, i, d, "发布确认时目标分支已推进，候选需要按序重验。", true)
	}
	if x.Queue != nil {
		// A merge-queue derivation records no host review: the recorded
		// history keeps the original round bound to the original candidate,
		// and writing that judgment onto the synthesized head — or inventing
		// a reviewer identity for it — would forge a review nobody made. The
		// machine evidence travels in the decision's queue trace instead.
		return s.afterReview(ctx, pr, i, d)
	}
	x.Pending = "review"
	if e := d.save(ctx, pr, i.ID); e != nil {
		return e
	}
	if e := s.hosts[pr.Name].RecordReview(ctx, x.PR, x.Review); e != nil {
		return s.uncertain(pr, i, d, e)
	}
	return s.afterReview(ctx, pr, i, d)
}
func (s *Server) afterReview(ctx context.Context, pr p.Project, i p.Issue, d *decision) error {
	x := d.Delivery
	x.Pending = ""
	d.Hold = "approval"
	d.Detail = x.Summary
	if e := d.save(ctx, pr, i.ID); e != nil {
		return e
	}
	if !x.Authorized {
		return nil
	}
	return s.land(ctx, pr, i, d)
}

const (
	issueEdited         = "Issue 已更新。请对照最新需求检查任务分支，决定是否调整实现，已有成果可直接送审。"
	commentArrived      = "交付前收到未读留言，本轮未发布。请先读取留言并自行判断它对候选的影响；已评候选、审查结论与证据已保留，确认仍适用后可再次送审。"
	queueCommentArrived = "队列等待期间收到未读留言，本轮未派发。请先读取留言并自行判断它对候选的影响；已评候选、审查结论与证据已保留，确认仍适用后可再次送审。"
)

// reviewedVersion reconstructs the exact issue version a delivered round's
// review bound to. A result that carries its worked version must pair with
// Review.Digest byte for byte — anything else is a forged pairing the
// Server refuses instead of delivering over an unverified version. Results
// from older teams during a rolling upgrade carry no version: their digest
// is still checked against the platform below, and Finish additionally
// accepts them only while the claimed version is still the current one —
// a moved body with a digest-only pairing is never delivered.
func reviewedVersion(id string, r p.Result) (p.Issue, error) {
	if r.IssueTitle == "" && r.IssueBody == "" {
		return p.Issue{}, nil
	}
	v := p.Issue{ID: id, Title: r.IssueTitle, Body: r.IssueBody}
	if p.Digest(v) != r.Review.Digest {
		return v, errors.New("submission: the delivered issue version does not match the reviewed version digest")
	}
	return v, nil
}

// liveProposal reports whether an open body correction still decides the
// current acceptance basis: a proposal is live only while the platform
// still holds the body version it was bound to. A proposal bound to another
// version — or to none — expired when the body moved and cannot block a
// delivery; "applying" is never expired here, because its write outcome
// must be reconciled first.
func liveProposal(d *decision, current p.Issue) bool {
	if d.Proposal == nil {
		return false
	}
	if d.Proposal.Status == "applying" {
		return true
	}
	return d.Proposal.Base != "" && d.Proposal.Base == digest(current)
}

// Keep the task branch, keep the round's verifiable facts for the next
// Lead and Reviewer, and never reuse approval of an earlier candidate.
// A lane position the issue still holds is released with it.
func (s *Server) returnToLead(ctx context.Context, pr p.Project, i p.Issue, d *decision, reason string) error {
	keepRound(d, reason)
	d.Delivery = nil
	laneClear(d)
	d.Hold = ""
	d.Detail = reason
	return d.save(ctx, pr, i.ID)
}

// roundFromResult snapshots a finished round the Server refused to deliver:
// its candidate, review, evidence and the exact issue version it was judged
// against stay available to the next claim. The reviewed version comes from
// the carried copy when the result has one; otherwise the claimed copy is
// used only when the digests agree — an unknown body is never fabricated.
func roundFromResult(r p.Result, reviewed, claimed p.Issue, reason string) *p.Handoff {
	v := reviewed
	if v.Title == "" && v.Body == "" {
		if r.Review.Digest == digest(claimed) {
			v = claimed
		} else {
			v = p.Issue{}
		}
	}
	return &p.Handoff{Reason: reason, Digest: r.Review.Digest, Title: v.Title, Body: v.Body,
		Head: r.Head, Base: r.Review.Base, Decision: r.Review.Decision, Message: r.Review.Message,
		Evidence: r.Evidence, Summary: r.Summary}
}

// keepRound preserves a finished delivery round's facts — the issue version
// it was reviewed against, the candidate, baseline, review conclusion and
// verified evidence — so the next claim can judge what a requirement or
// baseline change invalidated and what still applies. A snapshot never
// authorizes anything: only a live d.Delivery can.
func keepRound(d *decision, reason string) {
	x := d.Delivery
	if x == nil {
		return
	}
	// The handoff names the candidate the recorded decision actually judged
	// — the review's own binding — never a synthesized head the reviewer
	// never saw; a queue derivation travels beside it, so the machine
	// evidence of a re-verification is never presented as the reviewed
	// round's own facts.
	h := &p.Handoff{Reason: reason, Digest: x.Review.Digest, Title: x.IssueTitle, Body: x.IssueBody,
		Head: x.Review.Head, Base: x.Review.Base, Merged: x.PR.Merged,
		Decision: x.Review.Decision, Message: x.Review.Message, Evidence: x.Evidence, Summary: x.Summary}
	if x.Queue != nil {
		h.Queue = x.Queue.derivation()
	}
	d.Handoff = h
}

func (s *Server) land(ctx context.Context, pr p.Project, i p.Issue, d *decision) error {
	x := d.Delivery
	h := s.hosts[pr.Name]
	if x.Policy != policy(pr) {
		x.Pending = ""
		x.Authorized = false
		d.Hold = "needs_input"
		d.Detail = "项目交付规则已变更，请按新规则重新执行检查和评审。"
		// The refused round leaves the queue: its position must not block
		// the candidates behind it while it waits for its human.
		laneClear(d)
		return d.save(ctx, pr, i.ID)
	}
	if !x.Authorized || x.Review.Decision != "approve" {
		return errors.New("missing approval")
	}
	fresh, e := h.Get(ctx, i.ID)
	if e != nil {
		return e
	}
	// A correction still deciding the current basis pauses the merge; an
	// unbound or expired one cannot decide it and releases the delivery.
	if d.Proposal != nil {
		if d.Proposal.Status == "applying" {
			return errors.New("正文修改写入尚未核对完成，请先确认其结果再交付")
		}
		if liveProposal(d, fresh) {
			return errors.New("正文修改提案待原提出人确认：请先在其确认入口接受或拒绝提案，再合入候选")
		}
		d.Proposal = nil
	}
	// The approval lands only over the exact version its review judged;
	// anything else returns the round to the Lead with its facts preserved.
	if digest(fresh) != x.Review.Digest {
		return s.returnToLead(ctx, pr, i, d, issueEdited)
	}
	if e = s.eligible(ctx, pr, fresh); e != nil {
		return e
	}
	base, e := h.Base(ctx)
	if e != nil {
		return e
	}
	if base != x.PR.Base {
		// The target advanced between publication and merge: the candidate
		// parks in the merge lane instead of a full model round.
		return s.parkDelivery(ctx, pr, i, d, "合入前目标分支已推进，候选需要按序重验。", true)
	}
	// Strict FIFO: a candidate may merge only when every older unresolved
	// candidate has merged, returned or paused. An approval held by a human
	// never holds a lane position, so it never appears here.
	ahead, e := s.laneAhead(ctx, pr, d, i.ID)
	if e != nil {
		return e
	}
	if len(ahead) > 0 {
		return s.parkDelivery(ctx, pr, i, d, "等待前序候选按序合入。", false)
	}
	actual, e := h.Lookup(ctx, i.ID, x.PR.Branch)
	if e != nil {
		return e
	}
	if actual.ID != x.PR.ID || actual.Head != x.PR.Head || actual.Branch != x.PR.Branch || actual.Merged || actual.Closed {
		return errors.New("delivery: PR changed or already merged externally")
	}
	if err := currentHead(ctx, pr, x.PR.Branch, x.PR.Head); err != nil {
		return err
	}
	if err := verify(ctx, pr, x.PR.Head, base); err != nil {
		return err
	}
	x.Pending = "merge"
	d.Hold = "needs_input"
	d.Detail = "Checking merge"
	if e = d.save(ctx, pr, i.ID); e != nil {
		return e
	}
	writeErr := h.Merge(ctx, x.PR)
	if errors.Is(writeErr, p.ErrBaseChanged) {
		return s.parkDelivery(ctx, pr, i, d, "合入时目标分支已推进，候选需要按序重验。", true)
	}
	// CIState is only returned before the adapter issues a merge.
	var ci interface{ CIState() string }
	if errors.As(writeErr, &ci) {
		d.Detail = "hosted checks: " + Safe(writeErr)
		x.Pending = ""
		if ci.CIState() == "pending" {
			x.Pending = "checks"
			d.Hold = "blocked"
			// The pending checks hold the lane position: later candidates
			// must not merge ahead of this one.
			if e := s.laneEnsureSeq(ctx, pr, d); e != nil {
				return e
			}
			if d.Lane == nil {
				d.Lane = &laneSlot{Stage: laneChecks, Issue: i.ID, Note: "等待托管 CI 结果。"}
			}
			return d.save(ctx, pr, i.ID)
		} else if ci.CIState() == "failed" {
			// A queue-derived delivery that failed hosted CI failed its
			// re-verification on its own baseline — the drift the park
			// already charged, never spent twice; the budget cap pauses it
			// for human coordination.
			if x.Queue != nil {
				paused, err := s.queueCharge(ctx, pr, i, d, Safe(writeErr), x.PR.Base)
				if err != nil || paused {
					return err
				}
			}
			return s.returnToLead(ctx, pr, i, d, d.Detail)
		}
		return d.save(ctx, pr, i.ID)
	}
	actual, e = h.Lookup(ctx, i.ID, x.PR.Branch)
	if e != nil || !actual.Merged || actual.ID != x.PR.ID || actual.Head != x.PR.Head {
		return s.uncertain(pr, i, d, errors.Join(writeErr, e, errors.New("merge not confirmed")))
	}
	return s.afterMerge(ctx, pr, i, d)
}
func (s *Server) afterMerge(ctx context.Context, pr p.Project, i p.Issue, d *decision) error {
	h := s.hosts[pr.Name]
	x := d.Delivery
	x.PR.Merged = true
	// A confirmed merge resolves the lane position and resets the drift
	// budget; a partially delivered merge releases the position as well.
	d.Drifts = 0
	laneClear(d)
	if d.Partial != "" {
		d.Hold = "paused"
		d.Detail = "Partial delivery: " + d.Partial
		x.Pending = ""
		return d.save(ctx, pr, i.ID)
	}
	fresh, e := h.Get(ctx, i.ID)
	if e != nil {
		return s.uncertain(pr, i, d, e)
	}
	if !fresh.Closed {
		if digest(fresh) != x.Review.Digest {
			return s.uncertain(pr, i, d, errors.New("issue changed after merge"))
		}
		x.Pending = "close"
		if e = d.save(ctx, pr, i.ID); e != nil {
			return e
		}
		writeErr := h.Close(ctx, i.ID)
		actual, readErr := h.Get(ctx, i.ID)
		if readErr != nil || !actual.Closed {
			return s.uncertain(pr, i, d, errors.Join(writeErr, readErr, errors.New("issue closure not confirmed")))
		}
	}
	d.Hold = "closed"
	d.Detail = x.Summary
	x.Pending = ""
	return d.save(ctx, pr, i.ID)
}

// Only move past a pending write when the provider confirms its effect.
// An ambiguous response never results in a second blind write. A read that
// succeeds but names another candidate — or a PR closed externally — is a
// known change, never a transient error: the round returns to the Lead
// with a bounded, queryable cause and releases its lane position, so a
// dead PR can never hold the queue forever or provoke a repeated write.
func (s *Server) recover(ctx context.Context, pr p.Project, i p.Issue, d *decision) error {
	x := d.Delivery
	actual, e := s.hosts[pr.Name].Lookup(ctx, i.ID, x.PR.Branch)
	if e != nil {
		return e
	}
	if actual.ID == "" || actual.Head != x.PR.Head || (x.PR.ID != "" && x.PR.ID != actual.ID) {
		cause := p.Diagnostic(fmt.Sprintf("pending write unconfirmed: PR id %s head %s", actual.ID, actual.Head))
		return s.returnToLead(ctx, pr, i, d, "候选 PR 在交付确认期间被外部改动（"+cause+"），退回独立核对。")
	}
	if actual.Closed && !actual.Merged && x.Pending != "close" {
		return s.returnToLead(ctx, pr, i, d, "候选 PR 在交付确认期间被外部关闭，退回独立核对。")
	}
	if x.Pending == "" || x.Pending == "checks" || x.Pending == "merge" {
		if reconciler, ok := s.hosts[pr.Name].(interface {
			ReconcileMerge(context.Context, string, p.PR) (p.PR, error)
		}); ok && !actual.Merged {
			actual, e = reconciler.ReconcileMerge(ctx, i.ID, x.PR)
			if e != nil {
				return e
			}
		}
		if actual.Merged && actual.ID == x.PR.ID && actual.Head == x.PR.Head {
			if !x.Authorized {
				x.Summary = "External merge: " + x.Summary
			}
			return s.afterMerge(ctx, pr, i, d)
		}
	}
	if !actual.Merged && !actual.Closed && (x.Pending == "" || x.Pending == "publish") {
		if digest(i) != x.Review.Digest {
			return s.returnToLead(ctx, pr, i, d, issueEdited)
		}
	}
	switch x.Pending {
	case "checks":
		return s.land(ctx, pr, i, d)
	case "review":
		reader, ok := s.hosts[pr.Name].(interface {
			ReviewRecorded(context.Context, p.PR, p.Review) (bool, error)
		})
		if !ok {
			return errors.New("cannot verify pending review")
		}
		found, e := reader.ReviewRecorded(ctx, x.PR, x.Review)
		if e != nil {
			return e
		}
		if !found {
			return errors.New("pending review: confirmation missing")
		}
		return s.afterReview(ctx, pr, i, d)
	case "publish":
		return s.review(ctx, pr, i, d, actual)
	case "lane":
		if actual.Merged {
			// A parked candidate whose PR the remote already merged. Like
			// the checks pending, the external merge counts only when the
			// remote truth names the exact recorded PR — ID, branch and
			// head. The verified fact completes the delivery; anything else
			// returns the round and releases its lane position, so an
			// unknown external state can never hold the queue forever.
			if x.PR.ID != "" && actual.ID == x.PR.ID && actual.Branch == x.PR.Branch && actual.Head == x.PR.Head {
				return s.laneResolveDelivered(ctx, pr, i, d, actual)
			}
			cause := p.Diagnostic(fmt.Sprintf("merged PR id %s branch %s head %s", actual.ID, actual.Branch, actual.Head))
			return s.returnToLead(ctx, pr, i, d, "候选 PR 已在外部以其他身份合入（"+cause+"），退回独立核对。")
		}
		// A parked candidate whose merge turn has come: land re-validates
		// everything before one write. No write is in flight for this
		// pending, so re-driving it never repeats a merge.
		return s.land(ctx, pr, i, d)
	case "merge", "close":
		if actual.ID == x.PR.ID && actual.Merged {
			if x.Pending == "close" && !i.Closed {
				return errors.New("pending close: verify issue status")
			}
			return s.afterMerge(ctx, pr, i, d)
		}
		if x.Pending == "merge" {
			// The merge receipt is still unconfirmed: never a second blind
			// write. The candidate leaves the queue — an unresolved receipt
			// must not hold later candidates back — while the delivery
			// record keeps the facts to reconcile under a bounded,
			// queryable diagnostic. Each claim re-reads the remote truth
			// once; a later confirmed merge completes this delivery.
			want := "merge receipt unconfirmed: " + p.Diagnostic(fmt.Sprintf("PR %s head %s merged=%v closed=%v", actual.ID, actual.Head, actual.Merged, actual.Closed))
			held := d.Lane != nil
			laneClear(d)
			if d.Detail != want || held {
				d.Detail = want
				return d.save(ctx, pr, i.ID)
			}
		}
	}
	return nil
}
