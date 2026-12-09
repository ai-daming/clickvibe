package intake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// Run supervises durable pending intakes: it polls the store, applies the
// debounce quiet period measured from the newest message per intake,
// serializes processing per intake while allowing bounded parallelism
// across intakes, and drives the promotion state machine. Startup recovery
// of stuck promotions is performed by the app, not here. It returns when
// ctx is cancelled. Single-context wrapper preserving behavior for direct
// callers/tests.
func (s *Service) Run(ctx context.Context) error { return s.RunDrain(ctx, ctx) }

// RunDrain is the drain-aware entry: drain is the admission context (its
// cancellation stops the poll loop and any queued-but-not-yet-started
// promotion acquire), while op is the operation context for work that has
// already started, including current agent/pre-research calls and the
// durable post-create persistence. A promotion attempt that already passed
// semaphore acquisition is allowed to settle on op.
func (s *Service) RunDrain(drain, op context.Context) error {
	if s.be == nil && s.opts.Store == nil {
		return errors.New("intake: Store is required")
	}
	if s.be == nil {
		s.be = storeAdapter{s.opts.Store}
	}
	if s.opts.Agent == nil {
		return errors.New("intake: Agent is required")
	}
	if s.opts.GitHub == nil {
		return errors.New("intake: GitHub is required")
	}
	if s.opts.Download == nil {
		return errors.New("intake: Download is required")
	}
	if s.opts.AttachmentDir == "" {
		return errors.New("intake: AttachmentDir is required")
	}
	poll := s.opts.pollInterval
	if poll <= 0 {
		poll = 250 * time.Millisecond
	}
	maxConc := s.opts.maxConcurrent
	if maxConc <= 0 {
		maxConc = 4
	}

	sem := make(chan struct{}, maxConc)
	var wg sync.WaitGroup
	defer wg.Wait()

	t := time.NewTicker(poll)
	defer t.Stop()
	var listFailures int
	var nextList time.Time
	for {
		select {
		case <-drain.Done():
			return drain.Err()
		case <-t.C:
		}
		// Cancellation may have raced the ticker tick (both select cases
		// ready is a random pick): stop before listing a fresh batch.
		if err := drain.Err(); err != nil {
			return err
		}
		if time.Now().Before(nextList) {
			continue
		}
		pending, err := s.be.ListPendingIntakes(drain)
		if err != nil {
			if drain.Err() != nil {
				return drain.Err()
			}
			logIntakeStoreFailure("", "intake:list", err)
			listFailures++
			nextList = time.Now().Add(intakeBackoff(listFailures))
			continue
		}
		listFailures = 0
		listedCount := len(pending)
		pending = s.appendIntakeCleanup(pending)
		for i := range pending {
			// Stop admitting mid-batch: a cancellation racing the loop must
			// not launch more attempts.
			if err := drain.Err(); err != nil {
				return err
			}
			in := pending[i]
			cleanupOnly := i >= listedCount
			if !cleanupOnly && in.State != StateCollecting {
				// A live promoting row belongs to an in-flight attempt in
				// this or another process; the app's startup recovery owns
				// stale ones. Never auto-mark from the ticker.
				continue
			}
			s.mu.Lock()
			busy := s.inflight[in.ID]
			blocked := false
			if !busy {
				if until, ok := s.failureBackoff[in.ID]; ok && time.Now().Before(until) {
					blocked = true
				} else {
					s.inflight[in.ID] = true
				}
			}
			s.mu.Unlock()
			if busy || blocked {
				continue
			}
			// Launch without blocking the ticker: the semaphore is acquired
			// inside the goroutine to keep processing parallelism bounded.
			wg.Add(1)
			go func(in store.Intake, cleanupOnly bool) {
				defer wg.Done()
				// Release the inflight marker on every exit path, including
				// the drain-aware semaphore loss below.
				defer func() {
					s.mu.Lock()
					delete(s.inflight, in.ID)
					s.mu.Unlock()
				}()
				// A promotion waiting for a slot stays in durable storage when
				// drain begins so the next process can pick it up.
				select {
				case sem <- struct{}{}:
				case <-drain.Done():
					return
				}
				defer func() { <-sem }()
				// select with both cases ready picks randomly, so a drain
				// cancellation can win the semaphore branch after drain
				// began: re-check before doing any work.
				if err := drain.Err(); err != nil {
					return
				}
				s.processScheduledIntake(op, in.ID, cleanupOnly)
			}(in, cleanupOnly)
		}
	}
}

// Leaving the pending list can mean a transition out of collecting or
// simply that the last message was handled. Give outstanding card cleanup
// a local-only pass in either case.
func (s *Service) appendIntakeCleanup(pending []store.Intake) []store.Intake {
	listed := make(map[string]bool, len(pending))
	for _, in := range pending {
		listed[in.ID] = true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, cards := range s.cardCleanup {
		if listed[id] || s.inflight[id] {
			continue
		}
		if cards.sweptAll && cards.final == nil {
			delete(s.cardCleanup, id)
		} else {
			pending = append(pending, store.Intake{ID: id})
		}
	}
	for id := range s.failureCount {
		if !listed[id] && !s.inflight[id] && s.cardCleanup[id] == nil {
			delete(s.failureCount, id)
			delete(s.failureBackoff, id)
		}
	}
	return pending
}

// deferFailure records a bounded backoff after an agent/store failure so
// polling slows as consecutive failures accumulate, even after each deadline expires.
func (s *Service) deferFailure(intakeID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failureCount[intakeID]++
	s.failureBackoff[intakeID] = time.Now().Add(intakeBackoff(s.failureCount[intakeID]))
}

func intakeBackoff(failures int) time.Duration {
	next := backoffStep
	for failure := 1; failure < failures && next < backoffMax; failure++ {
		next = min(next*2, backoffMax)
	}
	return next
}

func (s *Service) clearFailure(intakeID string) {
	s.mu.Lock()
	delete(s.failureBackoff, intakeID)
	delete(s.failureCount, intakeID)
	s.mu.Unlock()
}

const (
	backoffStep             = 5 * time.Second
	backoffMax              = 60 * time.Second
	intakeIdleSweepInterval = 30 * time.Second
	cardEnded               = "本轮分析已结束。"
	cardStopped             = "本轮分析已中断。"
	cardNewTurn             = "本轮分析已结束，点点会按最新消息继续处理。"
)

type intakeCardCleanup struct {
	through       string
	sweptAll      bool
	nextIdleSweep time.Time
	final         *intakeFinalCleanup
}

type intakeFinalCleanup struct {
	through string
	text    string
	retry   bool
	round   int // zero for replay before round selection
}

func logIntakeStoreFailure(id, phase string, err error) {
	slog.Warn("intake store operation failed", "intake", id,
		"phase", phase, "cause", store.RootReactionPersistenceCause(err))
}

func (s *Service) intakeStoreFailure(id, phase string, err error) {
	logIntakeStoreFailure(id, phase, err)
	s.deferFailure(id)
}

func (s *Service) forgetIntakeCleanup(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.cardCleanup, id)
	delete(s.failureCount, id)
	delete(s.failureBackoff, id)
}

// processIntake handles one debounced batch for a single intake. It is
// never invoked concurrently for the same intake ID.
func (s *Service) processIntake(ctx context.Context, in store.Intake) {
	s.processScheduledIntake(ctx, in.ID, false)
}

