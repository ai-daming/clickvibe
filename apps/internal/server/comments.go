package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The channels see only the Issue thread. No private draft, work log or
// delivery diagnostic is copied into it.
func (s *Server) Discussion(ctx context.Context, project, id string) (p.Item, []p.Comment, error) {
	it, err := s.Item(ctx, project, id)
	if err != nil {
		return p.Item{}, nil, err
	}
	cs, err := s.hosts[project].Comments(ctx, id)
	if err == nil && it.Result != nil && it.Result.Kind == p.ResultNeedsInput {
		it.Result.Question = verifiedLeadQuestion(cs, it.Result.WaitID)
	}
	if it.QuestionID != "" {
		for _, c := range cs {
			if c.Role == "lead" && c.RequestID == it.QuestionID {
				it.Detail = c.Text
				break
			}
		}
	}
	return it, cs, err
}

// Comment records the user's reply on one issue. It holds that issue's
// keyed write lock under the project's shared compatibility gate, so a user
// replying on issue B never waits for issue A's blocked Host call, while the
// same issue stays serialized with the Lead's questions, Act decisions and
// asynchronous receipts — postComment itself never locks, so the nested
// same-issue path (leadComment, Act's reply recording, body adoption)
// cannot self-deadlock. The issue's existence is re-checked after the wait:
// a reply that queued behind a long-held issue lock still lands only on a
// live issue.
func (s *Server) Comment(ctx context.Context, project, id string, c p.Comment) error {
	unlock, err := s.lockIssue(ctx, project, id)
	if err != nil {
		return err
	}
	defer unlock()
	h := s.hosts[project]
	if h == nil || id == "" || c.Role != "user" || len(c.Options) > 0 || c.RecommendedOption != "" {
		// A user reply is plain text (#1065): question options and a
		// recommendation are ask metadata only the Lead question carries.
		return errors.New("invalid issue comment")
	}
	if _, err := h.Get(ctx, id); err != nil {
		return err
	}
	// A comment carrying expected_wait_id (web talk path, #876) is bound to
	// the waiting instance the caller saw, mirroring the Action guard: a
	// replaced or unverifiable identity refuses before any external write.
	// A nil expectation keeps the existing behavior for legacy callers.
	//
	// A comment carrying question_id (#950) is a direct answer to that exact
	// question, not a supplement: the entry binds it to the verifiable live
	// question before anything is written. A stale or unverifiable question
	// refuses, so a late answer can never clear a replacement question, and
	// postComment releases only the matching question after the write lands.
	if c.ExpectedWaitID != nil || c.QuestionID != "" {
		pr, ok := s.projects[project]
		if !ok {
			return errors.New("unknown project")
		}
		d, err := readDecision(ctx, pr, id)
		if err != nil {
			return err
		}
		if c.QuestionID != "" {
			// A reply is text: a blank one is refused locally before any
			// host read or replay, since the write it retries can never
			// have happened (postComment refuses blank text).
			if strings.TrimSpace(c.Text) == "" {
				return errors.New("empty issue comment")
			}
			// Read the thread inside the issue lock before deciding (#950):
			// a retry whose response was lost and a new request ID answering
			// an already answered question both reconcile against the real
			// delivered facts. Same request ID bound to different content
			// conflicts, and a bound request can never be claimed by an
			// unbound historical comment.
			var cs []p.Comment
			if c.RequestID != "" {
				done, got, err := s.commentAnswerReplay(ctx, h, project, id, &c)
				if err != nil {
					return err
				}
				cs = got
				if done {
					return nil
				}
			} else {
				cs, err = h.Comments(ctx, id)
				if err != nil {
					return fmt.Errorf("%w（读取工单评论核对答复身份失败：%s）", p.ErrReplyUnknown, Safe(err))
				}
			}
			cur := s.currentWaitID(pr, id, &d)
			if cur == "" {
				return errors.New("当前没有可核实的待答复问题，工单状态可能已变化，请刷新后重试")
			}
			if c.QuestionID != cur {
				return fmt.Errorf("问题已更新或已处理，请刷新后以最新问题为准（当前等待身份 %s）", cur)
			}
			if c.ExpectedWaitID != nil {
				if err := s.checkCommentWaitIdentity(&c, pr, id, &d); err != nil {
					return err
				}
			}
			reuse, conflict := s.deliveredAnswerReuseConflict(project, id, cs, c.QuestionID, c.Text, c.RequestID)
			if conflict {
				return fmt.Errorf("%w（原问题已有其他答复，请刷新后核对）", p.ErrReplyConflict)
			}
			if reuse {
				s.clearLiveQuestion(project, id, c.QuestionID)
				return nil
			}
			// New writes accept only a real active Team question (#950): a
			// needs_input wait that outlived its Team stays a persisted fact
			// on the issue and is completed through the existing Act reply
			// bound by expected_wait_id, never by a direct comment write
			// here. This entry has written nothing at this point.
			if _, started, live := s.ownership(pr.Name, id); !(started && live != "" && live == c.QuestionID) {
				return errors.New("该待答事项已没有运行中的团队在等待（持久待答事项），请使用带 expected_wait_id 的答复接口处理；此入口未写入任何内容")
			}
			if err := s.postComment(ctx, project, id, c); err != nil {
				return fmt.Errorf("%w（评论写入结果未确认：%s）", p.ErrReplyUnknown, Safe(err))
			}
			return nil
		}
		if c.ExpectedWaitID != nil {
			if err := s.checkCommentWaitIdentity(&c, pr, id, &d); err != nil {
				return err
			}
		}
	}
	return s.postComment(ctx, project, id, c)
}

