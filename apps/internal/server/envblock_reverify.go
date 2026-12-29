package server

// Issue #1027, workstream A: the in-place environment re-verification for
// the ordinary claim, the unclaimed issue and the merge-queue wait. The
// settlement reuses the existing desk action pipeline end to end — the
// same authentication, the ExpectedStatus/ExpectedWaitID binding, the
// request-ID idempotency and the audit record — and never dispatches by
// itself: the native recovery path (the claim scan, the queue turn) stays
// the only dispatcher. A re-verify re-judges the recorded facts against
// the current scope, clears a stale reason so the recovered issue loses
// it, and returns "unchanged" without any re-dispatch or re-download when
// the observed conditions did not move. A live lease, a moved candidate,
// a new queue generation or any newer round refuses the action: the
// re-verify never disturbs a lease it did not project.

import (
	"context"
	"errors"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// ActEnvReverify is the desk-side entry the connector's result-returning
// action path calls (issue #1027): the same guards and settlement as the
// ordinary Act switch, but with the settled result the page renders.
func (s *Server) ActEnvReverify(ctx context.Context, a p.Action) (p.EnvReverifyResult, error) {
	return s.envReverifyAction(ctx, a)
}

// envReverifyAction is the Server entry the action surface calls. It runs
// the guards the ordinary actions run, then settles the re-verify under
// the issue's keyed lock and returns the settled result.
func (s *Server) envReverifyAction(ctx context.Context, a p.Action) (p.EnvReverifyResult, error) {
	pr, ok := s.projects[a.Project]
	if !ok {
		return p.EnvReverifyResult{}, errors.New("unknown project")
	}
	unlock, e := s.lockIssue(ctx, a.Project, a.Issue)
	if e != nil {
		return p.EnvReverifyResult{}, e
	}
	defer unlock()
	i, e := s.hosts[pr.Name].Get(ctx, a.Issue)
	if e != nil {
		return p.EnvReverifyResult{}, e
	}
	if i.Closed {
		return p.EnvReverifyResult{}, s.refuse(a, "issue already closed")
	}
	d, e := readDecision(ctx, pr, i.ID)
	if e != nil {
		return p.EnvReverifyResult{}, e
	}
	defer s.progressOnSave(pr.Name, i, &d, d.revision)
	// The status the page saw refuses a stale page before any judgement —
	// but only for the claim/queue scopes whose offer binds the live item
	// status. The verify scope binds ExpectedStatus to its own record's
	// state (envReverifyVerify), which is never the origin item's live
	// status, so the generic gate must not judge it here; the wait-identity
	// binding for both is the opaque generation token checked per scope in
	// envReverifyLocked (the generic #876 wait identity does not exist for
	// these waiting forms).
	if a.VerifyRequestID == "" {
		if status := s.item(pr.Name, i, d).Status; a.ExpectedStatus != "" && a.ExpectedStatus != status {
			return p.EnvReverifyResult{}, s.refuseEffect(a, "工单状态已变化，请核对最新状态", "当前状态 "+status)
		}
	}
	req := p.EnvReverifyRequest{
		Project: a.Project, Issue: a.Issue,
		ExpectedStatus: a.ExpectedStatus, RequestID: a.RequestID,
		VerifyRequestID: a.VerifyRequestID,
	}
	if a.ExpectedWaitID != nil {
		req.ExpectedWaitID = *a.ExpectedWaitID
	}
	res, err := s.envReverifyLocked(ctx, pr, i, &d, req)
	if err != nil {
		return p.EnvReverifyResult{}, err
	}
	effect := "复查结果 " + res.State
	if res.Detail != "" {
		effect = res.Detail
	}
	if e := s.auditAction(a, "accepted", "", effect); e != nil {
		return p.EnvReverifyResult{}, e
	}
	return res, nil
}

// envReverify is the settlement seam behind ActionEnvReverify: it locks
// the issue, reads the current facts and hands the scoped judgement to
// the stage implementations.
func (s *Server) envReverify(ctx context.Context, req p.EnvReverifyRequest) (p.EnvReverifyResult, error) {
	pr, ok := s.projects[req.Project]
	if !ok {
		return p.EnvReverifyResult{}, errors.New("unknown project")
	}
	unlock, e := s.lockIssue(ctx, req.Project, req.Issue)
	if e != nil {
		return p.EnvReverifyResult{}, e
	}
	defer unlock()
	i, e := s.hosts[pr.Name].Get(ctx, req.Issue)
	if e != nil {
		return p.EnvReverifyResult{}, e
	}
	if i.Closed {
		return p.EnvReverifyResult{}, s.refuseEffect(
			p.Action{Project: req.Project, Issue: req.Issue, Action: p.ActionEnvReverify},
			"工单已关闭", "closed")
	}
	d, e := readDecision(ctx, pr, i.ID)
	if e != nil {
		return p.EnvReverifyResult{}, e
	}
	defer s.progressOnSave(pr.Name, i, &d, d.revision)
	return s.envReverifyLocked(ctx, pr, i, &d, req)
}

// envReverifyLocked settles one re-verify with the issue lock held. The
// verify stage (workstream B) is consulted first; the claim/queue stages
// below then judge their own records.
func (s *Server) envReverifyLocked(ctx context.Context, pr p.Project, i p.Issue, d *decision, req p.EnvReverifyRequest) (p.EnvReverifyResult, error) {
	if res, handled, err := s.envReverifyVerify(ctx, req); handled || err != nil {
		return res, err
	}
	// A live lease is a newer round: whatever the page showed, the work
	// moved on and a re-verify must not touch it.
	if key, _, _ := s.ownership(pr.Name, i.ID); key != "" {
		return p.EnvReverifyResult{}, s.refuseEffect(
			s.envReverifyActionRef(req), "工单已在新租约下执行，不能就地复查", "live lease")
	}
	if d.Wait != nil && d.Wait.Kind == "env" {
		if err := s.envReverifyToken(req, s.envGapToken(d)); err != nil {
			return p.EnvReverifyResult{}, err
		}
		return s.envReverifyClaimLocked(ctx, pr, i, d)
	}
	if d.Hold == "queue" && d.Lane != nil {
		if err := s.envReverifyToken(req, queueEnvToken(s, pr.Name, d)); err != nil {
			return p.EnvReverifyResult{}, err
		}
		return s.envReverifyQueueLocked(ctx, pr, i, d, req)
	}
	// The unclaimed refusal note: the click must carry the reason the page
	// saw, so a replaced refusal (ABA) never clears a different block; and
	// the live machine facts re-judge it before anything is cleared.
	note := s.waitNote(pr.Name, i.ID)
	// A page carrying a generation token that no live scope matches — the
	// note branch below is the only remaining consumer — is a stale page:
	// its own round proved nothing about the live facts, so it must refresh
	// instead of receiving a clearance report (a replaced refusal, a
	// finished wait or queue round must never read as dispatched).
	if req.ExpectedWaitID != "" && !envConditionNote(note.text) {
		return p.EnvReverifyResult{}, s.refuseEffect(
			s.envReverifyActionRef(req), "工单环境状态已变化，请刷新后重试", "env generation mismatch")
	}
	pass := s.envNoteFactsPass(ctx, pr, i)
	if envConditionNote(note.text) {
		if err := s.envReverifyToken(req, s.envNoteToken(pr.Name, i.ID)); err != nil {
			return p.EnvReverifyResult{}, err
		}
		if pass {
			s.clearWait(pr.Name, i.ID)
			return p.EnvReverifyResult{
				Accepted: true, State: p.EnvReverifyDispatched,
				Detail: "当前已有机器可满足环境条件，旧拒绝原因已清除；下一次领取轮询将自动派发。",
			}, nil
		}
		facts := s.claimEnvFacts()
		if len(facts) == 0 {
			return p.EnvReverifyResult{
				Accepted: true, State: p.EnvReverifyUnchanged,
				Detail: "拒绝该次派发的机器已不在线，当前也没有机器在线；机器上线轮询后将用当前环境重新判断。",
			}, nil
		}
		return p.EnvReverifyResult{
			Accepted: true, State: p.EnvReverifyUnchanged,
			Detail: "当前在线机器仍不满足环境条件，未清除原因、未重新派发；下一次领取请求将重新判断。",
		}, nil
	}
	// A stale page whose note the fact re-judgement already dropped, or
	// the temporary-offline display: the re-verify re-reads the live
	// inventory and never fabricates a clearance — an online machine gets
	// the work through its own claim poll, not through this action.
	if status := s.item(pr.Name, i, *d).Status; status == "available" || (status == "blocked" && pass) {
		if len(s.onlinePlatforms()) == 0 {
			return p.EnvReverifyResult{
				Accepted: true, State: p.EnvReverifyUnchanged,
				Detail: "当前仍无在线的执行机器；机器上线轮询后自动领取。",
			}, nil
		}
		return p.EnvReverifyResult{
			Accepted: true, State: p.EnvReverifyDispatched,
			Detail: "已有机器在线，下一次领取轮询将自动派发。",
		}, nil
	}
	return p.EnvReverifyResult{}, s.refuseEffect(
		s.envReverifyActionRef(req), "当前没有可复查的环境阻塞，请刷新后重试", "no env block")
}

// envGapConditionText is the live condition a claim-gap offer binds to.
func envGapConditionText(g *taskEnvGap) string {
	if g == nil {
		return ""
	}
	return g.Cause
}

// envNoteFactsPass re-judges the refused dispatch against the live machine
// facts: true when at least one live machine may proceed on the proved
// conditions of the fresh-work baseline. A failed read never grants.
func (s *Server) envNoteFactsPass(ctx context.Context, pr p.Project, i p.Issue) bool {
	facts := s.claimEnvFacts()
	if len(facts) == 0 {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, claimEnvBudget)
	defer cancel()
	base, err := s.projectBase(ctx, pr)
	if err != nil {
		return false
	}
	snap := s.claimEnvironment(ctx, pr, i.ID, base, "", false)
	for _, f := range facts {
		plat, _ := p.ParseRunnerPlatform(f.platform)
		if platformDispatchBlock(snap, plat, f.declared) == "" {
			return true
		}
	}
	return false
}

// envReverifyToken binds the click to the exact generation the offer
// projected: an opaque token over the live binding facts (gap scope and
// backoff chain, lane round, refusal note stamp). A missing or stale
// token — a new gap, a re-armed identical reason, a new queue round —
// refuses the stale page instead of clearing the wrong block.
func (s *Server) envReverifyToken(req p.EnvReverifyRequest, live string) error {
	if live == "" {
		return nil
	}
	if req.ExpectedWaitID == "" || req.ExpectedWaitID != live {
		return s.refuseEffect(s.envReverifyActionRef(req),
			"工单环境状态已变化或缺少页面绑定，请刷新后重试", "env generation mismatch")
	}
	return nil
}

// envReverifyActionRef rebuilds the minimal action identity the refusal
// audit helpers need when the settlement is entered without a wire action.
func (s *Server) envReverifyActionRef(req p.EnvReverifyRequest) p.Action {
	return p.Action{Project: req.Project, Issue: req.Issue, Action: p.ActionEnvReverify, RequestID: req.RequestID}
}

// envReverifyClaimLocked re-judges the settled ordinary-claim gap (#1024).
// A human breakpoint — the unconfirmed handoff or the budget-exhausted
// pause — is invariant: only the existing resume entry reopens it. A
// record whose scope moved on is stale and cleared; a record still bound
// to the live round is reported unchanged with nothing re-dispatched.
func (s *Server) envReverifyClaimLocked(ctx context.Context, pr p.Project, i p.Issue, d *decision) (p.EnvReverifyResult, error) {
	if d.Hold == "paused" || (d.EnvGap != nil && d.EnvGap.Unconfirmed) {
		return p.EnvReverifyResult{
			Accepted: true, State: p.EnvReverifyInvariant,
			Detail: "该阻塞需通过恢复入口人工处理，就地复查不会自动清除或重新派发。",
		}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, claimEnvBudget)
	defer cancel()
	base, err := s.projectBase(ctx, pr)
	if err != nil {
		// A failed baseline read cannot prove anything in either direction:
		// report it honestly instead of granting a clearance.
		return p.EnvReverifyResult{}, err
	}
	if !s.taskEnvGapFresh(ctx, pr, i.ID, d, base) {
		// The record no longer binds the live round (moved base, moved
		// candidate, changed check): the old reason is cleared and the
		// ordinary flow re-judges on the next claim request. Nothing was
		// dispatched here.
		d.EnvGap = nil
		d.Wait = nil
		d.Detail = "环境缺项记录的范围已变化，旧原因已清除；下一次领取请求将按当前环境重新判断。"
		if err := d.save(ctx, pr, i.ID); err != nil {
			return p.EnvReverifyResult{}, err
		}
		return p.EnvReverifyResult{
			Accepted: true, State: p.EnvReverifyDispatched, Detail: d.Detail,
		}, nil
	}
	// The same candidate but a changed machine environment: the reporting
	// machine's latest authenticated poll observation positively judging a
	// changed family ends the record's hold, exactly like the dispatch
	// gate's own poll-time judgement (taskEnvGapFrees).
	if g := d.EnvGap; g != nil && s.envRunnerGapChanged(g) {
		d.EnvGap = nil
		d.Wait = nil
		d.Detail = "机器的最新环境观察显示相关环境已变化，旧缺项已清除；下一次领取请求将按当前环境重新判断。"
		if err := d.save(ctx, pr, i.ID); err != nil {
			return p.EnvReverifyResult{}, err
		}
		return p.EnvReverifyResult{
			Accepted: true, State: p.EnvReverifyDispatched, Detail: d.Detail,
		}, nil
	}
	return p.EnvReverifyResult{
		Accepted: true, State: p.EnvReverifyUnchanged,
		Detail: "机器相关环境与缺项记录一致，未重新派发、未重新下载；领取轮询会携带最新环境观察，环境变化时自动重判。",
	}, nil
}

// envRunnerGapChanged compares the gap machine's latest authenticated
// poll observation against the admitted reference the record carries.
func (s *Server) envRunnerGapChanged(g *taskEnvGap) bool {
	s.envMu.Lock()
	f := s.envRunners[g.RunnerID]
	s.envMu.Unlock()
	return envRunnerGapMatch(f.obs, g.Observation, g.Tool, g.Stage)
}

// envReverifyQueueLocked re-judges the queue's environment facts (#1025).
// Records whose scope moved on are pruned exactly like the settlement
// prunes them; surviving records bind the current candidate, so the
// result is unchanged — the next queue turn re-derives the gate with the
// polling machine's own observation.
func (s *Server) envReverifyQueueLocked(ctx context.Context, pr p.Project, i p.Issue, d *decision, req p.EnvReverifyRequest) (p.EnvReverifyResult, error) {
	pruned := false
	for id, g := range d.Lane.EnvGaps {
		if g.Head != d.Lane.Head || g.CheckIndex >= len(pr.Checks) ||
			p.EnvMissingArgvDigest(pr.Checks[g.CheckIndex]) != g.ArgvDigest {
			delete(d.Lane.EnvGaps, id)
			pruned = true
			continue
		}
		// The same candidate but a changed machine environment: the
		// reporting machine's latest poll observation positively judging a
		// changed family releases the record, exactly like the dispatch
		// gate's own poll-time judgement (envGapDispatchBlock).
		s.envMu.Lock()
		f := s.envRunners[g.RunnerID]
		s.envMu.Unlock()
		if envFamilyChanged(f.obs, g.Observation, g.Tool, g.Stage) {
			delete(d.Lane.EnvGaps, id)
			pruned = true
		}
	}
	note := s.waitNote(pr.Name, i.ID)
	staleNote := envConditionNote(note.text) && len(d.Lane.EnvGaps) == 0
	if pruned || staleNote {
		if staleNote {
			s.clearWait(pr.Name, i.ID)
		}
		if pruned {
			if err := d.save(ctx, pr, i.ID); err != nil {
				return p.EnvReverifyResult{}, err
			}
		}
		return p.EnvReverifyResult{
			Accepted: true, State: p.EnvReverifyDispatched,
			Detail: "队列缺项记录的范围已变化，旧原因已清除；下一次队列派发尝试将用当前环境重新判断。",
		}, nil
	}
	if len(d.Lane.EnvGaps) != 0 || envConditionNote(note.text) {
		return p.EnvReverifyResult{
			Accepted: true, State: p.EnvReverifyUnchanged,
			Detail: "队列缺项记录仍绑定当前候选范围，未重新派发；下一次队列重验会携带最新环境观察自动重判。",
		}, nil
	}
	return p.EnvReverifyResult{}, s.refuseEffect(
		s.envReverifyActionRef(req), "当前没有可复查的环境阻塞，请刷新后重试", "no env block")
}
