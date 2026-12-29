package server

import (
	"context"
	"fmt"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// webReplyReplay verifies an ID-carrying reply against the issue's real
// comment thread before Act writes anything, so a retry whose response was
// lost keeps one business effect instead of posting again and clearing a
// new round's question or hold. It runs inside the issue lock, before the
// status checks: a replay of a reply that already released its hold arrives
// with a stale expected status and must still be recognized as done.
//
// A request ID names exactly one delivered comment: role, text and the
// persisted question binding must all match the retry. A question-bound
// request (explicit QuestionID, or a free-text reply bound by
// expected_wait_id to the running Team's live question) can never be
// claimed by an earlier unbound plain comment with the same ID and text.
//
// When the delivered reply carries a verified QuestionID (an explicit
// answer, or a free-text reply whose expected_wait_id matched the Team's
// real question when the Server wrote it), the replay settles exactly that
// persisted question if it is still live. A later question is never
// touched, and the comment is never written twice.
func (s *Server) webReplyReplay(ctx context.Context, host p.Host, project, id, hold string, a p.Action) (bool, []p.Comment, error) {
	cs, err := host.Comments(ctx, id)
	if err != nil {
		// The outcome is unknowable: reading the only authoritative record
		// failed. 503-class, sanitized cause, nothing written here, attempt audited.
		uerr := fmt.Errorf("%w（读取工单评论核对答复身份失败：%s）", p.ErrReplyUnknown, Safe(err))
		return false, nil, s.auditFailure(a, uerr, "读取评论核对答复身份失败；未写入任何内容")
	}
	for _, c := range cs {
		if c.RequestID != a.RequestID {
			continue
		}
		if c.Role != "user" || c.Text != a.Text || !s.replyBindingMatches(project, id, a, c.QuestionID) {
			cerr := fmt.Errorf("%w（答复请求 ID 已绑定不同内容，请刷新后重新答复）", p.ErrReplyConflict)
			return false, cs, s.auditFailure(a, cerr, "同 ID 答复内容冲突；未写入任何内容")
		}
		if hold != "" {
			// The original decision may not have been saved, or another
			// round may already be waiting. Neither permits releasing this hold.
			cerr := fmt.Errorf("%w（该答复已写入，工单仍在等待处理，请刷新核对）", p.ErrReplyConflict)
			return false, cs, s.auditFailure(a, cerr, "答复已写入但暂停未解除；未写入任何内容")
		}
		// The delivered reply and its released hold are both confirmed:
		// idempotent success. The accepted audit receipt for this request ID
		// already exists from the first attempt; the audit is never used to
		// prove completion, and no new record or decision write happens here,
		// so a question or hold a new round armed stays intact.
		s.clearLiveQuestion(project, id, c.QuestionID)
		return true, cs, nil
	}
	return false, cs, nil
}

// replyBindingMatches compares the binding a retry asks for with the
// question identity persisted on the delivered comment. A plain historical
// comment has no QuestionID and can never satisfy a request bound to a live
// question; a free-text wait-bound reply matches the exact persisted wait
// identity it answered. A request whose binding was stripped still names
// the same delivered answer by request ID and text, so its server-persisted
// verified question stands.
func (s *Server) replyBindingMatches(project, id string, a p.Action, persistedQuestion string) bool {
	if a.QuestionID != "" {
		return persistedQuestion == a.QuestionID
	}
	if a.ExpectedWaitID != nil {
		if persistedQuestion != "" {
			return persistedQuestion == *a.ExpectedWaitID
		}
		_, started, liveQ := s.ownership(project, id)
		return !(started && liveQ != "" && *a.ExpectedWaitID == liveQ)
	}
	return true
}

// clearLiveQuestion completes the exact answered question only while it is
// still the current live Team question; a replaced question stays intact.
func (s *Server) clearLiveQuestion(project, id, question string) {
	if question == "" {
		return
	}
	key, _, current := s.ownership(project, id)
	if key != "" && current == question {
		s.setQuestion(key, question, "")
	}
}

// deliveredAnswerReuseConflict reconciles a new request ID against any
// delivered user answer to the same verified question, across both the Act
// and Comment entries: the same answer is reused without a second write, a
// different answer conflicts and never writes. The delivered answer stands
// as the question's outcome either way.
func (s *Server) deliveredAnswerReuseConflict(project, id string, cs []p.Comment, question, text, requestID string) (reuse bool, conflict bool) {
	for _, c := range cs {
		if c.Role != "user" || c.QuestionID != question || c.RequestID == requestID {
			continue
		}
		if c.Text == text {
			return true, false
		}
		s.clearLiveQuestion(project, id, question)
		return false, true
	}
	return false, false
}

// verifyOptionReply validates a new option reply against the exact live
// question and its published options. It returns reuse=true when the same
// question already carries a delivered answer with the same text under a
// different request ID (for example a lost write receipt followed by a new
// selection): the caller completes the answer without writing the comment
// again. A different answer to an already answered question is refused as
// a conflict, never duplicated and never applied to another question.
func (s *Server) verifyOptionReply(project, id string, a p.Action, cs []p.Comment, d *decision) (bool, error) {
	key, _, current := s.ownership(project, id)
	if key == "" || current == "" {
		// Only a persisted ordinary Lead question opens a new option reply
		// (#1065): the needs_input ask that outlived its Team as a stored
		// fact bound to this hold. An open body proposal's ask and its
		// auto-wait flag never admit a clicked option — the proposal is
		// decided through its own body decision — so proposalWaitID is
		// deliberately not consulted here. A clicked option also binds
		// question_id == expected_wait_id == the hold's verified wait
		// identity; a missing or divergent expectation is refused, unlike
		// the legacy free-text path where nil keeps the existing behavior.
		current = persistedQuestionWaitID(d)
		if current == "" || current != a.QuestionID {
			return false, s.optionConflict(a, "原问题已不在等待答复（可能已回答或已结束），请刷新后核对")
		}
		if a.ExpectedWaitID == nil || *a.ExpectedWaitID != a.QuestionID {
			return false, s.optionConflict(a, "选项答复缺少与问题绑定的 expected_wait_id，请刷新后重新点选")
		}
	} else if current != a.QuestionID {
		return false, s.optionConflict(a, "当前等待的问题已变更，请刷新后对当前问题答复")
	}
	var question *p.Comment
	for i := range cs {
		if cs[i].Role == "lead" && cs[i].RequestID == current {
			question = &cs[i]
			break
		}
	}
	if question == nil {
		return false, s.optionConflict(a, "找不到当前问题的原始选项，请刷新后核对")
	}
	valid := false
	for _, opt := range question.Options {
		if opt == a.Text {
			valid = true
			break
		}
	}
	if !valid {
		return false, s.optionConflict(a, "所选答案不是当前问题的有效选项，请刷新后重新选择")
	}
	reuse, conflict := s.deliveredAnswerReuseConflict(project, id, cs, a.QuestionID, a.Text, a.RequestID)
	if conflict {
		// The original question already carries a different delivered
		// answer. Its answer stays the outcome; clear only that exact
		// question and refuse this conflicting choice.
		return false, s.optionConflict(a, "原问题已有其他答复，请刷新后核对")
	}
	return reuse, nil
}

func (s *Server) optionConflict(a p.Action, reason string) error {
	cerr := fmt.Errorf("%w（%s）", p.ErrReplyConflict, reason)
	return s.auditFailure(a, cerr, reason)
}

// optionReplyMisuse rejects a direct option answer attached to anything
// other than a request-deduplicated reply. QuestionID is only meaningful
// for answering one exact question.
func optionReplyMisuse(a p.Action) error {
	if a.QuestionID == "" {
		return nil
	}
	if a.Action != "reply" {
		return fmt.Errorf("question_id 仅用于答复当前问题")
	}
	if a.RequestID == "" {
		return fmt.Errorf("选项答复需要 request_id")
	}
	return nil
}

// commentAnswerReplay reconciles a retry of a direct Comment.QuestionID
// answer against the issue's real thread (#950), mirroring webReplyReplay
// for the Act entry: a retry whose response was lost reads the facts before
// it writes again or refuses as stale, so the two explicit-answer entries
// can never bypass each other's dedup. Matching is by request ID, never by
// text alone; the same ID bound to different content conflicts, and a bound
// request cannot be claimed by an unbound historical comment. When the
// delivered answer's question is still live (for example the host write
// landed but the release's persistence failed), the replay completes
// exactly that answer by clearing only the persisted matching live question.
func (s *Server) commentAnswerReplay(ctx context.Context, host p.Host, project, id string, c *p.Comment) (bool, []p.Comment, error) {
	cs, err := host.Comments(ctx, id)
	if err != nil {
		// The outcome is unknowable: reading the only authoritative record
		// failed. Nothing written, sanitized cause, ErrReplyUnknown.
		return false, nil, fmt.Errorf("%w（读取工单评论核对答复身份失败：%s）", p.ErrReplyUnknown, Safe(err))
	}
	for _, rc := range cs {
		if rc.RequestID != c.RequestID {
			continue
		}
		if rc.Role != "user" || rc.Text != c.Text || rc.QuestionID != c.QuestionID {
			return false, cs, fmt.Errorf("%w（答复请求 ID 已绑定不同内容，请刷新后重新答复）", p.ErrReplyConflict)
		}
		// The delivered reply and its released question are both confirmed:
		// idempotent success, no second write. Settle only the persisted
		// question identity if it is still the live one.
		s.clearLiveQuestion(project, id, rc.QuestionID)
		return true, cs, nil
	}
	return false, cs, nil
}

func replyReplayBound(a p.Action) bool {
	return a.Action == "reply" && a.RequestID != "" && (a.Source == "web" || a.QuestionID != "" || a.ExpectedWaitID != nil)
}

func emptyOptionAnswer(a p.Action) bool {
	return a.Action == "reply" && a.QuestionID != "" && strings.TrimSpace(a.Text) == ""
}
