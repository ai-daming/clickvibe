package server

import (
	"context"
	"fmt"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// webReplyReplay verifies an ID-carrying Web reply against the issue's real
// comment thread before Act writes anything, so a retry whose response was
// lost keeps one business effect instead of posting again and clearing a
// new round's question or hold. It runs inside the issue lock, before the
// status checks: a replay of a reply that already released its hold arrives
// with a stale expected status and must still be recognized as done.
//
// Matches are by request ID only, never by text: a user deliberately
// sending the same words again carries a new ID and goes through the
// ordinary path. The original request includes its QuestionID binding, so
// the same request ID can never be rebound to another question. A free-text
// request carries no question binding of its own: the Server records the
// verified live question on the delivered comment, so the replay matches on
// request ID and text only and the server-derived identity never conflicts
// with its own retry.
// own thread is the only one consulted, so no other session's IDs are
// exposed or matched.
//
// When an option reply was delivered while its original question is still
// attached (for example the host write landed but its read-back failed),
// the replay completes exactly that answer by clearing only the matching
// live question. A later question is never touched, and the comment is
// never written twice.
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
		if c.Role != "user" || c.Text != a.Text || (a.QuestionID != "" && c.QuestionID != a.QuestionID) {
			cerr := fmt.Errorf("%w（答复请求 ID 已绑定不同内容，请刷新后重新答复）", p.ErrReplyConflict)
			return false, cs, s.auditFailure(a, cerr, "同 ID 答复内容冲突；未写入任何内容")
		}
		if hold != "" {
			// The original decision may not have been saved, or another
			// round may already be waiting. Neither permits releasing this hold.
			cerr := fmt.Errorf("%w（该答复已写入，工单仍在等待处理，请刷新核对）", p.ErrReplyConflict)
			return false, cs, s.auditFailure(a, cerr, "答复已写入但暂停未解除；未写入任何内容")
		}
		if a.QuestionID != "" {
			key, _, current := s.ownership(project, id)
			if key != "" && current == a.QuestionID {
				s.setQuestion(key, a.QuestionID, "")
			}
		}
		// The delivered reply and the released hold are both confirmed:
		// idempotent success. The accepted audit receipt for this request ID
		// already exists from the first attempt; the audit is never used to
		// prove completion, and no new record or decision write happens here,
		// so a question or hold a new round armed stays intact.
		return true, cs, nil
	}
	return false, cs, nil
}

// verifyOptionReply validates a new option reply against the exact live
// question and its published options. It returns reuse=true when the same
// question already carries a delivered answer with the same text under a
// different request ID (for example a lost write receipt followed by a new
// selection): the caller completes the answer without writing the comment
// again. A different answer to an already answered question is refused as
// a conflict, never duplicated and never applied to another question.
func (s *Server) verifyOptionReply(project, id string, a p.Action, cs []p.Comment) (bool, error) {
	key, _, current := s.ownership(project, id)
	if key == "" || current == "" {
		return false, s.optionConflict(a, "原问题已不在等待答复（可能已回答或已结束），请刷新后核对")
	}
	if current != a.QuestionID {
		return false, s.optionConflict(a, "当前等待的问题已变更，请刷新后对当前问题答复")
	}
	var question *p.Comment
	for i := range cs {
		if cs[i].Role == "lead" && cs[i].RequestID == a.QuestionID {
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
	for _, c := range cs {
		if c.Role != "user" || c.QuestionID != a.QuestionID || c.RequestID == a.RequestID {
			continue
		}
		if c.Text == a.Text {
			return true, nil
		}
		// The original question already carries a different delivered
		// answer. Its answer stays the outcome; clear only that exact
		// question and refuse this conflicting choice.
		s.setQuestion(key, a.QuestionID, "")
		return false, s.optionConflict(a, "原问题已有其他答复，请刷新后核对")
	}
	return false, nil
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
// text alone; the same ID bound to different content conflicts. When the
// delivered answer's question is still live (for example the host write
// landed but the release's persistence failed), the replay completes
// exactly that answer by clearing only the matching live question.
func (s *Server) commentAnswerReplay(ctx context.Context, host p.Host, project, id string, c *p.Comment) (bool, error) {
	cs, err := host.Comments(ctx, id)
	if err != nil {
		// The outcome is unknowable: reading the only authoritative record
		// failed. Nothing written, sanitized cause, ErrReplyUnknown.
		return false, fmt.Errorf("%w（读取工单评论核对答复身份失败：%s）", p.ErrReplyUnknown, Safe(err))
	}
	for _, rc := range cs {
		if rc.RequestID != c.RequestID {
			continue
		}
		if rc.Role != "user" || rc.Text != c.Text || rc.QuestionID != c.QuestionID {
			return false, fmt.Errorf("%w（答复请求 ID 已绑定不同内容，请刷新后重新答复）", p.ErrReplyConflict)
		}
		if key, _, current := s.ownership(project, id); key != "" && current == c.QuestionID {
			s.setQuestion(key, c.QuestionID, "")
		}
		// The delivered reply and its released question are both confirmed:
		// idempotent success, no second write.
		return true, nil
	}
	return false, nil
}

func optionReplyBound(a p.Action) bool {
	return a.Action == "reply" && a.RequestID != "" && (a.Source == "web" || a.QuestionID != "")
}

func emptyOptionAnswer(a p.Action) bool {
	return a.Action == "reply" && a.QuestionID != "" && strings.TrimSpace(a.Text) == ""
}
