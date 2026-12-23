package server

import (
	"context"
	"fmt"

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
// ordinary path. The issue's own thread is the only one consulted, so no
// other session's IDs are exposed or matched.
func (s *Server) webReplyReplay(ctx context.Context, host p.Host, id string, hold string, a p.Action) (bool, error) {
	cs, err := host.Comments(ctx, id)
	if err != nil {
		// The outcome is unknowable: reading the only authoritative record
		// failed. 503-class, sanitized cause, nothing written, attempt audited.
		uerr := fmt.Errorf("%w（读取工单评论核对答复身份失败：%s）", p.ErrReplyUnknown, Safe(err))
		return false, s.auditFailure(a, uerr, "读取评论核对答复身份失败；未写入任何内容")
	}
	for _, c := range cs {
		if c.RequestID != a.RequestID {
			continue
		}
		if c.Role != "user" || c.Text != a.Text {
			cerr := fmt.Errorf("%w（答复请求 ID 已绑定不同内容，请刷新后重新答复）", p.ErrReplyConflict)
			return false, s.auditFailure(a, cerr, "同 ID 答复内容冲突；未写入任何内容")
		}
		if hold != "" {
			// The original decision may not have been saved, or another
			// round may already be waiting. Neither permits releasing this hold.
			cerr := fmt.Errorf("%w（该答复已写入，工单仍在等待处理，请刷新核对）", p.ErrReplyConflict)
			return false, s.auditFailure(a, cerr, "答复已写入但暂停未解除；未写入任何内容")
		}
		// The delivered reply and the released hold are both confirmed:
		// idempotent success. The accepted audit receipt for this request ID
		// already exists from the first attempt; the audit is never used to
		// prove completion, and no new record or decision write happens here,
		// so a question or hold a new round armed stays intact.
		return true, nil
	}
	return false, nil
}