func (s *Server) postComment(ctx context.Context, project, id string, c p.Comment) error {
	if strings.TrimSpace(c.Text) == "" {
		return errors.New("empty issue comment")
	}
	if c.RequestID == "" {
		c.RequestID = token()
	}
	if err := s.hosts[project].Comment(ctx, id, c); err != nil {
		return err
	}
	if c.Role == "user" && c.QuestionID != "" {
		// An option answer clears only the exact question it answered,
		// never a later question. A plain comment or free-text reply is a
		// supplement (#950): it never implicitly answers the live question.
		// A bound answer releases its question through the identity its caller
		// verified at the entry (question_id on Act reply or Comment, or the
		// wait identity on an Act reply), or through the Team's own answered
		// event once it actually reads the reply.
		s.setQuestion(s.owner(project, id), c.QuestionID, "")
	}
	return nil
}

// Only a current Team can write as Lead, and only to its own Issue.
func (s *Server) leadComment(ctx context.Context, key string, c p.Comment) error {
	j, unlock, err := s.locked(ctx, key)
	if err != nil {
		return err
	}
	defer unlock()
	if c.RequestID == "" || (c.Role != "" && c.Role != "lead") {
		return errors.New("invalid Lead comment")
	}
	if c.QuestionID != "" || (len(c.Options) > 0 && !c.NeedsInput) {
		return errors.New("invalid Lead comment: options belong only to a question and question identity stays its request_id")
	}
	msg := p.Comment{Role: "lead", Text: c.Text, RequestID: c.RequestID}
	if c.NeedsInput && len(c.Options) > 0 {
		// The options and the recommendation are normalized and validated by
		// the shared protocol rules before anything is written (#1065): a
		// recommendation must name a real choice, so no channel ever renders
		// a marker for an option the question does not offer. A legacy ask
		// without the field keeps its historical shape.
		msg.Options = p.NormalizeOptions(c.Options)
		rec, err := p.NormalizeRecommendedOption(msg.Options, c.RecommendedOption)
		if err != nil {
			return errors.New("invalid Lead comment: " + err.Error())
		}
		msg.RecommendedOption = rec
	} else if c.RecommendedOption != "" {
		return errors.New("invalid Lead comment: a recommended option belongs only to a question with options")
	}
	if err = s.postComment(ctx, j.Project.Name, j.Issue.ID, msg); err != nil {
		return err
	}
	it := p.Item{Project: j.Project.Name, Issue: j.Issue, Status: "running"}
	if c.NeedsInput {
		it.QuestionID = msg.RequestID
		s.setQuestion(key, "", msg.RequestID)
		s.linkProposalQuestion(ctx, j, msg.RequestID)
	}
	s.emit(it, msg)
	return nil
}