func (s *Service) processScheduledIntake(ctx context.Context, id string, cleanupOnly bool) {
	if ctx.Err() != nil {
		return
	}
	// Recheck batch state on fetch: the intake may have changed while queued.
	fresh, err := s.be.IntakeByID(ctx, id)
	if errors.Is(err, store.ErrNotFound) || (err == nil && fresh == nil) {
		s.forgetIntakeCleanup(id)
		return
	}
	if err != nil {
		s.intakeStoreFailure(id, "intake:read", err)
		return
	}
	if fresh.State == StatePromoting {
		return
	}
	s.mu.Lock()
	cards := s.cardCleanup[id]
	if cards == nil {
		cards = &intakeCardCleanup{}
		s.cardCleanup[id] = cards
	}
	s.mu.Unlock()

	if fresh.State != StateCollecting {
		text := cardEnded
		if cards.final != nil {
			text = cards.final.text
		}
		if (cards.sweptAll && cards.final == nil) || s.closeIntakeCards(ctx, id, "", text) {
			s.forgetIntakeCleanup(id)
		}
		return
	}
	in := *fresh
	if cards.final != nil && !s.finishIntakeCleanup(ctx, in.ID, cards) {
		return
	}

	rows, err := s.be.Messages(ctx, in.ID)
	if err != nil {
		s.intakeStoreFailure(in.ID, "intake:messages", err)
		return
	}
	batch := unhandledUserRows(rows)
	if len(batch) == 0 {
		if !cards.sweptAll && !s.closeIntakeCards(ctx, in.ID, "", cardEnded) {
			return
		}
		cards.through, cards.sweptAll = "", true
		s.clearFailure(in.ID)
		return
	}
	// Even after a full sweep, a nonempty batch can have a final whose
	// delivery still blocks recovery. Keep the sweep on exit eligible.
	cards.sweptAll = false
	if cleanupOnly {
		// A user message arrived after the list read. Leave admission to
		// the next poll with that message present in the pending list.
		return
	}
	last := batch[len(batch)-1]
	if cards.through != last.MessageID {
		if !s.closeIntakeCards(ctx, in.ID, last.MessageID, cardNewTurn) {
			return
		}
		cards.through = last.MessageID
		cards.nextIdleSweep = time.Time{}
	}
	pendingPreflight := latestPreflightNotice(rows) >= 0
	s.mu.Lock()
	failuresBeforeBatch := s.failureCount[in.ID]
	s.mu.Unlock()
	round := 0
	// Replay can change local delivery state before debounce. Actual work
	// can also reopen a card for the same message, so it needs a fresh
	// final sweep even when the initial supersession sweep was cached.
	finalCleanupNeeded := false
	defer func() {
		if !finalCleanupNeeded {
			return
		}
		settleCtx, cancel := settleContext(ctx)
		defer cancel()
		final := &intakeFinalCleanup{
			through: last.MessageID, text: cardEnded, round: round,
		}
		if ctx.Err() != nil {
			final.text = cardStopped
		} else if !pendingPreflight {
			s.mu.Lock()
			final.retry = s.failureCount[in.ID] > failuresBeforeBatch
			s.mu.Unlock()
		}
		cards.final = final
		s.finishIntakeCleanup(settleCtx, in.ID, cards)
	}()
	if s.replaySummaryFailure(ctx, &in, rows, batch) {
		finalCleanupNeeded = true
		return
	}
	all := slices.DeleteFunc(rows, func(row store.Message) bool {
		return row.Role == RoleAssistant && row.Intent == summaryFailureIntent
	})
	// Crash recovery for a partially persisted preflight notice: when the
	// latest preflight marker's original batch is still unhandled, finish
	// exactly that original batch (re-enqueue under the same dedupe key and
	// advance the watermark) without taking newer messages and without
	// re-running the model — a regular result on replay must never bypass a
	// persisted preflight hit.
	markerIdx := latestPreflightNotice(all)
	// Oversized persisted proof fails closed BEFORE the replay path and
	// regardless of old sent/receipt state: clipped proof is never honored
	// and its receipt never synthesized or trusted. The payload itself is
	// checked on the barrier's own reads below.
	if markerIdx >= 0 && !feishu.FitsPlainOutgoingBudget(all[markerIdx].Text) {
		finalCleanupNeeded = true
		s.preflightOversizeFeedback(ctx, &in, all[markerIdx].MessageID)
		return
	}
	if through, ok := unhandledPreflightBatch(all, markerIdx); ok {
		finalCleanupNeeded = true
		s.enqueuePreflightNotice(ctx, &in, all[markerIdx].Text, through)
		return
	}
	if s.replayScopeReply(ctx, &in, all, batch) {
		finalCleanupNeeded = true
		return
	}
	if time.Since(last.CreatedAt) < s.opts.Debounce {
		s.sweepIdleIntakeCards(ctx, in.ID, cards)
		return
	}

	if markerIdx < 0 {
		round, err = s.intakeAnalysisRound(ctx, in, last.MessageID)
		if err != nil {
			s.intakeStoreFailure(in.ID, "intake:analysis", err)
			return
		}
		if round == 0 {
			if s.sweepIdleIntakeCards(ctx, in.ID, cards) {
				s.clearFailure(in.ID)
			}
			return
		}
	}

	atts, err := s.be.Attachments(ctx, in.ID)
	if err != nil {
		s.intakeStoreFailure(in.ID, "intake:attachments", err)
		if !time.Now().Before(cards.nextIdleSweep) {
			// The round is known, so an attachment read outage need not
			// strand its abandoned anchor. Settle cleanup on the next
			// admission, after the store backoff.
			text := cardEnded
			if ctx.Err() != nil {
				text = cardStopped
			}
			cards.final = &intakeFinalCleanup{text: text}
		}
		return
	}
	round = max(round, 1)
	finalCleanupNeeded = true
	// Full ordered history including prior user turns and assistant replies
	// so multi-turn pre-research sees the whole conversation; each turn
	// carries its role and handled flag. The latest persisted preflight
	// marker also yields the pending state and the authoritative
	// AfterPreflight cut: requester/user turns admitted strictly after the
	// confirmed delivery of that specific preflight notice are annotated
	// only when their known sender-side Feishu time also proves they were
	// sent after that delivery without exceeding the local admission time;
	// turns already queued before the notice was delivered, and every turn
	// while the notice is pending, parked or unverifiable, are never
	// annotated. Internal delivery receipts are bookkeeping only and are
	// filtered out of the model's turns entirely.
	turns := make([]Turn, 0, len(all))
	delivered := -1
	noticeState := preflightNoticeUnproven
	feedbackRecoveryKey := ""
	if pendingPreflight {
		var stageLegacy bool
		delivered, noticeState, stageLegacy = s.preflightDeliveryBarrier(ctx, in.ID, all, markerIdx)
		if noticeState == preflightNoticeOversized {
			// Oversized persisted proof on the same reads that could grant
			// proof: page the operator and stop before any model run.
			s.preflightOversizeFeedback(ctx, &in, all[markerIdx].MessageID)
			return
		}
		if through, ok := strings.CutPrefix(all[markerIdx].MessageID, "preflight:"); ok && through != "" {
			// The recovery anchors on the marker's batch, not the current turn.
			feedbackRecoveryKey = store.PreflightRecoveryKey(in.ID, through)
			// Verified terminal delivery states page the operator BEFORE any
			// model run; never a wait, resend or promotion.
			if noticeState == preflightNoticeOriginalParked {
				s.preflightNoticeStoppedFeedback(ctx, &in, through, last.MessageID)
				return
			}
			if noticeState == preflightNoticeRecoveryParked {
				s.preflightRecoveryParkedFeedback(ctx, &in, feedbackRecoveryKey, last.MessageID)
				return
			}
		}
		if stageLegacy {
			// The original is parked, qualifies for staging, and its recovery
			// row is missing: stage it once.
			s.stagePreflightRecovery(ctx, in.ID, all[markerIdx].MessageID)
		}
	}
	var receiptMS int64
	if delivered >= 0 && delivered < len(all) && !all[delivered].CreatedAt.IsZero() {
		receiptMS = all[delivered].CreatedAt.UnixMilli()
	}
	for i, r := range all {
		if r.Role == RoleAssistant && (r.Intent == store.PreflightReceiptIntent || r.Intent == store.IntakeScopeReceiptIntent) {
			continue // internal delivery receipt: never shown to the model
		}
		turn := Turn{
			MessageID:      r.MessageID,
			SenderOpenID:   r.SenderOpenID,
			Text:           r.Text,
			CreatedAt:      r.CreatedAt,
			Role:           r.Role,
			Handled:        r.Handled,
			AfterPreflight: r.Role == RoleUser && i > delivered && sentAfterReceipt(r, receiptMS),
		}
		for _, a := range atts {
			if a.MessageID == r.MessageID {
				turn.Attachments = append(turn.Attachments, AttachmentRef{
					Path: a.LocalPath, Name: a.FileName, Kind: a.FileType, Size: a.SizeBytes,
				})
			}
		}
		turns = append(turns, turn)
	}

	target, malformedTarget := activeTargetBranch(all, in.RequesterOpenID)
	var pendingQ string
	if in.DuplicateIssueKey != "" {
		pendingQ = "已发现疑似重复 Issue：" + in.DuplicateIssueKey + "。请明确：沿用已有 Issue 还是新建？"
	}
	req := Request{
		Repo:             in.Repo,
		Turns:            turns,
		PendingQuestion:  pendingQ,
		GHConfigDir:      s.ghConfigDirFor(in),
		RequesterOpenID:  in.RequesterOpenID,
		PendingPreflight: pendingPreflight,
	}
	req.phase = phaseDiscussion
	req.checkRepo = hasConcreteChange(turns)
	cancelRequested := last.SenderOpenID == in.RequesterOpenID && explicitCancellation(last.Text)
	veto := !pendingPreflight && !explicitCancellation(last.Text) && ownerCreationVeto(batch, in.RequesterOpenID)
	switch {
	case veto:
		req.checkRepo = false
	case cancelRequested:
		req.checkRepo = false
	case malformedTarget:
		s.noticeAndAdvance(ctx, &in, "建单目标分支校验失败（需要一个有效的短分支名）。"+targetBranchCorrection, last.MessageID)
		return
	default:
		// A selected target can change which scope the requester must confirm,
		// so resolve the default before authorizing a summary for that target.
		if target == "" {
			req.authority = s.authorizeSummary(ctx, in, req, all, batch)
		}
		if req.checkRepo || target != "" || req.authority.messageID != "" {
			branch, err := s.resolveDefaultBranch(ctx, in.Repo)
			if err != nil {
				if ctx.Err() == nil {
					s.noticeAndAdvance(ctx, &in, "读取仓库默认分支失败（"+ghDiagnostic(err.Error())+
						"）。请联系管理员检查 Daemon 仓库配置，恢复后在当前话题继续提交需求。", last.MessageID)
				}
				return
			}
			req.BaseBranch = branch
			if target != "" {
				if target != branch {
					req.BaseBranch = target
					req.explicitBranch = true
					req.checkRepo = true
				}
				req.authority = s.authorizeSummary(ctx, in, req, all, batch)
			}
		}
	}
	if req.authority.messageID != "" {
		req.phase = phaseSummary
		req.checkRepo = true
	}
	// Infrastructure failures can leave ordinary summary authorization
	// pending for an exact requester repeat.
	if _, codex := s.opts.Agent.(*CodexAgent); codex && req.phase == phaseSummary {
		phase, err := s.summaryFailureCardPhase(ctx, in, last.MessageID)
		if err != nil {
			s.deferFailure(in.ID)
			return
		}
		if phase == summarySnapshotRetryPhase || phase == summaryProviderAuthRetryPhase ||
			phase == summaryProviderServerRetryPhase {
			return
		}
	}
	res, aerr, retryTimeline := s.intakeWithProgress(ctx, &in, last.MessageID, req, round)
	if ctx.Err() != nil {
		return
	}
	if veto {
		reply := "好的，先保留需求，暂不建单。你可以继续补充，准备好后再告诉我建单，我会请你核对范围。"
		if aerr != nil {
			cause := ghDiagnostic(aerr.Error())
			slog.Warn("intake analysis failed", "intake", in.ID, "phase", "需求澄清", "error", cause)
			reply = "需求澄清：本轮分析未完成（" + cause + "）。" + reply
			if errors.Is(aerr, errCodexProviderAuth) {
				reply += codexProviderAuthGuidance
			}
		}
		s.noticeAndAdvance(ctx, &in, reply, last.MessageID, retryTimeline...)
		return
	}
	var branchErr *branchPreparationError
	if errors.As(aerr, &branchErr) {
		cause := ghDiagnostic(branchErr.Error())
		s.noticeAndAdvance(ctx, &in, "建单目标分支校验失败（"+cause+"）。"+targetBranchCorrection, last.MessageID, retryTimeline...)
		return
	}
	summaryTimeout := req.phase == phaseSummary && !pendingPreflight && req.authority.choice == "" &&
		ctx.Err() == nil && summaryTimedOut(aerr)
	failureLabel := "本轮分析未完成"
	if aerr == nil {
		aerr = validatePhaseResult(res, req)
		failureLabel = "分析结果没有通过校验"
	}
	if aerr != nil {
		phase := "需求澄清"
		if req.phase == phaseSummary {
			phase = "建单摘要"
		}
		cause := ghDiagnostic(aerr.Error())
		if ctx.Err() == nil {
			slog.Warn("intake analysis failed", "intake", in.ID, "phase", phase, "error", cause)
		}
		if providerCause, guidance, retryPhase := codexProviderRecovery(aerr); providerCause != "" {
			failure := fmt.Sprintf("%s：%s（%s）。%s", phase, failureLabel, providerCause, guidance)
			switch {
			case pendingPreflight && noticeState != preflightNoticeProven:
				s.noticeAndAdvance(ctx, &in, failure+"请先等待预检结果通知送达。", last.MessageID)
			case req.phase == phaseSummary && !pendingPreflight && req.authority.choice == "":
				guide := "恢复后，请需求提出人原样重发刚才的建单指令。"
				if scopeConfirmation(last.Text) {
					guide = "恢复后，请需求提出人原样重发刚才的确认消息。"
				}
				s.recordAnalysisRoundFailure(ctx, &in, last.MessageID, failure+guide, retryPhase, round, retryTimeline)
			case req.phase == phaseSummary:
				s.recordSummaryFailure(ctx, &in, last.MessageID, failure+summaryScopeRecovery(pendingPreflight))
			case pendingPreflight:
				s.noticeAndAdvance(ctx, &in, failure+"恢复后，请需求提出人说明预检尚未覆盖的具体差异，或明确确认关闭。", last.MessageID)
			default:
				s.noticeAndAdvance(ctx, &in, failure+"恢复后，请重新发送需求。", last.MessageID)
			}
			return
		}
		if summaryTimeout {
			guide := "请需求提出人原样重发刚才的建单指令。"
			if scopeConfirmation(last.Text) {
				guide = "请需求提出人原样重发刚才的确认消息。"
			}
			s.recordAnalysisRoundFailure(ctx, &in, last.MessageID,
				fmt.Sprintf("%s：%s（%s）。%s", phase, failureLabel, cause, guide), summaryTimeoutPhase, round, retryTimeline)
			return
		}
		var snapshotErr *codexSnapshotFailure
		if errors.As(aerr, &snapshotErr) {
			guide := "请管理员检查仓库快照读取环境。"
			if snapshotErr.proxyAuth {
				guide = "请管理员检查代理认证。"
			}
			failure := fmt.Sprintf("%s：%s（%s）。%s", phase, failureLabel, cause, guide)
			switch {
			case pendingPreflight && noticeState != preflightNoticeProven:
				s.noticeAndAdvance(ctx, &in, failure+"请先等待预检结果通知送达。", last.MessageID)
			case req.phase == phaseSummary && !pendingPreflight && req.authority.choice == "":
				guide := "恢复后，请需求提出人原样重发刚才的建单指令。"
				if scopeConfirmation(last.Text) {
					guide = "恢复后，请需求提出人原样重发刚才的确认消息。"
				}
				s.recordAnalysisRoundFailure(ctx, &in, last.MessageID, failure+guide, summarySnapshotRetryPhase, round, retryTimeline)
			case req.phase == phaseSummary:
				guide := "恢复后，请重新核对建单范围，再由需求提出人确认。"
				if pendingPreflight {
					guide = "恢复后，请说明预检尚未覆盖的具体差异，重新核对范围并确认。"
				}
				s.recordSummaryFailure(ctx, &in, last.MessageID, failure+guide)
			default:
				s.noticeAndAdvance(ctx, &in, failure+"恢复后，请重新发送需求。", last.MessageID)
			}
			return
		}
		if req.phase == phaseSummary && ctx.Err() == nil &&
			(!pendingPreflight || noticeState == preflightNoticeProven) {
			guide := "请补充信息，等新的范围回复送达后由需求提出人回复「" + confirmIssueText + "」。"
			if pendingPreflight {
				guide = "请补充预检尚未覆盖的具体差异，等新的范围回复送达后由需求提出人回复「" + confirmIssueText + "」。"
			}
			s.recordSummaryFailure(ctx, &in, last.MessageID, fmt.Sprintf("%s：%s（%s）。%s", phase, failureLabel, cause, guide))
			return
		}
		if !pendingPreflight {
			s.recordAnalysisRoundFailure(ctx, &in, last.MessageID,
				fmt.Sprintf("%s：%s（%s）。请补充信息或重新发送需求。", phase, failureLabel, cause), "", round, retryTimeline)
			return
		}
		s.analysisFailureForNotice(ctx, &in, last.MessageID,
			fmt.Sprintf("%s：%s（%s），点点会重试。", phase, failureLabel, cause), aerr, noticeState, feedbackRecoveryKey)
		return
	}
	if res.Intent == IntentCancel && (last.SenderOpenID != in.RequesterOpenID ||
		last.MessageID != res.DecisionMessageID || !explicitCancellation(last.Text)) {
		res = Result{Intent: IntentUnclear, Reply: "请需求提出人明确确认是否取消这条需求。"}
	}

	var override string
	if req.explicitBranch {
		override = req.BaseBranch
	}
	through := last.MessageID
	switch res.Intent {
	case IntentHold:
		// Respect the wait and fold any progress already shown.
		s.finishIntakeCard(ctx, &in, through, "hold", "已暂停这轮讨论。", retryTimeline...)
		s.recordAssistantAndAdvance(ctx, &in, "", through)
	case IntentCancel:
		if err := s.be.TransitionIntake(ctx, in.ID, StateCollecting, StateCancelled); err != nil {
			if errors.Is(err, store.ErrConflict) {
				return // already moved by another actor
			}
			s.deferFailure(in.ID)
			return
		}
		s.noticeAndAdvance(ctx, &in, "好的，这个需求已取消，不再创建 Issue。", through, retryTimeline...)
	case IntentComplete:
		if len(buildIssueBody(&in, res.Draft, override)) > maxIssueBodyBytes {
			s.noticeAndAdvance(ctx, &in, "建单摘要未完成（Issue 草稿超过正文长度上限）。请精简背景或附件转述，再核对新的建单范围。", through, retryTimeline...)
			return
		}
		s.handleComplete(ctx, &in, res, through, override, pendingPreflight)
	case IntentAlreadySatisfied:
		// Validated preflight hit: stop before dedupe/promotion, keep the
		// intake collecting and hand the decision to the requester.
		s.recordPreflightNotice(ctx, &in, res, through)
	default: // supplement / unclear
		if res.Reply == "" {
			// Fold any progress already shown for a silent result.
			s.finishIntakeCard(ctx, &in, through, "silent", "", retryTimeline...)
			s.recordAssistantAndAdvance(ctx, &in, "", through)
			return
		}
		if req.phase == phaseSummary {
			s.noticeAndAdvance(ctx, &in, "建单摘要需要补充信息，请回答："+ghDiagnostic(res.Reply), through, retryTimeline...)
			return
		}
		if res.ScopeRestatement != "" {
			if in.DuplicateIssueKey != "" {
				if err := s.be.SetDuplicate(ctx, in.ID, ""); err != nil {
					s.finishIntakeCard(ctx, &in, through, "duplicate-reset", "需求澄清未完成（"+ghDiagnostic(err.Error())+"），点点会重试。", retryTimeline...)
					s.deferFailure(in.ID)
					return
				}
			}
			s.recordScopeReply(ctx, &in, targetBranchScopePrefix(override)+scopeReplyText(res), through, scopeIntent)
			return
		}
		s.noticeAndAdvance(ctx, &in, res.Reply, through, retryTimeline...)
	}
}

