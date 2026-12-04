package intake

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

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
		pending, err := s.be.ListPendingIntakes(drain)
		if err != nil {
			continue // transient store failure: quiet retry next tick
		}
		for i := range pending {
			// Stop admitting mid-batch: a cancellation racing the loop must
			// not launch more attempts.
			if err := drain.Err(); err != nil {
				return err
			}
			in := pending[i]
			if in.State != StateCollecting {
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
			go func(in store.Intake) {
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
				s.processIntake(op, in)
			}(in)
		}
	}
}

// deferFailure records a bounded backoff after an agent/store failure so
// polling does not chatter. A failure that already backed off escalates to
// the max window.
func (s *Service) deferFailure(intakeID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.failureBackoff[intakeID]
	next := backoffStep
	if !cur.IsZero() && time.Now().Before(cur) {
		next = backoffMax
	}
	s.failureBackoff[intakeID] = time.Now().Add(next)
}

func (s *Service) clearFailure(intakeID string) {
	s.mu.Lock()
	delete(s.failureBackoff, intakeID)
	s.mu.Unlock()
}

const (
	backoffStep = 5 * time.Second
	backoffMax  = 60 * time.Second
)

// processIntake handles one debounced batch for a single intake. It is
// never invoked concurrently for the same intake ID.
func (s *Service) processIntake(ctx context.Context, in store.Intake) {
	// Recheck batch state on fetch: the intake may have changed while queued.
	fresh, err := s.be.IntakeByID(ctx, in.ID)
	if err != nil || fresh == nil || fresh.State != StateCollecting {
		return
	}
	in = *fresh

	rows, err := s.be.Messages(ctx, in.ID)
	if err != nil {
		return
	}
	all := rows
	batch := unhandledUserRows(all)
	if len(batch) == 0 {
		return
	}
	// Crash recovery for a partially persisted preflight notice: when the
	// latest preflight marker's original batch is still unhandled, finish
	// exactly that original batch (re-enqueue under the same dedupe key and
	// advance the watermark) without taking newer messages and without
	// re-running the model — a regular result on replay must never bypass a
	// persisted preflight hit.
	if marker, through, ok := unhandledPreflightResume(all); ok {
		s.resumePreflightNotice(ctx, &in, marker, through)
		return
	}
	last := batch[len(batch)-1]
	if time.Since(last.CreatedAt) < s.opts.Debounce {
		return
	}

	atts, err := s.be.Attachments(ctx, in.ID)
	if err != nil {
		return
	}
	// Full ordered history including prior user turns and assistant replies
	// so multi-turn pre-research sees the whole conversation; each turn
	// carries its role and handled flag. The latest persisted preflight
	// marker also yields the pending state and the authoritative
	// AfterPreflight cut: requester/user turns that arrived after the notice
	// are annotated, turns already sitting in the queue when the preflight
	// batch was evaluated are never annotated.
	turns := make([]Turn, 0, len(all))
	markerIdx, pendingPreflight := preflightStateFromHistory(all)
	for i, r := range all {
		turn := Turn{
			MessageID:      r.MessageID,
			SenderOpenID:   r.SenderOpenID,
			Text:           r.Text,
			CreatedAt:      r.CreatedAt,
			Role:           r.Role,
			Handled:        r.Handled,
			AfterPreflight: markerIdx >= 0 && r.Role == RoleUser && i > markerIdx,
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

	var pendingQ string
	if in.DuplicateIssueKey != "" {
		pendingQ = "已发现疑似重复 Issue：" + in.DuplicateIssueKey + "。请明确：沿用已有 Issue 还是新建？"
	}
	req := Request{
		Repo:             in.Repo,
		BaseBranch:       s.baseBranchFor(in),
		Turns:            turns,
		PendingQuestion:  pendingQ,
		GHConfigDir:      s.ghConfigDirFor(in),
		RequesterOpenID:  in.RequesterOpenID,
		PendingPreflight: pendingPreflight,
	}
	res, aerr := s.intakeWithProgress(ctx, &in, last.MessageID, req)
	if aerr != nil {
		// Keep the batch pending for retry and finish a card if one was shown.
		s.finishIntakeCard(ctx, &in, last.MessageID, "retry", "本轮分析未完成，点点会重试。")
		s.deferFailure(in.ID)
		return
	}
	// Runner-side guard: the shared preflight contract is re-enforced here
	// on top of the agent's own validation, so any preflight-invalid or
	// unknown model output (bad evidence, misplaced citations, missing
	// difference) takes the existing analysis-failure path: the intake
	// stays collecting, the batch stays unhandled and no create/close ever
	// happens. Legacy intent normalization below is untouched.
	if err := validatePreflightResult(res, req); err != nil {
		s.invalidResultFeedback(ctx, &in, last.MessageID)
		return
	}
	if !validIntent(res.Intent) {
		res.Intent = IntentUnclear
	}
	// A pending complete is only authorized by a grounded difference: the
	// cited turn must be a requester turn sent after the preflight notice,
	// the difference must be a literal excerpt of that turn's text, and a
	// bare generic confirmation is never a difference. Generic
	// confirmations, third-party messages and stale (pre-notice) evidence
	// can never authorize the pending complete.
	if res.Intent == IntentComplete && pendingPreflight && !preflightCitationGrounded(res, req) {
		s.invalidResultFeedback(ctx, &in, last.MessageID)
		return
	}

	// Decision evidence: only the LATEST unhandled user turn authored by
	// the stored requester (never the assistant prompt) may authorize
	// complete/cancel, so a later owner hold/cancel in the same batch
	// overrides an earlier complete, and an already-handled confirmation
	// never counts.
	var evidence *store.Message
	if res.Intent == IntentComplete || res.Intent == IntentCancel {
		evidence = lastUnhandledRequesterRow(batch, in.RequesterOpenID)
		if evidence == nil ||
			res.DecisionMessageID != evidence.MessageID ||
			evidence.SenderOpenID != in.RequesterOpenID {
			// Distinguish "someone else tried to complete" from a missing
			// citation so other members get the clear message from the spec.
			if last := batch[len(batch)-1]; last.SenderOpenID != in.RequesterOpenID {
				s.noticeAndAdvance(ctx, &in, "这条需求请由需求提出人确认是否已经说完；大家的补充我都记下了～", last.MessageID)
				return
			}
			res.Intent = IntentUnclear
		}
	}

	through := last.MessageID
	// A pending preflight is durably resolved when this batch advances with
	// a valid cancel or an authorized complete; supplement, hold and every
	// re-ask keep it pending so a later confirmation still needs the
	// uncovered difference or an explicit requester closure.
	resolve := ""
	if pendingPreflight && (res.Intent == IntentComplete || res.Intent == IntentCancel) {
		resolve = assistantIntentPreflightResolved
	}
	switch res.Intent {
	case IntentHold:
		// Respect the wait and fold any progress already shown.
		s.finishIntakeCard(ctx, &in, through, "hold", "已暂停这轮讨论。")
		s.recordAssistantAndAdvance(ctx, &in, "", through)
	case IntentCancel:
		if err := s.be.TransitionIntake(ctx, in.ID, StateCollecting, StateCancelled); err != nil {
			if errors.Is(err, store.ErrConflict) {
				return // already moved by another actor
			}
			s.deferFailure(in.ID)
			return
		}
		s.noticeAndAdvanceAs(ctx, &in, "好的，这个需求已取消，不再创建 Issue。", through, resolve)
	case IntentComplete:
		if !validDraft(res.Draft) {
			// complete without a usable draft: ask for the missing bits.
			s.noticeAndAdvanceAs(ctx, &in, defaultAsk(res), through, resolve)
			return
		}
		s.handleComplete(ctx, &in, res, batch, through, resolve)
	case IntentAlreadySatisfied:
		// Validated preflight hit: stop before dedupe/promotion, keep the
		// intake collecting and hand the decision to the requester.
		s.recordPreflightNotice(ctx, &in, res, through)
	default: // supplement / unclear
		if res.Reply == "" {
			// Fold any progress already shown for a silent result.
			s.finishIntakeCard(ctx, &in, through, "silent", "")
			s.recordAssistantAndAdvance(ctx, &in, "", through)
			return
		}
		s.noticeAndAdvance(ctx, &in, res.Reply, through)
	}
}

// Publish snapshots in one topic card, retaining short-lived tool events
// between updates. The first tool activity can surface before the heartbeat.
func (s *Service) intakeWithProgress(ctx context.Context, in *store.Intake, through string, req Request) (Result, error) {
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
	publish := func(finalSnapshot bool) {
		now := time.Now()
		mu.Lock()
		latest := version
		first := lastSent.IsZero()
		skip := (first && (finalSnapshot || (!hasWork && now.Sub(started) < firstUpdate))) ||
			(!first && latest == lastVersion && (finalSnapshot || now.Sub(lastSent) < heartbeat))
		if skip {
			mu.Unlock()
			return
		}
		lines := append([]string(nil), timeline...)
		mu.Unlock()
		lines = append(lines, fmt.Sprintf("已用时 %d 秒", int(now.Sub(started).Seconds())))
		key := anchor
		if !first {
			key = fmt.Sprintf("%s/update/%d", anchor, update)
		}
		if err := s.enqueueIntakeCard(ctx, in, key, "", store.IntakeCard{Anchor: anchor, Timeline: lines}); err != nil {
			if ctx.Err() == nil {
				slog.Warn("could not enqueue intake progress", "intake", in.ID, "error", err)
			}
			return
		}
		update++
		lastSent, lastVersion = now, latest
	}
	for {
		select {
		case finished := <-done:
			publish(true)
			return finished.result, finished.err
		case <-ctx.Done():
			<-done
			return Result{}, ctx.Err()
		case <-ticker.C:
			publish(false)
		}
	}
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

func (s *Service) finishIntakeCard(ctx context.Context, in *store.Intake, through, suffix, text string) {
	anchor := intakeCardKey(in.ID, through)
	if _, err := s.be.OutboxItem(ctx, anchor); err != nil {
		if !errors.Is(err, store.ErrNotFound) && ctx.Err() == nil {
			slog.Warn("could not look up intake progress card", "intake", in.ID, "error", err)
		}
		return
	}
	if err := s.enqueueIntakeCard(ctx, in, anchor+"/"+suffix, text, store.IntakeCard{
		Anchor: anchor, Finished: true, CardOnly: true,
	}); err != nil && ctx.Err() == nil {
		slog.Warn("could not finalize intake card", "intake", in.ID, "error", err)
	}
}

func defaultAsk(res Result) string {
	if res.Reply != "" {
		return res.Reply
	}
	return "收到！能再补充一下希望达成的目标和验收标准吗？（例如：什么情况下算修好了）"
}

// handleComplete drives dedupe and the idempotent issue creation flow.
// resolve is the assistant history intent written on every advancing row:
// it durably ends a pending preflight once the requester's valid difference
// and current authorization have resumed the normal flow.
func (s *Service) handleComplete(ctx context.Context, in *store.Intake, res Result, batch []store.Message, through, resolve string) {
	issues, err := s.opts.GitHub.ListOpenIssues(ctx, s.ghConfigDirFor(*in), in.Repo)
	if err != nil {
		// Duplicate candidate list unavailable: do not publish, keep state
		// and batch unhandled so the requester can simply repeat.
		s.noticeAndAdvanceAs(ctx, in, "暂时核对不了仓库里已有的 Issue，请稍后再说一次「可以了」，我再帮你建单。", through, resolve)
		return
	}

	if in.DuplicateIssueKey == "" {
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
				s.finishIntakeCard(ctx, in, through, "dedupe-retry", "相似 Issue 核对未完成，点点会重试。")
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
				// Normal success: enqueue the duplicate question and stop;
				// the batch is advanced by noticeAndAdvanceAs.
				s.noticeAndAdvanceAs(ctx, in, fmt.Sprintf(
					"发现一个很相似的已有 Issue #%d（%s），是要沿用这个 Issue，还是要新建一个？（请需求提出人回复「沿用」或「新建」）",
					ref.Number, ref.Title), through, resolve)
				return
			}
		}
		s.createIssue(ctx, in, res, through, resolve)
		return
	}

	// A duplicate question is pending: the ORIGINAL requester must choose.
	switch strings.ToLower(strings.TrimSpace(res.DuplicateChoice)) {
	case DupChoiceReuse:
		num := issueNumberFromKey(in.DuplicateIssueKey)
		if num <= 0 {
			// Corrupt duplicate key: forget it and re-run dedupe next round.
			_ = s.be.SetDuplicate(ctx, in.ID, "")
			s.deferFailure(in.ID)
			return
		}
		ref, gerr := s.opts.GitHub.GetIssue(ctx, s.ghConfigDirFor(*in), in.Repo, num)
		if gerr != nil || ref.Number != num {
			// Existing issue data unavailable: keep waiting, re-ask.
			s.noticeAndAdvanceAs(ctx, in, "暂时核对不了那个已有 Issue，稍后再告诉我「沿用」或「新建」。", through, resolve)
			return
		}
		s.promoteExistingIssue(ctx, in, ref, through, resolve)
	case DupChoiceNew:
		s.createIssue(ctx, in, res, through, resolve)
	default:
		s.noticeAndAdvanceAs(ctx, in, fmt.Sprintf("请明确：是沿用已有 Issue（%s），还是新建一个？", in.DuplicateIssueKey), through, resolve)
	}
}

// claimPromotion performs the confirmed CAS collect→promoting; ErrConflict
// means a newer unhandled user message superseded the batch or another
// actor moved the intake — both are safe no-ops for this attempt.
func (s *Service) claimPromotion(ctx context.Context, in *store.Intake, through string) bool {
	if err := s.be.ClaimPromotion(ctx, in.ID, through); err != nil {
		if !errors.Is(err, store.ErrConflict) {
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
//
// resolve optionally carries the assistant history intent written on this
// flow's advancing rows to durably resolve a pending preflight. It is
// variadic only so legacy four-argument callers keep compiling; the runner
// passes exactly one value (or none when the outcome must not resolve a
// pending preflight).
func (s *Service) createIssue(ctx context.Context, in *store.Intake, res Result, through string, resolve ...string) {
	intent := ""
	for _, r := range resolve {
		if r != "" {
			intent = r
			break
		}
	}
	base := buildIssueBody(in, res.Draft)
	if len(base) > maxIssueBodyBytes {
		s.noticeAndAdvanceAs(ctx, in, "Issue 草稿超过正文长度上限。请精简背景或附件转述后，再确认建单。", through, intent)
		return
	}
	// Preflight BEFORE the claim: the only GitHub call here is the lazy
	// repository-id GET, run only when a potentially uploadable pending
	// image remains, and its failure keeps the intake collecting with a
	// bounded redacted notice inviting a fresh confirmation.
	plan, err := s.planAttachmentUploads(ctx, in, through, len(base))
	if err != nil {
		s.noticeAndAdvanceAs(ctx, in, attachmentPreflightNotice(err), through, intent)
		return
	}
	if !s.claimPromotion(ctx, in, through) {
		s.finishIntakeCard(ctx, in, through, "superseded", "本轮提交已暂停，点点会按最新消息继续处理。")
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
	if !s.completePromotion(ctx, in, ref, through, PromotionReceipts("需求已建 Issue："+ref.URL, manual)) {
		return
	}
	// Normal success: no duplicate notice; just record history and advance.
	s.recordAssistantAndAdvanceAs(ctx, in, "已建 Issue：#"+fmt.Sprint(ref.Number), through, intent)
}

// promoteExistingIssue binds this thread to an existing issue without
// mutating it (reuse path), after validating the issue is still live.
func (s *Service) promoteExistingIssue(ctx context.Context, in *store.Intake, ref IssueRef, through, resolve string) {
	key := issueKey(in.Repo, ref.Number)
	// If the issue is bound to a DIFFERENT topic, remain collecting and
	// explain that a new issue can be created explicitly.
	if b, err := s.be.BindingByIssue(ctx, key); err == nil && b != nil &&
		!(b.Bot == in.Bot && b.ChatID == in.ChatID && b.RootMessageID == in.RootMessageID) {
		s.noticeAndAdvanceAs(ctx, in, "这个 Issue 已关联到其他话题，不能重复沿用；如需为本次需求单独建一个新 Issue，请回复「新建」。", through, resolve)
		return
	}
	if !s.claimPromotion(ctx, in, through) {
		s.finishIntakeCard(ctx, in, through, "superseded", "本轮提交已暂停，点点会按最新消息继续处理。")
		return
	}
	if !s.completePromotion(ctx, in, ref, through, []string{fmt.Sprintf("好的，沿用已有 Issue：%s", ref.URL)}) {
		return
	}
	s.recordAssistantAndAdvanceAs(ctx, in, "沿用已有 Issue：#"+fmt.Sprint(ref.Number), through, resolve)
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
func (s *Service) noticeAndAdvance(ctx context.Context, in *store.Intake, text, through string) bool {
	return s.noticeAndAdvanceAs(ctx, in, text, through, "")
}

// noticeAndAdvanceAs is noticeAndAdvance with an explicit assistant history
// intent. A nonempty intent durably annotates the row inside the existing
// message schema (e.g. resolving a pending preflight) with no schema
// change.
func (s *Service) noticeAndAdvanceAs(ctx context.Context, in *store.Intake, text, through, historyIntent string) bool {
	if err := s.enqueueIntakeCard(ctx, in, replyNoticeKey(in.ID, through), text, store.IntakeCard{
		Anchor: intakeCardKey(in.ID, through), Finished: true,
	}); err != nil {
		s.deferFailure(in.ID)
		return false
	}
	return s.recordAssistantAndAdvanceAs(ctx, in, text, through, historyIntent)
}

// recordAssistantAndAdvance appends the assistant history record under a
// stable id and advances the handled watermark; text may be empty.
func (s *Service) recordAssistantAndAdvance(ctx context.Context, in *store.Intake, text, through string) bool {
	return s.recordAssistantAndAdvanceAs(ctx, in, text, through, "")
}

// recordAssistantAndAdvanceAs is recordAssistantAndAdvance with an explicit
// assistant history intent (empty keeps the legacy blank intent).
func (s *Service) recordAssistantAndAdvanceAs(ctx context.Context, in *store.Intake, text, through, historyIntent string) bool {
	if _, err := s.be.AddMessage(ctx, store.Message{
		IntakeID:  in.ID,
		MessageID: "assistant:" + through,
		Role:      RoleAssistant,
		Text:      text,
		Intent:    historyIntent,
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

func (s *Service) baseBranchFor(in store.Intake) string {
	if r, ok := s.routeFor(in.Bot, in.ChatID); ok && r.BaseBranch != "" {
		return r.BaseBranch
	}
	return "main"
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

// lastUnhandledRequesterRow returns the newest unhandled user row authored
// by the requester, or nil.
func lastUnhandledRequesterRow(batch []store.Message, requester string) *store.Message {
	for i := len(batch) - 1; i >= 0; i-- {
		if batch[i].SenderOpenID == requester {
			m := batch[i]
			return &m
		}
	}
	return nil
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

// Assistant history intents recorded in the existing message schema
// (store.Message.Intent, no schema change). Legacy rows keep the blank
// intent and are unaffected.
const (
	// assistantIntentPreflight marks the durable preflight notice marker:
	// a validated already_satisfied outcome whose rendered notice text is
	// persisted BEFORE the notice is enqueued, so a crash between the two
	// resumes the exact original batch instead of re-running the model.
	assistantIntentPreflight = "preflight_satisfied"
	// assistantIntentPreflightResolved marks an assistant row written when a
	// pending preflight was durably resolved: a valid requester cancellation
	// or an authorized complete with a grounded difference resumed the
	// normal collection/complete/dedupe flow. Supplement, hold and re-ask
	// rounds keep the blank intent so the preflight stays pending.
	assistantIntentPreflightResolved = "preflight_resolved"
)

// replyNoticeKey is the stable per-batch reply notice key shared by the
// normal advance path and the preflight notice/resume paths, so the outbox
// dedupe makes every redelivery idempotent.
func replyNoticeKey(intakeID, through string) string {
	return "notice:intake:" + intakeID + ":reply:" + through
}

// preflightStateFromHistory derives, from the ordered message rows, the
// index of the latest preflight assistant marker and whether a preflight
// notice is still pending: no assistant row annotated as resolving the
// preflight exists after it. Legacy sessions without any intent rows stay
// non-pending, and a later preflight marker re-arms the pending state.
func preflightStateFromHistory(rows []store.Message) (markerIdx int, pending bool) {
	markerIdx = -1
	for i, r := range rows {
		if r.Role != RoleAssistant {
			continue
		}
		switch r.Intent {
		case assistantIntentPreflight:
			markerIdx, pending = i, true
		case assistantIntentPreflightResolved:
			if i > markerIdx {
				pending = false
			}
		}
	}
	return markerIdx, pending
}

// unhandledPreflightResume reports the latest preflight marker together
// with its original batch's through message when that batch is still
// unhandled (a crash between the marker persist and the notice enqueue or
// watermark advance). The marker must carry the stable batch-linked
// assistant:<through> id and the through row must be an unhandled user
// row; anything else is treated as already settled.
func unhandledPreflightResume(rows []store.Message) (marker store.Message, through string, ok bool) {
	for i := len(rows) - 1; i >= 0; i-- {
		if rows[i].Role == RoleAssistant && rows[i].Intent == assistantIntentPreflight {
			marker = rows[i]
			break
		}
	}
	if marker.Role != RoleAssistant {
		return store.Message{}, "", false
	}
	id := marker.MessageID
	through = strings.TrimPrefix(id, "assistant:")
	if through == "" || through == id {
		return store.Message{}, "", false
	}
	for _, r := range rows {
		if r.Role == RoleUser && r.MessageID == through {
			return marker, through, !r.Handled
		}
	}
	return store.Message{}, "", false
}

// resumePreflightNotice finishes a partially persisted preflight notice
// after a restart: it re-enqueues the exact persisted notice text under the
// existing dedupe key and advances the watermark for the ORIGINAL through
// message only. Newer messages stay untouched for the next batch (where
// they are annotated AfterPreflight) and the model is never re-run.
func (s *Service) resumePreflightNotice(ctx context.Context, in *store.Intake, marker store.Message, through string) {
	if err := s.enqueueIntakeCard(ctx, in, replyNoticeKey(in.ID, through), marker.Text, store.IntakeCard{
		Anchor: intakeCardKey(in.ID, through), Finished: true,
	}); err != nil {
		s.deferFailure(in.ID)
		return
	}
	if err := s.be.MarkMessagesHandled(ctx, in.ID, through); err != nil {
		s.deferFailure(in.ID)
		return
	}
	s.clearFailure(in.ID)
}

// recordPreflightNotice handles a validated already_satisfied result: it
// stops before dedupe/promotion, keeps the intake collecting, and hands the
// decision to the requester. A prior pending duplicate selection from
// before the preflight is reset so the changed scope is deduped normally
// once work resumes. The rendered notice (validated reply, paths and facts
// only — nothing invented) is persisted FIRST as an assistant row in the
// existing message schema with the stable batch-linked assistant:<through>
// id, then enqueued under the shared dedupe key; a crash between the two
// never re-runs the model because unhandledPreflightResume finishes the
// exact original batch instead.
func (s *Service) recordPreflightNotice(ctx context.Context, in *store.Intake, res Result, through string) {
	if in.DuplicateIssueKey != "" {
		if err := s.be.SetDuplicate(ctx, in.ID, ""); err != nil {
			s.deferFailure(in.ID)
			return
		}
	}
	text := preflightNoticeText(res)
	if _, err := s.be.AddMessage(ctx, store.Message{
		IntakeID:  in.ID,
		MessageID: "assistant:" + through,
		Role:      RoleAssistant,
		Text:      text,
		Intent:    assistantIntentPreflight,
		CreatedAt: time.Now(),
	}); err != nil {
		s.deferFailure(in.ID)
		return
	}
	if err := s.enqueueIntakeCard(ctx, in, replyNoticeKey(in.ID, through), text, store.IntakeCard{
		Anchor: intakeCardKey(in.ID, through), Finished: true,
	}); err != nil {
		s.deferFailure(in.ID)
		return
	}
	if err := s.be.MarkMessagesHandled(ctx, in.ID, through); err != nil {
		s.deferFailure(in.ID)
		return
	}
	s.clearFailure(in.ID)
}

// preflightNoticeText renders the concise plain-language preflight notice:
// the validated conclusion, one line per validated evidence entry
// (repo-relative path + observed fact), and the single question the
// requester must answer — close the topic, or describe the uncovered
// difference and explicitly ask for new work.
func preflightNoticeText(res Result) string {
	var b strings.Builder
	b.WriteString("点点只读核对后，认为这个诉求现网已经支持或问题已经修复：\n")
	if reply := strings.TrimSpace(res.Reply); reply != "" {
		b.WriteString(reply + "\n")
	}
	b.WriteString("\n核对到的依据：\n")
	for _, ev := range res.PreflightEvidence {
		fmt.Fprintf(&b, "- %s：%s\n", strings.TrimSpace(ev.Path), strings.TrimSpace(ev.Fact))
	}
	b.WriteString("\n如果不需要再建 Issue，请回复确认关闭（如「不用建了」）；如果还有没覆盖到的差异，请描述具体差异，并明确要求新建 Issue。")
	return b.String()
}

// preflightCitationGrounded re-verifies, runner-side and independently of
// the model-facing validation, that a pending complete's difference
// citation is grounded: the cited turn is a requester turn annotated
// AfterPreflight, the difference is a literal excerpt of that turn's text,
// and the excerpt is not a bare generic confirmation. Paraphrases,
// generic-only confirmations and stale or third-party citations can never
// authorize the pending complete.
func preflightCitationGrounded(res Result, req Request) bool {
	diff := strings.TrimSpace(res.PreflightDifference)
	if diff == "" || res.PreflightDifferenceMessageID == "" {
		return false
	}
	for _, t := range req.Turns {
		if t.MessageID != res.PreflightDifferenceMessageID || !isRequesterTurn(t, req.RequesterOpenID) {
			continue
		}
		if !t.AfterPreflight || !strings.Contains(t.Text, diff) {
			return false
		}
		return !isGenericConfirmation(diff)
	}
	return false
}

// genericConfirmationTrim is the punctuation stripped around a candidate
// difference excerpt before the generic-confirmation check.
const genericConfirmationTrim = " \t\n\r\v\f。．.,，、;；:：!！?？~～·\"'`「」『』“”‘’()（）[]【】<>《》"

// genericConfirmations are bare acknowledgements that carry no business
// content on their own; quoted alone as the "difference" they can never
// authorize a pending complete.
var genericConfirmations = map[string]bool{
	"好": true, "好的": true, "好嘞": true, "好滴": true, "好呀": true, "好啊": true, "好吧": true,
	"可以": true, "可以了": true, "可以呀": true, "行": true, "行吧": true, "嗯": true, "嗯嗯": true,
	"嗯呢": true, "哦": true, "噢": true, "奥": true, "对": true, "是的": true, "是的呢": true,
	"收到": true, "明白": true, "了解": true, "没问题": true, "就这样": true, "先这样": true,
	"开始": true, "开始吧": true, "建吧": true, "新建吧": true, "建单吧": true, "去吧": true,
	"ok": true, "okay": true, "yes": true, "y": true, "no problem": true,
}

// isGenericConfirmation reports whether text, after trimming surrounding
// punctuation, is a bare generic acknowledgement with no business content.
func isGenericConfirmation(text string) bool {
	t := strings.ToLower(strings.TrimSpace(text))
	t = strings.Trim(t, genericConfirmationTrim)
	if t == "" {
		return true
	}
	return genericConfirmations[t]
}

// invalidResultFeedback reports a batch whose model output failed the
// runner-side validation without ever advancing it: the intake stays
// collecting, the batch stays unhandled for the bounded retry, and the
// bounded backoff applies exactly like an agent failure. When a progress
// card was already published it is folded with the failure text; on a fast
// failure (no card row yet, where finishIntakeCard would silently no-op)
// one durable plain notice under a stable key is enqueued instead, so the
// eventual success notice keeps its own key. The text is generic and
// phase-appropriate: no model content is invented and no raw error or
// model value is leaked. Diagnostics are redacted before logging.
func (s *Service) invalidResultFeedback(ctx context.Context, in *store.Intake, through string) {
	const text = "这轮分析结果没有通过校验，点点会重试。"
	anchor := intakeCardKey(in.ID, through)
	_, err := s.be.OutboxItem(ctx, anchor)
	switch {
	case err == nil:
		s.finishIntakeCard(ctx, in, through, "invalid", text)
	case errors.Is(err, store.ErrNotFound):
		if err := s.enqueueIntakeCard(ctx, in, "notice:intake:"+in.ID+":invalid:"+through, text, store.IntakeCard{
			Anchor: anchor, Finished: true,
		}); err != nil && ctx.Err() == nil {
			slog.Warn("could not enqueue invalid-result feedback", "intake", in.ID, "error", ghDiagnostic(err.Error()))
		}
	default:
		if ctx.Err() == nil {
			slog.Warn("could not look up intake progress card", "intake", in.ID, "error", ghDiagnostic(err.Error()))
		}
	}
	s.deferFailure(in.ID)
}