// linkProposalQuestion remembers the ask that carried an open proposal, so a
// later rejection, adoption or expiry releases exactly that ask's wait and
// never an unrelated hold. The comment is already delivered: a failed link
// only loses the release-on-decide convenience, so it is logged, not fatal.
func (s *Server) linkProposalQuestion(ctx context.Context, j p.Job, question string) {
	d, err := readDecision(ctx, j.Project, j.Issue.ID)
	if err != nil {
		return
	}
	if d.Proposal == nil || d.Proposal.Status != "" || d.Proposal.Question != "" {
		return
	}
	d.Proposal.Question = question
	if err := d.save(ctx, j.Project, j.Issue.ID); err != nil {
		slog.Error("save body proposal ask reference", "project", j.Project.Name, "issue", j.Issue.ID, "err", err)
	}
}

// Keep only a reference to the unanswered Issue comment, scoped to this claim.
// A late receipt from an earlier question must never clear the next one.
func (s *Server) setQuestion(key, answered, question string) {
	unlock := s.lockLeaseWrite(key)
	defer unlock()
	cur, ok := s.leaseSnapshot(key)
	if !ok || cur.Released || cur.QuestionID == question || (answered != "" && cur.QuestionID != answered) {
		return
	}
	n := cur
	now := s.now().UTC()
	if question != "" {
		// An open Lead question stops the execution clock even though the
		// lease stays retained for the running Team.
		closeLeaseRun(&n, now)
		n.QuestionID = question
	} else {
		n.QuestionID = ""
		if n.Started || n.Job.Queue != nil {
			n.RunTracked = true
		}
		// The answer resumes the clock from this instant, never charging
		// the waiting interval.
		openLeaseRun(&n, now)
	}
	// The comment is already delivered. Publish the question and run clock
	// even if the write fails so the next renewal can persist them.
	if err := s.persist(&n); err != nil {
		slog.Error("save Lead question reference", "session", p.RunSession(key), "err", strings.ReplaceAll(Safe(err), key, "[claim]"))
	}
	s.publishLease(&n)
	s.progressChanged(n.Job.Project.Name, n.Job.Issue, false)
}

// notifySink books one asynchronous notification for a channel and returns
// a channel closed once that channel's callback has finished. The completion
// signal is what lets the Server keep a terminal notice owed until the
// subscriber has durably accepted it instead of clearing the pending mark
// merely because the in-memory queue accepted a callback. A deferred sink
// (the connector's network-backed channels) never lets the Server wait even
// briefly for its callback, so no connector I/O ever overlaps a project lock.
type notifySink struct {
	send     func(p.Item, p.Comment) <-chan struct{}
	deferred bool
}

// approvalSink is a channel registered for the receipt-carrying approval
// notice (#783): its callback returns the protocol.NoticeReceipt the Server
// settles the owed approval identifier on, and its send also exposes the
// per-emit channel that carries that receipt once the callback returned.
type approvalSink struct {
	send     func(p.Item, p.Comment) (<-chan struct{}, <-chan p.NoticeReceipt)
	deferred bool
}

// Deliver in order per channel. A slow connector must not delay execution,
// hold the project lock over network I/O or cause an Issue write to repeat.
func (s *Server) OnIssueMessage(notify func(p.Item, p.Comment)) {
	s.onIssueMessage(notify, false)
}

// OnIssueMessageDeferred registers a channel whose callback may perform slow
// network I/O; terminal-notice settlement never waits for it synchronously.
func (s *Server) OnIssueMessageDeferred(notify func(p.Item, p.Comment)) {
	s.onIssueMessage(notify, true)
}