// A final can park or fall back after the first sweep. Bound the idle
// sweep rate independently of round reads, which can discover a usable
// receipt on any poll. The store checks final and PATCH evidence atomically
// when deciding whether to stage recovery.
func (s *Service) sweepIdleIntakeCards(ctx context.Context, id string, cards *intakeCardCleanup) bool {
	if time.Now().Before(cards.nextIdleSweep) {
		return true
	}
	text := cardEnded
	if ctx.Err() != nil {
		text = cardStopped
	}
	settleCtx, cancel := settleContext(ctx)
	defer cancel()
	if !s.closeIntakeCards(settleCtx, id, "", text) {
		return false
	}
	cards.nextIdleSweep = time.Now().Add(intakeIdleSweepInterval)
	return true
}

func (s *Service) finishIntakeCleanup(ctx context.Context, id string, cards *intakeCardCleanup) bool {
	final := cards.final
	keepThrough := ""
	if final.retry {
		keep, err := s.keepRetryBatch(ctx, id, *final)
		if err != nil {
			s.intakeStoreFailure(id, "intake:close:verify", err)
			return false
		}
		if keep {
			keepThrough = final.through
		}
	}
	if !s.closeIntakeCards(ctx, id, keepThrough, final.text) {
		return false
	}
	cards.final = nil
	cards.sweptAll = keepThrough == ""
	if cards.sweptAll {
		cards.nextIdleSweep = time.Now().Add(intakeIdleSweepInterval)
	}
	return true
}

// A retryable exit can leave the current card open for another attempt.
// Local replay helpers can back off before round selection, so consult
// the same receipt gate then.
func (s *Service) keepRetryBatch(ctx context.Context, id string, final intakeFinalCleanup) (bool, error) {
	if final.round == 1 {
		return false, nil
	}
	current, err := s.be.IntakeByID(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil || current == nil || current.State != StateCollecting {
		return false, err
	}
	rows, err := s.be.Messages(ctx, id)
	if err != nil {
		return false, err
	}
	batch := unhandledUserRows(rows)
	if len(batch) == 0 || batch[len(batch)-1].MessageID != final.through || latestPreflightNotice(rows) >= 0 {
		return false, nil
	}
	if final.round > 1 {
		return true, nil
	}
	round, err := s.intakeAnalysisRound(ctx, *current, final.through)
	return round > 1, err
}

// Publish snapshots in one topic card, retaining short-lived tool events
// between updates. The first tool activity can surface before the heartbeat.
func (s *Service) intakeWithProgress(ctx context.Context, in *store.Intake, through string, req Request, round int) (Result, error, []string) {
	const firstUpdate = 20 * time.Second
	const heartbeat = 2 * time.Minute
	const cadence = 2 * time.Second
	type outcome struct {
		result Result
		err    error
	}
	var mu sync.Mutex
	timeline := []string{string(progressPreparing)}
	version, lastVersion := 0, 0
	var hasWork bool
	req.reportProgress = func(progress agentProgress) {
		mu.Lock()
		defer mu.Unlock()
		text := string(progress)
		if timeline[len(timeline)-1] == text {
			return
		}
		timeline = append(timeline, text)
		if len(timeline) > 10 {
			timeline = timeline[len(timeline)-10:]
		}
		version++
		if progress != progressAnalyzing && progress != progressPreparing && progress != progressWritingReply {
			hasWork = true
		}
	}
	done := make(chan outcome, 1)
	go func() {
		result, err := s.opts.Agent.Intake(ctx, req)
		done <- outcome{result, err}
	}()

	started := time.Now()
	ticker := time.NewTicker(cadence)
	defer ticker.Stop()
	anchor := intakeCardKey(in.ID, through)
	var lastSent time.Time
	update := 0
	withTiming := func(lines []string, now time.Time) []string {
		if round > 1 {
			lines = append(lines, fmt.Sprintf("第 %d 轮分析", round))
		}
		return append(lines, fmt.Sprintf("已用时 %d 秒", int(now.Sub(started).Seconds())))
	}
	publish := func(finalSnapshot bool) []string {
		now := time.Now()
		mu.Lock()
		latest := version
		first := lastSent.IsZero()
		skip := (first && (finalSnapshot || (!hasWork && now.Sub(started) < firstUpdate))) ||
			(!first && latest == lastVersion && (finalSnapshot || now.Sub(lastSent) < heartbeat))
		lines := append([]string(nil), timeline...)
		mu.Unlock()
		lines = withTiming(lines, now)
		if skip {
			return lines
		}
		key := anchor
		if round > 1 {
			key = fmt.Sprintf("%s/update/attempt/%d/%d", anchor, round, update)
		} else if !first {
			key = fmt.Sprintf("%s/update/%d", anchor, update)
		}
		// The final progress snapshot stays open until the completion card.
		if err := s.enqueueIntakeCard(ctx, in, key, "", store.IntakeCard{Anchor: anchor, Timeline: lines, Phase: "intake"}); err != nil {
			if ctx.Err() == nil {
				slog.Warn("could not enqueue intake progress", "intake", in.ID, "phase", "intake:progress",
					"error", ghDiagnostic(err.Error()))
			}
			return lines
		}
		update++
		lastSent, lastVersion = now, latest
		return lines
	}
	for {
		select {
		case finished := <-done:
			lines := publish(true)
			if round == 1 {
				lines = nil // Keep legacy first-round history hydration.
			}
			return finished.result, finished.err, lines
		case <-ctx.Done():
			<-done
			return Result{}, ctx.Err(), nil
		case <-ticker.C:
			publish(false)
		}
	}
}

func (s *Service) closeIntakeCards(ctx context.Context, id, keepThrough, text string) bool {
	if err := s.be.CloseIntakeCards(ctx, id, keepThrough, text); err != nil {
		s.intakeStoreFailure(id, "intake:close", err)
		return false
	}
	return true
}

func intakeCardKey(intakeID, through string) string {
	return "notice:intake:" + intakeID + ":card:" + through
}

func (s *Service) enqueueIntakeCard(ctx context.Context, in *store.Intake, key, text string, card store.IntakeCard) error {
	_, err := s.be.EnqueueOutbox(ctx, store.Outbox{
		Key: key, Bot: in.Bot, ChatID: in.ChatID,
		ThreadID: threadMeta(in), RootMessageID: in.RootMessageID,
		Payload: mustMarshal(store.OutboundPayload{Text: text, ReplyTo: in.RootMessageID, IntakeCard: &card}),
	})
	return err
}

func (s *Service) finishIntakeCard(ctx context.Context, in *store.Intake, through, suffix, text string, timeline ...string) {
	anchor := intakeCardKey(in.ID, through)
	if _, err := s.be.OutboxItem(ctx, anchor); err != nil {
		if !errors.Is(err, store.ErrNotFound) && ctx.Err() == nil {
			slog.Warn("could not look up intake progress card", "intake", in.ID, "phase", "intake:finalize",
				"cause", store.RootReactionPersistenceCause(err))
		}
		return
	}
	if err := s.enqueueIntakeCard(ctx, in, anchor+"/"+suffix, text, store.IntakeCard{
		Anchor: anchor, Finished: true, CardOnly: true, Timeline: timeline,
	}); err != nil && ctx.Err() == nil {
		slog.Warn("could not finalize intake card", "intake", in.ID, "phase", "intake:finalize",
			"cause", store.RootReactionPersistenceCause(err))
	}
}

const codexProviderAuthGuidance = "请联系管理员检查 Codex 服务密钥。"

func codexProviderRecovery(err error) (cause, guidance, retryPhase string) {
	if errors.Is(err, errCodexProviderAuth) {
		return codexProviderAuthCause, codexProviderAuthGuidance, summaryProviderAuthRetryPhase
	}
	var serverErr *codexProviderServerFailure
	if errors.As(err, &serverErr) {
		return serverErr.Error(), "", summaryProviderServerRetryPhase
	}
	return "", "", ""
}

func (s *Service) handleComplete(ctx context.Context, in *store.Intake, res Result, through, override string, pendingPreflight bool) {
	if in.DuplicateIssueKey == "" {
		issues, err := s.opts.GitHub.ListOpenIssues(ctx, s.ghConfigDirFor(*in), in.Repo)
		if err != nil {
			s.noticeAndAdvance(ctx, in, "查找相似 Issue 未完成（"+ghDiagnostic(err.Error())+"）。请补充或重新说明需求，以便重新核对建单范围。", through)
			return
		}
		// No pending duplicate question yet: check candidates via the
		// narrow dedupe prompt; no guessed candidates. On analysis failure
		// or an invalid candidate we NEVER create an issue; retry with
		// backoff on the unchanged batch instead.
		if len(issues) > 0 {
			dup, derr := s.opts.Agent.Dedupe(ctx, DedupeRequest{
				Repo:       in.Repo,
				Draft:      *res.Draft,
				Candidates: issues,
			})
			if derr != nil {
				if cause, guidance, _ := codexProviderRecovery(derr); cause != "" {
					slog.Warn("intake dedupe failed", "intake", in.ID, "phase", "相似 Issue 核对", "error", cause)
					s.recordSummaryFailure(ctx, in, through, "相似 Issue 核对未完成（"+cause+"）。"+
						guidance+summaryScopeRecovery(pendingPreflight))
					return
				}
				s.finishIntakeCard(ctx, in, through, "dedupe-retry", "相似 Issue 核对未完成（"+ghDiagnostic(derr.Error())+"），点点会重试。")
				s.deferFailure(in.ID)
				return
			}
			if dup.DuplicateIssue > 0 {
				var ref IssueRef
				for _, it := range issues {
					if it.Number == dup.DuplicateIssue {
						ref = it
						break
					}
				}
				if ref.Number == 0 {
					// Invalid candidate (hallucinated number): no create.
					s.finishIntakeCard(ctx, in, through, "dedupe-retry", "相似 Issue 核对未完成，点点会重试。")
					s.deferFailure(in.ID)
					return
				}
				key := issueKey(in.Repo, ref.Number)
				if err := s.be.SetDuplicate(ctx, in.ID, key); err != nil {
					// Persistence failure: NEVER fall through to createIssue —
					// the proposer must still choose reuse/new. Keep the
					// batch unhandled with bounded backoff and retry.
					s.deferFailure(in.ID)
					return
				}
				// The duplicate question also needs confirmed delivery
				// before the requester can choose a destination.
				s.recordScopeReply(ctx, in, targetBranchScopePrefix(override)+fmt.Sprintf(
					"发现一个很相似的已有 Issue #%d（%s），是要沿用这个 Issue，还是要新建一个？（请需求提出人回复「沿用」或「新建」）",
					ref.Number, ghDiagnostic(ref.Title)), through, duplicateIntent)
				return
			}
		}
		s.createIssue(ctx, in, res, through, override)
		return
	}

	// A duplicate question is pending: the ORIGINAL requester must choose.
	switch strings.ToLower(strings.TrimSpace(res.DuplicateChoice)) {
	case DupChoiceReuse:
		num := issueNumberFromKey(in.DuplicateIssueKey)
		if num <= 0 || num != res.DuplicateIssue {
			// Corrupt duplicate key: forget it and re-run dedupe next round.
			_ = s.be.SetDuplicate(ctx, in.ID, "")
			s.deferFailure(in.ID)
			return
		}
		ref, gerr := s.opts.GitHub.GetIssue(ctx, s.ghConfigDirFor(*in), in.Repo, num)
		if gerr != nil || ref.Number != num {
			// Existing issue data unavailable: keep waiting, re-ask.
			s.noticeAndAdvance(ctx, in, "已有 Issue 核对未完成（"+duplicateLookupCause(gerr)+"）。请补充或重新说明需求，以便核对建单范围。", through)
			return
		}
		s.promoteExistingIssue(ctx, in, ref, through)
	case DupChoiceNew:
		s.createIssue(ctx, in, res, through, override)
	default:
		s.noticeAndAdvance(ctx, in, fmt.Sprintf("请明确：是沿用已有 Issue（%s），还是新建一个？", in.DuplicateIssueKey), through)
	}
}

// claimPromotion performs the confirmed CAS collect→promoting; ErrConflict
// means a newer unhandled user message superseded the batch or another
// actor moved the intake — both are safe no-ops for this attempt.
func (s *Service) claimPromotion(ctx context.Context, in *store.Intake, through string) bool {
	if err := s.be.ClaimPromotion(ctx, in.ID, through); err != nil {
		if errors.Is(err, store.ErrConflict) {
			s.finishIntakeCard(ctx, in, through, "superseded", "本轮提交已暂停，点点会按最新消息继续处理。")
		} else {
			slog.Warn("could not claim intake promotion", "intake", in.ID, "phase", "intake:claim",
				"error", ghDiagnostic(err.Error()))
			s.deferFailure(in.ID)
		}
		return false
	}
	return true
}

// markIssueCreateStarted writes the durable issue-create journal marker
// together with this attempt's exact ordered manual attachment list,
// directly before the gh issue create dispatch. It returns true only when
// the marker is verified as written; the create is never dispatched
// otherwise. On a marker failure the phase is classified from the durable
// journal first: still promoting with the pre-create marker proves nothing
// was dispatched (attachment-phase abort, reopen-only repair), while any
// other durable state — including an unreadable row — is treated
// conservatively as a possible create, because the exact external dispatch
// cannot be made atomic with the local journal and a marker that may have
// committed must not be replayed.
func (s *Service) markIssueCreateStarted(ctx context.Context, in *store.Intake, manual []string, through string) bool {
	err := s.be.MarkIssueCreateStarted(ctx, in.ID, manual)
	if err == nil {
		return true
	}
	slog.Warn("issue-create marker write did not verify; consulting durable journal",
		"intake", in.ID, "error", ghDiagnostic(err.Error()))
	readCtx, cancel := settleContext(ctx)
	defer cancel()
	if fresh, ferr := s.be.IntakeByID(readCtx, in.ID); ferr == nil && fresh != nil &&
		fresh.State == StatePromoting && fresh.PromotionPhase == store.PromotionPreCreate {
		// Provably still pre-create: no create was dispatched.
		s.abortPromotionPreCreate(ctx, *fresh, through, fmt.Errorf("record issue-create marker: %w", err))
		return false
	}
	// Conservative possible create: the marker may have committed or the
	// row moved; never dispatch, and never offer --reopen.
	s.markPromotionUnknown(ctx, *in, fmt.Errorf("issue-create marker write uncertain: %w", err))
	s.finishIntakeCard(ctx, in, through, "issue-unknown", "本轮建单已暂停，管理员会跟进处理。")
	return false
}

// createIssue performs the atomic claim→settle-attachments→mark→gh-create→
// complete flow for a confirmed NEW issue. Attachment uploads settle before
// the create is dispatched (see attachment_promotion.go); the durable
// issue-create marker is written with this attempt's manual snapshot
// directly before gh issue create, which is called exactly once per
// attempt; any failure or timeout after entering promoting records
// promotion_unknown ONCE and never retries automatically. A process death
// in the marker→dispatch gap is conservatively treated as a possible
// create: the create is never replayed.
func (s *Service) createIssue(ctx context.Context, in *store.Intake, res Result, through string, override ...string) {
	base := buildIssueBody(in, res.Draft, override...)
	if len(base) > maxIssueBodyBytes {
		s.noticeAndAdvance(ctx, in, "Issue 草稿超过正文长度上限。请精简背景或附件转述后，再确认建单。", through)
		return
	}
	// Preflight BEFORE the claim: the only GitHub call here is the lazy
	// repository-id GET, run only when a potentially uploadable pending
	// image remains, and its failure keeps the intake collecting with a
	// bounded redacted notice inviting a fresh confirmation.
	plan, err := s.planAttachmentUploads(ctx, in, through, len(base))
	if err != nil {
		s.noticeAndAdvance(ctx, in, attachmentPreflightNotice(err), through)
		return
	}
	if !s.claimPromotion(ctx, in, through) {
		return
	}
	attachments, manual, ok := s.settleAttachmentUploads(ctx, in, plan, through, len(base))
	if !ok {
		// The settle phase already recorded promotion_unknown with the
		// attachment-phase notice; no create was dispatched.
		return
	}
	body := appendAttachmentsSection(base, attachments)
	if len(body) > maxIssueBodyBytes {
		// Cannot happen by construction (each image reserves its exact
		// final canonical-URL size before upload); guard anyway.
		s.abortPromotionPreCreate(ctx, *in, through, errors.New("issue body exceeds the length limit after attachments"))
		return
	}
	// Guard: never dispatch the create mutation on a canceled context; no
	// call has run, so this aborts pre-create instead of guessing unknown.
	if err := ctx.Err(); err != nil {
		s.abortPromotionPreCreate(ctx, *in, through, err)
		return
	}
	// Durable issue-create journal marker, stamped with this attempt's exact
	// ordered manual list (possibly empty) directly before the dispatch —
	// for every newly created issue, with or without files. If the marker
	// cannot be verified as written, the create is never dispatched.
	if !s.markIssueCreateStarted(ctx, in, manual, through) {
		return
	}
	ref, err := s.opts.GitHub.CreateIssue(ctx, s.ghConfigDirFor(*in), in.Repo, CreateIssueRequest{
		Title: res.Draft.Title,
		Body:  body,
	})
	if err != nil {
		// The mutation may or may not have happened: unknown, never reopen.
		s.markPromotionUnknown(ctx, *in, err)
		s.finishIntakeCard(ctx, in, through, "issue-unknown", "创建 Issue 的结果待核对。")
		return
	}
	if !s.completePromotion(ctx, in, ref, through, PromotionReceipts(createdIssueReceiptHead(ref.URL, res.Draft), manual)) {
		return
	}
	// Normal success: no duplicate notice; just record history and advance.
	s.recordAssistantAndAdvance(ctx, in, "已建 Issue：#"+fmt.Sprint(ref.Number), through)
}

// promoteExistingIssue binds this thread to an existing issue without
// mutating it (reuse path), after validating the issue is still live.
func (s *Service) promoteExistingIssue(ctx context.Context, in *store.Intake, ref IssueRef, through string) {
	key := issueKey(in.Repo, ref.Number)
	// If the issue is bound to a DIFFERENT topic, remain collecting and
	// explain that a new issue can be created explicitly.
	if b, err := s.be.BindingByIssue(ctx, key); err == nil && b != nil &&
		!(b.Bot == in.Bot && b.ChatID == in.ChatID && b.RootMessageID == in.RootMessageID) {
		s.noticeAndAdvance(ctx, in, "这个 Issue 已关联到其他话题，不能重复沿用；如需为本次需求单独建一个新 Issue，请回复「新建」。", through)
		return
	}
	if !s.claimPromotion(ctx, in, through) {
		return
	}
	if !s.completePromotion(ctx, in, ref, through, []string{fmt.Sprintf("好的，沿用已有 Issue：%s", ref.URL)}) {
		return
	}
	s.recordAssistantAndAdvance(ctx, in, "沿用已有 Issue：#"+fmt.Sprint(ref.Number), through)
}

// completePromotion atomically commits the binding plus the durable outbox
// rows: exactly ONE primary receipt reply, any additional bounded receipt
// replies for a long manual-attachment list (each with a stable key), and
// ONE durable scan row. Every receipt row carries the intake root as
// RootMessageID and the actual thread metadata; the scan payload carries
// the canonical repo. On ambiguous completion it records promotion_unknown
// once and never replays.
func (s *Service) completePromotion(ctx context.Context, in *store.Intake, ref IssueRef, through string, receiptTexts []string) bool {
	if len(receiptTexts) == 0 {
		receiptTexts = []string{""}
	}
	key := issueKey(in.Repo, ref.Number)
	binding := store.Binding{
		IssueKey:        key,
		Bot:             in.Bot,
		ChatID:          in.ChatID,
		RootMessageID:   in.RootMessageID,
		ThreadID:        in.ThreadID,
		RequesterOpenID: in.RequesterOpenID,
	}
	thread := threadMeta(in)
	card := &store.IntakeCard{Anchor: intakeCardKey(in.ID, through), Finished: true}
	receipt := store.Outbox{
		Key:           "notify:" + key + ":promoted",
		Bot:           in.Bot,
		ChatID:        in.ChatID,
		RootMessageID: in.RootMessageID,
		ThreadID:      thread,
		IssueKey:      key,
		Payload: mustMarshal(store.OutboundPayload{
			Text: receiptTexts[0], ReplyTo: in.RootMessageID, IntakeCard: card,
		}),
	}
	scan := store.Outbox{
		Key:           "scan:" + key,
		Bot:           in.Bot,
		ChatID:        in.ChatID,
		RootMessageID: in.RootMessageID,
		ThreadID:      thread,
		IssueKey:      key,
		Payload:       mustMarshal(store.OutboundPayload{ScanRepo: strings.ToLower(in.Repo)}),
	}
	// A long manual list continues in additional bounded receipt replies,
	// each with its own stable key, all committed in this one transaction.
	items := []store.Outbox{receipt, scan}
	for i, text := range receiptTexts[1:] {
		items = append(items, store.Outbox{
			Key:           fmt.Sprintf("notify:%s:promoted:%d", key, i+2),
			Bot:           in.Bot,
			ChatID:        in.ChatID,
			RootMessageID: in.RootMessageID,
			ThreadID:      thread,
			IssueKey:      key,
			Payload: mustMarshal(store.OutboundPayload{
				Text: text, ReplyTo: in.RootMessageID,
			}),
		})
	}
	if err := s.be.CompletePromotion(ctx, in.ID, binding, items...); err != nil {
		if errors.Is(err, store.ErrConflict) {
			// Maybe the same binding was already committed for this thread
			// by a replay; if so treat it as success, otherwise unknown.
			if b, berr := s.be.BindingByIssue(ctx, key); berr == nil && b != nil &&
				b.RootMessageID == in.RootMessageID && b.Bot == in.Bot && b.ChatID == in.ChatID {
				return true
			}
		}
		s.markPromotionUnknown(ctx, *in, err)
		s.finishIntakeCard(ctx, in, through, "issue-unknown", "创建 Issue 的结果待核对。")
		return false
	}
	return true
}

// markPromotionUnknown transitions promoting→promotion_unknown, refetches
// the intake to get the exact UpdatedAt, and enqueues the shared,
// once-per-transition admin notice. The cause is tagged with the issue
// create/completion phase: attachment uploads are contractually settled
// before create, so this failure is genuinely ambiguous about the issue
// only, and attachment rows are never re-fetched to reclassify it.
func (s *Service) markPromotionUnknown(ctx context.Context, in store.Intake, cause error) {
	s.recordPromotionUnknown(ctx, in, issueCreatePhaseCause(cause))
}

// noticeAndAdvance enqueues a reply notice, records the assistant history
// row, and advances the handled watermark only when the notice is durably
// enqueued.
func (s *Service) noticeAndAdvance(ctx context.Context, in *store.Intake, text, through string, timeline ...string) bool {
	if err := s.enqueueIntakeCard(ctx, in, "notice:intake:"+in.ID+":reply:"+through, text, store.IntakeCard{
		Anchor: intakeCardKey(in.ID, through), Finished: true, Timeline: timeline,
	}); err != nil {
		if ctx.Err() == nil {
			slog.Warn("could not enqueue intake reply", "intake", in.ID, "phase", "intake:reply",
				"error", ghDiagnostic(err.Error()))
		}
		s.deferFailure(in.ID)
		return false
	}
	return s.recordAssistantAndAdvance(ctx, in, text, through)
}

// recordAssistantAndAdvance appends the assistant history record under a
// stable id and advances the handled watermark; text may be empty.
func (s *Service) recordAssistantAndAdvance(ctx context.Context, in *store.Intake, text, through string) bool {
	if _, err := s.be.AddMessage(ctx, store.Message{
		IntakeID:  in.ID,
		MessageID: "assistant:" + through,
		Role:      RoleAssistant,
		Text:      text,
		CreatedAt: time.Now(),
	}); err != nil {
		s.deferFailure(in.ID)
		return false
	}
	if err := s.be.MarkMessagesHandled(ctx, in.ID, through); err != nil {
		s.deferFailure(in.ID)
		return false
	}
	s.clearFailure(in.ID)
	return true
}

func (s *Service) resolveDefaultBranch(ctx context.Context, repo string) (string, error) {
	if s.opts.DefaultBranch == nil {
		return "", errors.New("Daemon 仓库配置读取未配置")
	}
	branch, err := s.opts.DefaultBranch(ctx, repo)
	if err != nil {
		return "", err
	}
	if branch == "" {
		return "", errors.New("Daemon 仓库配置缺少 base_branch")
	}
	if err := validateBranch(ctx, branch); err != nil {
		return "", err
	}
	return branch, nil
}

func (s *Service) ghConfigDirFor(in store.Intake) string {
	if r, ok := s.routeFor(in.Bot, in.ChatID); ok {
		return r.GHConfigDir
	}
	return ""
}

// unhandledUserRows returns unhandled, user-authored rows in store
// (admission) order.
func unhandledUserRows(rows []store.Message) []store.Message {
	var out []store.Message
	for _, r := range rows {
		if r.Handled || r.Role != RoleUser {
			continue
		}
		out = append(out, r)
	}
	return out
}

func duplicateLookupCause(err error) string {
	if err != nil {
		return ghDiagnostic(err.Error())
	}
	return "返回的 Issue 编号与待沿用编号不一致"
}

func issueNumberFromKey(key string) int {
	i := strings.LastIndexByte(key, '#')
	if i < 0 {
		return 0
	}
	n := 0
	for _, c := range key[i+1:] {
		if c < '0' || c > '9' {
			return 0
		}
		n = n*10 + int(c-'0')
	}
	return n
}

const assistantIntentPreflight = "preflight_satisfied"

// Preflight notices have independent keys so an earlier reply for the same
// batch cannot shadow the evidence on recovery. The key layout is owned by
// the store, which also commits the delivery receipt keyed to it.
func preflightNoticeKey(intakeID, through string) string {
	return store.PreflightNoticeKey(intakeID, through)
}

func latestPreflightNotice(rows []store.Message) int {
	for i := len(rows) - 1; i >= 0; i-- {
		if rows[i].Role == RoleAssistant && rows[i].Intent == assistantIntentPreflight {
			return i
		}
	}
	return -1
}

// preflightNoticeState classifies the confirmed-delivery evidence of the
// latest preflight notice for feedback wording: unproven (pending, missing,
// or parked with a recovery that is not itself parked), original-parked
// (parked original whose recovery row is missing and which fails the
// shared staging predicate — terminally stopped, operator page names the
// original key), recovery-parked (the staged plain-text recovery expired
// into parked state, needing an operator check), oversized (persisted
// proof exceeds the transport budget on the notice or recovery row — never
// honored, operator report only), or proven (confirmed delivered —
// original card path or recovery text path — with the exact matching
// handled receipt).
type preflightNoticeState int

const (
	preflightNoticeUnproven preflightNoticeState = iota
	preflightNoticeOriginalParked
	preflightNoticeRecoveryParked
	preflightNoticeOversized
	preflightNoticeProven
)

// isPreflightTimingError reports whether a validation/analysis failure is
// one of the two preflight decision-timing sentinels.
func isPreflightTimingError(err error) bool {
	return errors.Is(err, errPreflightDecisionTiming) || errors.Is(err, errPreflightCitationTiming)
}

// preflightDeliveryBarrier returns the admission-order position of the
// matching handled internal delivery receipt after the latest preflight
// marker, the notice's delivery-evidence state, and whether the legacy
// recovery staging is needed (the original row is parked AND its recovery
// row is missing). The position is -1 when the notice is missing, still
// pending, parked past the retry deadline, or has no confirmed remote
// message id.
//
// The original card path is unchanged: a notice confirmed delivered with a
// remote id but recorded before receipts existed gets a fresh barrier at
// the CURRENT tail of the conversation — never backdated — so turns
// admitted up to that moment stay ineligible until a fresh turn follows
// the receipt.
//
// The recovery path is consulted ONLY for a parked original row and adds a
// second proof without any synthesis or backfill: only the recovery row
// itself confirmed sent with a nonempty remote id AND its exact matching
// handled internal receipt (already committed atomically by the recovery
// completion) establishes the barrier. A sent recovery without its receipt
// proves nothing and never gets a synthesized one.
func (s *Service) preflightDeliveryBarrier(ctx context.Context, intakeID string, rows []store.Message, markerIdx int) (int, preflightNoticeState, bool) {
	through, ok := strings.CutPrefix(rows[markerIdx].MessageID, "preflight:")
	if !ok || through == "" {
		return -1, preflightNoticeUnproven, false
	}
	key := preflightNoticeKey(intakeID, through)
	item, err := s.be.OutboxItem(ctx, key)
	if err != nil {
		// A missing notice row is the ordinary not-yet-enqueued state; any
		// other lookup failure is logged sanitized and fails closed.
		if !errors.Is(err, store.ErrNotFound) && ctx.Err() == nil {
			slog.Warn("preflight notice lookup failed; notice stays unproven",
				"intake", intakeID, "error", ghDiagnostic(err.Error()))
		}
		return -1, preflightNoticeUnproven, false
	}
	if item.PreflightProofOversized() {
		// Oversized proof never grants proof, whatever its delivery state.
		return -1, preflightNoticeOversized, false
	}
	if item.Status == store.OutboxSent && strings.TrimSpace(item.MessageID) != "" {
		receiptID := store.PreflightReceiptMessageID(key)
		for i, r := range rows {
			if i > markerIdx && r.Role == RoleAssistant && r.Handled &&
				r.Intent == store.PreflightReceiptIntent && r.MessageID == receiptID {
				return i, preflightNoticeProven, false
			}
		}
		if _, err := s.be.AddMessage(ctx, store.Message{
			IntakeID:  intakeID,
			MessageID: receiptID,
			Role:      RoleAssistant,
			Intent:    store.PreflightReceiptIntent,
			Text:      store.PreflightReceiptText,
			CreatedAt: time.Now(),
		}); err != nil {
			if ctx.Err() == nil {
				slog.Warn("preflight delivery receipt could not be established; notice stays unproven",
					"intake", intakeID, "error", ghDiagnostic(err.Error()))
			}
			return -1, preflightNoticeUnproven, false
		}
		// The fresh receipt sits at the tail of the admission order: no turn
		// already stored can be after it, and every later admission is.
		return len(rows), preflightNoticeProven, false
	}
	if item.Status != store.OutboxParked {
		// Pending/missing/unproven (and sent-empty) originals never consult
		// the recovery row.
		return -1, preflightNoticeUnproven, false
	}
	// Parked original: only the recovery row can restore proof.
	recoveryKey := store.PreflightRecoveryKeyForNotice(key)
	recovery, err := s.be.OutboxItem(ctx, recoveryKey)
	if errors.Is(err, store.ErrNotFound) {
		// Legacy row parked without recovery staging: stage it on this turn
		// only when the parked original still qualifies (shared predicate);
		// otherwise delivery is terminally stopped with no automatic
		// recovery record.
		if item.CanStagePreflightRecovery() {
			return -1, preflightNoticeUnproven, true
		}
		return -1, preflightNoticeOriginalParked, false
	}
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("preflight recovery lookup failed; notice stays unproven",
				"intake", intakeID, "error", ghDiagnostic(err.Error()))
		}
		return -1, preflightNoticeUnproven, false
	}
	if recovery.PreflightProofOversized() {
		// An oversized recovery row proves nothing either.
		return -1, preflightNoticeOversized, false
	}
	if recovery.Status == store.OutboxParked {
		// Even the recovery expired: operator check/report is the only way
		// forward.
		return -1, preflightNoticeRecoveryParked, false
	}
	if recovery.Status != store.OutboxSent || strings.TrimSpace(recovery.MessageID) == "" {
		// Pending or otherwise unproven recovery: ask to wait.
		return -1, preflightNoticeUnproven, false
	}
	receiptID := store.PreflightReceiptMessageID(recoveryKey)
	for i, r := range rows {
		if i > markerIdx && r.Role == RoleAssistant && r.Handled &&
			r.Intent == store.PreflightReceiptIntent && r.MessageID == receiptID {
			return i, preflightNoticeProven, false
		}
	}
	// No synth/backfill: a sent recovery without its receipt proves nothing.
	return -1, preflightNoticeUnproven, false
}