func (s *Server) onIssueMessage(notify func(p.Item, p.Comment), deferred bool) {
	s.notifyMu.Lock()
	defer s.notifyMu.Unlock()
	var last chan struct{}
	send := func(it p.Item, c p.Comment) <-chan struct{} {
		// Concurrent emits from different projects serialize only the
		// enqueue into this channel's chain, under the same mutex that
		// guards the registry. The callback itself stays asynchronous and
		// outside every lock, so a slow connector never blocks an Issue
		// write, a claim or the next emit's booking.
		s.notifyMu.Lock()
		prev := last
		done := make(chan struct{})
		last = done
		s.notifyPending++
		s.notifyBackgroundChanged()
		s.notifyMu.Unlock()
		go func() {
			defer close(done)
			defer func() {
				s.notifyMu.Lock()
				s.notifyPending--
				s.notifyMu.Unlock()
				s.notifyBackgroundChanged()
			}()
			if prev != nil {
				<-prev
			}
			defer func() {
				if r := recover(); r != nil {
					slog.Error("issue notification failed", "err", p.Diagnostic(fmt.Sprint(r)))
				}
			}()
			notify(it, c)
		}()
		return done
	}
	s.notify = append(s.notify, notifySink{send: send, deferred: deferred})
}

// OnApprovalNotice registers a channel that receives the approval notice a
// candidate entering Hold "approval" owes (#783) and reports its delivery
// outcome: the callback returns the protocol.NoticeReceipt the Server
// settles the persisted approval identifier on — confirmed settles and
// clears the identifier, not_sent or unknown keep it armed so a later
// reconciliation replays the very same identifier and the channel's own
// dedup on it never doubles the card or the @ round. The callback performs
// channel network I/O, so the registration is always a deferred sink: the
// callback stays asynchronous and outside every lock, and the settlement
// never waits for it synchronously — approval notices are also never routed
// through the ordinary emit, so a channel registered for both receives each
// notice exactly once.
func (s *Server) OnApprovalNotice(notify func(p.Item, p.Comment) p.NoticeReceipt) {
	s.onApprovalNotice(notify, true)
}

func (s *Server) onApprovalNotice(notify func(p.Item, p.Comment) p.NoticeReceipt, deferred bool) {
	s.notifyMu.Lock()
	defer s.notifyMu.Unlock()
	var last chan struct{}
	send := func(it p.Item, c p.Comment) (<-chan struct{}, <-chan p.NoticeReceipt) {
		// Same serialization and out-of-lock delivery as the plain sinks;
		// the receipt travels on its own buffered channel the caller reads
		// only after the callback's completion channel closed.
		s.notifyMu.Lock()
		prev := last
		done := make(chan struct{})
		rc := make(chan p.NoticeReceipt, 1)
		last = done
		s.notifyPending++
		s.notifyBackgroundChanged()
		s.notifyMu.Unlock()
		go func() {
			defer close(done)
			defer func() {
				s.notifyMu.Lock()
				s.notifyPending--
				s.notifyMu.Unlock()
				s.notifyBackgroundChanged()
			}()
			if prev != nil {
				<-prev
			}
			rc <- notify(it, c)
		}()
		return done, rc
	}
	s.approval = append(s.approval, approvalSink{send: send, deferred: deferred})
}

func (s *Server) emitAck(it p.Item, c p.Comment) ([]<-chan struct{}, bool) {
	s.notifyMu.Lock()
	senders := append([]notifySink{}, s.notify...)
	s.notifyMu.Unlock()
	done := make([]<-chan struct{}, 0, len(senders))
	deferred := false
	for _, sink := range senders {
		done = append(done, sink.send(it, c))
		deferred = deferred || sink.deferred
	}
	return done, deferred
}