// stagePreflightRecovery stages the durable plain-text recovery for a
// parked preflight notice row whose recovery row is missing, exactly once
// per intake turn. Storage failures are logged with a bounded redacted
// cause under the explicit recovery phase and arm the ordinary per-intake
// backoff; the next intake turn retries.
func (s *Service) stagePreflightRecovery(ctx context.Context, intakeID, markerMessageID string) {
	through, ok := strings.CutPrefix(markerMessageID, "preflight:")
	if !ok || through == "" {
		return
	}
	staged, err := s.be.StagePreflightRecovery(ctx, preflightNoticeKey(intakeID, through))
	if err == nil {
		if staged && ctx.Err() == nil {
			slog.Info("preflight plain-text recovery staged for the parked notice",
				"intake", intakeID, "phase", "preflight:recovery")
		}
		return
	}
	if ctx.Err() == nil {
		slog.Warn("preflight recovery staging failed; parked notice stays without recovery",
			"intake", intakeID, "phase", "preflight:recovery", "error", ghDiagnostic(err.Error()))
	}
	s.deferFailure(intakeID)
}

// preflightNoticeStoppedFeedback pages the operator about the terminally
// parked ORIGINAL notice row (no automatic recovery record exists) under a
// stable per-turn plain-text key: safe reason, exact original outbox key,
// intake, the --status parked_outbox check and a report to the Feishu
// Bridge maintainers. No wait, no resend; reprocessing dedupes on the key.
func (s *Service) preflightNoticeStoppedFeedback(ctx context.Context, in *store.Intake, noticeThrough, turnID string) {
	noticeKey := preflightNoticeKey(in.ID, noticeThrough)
	slog.Warn("parked preflight notice without an automatic recovery record; delivery stopped",
		"intake", in.ID, "phase", "preflight:notice-delivery")
	text := fmt.Sprintf("⚠️ 预检结果通知已停放，且没有可用的自动恢复记录，投递已终止。"+
		"请管理员运行 clickvibe-feishu --config <配置文件路径> --status（非默认安装请填实际配置路径），"+
		"核对以下 key 是否出现在 parked_outbox 中（intake %s），并将 key 与状态报告给 Feishu Bridge 维护人员：%s。",
		in.ID, noticeKey)
	if err := s.enqueueNotice(ctx, in, "preflight-stopped:"+turnID, text, in.RootMessageID); err != nil && ctx.Err() == nil {
		slog.Warn("could not enqueue terminal-parked notice feedback",
			"intake", in.ID, "phase", "preflight:text", "error", ghDiagnostic(err.Error()))
	}
	s.deferFailure(in.ID)
}

// preflightRecoveryParkedFeedback pages the operator when the staged
// recovery itself expired into parked, under the existing per-turn key and
// copy — now also before any model run.
func (s *Service) preflightRecoveryParkedFeedback(ctx context.Context, in *store.Intake, recoveryKey, turnID string) {
	slog.Warn("staged preflight recovery expired into parked; delivery stopped",
		"intake", in.ID, "phase", "preflight:notice-delivery")
	text := "预检结果卡片和补发文字均未能确认送达。本轮确认暂不生效。\n" +
		fmt.Sprintf("请管理员运行 clickvibe-feishu --config <配置文件路径> --status（非默认安装请填实际配置路径），核对 parked_outbox 中的投递（key %s，intake %s），并将投递状态报告给 Feishu Bridge 维护人员。", recoveryKey, in.ID)
	if err := s.enqueueNotice(ctx, in, "preflight-parked:"+turnID, text, in.RootMessageID); err != nil && ctx.Err() == nil {
		slog.Warn("could not enqueue preflight feedback",
			"intake", in.ID, "phase", "preflight:text", "error", ghDiagnostic(err.Error()))
	}
	s.deferFailure(in.ID)
}

// Feishu creation and local delivery/admission times have millisecond
// precision. A tie with the delivery receipt cannot establish ordering.
func sentAfterReceipt(r store.Message, receiptMS int64) bool {
	sentMS := r.SentAt.UnixMilli()
	return receiptMS > 0 && sentMS > receiptMS && sentMS <= r.CreatedAt.UnixMilli()
}