// emitApprovalAck books the approval notice on the receipt-carrying approval
// channels only (#783): a channel that registers OnApprovalNotice receives
// the notice exactly once — never also through the ordinary emit — so the
// topic never sees a double send. Each booking returns the completion
// channel plus the channel carrying the channel's NoticeReceipt.
func (s *Server) emitApprovalAck(it p.Item, c p.Comment) ([]<-chan struct{}, []<-chan p.NoticeReceipt, bool) {
	s.notifyMu.Lock()
	approvals := append([]approvalSink{}, s.approval...)
	s.notifyMu.Unlock()
	done := make([]<-chan struct{}, 0, len(approvals))
	var receipts []<-chan p.NoticeReceipt
	deferred := false
	for _, sink := range approvals {
		d, rc := sink.send(it, c)
		done = append(done, d)
		receipts = append(receipts, rc)
		deferred = deferred || sink.deferred
	}
	return done, receipts, deferred
}

func (s *Server) emit(it p.Item, c p.Comment) {
	_, _ = s.emitAck(it, c)
}
func (s *Server) announce(key, when string, it p.Item, text string) {
	s.emit(it, p.Comment{Role: "server", Text: text, RequestID: hash(key, when), At: s.now().UTC()})
}

// A claim or a Runner process alone does not mean a Team started.
// Record the actual start with the live claim so replays and restarts
// neither re-announce nor grant an expired Team any rights.
func (s *Server) started(key string) error {
	unlock := s.lockLeaseWrite(key)
	defer unlock()
	cur, ok := s.leaseSnapshot(key)
	now := s.now()
	if !ok || cur.Released || cur.Started || !now.Before(cur.Until) {
		return nil
	}
	n := cur
	n.Started = true
	n.RunTracked = true
	if n.Job.Queue != nil && !n.RunAt.IsZero() {
		// A mechanical queue verification already started its clock at
		// dispatch; a later start event must not restart it.
	} else if n.QuestionID == "" {
		n.RunAt = now.UTC()
	} else {
		n.RunAt = time.Time{}
	}
	if err := s.saveLease(&n); err != nil {
		return err
	}
	it := p.Item{Project: n.Job.Project.Name, Issue: n.Job.Issue, Status: "running"}
	s.progressChanged(it.Project, it.Issue, true)
	team := "Team"
	if cur.RunnerName != "" {
		team = cur.RunnerName + " 上的 Team"
	}
	s.announce(key, "start", it, "✅ Issue #"+it.Issue.ID+" 已由 "+team+" 领取，开始干活了。")
	return nil
}

// A returned candidate can also have a check or integration failure for the
// team to handle. It is local execution context, never a public comment.
func teamComments(ctx context.Context, h p.Host, id string, d decision) ([]p.Comment, error) {
	cs, err := h.Comments(ctx, id)
	if err != nil {
		return nil, err
	}
	if d.Hold == "" && d.Detail != "" {
		cs = append(cs, p.Comment{Role: "system", Text: d.Detail})
	}
	return cs, nil
}

// humanFeedback renders the transcript a round's read state binds to: the
// platform's own notices (system role) are never unread feedback, so a
// queue dispatch compares human comments only against what the round had
// actually seen.
func humanFeedback(cs []p.Comment) string {
	var keep []p.Comment
	for _, c := range cs {
		if c.Role != "system" {
			keep = append(keep, c)
		}
	}
	return p.Transcript(keep)
}

func (s *Server) comments(ctx context.Context, key string) ([]p.Comment, error) {
	j, err := s.current(key, false)
	if err != nil {
		return nil, err
	}
	d, err := readDecision(ctx, j.Project, j.Issue.ID)
	if err != nil {
		return nil, err
	}
	cs, err := teamComments(ctx, s.hosts[j.Project.Name], j.Issue.ID, d)
	if err != nil {
		return nil, err
	}
	cs = slices.Clone(cs)
	for i := range cs {
		cs[i].At = cs[i].At.UTC()
	}
	return cs, nil
}

// Old teams still running through a runner upgrade read the same thread.
func (s *Server) feedback(ctx context.Context, key string) (string, error) {
	cs, err := s.comments(ctx, key)
	return p.Transcript(cs), err
}