// unhandledPreflightBatch identifies the original batch if the persisted
// notice still needs to be queued or its messages marked handled.
func unhandledPreflightBatch(rows []store.Message, markerIdx int) (string, bool) {
	if markerIdx < 0 {
		return "", false
	}
	through, ok := strings.CutPrefix(rows[markerIdx].MessageID, "preflight:")
	if !ok || through == "" {
		return "", false
	}
	for _, row := range rows[:markerIdx] {
		if row.Role == RoleUser && row.MessageID == through {
			return through, !row.Handled
		}
	}
	return "", false
}

func (s *Service) recordPreflightNotice(ctx context.Context, in *store.Intake, res Result, through string) {
	text, ok := preflightNoticeText(res)
	if !ok {
		// The complete first evidence plus structure and question cannot fit
		// the transport budget: fail safely BEFORE any persistence — no
		// marker, no outbox row; the batch stays pending for retry.
		slog.Warn("preflight proof does not fit the outgoing budget; nothing persisted",
			"intake", in.ID, "phase", "preflight:render")
		s.analysisFailure(ctx, in, through, "本轮预检结果无法在长度限制内安全发送。请精简需求后重新发送。")
		return
	}
	// Record the outcome before queueing the reply so replay cannot rerun
	// the model and replace the already-satisfied decision.
	if _, err := s.be.AddMessage(ctx, store.Message{
		IntakeID:  in.ID,
		MessageID: "preflight:" + through,
		Role:      RoleAssistant,
		Text:      text,
		Intent:    assistantIntentPreflight,
		CreatedAt: time.Now(),
	}); err != nil {
		slog.Warn("preflight marker append failed", "phase", "preflight:marker",
			"intake", in.ID, "error", ghDiagnostic(err.Error()))
		s.deferFailure(in.ID)
		return
	}
	s.enqueuePreflightNotice(ctx, in, text, through)
}

func (s *Service) enqueuePreflightNotice(ctx context.Context, in *store.Intake, text, through string) {
	// A duplicate choice about the original scope cannot apply to a
	// subsequent request that describes a different scope.
	if in.DuplicateIssueKey != "" {
		if err := s.be.SetDuplicate(ctx, in.ID, ""); err != nil {
			slog.Warn("preflight duplicate reset failed", "phase", "preflight:duplicate-reset",
				"intake", in.ID, "error", ghDiagnostic(err.Error()))
			s.deferFailure(in.ID)
			return
		}
	}
	if err := s.enqueueIntakeCard(ctx, in, preflightNoticeKey(in.ID, through), text, store.IntakeCard{
		Anchor: intakeCardKey(in.ID, through), Finished: true,
	}); err != nil {
		slog.Warn("preflight notice enqueue failed", "phase", "preflight:notice-enqueue",
			"intake", in.ID, "error", ghDiagnostic(err.Error()))
		s.deferFailure(in.ID)
		return
	}
	if err := s.be.MarkMessagesHandled(ctx, in.ID, through); err != nil {
		slog.Warn("preflight watermark advance failed", "phase", "preflight:watermark",
			"intake", in.ID, "error", ghDiagnostic(err.Error()))
		s.deferFailure(in.ID)
		return
	}
	s.clearFailure(in.ID)
}

// preflightNoticeText renders the bounded plain-language preflight notice.
// Mandatory: the heading, the COMPLETE first evidence entry, and the full
// requester question — without those no notice is produced (ok=false).
// Remaining evidence entries follow in order as complete lines while they
// fit; the model Reply is optional and omitted when it does not fit after
// the priority evidence. Nothing is clipped, partial or fabricated. The
// builder stays bounded: a running rune counter sizes each complete line
// before it is written, so dropped evidence is never rendered or joined.
func preflightNoticeText(res Result) (string, bool) {
	const heading = "点点核对了当前分支的代码，发现已经有对应的功能或修复。\n"
	const proofHeader = "\n核对到的依据：\n"
	const question = "\n如果不需要再建 Issue，请回复确认关闭（如「不用建了」）；如果还有没覆盖到的差异，请描述具体差异，并明确要求新建 Issue。"
	var b strings.Builder
	b.WriteString(heading)
	b.WriteString(proofHeader)
	runes := utf8.RuneCountInString(heading) + utf8.RuneCountInString(proofHeader)
	questionRunes := utf8.RuneCountInString(question)
	linePunctuationRunes := utf8.RuneCountInString("- ：\n")
	wroteFirst := false
	for _, ev := range res.PreflightEvidence {
		path, fact := strings.TrimSpace(ev.Path), strings.TrimSpace(ev.Fact)
		if path == "" || fact == "" {
			continue // never render a partial evidence entry
		}
		lineRunes := linePunctuationRunes + utf8.RuneCountInString(path) + utf8.RuneCountInString(fact)
		if runes+lineRunes+questionRunes > feishu.MaxPlainOutgoingRunes {
			if !wroteFirst {
				return "", false // the complete first entry itself cannot fit
			}
			break // later entries stay in order; nothing partial
		}
		fmt.Fprintf(&b, "- %s：%s\n", path, fact)
		runes += lineRunes
		wroteFirst = true
	}
	if !wroteFirst {
		return "", false
	}
	b.WriteString(question)
	body := b.String()
	reply := strings.TrimSpace(res.Reply)
	if reply != "" && runes+questionRunes+utf8.RuneCountInString(reply)+1 <= feishu.MaxPlainOutgoingRunes {
		return heading + reply + "\n" + body[len(heading):], true
	}
	return body, true
}

// preflightOversizeFeedback pages the operator about a persisted oversized
// proof under a stable per-proof key: it identifies the original outbox key
// and intake, points at the existing status surface (check parked_outbox,
// with the --config path note for nondefault installs) and asks the
// operator to report the key and status to Bridge maintainers — never a
// wait or resend.
func (s *Service) preflightOversizeFeedback(ctx context.Context, in *store.Intake, markerMessageID string) {
	through, ok := strings.CutPrefix(markerMessageID, "preflight:")
	if !ok || through == "" {
		return
	}
	noticeKey := preflightNoticeKey(in.ID, through)
	slog.Warn("oversized preflight proof detected; delivery and receipts stopped",
		"intake", in.ID, "phase", "preflight:oversize")
	text := fmt.Sprintf("⚠️ 预检结果文本超过可发送长度上限，已停止投递与采信。"+
		"请管理员运行 clickvibe-feishu --config <配置文件路径> --status（非默认安装请填实际配置路径），"+
		"核对以下 key 是否出现在 parked_outbox 中（intake %s），并将 key 与状态报告给 Feishu Bridge 维护人员：%s、%s。"+
		"在管理员处理前，本轮确认暂不生效，请勿人工建单。", in.ID, noticeKey, store.PreflightRecoveryKeyForNotice(noticeKey))
	if err := s.enqueueNotice(ctx, in, "preflight-oversize:"+through, text, in.RootMessageID); err != nil && ctx.Err() == nil {
		slog.Warn("could not enqueue oversized-proof feedback",
			"intake", in.ID, "phase", "preflight:text", "error", ghDiagnostic(err.Error()))
	}
	s.deferFailure(in.ID)
}

func intakeAnalysisFailureKey(id, through string) string {
	return "notice:intake:" + id + ":analysis-retry:" + through
}

func intakeAnalysisRoundKey(id, through string, round int) string {
	key := intakeAnalysisFailureKey(id, through)
	if round > 1 {
		key += fmt.Sprintf("/attempt/%d", round)
	}
	return key
}

// A same-batch retry is gated by the acknowledged failure on the original
// Feishu card. Plain feedback, uncertain delivery and definitive outcomes
// retain their existing wait-for-input behavior. A missing terminal key
// reuses the unfinished round even after the process restarts.
func (s *Service) intakeAnalysisRound(ctx context.Context, in store.Intake, through string) (int, error) {
	round, _, err := s.intakeAnalysisOutcome(ctx, in, through, true)
	return round, err
}

// Requester repeats can use a recorded terminal outcome even after its card
// has closed. Running another round on the same batch requires an open card.
func (s *Service) intakeAnalysisOutcome(ctx context.Context, in store.Intake, through string, requireOpen bool) (int, string, error) {
	anchorKey := intakeCardKey(in.ID, through)
	var anchor store.Outbox
	for round := 1; ; round++ {
		row, err := s.be.OutboxItem(ctx, intakeAnalysisRoundKey(in.ID, through, round))
		if errors.Is(err, store.ErrNotFound) {
			return round, "", nil
		}
		if err != nil {
			return 0, "", err
		}
		var p store.OutboundPayload
		if row.Bot != in.Bot || row.ChatID != in.ChatID ||
			json.Unmarshal(row.Payload, &p) != nil || p.ReplyTo != in.RootMessageID ||
			p.IntakeCard == nil || p.IntakeCard.Anchor != anchorKey || !p.IntakeCard.Finished {
			return 0, "", nil
		}
		if p.IntakeCard.Phase != "" {
			return 0, p.IntakeCard.Phase, nil
		}
		if row.Status != store.OutboxSent || row.MessageID == "" || p.IntakeCard.CardOnly ||
			(p.ExecutionCardPatchMessageID != "" && p.ExecutionCardPatchMessageID != row.MessageID) {
			return 0, "", nil
		}
		if round == 1 {
			anchor, err = s.be.OutboxItem(ctx, anchorKey)
			if errors.Is(err, store.ErrNotFound) {
				return 0, "", nil
			}
			if err != nil {
				return 0, "", err
			}
			var ap store.OutboundPayload
			if anchor.Status != store.OutboxSent || anchor.Bot != in.Bot || anchor.ChatID != in.ChatID ||
				anchor.RootMessageID != in.RootMessageID ||
				json.Unmarshal(anchor.Payload, &ap) != nil || ap.ReplyTo != in.RootMessageID ||
				ap.IntakeCard == nil || ap.IntakeCard.Anchor != anchorKey || ap.IntakeCard.Finished ||
				ap.IntakeCard.WaitingForInput || ap.IntakeCreateSkipped {
				return 0, "", nil
			}
			if requireOpen {
				for _, suffix := range []string{"/recovery-close", "/superseded"} {
					closure, err := s.be.OutboxItem(ctx, anchorKey+suffix)
					if err != nil && !errors.Is(err, store.ErrNotFound) {
						return 0, "", err
					}
					var cp store.OutboundPayload
					if err == nil && closure.Bot == in.Bot && closure.ChatID == in.ChatID &&
						json.Unmarshal(closure.Payload, &cp) == nil && cp.ReplyTo == in.RootMessageID &&
						cp.IntakeCard != nil && cp.IntakeCard.Anchor == anchorKey &&
						cp.IntakeCard.Finished && cp.IntakeCard.Phase == "intake:close" {
						return 0, "", nil
					}
				}
			}
		}
		if anchor.MessageID != row.MessageID {
			return 0, "", nil
		}
	}
}

// analysisFailure keeps history and attachments and reports a bounded
// diagnostic even when analysis failed before the progress card appeared.
func (s *Service) analysisFailure(ctx context.Context, in *store.Intake, through, text string) {
	s.recordAnalysisRoundFailure(ctx, in, through, text, "", 1, nil)
}

func (s *Service) recordAnalysisRoundFailure(ctx context.Context, in *store.Intake, through, text, phase string, round int, timeline []string) {
	err := s.enqueueIntakeCard(ctx, in, intakeAnalysisRoundKey(in.ID, through, round), text, store.IntakeCard{
		Anchor: intakeCardKey(in.ID, through), Finished: true, Phase: phase, Timeline: timeline,
	})
	if err != nil && ctx.Err() == nil {
		slog.Warn("could not enqueue intake analysis feedback", "intake", in.ID, "phase", "intake:analysis",
			"error", ghDiagnostic(err.Error()))
	}
	s.deferFailure(in.ID)
}

// Delivery feedback uses separate text keys so a pending turn can receive
// updated guidance if delivery becomes proven. The recovery-parked operator
// page fires earlier, before any model run.
func (s *Service) analysisFailureForNotice(ctx context.Context, in *store.Intake, through, fallback string, failure error, state preflightNoticeState, recoveryKey string) {
	if recoveryKey == "" || (state == preflightNoticeProven && !isPreflightTimingError(failure)) {
		s.analysisFailure(ctx, in, through, fallback)
		return
	}
	var keySuffix, text string
	if state == preflightNoticeProven {
		keySuffix = "analysis-retry:" + through
		text = fallback + "本次预检确认缺少可核实的预检后消息。请需求提出人在看到预检结果后重新发送：若要关闭，请明确确认关闭；若要建单，请说明尚未覆盖的具体差异并明确要求新建 Issue。"
	} else {
		keySuffix = "preflight-wait:" + through
		text = "预检结果通知还没有确认送达群里，请先等待通知送达。"
	}
	if err := s.enqueueNotice(ctx, in, keySuffix, text, in.RootMessageID); err != nil && ctx.Err() == nil {
		slog.Warn("could not enqueue preflight feedback",
			"intake", in.ID, "phase", "preflight:text", "error", ghDiagnostic(err.Error()))
	}
	s.deferFailure(in.ID)
}
